package reqid

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestWithContextAndFromContext(t *testing.T) {
	if got := FromContext(nil); got != "" {
		t.Fatalf("FromContext(nil) = %q, want empty", got)
	}
	if got := FromContext(context.Background()); got != "" {
		t.Fatalf("FromContext(bg) = %q, want empty", got)
	}

	ctx := WithContext(context.Background(), "  trace-abc-123  ")
	if got := FromContext(ctx); got != "trace-abc-123" {
		t.Fatalf("FromContext = %q, want trace-abc-123", got)
	}

	// Nil context is tolerated cleanly.
	nilCtx := WithContext(nil, "req-from-nil")
	if got := FromContext(nilCtx); got != "req-from-nil" {
		t.Fatalf("FromContext(WithContext(nil)) = %q, want req-from-nil", got)
	}

	// Invalid / control / oversized values are ignored without clobbering existing ID.
	for _, bad := range []string{
		"",
		"   ",
		"has space",
		"bad\r\ninject",
		"bad\x00null",
		strings.Repeat("a", 129),
	} {
		unchanged := WithContext(ctx, bad)
		if got := FromContext(unchanged); got != "trace-abc-123" {
			t.Fatalf("WithContext(%q) clobbered ID: got %q", bad, got)
		}
	}
}

func TestInjectHTTP(t *testing.T) {
	// Empty context leaves header untouched.
	h := make(http.Header)
	InjectHTTP(context.Background(), h)
	if got := h.Get(Header); got != "" {
		t.Fatalf("InjectHTTP(empty) set header to %q", got)
	}

	// Nil header does not panic.
	ctx := WithContext(context.Background(), "req-cross-node-77")
	InjectHTTP(ctx, nil)

	// Non-empty context sets X-Request-Id.
	InjectHTTP(ctx, h)
	if got := h.Get(Header); got != "req-cross-node-77" {
		t.Fatalf("InjectHTTP header = %q, want req-cross-node-77", got)
	}
}
