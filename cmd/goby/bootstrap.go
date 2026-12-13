package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
)

const pgSetupAdvisoryLockKey int64 = 0x676f6279_73657475 // "gobysetu"

// pgSetupLock serializes first-run initialization across homogeneous goby
// replicas using a PostgreSQL session advisory lock on a direct session-mode
// connection (pools.Direct, falling back to pools.Background in tests).
type pgSetupLock struct {
	pool *pgxpool.Pool
}

func newPGSetupLock(pools *pg.Pools) *pgSetupLock {
	return &pgSetupLock{pool: pools.DirectPool()}
}

func (l *pgSetupLock) WithSetupLock(ctx context.Context, fn func(context.Context) error) error {
	if l == nil || l.pool == nil {
		return fn(ctx)
	}
	conn, err := l.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("setup lock acquire: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", pgSetupAdvisoryLockKey); err != nil {
		return fmt.Errorf("setup advisory lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", pgSetupAdvisoryLockKey)
	}()
	return fn(ctx)
}

// pgLibraryAdmin implements adminapi.LibraryAdmin against PostgreSQL 17.
type pgLibraryAdmin struct {
	pool      *pgxpool.Pool
	eventBus  bus.Bus
	mediaRoot string
}

func (a *pgLibraryAdmin) ListLibraries(ctx context.Context) ([]adminapi.LibrarySummary, error) {
	if a == nil || a.pool == nil {
		return nil, errors.New("library admin: nil pg pool")
	}
	records, err := catalog.NewPGRepository(a.pool).ListLibraryAdminRecords(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]adminapi.LibrarySummary, 0, len(records))
	for _, rec := range records {
		out = append(out, librarySummaryFromRecord(rec))
	}
	return out, nil
}

func (a *pgLibraryAdmin) CreateLibrary(ctx context.Context, input adminapi.CreateLibraryInput) (adminapi.LibrarySummary, error) {
	if a == nil || a.pool == nil {
		return adminapi.LibrarySummary{}, errors.New("library admin: nil pg pool")
	}
	if _, err := storage.ResolveStorageDir(a.mediaRoot, input.StorageURI); err != nil {
		return adminapi.LibrarySummary{}, fmt.Errorf("%w: %v", adminapi.ErrInvalidStorageURI, err)
	}
	rec, err := catalog.NewPGRepository(a.pool).CreateLibraryRecord(ctx, input.Name, input.Kind, input.StorageURI)
	if err != nil {
		return adminapi.LibrarySummary{}, mapLibraryAdminError(err)
	}
	lib := librarySummaryFromRecord(rec)
	if a.eventBus != nil {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{"library_id": lib.ID})
	}
	return lib, nil
}

func (a *pgLibraryAdmin) UpdateLibrary(ctx context.Context, libraryID int64, input adminapi.UpdateLibraryInput) (adminapi.LibrarySummary, error) {
	if a == nil || a.pool == nil {
		return adminapi.LibrarySummary{}, errors.New("library admin: nil pg pool")
	}
	rec, err := catalog.NewPGRepository(a.pool).UpdateLibraryRecord(ctx, libraryID, input.Name, input.DefaultOrderingScheme)
	if err != nil {
		return adminapi.LibrarySummary{}, mapLibraryAdminError(err)
	}
	lib := librarySummaryFromRecord(rec)
	if a.eventBus != nil {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{"library_id": lib.ID})
	}
	return lib, nil
}

func (a *pgLibraryAdmin) DeleteLibrary(ctx context.Context, libraryID int64) error {
	if a == nil || a.pool == nil {
		return errors.New("library admin: nil pg pool")
	}
	if err := catalog.NewPGRepository(a.pool).DeleteLibraryRecord(ctx, libraryID); err != nil {
		return mapLibraryAdminError(err)
	}
	if a.eventBus != nil {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
			"library_id": libraryID,
			"deleted":    true,
		})
	}
	return nil
}

func librarySummaryFromRecord(rec catalog.LibraryAdminRecord) adminapi.LibrarySummary {
	return adminapi.LibrarySummary{
		ID:                    rec.ID,
		Name:                  rec.Name,
		Kind:                  rec.Kind,
		StorageURI:            rec.StorageURI,
		DefaultOrderingScheme: rec.DefaultOrderingScheme,
		ItemCount:             rec.ItemCount,
	}
}

func mapLibraryAdminError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, catalog.ErrLibraryNotFound):
		return adminapi.ErrLibraryNotFound
	case errors.Is(err, catalog.ErrLibraryNameConflict):
		return adminapi.ErrLibraryConflict
	default:
		return err
	}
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
