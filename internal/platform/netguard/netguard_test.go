package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestValidateAddrMatrix(t *testing.T) {
	strict := Options{}
	lan := Options{AllowPrivate: true, AllowLoopback: true}
	loopOnly := Options{AllowLoopback: true}

	alwaysBlocked := []string{
		"169.254.169.254",          // AWS/GCP/Azure IMDS
		"100.100.100.200",          // Alibaba Cloud IMDS (must stay blocked even when AllowPrivate=true)
		"::ffff:100.100.100.200",   // IPv4-mapped IPv6 Alibaba Cloud IMDS bypass attempt
		"169.254.0.1",              // IPv4 link-local
		"::ffff:169.254.169.254",   // IPv4-mapped IPv6 IMDS bypass attempt
		"fe80::1",                  // IPv6 link-local
		"fe80::1%eth0",             // IPv6 link-local with zone ID
		"fd00:ec2::254",            // AWS EC2 IPv6 IMDS (must stay blocked even when AllowPrivate=true)
		"fd00:ec2::254%eth0",       // AWS EC2 IPv6 IMDS with zone ID
		"64:ff9b::169.254.169.254", // RFC 6052 NAT64 well-known prefix
		"64:ff9b:1::10.0.0.1",      // RFC 8215 NAT64 local-use prefix
		"2002:a9fe:a9fe::1",        // RFC 3056 6to4
		"2001::1",                  // RFC 4380 Teredo
		"::ffff:0:169.254.169.254", // RFC 2765 IPv4-translated
		"::169.254.169.254",        // RFC 4291 deprecated IPv4-compatible
		"::127.0.0.1",              // RFC 4291 deprecated IPv4-compatible loopback
		"0.0.0.0",                  // IPv4 unspecified
		"0.1.2.3",                  // 0.0.0.0/8
		"::",                       // IPv6 unspecified
		"224.0.0.1",                // IPv4 multicast
		"ff02::1",                  // IPv6 multicast
		"240.0.0.1",                // IPv4 reserved
		"255.255.255.255",          // IPv4 broadcast
		"100::1",                   // IPv6 discard
	}
	for _, raw := range alwaysBlocked {
		addr := netip.MustParseAddr(raw)
		if err := ValidateAddr(addr, strict); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("ValidateAddr(%s, strict) = %v, want ErrBlockedAddress", raw, err)
		}
		if err := ValidateAddr(addr, lan); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("ValidateAddr(%s, lan) = %v, want ErrBlockedAddress", raw, err)
		}
	}

	privateAddrs := []string{
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.1.10",
		"100.64.0.1",        // CGNAT
		"100.127.255.254",   // CGNAT upper
		"fc00::1",           // IPv6 ULA
		"fd12:3456:789a::1", // IPv6 ULA
		"::ffff:10.0.0.5",   // IPv4-mapped private
	}
	for _, raw := range privateAddrs {
		addr := netip.MustParseAddr(raw)
		if err := ValidateAddr(addr, strict); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("ValidateAddr(%s, strict) = %v, want ErrBlockedAddress", raw, err)
		}
		if err := ValidateAddr(addr, loopOnly); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("ValidateAddr(%s, loopOnly) = %v, want ErrBlockedAddress", raw, err)
		}
		if err := ValidateAddr(addr, lan); err != nil {
			t.Errorf("ValidateAddr(%s, lan) = %v, want nil", raw, err)
		}
	}

	loopbackAddrs := []string{
		"127.0.0.1",
		"127.0.0.42",
		"::1",
		"::1%lo0",
		"::ffff:127.0.0.1",
	}
	for _, raw := range loopbackAddrs {
		addr := netip.MustParseAddr(raw)
		if err := ValidateAddr(addr, strict); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("ValidateAddr(%s, strict) = %v, want ErrBlockedAddress", raw, err)
		}
		if err := ValidateAddr(addr, loopOnly); err != nil {
			t.Errorf("ValidateAddr(%s, loopOnly) = %v, want nil", raw, err)
		}
		if err := ValidateAddr(addr, lan); err != nil {
			t.Errorf("ValidateAddr(%s, lan) = %v, want nil", raw, err)
		}
	}

	publicAddrs := []string{
		"1.1.1.1",
		"8.8.8.8",
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
	}
	for _, raw := range publicAddrs {
		addr := netip.MustParseAddr(raw)
		if err := ValidateAddr(addr, strict); err != nil {
			t.Errorf("ValidateAddr(%s, strict) = %v, want nil", raw, err)
		}
		if err := ValidateAddr(addr, lan); err != nil {
			t.Errorf("ValidateAddr(%s, lan) = %v, want nil", raw, err)
		}
	}
}

func TestValidateURL(t *testing.T) {
	strict := Options{}
	lan := Options{AllowPrivate: true, AllowLoopback: true}

	if err := ValidateURL("https://api.themoviedb.org/3/movie/1", strict); err != nil {
		t.Fatalf("expected public https URL allowed, got %v", err)
	}
	if err := ValidateURL("http://169.254.169.254/latest/meta-data/", lan); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected IMDS URL blocked even in LAN mode, got %v", err)
	}
	if err := ValidateURL("http://[::ffff:169.254.169.254]/latest/meta-data/", lan); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected IPv4-mapped IMDS URL blocked, got %v", err)
	}
	if err := ValidateURL("http://127.0.0.1:8096/admin/v1/users", strict); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected loopback blocked in strict mode, got %v", err)
	}
	if err := ValidateURL("http://localhost:8096/healthz", strict); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected localhost blocked in strict mode, got %v", err)
	}
	if err := ValidateURL("http://sub.localhost/healthz", strict); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected *.localhost blocked in strict mode, got %v", err)
	}
	if err := ValidateURL("http://10.0.0.5:8096/", strict); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected private IP blocked in strict mode, got %v", err)
	}
	if err := ValidateURL("http://10.0.0.5:8096/", lan); err != nil {
		t.Fatalf("expected private IP allowed in LAN mode, got %v", err)
	}
	if err := ValidateURL("file:///etc/passwd", lan); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected file:// rejected as ErrInvalidURL, got %v", err)
	}
	if err := ValidateURL("http://example.com\r\nX-Injected: 1", strict); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected CRLF rejected, got %v", err)
	}
}

func TestSafeDialContextAndDisableRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/ok", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	// 1. Strict client blocks loopback server at dial time.
	strictClient := NewSafeHTTPClient(5*time.Second, Options{})
	if _, err := strictClient.Get(srv.URL + "/ok"); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("strict client Get(loopback) err = %v, want ErrBlockedAddress", err)
	}

	// 2. Client with AllowLoopback reaches loopback /ok, does NOT follow /redirect, and STILL blocks IMDS.
	loopClient := NewSafeHTTPClient(5*time.Second, Options{AllowLoopback: true})
	resp, err := loopClient.Get(srv.URL + "/ok")
	if err != nil {
		t.Fatalf("loopback client Get(/ok): %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	redirResp, err := loopClient.Get(srv.URL + "/redirect")
	if err != nil {
		t.Fatalf("loopback client Get(/redirect): %v", err)
	}
	_ = redirResp.Body.Close()
	if redirResp.StatusCode != http.StatusFound {
		t.Fatalf("expected DisableRedirects to return 302 directly, got %d", redirResp.StatusCode)
	}

	// Direct dial to cloud metadata IP must be blocked before any packet leaves.
	dialFn := NewSafeDialContext(&net.Dialer{Timeout: time.Second}, Options{AllowLoopback: true, AllowPrivate: true})
	if _, err := dialFn(context.Background(), "tcp", "169.254.169.254:80"); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("dial IMDS err = %v, want ErrBlockedAddress", err)
	}
	if _, err := dialFn(context.Background(), "tcp", "100.100.100.200:80"); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("dial Alibaba IMDS err = %v, want ErrBlockedAddress", err)
	}
	if _, err := dialFn(context.Background(), "tcp", "[fd00:ec2::254]:80"); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("dial AWS IPv6 IMDS err = %v, want ErrBlockedAddress", err)
	}

	// NewSafeTransport must clear Proxy so HTTP_PROXY/HTTPS_PROXY cannot bypass safe dialing.
	if tr := NewSafeTransport(nil, Options{}); tr.Proxy != nil {
		t.Fatal("NewSafeTransport(nil) must set Proxy = nil")
	}
	baseWithProxy := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if tr := NewSafeTransport(baseWithProxy, Options{}); tr.Proxy != nil {
		t.Fatal("NewSafeTransport(baseWithProxy) must clear Proxy = nil")
	}
}
