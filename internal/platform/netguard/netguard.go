package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	// ErrBlockedAddress indicates that a destination host or resolved IP address
	// is disallowed by the configured SSRF policy.
	ErrBlockedAddress = errors.New("netguard: destination address blocked")

	// ErrInvalidURL indicates that a URL failed syntax or scheme validation.
	ErrInvalidURL = errors.New("netguard: invalid URL")
)

var (
	// Always-blocked non-routable, metadata, transition, and reserved prefixes regardless of Options.
	prefixIPv4Unspecified  = netip.MustParsePrefix("0.0.0.0/8")
	prefixIPv4LinkLocal    = netip.MustParsePrefix("169.254.0.0/16") // includes cloud IMDS 169.254.169.254
	prefixIPv4Reserved     = netip.MustParsePrefix("240.0.0.0/4")    // Class E + 255.255.255.255 broadcast
	prefixIPv6LinkLocal    = netip.MustParsePrefix("fe80::/10")
	prefixIPv6Discard      = netip.MustParsePrefix("100::/64")
	prefixIPv4AlibabaIMDS  = netip.MustParsePrefix("100.100.100.200/32") // Alibaba Cloud IPv4 IMDS (must stay blocked even when AllowPrivate=true)
	prefixIPv6AWSIMDS      = netip.MustParsePrefix("fd00:ec2::254/128")  // AWS EC2 IPv6 IMDS (must stay blocked even when AllowPrivate=true)
	prefixIPv6NAT64WellKwn = netip.MustParsePrefix("64:ff9b::/96")      // RFC 6052 NAT64 well-known prefix
	prefixIPv6NAT64Local   = netip.MustParsePrefix("64:ff9b:1::/48")    // RFC 8215 NAT64 local-use prefix
	prefixIPv66to4         = netip.MustParsePrefix("2002::/16")         // RFC 3056 6to4
	prefixIPv6Teredo       = netip.MustParsePrefix("2001::/32")         // RFC 4380 Teredo
	prefixIPv6IPv4Trans    = netip.MustParsePrefix("::ffff:0:0:0/96")   // RFC 2765 IPv4-translated
	prefixIPv6IPv4Compat   = netip.MustParsePrefix("::/96")             // RFC 4291 deprecated IPv4-compatible (excluding ::1 loopback)

	// CGNAT (RFC 6598) is treated as private alongside RFC1918 / IPv6 ULA.
	prefixIPv4CGNAT = netip.MustParsePrefix("100.64.0.0/10")
)

// Options controls which non-public IP ranges are permitted by ValidateURL,
// ValidateAddr, and NewSafeDialContext.
//
// Link-local / cloud metadata (169.254.0.0/16, fe80::/10), unspecified
// (0.0.0.0/8, ::/128), multicast, and reserved IPs are ALWAYS blocked regardless
// of Options.
type Options struct {
	// AllowLoopback permits 127.0.0.0/8 and ::1 (and "localhost" hostnames).
	AllowLoopback bool
	// AllowPrivate permits RFC1918 (10/8, 172.16/12, 192.168/16), IPv6 ULA
	// (fc00::/7), and CGNAT (100.64/10) ranges for trusted LAN cluster traffic.
	AllowPrivate bool
	// Resolver optionally overrides DNS resolution (defaults to net.DefaultResolver).
	Resolver *net.Resolver
}

// DisableRedirects is an http.Client CheckRedirect policy that refuses all HTTP
// redirects so external/peer requests cannot silently follow 3xx responses into
// internal or cloud-metadata endpoints.
func DisableRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// ValidateAddr enforces the SSRF address policy on addr (unmapping IPv4-in-IPv6
// addresses such as ::ffff:169.254.169.254 and stripping IPv6 zone IDs before
// evaluation).
func ValidateAddr(addr netip.Addr, opts Options) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid ip", ErrBlockedAddress)
	}
	addr = addr.Unmap().WithZone("")

	// Always block unspecified, link-local (including cloud IMDS), multicast,
	// transition/translation prefixes, and reserved ranges.
	if addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		prefixIPv4Unspecified.Contains(addr) ||
		prefixIPv4LinkLocal.Contains(addr) ||
		prefixIPv4Reserved.Contains(addr) ||
		prefixIPv6LinkLocal.Contains(addr) ||
		prefixIPv6Discard.Contains(addr) ||
		prefixIPv4AlibabaIMDS.Contains(addr) ||
		prefixIPv6AWSIMDS.Contains(addr) ||
		prefixIPv6NAT64WellKwn.Contains(addr) ||
		prefixIPv6NAT64Local.Contains(addr) ||
		prefixIPv66to4.Contains(addr) ||
		prefixIPv6Teredo.Contains(addr) ||
		prefixIPv6IPv4Trans.Contains(addr) ||
		(!addr.IsLoopback() && prefixIPv6IPv4Compat.Contains(addr)) {
		return fmt.Errorf("%w: %s", ErrBlockedAddress, addr.String())
	}

	if addr.IsLoopback() {
		if !opts.AllowLoopback {
			return fmt.Errorf("%w: loopback %s", ErrBlockedAddress, addr.String())
		}
		return nil
	}

	if addr.IsPrivate() || prefixIPv4CGNAT.Contains(addr) {
		if !opts.AllowPrivate {
			return fmt.Errorf("%w: private %s", ErrBlockedAddress, addr.String())
		}
		return nil
	}

	return nil
}

// ValidateURL verifies that raw is a clean http(s) URL with a non-empty host
// and rejects disallowed literal IP addresses and localhost names according to
// opts. Callers must still pair this with NewSafeDialContext so DNS-resolved
// addresses are verified immediately before dialing.
func ValidateURL(raw string, opts Options) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return fmt.Errorf("%w: contains control characters", ErrInvalidURL)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%w: empty", ErrInvalidURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: unsupported scheme %q", ErrInvalidURL, u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	if u.Host == "" || host == "" {
		return fmt.Errorf("%w: missing host", ErrInvalidURL)
	}

	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		return ValidateAddr(addr, opts)
	}

	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost") {
		if !opts.AllowLoopback {
			return fmt.Errorf("%w: loopback host %q", ErrBlockedAddress, host)
		}
	}
	return nil
}

// IsLoopbackURL reports whether raw parses as an http(s) URL whose host is a
// loopback IP literal (127.0.0.0/8, ::1) or "localhost".
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return false
	}
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		return addr.Unmap().WithZone("").IsLoopback()
	}
	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	return lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost")
}

// NewSafeDialContext returns a DialContext function that resolves hostnames via
// DNS, validates EVERY resolved IP address against opts (preventing DNS
// rebinding and dual-record SSRF), and dials only validated IP literals directly.
func NewSafeDialContext(base *net.Dialer, opts Options) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := base
	if dialer == nil {
		dialer = &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}
	}
	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
		}

		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			if err := ValidateAddr(ip, opts); err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().WithZone("").String(), port))
		}

		ipAddrs, err := resolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ipAddrs) == 0 {
			return nil, fmt.Errorf("%w: no addresses resolved for %q", ErrBlockedAddress, host)
		}

		validated := make([]netip.Addr, 0, len(ipAddrs))
		for _, ia := range ipAddrs {
			parsed, ok := netip.AddrFromSlice(ia.IP)
			if !ok {
				return nil, fmt.Errorf("%w: invalid resolved ip for %q", ErrBlockedAddress, host)
			}
			if err := ValidateAddr(parsed, opts); err != nil {
				return nil, err
			}
			validated = append(validated, parsed.Unmap())
		}

		var lastErr error
		for _, ip := range validated {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, lastErr
	}
}

// NewSafeTransport clones base (or http.DefaultTransport), disables HTTP proxy
// routing so HTTP_PROXY/HTTPS_PROXY cannot bypass destination IP validation,
// and installs NewSafeDialContext with opts.
func NewSafeTransport(base *http.Transport, opts Options) *http.Transport {
	var tr *http.Transport
	if base != nil {
		tr = base.Clone()
	} else if def, ok := http.DefaultTransport.(*http.Transport); ok && def != nil {
		tr = def.Clone()
	} else {
		tr = &http.Transport{}
	}
	tr.Proxy = nil
	tr.DialContext = NewSafeDialContext(&net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}, opts)
	return tr
}

// NewSafeHTTPClient constructs an *http.Client with SSRF-safe dialing and
// redirects disabled.
func NewSafeHTTPClient(timeout time.Duration, opts Options) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     NewSafeTransport(nil, opts),
		CheckRedirect: DisableRedirects,
	}
}
