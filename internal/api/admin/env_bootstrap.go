package adminapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
)

// EnvBootstrapConfig specifies optional first-run admin user and initial
// library parameters driven by environment variables.
type EnvBootstrapConfig struct {
	NodeID        string
	AdminUser     string
	AdminPassword string
	LibraryName   string
	LibraryKind   string
	LibraryPath   string
	MediaRoot     string
	Identity      *identity.Service
	Jobs          *jobs.Runner
	Lock          SetupLock
	Libraries     LibraryAdmin
	Logger        *slog.Logger
}

// ApplyEnvBootstrap idempotently creates an initial admin user (and optional
// initial library) when AdminUser and AdminPassword are configured and the
// database has zero users. Safe under concurrent multi-replica startup.
func ApplyEnvBootstrap(ctx context.Context, cfg EnvBootstrapConfig) error {
	user := strings.TrimSpace(cfg.AdminUser)
	pass := cfg.AdminPassword
	if user == "" || pass == "" {
		return nil
	}
	if len(pass) < 8 {
		return errors.New("goby: GOBY_BOOTSTRAP_ADMIN_PASSWORD must be at least 8 characters")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}

	run := func(lockCtx context.Context) error {
		existing, err := cfg.Identity.ListUsers(lockCtx)
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			return nil
		}

		var allowedLibs []int64
		var libID int64
		libName := strings.TrimSpace(cfg.LibraryName)
		libPath := strings.TrimSpace(cfg.LibraryPath)
		if (libName != "" || libPath != "") && cfg.Libraries != nil {
			if libName == "" {
				libName = "Movies"
			}
			libKind := strings.ToLower(strings.TrimSpace(cfg.LibraryKind))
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
			created, err := cfg.Libraries.CreateLibrary(lockCtx, CreateLibraryInput{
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
		if _, err := cfg.Identity.CreateUser(lockCtx, identity.CreateUserInput{
			Username:         user,
			Password:         pass,
			Role:             identity.RoleAdmin,
			AllowTranscode:   &allowTranscode,
			AllowDownload:    true,
			AllowedLibraries: allowedLibs,
		}); err != nil {
			return err
		}

		if libID > 0 && cfg.Jobs != nil {
			_, _, _ = cfg.Jobs.Enqueue(lockCtx, jobs.EnqueueRequest{
				Kind:        jobs.KindLibraryScan,
				ResourceKey: fmt.Sprintf("library:%d", libID),
				Priority:    50,
				Payload: map[string]any{
					"library_id": libID,
					"force":      true,
				},
			})
		}
		logger.Info("env bootstrap completed", "node_id", cfg.NodeID, "admin_user", user, "library_id", libID)
		return nil
	}

	if cfg.Lock != nil {
		return cfg.Lock.WithSetupLock(ctx, run)
	}
	return run(ctx)
}
