package main

import (
	"context"
	"sync"

	adminapi "github.com/moooyo/goby/internal/api/admin"
)

// localSetupLock serializes concurrent first-run initialization requests inside
// the single-instance goby process.
type localSetupLock struct {
	mu sync.Mutex
}

func newLocalSetupLock() *localSetupLock {
	return &localSetupLock{}
}

func (l *localSetupLock) WithSetupLock(ctx context.Context, fn func(context.Context) error) error {
	if l == nil {
		return fn(ctx)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return fn(ctx)
}

func applyEnvBootstrap(ctx context.Context, cfg Config, node *Node, lock adminapi.SetupLock, libs adminapi.LibraryAdmin) error {
	return adminapi.ApplyEnvBootstrap(ctx, cfg.envBootstrapConfig(node, lock, libs))
}
