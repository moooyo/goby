package compute

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
)

const (
	defaultBurnSubMaxBytes     int64 = 16 << 20 // 16 MiB cap so 64 MiB OCI tmpfs cannot be exhausted
	defaultBurnSubMaxFiles           = 64
	defaultBurnSubFontMaxBytes int64 = 32 << 20
	staleBurnSubTmpAge               = 5 * time.Minute
)

var globalBurnSubMu sync.Mutex

// readInlineBurnSubtitleFile reads a materialized text subtitle file into memory
// when its size fits within ffmpeg.MaxInlineBurnSubtitleBytes (4 MiB) so remote
// stateless workers can burn in text subtitles without local tmpfs dependencies.
func readInlineBurnSubtitleFile(path string) ([]byte, string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > ffmpeg.MaxInlineBurnSubtitleBytes {
		return nil, "", false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 || len(raw) > ffmpeg.MaxInlineBurnSubtitleBytes {
		return nil, "", false
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext == "" {
		ext = ".srt"
	}
	return raw, ext, true
}

// MaterializeBurnSubtitle writes a content-addressed subtitle blob into a
// deterministic temp cache path under os.TempDir() (writable tmpfs even on
// read-only OCI containers) so FFmpeg's subtitles filter can burn it in.
func (a *Adapter) MaterializeBurnSubtitle(ctx context.Context, subs []mediaplane.SubtitleMeta, subIdx int) (string, error) {
	if a.blobs == nil || subIdx < 0 {
		return "", nil
	}
	var target *mediaplane.SubtitleMeta
	for i := range subs {
		if subs[i].Index == subIdx {
			target = &subs[i]
			break
		}
	}
	if target == nil || !blob.IsValidKey(target.BlobKey) {
		return "", nil
	}
	ext := ".srt"
	switch strings.ToLower(strings.TrimSpace(target.Codec)) {
	case "ass":
		ext = ".ass"
	case "ssa":
		ext = ".ssa"
	case "vtt", "webvtt":
		ext = ".vtt"
	case "srt", "subrip":
		ext = ".srt"
	default:
		// Only text subtitles can be passed to FFmpeg's subtitles= filter.
		return "", nil
	}

	dir := a.burnSubDir
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "goby-burn-subs")
	}
	maxBytes := a.burnSubMaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultBurnSubMaxBytes
	}
	maxFiles := a.burnSubMaxFiles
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
		if a.now != nil {
			touchNow = a.now()
		}
		_ = os.Chtimes(dst, touchNow, touchNow)
		globalBurnSubMu.Unlock()
		return dst, nil
	}
	globalBurnSubMu.Unlock()

	rc, _, err := a.blobs.Get(ctx, target.BlobKey)
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()

	tmp, err := os.CreateTemp(dir, target.BlobKey+"-*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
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
	if a.now != nil {
		touchNow = a.now()
	}
	_ = os.Chtimes(dst, touchNow, touchNow)
	evictBurnSubCacheLocked(dir, dst, maxBytes, maxFiles, touchNow)
	return dst, nil
}

// materializeBurnSubtitleFonts writes embedded font attachments (e.g. MKV ASS fonts)
// and any matched shared fonts from GOBY_FONT_DIR into a deterministic per-asset
// subdirectory inside the burn-subtitle cache dir so libass can load them via
// FFmpeg's `subtitles=...:fontsdir=...` option.
func (a *Adapter) materializeBurnSubtitleFonts(
	ctx context.Context,
	assetID int64,
	mediaRev int32,
	attachments []mediaplane.AttachmentMeta,
	burnSubPath string,
) (string, error) {
	var fonts []mediaplane.AttachmentMeta
	if a.blobs != nil {
		for _, att := range attachments {
			if isFontAttachment(att) {
				fonts = append(fonts, att)
			}
		}
	}

	var sharedRefFonts []string
	if a.sharedFonts != nil && a.sharedFonts.Count() > 0 && burnSubPath != "" {
		ext := strings.ToLower(filepath.Ext(burnSubPath))
		if ext == ".ass" || ext == ".ssa" {
			if rawSub, rErr := os.ReadFile(burnSubPath); rErr == nil && len(rawSub) > 0 {
				analysis := subtitle.AnalyzeASS(rawSub)
				sharedRefFonts = analysis.ReferencedFonts
			}
		}
	}
	if len(fonts) == 0 && len(sharedRefFonts) == 0 {
		return "", nil
	}

	baseDir := a.burnSubDir
	if baseDir == "" {
		baseDir = filepath.Join(os.TempDir(), "goby-burn-subs")
	}
	fontsDir := filepath.Join(baseDir, fmt.Sprintf("fonts-a%d-r%d", assetID, mediaRev))
	if err := os.MkdirAll(fontsDir, 0o700); err != nil {
		return "", err
	}

	maxFontBytes := defaultBurnSubFontMaxBytes
	if a.burnSubMaxBytes > maxFontBytes {
		maxFontBytes = a.burnSubMaxBytes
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

		rc, _, err := a.blobs.Get(ctx, att.BlobKey)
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

	if len(sharedRefFonts) > 0 && a.sharedFonts != nil {
		globalBurnSubMu.Lock()
		n, sErr := a.sharedFonts.MaterializeMatchedFonts(fontsDir, sharedRefFonts, maxFontBytes)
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

func isFontAttachment(att mediaplane.AttachmentMeta) bool {
	if !blob.IsValidKey(att.BlobKey) {
		return false
	}
	mime := strings.ToLower(strings.TrimSpace(att.MimeType))
	if strings.HasPrefix(mime, "font/") {
		return true
	}
	switch mime {
	case "application/x-truetype-font",
		"application/vnd.ms-opentype",
		"application/font-sfnt",
		"application/font-woff",
		"application/font-woff2",
		"application/x-font-ttf",
		"application/x-font-otf":
		return true
	}
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(att.Filename))) {
	case ".ttf", ".otf", ".ttc", ".woff", ".woff2":
		return true
	default:
		return false
	}
}

func sanitizeBurnFontFilename(att mediaplane.AttachmentMeta) string {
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
