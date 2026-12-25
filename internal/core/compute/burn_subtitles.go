package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/blob"
)

const (
	defaultBurnSubMaxBytes     int64 = 16 << 20 // 16 MiB cap per subtitle file
	defaultBurnSubMaxFiles           = 64
	defaultBurnSubFontMaxBytes int64 = 128 << 20 // 128 MiB cap so CJK TTC font packs do not thrash
	staleBurnSubTmpAge               = 5 * time.Minute
)

type burnSubDirState struct {
	initialized  bool
	entries      map[string]*burnSubCacheEntry // keyed by clean full path
	totalBytes   int64
	lastTmpSweep time.Time
}

var (
	globalBurnSubMu   sync.Mutex
	globalBurnSubPins = make(map[string]int)
	globalBurnSubDirs = make(map[string]*burnSubDirState)
)

func pinBurnSubPathLocked(p string) {
	if p == "" {
		return
	}
	globalBurnSubPins[filepath.Clean(p)]++
}

func unpinBurnSubPathLocked(p string) {
	if p == "" {
		return
	}
	clean := filepath.Clean(p)
	if n := globalBurnSubPins[clean] - 1; n <= 0 {
		delete(globalBurnSubPins, clean)
	} else {
		globalBurnSubPins[clean] = n
	}
}

func unpinBurnSubPath(p string) {
	if p == "" {
		return
	}
	globalBurnSubMu.Lock()
	unpinBurnSubPathLocked(p)
	globalBurnSubMu.Unlock()
}

func isBurnSubPathPinnedLocked(p string) bool {
	return globalBurnSubPins[filepath.Clean(p)] > 0
}

func makeBurnPathReleaser(paths ...string) func() {
	var clean []string
	for _, p := range paths {
		if p != "" {
			clean = append(clean, filepath.Clean(p))
		}
	}
	if len(clean) == 0 {
		return func() {}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			globalBurnSubMu.Lock()
			for _, p := range clean {
				if n := globalBurnSubPins[p] - 1; n <= 0 {
					delete(globalBurnSubPins, p)
				} else {
					globalBurnSubPins[p] = n
				}
			}
			globalBurnSubMu.Unlock()
		})
	}
}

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
		if !errors.Is(err, blob.ErrNotFound) || c.customBlobs == nil || media.SameBlobStore(c.derivedBlobs, c.customBlobs) {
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

// Pin increments the active-worker refcount for each non-empty path (subtitle
// file or font directory) so concurrent cache evictions never delete files in
// use by a running transcode worker. Returns a once-guarded release callback.
func (c *BurnSubtitleCache) Pin(paths ...string) func() {
	var clean []string
	for _, p := range paths {
		if p != "" {
			clean = append(clean, filepath.Clean(p))
		}
	}
	if len(clean) == 0 {
		return func() {}
	}
	globalBurnSubMu.Lock()
	for _, p := range clean {
		globalBurnSubPins[p]++
	}
	globalBurnSubMu.Unlock()
	return makeBurnPathReleaser(clean...)
}

// PinIfPresent atomically checks that every non-empty path in paths still exists
// on disk and pins them all under globalBurnSubMu, returning (release, true).
// If any path was already evicted, it pins nothing and returns (nil, false).
func (c *BurnSubtitleCache) PinIfPresent(paths ...string) (func(), bool) {
	var clean []string
	for _, p := range paths {
		if p != "" {
			clean = append(clean, filepath.Clean(p))
		}
	}
	if len(clean) == 0 {
		return func() {}, true
	}
	globalBurnSubMu.Lock()
	for _, p := range clean {
		if _, err := os.Stat(p); err != nil {
			globalBurnSubMu.Unlock()
			return nil, false
		}
	}
	for _, p := range clean {
		globalBurnSubPins[p]++
	}
	globalBurnSubMu.Unlock()
	return makeBurnPathReleaser(clean...), true
}

func (c *BurnSubtitleCache) evictionBudgetBytes() int64 {
	if c != nil && c.maxBytes > 0 {
		return c.maxBytes
	}
	return defaultBurnSubFontMaxBytes
}

// AcquireSubtitle materializes a content-addressed text subtitle blob and
// atomically pins the resulting file against eviction until the returned
// release callback is invoked.
func (c *BurnSubtitleCache) AcquireSubtitle(ctx context.Context, subs []BurnSubtitleInput, subIdx int) (string, func(), error) {
	p, err := c.materializeSubtitle(ctx, subs, subIdx, true)
	if err != nil || p == "" {
		return "", func() {}, err
	}
	return p, makeBurnPathReleaser(p), nil
}

// MaterializeSubtitle writes a content-addressed text subtitle blob into a
// deterministic temp cache path under os.TempDir() (writable tmpfs even on
// read-only OCI containers).
func (c *BurnSubtitleCache) MaterializeSubtitle(ctx context.Context, subs []BurnSubtitleInput, subIdx int) (string, error) {
	return c.materializeSubtitle(ctx, subs, subIdx, false)
}

func (c *BurnSubtitleCache) materializeSubtitle(ctx context.Context, subs []BurnSubtitleInput, subIdx int, pin bool) (string, error) {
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
	evictBytes := c.evictionBudgetBytes()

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
		touchBurnSubEntryLocked(dir, dst, touchNow)
		if pin {
			pinBurnSubPathLocked(dst)
		}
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
	var writtenBytes int64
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
		writtenBytes = int64(len(converted))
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
		writtenBytes = written
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}

	globalBurnSubMu.Lock()
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		if _, statErr := os.Stat(dst); statErr == nil {
			touchNow := time.Now()
			if c.now != nil {
				touchNow = c.now()
			}
			touchBurnSubEntryLocked(dir, dst, touchNow)
			if pin {
				pinBurnSubPathLocked(dst)
			}
			globalBurnSubMu.Unlock()
			return dst, nil
		}
		globalBurnSubMu.Unlock()
		return "", err
	}
	touchNow := time.Now()
	if c.now != nil {
		touchNow = c.now()
	}
	_ = os.Chtimes(dst, touchNow, touchNow)
	recordBurnSubEntryLocked(dir, dst, writtenBytes, touchNow, false)
	if pin {
		pinBurnSubPathLocked(dst)
	}
	needTmpSweep := evictBurnSubCacheLocked(dir, dst, "", evictBytes, maxFiles, touchNow)
	globalBurnSubMu.Unlock()
	if needTmpSweep {
		sweepStaleBurnSubTmp(dir, touchNow)
	}
	return dst, nil
}

// AcquireFonts materializes embedded and matched shared fonts and atomically
// pins the resulting per-asset font directory against eviction until the
// returned release callback is invoked.
func (c *BurnSubtitleCache) AcquireFonts(
	ctx context.Context,
	assetID int64,
	mediaRev int32,
	attachments []BurnAttachmentInput,
	burnSubPath string,
) (string, func(), error) {
	dir, err := c.materializeFonts(ctx, assetID, mediaRev, attachments, burnSubPath, true)
	if err != nil || dir == "" {
		return "", func() {}, err
	}
	return dir, makeBurnPathReleaser(dir), nil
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
	return c.materializeFonts(ctx, assetID, mediaRev, attachments, burnSubPath, false)
}

func (c *BurnSubtitleCache) materializeFonts(
	ctx context.Context,
	assetID int64,
	mediaRev int32,
	attachments []BurnAttachmentInput,
	burnSubPath string,
	pin bool,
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
	maxFiles := c.maxFiles
	if maxFiles <= 0 {
		maxFiles = defaultBurnSubMaxFiles
	}
	evictBytes := c.evictionBudgetBytes()
	maxFontBytes := defaultBurnSubFontMaxBytes
	if c.maxBytes > maxFontBytes {
		maxFontBytes = c.maxBytes
	}

	var (
		sharedResolved      bool
		expectedSharedFiles []string
	)
	if len(sharedRefFonts) > 0 && c.sharedFonts != nil {
		if resolver, ok := c.sharedFonts.(interface {
			MatchedFontFilenames(families []string, maxFontBytes int64) []string
		}); ok {
			expectedSharedFiles = resolver.MatchedFontFilenames(sharedRefFonts, maxFontBytes)
			sharedResolved = true
		}
	} else {
		sharedResolved = true
	}
	if len(fonts) == 0 && sharedResolved && len(expectedSharedFiles) == 0 {
		return "", nil
	}

	fontsDir := filepath.Join(baseDir, fmt.Sprintf("fonts-a%d-r%d", assetID, mediaRev))
	nowFn := func() time.Time {
		if c.now != nil {
			return c.now()
		}
		return time.Now()
	}

	// Fast warm-hit check across both embedded attachments and matched shared
	// fonts so seeks reuse cached CJK font dirs without staging or copying.
	var missingFonts []BurnAttachmentInput
	existingCount := 0
	missingSharedCount := 0
	globalBurnSubMu.Lock()
	for _, att := range fonts {
		dst := filepath.Join(fontsDir, sanitizeBurnFontFilename(att))
		if _, err := os.Stat(dst); err == nil {
			existingCount++
		} else {
			missingFonts = append(missingFonts, att)
		}
	}
	if sharedResolved {
		for _, fname := range expectedSharedFiles {
			dst := filepath.Join(fontsDir, fname)
			if _, err := os.Stat(dst); err == nil {
				existingCount++
			} else {
				missingSharedCount++
			}
		}
	}
	if len(missingFonts) == 0 && sharedResolved && missingSharedCount == 0 && existingCount > 0 {
		touchNow := nowFn()
		_ = os.Chtimes(fontsDir, touchNow, touchNow)
		touchBurnSubEntryLocked(baseDir, fontsDir, touchNow)
		if pin {
			pinBurnSubPathLocked(fontsDir)
		}
		globalBurnSubMu.Unlock()
		return fontsDir, nil
	}
	tempPinned := false
	if existingCount > 0 {
		// Pin the existing font directory while staging missing fonts outside
		// globalBurnSubMu so concurrent cache eviction cannot delete already-present files.
		pinBurnSubPathLocked(fontsDir)
		tempPinned = true
	}
	globalBurnSubMu.Unlock()
	if tempPinned {
		defer func() {
			if tempPinned {
				unpinBurnSubPath(fontsDir)
			}
		}()
	}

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
	var stagedBytes int64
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
		stagedBytes += written
	}

	if len(sharedRefFonts) > 0 && c.sharedFonts != nil && (!sharedResolved || missingSharedCount > 0) {
		n, sErr := c.sharedFonts.MaterializeMatchedFonts(stageDir, sharedRefFonts, maxFontBytes)
		stagedCount += n
		if sErr != nil && firstErr == nil {
			firstErr = sErr
		}
		if n > 0 {
			// Measure exact staged directory size outside globalBurnSubMu.
			stagedBytes, _ = measureBurnSubDir(stageDir, time.Time{})
		}
	}

	if stagedCount == 0 && existingCount == 0 {
		return "", firstErr
	}

	// Commit staged files atomically under globalBurnSubMu and enforce the
	// bounded byte/entry budget across both subtitle files and font subdirs.
	globalBurnSubMu.Lock()

	materialized := existingCount
	renamedFresh := false
	var movedDeltaBytes int64
	if stagedCount > 0 {
		if _, statErr := os.Stat(fontsDir); os.IsNotExist(statErr) {
			if rerr := os.Rename(stageDir, fontsDir); rerr == nil {
				stageDir = ""
				materialized += stagedCount
				renamedFresh = true
			} else {
				if mkErr := os.MkdirAll(fontsDir, 0o700); mkErr != nil {
					if firstErr == nil {
						firstErr = mkErr
					}
				} else {
					m, delta := moveStagedFontFiles(stageDir, fontsDir, &firstErr)
					materialized += m
					movedDeltaBytes += delta
				}
			}
		} else {
			if mkErr := os.MkdirAll(fontsDir, 0o700); mkErr != nil {
				if firstErr == nil {
					firstErr = mkErr
				}
			} else {
				m, delta := moveStagedFontFiles(stageDir, fontsDir, &firstErr)
				materialized += m
				movedDeltaBytes += delta
			}
		}
	}

	if materialized == 0 {
		if tempPinned {
			unpinBurnSubPathLocked(fontsDir)
			tempPinned = false
		}
		globalBurnSubMu.Unlock()
		return "", firstErr
	}
	touchNow := nowFn()
	_ = os.Chtimes(fontsDir, touchNow, touchNow)
	if renamedFresh {
		recordBurnSubEntryLocked(baseDir, fontsDir, stagedBytes, touchNow, true)
	} else if movedDeltaBytes != 0 {
		addBurnSubDirBytesLocked(baseDir, fontsDir, movedDeltaBytes, touchNow)
	} else {
		touchBurnSubEntryLocked(baseDir, fontsDir, touchNow)
	}
	if pin {
		if tempPinned {
			tempPinned = false
		} else {
			pinBurnSubPathLocked(fontsDir)
		}
	} else if tempPinned {
		unpinBurnSubPathLocked(fontsDir)
		tempPinned = false
	}
	needTmpSweep := evictBurnSubCacheLocked(baseDir, fontsDir, burnSubPath, evictBytes, maxFiles, touchNow)
	globalBurnSubMu.Unlock()
	if needTmpSweep {
		sweepStaleBurnSubTmp(baseDir, touchNow)
	}
	return fontsDir, nil
}

func moveStagedFontFiles(stageDir, fontsDir string, firstErr *error) (moved int, deltaBytes int64) {
	entries, err := os.ReadDir(stageDir)
	if err != nil {
		if *firstErr == nil {
			*firstErr = err
		}
		return 0, 0
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		src := filepath.Join(stageDir, e.Name())
		dst := filepath.Join(fontsDir, e.Name())
		var srcSize int64
		if info, ierr := e.Info(); ierr == nil && info.Size() > 0 {
			srcSize = info.Size()
		}
		var prevSize int64
		if dstInfo, serr := os.Stat(dst); serr == nil && dstInfo.Size() > 0 {
			prevSize = dstInfo.Size()
		}
		if rerr := os.Rename(src, dst); rerr != nil {
			_ = os.Remove(src)
			if _, existsErr := os.Stat(dst); existsErr == nil {
				moved++
			} else if *firstErr == nil {
				*firstErr = rerr
			}
		} else {
			moved++
			deltaBytes += srcSize - prevSize
		}
	}
	return moved, deltaBytes
}

func (c *BurnSubtitleCache) getSubtitleSidecar(ctx context.Context, blobKey, suffix string) ([]byte, error) {
	if c.derivedBlobs != nil {
		if data, err := blob.GetSidecar(ctx, c.derivedBlobs, blobKey, suffix); err == nil {
			return data, nil
		}
	}
	if c.customBlobs != nil && !media.SameBlobStore(c.derivedBlobs, c.customBlobs) {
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

func ensureBurnSubDirStateLocked(dir string, now time.Time) (*burnSubDirState, bool) {
	cleanDir := filepath.Clean(dir)
	st := globalBurnSubDirs[cleanDir]
	if st != nil && st.initialized {
		return st, false
	}
	if st == nil {
		st = &burnSubDirState{entries: make(map[string]*burnSubCacheEntry)}
		globalBurnSubDirs[cleanDir] = st
	} else {
		st.entries = make(map[string]*burnSubCacheEntry)
		st.totalBytes = 0
	}

	entries, err := os.ReadDir(cleanDir)
	if err == nil {
		for _, entry := range entries {
			fullPath := filepath.Join(cleanDir, entry.Name())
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
				st.totalBytes += sz
				st.entries[fullPath] = &burnSubCacheEntry{
					path:    fullPath,
					size:    sz,
					modTime: latestMod,
					isDir:   true,
				}
				continue
			}
			sz := max(int64(0), info.Size())
			st.totalBytes += sz
			st.entries[fullPath] = &burnSubCacheEntry{
				path:    fullPath,
				size:    sz,
				modTime: info.ModTime(),
			}
		}
	}
	st.initialized = true
	st.lastTmpSweep = now
	return st, true
}

func recordBurnSubEntryLocked(dir, fullPath string, size int64, modTime time.Time, isDir bool) {
	st := globalBurnSubDirs[filepath.Clean(dir)]
	if st == nil || !st.initialized {
		return
	}
	cleanPath := filepath.Clean(fullPath)
	sz := max(int64(0), size)
	if prev, ok := st.entries[cleanPath]; ok {
		st.totalBytes -= prev.size
	}
	st.entries[cleanPath] = &burnSubCacheEntry{
		path:    cleanPath,
		size:    sz,
		modTime: modTime,
		isDir:   isDir,
	}
	st.totalBytes += sz
	if st.totalBytes < 0 {
		st.totalBytes = 0
	}
}

func addBurnSubDirBytesLocked(dir, fullPath string, deltaBytes int64, modTime time.Time) {
	st := globalBurnSubDirs[filepath.Clean(dir)]
	if st == nil || !st.initialized {
		return
	}
	cleanPath := filepath.Clean(fullPath)
	if prev, ok := st.entries[cleanPath]; ok {
		next := max(int64(0), prev.size+deltaBytes)
		st.totalBytes += next - prev.size
		if st.totalBytes < 0 {
			st.totalBytes = 0
		}
		prev.size = next
		prev.modTime = modTime
		return
	}
	sz := max(int64(0), deltaBytes)
	st.entries[cleanPath] = &burnSubCacheEntry{
		path:    cleanPath,
		size:    sz,
		modTime: modTime,
		isDir:   true,
	}
	st.totalBytes += sz
}

func touchBurnSubEntryLocked(dir, fullPath string, modTime time.Time) {
	st := globalBurnSubDirs[filepath.Clean(dir)]
	if st == nil || !st.initialized {
		return
	}
	if ent, ok := st.entries[filepath.Clean(fullPath)]; ok {
		ent.modTime = modTime
	}
}

func sweepStaleBurnSubTmp(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".tmp") {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil {
			continue
		}
		if now.Sub(info.ModTime()) > staleBurnSubTmpAge {
			_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
		}
	}
}

func evictBurnSubCacheLocked(dir, keepPath, keepPath2 string, maxBytes int64, maxFiles int, now time.Time) (needTmpSweep bool) {
	st, scanned := ensureBurnSubDirStateLocked(dir, now)
	if !scanned && now.Sub(st.lastTmpSweep) >= staleBurnSubTmpAge {
		needTmpSweep = true
		st.lastTmpSweep = now
	}
	if st.totalBytes <= maxBytes && len(st.entries) <= maxFiles {
		return needTmpSweep
	}

	items := make([]burnSubCacheEntry, 0, len(st.entries))
	for _, ent := range st.entries {
		items = append(items, *ent)
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].modTime.Equal(items[j].modTime) {
			return items[i].modTime.Before(items[j].modTime)
		}
		return items[i].path < items[j].path
	})

	cleanKeep1 := filepath.Clean(keepPath)
	cleanKeep2 := ""
	if keepPath2 != "" {
		cleanKeep2 = filepath.Clean(keepPath2)
	}

	for _, item := range items {
		if st.totalBytes <= maxBytes && len(st.entries) <= maxFiles {
			break
		}
		if item.path == cleanKeep1 || (cleanKeep2 != "" && item.path == cleanKeep2) || isBurnSubPathPinnedLocked(item.path) {
			continue
		}
		var rmErr error
		if item.isDir {
			rmErr = os.RemoveAll(item.path)
		} else {
			rmErr = os.Remove(item.path)
		}
		if rmErr == nil || os.IsNotExist(rmErr) {
			delete(st.entries, item.path)
			st.totalBytes -= item.size
			if st.totalBytes < 0 {
				st.totalBytes = 0
			}
			if !scanned {
				needTmpSweep = true
				st.lastTmpSweep = now
			}
		}
	}
	return needTmpSweep
}
