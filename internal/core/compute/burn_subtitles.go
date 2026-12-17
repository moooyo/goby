package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/blob"
)

const (
	defaultBurnSubMaxBytes     int64 = 16 << 20 // 16 MiB cap so 64 MiB OCI tmpfs cannot be exhausted
	defaultBurnSubMaxFiles           = 64
	defaultBurnSubFontMaxBytes int64 = 32 << 20
	staleBurnSubTmpAge               = 5 * time.Minute
)

var globalBurnSubMu sync.Mutex

// FontMaterializer supplies shared server-side font files (e.g. GOBY_FONT_DIR)
// matched against ASS subtitle font references during burn-in materialization.
type FontMaterializer interface {
	Count() int
	MaterializeMatchedFonts(destDir string, families []string, maxTotalBytes int64) (int, error)
}

// BurnSubtitleInput aliases media.SubtitleMeta directly so mediaplane callers
// pass asset subtitle slices with zero struct mirroring or slice copying.
type BurnSubtitleInput = media.SubtitleMeta

// BurnAttachmentInput aliases media.AttachmentMeta directly so mediaplane callers
// pass asset attachment slices with zero struct mirroring or slice copying.
type BurnAttachmentInput = media.AttachmentMeta

// BurnSubtitleCacheConfig configures bounded tmpfs materialization of text
// subtitles and matched font attachments for local worker burn-in.
type BurnSubtitleCacheConfig struct {
	CustomBlobs  blob.Store
	DerivedBlobs blob.Store
	SharedFonts  FontMaterializer
	Dir          string
	MaxBytes     int64
	MaxFiles     int
	Now          func() time.Time
}

// BurnSubtitleCache manages deterministic, bounded tmpfs caching of content-
// addressed text subtitles and per-asset font directories for burn-in transcodes.
type BurnSubtitleCache struct {
	customBlobs  blob.Store
	derivedBlobs blob.Store
	sharedFonts  FontMaterializer
	dir          string
	maxBytes     int64
	maxFiles     int
	now          func() time.Time
}

// NewBurnSubtitleCache constructs a BurnSubtitleCache.
func NewBurnSubtitleCache(cfg BurnSubtitleCacheConfig) *BurnSubtitleCache {
	return &BurnSubtitleCache{
		customBlobs:  cfg.CustomBlobs,
		derivedBlobs: cfg.DerivedBlobs,
		sharedFonts:  cfg.SharedFonts,
		dir:          cfg.Dir,
		maxBytes:     cfg.MaxBytes,
		maxFiles:     cfg.MaxFiles,
		now:          cfg.Now,
	}
}

func sameBlobStore(a, b blob.Store) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Kind() == reflect.Pointer {
		return va.Pointer() == vb.Pointer()
	}
	return va.Comparable() && va.Interface() == vb.Interface()
}

func (c *BurnSubtitleCache) openSubtitleBlob(ctx context.Context, blobKey string, isExternal bool) (io.ReadCloser, int64, error) {
	if !isExternal {
		if c.derivedBlobs == nil {
			return nil, 0, blob.ErrNotFound
		}
		return c.derivedBlobs.Get(ctx, blobKey)
	}
	if c.derivedBlobs != nil {
		rc, size, err := c.derivedBlobs.Get(ctx, blobKey)
		if err == nil {
			return rc, size, nil
		}
		if !errors.Is(err, blob.ErrNotFound) || c.customBlobs == nil || sameBlobStore(c.derivedBlobs, c.customBlobs) {
			return nil, 0, err
		}
	}
	if c.customBlobs != nil {
		return c.customBlobs.Get(ctx, blobKey)
	}
	return nil, 0, blob.ErrNotFound
}

// HasSharedFonts reports whether a non-empty shared font library is attached.
func (c *BurnSubtitleCache) HasSharedFonts() bool {
	return c != nil && c.sharedFonts != nil && c.sharedFonts.Count() > 0
}

// MaterializeSubtitle writes a content-addressed text subtitle blob into a
// deterministic temp cache path under os.TempDir() (writable tmpfs even on
// read-only OCI containers).
func (c *BurnSubtitleCache) MaterializeSubtitle(ctx context.Context, subs []BurnSubtitleInput, subIdx int) (string, error) {
	if c == nil || (c.derivedBlobs == nil && c.customBlobs == nil) || subIdx < 0 {
		return "", nil
	}
	var target *BurnSubtitleInput
	for i := range subs {
		if subs[i].Index == subIdx {
			target = &subs[i]
			break
		}
	}
	if target == nil || !blob.IsValidKey(target.BlobKey) {
		return "", nil
	}
	ext := ".ass"
	convertCodec := ""
	switch strings.ToLower(strings.TrimSpace(target.Codec)) {
	case "ass":
		ext = ".ass"
	case "ssa":
		ext = ".ssa"
	case "vtt", "webvtt":
		convertCodec = "vtt"
	case "srt", "subrip":
		convertCodec = "srt"
	default:
		return "", nil
	}

	dir := c.dir
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "goby-burn-subs")
	}
	maxBytes := c.maxBytes
	if maxBytes <= 0 {
		maxBytes = defaultBurnSubMaxBytes
	}
	maxFiles := c.maxFiles
	if maxFiles <= 0 {
		maxFiles = defaultBurnSubMaxFiles
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, target.BlobKey+ext)

	globalBurnSubMu.Lock()
	if _, err := os.Stat(dst); err == nil {
		touchNow := time.Now()
		if c.now != nil {
			touchNow = c.now()
		}
		_ = os.Chtimes(dst, touchNow, touchNow)
		globalBurnSubMu.Unlock()
		return dst, nil
	}
	globalBurnSubMu.Unlock()

	rc, _, err := c.openSubtitleBlob(ctx, target.BlobKey, target.IsExternal)
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()

	tmp, err := os.CreateTemp(dir, target.BlobKey+"-*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if convertCodec != "" {
		raw, readErr := io.ReadAll(io.LimitReader(rc, maxBytes+1))
		if readErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return "", readErr
		}
		if int64(len(raw)) > maxBytes {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return "", fmt.Errorf("subtitle blob %s exceeds burn-in cache cap (%d > %d bytes)", target.BlobKey, len(raw), maxBytes)
		}
		converted, convErr := subtitle.ToASS(convertCodec, raw)
		if convErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return "", convErr
		}
		if int64(len(converted)) > maxBytes {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return "", fmt.Errorf("converted ASS subtitle blob %s exceeds burn-in cache cap (%d > %d bytes)", target.BlobKey, len(converted), maxBytes)
		}
		if _, werr := tmp.Write(converted); werr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return "", werr
		}
	} else {
		written, copyErr := io.Copy(tmp, io.LimitReader(rc, maxBytes+1))
		if copyErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return "", copyErr
		}
		if written > maxBytes {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return "", fmt.Errorf("subtitle blob %s exceeds burn-in cache cap (%d > %d bytes)", target.BlobKey, written, maxBytes)
		}
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}

	globalBurnSubMu.Lock()
	defer globalBurnSubMu.Unlock()

	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		if _, statErr := os.Stat(dst); statErr == nil {
			return dst, nil
		}
		return "", err
	}
	touchNow := time.Now()
	if c.now != nil {
		touchNow = c.now()
	}
	_ = os.Chtimes(dst, touchNow, touchNow)
	evictBurnSubCacheLocked(dir, dst, "", maxBytes, maxFiles, touchNow)
	return dst, nil
}

// MaterializeFonts writes embedded font attachments (e.g. MKV ASS fonts) and
// any matched shared fonts from GOBY_FONT_DIR into a deterministic per-asset
// subdirectory inside the burn-subtitle cache dir so libass can load them.
// Heavy blob reads and font file copies execute outside globalBurnSubMu into a
// temporary staging directory; the global lock is held only for atomic move,
// LRU timestamp refresh, and bounded cache eviction.
func (c *BurnSubtitleCache) MaterializeFonts(
	ctx context.Context,
	assetID int64,
	mediaRev int32,
	attachments []BurnAttachmentInput,
	burnSubPath string,
) (string, error) {
	if c == nil {
		return "", nil
	}
	var fonts []BurnAttachmentInput
	if c.derivedBlobs != nil {
		for _, att := range attachments {
			if isFontAttachment(att) {
				fonts = append(fonts, att)
			}
		}
	}

	var sharedRefFonts []string
	if c.sharedFonts != nil && c.sharedFonts.Count() > 0 && burnSubPath != "" {
		ext := strings.ToLower(filepath.Ext(burnSubPath))
		if ext == ".ass" || ext == ".ssa" {
			blobKey := strings.TrimSuffix(filepath.Base(burnSubPath), filepath.Ext(burnSubPath))
			if blob.IsValidKey(blobKey) {
				if rawManifest, serr := c.getSubtitleSidecar(ctx, blobKey, blob.SidecarASSFonts); serr == nil && len(rawManifest) > 0 {
					var analysis subtitle.ASSFontAnalysis
					if uerr := json.Unmarshal(rawManifest, &analysis); uerr == nil {
						sharedRefFonts = analysis.ReferencedFonts
					}
				}
			}
		}
	}
	if len(fonts) == 0 && len(sharedRefFonts) == 0 {
		return "", nil
	}

	baseDir := c.dir
	if baseDir == "" {
		baseDir = filepath.Join(os.TempDir(), "goby-burn-subs")
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return "", err
	}
	maxBytes := c.maxBytes
	if maxBytes <= 0 {
		maxBytes = defaultBurnSubMaxBytes
	}
	maxFiles := c.maxFiles
	if maxFiles <= 0 {
		maxFiles = defaultBurnSubMaxFiles
	}
	maxFontBytes := defaultBurnSubFontMaxBytes
	if c.maxBytes > maxFontBytes {
		maxFontBytes = c.maxBytes
	}

	fontsDir := filepath.Join(baseDir, fmt.Sprintf("fonts-a%d-r%d", assetID, mediaRev))
	nowFn := func() time.Time {
		if c.now != nil {
			return c.now()
		}
		return time.Now()
	}

	// Fast warm-hit check when only embedded attachments are required and every
	// attachment is already present on disk.
	var missingFonts []BurnAttachmentInput
	existingCount := 0
	globalBurnSubMu.Lock()
	for _, att := range fonts {
		dst := filepath.Join(fontsDir, sanitizeBurnFontFilename(att))
		if _, err := os.Stat(dst); err == nil {
			existingCount++
		} else {
			missingFonts = append(missingFonts, att)
		}
	}
	if len(missingFonts) == 0 && len(sharedRefFonts) == 0 && existingCount > 0 {
		touchNow := nowFn()
		_ = os.Chtimes(fontsDir, touchNow, touchNow)
		globalBurnSubMu.Unlock()
		return fontsDir, nil
	}
	globalBurnSubMu.Unlock()

	// Stage all missing embedded fonts and matched shared fonts into a unique
	// temporary directory outside globalBurnSubMu so heavy disk/blob I/O never
	// blocks concurrent subtitle or font cache lookups.
	stageDir, err := os.MkdirTemp(baseDir, fmt.Sprintf("fonts-a%d-r%d-*.tmp", assetID, mediaRev))
	if err != nil {
		return "", err
	}
	defer func() {
		if stageDir != "" {
			_ = os.RemoveAll(stageDir)
		}
	}()

	stagedCount := 0
	var firstErr error
	for _, att := range missingFonts {
		rc, _, getErr := c.derivedBlobs.Get(ctx, att.BlobKey)
		if getErr != nil {
			if firstErr == nil {
				firstErr = getErr
			}
			continue
		}
		stageFile := filepath.Join(stageDir, sanitizeBurnFontFilename(att))
		f, cerr := os.OpenFile(stageFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if cerr != nil {
			_ = rc.Close()
			if firstErr == nil {
				firstErr = cerr
			}
			continue
		}
		written, copyErr := io.Copy(f, io.LimitReader(rc, maxFontBytes+1))
		_ = rc.Close()
		closeErr := f.Close()
		if copyErr != nil {
			_ = os.Remove(stageFile)
			if firstErr == nil {
				firstErr = copyErr
			}
			continue
		}
		if closeErr != nil {
			_ = os.Remove(stageFile)
			if firstErr == nil {
				firstErr = closeErr
			}
			continue
		}
		if written > maxFontBytes {
			_ = os.Remove(stageFile)
			continue
		}
		stagedCount++
	}

	if len(sharedRefFonts) > 0 && c.sharedFonts != nil {
		n, sErr := c.sharedFonts.MaterializeMatchedFonts(stageDir, sharedRefFonts, maxFontBytes)
		stagedCount += n
		if sErr != nil && firstErr == nil {
			firstErr = sErr
		}
	}

	if stagedCount == 0 && existingCount == 0 {
		return "", firstErr
	}

	// Commit staged files atomically under globalBurnSubMu and enforce the
	// bounded byte/entry budget across both subtitle files and font subdirs.
	globalBurnSubMu.Lock()
	defer globalBurnSubMu.Unlock()

	materialized := existingCount
	if stagedCount > 0 {
		if _, statErr := os.Stat(fontsDir); os.IsNotExist(statErr) {
			if rerr := os.Rename(stageDir, fontsDir); rerr == nil {
				stageDir = ""
				materialized += stagedCount
			} else {
				if mkErr := os.MkdirAll(fontsDir, 0o700); mkErr != nil {
					if firstErr == nil {
						firstErr = mkErr
					}
				} else {
					materialized += moveStagedFontFiles(stageDir, fontsDir, &firstErr)
				}
			}
		} else {
			if mkErr := os.MkdirAll(fontsDir, 0o700); mkErr != nil {
				if firstErr == nil {
					firstErr = mkErr
				}
			} else {
				materialized += moveStagedFontFiles(stageDir, fontsDir, &firstErr)
			}
		}
	}

	if materialized == 0 {
		return "", firstErr
	}
	touchNow := nowFn()
	_ = os.Chtimes(fontsDir, touchNow, touchNow)
	evictBurnSubCacheLocked(baseDir, fontsDir, burnSubPath, maxBytes, maxFiles, touchNow)
	return fontsDir, nil
}

func moveStagedFontFiles(stageDir, fontsDir string, firstErr *error) int {
	entries, err := os.ReadDir(stageDir)
	if err != nil {
		if *firstErr == nil {
			*firstErr = err
		}
		return 0
	}
	moved := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		src := filepath.Join(stageDir, e.Name())
		dst := filepath.Join(fontsDir, e.Name())
		if rerr := os.Rename(src, dst); rerr != nil {
			_ = os.Remove(src)
			if _, existsErr := os.Stat(dst); existsErr == nil {
				moved++
			} else if *firstErr == nil {
				*firstErr = rerr
			}
		} else {
			moved++
		}
	}
	return moved
}

func (c *BurnSubtitleCache) getSubtitleSidecar(ctx context.Context, blobKey, suffix string) ([]byte, error) {
	if c.derivedBlobs != nil {
		if data, err := blob.GetSidecar(ctx, c.derivedBlobs, blobKey, suffix); err == nil {
			return data, nil
		}
	}
	if c.customBlobs != nil && !sameBlobStore(c.derivedBlobs, c.customBlobs) {
		if data, err := blob.GetSidecar(ctx, c.customBlobs, blobKey, suffix); err == nil {
			return data, nil
		}
	}
	return nil, blob.ErrNotFound
}

func isFontAttachment(att BurnAttachmentInput) bool {
	return blob.IsValidKey(att.BlobKey) && subtitle.IsFontAttachment(att.Filename, att.MimeType)
}

func sanitizeBurnFontFilename(att BurnAttachmentInput) string {
	extFromMime := func(mime string) string {
		switch strings.ToLower(strings.TrimSpace(mime)) {
		case "font/otf", "application/vnd.ms-opentype", "application/x-font-otf":
			return ".otf"
		case "font/collection":
			return ".ttc"
		case "font/woff", "application/font-woff":
			return ".woff"
		case "font/woff2", "application/font-woff2":
			return ".woff2"
		default:
			return ".ttf"
		}
	}
	normalized := strings.ReplaceAll(strings.TrimSpace(att.Filename), "\\", "/")
	base := filepath.Base(normalized)
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, "\x00\r\n") {
		return att.BlobKey + extFromMime(att.MimeType)
	}
	switch strings.ToLower(filepath.Ext(base)) {
	case ".ttf", ".otf", ".ttc", ".woff", ".woff2":
		return base
	default:
		return base + extFromMime(att.MimeType)
	}
}

type burnSubCacheEntry struct {
	path    string
	size    int64
	modTime time.Time
	isDir   bool
}

func measureBurnSubDir(dirPath string, dirModTime time.Time) (int64, time.Time) {
	var total int64
	latest := dirModTime
	_ = filepath.WalkDir(dirPath, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if sz := info.Size(); sz > 0 {
			total += sz
		}
		if info.ModTime().After(latest) {
			latest = info.ModTime()
		}
		return nil
	})
	return total, latest
}

func evictBurnSubCacheLocked(dir, keepPath, keepPath2 string, maxBytes int64, maxFiles int, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	items := make([]burnSubCacheEntry, 0, len(entries))
	var totalBytes int64
	for _, entry := range entries {
		fullPath := filepath.Join(dir, entry.Name())
		info, statErr := entry.Info()
		if statErr != nil {
			continue
		}
		if strings.HasSuffix(entry.Name(), ".tmp") {
			if now.Sub(info.ModTime()) > staleBurnSubTmpAge {
				_ = os.RemoveAll(fullPath)
			}
			continue
		}
		if entry.IsDir() {
			sz, latestMod := measureBurnSubDir(fullPath, info.ModTime())
			totalBytes += sz
			items = append(items, burnSubCacheEntry{
				path:    fullPath,
				size:    sz,
				modTime: latestMod,
				isDir:   true,
			})
			continue
		}
		sz := info.Size()
		if sz < 0 {
			sz = 0
		}
		totalBytes += sz
		items = append(items, burnSubCacheEntry{
			path:    fullPath,
			size:    sz,
			modTime: info.ModTime(),
		})
	}
	if totalBytes <= maxBytes && len(items) <= maxFiles {
		return
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].modTime.Equal(items[j].modTime) {
			return items[i].modTime.Before(items[j].modTime)
		}
		return items[i].path < items[j].path
	})
	remaining := len(items)
	for _, item := range items {
		if totalBytes <= maxBytes && remaining <= maxFiles {
			break
		}
		if item.path == keepPath || (keepPath2 != "" && item.path == keepPath2) {
			continue
		}
		var rmErr error
		if item.isDir {
			rmErr = os.RemoveAll(item.path)
		} else {
			rmErr = os.Remove(item.path)
		}
		if rmErr == nil || os.IsNotExist(rmErr) {
			totalBytes -= item.size
			remaining--
		}
	}
}
