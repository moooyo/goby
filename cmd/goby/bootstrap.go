package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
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

// applyEnvBootstrap idempotently creates an initial admin user (and optional
// initial library) when GOBY_BOOTSTRAP_ADMIN_USER and GOBY_BOOTSTRAP_ADMIN_PASSWORD
// are configured and the database has zero users. Safe under concurrent multi-replica startup.
func applyEnvBootstrap(ctx context.Context, cfg Config, node *Node, lock adminapi.SetupLock, libs adminapi.LibraryAdmin) error {
	user := strings.TrimSpace(cfg.BootstrapAdminUser)
	pass := cfg.BootstrapAdminPassword
	if user == "" || pass == "" {
		return nil
	}
	if len(pass) < 8 {
		return errors.New("goby: GOBY_BOOTSTRAP_ADMIN_PASSWORD must be at least 8 characters")
	}

	run := func(lockCtx context.Context) error {
		existing, err := node.identity.ListUsers(lockCtx)
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			return nil
		}

		var allowedLibs []int64
		var libID int64
		libName := strings.TrimSpace(cfg.BootstrapLibraryName)
		libPath := strings.TrimSpace(cfg.BootstrapLibraryPath)
		if (libName != "" || libPath != "") && libs != nil {
			if libName == "" {
				libName = "Movies"
			}
			libKind := strings.ToLower(strings.TrimSpace(cfg.BootstrapLibraryKind))
			if libKind == "" {
				libKind = "movie"
			}
			if libPath == "" {
				if mr := strings.TrimSpace(cfg.MediaRoot); mr != "" {
					libPath = mr
				} else {
					libPath = "/media"
				}
			}
			created, err := libs.CreateLibrary(lockCtx, adminapi.CreateLibraryInput{
				Name:       libName,
				Kind:       libKind,
				StorageURI: libPath,
			})
			if err != nil {
				return err
			}
			libID = created.ID
			allowedLibs = []int64{created.ID}
		}

		allowTranscode := true
		if _, err := node.identity.CreateUser(lockCtx, identity.CreateUserInput{
			Username:         user,
			Password:         pass,
			Role:             identity.RoleAdmin,
			AllowTranscode:   &allowTranscode,
			AllowDownload:    true,
			AllowedLibraries: allowedLibs,
		}); err != nil {
			return err
		}

		if libID > 0 && node.jobsRunner != nil {
			_, _, _ = node.jobsRunner.Enqueue(lockCtx, jobs.EnqueueRequest{
				Kind:        jobs.KindLibraryScan,
				ResourceKey: fmt.Sprintf("library:%d", libID),
				Priority:    50,
				Payload: map[string]any{
					"library_id": libID,
					"force":      true,
				},
			})
		}
		node.logger.Info("env bootstrap completed", "node_id", cfg.NodeID, "admin_user", user, "library_id", libID)
		return nil
	}

	if lock != nil {
		return lock.WithSetupLock(ctx, run)
	}
	return run(ctx)
}
