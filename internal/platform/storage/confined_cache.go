package storage

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ConfinedCache caches read-only POSIX storage backends keyed by storage URI
// and normalized directory while enforcing optional GOBY_MEDIA_ROOT confinement
// against traversal and escaping symlinks.
//
// Construction and BackendForURI are strictly zero-syscall (lexical validation
// only); symlink confinement and os.OpenRoot happen lazily inside POSIXBackend
// on actual media I/O, and idle directory descriptors are automatically closed
// after idleTTL so mounted NAS / autofs volumes can sleep or unmount cleanly.
type ConfinedCache struct {
	mediaRoot string
	idleTTL   time.Duration

	mu       sync.RWMutex
	byURI    map[string]*POSIXBackend
	backends map[string]*POSIXBackend
}

// NewConfinedCache constructs a ConfinedCache bounded to mediaRoot (or
// unrestricted when mediaRoot is empty).
func NewConfinedCache(mediaRoot string) *ConfinedCache {
	return &ConfinedCache{
		mediaRoot: strings.TrimSpace(mediaRoot),
		idleTTL:   defaultPOSIXIdleTTL,
		byURI:     make(map[string]*POSIXBackend),
		backends:  make(map[string]*POSIXBackend),
	}
}

// SetIdleTTL configures the idle duration after which cached POSIX backends
// automatically close their underlying os.Root directory descriptor.
// Values <= 0 restore the default idle TTL.
func (c *ConfinedCache) SetIdleTTL(d time.Duration) {
	if c == nil {
		return
	}
	if d <= 0 {
		d = defaultPOSIXIdleTTL
	}
	c.mu.Lock()
	c.idleTTL = d
	for _, b := range c.backends {
		b.SetIdleTTL(d)
	}
	c.mu.Unlock()
}

// BackendForURI returns a cached, lazy, read-only POSIX storage backend for
// storageURI after lexical confinement validation against mediaRoot.
// It performs zero filesystem syscalls until actual media I/O occurs.
func (c *ConfinedCache) BackendForURI(storageURI string) (Backend, error) {
	raw := strings.TrimSpace(storageURI)

	c.mu.RLock()
	if b, ok := c.byURI[raw]; ok {
		c.mu.RUnlock()
		return b, nil
	}
	c.mu.RUnlock()

	dir, err := validateLocalStorageDir(c.mediaRoot, raw)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if b, ok := c.byURI[raw]; ok {
		return b, nil
	}
	if b, ok := c.backends[dir]; ok {
		c.byURI[raw] = b
		return b, nil
	}
	b, err := NewConfinedPOSIXBackend(c.mediaRoot, raw)
	if err != nil {
		return nil, err
	}
	if c.idleTTL > 0 {
		b.SetIdleTTL(c.idleTTL)
	}
	c.backends[dir] = b
	c.byURI[raw] = b
	return b, nil
}

// Close closes and evicts all cached POSIX backends.
func (c *ConfinedCache) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, b := range c.backends {
		_ = b.Close()
		delete(c.backends, k)
	}
	clear(c.byURI)
}

// ValidateStorageURI validates a library storage URI purely lexically without
// touching the filesystem (zero stat/lstat/open syscalls). Local paths and
// file:// URIs are checked against mediaRoot confinement; s3://, webdav://,
// and webdavs:// URIs are checked for valid scheme and host/bucket syntax.
// Physical symlink confinement is enforced on every lazy os.OpenRoot inside
// POSIXBackend.
func ValidateStorageURI(mediaRoot, storageURI string) (string, error) {
	raw := strings.TrimSpace(storageURI)
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: storage_uri contains NUL byte", ErrInvalidPath)
	}
	scheme, hasScheme := extractURIScheme(raw)
	if !hasScheme || scheme == "file" {
		return validateLocalStorageDir(mediaRoot, raw)
	}
	switch scheme {
	case "s3", "webdav", "webdavs":
		u, err := url.Parse(raw)
		if err != nil || strings.TrimSpace(u.Host) == "" {
			return "", fmt.Errorf("%w: invalid %s URI %q", ErrInvalidPath, scheme, storageURI)
		}
		return raw, nil
	default:
		return "", fmt.Errorf("%w: unsupported storage URI scheme %q", ErrInvalidPath, scheme)
	}
}

func validateLocalStorageDir(mediaRoot, storageURI string) (string, error) {
	mediaRoot = strings.TrimSpace(mediaRoot)
	raw := strings.TrimSpace(storageURI)
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: storage_uri contains NUL byte", ErrInvalidPath)
	}
	if strings.HasPrefix(raw, "file://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("%w: invalid file URI: %v", ErrInvalidPath, err)
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", fmt.Errorf("%w: non-local file URI host %q", ErrInvalidPath, u.Host)
		}
		raw = u.Path
	}

	if mediaRoot == "" {
		if raw == "" {
			return "", errors.New("storage: empty storage_uri and GOBY_MEDIA_ROOT")
		}
		return filepath.Clean(raw), nil
	}

	rootAbs, err := filepath.Abs(filepath.Clean(mediaRoot))
	if err != nil {
		return "", fmt.Errorf("storage: resolve GOBY_MEDIA_ROOT: %w", err)
	}
	if raw == "" {
		return rootAbs, nil
	}

	var candidate string
	if filepath.IsAbs(raw) {
		candidate = filepath.Clean(raw)
	} else {
		candidate = filepath.Clean(filepath.Join(rootAbs, raw))
	}
	if !IsWithinRoot(rootAbs, candidate) {
		return "", fmt.Errorf("%w: storage_uri %q escapes GOBY_MEDIA_ROOT", ErrOutsideRoot, storageURI)
	}
	return candidate, nil
}

// ResolveStorageDir normalizes storageURI (accepting local file:// URIs,
// relative subpaths, or absolute paths) and validates that the resolved
// directory remains within mediaRoot when mediaRoot is non-empty.
func ResolveStorageDir(mediaRoot, storageURI string) (string, error) {
	mediaRoot = strings.TrimSpace(mediaRoot)
	raw := strings.TrimSpace(storageURI)
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: storage_uri contains NUL byte", ErrInvalidPath)
	}
	if strings.HasPrefix(raw, "file://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("%w: invalid file URI: %v", ErrInvalidPath, err)
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", fmt.Errorf("%w: non-local file URI host %q", ErrInvalidPath, u.Host)
		}
		raw = u.Path
	}

	if mediaRoot == "" {
		if raw == "" {
			return "", errors.New("storage: empty storage_uri and GOBY_MEDIA_ROOT")
		}
		return filepath.Clean(raw), nil
	}

	rootAbs, err := filepath.Abs(filepath.Clean(mediaRoot))
	if err != nil {
		return "", fmt.Errorf("storage: resolve GOBY_MEDIA_ROOT: %w", err)
	}
	rootReal, err := EvalSymlinksPrefix(rootAbs)
	if err != nil {
		return "", fmt.Errorf("storage: resolve GOBY_MEDIA_ROOT symlinks: %w", err)
	}
	if raw == "" {
		return rootReal, nil
	}

	var candidate string
	if filepath.IsAbs(raw) {
		candidate = filepath.Clean(raw)
	} else {
		candidate = filepath.Clean(filepath.Join(rootAbs, raw))
	}
	if !IsWithinRoot(rootAbs, candidate) && !IsWithinRoot(rootReal, candidate) {
		return "", fmt.Errorf("%w: storage_uri %q escapes GOBY_MEDIA_ROOT", ErrOutsideRoot, storageURI)
	}

	targetReal, err := EvalSymlinksPrefix(candidate)
	if err != nil {
		return "", fmt.Errorf("storage: resolve storage_uri symlinks: %w", err)
	}
	if !IsWithinRoot(rootReal, targetReal) {
		return "", fmt.Errorf("%w: storage_uri %q resolves outside GOBY_MEDIA_ROOT", ErrOutsideRoot, storageURI)
	}
	return targetReal, nil
}

// IsWithinRoot reports whether target is equal to base or strictly inside base.
func IsWithinRoot(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// EvalSymlinksPrefix resolves symlinks for the deepest existing ancestor of p
// and appends any remaining non-existent trailing path segments. This prevents
// symlinked parent directories from escaping confinement even when the leaf
// directory has not been created yet.
func EvalSymlinksPrefix(p string) (string, error) {
	cur := filepath.Clean(p)
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p), nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

// ResolvePOSIXPath returns the confined real OS path for relPath when backend
// is a *POSIXBackend, or ("", nil) for non-POSIX backends.
func ResolvePOSIXPath(backend Backend, relPath string) (string, error) {
	posix, ok := backend.(*POSIXBackend)
	if !ok || posix == nil {
		return "", nil
	}
	return posix.ConfinedPath(relPath)
}
