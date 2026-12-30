package mediaplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/blob"
)

const (
	// SharedFontKeyPrefix identifies a font served from the operator-configured
	// read-only shared font directory (GOBY_FONT_DIR) rather than an asset's
	// embedded attachments JSONB.
	SharedFontKeyPrefix = "shared-"

	maxSharedFontFiles          = 4096
	sharedFontIndexCacheVersion = 1
)

type sharedFontDiskCache struct {
	Version int                                 `json:"version"`
	Entries map[string]sharedFontDiskCacheEntry `json:"entries"`
}

type sharedFontDiskCacheEntry struct {
	Size    int64                    `json:"size"`
	MtimeNS int64                    `json:"mtime_ns"`
	SHA256  string                   `json:"sha256"`
	Faces   []subtitle.FontFaceNames `json:"faces,omitempty"`
	Valid   bool                     `json:"valid,omitempty"`
	Scanned bool                     `json:"scanned,omitempty"`
}

// SharedFontEntry describes one indexed font file inside a SharedFontLibrary.
type SharedFontEntry struct {
	Key      string
	RelPath  string
	Filename string
	Size     int64
	Faces    []subtitle.FontFaceNames
	Valid    bool
}

// SharedFontMatch identifies one matched font file + TTC face index from a
// SharedFontLibrary for an ASS/SSA subtitle track.
type SharedFontMatch struct {
	Key       string
	FaceIndex uint32
	Filename  string
	RelPath   string
}

type sharedFontIndex struct {
	byKey  map[string]SharedFontEntry
	byName map[string][]SharedFontMatch
	order  []SharedFontEntry
}

// SharedFontLibrary provides read-only, os.Root-confined access and in-memory
// SFNT family/full/PostScript name indexing over an operator-managed font
// directory (GOBY_FONT_DIR). All read operations are lock-free via atomic
// snapshot pointers and safe for concurrent use.
type SharedFontLibrary struct {
	dir            string
	root           *os.Root
	mu             sync.Mutex
	indexCachePath string
	idx            atomic.Pointer[sharedFontIndex]
}

// SetIndexCachePath configures an optional JSON file path used by Scan to
// persist (relPath, size, mtime_ns) -> (sha256, faces) entries across restarts
// so unchanged font files skip file reads, SHA-256 hashing, and HarfBuzz IPC.
func (l *SharedFontLibrary) SetIndexCachePath(cachePath string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.indexCachePath = strings.TrimSpace(cachePath)
	l.mu.Unlock()
}

func (l *SharedFontLibrary) getIndexCachePath() string {
	l.mu.Lock()
	p := l.indexCachePath
	l.mu.Unlock()
	return p
}

func loadSharedFontDiskCache(cachePath string) (map[string]sharedFontDiskCacheEntry, bool) {
	if cachePath == "" {
		return nil, false
	}
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		return nil, false
	}
	var disk sharedFontDiskCache
	if err := json.Unmarshal(raw, &disk); err != nil || disk.Version != sharedFontIndexCacheVersion || disk.Entries == nil {
		return nil, false
	}
	return disk.Entries, true
}

func saveSharedFontDiskCache(cachePath string, entries map[string]sharedFontDiskCacheEntry) {
	if cachePath == "" {
		return
	}
	raw, err := json.Marshal(sharedFontDiskCache{
		Version: sharedFontIndexCacheVersion,
		Entries: entries,
	})
	if err != nil {
		return
	}
	dir := filepath.Dir(cachePath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".font-index-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, cachePath); err != nil {
		_ = os.Remove(tmpPath)
	}
}

// IsSharedFontKey reports whether key has the canonical "shared-<64 lowercase hex>" format.
func IsSharedFontKey(key string) bool {
	if !strings.HasPrefix(key, SharedFontKeyPrefix) {
		return false
	}
	hexPart := key[len(SharedFontKeyPrefix):]
	if len(hexPart) != 64 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// OpenSharedFontLibraryDeferred validates dir and opens its confined os.Root
// without scanning font files yet. Callers with a warm goby-cpu-worker pool
// invoke Scan(ctx, scanner) after helper startup so SFNT/TTC name indexing uses
// HarfBuzz scan_font_names over zero-copy SCM_RIGHTS + mmap.
// Passing an empty dir returns (nil, nil).
func OpenSharedFontLibraryDeferred(dir string) (*SharedFontLibrary, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil, nil
	}
	absDir, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("mediaplane: resolve font dir %q: %w", dir, err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("mediaplane: stat font dir %q: %w", absDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("mediaplane: font dir %q is not a directory", absDir)
	}
	root, err := os.OpenRoot(absDir)
	if err != nil {
		return nil, fmt.Errorf("mediaplane: open confined font dir %q: %w", absDir, err)
	}

	lib := &SharedFontLibrary{
		dir:  absDir,
		root: root,
	}
	lib.idx.Store(&sharedFontIndex{
		byKey:  make(map[string]SharedFontEntry),
		byName: make(map[string][]SharedFontMatch),
	})
	return lib, nil
}

// OpenSharedFontLibrary opens dir through os.Root and scans up to 4,096 font
// files (.ttf, .otf, .ttc, .woff, .woff2), indexing their OpenType/TrueType
// name tables in memory without retaining raw font bytes in RAM.
// Passing an empty dir returns (nil, nil).
func OpenSharedFontLibrary(dir string) (*SharedFontLibrary, error) {
	return OpenSharedFontLibraryWithScanner(context.Background(), dir, nil)
}

// OpenSharedFontLibraryWithScanner opens dir and indexes fonts preferring
// scanner (typically HarfBuzz `scan_font_names` in goby-cpu-worker over
// zero-copy SCM_RIGHTS + mmap), falling back to filename-stem indexing when
// scanner is nil or unavailable.
func OpenSharedFontLibraryWithScanner(ctx context.Context, dir string, scanner ExternalFontNameScanner) (*SharedFontLibrary, error) {
	lib, err := OpenSharedFontLibraryDeferred(dir)
	if err != nil || lib == nil {
		return lib, err
	}
	if err := lib.Scan(ctx, scanner); err != nil {
		_ = lib.Close()
		return nil, err
	}
	return lib, nil
}

// Scan walks the confined font directory and atomically replaces the in-memory
// name index. When an index cache path is configured via SetIndexCachePath,
// unchanged (relPath, size, mtime_ns) entries reuse their persisted SHA-256 and
// SFNT face names with zero file opens, zero hashing, and zero HarfBuzz IPC.
func (l *SharedFontLibrary) Scan(ctx context.Context, scanner ExternalFontNameScanner) error {
	if l == nil || l.root == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	type walkedFont struct {
		rel     string
		size    int64
		mtimeNS int64
	}
	var walked []walkedFont
	walkErr := fs.WalkDir(l.root.FS(), ".", func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		if !IsFontAttachment(d.Name(), "") {
			return nil
		}
		if len(walked) >= maxSharedFontFiles {
			return fs.SkipAll
		}
		fi, infoErr := d.Info()
		if infoErr != nil || fi.Size() <= 0 || fi.Size() > maxFontSubsetInputBytes {
			return nil
		}
		walked = append(walked, walkedFont{
			rel:     p,
			size:    fi.Size(),
			mtimeNS: fi.ModTime().UnixNano(),
		})
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return fmt.Errorf("mediaplane: scan font dir %q: %w", l.dir, walkErr)
	}
	slices.SortFunc(walked, func(a, b walkedFont) int {
		return strings.Compare(a.rel, b.rel)
	})

	cachePath := l.getIndexCachePath()
	cachedEntries, cacheLoaded := loadSharedFontDiskCache(cachePath)
	var nextCache map[string]sharedFontDiskCacheEntry
	if cachePath != "" {
		nextCache = make(map[string]sharedFontDiskCacheEntry, len(walked))
	}
	cacheDirty := false

	next := &sharedFontIndex{
		byKey:  make(map[string]SharedFontEntry, len(walked)),
		byName: make(map[string][]SharedFontMatch, len(walked)*2),
		order:  make([]SharedFontEntry, 0, len(walked)),
	}

	for _, wf := range walked {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel := wf.rel

		var (
			shaHex  string
			size    int64
			faces   []subtitle.FontFaceNames
			valid   bool
			scanned bool
		)

		ce, hasCached := cachedEntries[rel]
		hasCachedHash := hasCached && ce.Size == wf.size && ce.MtimeNS == wf.mtimeNS && blob.IsValidKey(ce.SHA256)
		if hasCachedHash {
			shaHex = ce.SHA256
			size = ce.Size
			key := SharedFontKeyPrefix + shaHex
			if _, dup := next.byKey[key]; dup {
				if nextCache != nil {
					nextCache[rel] = ce
				}
				continue
			}
			if scanner == nil || ce.Scanned {
				faces = ce.Faces
				valid = ce.Valid
				scanned = ce.Scanned
				if nextCache != nil {
					nextCache[rel] = ce
				}
			}
		}

		if shaHex == "" || (scanner != nil && !scanned) {
			f, err := l.root.Open(rel)
			if err != nil {
				continue
			}
			mtimeNS := wf.mtimeNS
			if shaHex == "" {
				hasher := sha256.New()
				n, copyErr := io.Copy(hasher, io.LimitReader(f, maxFontSubsetInputBytes+1))
				if copyErr != nil || n == 0 || n > maxFontSubsetInputBytes {
					_ = f.Close()
					continue
				}
				shaHex = hex.EncodeToString(hasher.Sum(nil))
				size = n
				if fi, statErr := f.Stat(); statErr == nil && fi.Size() == n {
					mtimeNS = fi.ModTime().UnixNano()
				}
				key := SharedFontKeyPrefix + shaHex
				if _, dup := next.byKey[key]; dup {
					_ = f.Close()
					if nextCache != nil {
						nextCache[rel] = sharedFontDiskCacheEntry{
							Size:    size,
							MtimeNS: mtimeNS,
							SHA256:  shaHex,
						}
						cacheDirty = true
					}
					continue
				}
			}
			if scanner != nil {
				if _, seekErr := f.Seek(0, io.SeekStart); seekErr == nil {
					if hbFaces, hbValid, serr := scanner(ctx, f, nil); serr == nil {
						faces = hbFaces
						valid = hbValid
						scanned = true
					}
				}
			}
			_ = f.Close()

			if nextCache != nil {
				nextCache[rel] = sharedFontDiskCacheEntry{
					Size:    size,
					MtimeNS: mtimeNS,
					SHA256:  shaHex,
					Faces:   faces,
					Valid:   valid,
					Scanned: scanned,
				}
				cacheDirty = true
			}
		}

		key := SharedFontKeyPrefix + shaHex
		filename := path.Base(rel)
		entry := SharedFontEntry{
			Key:      key,
			RelPath:  rel,
			Filename: filename,
			Size:     size,
			Faces:    faces,
			Valid:    valid,
		}
		next.byKey[key] = entry
		next.order = append(next.order, entry)

		addName := func(norm string, faceIdx uint32) {
			if norm == "" {
				return
			}
			for _, existing := range next.byName[norm] {
				if existing.Key == key && existing.FaceIndex == faceIdx {
					return
				}
			}
			next.byName[norm] = append(next.byName[norm], SharedFontMatch{
				Key:       key,
				FaceIndex: faceIdx,
				Filename:  filename,
				RelPath:   rel,
			})
		}

		if valid && len(faces) > 0 {
			for _, face := range faces {
				for _, n := range face.Names {
					addName(subtitle.NormalizeASSFontName(n), face.FaceIndex)
				}
			}
		}
		if !valid || len(faces) <= 1 {
			stem := strings.TrimSuffix(filename, path.Ext(filename))
			addName(subtitle.NormalizeASSFontName(stem), 0)
		}
	}

	l.idx.Store(next)

	if nextCache != nil {
		if (cacheLoaded && len(nextCache) != len(cachedEntries)) || (!cacheLoaded && len(nextCache) > 0) {
			cacheDirty = true
		}
		if cacheDirty {
			saveSharedFontDiskCache(cachePath, nextCache)
		}
	}
	return nil
}

func (l *SharedFontLibrary) snapshot() *sharedFontIndex {
	if l == nil {
		return nil
	}
	return l.idx.Load()
}

// Close releases the underlying confined os.Root descriptor.
func (l *SharedFontLibrary) Close() error {
	if l == nil || l.root == nil {
		return nil
	}
	return l.root.Close()
}

// Count returns the number of unique font files indexed in this library.
func (l *SharedFontLibrary) Count() int {
	snap := l.snapshot()
	if snap == nil {
		return 0
	}
	return len(snap.order)
}

// LookupKey returns the indexed metadata for a shared font key.
func (l *SharedFontLibrary) LookupKey(key string) (SharedFontEntry, bool) {
	if !IsSharedFontKey(key) {
		return SharedFontEntry{}, false
	}
	snap := l.snapshot()
	if snap == nil {
		return SharedFontEntry{}, false
	}
	e, ok := snap.byKey[key]
	return e, ok
}

// OpenFontFile opens an indexed shared font as a read-only *os.File through the
// confined os.Root so callers can pass the FD directly via SCM_RIGHTS to
// goby-cpu-worker for zero-copy mmap subsetting.
func (l *SharedFontLibrary) OpenFontFile(key string) (*os.File, SharedFontEntry, error) {
	entry, ok := l.LookupKey(key)
	if !ok || l.root == nil {
		return nil, SharedFontEntry{}, ErrBlobNotFound
	}
	f, err := l.root.Open(entry.RelPath)
	if err != nil {
		return nil, SharedFontEntry{}, ErrBlobNotFound
	}
	return f, entry, nil
}

// ReadFont reads the raw bytes of an indexed shared font through the confined
// os.Root, enforcing maxFontSubsetInputBytes.
func (l *SharedFontLibrary) ReadFont(key string) ([]byte, SharedFontEntry, error) {
	f, entry, err := l.OpenFontFile(key)
	if err != nil {
		return nil, SharedFontEntry{}, err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxFontSubsetInputBytes+1))
	if err != nil {
		return nil, SharedFontEntry{}, err
	}
	if len(data) == 0 || len(data) > maxFontSubsetInputBytes {
		return nil, SharedFontEntry{}, errors.New("mediaplane: shared font exceeds size cap")
	}
	return data, entry, nil
}

// MatchReferencedFonts returns deduplicated shared font matches for any
// normalized ASS font name in referencedFonts, preserving deterministic order.
func (l *SharedFontLibrary) MatchReferencedFonts(referencedFonts []string) []SharedFontMatch {
	snap := l.snapshot()
	if snap == nil || len(referencedFonts) == 0 || len(snap.byName) == 0 {
		return nil
	}
	type matchKey struct {
		key  string
		face uint32
	}
	seen := make(map[matchKey]struct{})
	var out []SharedFontMatch

	for _, raw := range referencedFonts {
		norm := subtitle.NormalizeASSFontName(raw)
		if norm == "" {
			continue
		}
		for _, m := range snap.byName[norm] {
			mk := matchKey{key: m.Key, face: m.FaceIndex}
			if _, dup := seen[mk]; dup {
				continue
			}
			seen[mk] = struct{}{}
			out = append(out, m)
		}
	}
	return out
}

func sharedFontMaterializedFilename(m SharedFontMatch) string {
	ext := strings.ToLower(path.Ext(m.Filename))
	switch ext {
	case ".ttf", ".otf", ".ttc", ".woff", ".woff2":
	default:
		ext = ".ttf"
	}
	return m.Key + ext
}

// MatchedFontFilenames returns the deduplicated destination filenames that
// MaterializeMatchedFonts places in dstDir for referencedFonts, excluding files
// exceeding maxFontBytes. Used by BurnSubtitleCache for zero-I/O warm hits.
func (l *SharedFontLibrary) MatchedFontFilenames(referencedFonts []string, maxFontBytes int64) []string {
	if l == nil || len(referencedFonts) == 0 {
		return nil
	}
	if maxFontBytes <= 0 {
		maxFontBytes = maxFontSubsetInputBytes
	}
	matches := l.MatchReferencedFonts(referencedFonts)
	if len(matches) == 0 {
		return nil
	}
	snap := l.snapshot()
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if _, dup := seen[m.Key]; dup {
			continue
		}
		seen[m.Key] = struct{}{}
		if snap != nil {
			if entry, ok := snap.byKey[m.Key]; ok && (entry.Size <= 0 || entry.Size > maxFontBytes) {
				continue
			}
		}
		out = append(out, sharedFontMaterializedFilename(m))
	}
	return out
}

// MaterializeMatchedFonts hardlinks (when on the same filesystem) or streams via
// io.Copy any shared font files matching referencedFonts into dstDir for
// server-side libass burn-in without loading large CJK TTC files onto the Go heap.
// Returns the number of materialized font files present in dstDir.
func (l *SharedFontLibrary) MaterializeMatchedFonts(dstDir string, referencedFonts []string, maxFontBytes int64) (int, error) {
	if l == nil || dstDir == "" || len(referencedFonts) == 0 {
		return 0, nil
	}
	if maxFontBytes <= 0 {
		maxFontBytes = maxFontSubsetInputBytes
	}
	matches := l.MatchReferencedFonts(referencedFonts)
	if len(matches) == 0 {
		return 0, nil
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return 0, err
	}

	seenKeys := make(map[string]struct{}, len(matches))
	materialized := 0
	var firstErr error
	for _, m := range matches {
		if _, dup := seenKeys[m.Key]; dup {
			continue
		}
		seenKeys[m.Key] = struct{}{}

		dst := filepath.Join(dstDir, sharedFontMaterializedFilename(m))
		if _, err := os.Stat(dst); err == nil {
			materialized++
			continue
		}

		srcFile, entry, err := l.OpenFontFile(m.Key)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		srcInfo, statErr := srcFile.Stat()
		if statErr != nil || !srcInfo.Mode().IsRegular() || srcInfo.Size() <= 0 {
			_ = srcFile.Close()
			if statErr != nil && firstErr == nil {
				firstErr = statErr
			}
			continue
		}
		if srcInfo.Size() > maxFontBytes || srcInfo.Size() > maxFontSubsetInputBytes {
			_ = srcFile.Close()
			continue
		}

		// Zero-copy hardlink fast path when dstDir shares a filesystem with l.dir
		// and lstat confirms the path matches the confined os.Root file handle.
		if l.dir != "" && entry.RelPath != "" {
			srcPath := filepath.Join(l.dir, filepath.FromSlash(entry.RelPath))
			if lstatInfo, lerr := os.Lstat(srcPath); lerr == nil && os.SameFile(srcInfo, lstatInfo) {
				if linkErr := os.Link(srcPath, dst); linkErr == nil || os.IsExist(linkErr) {
					_ = srcFile.Close()
					materialized++
					continue
				}
			}
		}

		// Cross-filesystem fallback: stream directly via io.Copy without buffering
		// up to 128 MiB CJK TTC files onto the Go heap.
		tmp, err := os.CreateTemp(dstDir, m.Key+"-*.tmp")
		if err != nil {
			_ = srcFile.Close()
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		tmpName := tmp.Name()
		written, copyErr := io.Copy(tmp, io.LimitReader(srcFile, maxFontBytes+1))
		_ = srcFile.Close()
		closeErr := tmp.Close()
		if copyErr != nil {
			_ = os.Remove(tmpName)
			if firstErr == nil {
				firstErr = copyErr
			}
			continue
		}
		if closeErr != nil {
			_ = os.Remove(tmpName)
			if firstErr == nil {
				firstErr = closeErr
			}
			continue
		}
		if written <= 0 || written > maxFontBytes {
			_ = os.Remove(tmpName)
			continue
		}
		if rErr := os.Rename(tmpName, dst); rErr != nil {
			_ = os.Remove(tmpName)
			if firstErr == nil {
				firstErr = rErr
			}
			continue
		}
		materialized++
	}
	if materialized == 0 && firstErr != nil {
		return 0, firstErr
	}
	return materialized, nil
}
