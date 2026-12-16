package adminapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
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
	Libraries     LibraryAdmin
	Logger        *slog.Logger
}

// ApplyEnvBootstrap idempotently creates an initial admin user (and optional
// initial library) when AdminUser and AdminPassword are configured and the
// database has zero users.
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

	processSetupMu.Lock()
	defer processSetupMu.Unlock()

	existing, err := cfg.Identity.HasAnyUser(ctx)
	if err != nil {
		return err
	}
	if existing {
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
		libKind := catalog.LibraryKind(strings.ToLower(strings.TrimSpace(cfg.LibraryKind)))
		if libKind == "" {
			libKind = catalog.LibraryKindMovie
		}
		if libPath == "" {
			if mr := strings.TrimSpace(cfg.MediaRoot); mr != "" {
				libPath = mr
			} else {
				libPath = "/media"
			}
		}
		created, err := cfg.Libraries.CreateLibrary(ctx, CreateLibraryInput{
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
	if _, err := cfg.Identity.CreateUser(ctx, identity.CreateUserInput{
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
		_, _, _ = cfg.Jobs.Enqueue(ctx, jobs.EnqueueRequest{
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
