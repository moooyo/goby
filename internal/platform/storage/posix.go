package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

var (
	_ Backend      = (*POSIXBackend)(nil)
	_ StreamWalker = (*POSIXBackend)(nil)
)

var errWalkPageFull = errors.New("storage: walk page full")

// POSIXBackend implements Backend over a local directory tree confined by
// Go's stdlib os.Root so symbolic links can never escape the media root.
// All operations are strictly read-only.
type POSIXBackend struct {
	rootDir   string
	root      *os.Root
	closeOnce sync.Once
	closeErr  error
}

// NewPOSIXBackend opens rootDir with os.OpenRoot for strictly read-only,
// symlink-confined media access.
func NewPOSIXBackend(rootDir string) (*POSIXBackend, error) {
	if rootDir == "" {
		return nil, fmt.Errorf("%w: empty root directory", ErrInvalidPath)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, mapPOSIXError(err)
	}
	return &POSIXBackend{
		rootDir: rootDir,
		root:    root,
	}, nil
}

// RootDir returns the root directory path passed to NewPOSIXBackend.
func (b *POSIXBackend) RootDir() string {
	return b.rootDir
}

// ConfinedPath resolves relPath to an absolute filesystem path for external
// read-only tools (such as ffmpeg/ffprobe) after verifying via os.Root and
// filepath.EvalSymlinks that the resolved regular file remains strictly within
// the storage root directory. Any symlink or traversal escaping RootDir is
// rejected with ErrOutsideRoot.
func (b *POSIXBackend) ConfinedPath(relPath string) (string, error) {
	if b == nil || b.root == nil {
		return "", fmt.Errorf("%w: nil POSIX backend", ErrInvalidPath)
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return "", err
	}
	info, err := b.root.Stat(clean)
	if err != nil {
		return "", mapPOSIXError(err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%w: %q is a directory", ErrInvalidPath, clean)
	}

	rootAbs, err := filepath.Abs(b.rootDir)
	if err != nil {
		return "", mapPOSIXError(err)
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return "", mapPOSIXError(err)
	}

	joined := filepath.Join(rootReal, filepath.FromSlash(clean))
	targetReal, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", mapPOSIXError(err)
	}

	rel, err := filepath.Rel(rootReal, targetReal)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) ||
		filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: %q resolves outside root", ErrOutsideRoot, clean)
	}
	return targetReal, nil
}

// Close releases the underlying os.Root file descriptor. It is safe to call
// multiple times.
func (b *POSIXBackend) Close() error {
	b.closeOnce.Do(func() {
		if b.root != nil {
			b.closeErr = b.root.Close()
		}
	})
	return b.closeErr
}

// Stat returns file or directory metadata for relPath within the root.
func (b *POSIXBackend) Stat(ctx context.Context, relPath string) (FileEntry, error) {
	if err := ctx.Err(); err != nil {
		return FileEntry{}, err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return FileEntry{}, err
	}
	info, err := b.root.Stat(clean)
	if err != nil {
		return FileEntry{}, mapPOSIXError(err)
	}
	return fileEntryFromInfo(clean, info), nil
}

// OpenRange opens a read-only byte range of relPath starting at offset.
// When length <= 0, the returned reader streams through EOF.
func (b *POSIXBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}
	if offset < 0 {
		return nil, fmt.Errorf("%w: negative offset %d", ErrInvalidPath, offset)
	}

	f, err := b.root.Open(clean)
	if err != nil {
		return nil, mapPOSIXError(err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, mapPOSIXError(err)
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is a directory", ErrInvalidPath, clean)
	}

	if offset >= info.Size() {
		_ = f.Close()
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, mapPOSIXError(err)
		}
	}
	if length <= 0 {
		// Return *os.File directly so callers (e.g. Direct Play) can exploit sendfile(2).
		return f, nil
	}
	return &limitedReadCloser{
		r: io.LimitReader(f, length),
		c: f,
	}, nil
}

// OpenReaderAt opens relPath for zero-copy random access via pread(2).
func (b *POSIXBackend) OpenReaderAt(ctx context.Context, relPath string) (ReaderAtCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return nil, 0, err
	}

	f, err := b.root.Open(clean)
	if err != nil {
		return nil, 0, mapPOSIXError(err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, mapPOSIXError(err)
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("%w: %q is a directory", ErrInvalidPath, clean)
	}
	return f, info.Size(), nil
}

// Walk enumerates regular files beneath prefix in deterministic UTF-8 lexical
// order of RelPath, skipping symlinks that escape the root, dangle, or form
// directory cycles.
func (b *POSIXBackend) Walk(ctx context.Context, prefix, cursor string, pageSize int) (WalkPage, error) {
	if err := ctx.Err(); err != nil {
		return WalkPage{}, err
	}
	pageSize = normalizePageSize(pageSize)

	cleanPrefix, err := cleanWalkPrefix(prefix)
	if err != nil {
		return WalkPage{}, err
	}

	if cleanPrefix != "" {
		info, err := b.root.Stat(cleanPrefix)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return WalkPage{Done: true}, nil
			}
			return WalkPage{}, mapPOSIXError(err)
		}
		if !info.IsDir() {
			if info.Mode().IsRegular() && (cursor == "" || cleanPrefix > cursor) {
				return WalkPage{
					Entries: []FileEntry{fileEntryFromInfo(cleanPrefix, info)},
					Done:    true,
				}, nil
			}
			return WalkPage{Done: true}, nil
		}
	}

	collected := make([]FileEntry, 0, min(pageSize+1, 256))
	err = b.walkDir(ctx, cleanPrefix, cursor, nil, func(entry FileEntry) error {
		collected = append(collected, entry)
		if len(collected) > pageSize {
			return errWalkPageFull
		}
		return nil
	})
	if err != nil && !errors.Is(err, errWalkPageFull) {
		return WalkPage{}, err
	}

	if len(collected) > pageSize {
		entries := collected[:pageSize]
		return WalkPage{
			Entries:    entries,
			NextCursor: entries[len(entries)-1].RelPath,
			Done:       false,
		}, nil
	}
	return WalkPage{
		Entries: collected,
		Done:    true,
	}, nil
}

// WalkStream enumerates regular files beneath prefix in deterministic UTF-8
// lexical order in a single O(N) pass, preserving os.Root symlink confinement
// and ancestor cycle detection. Traversal stops immediately when fn returns a
// non-nil error or ctx is canceled.
func (b *POSIXBackend) WalkStream(ctx context.Context, prefix string, fn func(FileEntry) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("storage: nil walk callback")
	}

	cleanPrefix, err := cleanWalkPrefix(prefix)
	if err != nil {
		return err
	}

	if cleanPrefix != "" {
		info, err := b.root.Stat(cleanPrefix)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return mapPOSIXError(err)
		}
		if !info.IsDir() {
			if info.Mode().IsRegular() {
				return fn(fileEntryFromInfo(cleanPrefix, info))
			}
			return nil
		}
	}

	return b.walkDir(ctx, cleanPrefix, "", nil, fn)
}

type walkItem struct {
	relPath   string
	sortKey   string
	isDir     bool
	isSymlink bool
	info      fs.FileInfo
}

func (b *POSIXBackend) walkDir(
	ctx context.Context,
	dirRel string,
	cursor string,
	ancestors []fs.FileInfo,
	emit func(FileEntry) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	openPath := "."
	if dirRel != "" {
		openPath = dirRel
	}

	dirFile, err := b.root.Open(openPath)
	if err != nil {
		if dirRel != "" && isSkippableWalkError(err) {
			return nil
		}
		return mapPOSIXError(err)
	}

	dirInfo, statErr := dirFile.Stat()
	rawEntries, readErr := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if statErr != nil {
		if dirRel != "" && isSkippableWalkError(statErr) {
			return nil
		}
		return mapPOSIXError(statErr)
	}
	if readErr != nil {
		if dirRel != "" && isSkippableWalkError(readErr) {
			return nil
		}
		return mapPOSIXError(readErr)
	}

	nextAncestors := append(ancestors, dirInfo)
	items := make([]walkItem, 0, len(rawEntries))

	for _, d := range rawEntries {
		name := d.Name()
		childPath := name
		if dirRel != "" {
			childPath = dirRel + "/" + name
		}

		mode := d.Type()
		switch {
		case mode.IsDir():
			dirPrefix := childPath + "/"
			if canPruneDir(dirPrefix, cursor) {
				continue
			}
			items = append(items, walkItem{
				relPath: childPath,
				sortKey: name + "/",
				isDir:   true,
			})

		case mode.IsRegular():
			if cursor != "" && childPath <= cursor {
				continue
			}
			items = append(items, walkItem{
				relPath: childPath,
				sortKey: name,
			})

		case mode&fs.ModeSymlink != 0 || mode == 0:
			// If both a file at childPath and a subtree at childPath/ are strictly
			// before cursor, skip without incurring a Stat syscall.
			if cursor != "" && childPath <= cursor && canPruneDir(childPath+"/", cursor) {
				continue
			}
			info, err := b.root.Stat(childPath)
			if err != nil {
				if isSkippableWalkError(err) {
					continue
				}
				return mapPOSIXError(err)
			}
			if info.IsDir() {
				dirPrefix := childPath + "/"
				if canPruneDir(dirPrefix, cursor) {
					continue
				}
				if mode&fs.ModeSymlink != 0 && sameFileAny(info, nextAncestors) {
					continue
				}
				items = append(items, walkItem{
					relPath:   childPath,
					sortKey:   name + "/",
					isDir:     true,
					isSymlink: mode&fs.ModeSymlink != 0,
					info:      info,
				})
			} else if info.Mode().IsRegular() {
				if cursor != "" && childPath <= cursor {
					continue
				}
				items = append(items, walkItem{
					relPath: childPath,
					sortKey: name,
					info:    info,
				})
			}
		}
	}

	// Sorting by "name/" for directories and "name" for files matches exact
	// UTF-8 byte-wise lexical order of full slash-separated RelPath values.
	slices.SortFunc(items, func(a, b walkItem) int {
		return strings.Compare(a.sortKey, b.sortKey)
	})

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.isDir {
			if err := b.walkDir(ctx, item.relPath, cursor, nextAncestors, emit); err != nil {
				return err
			}
			continue
		}

		info := item.info
		if info == nil {
			var err error
			info, err = b.root.Stat(item.relPath)
			if err != nil {
				if isSkippableWalkError(err) {
					continue
				}
				return mapPOSIXError(err)
			}
			if !info.Mode().IsRegular() {
				continue
			}
		}

		if err := emit(fileEntryFromInfo(item.relPath, info)); err != nil {
			return err
		}
	}
	return nil
}

// canPruneDir reports whether every possible file under dirPrefix (which ends
// with "/") is guaranteed to be <= cursor in UTF-8 lexical order.
func canPruneDir(dirPrefix, cursor string) bool {
	return cursor != "" && !strings.HasPrefix(cursor, dirPrefix) && dirPrefix < cursor
}

func sameFileAny(target fs.FileInfo, ancestors []fs.FileInfo) bool {
	for _, a := range ancestors {
		if os.SameFile(target, a) {
			return true
		}
	}
	return false
}

func fileEntryFromInfo(relPath string, info fs.FileInfo) FileEntry {
	return FileEntry{
		RelPath: relPath,
		Size:    info.Size(),
		MtimeNS: info.ModTime().UnixNano(),
		IsDir:   info.IsDir(),
	}
}

func mapPOSIXError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	if isPathEscapeError(err) {
		return fmt.Errorf("%w: %v", ErrOutsideRoot, err)
	}
	return err
}

func isPathEscapeError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "path escapes from parent")
}

func isSkippableWalkError(err error) bool {
	if err == nil {
		return false
	}
	if isPathEscapeError(err) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	return strings.Contains(err.Error(), "too many levels of symbolic links")
}

type limitedReadCloser struct {
	r io.Reader
	c io.Closer
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	return l.r.Read(p)
}

func (l *limitedReadCloser) Close() error {
	return l.c.Close()
}
