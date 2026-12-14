package emby

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func BenchmarkCanonicalMediaRoute(b *testing.B) {
	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/00000000000000000000000000000001/stream?Static=true", nil)
	req.Header.Set("X-Emby-Token", "test")
	req.Header.Set("Range", "bytes=4096-65535")
	req.Header.Set("Accept", "*/*")
	original := *req.URL
	h := canonicalizeEmbyPath(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/emby/videos/00000000000000000000000000000001/stream" || r.URL.RawQuery != original.RawQuery || r.Header.Get("Range") != "bytes=4096-65535" {
			b.Fatal("bad routing")
		}
	}), nil)
	b.ReportAllocs()
	for b.Loop() {
		h.ServeHTTP(nil, req)
	}
	if *req.URL != original {
		b.Fatal("mutated incoming URL")
	}
}
