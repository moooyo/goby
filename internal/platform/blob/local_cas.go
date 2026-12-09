package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LocalCAS is a filesystem-backed content-addressed Store using a 2-level
// sharded directory layout: <root>/<key[0:2]>/<key[2:4]>/<key>.
type LocalCAS struct {
	root         string
	tmpDir       string
	maxBlobBytes int64
	now          func() time.Time
}

var _ Store = (*LocalCAS)(nil)

// NewLocalCAS initializes a LocalCAS rooted at root, creating the root and
// staging (.tmp) directories if they do not yet exist.
func NewLocalCAS(root string, opts ...Option) (*LocalCAS, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("blob: empty root directory")
	}
	cfg := resolveConfig(opts)
	cleanRoot := filepath.Clean(root)
	tmpDir := filepath.Join(cleanRoot, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return nil, fmt.Errorf("blob: create staging dir: %w", err)
	}
	return &LocalCAS{
		root:         cleanRoot,
		tmpDir:       tmpDir,
		maxBlobBytes: cfg.MaxBlobBytes,
		now:          cfg.Now,
	}, nil
}

// Root returns the cleaned root directory path of the LocalCAS store.
func (c *LocalCAS) Root() string {
	return c.root
}

// MaxBlobBytes returns the configured per-blob size limit.
func (c *LocalCAS) MaxBlobBytes() int64 {
	return c.maxBlobBytes
}

func (c *LocalCAS) blobPath(key string) string {
	return filepath.Join(c.root, key[0:2], key[2:4], key)
}

// Put streams r into a staging file under <root>/.tmp, computes its SHA-256 digest
// while enforcing MaxBlobBytes, fsyncs and closes the staging file, and atomically
// renames it into its 2-level sharded path (or drops the staging file if an identical
// blob is already present).
func (c *LocalCAS) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if r == nil {
		return "", 0, errors.New("blob: nil reader")
	}

	tmpFile, err := os.CreateTemp(c.tmpDir, "put-*")
	if err != nil {
		return "", 0, fmt.Errorf("blob: create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	closed := false
	committed := false
	defer func() {
		if !closed {
			_ = tmpFile.Close()
		}
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	written, err := copyWithContextAndLimit(ctx, io.MultiWriter(tmpFile, hasher), r, c.maxBlobBytes)
	if err != nil {
		return "", 0, err
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if err := tmpFile.Sync(); err != nil {
		return "", 0, fmt.Errorf("blob: sync temp file: %w", err)
	}
	closed = true
	if err := tmpFile.Close(); err != nil {
		return "", 0, fmt.Errorf("blob: close temp file: %w", err)
	}

	key := hex.EncodeToString(hasher.Sum(nil))
	dst := c.blobPath(key)

	// Deduplicate if an identical blob already exists, refreshing its mtime so
	// concurrent Mark-and-Sweep GC treats this re-referenced blob as in-flight.
	if fi, err := os.Stat(dst); err == nil && fi.Mode().IsRegular() && fi.Size() == written {
		ts := c.now()
		if err := os.Chtimes(dst, ts, ts); err == nil {
			return key, written, nil
		}
		// If the blob vanished concurrently (e.g., deleted by GC), fall through and commit.
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return "", 0, fmt.Errorf("blob: create shard dir: %w", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return "", 0, fmt.Errorf("blob: commit rename: %w", err)
	}
	committed = true
	return key, written, nil
}

// Get opens the blob identified by key and returns its reader and size in bytes.
func (c *LocalCAS) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if !IsValidKey(key) {
		return nil, 0, ErrInvalidKey
	}

	f, err := os.Open(c.blobPath(key))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, ErrNotFound
	}
	return f, fi.Size(), nil
}

// Stat returns metadata for the blob identified by key.
func (c *LocalCAS) Stat(ctx context.Context, key string) (BlobInfo, error) {
	if err := ctx.Err(); err != nil {
		return BlobInfo{}, err
	}
	if !IsValidKey(key) {
		return BlobInfo{}, ErrInvalidKey
	}

	fi, err := os.Stat(c.blobPath(key))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return BlobInfo{}, ErrNotFound
		}
		return BlobInfo{}, err
	}
	if !fi.Mode().IsRegular() {
		return BlobInfo{}, ErrNotFound
	}
	return BlobInfo{
		Key:     key,
		Size:    fi.Size(),
		ModTime: fi.ModTime().UTC(),
	}, nil
}

// Delete removes the blob identified by key.
func (c *LocalCAS) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsValidKey(key) {
		return ErrInvalidKey
	}
	if err := os.Remove(c.blobPath(key)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// Walk traverses all committed blobs in the sharded directory tree, skipping the
// staging (.tmp) directory and any non-blob files.
func (c *LocalCAS) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return nil
	}

	return filepath.WalkDir(c.root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if path == c.tmpDir {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !IsValidKey(name) || path != c.blobPath(name) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		return fn(BlobInfo{
			Key:     name,
			Size:    fi.Size(),
			ModTime: fi.ModTime().UTC(),
		})
	})
}
