package blob

import (
	"context"
	"errors"
	"io"
)

// readFallbackStore serves content-addressed reads by checking readFirst
// (e.g., local NVMe scraped artwork) before falling back to primary (e.g.,
// PostgreSQL custom_blobs). Writes, deletes, and walks target primary.
type readFallbackStore struct {
	readFirst Store
	primary   Store
}

// NewReadFallbackStore returns a Store that checks readFirst on Get/Stat before
// falling back to primary. If readFirst is nil, primary is returned unchanged.
func NewReadFallbackStore(readFirst, primary Store) Store {
	if readFirst == nil || readFirst == primary {
		return primary
	}
	return &readFallbackStore{readFirst: readFirst, primary: primary}
}

func (s *readFallbackStore) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	return s.primary.Put(ctx, r)
}

func (s *readFallbackStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if rc, sz, err := s.readFirst.Get(ctx, key); err == nil {
		return rc, sz, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, 0, err
	}
	return s.primary.Get(ctx, key)
}

func (s *readFallbackStore) Stat(ctx context.Context, key string) (BlobInfo, error) {
	if info, err := s.readFirst.Stat(ctx, key); err == nil {
		return info, nil
	} else if !errors.Is(err, ErrNotFound) {
		return BlobInfo{}, err
	}
	return s.primary.Stat(ctx, key)
}

func (s *readFallbackStore) Delete(ctx context.Context, key string) error {
	return s.primary.Delete(ctx, key)
}

func (s *readFallbackStore) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	return s.primary.Walk(ctx, fn)
}
