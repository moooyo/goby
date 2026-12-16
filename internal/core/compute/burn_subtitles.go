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
	"github.com/moooyo/goby/internal/kernel/hwspec"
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

// ReadInlineBurnSubtitleFile reads a materialized text subtitle file into memory
// when its size fits within hwspec.MaxInlineBurnSubtitleBytes (4 MiB).
func ReadInlineBurnSubtitleFile(path string) ([]byte, string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > hwspec.MaxInlineBurnSubtitleBytes {
		return nil, "", false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 || len(raw) > hwspec.MaxInlineBurnSubtitleBytes {
		return nil, "", false
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext == "" {
		ext = ".srt"
	}
	return raw, ext, true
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
	evictBurnSubCacheLocked(dir, dst, maxBytes, maxFiles, touchNow)
	return dst, nil
}

// MaterializeFonts writes embedded font attachments (e.g. MKV ASS fonts) and
// any matched shared fonts from GOBY_FONT_DIR into a deterministic per-asset
// subdirectory inside the burn-subtitle cache dir so libass can load them.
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
	fontsDir := filepath.Join(baseDir, fmt.Sprintf("fonts-a%d-r%d", assetID, mediaRev))
	if err := os.MkdirAll(fontsDir, 0o700); err != nil {
		return "", err
	}

	maxFontBytes := defaultBurnSubFontMaxBytes
	if c.maxBytes > maxFontBytes {
		maxFontBytes = c.maxBytes
	}

	materialized := 0
	var firstErr error
	for _, att := range fonts {
		dst := filepath.Join(fontsDir, sanitizeBurnFontFilename(att))
		globalBurnSubMu.Lock()
		_, statErr := os.Stat(dst)
		globalBurnSubMu.Unlock()
		if statErr == nil {
			materialized++
			continue
		}

		rc, _, err := c.derivedBlobs.Get(ctx, att.BlobKey)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		tmp, err := os.CreateTemp(fontsDir, att.BlobKey+"-*.tmp")
		if err != nil {
			_ = rc.Close()
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		tmpName := tmp.Name()
		written, copyErr := io.Copy(tmp, io.LimitReader(rc, maxFontBytes+1))
		_ = rc.Close()
		if copyErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			if firstErr == nil {
				firstErr = copyErr
			}
			continue
		}
		if written > maxFontBytes {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			continue
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpName)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		globalBurnSubMu.Lock()
		if err := os.Rename(tmpName, dst); err != nil {
			_ = os.Remove(tmpName)
			if _, existsErr := os.Stat(dst); existsErr == nil {
				materialized++
			} else if firstErr == nil {
				firstErr = err
			}
		} else {
			materialized++
		}
		globalBurnSubMu.Unlock()
	}

	if len(sharedRefFonts) > 0 && c.sharedFonts != nil {
		globalBurnSubMu.Lock()
		n, sErr := c.sharedFonts.MaterializeMatchedFonts(fontsDir, sharedRefFonts, maxFontBytes)
		globalBurnSubMu.Unlock()
		materialized += n
		if sErr != nil && firstErr == nil {
			firstErr = sErr
		}
	}

	if materialized == 0 {
		return "", firstErr
	}
	return fontsDir, nil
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

type burnSubCacheFile struct {
	path    string
	size    int64
	modTime time.Time
}

func evictBurnSubCacheLocked(dir, keepPath string, maxBytes int64, maxFiles int, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	files := make([]burnSubCacheFile, 0, len(entries))
	var totalBytes int64
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		fullPath := filepath.Join(dir, entry.Name())
		info, statErr := entry.Info()
		if statErr != nil {
			continue
		}
		if strings.HasSuffix(entry.Name(), ".tmp") {
			if now.Sub(info.ModTime()) > staleBurnSubTmpAge {
				_ = os.Remove(fullPath)
			}
			continue
		}
		sz := info.Size()
		if sz < 0 {
			sz = 0
		}
		totalBytes += sz
		files = append(files, burnSubCacheFile{
			path:    fullPath,
			size:    sz,
			modTime: info.ModTime(),
		})
	}
	if totalBytes <= maxBytes && len(files) <= maxFiles {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.Before(files[j].modTime)
		}
		return files[i].path < files[j].path
	})
	remaining := len(files)
	for _, f := range files {
		if totalBytes <= maxBytes && remaining <= maxFiles {
			break
		}
		if f.path == keepPath {
			continue
		}
		if err := os.Remove(f.path); err == nil || os.IsNotExist(err) {
			totalBytes -= f.size
			remaining--
		}
	}
}
