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
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/platform/s3client"
)

const (
	defaultS3SpillThreshold int64 = 4 << 20        // 4 MiB
	defaultS3RefreshAge           = 12 * time.Hour // refresh aged dedup hits well below the 24h minimum GC grace period
	defaultS3MinGracePeriod       = 24 * time.Hour // minimum MarkAndSweep grace period for S3Store
)

// S3Store is an S3/MinIO-backed content-addressed Store using a 2-level sharded
// object key layout: <prefix>/blobs/<key[0:2]>/<key[2:4]>/<key> (or
// blobs/<key[0:2]>/<key[2:4]>/<key> when prefix is empty).
type S3Store struct {
	client         *s3client.Client
	prefix         string
	cfg            Config
	tempDir        string
	spillThreshold int64
	refreshAge     time.Duration
	shardMu        [256]sync.Mutex
}

var (
	_ Store                  = (*S3Store)(nil)
	_ ConditionalDeleter     = (*S3Store)(nil)
	_ GCPinner               = (*S3Store)(nil)
	_ minGracePeriodProvider = (*S3Store)(nil)
)

// NewS3Store constructs an S3Store backed by client under the normalized key prefix.
func NewS3Store(client *s3client.Client, prefix string, opts ...Option) (*S3Store, error) {
	if client == nil {
		return nil, errors.New("blob: nil s3 client")
	}
	cfg := resolveConfig(opts)
	cleanPrefix := normalizeS3Prefix(prefix)
	refreshAge := cfg.S3RefreshAge
	if refreshAge <= 0 {
		refreshAge = defaultS3RefreshAge
	}
	return &S3Store{
		client:         client,
		prefix:         cleanPrefix,
		cfg:            cfg,
		spillThreshold: defaultS3SpillThreshold,
		refreshAge:     refreshAge,
	}, nil
}

func (s *S3Store) minGCGracePeriod() time.Duration {
	refresh := s.refreshAge
	if refresh <= 0 {
		refresh = defaultS3RefreshAge
	}
	minGrace := refresh * 2
	if minGrace < defaultS3MinGracePeriod {
		minGrace = defaultS3MinGracePeriod
	}
	return minGrace
}

func normalizeS3Prefix(prefix string) string {
	trimmed := strings.TrimSpace(prefix)
	if trimmed == "" {
		return ""
	}
	return strings.Trim(path.Clean("/"+trimmed), "/")
}

// Prefix returns the normalized S3 key prefix (without leading or trailing slashes).
func (s *S3Store) Prefix() string {
	return s.prefix
}

// MaxBlobBytes returns the configured per-blob size limit.
func (s *S3Store) MaxBlobBytes() int64 {
	return s.cfg.MaxBlobBytes
}

func (s *S3Store) blobsPrefix() string {
	if s.prefix == "" {
		return "blobs/"
	}
	return s.prefix + "/blobs/"
}

func (s *S3Store) pinsPrefix() string {
	if s.prefix == "" {
		return "pins/"
	}
	return s.prefix + "/pins/"
}

type s3PinHandle struct {
	store  *S3Store
	objKey string
}

func (h *s3PinHandle) Release(ctx context.Context) error {
	if h == nil || h.store == nil || h.objKey == "" {
		return nil
	}
	err := h.store.client.DeleteObject(ctx, h.objKey)
	if err != nil && !errors.Is(err, s3client.ErrNotFound) {
		return err
	}
	return nil
}

// PinKeys uploads a TTL-bounded pin manifest under <prefix>/pins/ so concurrent
// MarkAndSweep passes across nodes retain all pinned keys until Released or
// expired.
func (s *S3Store) PinKeys(ctx context.Context, keys []string, ttl time.Duration) (GCPinHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm := normalizePinKeys(keys)
	if len(norm) == 0 {
		return &s3PinHandle{}, nil
	}
	id, err := newGCPinID()
	if err != nil {
		return nil, fmt.Errorf("blob: generate s3 pin id: %w", err)
	}
	payload := gcPinPayload{
		ExpiresAt: s.cfg.Now().UTC().Add(resolvePinTTL(ttl)),
		Keys:      norm,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("blob: marshal s3 pin payload: %w", err)
	}
	sum := sha256.Sum256(raw)
	objKey := s.pinsPrefix() + "pin-" + id + ".json"
	if err := s.client.PutObject(ctx, objKey, bytes.NewReader(raw), int64(len(raw)), "application/json", hex.EncodeToString(sum[:])); err != nil {
		return nil, fmt.Errorf("blob: upload s3 pin manifest: %w", err)
	}
	return &s3PinHandle{store: s, objKey: objKey}, nil
}

// PinnedKeys reads active pin manifests under <prefix>/pins/ and deletes
// expired or malformed pin objects for crash-safe cleanup.
func (s *S3Store) PinnedKeys(ctx context.Context, now time.Time) (map[string]struct{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = s.cfg.Now().UTC()
	} else {
		now = now.UTC()
	}
	var (
		pinned      map[string]struct{}
		expiredKeys []string
	)
	err := s.client.ListObjectsV2(ctx, s.pinsPrefix(), func(obj s3client.ObjectInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		relKey := strings.TrimLeft(obj.Key, "/")
		base := path.Base(relKey)
		if !strings.HasPrefix(base, "pin-") || !strings.HasSuffix(base, ".json") {
			return nil
		}
		rc, _, gerr := s.client.GetObject(ctx, relKey)
		if gerr != nil {
			if errors.Is(gerr, s3client.ErrNotFound) {
				return nil
			}
			return gerr
		}
		raw, rerr := io.ReadAll(io.LimitReader(rc, 64<<20))
		_ = rc.Close()
		if rerr != nil {
			return rerr
		}
		var payload gcPinPayload
		if jerr := json.Unmarshal(raw, &payload); jerr != nil || !payload.ExpiresAt.After(now) {
			expiredKeys = append(expiredKeys, relKey)
			return nil
		}
		if pinned == nil {
			pinned = make(map[string]struct{}, len(payload.Keys))
		}
		for _, k := range payload.Keys {
			if IsValidKey(k) {
				pinned[k] = struct{}{}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, expKey := range expiredKeys {
		_ = s.client.DeleteObject(ctx, expKey)
	}
	return pinned, nil
}

func (s *S3Store) objectKey(key string) string {
	return s.blobsPrefix() + key[0:2] + "/" + key[2:4] + "/" + key
}

// Put streams r while computing its SHA-256 digest and enforcing MaxBlobBytes.
// Payloads up to 4 MiB are buffered in memory; larger payloads spill to a temporary
// file that is always removed before Put returns. If an identical object already
// exists in S3, Put skips uploading and returns its key and size.
func (s *S3Store) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if r == nil {
		return "", 0, errors.New("blob: nil reader")
	}

	threshold := s.spillThreshold
	if threshold <= 0 {
		threshold = defaultS3SpillThreshold
	}
	spill := &s3SpillBuffer{
		tempDir:   s.tempDir,
		threshold: threshold,
	}
	defer spill.Close()

	hasher := sha256.New()
	written, err := copyWithContextAndLimit(ctx, io.MultiWriter(spill, hasher), r, s.cfg.MaxBlobBytes)
	if err != nil {
		return "", 0, err
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}

	key := hex.EncodeToString(hasher.Sum(nil))
	objKey := s.objectKey(key)

	mu := &s.shardMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()

	// Deduplicate cleanly: skip uploading only if an identical blob already exists
	// AND its LastModified is strictly younger than refreshAge (default 12h, leaving
	// a wide safety margin below the 24h minimum GC grace period). For aged
	// (>= refreshAge) or unknown-age objects, fall through and re-PUT from the spill
	// buffer so LastModified and ETag are refreshed before the caller commits its DB
	// reference, preventing concurrent multi-node MarkAndSweep from deleting it.
	refreshAge := s.refreshAge
	if refreshAge <= 0 {
		refreshAge = defaultS3RefreshAge
	}
	info, err := s.client.HeadObject(ctx, objKey)
	if err == nil && info.Size == written {
		now := s.cfg.Now().UTC()
		if !info.LastModified.IsZero() && now.Sub(info.LastModified) < refreshAge {
			return key, written, nil
		}
	} else if err != nil && !errors.Is(err, s3client.ErrNotFound) {
		return "", 0, err
	}

	reader, err := spill.Reader()
	if err != nil {
		return "", 0, err
	}
	if err := s.client.PutObject(ctx, objKey, reader, written, "application/octet-stream", key); err != nil {
		return "", 0, err
	}
	return key, written, nil
}

// Get opens the blob identified by key for streaming reads.
func (s *S3Store) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if !IsValidKey(key) {
		return nil, 0, ErrInvalidKey
	}

	rc, size, err := s.client.GetObject(ctx, s.objectKey(key))
	if err != nil {
		if errors.Is(err, s3client.ErrNotFound) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, err
	}
	return rc, size, nil
}

// Stat returns metadata for the blob identified by key.
func (s *S3Store) Stat(ctx context.Context, key string) (BlobInfo, error) {
	if err := ctx.Err(); err != nil {
		return BlobInfo{}, err
	}
	if !IsValidKey(key) {
		return BlobInfo{}, ErrInvalidKey
	}

	info, err := s.client.HeadObject(ctx, s.objectKey(key))
	if err != nil {
		if errors.Is(err, s3client.ErrNotFound) {
			return BlobInfo{}, ErrNotFound
		}
		return BlobInfo{}, err
	}
	return BlobInfo{
		Key:     key,
		Size:    info.Size,
		ModTime: info.LastModified,
	}, nil
}

// Delete removes the blob identified by key from S3.
func (s *S3Store) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsValidKey(key) {
		return ErrInvalidKey
	}
	mu := &s.shardMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()
	return s.client.DeleteObject(ctx, s.objectKey(key))
}

// DeleteIfOlderThan re-HEADs key in S3 and conditionally deletes it with
// If-Match set to the observed ETag only when its current LastModified timestamp
// is strictly before cutoff. If another cluster node concurrently refreshed or
// re-PUT the blob between HEAD and DELETE, S3 returns HTTP 412 PreconditionFailed
// which is treated as a clean non-error skip (deleted=false, err=nil).
func (s *S3Store) DeleteIfOlderThan(ctx context.Context, key string, cutoff time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !IsValidKey(key) {
		return false, ErrInvalidKey
	}

	mu := &s.shardMu[shardIndex(key)]
	mu.Lock()
	defer mu.Unlock()

	objKey := s.objectKey(key)
	info, err := s.client.HeadObject(ctx, objKey)
	if err != nil {
		if errors.Is(err, s3client.ErrNotFound) {
			return false, ErrNotFound
		}
		return false, err
	}
	if info.LastModified.IsZero() || !info.LastModified.Before(cutoff) {
		return false, nil
	}
	if err := s.client.DeleteObjectIfMatch(ctx, objKey, info.ETag); err != nil {
		if errors.Is(err, s3client.ErrPreconditionFailed) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Walk lists all valid content-addressed blobs under the store's blobs prefix
// and invokes fn for each blob. Non-blob objects are skipped.
func (s *S3Store) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return nil
	}

	return s.client.ListObjectsV2(ctx, s.blobsPrefix(), func(obj s3client.ObjectInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		relKey := strings.TrimLeft(obj.Key, "/")
		key := path.Base(relKey)
		if !IsValidKey(key) || relKey != s.objectKey(key) {
			return nil
		}
		return fn(BlobInfo{
			Key:     key,
			Size:    obj.Size,
			ModTime: obj.LastModified,
		})
	})
}

// s3SpillBuffer buffers writes in memory up to threshold bytes, then spills to
// a temporary file on disk to avoid large RAM spikes for big blobs.
type s3SpillBuffer struct {
	mem       bytes.Buffer
	file      *os.File
	tempDir   string
	threshold int64
	size      int64
}

func (b *s3SpillBuffer) Write(p []byte) (int, error) {
	if b.file != nil {
		n, err := b.file.Write(p)
		b.size += int64(n)
		return n, err
	}
	if int64(b.mem.Len())+int64(len(p)) <= b.threshold {
		n, err := b.mem.Write(p)
		b.size += int64(n)
		return n, err
	}

	f, err := os.CreateTemp(b.tempDir, "goby-s3blob-*")
	if err != nil {
		return 0, fmt.Errorf("blob: create spill temp file: %w", err)
	}
	b.file = f

	if b.mem.Len() > 0 {
		if _, err := io.Copy(f, &b.mem); err != nil {
			return 0, fmt.Errorf("blob: flush spill temp file: %w", err)
		}
		b.mem = bytes.Buffer{}
	}

	n, err := f.Write(p)
	b.size += int64(n)
	return n, err
}

func (b *s3SpillBuffer) Reader() (io.Reader, error) {
	if b.file != nil {
		if _, err := b.file.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("blob: rewind spill temp file: %w", err)
		}
		// Wrap with io.LimitReader so net/http does not close b.file directly;
		// s3SpillBuffer.Close remains the sole owner of closing and removing it.
		return io.LimitReader(b.file, b.size), nil
	}
	return bytes.NewReader(b.mem.Bytes()), nil
}

func (b *s3SpillBuffer) Close() {
	if b.file != nil {
		name := b.file.Name()
		_ = b.file.Close()
		_ = os.Remove(name)
		b.file = nil
	}
}
