package blob

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGLiveBlobKeysQuery selects every live CAS blob key referenced across
// PostgreSQL metadata, stream, attachment, index, entity, collection, and
// completed metadata export job tables.
const PGLiveBlobKeysQuery = `
	SELECT key FROM (
		SELECT value AS key FROM catalog_metadata, jsonb_each_text(artwork)
		UNION
		SELECT blob_key AS key FROM media_streams WHERE blob_key <> ''
		UNION
		SELECT blob_key AS key FROM media_attachments WHERE blob_key <> ''
		UNION
		SELECT index_blob_key AS key FROM media_assets WHERE index_blob_key <> ''
		UNION
		SELECT image_blob_key AS key FROM entities WHERE image_blob_key <> ''
		UNION
		SELECT poster_blob_key AS key FROM collections WHERE poster_blob_key <> ''
		UNION
		SELECT payload->>'blob_key' AS key FROM jobs
		WHERE kind = 'metadata_export' AND state = 'done' AND COALESCE(payload->>'blob_key', '') <> ''
	) refs
	WHERE key <> ''
`

type pgRowQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// ListPGLiveBlobKeys returns the set of valid CAS blob keys currently
// referenced by live PostgreSQL rows.
func ListPGLiveBlobKeys(ctx context.Context, pool *pgxpool.Pool) (map[string]struct{}, error) {
	if pool == nil {
		return nil, errors.New("blob: nil pg pool")
	}
	return listPGLiveBlobKeys(ctx, pool)
}

// ListPGLiveBlobKeysTx returns the set of valid CAS blob keys referenced within
// the caller's PostgreSQL transaction (for example a REPEATABLE READ backup
// snapshot).
func ListPGLiveBlobKeysTx(ctx context.Context, tx pgx.Tx) (map[string]struct{}, error) {
	if tx == nil {
		return nil, errors.New("blob: nil pg tx")
	}
	return listPGLiveBlobKeys(ctx, tx)
}

func listPGLiveBlobKeys(ctx context.Context, q pgRowQuerier) (map[string]struct{}, error) {
	rows, err := q.Query(ctx, PGLiveBlobKeysQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	live := make(map[string]struct{})
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		if IsValidKey(key) {
			live[key] = struct{}{}
		}
	}
	return live, rows.Err()
}
