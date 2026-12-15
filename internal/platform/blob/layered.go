package blob

import (
	"context"
	"errors"
	"io"
)

// LayeredStore implements Store across a primary store (writes and primary reads)
// and an optional fallback store (secondary reads when primary returns ErrNotFound).
//
// In split persistence mode, primary is the authoritative PostgreSQL custom_blobs
// store and fallback is the local disposable NVMe derivative directory store.
type LayeredStore struct {
	primary  Store
	fallback Store
}

var _ Store = (*LayeredStore)(nil)

// NewLayeredStore wraps primary (writes and primary reads) and fallback (secondary
// reads when primary returns ErrNotFound).
func NewLayeredStore(primary, fallback Store) *LayeredStore {
	return &LayeredStore{
		primary:  primary,
		fallback: fallback,
	}
}

// Put writes r to the primary store.
func (s *LayeredStore) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if s == nil || s.primary == nil {
		return "", 0, errors.New("blob: nil primary store")
	}
	return s.primary.Put(ctx, r)
}

// Get reads key from primary, falling back to fallback on ErrNotFound.
func (s *LayeredStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if !IsValidKey(key) {
		return nil, 0, ErrInvalidKey
	}
	if s == nil {
		return nil, 0, ErrNotFound
	}
	if s.primary != nil {
		rc, size, err := s.primary.Get(ctx, key)
		if err == nil || !errors.Is(err, ErrNotFound) || s.fallback == nil {
			return rc, size, err
		}
	}
	if s.fallback != nil {
		return s.fallback.Get(ctx, key)
	}
	return nil, 0, ErrNotFound
}

// Stat queries primary for key, falling back to fallback on ErrNotFound.
func (s *LayeredStore) Stat(ctx context.Context, key string) (BlobInfo, error) {
	if err := ctx.Err(); err != nil {
		return BlobInfo{}, err
	}
	if !IsValidKey(key) {
		return BlobInfo{}, ErrInvalidKey
	}
	if s == nil {
		return BlobInfo{}, ErrNotFound
	}
	if s.primary != nil {
		info, err := s.primary.Stat(ctx, key)
		if err == nil || !errors.Is(err, ErrNotFound) || s.fallback == nil {
			return info, err
		}
	}
	if s.fallback != nil {
		return s.fallback.Stat(ctx, key)
	}
	return BlobInfo{}, ErrNotFound
}

// Delete removes key from primary; if primary returns ErrNotFound and fallback
// is configured, Delete removes key from fallback.
func (s *LayeredStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsValidKey(key) {
		return ErrInvalidKey
	}
	if s == nil {
		return ErrNotFound
	}
	if s.primary != nil {
		err := s.primary.Delete(ctx, key)
		if err == nil || !errors.Is(err, ErrNotFound) || s.fallback == nil {
			return err
		}
	}
	if s.fallback != nil {
		return s.fallback.Delete(ctx, key)
	}
	return ErrNotFound
}

// Walk visits all blobs in primary followed by deduplicated blobs from fallback.
func (s *LayeredStore) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || fn == nil {
		return nil
	}
	seen := make(map[string]struct{})
	if s.primary != nil {
		if err := s.primary.Walk(ctx, func(info BlobInfo) error {
			seen[info.Key] = struct{}{}
			return fn(info)
		}); err != nil {
			return err
		}
	}
	if s.fallback != nil {
		if err := s.fallback.Walk(ctx, func(info BlobInfo) error {
			if _, dup := seen[info.Key]; dup {
				return nil
			}
			seen[info.Key] = struct{}{}
			return fn(info)
		}); err != nil {
			return err
		}
	}
	return nil
}
