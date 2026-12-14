package storage

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	_ BackendOpener = (*BackendRegistry)(nil)
	_ BackendOpener = (*ConfinedCache)(nil)
)

const (
	// ProfileLocal identifies local POSIX / file:// storage backends where the OS
	// page cache and kernel sendfile(2) are available.
	ProfileLocal = "local"

	// ProfileRemoteObject identifies remote HTTP/object storage backends (S3,
	// WebDAV) where larger read-ahead blocks and wider MP4 coalescing thresholds
	// avoid per-request latency amplification.
	ProfileRemoteObject = "remote_object"
)

// S3Factory constructs a Backend for an s3:// storage URI.
type S3Factory func(rawURI string) (Backend, error)

// WebDAVFactory constructs a Backend for a webdav:// or webdavs:// storage URI.
type WebDAVFactory func(rawURI string) (Backend, error)

// RegistryConfig configures scheme-based storage routing in BackendRegistry.
type RegistryConfig struct {
	MediaRoot      string
	Confined       *ConfinedCache // optional existing ConfinedCache for local/file:// URIs
	S3Defaults     S3Config       // default S3 config used when S3Factory is nil
	S3Factory      S3Factory      // optional custom factory for s3:// URIs
	WebDAVDefaults WebDAVConfig   // default WebDAV config used when WebDAVFactory is nil
	WebDAVFactory  WebDAVFactory  // optional custom factory for webdav:// and webdavs:// URIs
}

// BackendRegistry routes storage URIs by scheme (file:// / local paths ->
// ConfinedCache, s3:// -> S3Backend, webdav:// & webdavs:// -> WebDAVBackend)
// and caches opened read-only backends safely across concurrent callers.
type BackendRegistry struct {
	confined      *ConfinedCache
	ownsConfined  bool
	s3Defaults    S3Config
	s3Factory     S3Factory
	webdavDefault WebDAVConfig
	webdavFactory WebDAVFactory

	mu    sync.RWMutex
	byURI map[string]Backend
}

// NewBackendRegistry constructs a thread-safe scheme-routing BackendRegistry.
func NewBackendRegistry(cfg RegistryConfig) *BackendRegistry {
	confined := cfg.Confined
	ownsConfined := false
	if confined == nil {
		confined = NewConfinedCache(cfg.MediaRoot)
		ownsConfined = true
	}
	return &BackendRegistry{
		confined:      confined,
		ownsConfined:  ownsConfined,
		s3Defaults:    cfg.S3Defaults,
		s3Factory:     cfg.S3Factory,
		webdavDefault: cfg.WebDAVDefaults,
		webdavFactory: cfg.WebDAVFactory,
		byURI:         make(map[string]Backend),
	}
}

// BackendForURI returns a cached read-only Backend for storageURI, routing by
// URI scheme while enforcing GOBY_MEDIA_ROOT confinement on local paths.
func (r *BackendRegistry) BackendForURI(storageURI string) (Backend, error) {
	raw := strings.TrimSpace(storageURI)
	if strings.ContainsRune(raw, 0) {
		return nil, fmt.Errorf("%w: storage_uri contains NUL byte", ErrInvalidPath)
	}

	scheme, hasScheme := extractURIScheme(raw)
	if !hasScheme || scheme == "file" {
		return r.confined.BackendForURI(raw)
	}

	r.mu.RLock()
	if b, ok := r.byURI[raw]; ok {
		r.mu.RUnlock()
		return b, nil
	}
	r.mu.RUnlock()

	var (
		b   Backend
		err error
	)
	switch scheme {
	case "s3":
		if r.s3Factory != nil {
			b, err = r.s3Factory(raw)
		} else {
			b, err = NewS3BackendFromURI(raw, r.s3Defaults)
		}
	case "webdav", "webdavs":
		if r.webdavFactory != nil {
			b, err = r.webdavFactory(raw)
		} else {
			b, err = NewWebDAVBackendFromURI(raw, r.webdavDefault)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported storage URI scheme %q", ErrInvalidPath, scheme)
	}
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.byURI[raw]; ok {
		_ = b.Close()
		return existing, nil
	}
	r.byURI[raw] = b
	return b, nil
}

// SetIdleTTL configures the idle close TTL on the underlying POSIX ConfinedCache.
func (r *BackendRegistry) SetIdleTTL(d time.Duration) {
	if r != nil && r.confined != nil {
		r.confined.SetIdleTTL(d)
	}
}

// Close closes and evicts all cached remote backends and the owned ConfinedCache.
func (r *BackendRegistry) Close() {
	r.mu.Lock()
	for k, b := range r.byURI {
		_ = b.Close()
		delete(r.byURI, k)
	}
	r.mu.Unlock()

	if r.ownsConfined && r.confined != nil {
		r.confined.Close()
	}
}

// StorageProfile classifies storageURI into ProfileLocal ("local") or
// ProfileRemoteObject ("remote_object") so mediaplane can tune read-ahead block
// sizes and MP4 coalescing thresholds.
func StorageProfile(storageURI string) string {
	scheme, hasScheme := extractURIScheme(strings.TrimSpace(storageURI))
	if !hasScheme || scheme == "file" {
		return ProfileLocal
	}
	switch scheme {
	case "s3", "webdav", "webdavs":
		return ProfileRemoteObject
	default:
		return ProfileRemoteObject
	}
}

// BackendProfile classifies an already-resolved storage.Backend instance into
// ProfileLocal or ProfileRemoteObject.
func BackendProfile(b Backend) string {
	if b == nil {
		return ProfileLocal
	}
	if _, ok := b.(*POSIXBackend); ok {
		return ProfileLocal
	}
	if _, ok := b.(*MemoryBackend); ok {
		return ProfileLocal
	}
	if _, ok := b.(SeekableOpener); ok {
		return ProfileLocal
	}
	return ProfileRemoteObject
}

// extractURIScheme extracts the lowercase RFC 3986 URI scheme when raw contains
// a valid "<scheme>://" prefix. Local paths containing colons without "://"
// (such as "Movies/Dune: Part Two") return ("", false).
func extractURIScheme(raw string) (string, bool) {
	prefix, _, ok := strings.Cut(raw, "://")
	if !ok || prefix == "" {
		return "", false
	}
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return "", false
		}
		if !isAlpha && !isDigit && c != '+' && c != '-' && c != '.' {
			return "", false
		}
	}
	return strings.ToLower(prefix), true
}
