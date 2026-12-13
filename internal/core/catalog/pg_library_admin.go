package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/platform/pg"
)

var (
	// ErrLibraryNotFound indicates the target library does not exist or is soft-deleted.
	ErrLibraryNotFound = errors.New("catalog: library not found")
	// ErrLibraryNameConflict indicates a library with the requested name already exists.
	ErrLibraryNameConflict = errors.New("catalog: library already exists")
)

// LibraryAdminRecord holds administrative library fields persisted in PostgreSQL.
type LibraryAdminRecord struct {
	ID                    int64
	Name                  string
	Kind                  string
	StorageURI            string
	DefaultOrderingScheme string
	ItemCount             int
}

// LibraryAdminStore abstracts administrative media library CRUD persistence.
// Satisfied by *PGRepository.
type LibraryAdminStore interface {
	ListLibraryAdminRecords(ctx context.Context) ([]LibraryAdminRecord, error)
	CreateLibraryRecord(ctx context.Context, name, kind, storageURI string) (LibraryAdminRecord, error)
	UpdateLibraryRecord(ctx context.Context, libraryID int64, name, defaultOrderingScheme *string) (LibraryAdminRecord, error)
	DeleteLibraryRecord(ctx context.Context, libraryID int64) error
}

var _ LibraryAdminStore = (*PGRepository)(nil)

// ListLibraryAdminRecords returns all active libraries with their summed item counts.
func (r *PGRepository) ListLibraryAdminRecords(ctx context.Context) ([]LibraryAdminRecord, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	rows, err := r.pool.Query(ctx, `
		SELECT l.id, l.name, l.kind, l.storage_uri, l.default_ordering_scheme,
		       COALESCE((SELECT SUM(lic.item_count) FROM library_item_counts lic WHERE lic.library_id = l.id), 0)::int
		FROM libraries l
		WHERE l.deleted_at IS NULL
		ORDER BY l.id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]LibraryAdminRecord, 0)
	for rows.Next() {
		var rec LibraryAdminRecord
		if err := rows.Scan(&rec.ID, &rec.Name, &rec.Kind, &rec.StorageURI, &rec.DefaultOrderingScheme, &rec.ItemCount); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// CreateLibraryRecord inserts a new media library row inside a transaction and
// records a SearchOutboxInvalidate (op=5) entry so all nodes refresh library views.
func (r *PGRepository) CreateLibraryRecord(ctx context.Context, name, kind, storageURI string) (LibraryAdminRecord, error) {
	if err := r.ensurePool(); err != nil {
		return LibraryAdminRecord{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return LibraryAdminRecord{}, fmt.Errorf("catalog: begin create library tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var rec LibraryAdminRecord
	err = tx.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri)
		VALUES ($1, $2, $3)
		RETURNING id, name, kind, storage_uri, default_ordering_scheme`,
		name, kind, storageURI,
	).Scan(&rec.ID, &rec.Name, &rec.Kind, &rec.StorageURI, &rec.DefaultOrderingScheme)
	if err != nil {
		return LibraryAdminRecord{}, mapLibraryAdminPGError(err)
	}
	if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{
		Op:        pg.SearchOutboxInvalidate,
		LibraryID: rec.ID,
	}); err != nil {
		return LibraryAdminRecord{}, fmt.Errorf("catalog: record create library outbox: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return LibraryAdminRecord{}, mapLibraryAdminPGError(err)
	}
	return rec, nil
}

// UpdateLibraryRecord updates mutable attributes on an active media library
// inside a transaction and emits SearchOutboxReindexLibrary (op=4) when
// default_ordering_scheme changes, or SearchOutboxInvalidate (op=5) otherwise.
func (r *PGRepository) UpdateLibraryRecord(ctx context.Context, libraryID int64, name, defaultOrderingScheme *string) (LibraryAdminRecord, error) {
	if err := r.ensurePool(); err != nil {
		return LibraryAdminRecord{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return LibraryAdminRecord{}, fmt.Errorf("catalog: begin update library tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		rec       LibraryAdminRecord
		oldScheme string
	)
	err = tx.QueryRow(ctx, `
		WITH old AS (
			SELECT id, default_ordering_scheme
			FROM libraries
			WHERE id = $1
			  AND deleted_at IS NULL
			FOR UPDATE
		)
		UPDATE libraries l
		SET name = COALESCE($2, l.name),
		    default_ordering_scheme = COALESCE($3, l.default_ordering_scheme),
		    updated_at = now()
		FROM old
		WHERE l.id = old.id
		RETURNING l.id, l.name, l.kind, l.storage_uri, l.default_ordering_scheme,
		          old.default_ordering_scheme,
		          COALESCE((SELECT SUM(lic.item_count) FROM library_item_counts lic WHERE lic.library_id = l.id), 0)::int`,
		libraryID, name, defaultOrderingScheme,
	).Scan(&rec.ID, &rec.Name, &rec.Kind, &rec.StorageURI, &rec.DefaultOrderingScheme, &oldScheme, &rec.ItemCount)
	if err != nil {
		return LibraryAdminRecord{}, mapLibraryAdminPGError(err)
	}
	outboxOp := pg.SearchOutboxInvalidate
	if oldScheme != rec.DefaultOrderingScheme {
		outboxOp = pg.SearchOutboxReindexLibrary
	}
	if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{
		Op:        outboxOp,
		LibraryID: rec.ID,
	}); err != nil {
		return LibraryAdminRecord{}, fmt.Errorf("catalog: record update library outbox: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return LibraryAdminRecord{}, mapLibraryAdminPGError(err)
	}
	return rec, nil
}

// DeleteLibraryRecord deletes a media library by ID inside a transaction and
// emits SearchOutboxDeleteLibrary (op=3) so all nodes evict Tantivy docs and
// local library caches.
func (r *PGRepository) DeleteLibraryRecord(ctx context.Context, libraryID int64) error {
	if err := r.ensurePool(); err != nil {
		return err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("catalog: begin delete library tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `DELETE FROM libraries WHERE id = $1`, libraryID)
	if err != nil {
		return mapLibraryAdminPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLibraryNotFound
	}
	if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxDeleteLibrary, libraryID, nil); err != nil {
		return fmt.Errorf("catalog: record library delete outbox: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return mapLibraryAdminPGError(err)
	}
	return nil
}

func mapLibraryAdminPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLibraryNotFound
	}
	type sqlStater interface {
		SQLState() string
	}
	var st sqlStater
	if errors.As(err, &st) && st.SQLState() == "23505" {
		return ErrLibraryNameConflict
	}
	return err
}
