package blob

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

// DefaultMaxBlobBytes is the default per-blob size cap (128 MiB).
const DefaultMaxBlobBytes int64 = 128 << 20

// DefaultGCPinTTL is the default crash-safe lease duration for blob GC pins
// (e.g. protecting referenced blobs across backup snapshot release and export).
const DefaultGCPinTTL = 4 * time.Hour

var (
	// ErrNotFound is returned when a requested blob key does not exist.
	ErrNotFound = errors.New("blob: not found")
	// ErrInvalidKey is returned when a key is not a 64-character lowercase SHA-256 hex digest.
	ErrInvalidKey = errors.New("blob: invalid key")
	// ErrTooLarge is returned when a blob stream exceeds the configured MaxBlobBytes limit.
	ErrTooLarge = errors.New("blob: size exceeds limit")
)

// BlobInfo describes a single content-addressed blob stored in a Store.
type BlobInfo struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// Store persists immutable content-addressed blobs keyed by lowercase SHA-256 hex digest.
type Store interface {
	// Put streams r into the store, computes its SHA-256 hex key, deduplicates identical
	// content, and commits atomically before returning.
	Put(ctx context.Context, r io.Reader) (key string, size int64, err error)
	// Get opens a blob for reading and returns its reader and byte size.
	Get(ctx context.Context, key string) (io.ReadCloser, int64, error)
	// Stat returns metadata for a single blob.
	Stat(ctx context.Context, key string) (BlobInfo, error)
	// Delete removes a single blob by key.
	Delete(ctx context.Context, key string) error
	// Walk visits every committed blob in the store until fn returns a non-nil error.
	Walk(ctx context.Context, fn func(BlobInfo) error) error
}

// ConditionalDeleter is an optional extension of Store that deletes a blob only if
// its current modification time is strictly before cutoff.
//
// Return semantics:
//   - (true, nil): blob existed with ModTime < cutoff and was deleted.
//   - (false, nil): blob exists with ModTime >= cutoff (retained due to concurrent refresh).
//   - (false, ErrNotFound): blob no longer exists.
type ConditionalDeleter interface {
	DeleteIfOlderThan(ctx context.Context, key string, cutoff time.Time) (deleted bool, err error)
}

// GCPinHandle releases a previously registered set of GC-pinned blob keys.
type GCPinHandle interface {
	Release(ctx context.Context) error
}

// GCPinner is an optional extension of Store that pins referenced blob keys
// against concurrent MarkAndSweep reclamation until Released or until TTL
// expires (providing crash-safe automatic cleanup if the pinning process exits
// unexpectedly).
type GCPinner interface {
	PinKeys(ctx context.Context, keys []string, ttl time.Duration) (GCPinHandle, error)
	PinnedKeys(ctx context.Context, now time.Time) (map[string]struct{}, error)
}

// conditionalPinDeleter is an internal extension allowing stores to atomically
// re-verify both modification time and active GC pins under their delete lock.
type conditionalPinDeleter interface {
	deleteIfOlderThanAndUnpinned(ctx context.Context, key string, cutoff, now time.Time) (deleted bool, pinned bool, err error)
}

// Config holds optional settings for Store implementations.
type Config struct {
	// MaxBlobBytes bounds the maximum size accepted by Put.
	// Defaults to DefaultMaxBlobBytes (128 MiB) when <= 0.
	MaxBlobBytes int64
	// Now returns the current wall clock time. Defaults to time.Now when nil.
	Now func() time.Time
	// S3RefreshAge overrides the age threshold after which S3Store.Put re-uploads
	// deduplicated blobs to refresh LastModified for concurrent GC safety.
	// Defaults to defaultS3RefreshAge (12h, well below the 24h minimum GC grace
	// period) when <= 0.
	S3RefreshAge time.Duration
	// MinGracePeriod overrides the minimum MarkAndSweep grace period floor
	// enforced by LocalCAS (defaults to 1h when unset). Setting <= 0 via
	// WithMinGracePeriod disables the floor for fast unit tests.
	MinGracePeriod    time.Duration
	minGracePeriodSet bool
}

// Option customizes a Store implementation.
type Option func(*Config)

// WithMaxBlobBytes sets the maximum allowed blob size in bytes.
func WithMaxBlobBytes(maxBytes int64) Option {
	return func(cfg *Config) {
		cfg.MaxBlobBytes = maxBytes
	}
}

// WithClock overrides the time source used by a Store (primarily for deterministic tests).
func WithClock(now func() time.Time) Option {
	return func(cfg *Config) {
		cfg.Now = now
	}
}

// WithS3RefreshAge sets the deduplication refresh window for S3Store.
func WithS3RefreshAge(d time.Duration) Option {
	return func(cfg *Config) {
		cfg.S3RefreshAge = d
	}
}

// WithMinGracePeriod sets the minimum GC grace period floor for LocalCAS.
// Passing d <= 0 explicitly disables the floor (intended only for fast unit tests).
func WithMinGracePeriod(d time.Duration) Option {
	return func(cfg *Config) {
		if d < 0 {
			d = 0
		}
		cfg.MinGracePeriod = d
		cfg.minGracePeriodSet = true
	}
}

func resolveConfig(opts []Option) Config {
	cfg := Config{
		MaxBlobBytes: DefaultMaxBlobBytes,
		Now:          time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.MaxBlobBytes <= 0 {
		cfg.MaxBlobBytes = DefaultMaxBlobBytes
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

// IsValidKey reports whether key is an exact 64-character lowercase hexadecimal SHA-256 digest.
func IsValidKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := key[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

// copyWithContextAndLimit copies src into dst while checking ctx cancellation and
// enforcing a hard maxBytes ceiling.
func copyWithContextAndLimit(ctx context.Context, dst io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	buf := *bufPtr
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if int64(n) > maxBytes-total {
				return total, ErrTooLarge
			}
			nw, werr := dst.Write(buf[:n])
			total += int64(nw)
			if werr != nil {
				return total, werr
			}
			if nw != n {
				return total, io.ErrShortWrite
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return total, nil
			}
			return total, rerr
		}
	}
}
