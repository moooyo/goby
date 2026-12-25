package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGCustomBlobStore persists small irreplaceable curated assets (user-uploaded
// posters, backdrops, avatars, manual metadata overrides) directly in the
// PostgreSQL TOAST table custom_blobs so pgBackRest / pg_dump captures 100% of
// authoritative state with zero separate CAS GC.
type PGCustomBlobStore struct {
	readPool     *pgxpool.Pool
	writePool    *pgxpool.Pool
	maxBlobBytes int64
}

var _ Store = (*PGCustomBlobStore)(nil)

// NewPGCustomBlobStore returns a PostgreSQL TOAST store for small curated blobs
// using pool for both reads and writes/GC.
func NewPGCustomBlobStore(pool *pgxpool.Pool, opts ...Option) *PGCustomBlobStore {
	return NewPGCustomBlobStoreWithPools(pool, pool, opts...)
}

// NewPGCustomBlobStoreWithPools separates user-facing foreground reads
// (Get/Stat via readPool) from background writes and GC scans (Put/Delete/Walk
// via writePool), falling back cleanly when only one pool is provided.
func NewPGCustomBlobStoreWithPools(readPool, writePool *pgxpool.Pool, opts ...Option) *PGCustomBlobStore {
	cfg := resolveConfig(opts)
	if readPool == nil {
		readPool = writePool
	}
	if writePool == nil {
		writePool = readPool
	}
	return &PGCustomBlobStore{
		readPool:     readPool,
		writePool:    writePool,
		maxBlobBytes: cfg.MaxBlobBytes,
	}
}

func (s *PGCustomBlobStore) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if r == nil {
		return "", 0, io.ErrUnexpectedEOF
	}
	if s == nil || s.writePool == nil {
		return "", 0, errors.New("blob: nil pg pool")
	}
	var buf bytes.Buffer
	h := sha256.New()
	n, err := copyWithContextAndLimit(ctx, io.MultiWriter(&buf, h), r, s.maxBlobBytes)
	if err != nil {
		return "", 0, err
	}
	data := buf.Bytes()
	if data == nil {
		data = []byte{}
	}
	key := hex.EncodeToString(h.Sum(nil))
	if _, err := s.writePool.Exec(ctx, `
		INSERT INTO custom_blobs (key, data, size_bytes, updated_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (key) DO UPDATE SET updated_at = now()`,
		key, data, n,
	); err != nil {
		return "", 0, err
	}
	return key, n, nil
}

func (s *PGCustomBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if !IsValidKey(key) {
		return nil, 0, ErrInvalidKey
	}
	if s == nil || s.readPool == nil {
		return nil, 0, errors.New("blob: nil pg pool")
	}
	var data []byte
	err := s.readPool.QueryRow(ctx, `SELECT data FROM custom_blobs WHERE key = $1`, key).Scan(&data)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, err
	}
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

func (s *PGCustomBlobStore) Stat(ctx context.Context, key string) (BlobInfo, error) {
	if err := ctx.Err(); err != nil {
		return BlobInfo{}, err
	}
	if !IsValidKey(key) {
		return BlobInfo{}, ErrInvalidKey
	}
	if s == nil || s.readPool == nil {
		return BlobInfo{}, errors.New("blob: nil pg pool")
	}
	var (
		size    int64
		modTime time.Time
	)
	err := s.readPool.QueryRow(ctx, `SELECT size_bytes, updated_at FROM custom_blobs WHERE key = $1`, key).Scan(&size, &modTime)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return BlobInfo{}, ErrNotFound
		}
		return BlobInfo{}, err
	}
	return BlobInfo{Key: key, Size: size, ModTime: modTime.UTC()}, nil
}

func (s *PGCustomBlobStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsValidKey(key) {
		return ErrInvalidKey
	}
	if s == nil || s.writePool == nil {
		return errors.New("blob: nil pg pool")
	}
	tag, err := s.writePool.Exec(ctx, `DELETE FROM custom_blobs WHERE key = $1`, key)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PGCustomBlobStore) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return nil
	}
	if s == nil || s.writePool == nil {
		return errors.New("blob: nil pg pool")
	}
	rows, err := s.writePool.Query(ctx, `SELECT key, size_bytes, updated_at FROM custom_blobs ORDER BY key ASC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var info BlobInfo
		if err := rows.Scan(&info.Key, &info.Size, &info.ModTime); err != nil {
			return err
		}
		info.ModTime = info.ModTime.UTC()
		if err := fn(info); err != nil {
			return err
		}
	}
	return rows.Err()
}
