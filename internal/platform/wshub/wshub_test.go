package wshub

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestTrustedProxySetAndRequestScheme(t *testing.T) {
	proxies, err := ParseTrustedProxySet([]string{"127.0.0.1", "10.0.0.0/8", "fd00::/8"})
	if err != nil {
		t.Fatalf("ParseTrustedProxySet: %v", err)
	}
	if proxies.IsEmpty() {
		t.Fatal("expected non-empty TrustedProxySet")
	}

	if _, err := ParseTrustedProxySet([]string{"not-an-ip"}); err == nil {
		t.Fatal("expected error for malformed proxy entry")
	}

	t.Run("direct TLS always returns https even without trusted proxies", func(t *testing.T) {
		var empty *TrustedProxySet
		req := httptest.NewRequest(http.MethodGet, "https://media.example.com/ws", nil)
		req.TLS = &tls.ConnectionState{}
		if got := empty.RequestScheme(req); got != "https" {
			t.Fatalf("RequestScheme(TLS) = %q, want https", got)
		}
	})

	t.Run("unconfigured TrustedProxySet ignores X-Forwarded-Proto", func(t *testing.T) {
		empty := NewTrustedProxySet(nil)
		req := httptest.NewRequest(http.MethodGet, "http://media.example.com/ws", nil)
		req.RemoteAddr = "10.1.2.3:4567"
		req.Header.Set("X-Forwarded-Proto", "https")
		if got := empty.RequestScheme(req); got != "http" {
			t.Fatalf("empty TrustedProxySet honored X-Forwarded-Proto: got %q, want http", got)
		}
	})

	t.Run("trusted proxy honors X-Forwarded-Proto", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://media.example.com/ws", nil)
		req.RemoteAddr = "10.20.30.40:54321"
		req.Header.Set("X-Forwarded-Proto", "https, http")
		if got := proxies.RequestScheme(req); got != "https" {
			t.Fatalf("trusted proxy RequestScheme = %q, want https", got)
		}
	})

	t.Run("IPv4-mapped IPv6 remote addr matches IPv4 CIDR", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://media.example.com/ws", nil)
		req.RemoteAddr = "[::ffff:127.0.0.1]:9999"
		req.Header.Set("X-Forwarded-Proto", "https")
		if got := proxies.RequestScheme(req); got != "https" {
			t.Fatalf("mapped IPv6 RequestScheme = %q, want https", got)
		}
	})

	t.Run("untrusted peer cannot spoof X-Forwarded-Proto", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://media.example.com/ws", nil)
		req.RemoteAddr = "203.0.113.5:5555"
		req.Header.Set("X-Forwarded-Proto", "https")
		if got := proxies.RequestScheme(req); got != "http" {
			t.Fatalf("untrusted peer RequestScheme = %q, want http", got)
		}
	})
}

func TestSameOriginHostAndValidateOrigin(t *testing.T) {
	cases := []struct {
		name         string
		originScheme string
		originHost   string
		reqScheme    string
		reqHost      string
		want         bool
	}{
		{"same http default port", "http", "example.com", "http", "example.com:80", true},
		{"same https default port", "https", "example.com:443", "https", "EXAMPLE.COM", true},
		{"same explicit port", "https", "media.local:8443", "https", "media.local:8443", true},
		{"same IPv6 default port", "https", "[::1]", "https", "[::1]:443", true},
		{"different scheme implicit port", "http", "example.com", "https", "example.com", false},
		{"different scheme explicit port", "http", "example.com:8096", "https", "example.com:8096", false},
		{"different port", "http", "example.com:8096", "http", "example.com:8097", false},
		{"different host", "https", "evil.example", "https", "example.com", false},
		{"malformed trailing colon", "http", "example.com:", "http", "example.com", false},
		{"empty scheme", "", "example.com", "http", "example.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameOriginHost(tc.originScheme, tc.originHost, tc.reqScheme, tc.reqHost); got != tc.want {
				t.Fatalf("SameOriginHost(%q,%q,%q,%q) = %v, want %v",
					tc.originScheme, tc.originHost, tc.reqScheme, tc.reqHost, got, tc.want)
			}
		})
	}

	trusted := NewTrustedProxySet([]string{"10.0.0.0/8"})

	// Non-browser native client without Origin header is allowed.
	noOrigin := httptest.NewRequest(http.MethodGet, "http://media.example.com/api/v1/events", nil)
	if err := trusted.ValidateOrigin(noOrigin); err != nil {
		t.Fatalf("empty Origin rejected: %v", err)
	}

	// Trusted proxy HTTPS + matching HTTPS Origin -> allowed.
	okProxy := httptest.NewRequest(http.MethodGet, "http://media.example.com/api/v1/events", nil)
	okProxy.RemoteAddr = "10.0.0.2:1234"
	okProxy.Host = "media.example.com"
	okProxy.Header.Set("X-Forwarded-Proto", "https")
	okProxy.Header.Set("Origin", "https://media.example.com")
	if err := trusted.ValidateOrigin(okProxy); err != nil {
		t.Fatalf("same-origin via trusted proxy rejected: %v", err)
	}

	// Trusted proxy HTTPS + HTTP Origin -> rejected (cross-scheme).
	crossScheme := httptest.NewRequest(http.MethodGet, "http://media.example.com/api/v1/events", nil)
	crossScheme.RemoteAddr = "10.0.0.2:1234"
	crossScheme.Host = "media.example.com"
	crossScheme.Header.Set("X-Forwarded-Proto", "https")
	crossScheme.Header.Set("Origin", "http://media.example.com")
	if err := trusted.ValidateOrigin(crossScheme); !errors.Is(err, ErrForbiddenOrigin) {
		t.Fatalf("cross-scheme err = %v, want ErrForbiddenOrigin", err)
	}

	// Untrusted peer spoofing X-Forwarded-Proto: https with https Origin over plain HTTP -> rejected.
	spoofed := httptest.NewRequest(http.MethodGet, "http://media.example.com/api/v1/events", nil)
	spoofed.RemoteAddr = "198.51.100.9:1234"
	spoofed.Host = "media.example.com"
	spoofed.Header.Set("X-Forwarded-Proto", "https")
	spoofed.Header.Set("Origin", "https://media.example.com")
	if err := trusted.ValidateOrigin(spoofed); !errors.Is(err, ErrForbiddenOrigin) {
		t.Fatalf("spoofed X-Forwarded-Proto err = %v, want ErrForbiddenOrigin", err)
	}
}

func TestConnBoundedBackpressureAndWriteLoop(t *testing.T) {
	t.Run("slow client queue overflow triggers CloseNow without blocking", func(t *testing.T) {
		c := NewConn(nil, 2, time.Second)
		if !c.TrySend([]byte("m1")) || !c.TrySend([]byte("m2")) {
			t.Fatal("expected first two sends to succeed")
		}
		if c.TrySend([]byte("m3")) {
			t.Fatal("expected third send on full queue to return false")
		}
		select {
		case <-c.Done():
		default:
			t.Fatal("expected Done() to be closed on queue overflow")
		}
		if c.TrySend([]byte("m4")) {
			t.Fatal("expected send after CloseNow to return false")
		}
	})

	t.Run("RunWriteLoop delivers messages and TrySendAndClose closes with status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			c := NewConn(raw, 8, 2*time.Second)
			c.TrySend([]byte(`{"type":"connected"}`))
			c.TrySendAndClose([]byte(`{"type":"session_revoked"}`), websocket.StatusPolicyViolation, "revoked")
			c.RunWriteLoop(r.Context())
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		client, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = client.CloseNow() }()

		_, msg1, err := client.Read(ctx)
		if err != nil || string(msg1) != `{"type":"connected"}` {
			t.Fatalf("msg1 = %q, err = %v", string(msg1), err)
		}
		_, msg2, err := client.Read(ctx)
		if err != nil || string(msg2) != `{"type":"session_revoked"}` {
			t.Fatalf("msg2 = %q, err = %v", string(msg2), err)
		}
		_, _, err = client.Read(ctx)
		if got := websocket.CloseStatus(err); got != websocket.StatusPolicyViolation {
			t.Fatalf("close status = %v (err=%v), want StatusPolicyViolation", got, err)
		}
	})
}

func TestHubLifecycle(t *testing.T) {
	hub := NewHub[string]()
	if !hub.Register(1, "c1") || !hub.Register(1, "c2") || !hub.Register(2, "c3") {
		t.Fatal("Register returned false on open hub")
	}
	if hub.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", hub.Len())
	}
	if got := len(hub.Session(1)); got != 2 {
		t.Fatalf("Session(1) len = %d, want 2", got)
	}
	removed := hub.RemoveMatching(func(s string) bool { return s == "c2" || s == "c3" })
	if len(removed) != 2 || hub.Len() != 1 {
		t.Fatalf("RemoveMatching got %v, remaining len %d", removed, hub.Len())
	}
	remaining := hub.CloseAll()
	if len(remaining) != 1 || remaining[0] != "c1" {
		t.Fatalf("CloseAll = %v, want [c1]", remaining)
	}
	if hub.Register(3, "c4") {
		t.Fatal("Register succeeded after CloseAll")
	}
}
