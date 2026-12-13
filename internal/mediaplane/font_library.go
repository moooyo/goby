package mediaplane

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/moooyo/goby/internal/kernel/subtitle"
)

const (
	// SharedFontKeyPrefix identifies a font served from the operator-configured
	// read-only shared font directory (GOBY_FONT_DIR) rather than an asset's
	// embedded media_attachments table.
	SharedFontKeyPrefix = "shared-"

	maxSharedFontFiles = 4096
)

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

// SharedFontLibrary provides read-only, os.Root-confined access and in-memory
// SFNT family/full/PostScript name indexing over an operator-managed font
// directory (GOBY_FONT_DIR). After construction all read operations are
// lock-free and safe for concurrent use.
type SharedFontLibrary struct {
	dir    string
	root   *os.Root
	byKey  map[string]SharedFontEntry
	byName map[string][]SharedFontMatch
	order  []SharedFontEntry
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

// OpenSharedFontLibrary opens dir through os.Root and scans up to 4,096 font
// files (.ttf, .otf, .ttc, .woff, .woff2), indexing their OpenType/TrueType
// name tables in memory without retaining raw font bytes in RAM.
// Passing an empty dir returns (nil, nil).
func OpenSharedFontLibrary(dir string) (*SharedFontLibrary, error) {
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
		dir:    absDir,
		root:   root,
		byKey:  make(map[string]SharedFontEntry),
		byName: make(map[string][]SharedFontMatch),
	}

	var relPaths []string
	walkErr := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, wErr error) error {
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
		if len(relPaths) >= maxSharedFontFiles {
			return fs.SkipAll
		}
		relPaths = append(relPaths, p)
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		_ = root.Close()
		return nil, fmt.Errorf("mediaplane: scan font dir %q: %w", absDir, walkErr)
	}
	sort.Strings(relPaths)

	for _, rel := range relPaths {
		f, err := root.Open(rel)
		if err != nil {
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(f, maxFontSubsetInputBytes+1))
		_ = f.Close()
		if readErr != nil || len(data) == 0 || len(data) > maxFontSubsetInputBytes {
			continue
		}

		sum := sha256.Sum256(data)
		key := SharedFontKeyPrefix + hex.EncodeToString(sum[:])
		if _, dup := lib.byKey[key]; dup {
			continue
		}

		faces, valid := subtitle.ParseSFNTNames(data)
		filename := path.Base(rel)
		entry := SharedFontEntry{
			Key:      key,
			RelPath:  rel,
			Filename: filename,
			Size:     int64(len(data)),
			Faces:    faces,
			Valid:    valid,
		}
		lib.byKey[key] = entry
		lib.order = append(lib.order, entry)

		addName := func(norm string, faceIdx uint32) {
			if norm == "" {
				return
			}
			for _, existing := range lib.byName[norm] {
				if existing.Key == key && existing.FaceIndex == faceIdx {
					return
				}
			}
			lib.byName[norm] = append(lib.byName[norm], SharedFontMatch{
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

	return lib, nil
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
	if l == nil {
		return 0
	}
	return len(l.order)
}

// LookupKey returns the indexed metadata for a shared font key.
func (l *SharedFontLibrary) LookupKey(key string) (SharedFontEntry, bool) {
	if l == nil || !IsSharedFontKey(key) {
		return SharedFontEntry{}, false
	}
	e, ok := l.byKey[key]
	return e, ok
}

// ReadFont reads the raw bytes of an indexed shared font through the confined
// os.Root, enforcing maxFontSubsetInputBytes.
func (l *SharedFontLibrary) ReadFont(key string) ([]byte, SharedFontEntry, error) {
	entry, ok := l.LookupKey(key)
	if !ok {
		return nil, SharedFontEntry{}, ErrBlobNotFound
	}
	f, err := l.root.Open(entry.RelPath)
	if err != nil {
		return nil, SharedFontEntry{}, ErrBlobNotFound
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
	if l == nil || len(referencedFonts) == 0 || len(l.byName) == 0 {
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
		for _, m := range l.byName[norm] {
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

// MaterializeMatchedFonts copies (or hardlinks where supported) any shared font
// files matching referencedFonts into dstDir for server-side libass burn-in.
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

		ext := strings.ToLower(path.Ext(m.Filename))
		switch ext {
		case ".ttf", ".otf", ".ttc", ".woff", ".woff2":
		default:
			ext = ".ttf"
		}
		dst := filepath.Join(dstDir, m.Key+ext)
		if _, err := os.Stat(dst); err == nil {
			materialized++
			continue
		}

		data, _, err := l.ReadFont(m.Key)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if int64(len(data)) > maxFontBytes {
			continue
		}
		tmp, err := os.CreateTemp(dstDir, m.Key+"-*.tmp")
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		tmpName := tmp.Name()
		if _, wErr := tmp.Write(data); wErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			if firstErr == nil {
				firstErr = wErr
			}
			continue
		}
		if cErr := tmp.Close(); cErr != nil {
			_ = os.Remove(tmpName)
			if firstErr == nil {
				firstErr = cErr
			}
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
