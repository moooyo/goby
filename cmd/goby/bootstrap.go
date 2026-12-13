package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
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
	rows, err := a.pool.Query(ctx, `
		SELECT l.id, l.name, l.kind, l.storage_uri, l.default_ordering_scheme,
		       COALESCE((SELECT SUM(lic.item_count) FROM library_item_counts lic WHERE lic.library_id = l.id), 0)::int
		FROM libraries l
		WHERE l.deleted_at IS NULL
		ORDER BY l.id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]adminapi.LibrarySummary, 0)
	for rows.Next() {
		var lib adminapi.LibrarySummary
		if err := rows.Scan(&lib.ID, &lib.Name, &lib.Kind, &lib.StorageURI, &lib.DefaultOrderingScheme, &lib.ItemCount); err != nil {
			return nil, err
		}
		out = append(out, lib)
	}
	return out, rows.Err()
}

func (a *pgLibraryAdmin) CreateLibrary(ctx context.Context, input adminapi.CreateLibraryInput) (adminapi.LibrarySummary, error) {
	if a == nil || a.pool == nil {
		return adminapi.LibrarySummary{}, errors.New("library admin: nil pg pool")
	}
	if _, err := resolveStorageDir(a.mediaRoot, input.StorageURI); err != nil {
		return adminapi.LibrarySummary{}, fmt.Errorf("%w: %v", adminapi.ErrInvalidStorageURI, err)
	}
	var lib adminapi.LibrarySummary
	err := a.pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri)
		VALUES ($1, $2, $3)
		RETURNING id, name, kind, storage_uri, default_ordering_scheme`,
		input.Name, input.Kind, input.StorageURI,
	).Scan(&lib.ID, &lib.Name, &lib.Kind, &lib.StorageURI, &lib.DefaultOrderingScheme)
	if err != nil {
		return adminapi.LibrarySummary{}, mapLibraryPGError(err)
	}
	if a.eventBus != nil {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{"library_id": lib.ID})
	}
	return lib, nil
}

func (a *pgLibraryAdmin) UpdateLibrary(ctx context.Context, libraryID int64, input adminapi.UpdateLibraryInput) (adminapi.LibrarySummary, error) {
	if a == nil || a.pool == nil {
		return adminapi.LibrarySummary{}, errors.New("library admin: nil pg pool")
	}
	var lib adminapi.LibrarySummary
	err := a.pool.QueryRow(ctx, `
		UPDATE libraries l
		SET name = COALESCE($2, l.name),
		    default_ordering_scheme = COALESCE($3, l.default_ordering_scheme),
		    updated_at = now()
		WHERE l.id = $1
		  AND l.deleted_at IS NULL
		RETURNING l.id, l.name, l.kind, l.storage_uri, l.default_ordering_scheme,
		          COALESCE((SELECT SUM(lic.item_count) FROM library_item_counts lic WHERE lic.library_id = l.id), 0)::int`,
		libraryID, input.Name, input.DefaultOrderingScheme,
	).Scan(&lib.ID, &lib.Name, &lib.Kind, &lib.StorageURI, &lib.DefaultOrderingScheme, &lib.ItemCount)
	if err != nil {
		return adminapi.LibrarySummary{}, mapLibraryPGError(err)
	}
	if a.eventBus != nil {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{"library_id": lib.ID})
	}
	return lib, nil
}

func (a *pgLibraryAdmin) DeleteLibrary(ctx context.Context, libraryID int64) error {
	if a == nil || a.pool == nil {
		return errors.New("library admin: nil pg pool")
	}
	tag, err := a.pool.Exec(ctx, `DELETE FROM libraries WHERE id = $1`, libraryID)
	if err != nil {
		return mapLibraryPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return adminapi.ErrLibraryNotFound
	}
	if a.eventBus != nil {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
			"library_id": libraryID,
			"deleted":    true,
		})
	}
	return nil
}

func mapLibraryPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return adminapi.ErrLibraryNotFound
	}
	type sqlStater interface {
		SQLState() string
	}
	var st sqlStater
	if errors.As(err, &st) && st.SQLState() == "23505" {
		return adminapi.ErrLibraryConflict
	}
	return err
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
