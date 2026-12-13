package main

import (
	"context"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/platform/pg"
)

const pgSetupAdvisoryLockKey int64 = 0x676f6279_73657475 // "gobysetu"

// pgSetupLock serializes first-run initialization across homogeneous goby
// replicas using a PostgreSQL session advisory lock on a direct session-mode
// connection (pools.Direct, falling back to pools.Background in tests).
type pgSetupLock struct {
	pools *pg.Pools
}

func newPGSetupLock(pools *pg.Pools) *pgSetupLock {
	return &pgSetupLock{pools: pools}
}

func (l *pgSetupLock) WithSetupLock(ctx context.Context, fn func(context.Context) error) error {
	if l == nil || l.pools == nil {
		return fn(ctx)
	}
	return l.pools.WithAdvisoryLock(ctx, pgSetupAdvisoryLockKey, fn)
}

func applyEnvBootstrap(ctx context.Context, cfg Config, node *Node, lock adminapi.SetupLock, libs adminapi.LibraryAdmin) error {
	return adminapi.ApplyEnvBootstrap(ctx, adminapi.EnvBootstrapConfig{
		NodeID:        cfg.NodeID,
		AdminUser:     cfg.BootstrapAdminUser,
		AdminPassword: cfg.BootstrapAdminPassword,
		LibraryName:   cfg.BootstrapLibraryName,
		LibraryKind:   cfg.BootstrapLibraryKind,
		LibraryPath:   cfg.BootstrapLibraryPath,
		MediaRoot:     cfg.MediaRoot,
		Identity:      node.identity,
		Jobs:          node.jobsRunner,
		Lock:          lock,
		Libraries:     libs,
		Logger:        node.logger,
	})
}
