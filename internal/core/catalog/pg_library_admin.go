package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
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
	AutoPosterEnabled     bool
	AutoPreviewEnabled    bool
	ItemCount             int
}

// CreateLibraryRecordParams specifies fields for creating a media library row.
type CreateLibraryRecordParams struct {
	Name               string
	Kind               string
	StorageURI         string
	AutoPosterEnabled  bool
	AutoPreviewEnabled bool
}

// UpdateLibraryRecordParams specifies mutable fields for updating a media library row.
type UpdateLibraryRecordParams struct {
	Name                  *string
	DefaultOrderingScheme *string
	AutoPosterEnabled     *bool
	AutoPreviewEnabled    *bool
}

// LibraryAdminStore abstracts administrative media library CRUD persistence.
// Satisfied by *PGRepository.
type LibraryAdminStore interface {
	ListLibraryAdminRecords(ctx context.Context) ([]LibraryAdminRecord, error)
	CreateLibraryRecord(ctx context.Context, params CreateLibraryRecordParams) (LibraryAdminRecord, error)
	UpdateLibraryRecord(ctx context.Context, libraryID int64, params UpdateLibraryRecordParams) (LibraryAdminRecord, error)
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
		       l.auto_poster_enabled, l.auto_preview_enabled,
		       (SELECT COUNT(*)::int FROM catalog_items ci WHERE ci.library_id = l.id AND ci.deleted_at IS NULL)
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
		if err := rows.Scan(
			&rec.ID, &rec.Name, &rec.Kind, &rec.StorageURI, &rec.DefaultOrderingScheme,
			&rec.AutoPosterEnabled, &rec.AutoPreviewEnabled, &rec.ItemCount,
		); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// CreateLibraryRecord inserts a new media library row inside a transaction.
func (r *PGRepository) CreateLibraryRecord(ctx context.Context, params CreateLibraryRecordParams) (LibraryAdminRecord, error) {
	if err := r.ensurePool(); err != nil {
		return LibraryAdminRecord{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return LibraryAdminRecord{}, fmt.Errorf("catalog: begin create library tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	autoPoster := params.AutoPosterEnabled && params.Kind != string(LibraryKindMusic)
	autoPreview := params.AutoPreviewEnabled && params.Kind != string(LibraryKindMusic)

	var rec LibraryAdminRecord
	err = tx.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri, auto_poster_enabled, auto_preview_enabled)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, name, kind, storage_uri, default_ordering_scheme, auto_poster_enabled, auto_preview_enabled`,
		params.Name, params.Kind, params.StorageURI, autoPoster, autoPreview,
	).Scan(
		&rec.ID, &rec.Name, &rec.Kind, &rec.StorageURI, &rec.DefaultOrderingScheme,
		&rec.AutoPosterEnabled, &rec.AutoPreviewEnabled,
	)
	if err != nil {
		return LibraryAdminRecord{}, mapLibraryAdminPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return LibraryAdminRecord{}, mapLibraryAdminPGError(err)
	}
	return rec, nil
}

// UpdateLibraryRecord updates mutable attributes on an active media library.
// Neither name, ordering scheme, nor auto-media toggles are indexed in search.Document,
// so catalog_items.search_updated_at is intentionally left untouched.
func (r *PGRepository) UpdateLibraryRecord(ctx context.Context, libraryID int64, params UpdateLibraryRecordParams) (LibraryAdminRecord, error) {
	if err := r.ensurePool(); err != nil {
		return LibraryAdminRecord{}, err
	}
	var rec LibraryAdminRecord
	err := r.pool.QueryRow(ctx, `
		UPDATE libraries l
		SET name = COALESCE($2, l.name),
		    default_ordering_scheme = COALESCE($3, l.default_ordering_scheme),
		    auto_poster_enabled = CASE WHEN l.kind = 'music' THEN FALSE ELSE COALESCE($4, l.auto_poster_enabled) END,
		    auto_preview_enabled = CASE WHEN l.kind = 'music' THEN FALSE ELSE COALESCE($5, l.auto_preview_enabled) END,
		    updated_at = now()
		WHERE l.id = $1
		  AND l.deleted_at IS NULL
		RETURNING l.id, l.name, l.kind, l.storage_uri, l.default_ordering_scheme,
		          l.auto_poster_enabled, l.auto_preview_enabled,
		          (SELECT COUNT(*)::int FROM catalog_items ci WHERE ci.library_id = l.id AND ci.deleted_at IS NULL)`,
		libraryID, params.Name, params.DefaultOrderingScheme, params.AutoPosterEnabled, params.AutoPreviewEnabled,
	).Scan(
		&rec.ID, &rec.Name, &rec.Kind, &rec.StorageURI, &rec.DefaultOrderingScheme,
		&rec.AutoPosterEnabled, &rec.AutoPreviewEnabled, &rec.ItemCount,
	)
	if err != nil {
		return LibraryAdminRecord{}, mapLibraryAdminPGError(err)
	}
	return rec, nil
}

// DeleteLibraryRecord deletes a media library by ID using the background
// maintenance pool when configured so cascading deletes do not starve foreground queries.
func (r *PGRepository) DeleteLibraryRecord(ctx context.Context, libraryID int64) error {
	pool := r.maintenancePool()
	if pool == nil {
		return errors.New("catalog: nil pg pool")
	}
	tx, err := pool.Begin(ctx)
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
