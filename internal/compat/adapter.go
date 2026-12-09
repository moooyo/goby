package compat

import (
	"context"
	"net/http"
)

// Adapter is the pluggable protocol adapter contract (RFC v1.2 Section 7.2).
// Core, Native APIs, and MediaPlane never depend on any Adapter implementation.
type Adapter interface {
	Name() string
	DefaultListenAddr() string
	Handler() http.Handler
	Start(ctx context.Context) error
	Close() error
}
