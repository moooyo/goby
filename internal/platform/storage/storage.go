package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync/atomic"
)

// DefaultWalkPageSize is used by Backend.Walk when pageSize <= 0.
const DefaultWalkPageSize = 1000

// StagePreviewDir is reserved at the root of each library for curated preview sidecars.
const StagePreviewDir = ".goby-previews"

var (
	// ErrNotFound is returned when the requested relative path does not exist.
	ErrNotFound = errors.New("storage: not found")
	// ErrInvalidPath is returned when a path is malformed, empty, absolute,
	// contains backslashes, or attempts parent-directory traversal.
	ErrInvalidPath = errors.New("storage: invalid path")
	// ErrOutsideRoot is returned when a path or symbolic link resolves outside
	// the storage root.
	ErrOutsideRoot = errors.New("storage: path escapes root")
	// ErrColdOriginDenied is returned when a storage I/O method is invoked from
	// a hot-plane context marked with WithColdOriginDenied.
	ErrColdOriginDenied = errors.New("storage: cold origin access denied in hot-plane context")

	coldOriginViolations atomic.Int64
)

type coldOriginDeniedKey struct{}
type knownSizeKey struct{}
type knownHeadKey struct{}

// WithKnownSize attaches a caller-known file size (>= 0) to ctx so remote
// range bridges and OpenReaderAt helpers can skip a redundant Stat/HEAD call.
func WithKnownSize(ctx context.Context, size int64) context.Context {
	if size < 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, knownSizeKey{}, size)
}

// KnownSizeFromContext returns a caller-supplied file size attached via WithKnownSize.
func KnownSizeFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	sz, ok := ctx.Value(knownSizeKey{}).(int64)
	if !ok || sz < 0 {
		return 0, false
	}
	return sz, true
}

// WithKnownHead attaches a caller-supplied file head prefix ([0, len(head)))
// (typically the 64 KiB Phase 1 fingerprint head window) so Phase 2 probing and
// remote range proxies can serve [0, len(head)) directly from RAM without
// re-opening or re-downloading the first 64 KiB.
func WithKnownHead(ctx context.Context, head []byte) context.Context {
	if len(head) == 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, knownHeadKey{}, head)
}

// KnownHeadFromContext returns a caller-supplied file head prefix attached via WithKnownHead.
func KnownHeadFromContext(ctx context.Context) ([]byte, bool) {
	if ctx == nil {
		return nil, false
	}
	head, ok := ctx.Value(knownHeadKey{}).([]byte)
	if !ok || len(head) == 0 {
		return nil, false
	}
	return head, true
}

// WithColdOriginDenied returns a context that rejects any cold-origin media
// storage I/O. Hot-plane HTTP routes install this marker automatically so
// non-playback browsing and control endpoints can never silently wake NAS or
// remote storage.
func WithColdOriginDenied(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, coldOriginDeniedKey{}, true)
}

// IsColdOriginDenied reports whether ctx prohibits cold-origin media storage I/O.
func IsColdOriginDenied(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	denied, _ := ctx.Value(coldOriginDeniedKey{}).(bool)
	return denied
}

// CheckOriginContext enforces the cold-origin boundary at physical storage
// entry points, recording a violation metric and returning ErrColdOriginDenied
// when ctx carries WithColdOriginDenied.
func CheckOriginContext(ctx context.Context) error {
	if IsColdOriginDenied(ctx) {
		coldOriginViolations.Add(1)
		return ErrColdOriginDenied
	}
	return nil
}

// ColdOriginViolations returns the cumulative number of blocked cold-origin
// storage I/O attempts initiated from hot-plane contexts.
func ColdOriginViolations() int64 {
	return coldOriginViolations.Load()
}

// FileEntry describes a file or directory within a read-only storage root.
type FileEntry struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
	MtimeNS int64  `json:"mtime_ns"`
	ETag    string `json:"etag,omitempty"`
	IsDir   bool   `json:"is_dir,omitempty"`
}

// WalkPage is a single deterministic lexical-order page returned by Backend.Walk.
type WalkPage struct {
	Entries    []FileEntry
	NextCursor string
	Done       bool
}

// ReaderAtCloser combines io.ReaderAt and io.Closer for zero-copy random access
// by pure-Go media parsers (kernel/probe, kernel/cmaf).
type ReaderAtCloser interface {
	io.ReaderAt
	io.Closer
}

// ReadSeekCloser combines io.ReadSeeker and io.Closer for zero-copy HTTP
// delivery via http.ServeContent (e.g. *os.File on POSIXBackend).
type ReadSeekCloser interface {
	io.ReadSeeker
	io.Closer
}

// SeekableOpener is an optional fast-path interface implemented by backends
// that can return a seekable handle (such as *os.File confined by os.Root)
// directly so http.ServeContent preserves kernel sendfile(2) zero-copy for both
// full responses and bounded HTTP 206 byte ranges.
type SeekableOpener interface {
	OpenSeekable(ctx context.Context, relPath string) (ReadSeekCloser, int64, error)
}

// SizedReaderAtOpener is an optional fast-path interface implemented by remote
// backends (S3, WebDAV) that can construct a ReaderAtCloser from an already-known
// object size without issuing an extra Stat/HeadObject/HEAD round-trip.
type SizedReaderAtOpener interface {
	OpenReaderAtWithSize(ctx context.Context, relPath string, size int64) (ReaderAtCloser, error)
}

// OpenReaderAtWithKnownSize opens a random-access reader using knownSize when
// >= 0 and supported by backend, avoiding a redundant Stat/HEAD call on remote
// storage while falling back to backend.OpenReaderAt otherwise.
func OpenReaderAtWithKnownSize(ctx context.Context, backend Backend, relPath string, knownSize int64) (ReaderAtCloser, int64, error) {
	if knownSize >= 0 {
		if so, ok := backend.(SizedReaderAtOpener); ok {
			ra, err := so.OpenReaderAtWithSize(ctx, relPath, knownSize)
			if err != nil {
				return nil, 0, err
			}
			return ra, knownSize, nil
		}
	}
	return backend.OpenReaderAt(ctx, relPath)
}

// BackendOpener resolves a library storage URI into a cached, read-only Backend.
// Satisfied by both *BackendRegistry and *ConfinedCache.
type BackendOpener interface {
	BackendForURI(storageURI string) (Backend, error)
}

// Backend defines the read-only media storage primitives shared across POSIX,
// in-memory, and future remote object/network backends (S3, WebDAV).
type Backend interface {
	// Walk enumerates regular files in deterministic UTF-8 lexical order of
	// slash-normalized RelPath. When prefix is non-empty, only entries matching
	// prefix or residing beneath prefix/ are returned. When cursor is non-empty,
	// only entries with RelPath > cursor are returned.
	Walk(ctx context.Context, prefix, cursor string, pageSize int) (WalkPage, error)

	// Stat returns metadata for the file or directory at relPath.
	Stat(ctx context.Context, relPath string) (FileEntry, error)

	// OpenRange opens a read-only stream starting at byte offset. When
	// length <= 0, the stream reads through EOF. If offset >= file size,
	// an empty reader returning io.EOF is returned without error.
	OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error)

	// OpenReaderAt opens a random-access reader and returns the file size in bytes.
	OpenReaderAt(ctx context.Context, relPath string) (ReaderAtCloser, int64, error)

	// Close releases resources held by the backend.
	Close() error
}

// StreamWalker is an optional fast-path interface implemented by backends that
// can stream entries in a single pass without repeating root traversal per page.
type StreamWalker interface {
	WalkStream(ctx context.Context, prefix string, fn func(FileEntry) error) error
}

// WalkOptions tunes optional streaming walk behavior such as pre-stat filename
// filtering, pre-descent directory pruning, and bounded worker concurrency.
// Zero values preserve backend defaults.
type WalkOptions struct {
	// NameFilter, when non-nil, is invoked with each regular file's base name
	// before issuing a Stat syscall. Returning false skips the file without
	// calling Stat or emitting it.
	NameFilter func(name string) bool

	// DirFilter, when non-nil, is invoked with each subdirectory's base name
	// before descending into it. Returning false prunes the entire subtree
	// without opening, listing, or statting any descendant.
	DirFilter func(name string) bool

	// Workers overrides the concurrent directory/stat worker count for this walk
	// when > 0. Zero uses the backend's configured default.
	Workers int
}

// FilteredStreamWalker is an optional fast-path interface implemented by backends
// that can apply pre-stat filename filtering and configurable concurrency in a
// single streaming traversal pass.
type FilteredStreamWalker interface {
	WalkStreamFiltered(ctx context.Context, prefix string, opts WalkOptions, fn func(FileEntry) error) error
}

// DirStreamWalker is an optional fast-path interface implemented by backends
// that can traverse directories concurrently without imposing global lexical
// ordering across sibling subtrees. Each invocation of fn delivers the complete
// set of matching regular files discovered in one directory (dir is "" for the
// storage root or the slash-normalized directory path) on a single consumer
// goroutine, so fn does not need internal synchronization.
type DirStreamWalker interface {
	WalkDirs(ctx context.Context, prefix string, opts WalkOptions, fn func(dir string, entries []FileEntry) error) error
}

// DirReader is an optional fast-path interface implemented by backends that can
// list immediate children of a single directory (relDir == "" or "." for root)
// without recursive traversal or repeated Stat probes.
type DirReader interface {
	ReadDir(ctx context.Context, relDir string) ([]FileEntry, error)
}

// CleanRelPath validates and slash-normalizes a storage-relative path.
// It rejects empty paths, NUL bytes, absolute paths, backslashes, root dots,
// and any ".." path traversal segments.
func CleanRelPath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("%w: path contains NUL byte", ErrInvalidPath)
	}
	if strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("%w: path contains backslash", ErrInvalidPath)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: absolute path %q", ErrInvalidPath, p)
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: traversal segment in %q", ErrInvalidPath, p)
		}
	}
	cleaned := path.Clean(p)
	if cleaned == "" || cleaned == "." || cleaned == ".." ||
		strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: invalid path %q", ErrInvalidPath, p)
	}
	return cleaned, nil
}

// cleanWalkPrefix validates an optional Walk prefix. An empty prefix means the
// storage root itself.
func cleanWalkPrefix(prefix string) (string, error) {
	if prefix == "" {
		return "", nil
	}
	return CleanRelPath(prefix)
}

func cleanDirArg(relDir string) (string, error) {
	if relDir == "" || relDir == "." {
		return "", nil
	}
	return CleanRelPath(relDir)
}

func isImmediateChild(relPath, cleanDir string) bool {
	if cleanDir == "" {
		return relPath != "" && !strings.Contains(relPath, "/")
	}
	prefix := cleanDir + "/"
	if !strings.HasPrefix(relPath, prefix) {
		return false
	}
	rest := relPath[len(prefix):]
	return rest != "" && !strings.Contains(rest, "/")
}

func normalizePageSize(pageSize int) int {
	if pageSize <= 0 {
		return DefaultWalkPageSize
	}
	return pageSize
}

func matchesPrefix(relPath, prefix string) bool {
	if prefix == "" {
		return true
	}
	if relPath == prefix {
		return true
	}
	return len(relPath) > len(prefix) &&
		strings.HasPrefix(relPath, prefix) &&
		relPath[len(prefix)] == '/'
}
