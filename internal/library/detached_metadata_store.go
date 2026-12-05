package library

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	metadataBucketArtwork           = "artwork"
	metadataBucketBackgroundClips   = "background-clips"
	metadataBucketAudioWaveforms    = "audio-waveforms"
	metadataBucketSubtitleTimelines = "subtitle-timelines"
	metadataBucketSubtitles         = "subtitles"
)

// WithMetadataDir configures an optional local directory for detached metadata
// and derived media artifacts (artwork mirrors, background clips, waveforms,
// subtitle timelines, and downloaded subtitles) so mounted media roots can stay
// read-only and spun down during browsing.
func WithMetadataDir(dir string) Option {
	return func(options *storeOptions) error {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return nil
		}
		if strings.ContainsRune(dir, '\x00') || !filepath.IsAbs(dir) {
			return fmt.Errorf("%w: metadata directory must be an absolute path", ErrInvalidInput)
		}
		options.metadataDir = filepath.Clean(dir)
		return nil
	}
}

type metadataStore struct {
	dir  string
	mu   sync.RWMutex
	root *os.Root
}

func openMetadataStore(dir string) (*metadataStore, error) {
	if dir == "" {
		return nil, nil
	}
	clean := filepath.Clean(dir)
	if !filepath.IsAbs(clean) || clean == string(filepath.Separator) || strings.ContainsRune(clean, '\x00') {
		return nil, fmt.Errorf("%w: metadata directory must be a non-root absolute path", ErrInvalidInput)
	}
	if err := os.MkdirAll(clean, 0o700); err != nil {
		return nil, fmt.Errorf("create metadata directory: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return nil, fmt.Errorf("resolve metadata directory: %w", err)
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, fmt.Errorf("open metadata directory: %w", err)
	}
	return &metadataStore{dir: canonical, root: root}, nil
}

func (m *metadataStore) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	root := m.root
	m.root = nil
	m.mu.Unlock()
	if root == nil {
		return nil
	}
	return root.Close()
}

func (m *metadataStore) Dir() string {
	if m == nil {
		return ""
	}
	return m.dir
}

// OpenSubdir opens (and optionally creates) a nested path under the detached
// metadata root, returning a caller-owned *os.Root.
func (m *metadataStore) OpenSubdir(create bool, components ...string) (*os.Root, error) {
	if m == nil {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	base := m.root
	if base == nil {
		m.mu.RUnlock()
		return nil, ErrUnavailable
	}
	current, err := base.OpenRoot(".")
	m.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	for _, component := range components {
		if component == "" || component == "." || component == ".." ||
			strings.ContainsAny(component, "/\\\x00") {
			current.Close()
			return nil, ErrInvalidInput
		}
		if create {
			if err := current.Mkdir(component, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				current.Close()
				return nil, fmt.Errorf("%w: create metadata subdirectory: %w", ErrUnavailable, err)
			}
		}
		next, err := openRegisteredRoot(current, component)
		current.Close()
		if err != nil {
			if !create {
				return nil, ErrNotFound
			}
			return nil, err
		}
		current = next
	}
	return current, nil
}

// OpenItemBucket opens the sharded directory <bucket>/<key[0:2]>/<key> under
// the detached metadata root.
func (m *metadataStore) OpenItemBucket(bucket, key string, create bool) (*os.Root, error) {
	if !validMetadataBucketKey(key) {
		return nil, ErrInvalidInput
	}
	return m.OpenSubdir(create, bucket, key[:2], key)
}

func validMetadataBucketKey(key string) bool {
	if len(key) < 4 || len(key) > 128 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func validArtworkHash(hash string) bool {
	return backgroundClipHex(hash, 64)
}

// HasArtwork checks whether a mirrored artwork blob with the expected size
// already exists on local storage.
func (m *metadataStore) HasArtwork(hash string, expectedSize int64) bool {
	if m == nil || !validArtworkHash(hash) || expectedSize <= 0 || expectedSize > maxLocalImageBytes {
		return false
	}
	shard, err := m.OpenSubdir(false, metadataBucketArtwork, hash[:2])
	if err != nil {
		return false
	}
	defer shard.Close()
	info, err := shard.Lstat(hash)
	return err == nil && info.Mode().IsRegular() && info.Size() == expectedSize
}

// ReadArtwork reads and verifies a mirrored artwork blob by SHA-256 digest.
// Corrupt or truncated copies are discarded and reported as a cache miss.
func (m *metadataStore) ReadArtwork(hash string, expectedSize int64) ([]byte, bool, error) {
	if m == nil || !validArtworkHash(hash) || expectedSize <= 0 || expectedSize > maxLocalImageBytes {
		return nil, false, nil
	}
	shard, err := m.OpenSubdir(false, metadataBucketArtwork, hash[:2])
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer shard.Close()
	info, err := shard.Lstat(hash)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !info.Mode().IsRegular() || info.Size() != expectedSize {
		_ = shard.Remove(hash)
		return nil, false, nil
	}
	file, err := openScanFile(shard, hash)
	if err != nil {
		return nil, false, nil
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, expectedSize+1))
	if err != nil || int64(len(data)) != expectedSize {
		_ = shard.Remove(hash)
		return nil, false, nil
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != hash {
		_ = shard.Remove(hash)
		return nil, false, nil
	}
	return data, true, nil
}

// PutArtwork atomically mirrors verified artwork bytes keyed by SHA-256 digest.
func (m *metadataStore) PutArtwork(hash string, data []byte) error {
	if m == nil || !validArtworkHash(hash) || len(data) == 0 || int64(len(data)) > maxLocalImageBytes {
		return nil
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != hash {
		return ErrInvalidInput
	}
	shard, err := m.OpenSubdir(true, metadataBucketArtwork, hash[:2])
	if err != nil {
		return err
	}
	defer shard.Close()
	if info, err := shard.Lstat(hash); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(data)) {
		return nil
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tempName := ".art-" + hash[:12] + "-" + hex.EncodeToString(nonce[:]) + ".tmp"
	file, err := shard.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = shard.Remove(tempName)
		return err
	}
	if err := shard.Rename(tempName, hash); err != nil {
		_ = shard.Remove(tempName)
		return err
	}
	return nil
}

// PutArtworkFromFile mirrors artwork bytes from an already-open local image
// descriptor during scan or ingest without re-opening the media path.
func (m *metadataStore) PutArtworkFromFile(ctx context.Context, hash string, expectedSize int64, file *os.File) error {
	if m == nil || file == nil || !validArtworkHash(hash) || expectedSize <= 0 || expectedSize > maxLocalImageBytes {
		return nil
	}
	if m.HasArtwork(hash, expectedSize) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(file, expectedSize+1))
	if err != nil || int64(len(data)) != expectedSize {
		return err
	}
	return m.PutArtwork(hash, data)
}

// DetachedMetadataEnabled reports whether local detached metadata storage is active.
func (s *Store) DetachedMetadataEnabled() bool {
	return s != nil && s.metadataStore != nil
}

func (s *Store) recheckDetachedArtifactDirectory(bucket, itemID string, heldDirectory *os.Root) error {
	if s.metadataStore == nil {
		return ErrUnavailable
	}
	directory, err := s.metadataStore.OpenItemBucket(bucket, itemID, false)
	if err != nil {
		return err
	}
	defer directory.Close()
	if !sameMediaSourceDirectory(directory, heldDirectory) {
		return ErrSourceChanged
	}
	return nil
}
