package blob

import (
	"bytes"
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
	"sync"
	"time"
)

const (
	defaultLocalCASTmpSweepAge = 1 * time.Hour
	// duplicatePutTouchThreshold avoids NVMe inode mtime writes on warm duplicate
	// puts during ingest bursts while still refreshing old re-referenced blobs well
	// ahead of the 24h GC MinAge grace window.
	duplicatePutTouchThreshold = 1 * time.Hour
)

// LocalCAS is the local disposable NVMe derivative directory store, sharded as
// <root>/<key[0:2]>/<key[2:4]>/<key>. The caller decides whether the store holds
// rebuildable derivatives or persistent originals.
type LocalCAS struct {
	root         string
	tmpDir       string
	maxBlobBytes int64
	now          func() time.Time
	shardMu      [256]sync.Mutex
}

var (
	_ Store        = (*LocalCAS)(nil)
	_ SidecarStore = (*LocalCAS)(nil)
	_ RangeOpener  = (*LocalCAS)(nil)
)

type sectionFileReadCloser struct {
	*io.SectionReader
	f *os.File
}

func (s *sectionFileReadCloser) Close() error {
	if s == nil || s.f == nil {
		return nil
	}
	return s.f.Close()
}

// NewLocalCAS initializes a local content-addressed store rooted at root.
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
	_, _ = sweepStaleTempFiles(context.Background(), tmpDir, cfg.Now().UTC().Add(-defaultLocalCASTmpSweepAge))
	return &LocalCAS{
		root:         cleanRoot,
		tmpDir:       tmpDir,
		maxBlobBytes: cfg.MaxBlobBytes,
		now:          cfg.Now,
	}, nil
}

// SweepStaleTmp removes abandoned staging files inside .tmp whose ModTime is
// strictly before cutoff, returning the deleted file count and reclaimed bytes.
func (c *LocalCAS) SweepStaleTmp(ctx context.Context, cutoff time.Time) (int, int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if c == nil || c.tmpDir == "" {
		return 0, 0, nil
	}
	removed, reclaimed := sweepStaleTempFiles(ctx, c.tmpDir, cutoff)
	return removed, reclaimed, ctx.Err()
}

func sweepStaleTempFiles(ctx context.Context, tmpDir string, cutoff time.Time) (int, int64) {
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return 0, 0
	}
	var (
		removed   int
		reclaimed int64
	)
	for _, entry := range entries {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "put-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if info.ModTime().UTC().Before(cutoff) {
			if err := os.Remove(filepath.Join(tmpDir, entry.Name())); err == nil {
				removed++
				reclaimed += info.Size()
			}
		}
	}
	return removed, reclaimed
}

func shardIndex(key string) uint8 {
	return (hexNibble(key[0]) << 4) | hexNibble(key[1])
}

func hexNibble(c byte) uint8 {
	if c >= '0' && c <= '9' {
		return c - '0'
	}
	return c - 'a' + 10
}

func isHexShard(name string) bool {
	if len(name) != 2 {
		return false
	}
	return ((name[0] >= '0' && name[0] <= '9') || (name[0] >= 'a' && name[0] <= 'f')) &&
		((name[1] >= '0' && name[1] <= '9') || (name[1] >= 'a' && name[1] <= 'f'))
}

func (c *LocalCAS) Root() string {
	return c.root
}

func (c *LocalCAS) MaxBlobBytes() int64 {
	return c.maxBlobBytes
}

func (c *LocalCAS) blobPath(key string) string {
	return filepath.Join(c.root, key[0:2], key[2:4], key)
}

// PutBytes hashes data in memory and checks for an existing blob before staging
// any temp file, avoiding NVMe writes on duplicate puts.
func (c *LocalCAS) PutBytes(ctx context.Context, data []byte) (string, int64, error) {
	return c.Put(ctx, bytes.NewReader(data))
}

func (c *LocalCAS) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if r == nil {
		return "", 0, io.ErrUnexpectedEOF
	}
	if br, ok := r.(*bytes.Reader); ok {
		return c.putBytesReader(ctx, br)
	}
	tmp, err := os.CreateTemp(c.tmpDir, "put-*")
	if err != nil {
		return "", 0, fmt.Errorf("blob: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	size, err := copyWithContextAndLimit(ctx, io.MultiWriter(tmp, hasher), r, c.maxBlobBytes)
	if err != nil {
		_ = tmp.Close()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, fmt.Errorf("blob: close temp file: %w", err)
	}

	key := hex.EncodeToString(hasher.Sum(nil))
	if err := c.commitTempFile(tmpPath, key, size); err != nil {
		return "", 0, err
	}
	cleanupTmp = false
	return key, size, nil
}

func (c *LocalCAS) putBytesReader(ctx context.Context, br *bytes.Reader) (string, int64, error) {
	size := int64(br.Len())
	if size > c.maxBlobBytes {
		return "", 0, ErrTooLarge
	}
	startOff := br.Size() - size

	hasher := sha256.New()
	if _, err := br.WriteTo(hasher); err != nil {
		return "", 0, err
	}
	key := hex.EncodeToString(hasher.Sum(nil))
	dst := c.blobPath(key)

	mu := &c.shardMu[shardIndex(key)]
	mu.Lock()
	if fi, statErr := os.Stat(dst); statErr == nil && fi.Mode().IsRegular() && fi.Size() == size {
		now := c.now().UTC()
		if now.Sub(fi.ModTime()) > duplicatePutTouchThreshold {
			_ = os.Chtimes(dst, now, now)
		}
		mu.Unlock()
		return key, size, nil
	}
	mu.Unlock()

	if _, err := br.Seek(startOff, io.SeekStart); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(c.tmpDir, "put-*")
	if err != nil {
		return "", 0, fmt.Errorf("blob: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := copyWithContextAndLimit(ctx, tmp, br, c.maxBlobBytes); err != nil {
		_ = tmp.Close()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, fmt.Errorf("blob: close temp file: %w", err)
	}

	if err := c.commitTempFile(tmpPath, key, size); err != nil {
		return "", 0, err
	}
	cleanupTmp = false
	return key, size, nil
}

func (c *LocalCAS) commitTempFile(tmpPath, key string, size int64) error {
	dst := c.blobPath(key)
	shardDir := filepath.Dir(dst)

	mu := &c.shardMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()

	if fi, statErr := os.Stat(dst); statErr == nil && fi.Mode().IsRegular() && fi.Size() == size {
		now := c.now().UTC()
		if now.Sub(fi.ModTime()) > duplicatePutTouchThreshold {
			_ = os.Chtimes(dst, now, now)
		}
		_ = os.Remove(tmpPath)
		return nil
	}
	if err := os.MkdirAll(shardDir, 0o750); err != nil {
		return fmt.Errorf("blob: create shard dir: %w", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("blob: commit blob: %w", err)
	}
	return nil
}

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

// OpenRange opens a byte-range reader over [offset, offset+length) backed by
// pread(2) via io.SectionReader so callers never scan preceding bytes.
func (c *LocalCAS) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !IsValidKey(key) {
		return nil, ErrInvalidKey
	}
	if offset < 0 || length < 0 {
		return nil, io.ErrUnexpectedEOF
	}
	f, err := os.Open(c.blobPath(key))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, ErrNotFound
	}
	if offset > fi.Size() || length > fi.Size()-offset {
		_ = f.Close()
		return nil, io.ErrUnexpectedEOF
	}
	return &sectionFileReadCloser{
		SectionReader: io.NewSectionReader(f, offset, length),
		f:             f,
	}, nil
}

// PutSidecar atomically persists an immutable precomputed sidecar file next to
// blobKey (<root>/<k[0:2]>/<k[2:4]>/<k><suffix>).
func (c *LocalCAS) PutSidecar(ctx context.Context, blobKey, suffix string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsValidKey(blobKey) || !IsValidSidecarSuffix(suffix) {
		return ErrInvalidKey
	}
	if int64(len(data)) > c.maxBlobBytes {
		return ErrTooLarge
	}

	tmp, err := os.CreateTemp(c.tmpDir, "put-sidecar-*")
	if err != nil {
		return fmt.Errorf("blob: create sidecar temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("blob: write sidecar temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("blob: close sidecar temp file: %w", err)
	}

	dst := c.blobPath(blobKey) + suffix
	shardDir := filepath.Dir(dst)

	mu := &c.shardMu[shardIndex(blobKey)]
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(shardDir, 0o750); err != nil {
		return fmt.Errorf("blob: create sidecar shard dir: %w", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("blob: commit sidecar: %w", err)
	}
	cleanupTmp = false
	return nil
}

// GetSidecar reads a precomputed sidecar file stored alongside blobKey.
func (c *LocalCAS) GetSidecar(ctx context.Context, blobKey, suffix string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !IsValidKey(blobKey) || !IsValidSidecarSuffix(suffix) {
		return nil, ErrInvalidKey
	}
	data, err := os.ReadFile(c.blobPath(blobKey) + suffix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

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
	return BlobInfo{Key: key, Size: fi.Size(), ModTime: fi.ModTime().UTC()}, nil
}

func (c *LocalCAS) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsValidKey(key) {
		return ErrInvalidKey
	}
	mu := &c.shardMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()
	blobPath := c.blobPath(key)
	if err := os.Remove(blobPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	// Best-effort cleanup of the two known precomputed sidecar manifests without
	// scanning shardDir on every deletion/eviction.
	for _, suffix := range [...]string{SidecarPGSManifest, SidecarASSFonts} {
		if err := os.Remove(blobPath + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			continue
		}
	}
	return nil
}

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
		if path == c.root {
			return nil
		}
		p1 := filepath.Dir(path)
		if p1 == c.root {
			// Depth 1: descend only into 2-char lowercase hex shard directories.
			if d.IsDir() && !isHexShard(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		p2 := filepath.Dir(p1)
		if p2 == c.root {
			// Depth 2: descend only into 2-char lowercase hex shard directories.
			if d.IsDir() && !isHexShard(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		p3 := filepath.Dir(p2)
		if p3 != c.root {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Depth 3: never descend deeper; emit only regular files whose name is a
		// valid 64-hex key matching its shard directories.
		if d.IsDir() {
			return filepath.SkipDir
		}
		name := d.Name()
		if !IsValidKey(name) || name[0:2] != filepath.Base(p2) || name[2:4] != filepath.Base(p1) {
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
		return fn(BlobInfo{Key: name, Size: fi.Size(), ModTime: fi.ModTime().UTC()})
	})
}
