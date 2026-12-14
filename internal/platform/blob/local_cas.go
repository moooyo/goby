package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	defaultLocalCASTmpSweepAge    = 1 * time.Hour
	defaultLocalCASMinGracePeriod = 1 * time.Hour
)

// LocalCAS is a filesystem-backed content-addressed Store using a 2-level
// sharded directory layout: <root>/<key[0:2]>/<key[2:4]>/<key>.
type LocalCAS struct {
	root           string
	tmpDir         string
	pinsDir        string
	maxBlobBytes   int64
	minGracePeriod time.Duration
	now            func() time.Time
	shardMu        [256]sync.Mutex
	pinMu          sync.Mutex
}

var (
	_ Store                  = (*LocalCAS)(nil)
	_ ConditionalDeleter     = (*LocalCAS)(nil)
	_ GCPinner               = (*LocalCAS)(nil)
	_ conditionalPinDeleter  = (*LocalCAS)(nil)
	_ minGracePeriodProvider = (*LocalCAS)(nil)
)

// NewLocalCAS initializes a LocalCAS rooted at root, creating the root,
// staging (.tmp), and GC pin (.pins) directories if they do not yet exist and
// sweeping stale .tmp/put-* files and expired .pins/pin-*.json files left
// behind by prior interrupted operations.
func NewLocalCAS(root string, opts ...Option) (*LocalCAS, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("blob: empty root directory")
	}
	cfg := resolveConfig(opts)
	minGrace := defaultLocalCASMinGracePeriod
	if cfg.minGracePeriodSet {
		minGrace = cfg.MinGracePeriod
	}
	cleanRoot := filepath.Clean(root)
	tmpDir := filepath.Join(cleanRoot, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return nil, fmt.Errorf("blob: create staging dir: %w", err)
	}
	pinsDir := filepath.Join(cleanRoot, ".pins")
	if err := os.MkdirAll(pinsDir, 0o750); err != nil {
		return nil, fmt.Errorf("blob: create pins dir: %w", err)
	}
	now := cfg.Now().UTC()
	sweepStaleTempFiles(tmpDir, now.Add(-defaultLocalCASTmpSweepAge))
	c := &LocalCAS{
		root:           cleanRoot,
		tmpDir:         tmpDir,
		pinsDir:        pinsDir,
		maxBlobBytes:   cfg.MaxBlobBytes,
		minGracePeriod: minGrace,
		now:            cfg.Now,
	}
	_, _ = c.loadAndSweepPinsLocked(now)
	return c, nil
}

// MinGracePeriod returns the minimum MarkAndSweep grace period floor enforced
// by this LocalCAS to protect in-flight writes from accidental tiny grace values.
func (c *LocalCAS) MinGracePeriod() time.Duration {
	if c == nil {
		return 0
	}
	return c.minGracePeriod
}

func (c *LocalCAS) minGCGracePeriod() time.Duration {
	return c.MinGracePeriod()
}

func sweepStaleTempFiles(tmpDir string, cutoff time.Time) {
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "put-") {
			continue
		}
		fi, err := entry.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if fi.ModTime().UTC().Before(cutoff) {
			_ = os.Remove(filepath.Join(tmpDir, entry.Name()))
		}
	}
}

func shardIndex(key string) uint8 {
	return (hexNibble(key[0]) << 4) | hexNibble(key[1])
}

func hexNibble(c byte) uint8 {
	if c >= '0' && c <= '9' {
		return c - '0'
	}
	if c >= 'a' && c <= 'f' {
		return c - 'a' + 10
	}
	return 0
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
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

// refreshLocked extends GC protection on a complete duplicate. A missing,
// truncated or unrefreshable object must go through atomic publication.
// The caller holds the shard lock shared with DeleteIfOlderThan.
func (c *LocalCAS) refreshLocked(dst string, size int64) bool {
	fi, err := os.Stat(dst)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != size {
		return false
	}
	ts := c.now()
	return os.Chtimes(dst, ts, ts) == nil
}

// Put streams r into a staging file under <root>/.tmp, computes its SHA-256 digest
// while enforcing MaxBlobBytes, fsyncs and closes the staging file, and atomically
// renames it into its 2-level sharded path (or drops the staging file if an identical
// blob is already present).
//
// For *bytes.Reader inputs (used by in-memory media attachments such as subtitles,
// fonts, and BIFs), Put first computes the bounded SHA-256 digest on a value copy
// of the reader and checks for an existing committed blob under the per-shard lock,
// avoiding temp-file writes and fsync on duplicates and reusing the precomputed
// digest when staging new blobs.
func (c *LocalCAS) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if r == nil {
		return "", 0, errors.New("blob: nil reader")
	}

	hasher := sha256.New()
	var key string
	var precomputedSize int64
	if br, ok := r.(*bytes.Reader); ok {
		if br == nil {
			return "", 0, errors.New("blob: nil reader")
		}
		if int64(br.Len()) > c.maxBlobBytes {
			return "", 0, ErrTooLarge
		}
		probe := *br
		written, err := copyWithContextAndLimit(ctx, hasher, &probe, c.maxBlobBytes)
		if err != nil {
			return "", 0, err
		}
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		key = hex.EncodeToString(hasher.Sum(nil))
		mu := &c.shardMu[shardIndex(key)]
		mu.Lock()
		deduped := c.refreshLocked(c.blobPath(key), written)
		mu.Unlock()
		if deduped {
			// Advance original reader to match the consumed probe cursor.
			*br = probe
			return key, written, nil
		}

		precomputedSize = written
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

	var dstW io.Writer = tmpFile
	if key == "" {
		dstW = io.MultiWriter(tmpFile, hasher)
	}
	written, err := copyWithContextAndLimit(ctx, dstW, r, c.maxBlobBytes)
	if err != nil {
		return "", 0, err
	}
	if key != "" && written != precomputedSize {
		return "", 0, fmt.Errorf("blob: reader size changed during put: got %d, want %d", written, precomputedSize)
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

	if key == "" {
		key = hex.EncodeToString(hasher.Sum(nil))
	}
	dst := c.blobPath(key)
	shardDir := filepath.Dir(dst)

	// Serialize dedup mtime refresh and atomic commit against concurrent
	// DeleteIfOlderThan on the same shard so GC can never unlink a freshly
	// refreshed or committed blob.
	mu := &c.shardMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()

	// Another writer may have committed while the file was staged.
	if c.refreshLocked(dst, written) {
		return key, written, nil
	}

	if err := os.MkdirAll(shardDir, 0o750); err != nil {
		return "", 0, fmt.Errorf("blob: create shard dir: %w", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return "", 0, fmt.Errorf("blob: commit rename: %w", err)
	}
	committed = true
	if err := syncDir(shardDir); err != nil {
		return "", 0, fmt.Errorf("blob: sync shard dir: %w", err)
	}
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

	mu := &c.shardMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()

	if err := os.Remove(c.blobPath(key)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// DeleteIfOlderThan re-stats key under the per-shard lock shared with Put and
// unlinks it only if its current ModTime is strictly before cutoff.
func (c *LocalCAS) DeleteIfOlderThan(ctx context.Context, key string, cutoff time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !IsValidKey(key) {
		return false, ErrInvalidKey
	}

	mu := &c.shardMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()

	dst := c.blobPath(key)
	fi, err := os.Stat(dst)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, ErrNotFound
		}
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, ErrNotFound
	}
	if !fi.ModTime().UTC().Before(cutoff) {
		return false, nil
	}
	if err := os.Remove(dst); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, ErrNotFound
		}
		return false, err
	}
	return true, nil
}

type localCASPinHandle struct {
	cas  *LocalCAS
	path string
}

func (h *localCASPinHandle) Release(_ context.Context) error {
	if h == nil || h.cas == nil || h.path == "" {
		return nil
	}
	h.cas.pinMu.Lock()
	defer h.cas.pinMu.Unlock()
	if err := os.Remove(h.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// PinKeys persists a crash-safe, TTL-bounded pin manifest under <root>/.pins
// protecting keys from concurrent MarkAndSweep deletion (including across
// separate processes sharing the same LocalCAS directory).
func (c *LocalCAS) PinKeys(ctx context.Context, keys []string, ttl time.Duration) (GCPinHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm := normalizePinKeys(keys)
	if len(norm) == 0 {
		return &localCASPinHandle{}, nil
	}
	id, err := newGCPinID()
	if err != nil {
		return nil, fmt.Errorf("blob: generate pin id: %w", err)
	}
	payload := gcPinPayload{
		ExpiresAt: c.now().UTC().Add(resolvePinTTL(ttl)),
		Keys:      norm,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("blob: marshal pin payload: %w", err)
	}

	c.pinMu.Lock()
	defer c.pinMu.Unlock()

	if err := os.MkdirAll(c.pinsDir, 0o750); err != nil {
		return nil, fmt.Errorf("blob: create pins dir: %w", err)
	}
	tmpPath := filepath.Join(c.pinsDir, ".pin-"+id+".tmp")
	dstPath := filepath.Join(c.pinsDir, "pin-"+id+".json")
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("blob: create temp pin file: %w", err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("blob: write temp pin file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("blob: sync temp pin file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("blob: close temp pin file: %w", err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("blob: commit pin file: %w", err)
	}
	if err := syncDir(c.pinsDir); err != nil {
		_ = os.Remove(dstPath)
		return nil, fmt.Errorf("blob: sync pins dir: %w", err)
	}
	return &localCASPinHandle{cas: c, path: dstPath}, nil
}

// PinnedKeys returns all keys currently protected by unexpired pin files under
// <root>/.pins and removes any expired or corrupt pin files left behind by
// crashed processes.
func (c *LocalCAS) PinnedKeys(ctx context.Context, now time.Time) (map[string]struct{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = c.now().UTC()
	}
	c.pinMu.Lock()
	defer c.pinMu.Unlock()
	return c.loadAndSweepPinsLocked(now.UTC())
}

func (c *LocalCAS) loadAndSweepPinsLocked(now time.Time) (map[string]struct{}, error) {
	entries, err := os.ReadDir(c.pinsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("blob: read pins dir: %w", err)
	}
	var pinned map[string]struct{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		full := filepath.Join(c.pinsDir, name)
		if strings.HasPrefix(name, ".pin-") && strings.HasSuffix(name, ".tmp") {
			if fi, infoErr := entry.Info(); infoErr == nil && fi.ModTime().UTC().Before(now.Add(-defaultLocalCASTmpSweepAge)) {
				_ = os.Remove(full)
			}
			continue
		}
		if !strings.HasPrefix(name, "pin-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, rerr := os.ReadFile(full)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("blob: read pin file %s: %w", name, rerr)
		}
		var payload gcPinPayload
		if jerr := json.Unmarshal(raw, &payload); jerr != nil || !payload.ExpiresAt.After(now) {
			_ = os.Remove(full)
			continue
		}
		if pinned == nil {
			pinned = make(map[string]struct{}, len(payload.Keys))
		}
		for _, k := range payload.Keys {
			if IsValidKey(k) {
				pinned[k] = struct{}{}
			}
		}
	}
	return pinned, nil
}

func (c *LocalCAS) deleteIfOlderThanAndUnpinned(ctx context.Context, key string, cutoff, now time.Time) (bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	if !IsValidKey(key) {
		return false, false, ErrInvalidKey
	}

	mu := &c.shardMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()

	c.pinMu.Lock()
	pinned, err := c.loadAndSweepPinsLocked(now.UTC())
	c.pinMu.Unlock()
	if err != nil {
		return false, false, err
	}
	if _, ok := pinned[key]; ok {
		return false, true, nil
	}

	dst := c.blobPath(key)
	fi, err := os.Stat(dst)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, ErrNotFound
		}
		return false, false, err
	}
	if !fi.Mode().IsRegular() {
		return false, false, ErrNotFound
	}
	if !fi.ModTime().UTC().Before(cutoff) {
		return false, false, nil
	}
	if err := os.Remove(dst); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, ErrNotFound
		}
		return false, false, err
	}
	return true, false, nil
}

// Walk traverses all committed blobs in the sharded directory tree, skipping the
// staging (.tmp) and GC pin (.pins) directories and any non-blob files.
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
			if path == c.tmpDir || path == c.pinsDir {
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
