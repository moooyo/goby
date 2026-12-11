package reqid

import (
	"context"
	"net/http"
	"strings"
)

// Header is the canonical HTTP correlation request ID header propagated across
// homogeneous goby nodes and stateless goby-worker processes.
const Header = "X-Request-Id"

const maxIDLength = 128

type contextKey struct{}

// Sanitize validates an untrusted request ID header value, rejecting empty,
// oversized (>128 bytes), or control/whitespace-containing strings.
func Sanitize(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > maxIDLength {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return ""
		}
	}
	return s
}

// WithContext stores a sanitized correlation request ID in ctx. If ctx is nil,
// context.Background() is used. If id is empty or invalid, ctx is returned unchanged.
func WithContext(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := Sanitize(id)
	if clean == "" {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, clean)
}

// FromContext returns the correlation request ID stored in ctx, or "" if none is present.
func FromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(contextKey{}).(string)
	return v
}

// InjectHTTP sets the X-Request-Id header on h when ctx carries a non-empty
// correlation request ID.
func InjectHTTP(ctx context.Context, h http.Header) {
	if h == nil {
		return
	}
	if id := FromContext(ctx); id != "" {
		h.Set(Header, id)
	}
}
