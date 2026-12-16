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

const (
	// SidecarPGSManifest is the immutable precomputed PGS window manifest sidecar
	// stored alongside an extracted .sup blob (<blobKey>.pgs-manifest.json).
	SidecarPGSManifest = ".pgs-manifest.json"
	// SidecarASSFonts is the immutable precomputed ASS font/codepoint manifest
	// sidecar stored alongside an extracted .ass/.ssa blob (<blobKey>.ass-fonts.json).
	SidecarASSFonts = ".ass-fonts.json"
)

var (
	// ErrNotFound is returned when a requested blob key does not exist.
	ErrNotFound = errors.New("blob: not found")
	// ErrInvalidKey is returned when a key is not a 64-character lowercase SHA-256 hex digest.
	ErrInvalidKey = errors.New("blob: invalid key")
	// ErrTooLarge is returned when a blob stream exceeds the configured MaxBlobBytes limit.
	ErrTooLarge = errors.New("blob: size exceeds limit")
)

// BlobInfo describes a single blob stored in a Store.
type BlobInfo struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// Store persists immutable blobs keyed by lowercase SHA-256 hex digest.
type Store interface {
	Put(ctx context.Context, r io.Reader) (key string, size int64, err error)
	Get(ctx context.Context, key string) (io.ReadCloser, int64, error)
	Stat(ctx context.Context, key string) (BlobInfo, error)
	Delete(ctx context.Context, key string) error
	Walk(ctx context.Context, fn func(BlobInfo) error) error
}

// SidecarStore is an optional extension implemented by local derivative blob
// stores (LocalCAS and MemoryStore) to persist small immutable precomputed
// manifests alongside a content-addressed blob key (e.g. "<key>.pgs-manifest.json").
type SidecarStore interface {
	PutSidecar(ctx context.Context, blobKey, suffix string, data []byte) error
	GetSidecar(ctx context.Context, blobKey, suffix string) ([]byte, error)
}

// RangeOpener is an optional extension allowing callers to read a specific
// byte range [offset, offset+length) directly without scanning preceding bytes.
type RangeOpener interface {
	OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
}

// IsValidSidecarSuffix reports whether suffix is a safe sidecar filename suffix
// (leading '.', 2..64 chars, only lowercase ASCII alphanumeric, '.', '_', '-', no "..").
func IsValidSidecarSuffix(suffix string) bool {
	if len(suffix) < 2 || len(suffix) > 64 || suffix[0] != '.' {
		return false
	}
	prevDot := false
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		isDot := c == '.'
		if isDot && prevDot {
			return false
		}
		prevDot = isDot
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// PutSidecar persists a precomputed manifest sidecar if store implements
// SidecarStore. Returns nil when store does not support sidecars.
func PutSidecar(ctx context.Context, store Store, blobKey, suffix string, data []byte) error {
	if store == nil {
		return nil
	}
	ss, ok := store.(SidecarStore)
	if !ok {
		return nil
	}
	return ss.PutSidecar(ctx, blobKey, suffix, data)
}

// GetSidecar reads a precomputed manifest sidecar if store implements
// SidecarStore, returning ErrNotFound when unsupported or absent.
func GetSidecar(ctx context.Context, store Store, blobKey, suffix string) ([]byte, error) {
	if store == nil {
		return nil, ErrNotFound
	}
	ss, ok := store.(SidecarStore)
	if !ok {
		return nil, ErrNotFound
	}
	return ss.GetSidecar(ctx, blobKey, suffix)
}

// Config holds optional settings for Store implementations.
type Config struct {
	MaxBlobBytes int64
	Now          func() time.Time
}

// Option customizes a Store implementation.
type Option func(*Config)

// WithMaxBlobBytes sets the maximum allowed blob size in bytes.
func WithMaxBlobBytes(maxBytes int64) Option {
	return func(cfg *Config) {
		cfg.MaxBlobBytes = maxBytes
	}
}

// WithClock overrides the time source used by a Store.
func WithClock(now func() time.Time) Option {
	return func(cfg *Config) {
		cfg.Now = now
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
