package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

// --- Adapter: compute.Scheduler -> mediaplane.TranscodeProvider ---

type poolBusyError struct {
	err           error
	retryAfterSec int
}

func (e poolBusyError) Error() string          { return e.err.Error() }
func (e poolBusyError) Unwrap() error          { return e.err }
func (e poolBusyError) PoolExhausted() bool    { return true }
func (e poolBusyError) RetryAfterSeconds() int { return e.retryAfterSec }

const (
	defaultBurnSubMaxBytes int64 = 16 << 20 // 16 MiB cap so 64 MiB OCI tmpfs cannot be exhausted
	defaultBurnSubMaxFiles       = 64
	staleBurnSubTmpAge           = 5 * time.Minute
)

var globalBurnSubMu sync.Mutex

type schedulerTranscodeAdapter struct {
	scheduler     *compute.Scheduler
	blobs         blob.Store
	warmPool      *gpupool.Pool
	internalURL   string
	signer        *ticket.Signer
	now           func() time.Time
	computeRouter *computeRouter
	logger        *slog.Logger

	burnSubDir      string
	burnSubMaxBytes int64
	burnSubMaxFiles int

	hwMu    sync.RWMutex
	localHW ffmpeg.HardwareMatrix
}

var (
	_ mediaplane.TranscodeProvider            = (*schedulerTranscodeAdapter)(nil)
	_ mediaplane.ProgressiveTranscodeProvider = (*schedulerTranscodeAdapter)(nil)
	_ mediaplane.MediaFrameTranscodeProvider  = (*schedulerTranscodeAdapter)(nil)
)

// CachesSegments reports that compute.Scheduler already writes emitted segments
// into the shared segcache.Store and coalesces in-flight segment requests, so
// mediaplane skips wrapping EnsureSegment in segcache.GetOrCompute (avoiding
// duplicate L1/S3 Put writes).
func (a *schedulerTranscodeAdapter) CachesSegments() bool {
	return a.scheduler != nil
}

// SetLocalHardware configures the local node's probed hardware acceleration
// matrix for direct progressive transcode streams.
func (a *schedulerTranscodeAdapter) SetLocalHardware(hw ffmpeg.HardwareMatrix) {
	a.hwMu.Lock()
	a.localHW = hw
	a.hwMu.Unlock()
}

func (a *schedulerTranscodeAdapter) getLocalHardware() ffmpeg.HardwareMatrix {
	a.hwMu.RLock()
	hw := a.localHW
	a.hwMu.RUnlock()
	return hw
}

func (a *schedulerTranscodeAdapter) EnsureSegment(ctx context.Context, req mediaplane.TranscodeRequest) ([]byte, error) {
	if a.scheduler == nil {
		return nil, mediaplane.ErrNoTranscoder
	}
	if a.computeRouter != nil {
		return a.computeRouter.RouteOrLocal(ctx, req)
	}
	return a.ensureSegmentLocal(ctx, req)
}

func (a *schedulerTranscodeAdapter) StreamSegment(
	ctx context.Context,
	req mediaplane.TranscodeRequest,
	writeChunk func([]byte) error,
) (bool, error) {
	if a.scheduler == nil {
		return false, mediaplane.ErrNoTranscoder
	}
	if a.computeRouter != nil {
		return a.computeRouter.RouteOrLocalStream(ctx, req, writeChunk)
	}
	return a.streamSegmentLocal(ctx, req, writeChunk)
}

func (a *schedulerTranscodeAdapter) StreamSegmentFrames(
	ctx context.Context,
	req mediaplane.TranscodeRequest,
	writePart func(hdr mediaframe.Header, payload []byte) error,
) (bool, error) {
	if a.scheduler == nil {
		return false, mediaplane.ErrNoTranscoder
	}
	if a.computeRouter != nil {
		streamKey := computeOwnerKey(req.Asset.AssetID, req.Asset.MediaRevision, req.ProfileHash, req.Track)
		return a.computeRouter.RouteOrLocalMediaFrames(
			ctx,
			streamKey,
			req,
			func(lctx context.Context, onPart func(mediaframe.Header, []byte) error) (bool, error) {
				return a.streamSegmentFramesLocal(lctx, req, onPart)
			},
			writePart,
		)
	}
	return a.streamSegmentFramesLocal(ctx, req, writePart)
}

func (a *schedulerTranscodeAdapter) ensureSegmentLocal(ctx context.Context, req mediaplane.TranscodeRequest) ([]byte, error) {
	if a.scheduler == nil {
		return nil, mediaplane.ErrNoTranscoder
	}
	segReq, err := a.buildSegmentRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	data, err := a.scheduler.FetchSegment(ctx, segReq)
	if err != nil {
		return nil, mapComputeError(err)
	}
	return data, nil
}

func (a *schedulerTranscodeAdapter) streamSegmentLocal(
	ctx context.Context,
	req mediaplane.TranscodeRequest,
	writeChunk func([]byte) error,
) (bool, error) {
	if a.scheduler == nil {
		return false, mediaplane.ErrNoTranscoder
	}
	segReq, err := a.buildSegmentRequest(ctx, req)
	if err != nil {
		return false, err
	}
	fromCache, _, err := a.scheduler.StreamSegment(ctx, segReq, writeChunk)
	if err != nil {
		return fromCache, mapComputeError(err)
	}
	return fromCache, nil
}

func (a *schedulerTranscodeAdapter) streamSegmentFramesLocal(
	ctx context.Context,
	req mediaplane.TranscodeRequest,
	writePart func(hdr mediaframe.Header, payload []byte) error,
) (bool, error) {
	if a.scheduler == nil {
		return false, mediaplane.ErrNoTranscoder
	}
	segReq, err := a.buildSegmentRequest(ctx, req)
	if err != nil {
		return false, err
	}
	fromCache, _, err := a.scheduler.StreamSegmentFrames(ctx, segReq, writePart)
	if err != nil {
		return fromCache, mapComputeError(err)
	}
	return fromCache, nil
}

func mapComputeError(err error) error {
	switch {
	case errors.Is(err, compute.ErrPoolBusy):
		return poolBusyError{err: err, retryAfterSec: 2}
	case errors.Is(err, compute.ErrPreempted):
		return fmt.Errorf("%w: %w", mediaplane.ErrRequestPreempted, err)
	case errors.Is(err, compute.ErrStreamIdle):
		return fmt.Errorf("%w: %w", mediaplane.ErrStreamIdle, err)
	case errors.Is(err, compute.ErrNoMatchingWorker):
		return fmt.Errorf("%w: %w", mediaplane.ErrWorkerUnavailable, err)
	default:
		return err
	}
}

func (a *schedulerTranscodeAdapter) buildSegmentRequest(ctx context.Context, req mediaplane.TranscodeRequest) (compute.SegmentRequest, error) {
	var (
		inputPath     string
		openLocalFile func(context.Context) (*os.File, error)
	)
	if posix, ok := req.Backend.(*storage.POSIXBackend); ok && posix != nil {
		// Validate path confinement via os.Root Stat and open read-only *os.File
		// handles directly inside os.Root on dispatch (eliminating ConfinedPath
		// symlink TOCTOU windows).
		if _, err := posix.Stat(ctx, req.Asset.RelPath); err != nil {
			return compute.SegmentRequest{}, err
		}
		relPath := req.Asset.RelPath
		openLocalFile = func(openCtx context.Context) (*os.File, error) {
			f, _, err := openConfinedLocalFile(openCtx, posix, relPath)
			return f, err
		}
	}
	totalDurMS := req.Asset.DurationMS
	if req.Claims.SegmentEndMS > req.Claims.SegmentStartMS {
		totalDurMS = req.Claims.SegmentEndMS - req.Claims.SegmentStartMS
	} else if req.Claims.SegmentStartMS > 0 && req.Asset.DurationMS > req.Claims.SegmentStartMS {
		totalDurMS = req.Asset.DurationMS - req.Claims.SegmentStartMS
	}
	segReq := compute.SegmentRequest{
		SessionID:       req.Claims.SessionID,
		AssetID:         req.Asset.AssetID,
		MediaRevision:   req.Asset.MediaRevision,
		ProfileHash:     req.ProfileHash,
		Track:           req.Track,
		SegmentIndex:    req.SegmentIndex,
		GridDurationMS:  req.GridMS,
		TotalDurationMS: totalDurMS,
		Mode:            req.Mode,
		SegmentSchedule: req.SegmentSchedule,
		OpenLocalFile:   openLocalFile,
	}

	// Mint a short-lived internal read-only HTTP Range URL when InternalURL is
	// configured so stateless remote goby-worker nodes can seek exotic (~5%)
	// containers without mounting media volumes.
	if a.internalURL != "" && a.signer != nil && req.Asset.AssetID > 0 {
		now := time.Now().UTC()
		if a.now != nil {
			now = a.now().UTC()
		}
		claims := req.Claims
		claims.AssetID = req.Asset.AssetID
		claims.MediaRevision = req.Asset.MediaRevision
		claims.AllowedPrefix = fmt.Sprintf("/media/v1/assets/%d/", req.Asset.AssetID)
		claims.AllowDirect = true
		claims.AllowTranscode = false
		if tok, _, err := a.signer.Sign(claims, now, ticket.InternalTTL); err == nil {
			segReq.SourceRangeURL = fmt.Sprintf("%s/media/v1/assets/%d/direct?%s=%s",
				a.internalURL, req.Asset.AssetID, ticket.QueryParam, url.QueryEscape(tok))
		} else if a.logger != nil {
			a.logger.Warn("failed to sign internal source range ticket",
				"asset_id", req.Asset.AssetID,
				"user_id", claims.UserID,
				"session_id", claims.SessionID,
				"auth_gen", claims.AuthGen,
				"err", err,
			)
		}
	}

	// Prefer true Demux-at-Edge bounded GOP window streaming from mediaplane
	// when available; otherwise fall back to local POSIX direct read or the
	// scoped internal HTTP Range URL so FFmpeg seeks accurately. Never pipe a
	// whole file from t=0 via OpenRange as a fake DemuxWindowReader.
	if req.DemuxWindowReader != nil {
		segReq.DemuxWindowReader = req.DemuxWindowReader
		segReq.DemuxInputFormat = req.DemuxInputFormat
		// Raw Matroska windows preserve original container Tracks and stream indices
		// verbatim; remuxed fMP4 windows remap selected video/audio to stream 0/1.
		segReq.DemuxRemapped = req.DemuxInputFormat != "matroska"
		if inputPath == "" {
			if segReq.SourceRangeURL != "" {
				inputPath = segReq.SourceRangeURL
			} else {
				inputPath = "pipe:0"
			}
		}
	} else if inputPath == "" && segReq.SourceRangeURL != "" {
		inputPath = segReq.SourceRangeURL
	}

	resolvedSpec := resolveTranscodeSpec(req.Spec, req.ProfileHash)

	switch req.Mode {
	case mediaplane.TranscodeModeAudioCMAF:
		audioCodec := "aac"
		channels := 2
		if resolvedSpec != nil {
			if resolvedSpec.AudioCodec != "" {
				audioCodec = resolvedSpec.AudioCodec
			}
			if resolvedSpec.AudioChannels > 0 {
				channels = resolvedSpec.AudioChannels
			}
		} else if strings.Contains(strings.ToLower(req.ProfileHash), "opus") {
			audioCodec = "opus"
		}
		audioIdx := req.AudioTrackIdx
		if audioIdx < 0 {
			audioIdx = 0
		}
		var audioDurCapMS int64
		if len(req.SegmentSchedule) == 0 && req.Claims.SegmentEndMS > 0 && req.Claims.SegmentEndMS > req.StartMS {
			audioDurCapMS = req.Claims.SegmentEndMS - req.StartMS
		}
		segReq.AudioSpec = &ffmpeg.AudioTranscodeSpec{
			Input:             inputPath,
			AudioStreamIndex:  audioIdx,
			AudioCodec:        audioCodec,
			Channels:          channels,
			StartMS:           req.StartMS,
			DurationMS:        audioDurCapMS,
			SegmentDurationMS: req.GridMS,
		}
	case mediaplane.TranscodeModeWindowCMAF:
		vcodec, acodec, w, h, bps := inferTranscodeProfile(req.ProfileHash)
		targetBitDepth := 8
		audioChannels := 2
		audioIdx := req.AudioTrackIdx
		burnSubPath := ""
		burnSubFontsDir := ""
		var burnSubData []byte
		burnSubExt := ""
		burnSubStreamIdx := 0
		burnSubCodec := ""

		isVideoOnly := req.Track == "video" || strings.HasPrefix(req.Track, "video@") || req.AudioTrackIdx < 0

		if resolvedSpec != nil {
			if resolvedSpec.VideoCodec != "" {
				vcodec = resolvedSpec.VideoCodec
			}
			if resolvedSpec.AudioCodec != "" {
				acodec = resolvedSpec.AudioCodec
			} else if resolvedSpec.SelectedAudioIdx < 0 {
				isVideoOnly = true
			}
			if resolvedSpec.TargetWidth > 0 {
				w = resolvedSpec.TargetWidth
			}
			if resolvedSpec.TargetHeight > 0 {
				h = resolvedSpec.TargetHeight
			}
			if resolvedSpec.VideoBitrateBPS > 0 {
				bps = resolvedSpec.VideoBitrateBPS
			}
			if resolvedSpec.AudioChannels > 0 {
				audioChannels = resolvedSpec.AudioChannels
			}
			if resolvedSpec.TargetBitDepth > 0 {
				targetBitDepth = resolvedSpec.TargetBitDepth
			}
			if !isVideoOnly && resolvedSpec.SelectedAudioIdx >= 0 {
				audioIdx = resolvedSpec.SelectedAudioIdx
			}
			if resolvedSpec.BurnSubtitleIdx >= 0 {
				if sub, ok := findSubtitleMeta(req.Asset.Subtitles, resolvedSpec.BurnSubtitleIdx); ok && isBitmapSubtitleCodec(sub.Codec) {
					burnSubStreamIdx = sub.Index
					burnSubCodec = canonicalBitmapSubtitleCodec(sub.Codec)
					// Bitmap subtitle burn-in reads the embedded subtitle track directly from the container.
					// Raw Matroska windows preserve all original tracks (including PGS/VobSub) verbatim;
					// remuxed fMP4 windows strip subtitles and must fall back to the original container.
					if segReq.DemuxInputFormat != "matroska" {
						segReq.DemuxWindowReader = nil
						segReq.DemuxInputFormat = ""
						segReq.DemuxRemapped = false
					}
				} else if p, bErr := a.materializeBurnSubtitle(ctx, req.Asset.Subtitles, resolvedSpec.BurnSubtitleIdx); bErr == nil && p != "" {
					burnSubPath = p
					if len(req.Asset.Attachments) > 0 {
						if fdir, fErr := a.materializeBurnSubtitleFonts(ctx, req.Asset.AssetID, req.Asset.MediaRevision, req.Asset.Attachments); fErr == nil && fdir != "" {
							burnSubFontsDir = fdir
						} else if fErr != nil && a.logger != nil {
							a.logger.Warn("failed to materialize burn subtitle fonts",
								"asset_id", req.Asset.AssetID,
								"err", fErr,
							)
						}
					}
					if inlineBytes, ext, ok := readInlineBurnSubtitleFile(p); ok {
						burnSubData = inlineBytes
						burnSubExt = ext
					} else {
						// Subtitle exceeds the 4 MiB inline cap and must run locally.
						segReq.DemuxWindowReader = nil
						segReq.DemuxInputFormat = ""
						segReq.DemuxRemapped = false
						segReq.SourceRangeURL = ""
					}
				}
			}
		} else if strings.Contains(strings.ToLower(req.ProfileHash), "10bit") && (vcodec == "hevc" || vcodec == "av1") {
			targetBitDepth = 10
		}

		if isVideoOnly {
			acodec = ""
			audioIdx = -1
			audioChannels = 0
		}

		var windowDurCapMS int64
		if req.Claims.SegmentEndMS > 0 && req.Claims.SegmentEndMS > req.StartMS {
			windowDurCapMS = req.Claims.SegmentEndMS - req.StartMS
		}

		wSpec := &ffmpeg.WindowTranscodeSpec{
			Input:                   inputPath,
			VideoStreamIndex:        0,
			AudioStreamIndex:        audioIdx,
			StartMS:                 req.StartMS,
			DurationMS:              windowDurCapMS,
			GridDurationMS:          req.GridMS,
			VideoCodec:              vcodec,
			TargetWidth:             w,
			TargetHeight:            h,
			VideoBitrateBPS:         bps,
			TargetBitDepth:          targetBitDepth,
			AudioCodec:              acodec,
			AudioChannels:           audioChannels,
			BurnSubtitlePath:        burnSubPath,
			BurnSubtitleFontsDir:    burnSubFontsDir,
			BurnSubtitleData:        burnSubData,
			BurnSubtitleExt:         burnSubExt,
			BurnSubtitleStreamIndex: burnSubStreamIdx,
			BurnSubtitleCodec:       burnSubCodec,
		}
		if v := req.Asset.Video; v != nil {
			wSpec.VideoStreamIndex = v.Index
			wSpec.SourceCodec = v.Codec
			wSpec.SourceBitDepth = v.BitDepth
			wSpec.SourceChroma = v.Chroma
			wSpec.SourceHDR = classifySourceHDR(v.ColorTransfer, v.DVProfile)
			wSpec.SourceInterlaced = v.Interlaced
		}
		if resolvedSpec != nil && !resolvedSpec.ToneMapSDR &&
			(wSpec.SourceHDR == ffmpeg.HDR10 || wSpec.SourceHDR == ffmpeg.HDRHLG) &&
			wSpec.TargetBitDepth >= 10 {
			wSpec.PreserveHDR = true
		}
		segReq.WindowSpec = wSpec
	default:
		return compute.SegmentRequest{}, mediaplane.ErrInvalidRequest
	}

	return segReq, nil
}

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

// materializeBurnSubtitle writes a content-addressed subtitle blob into a
// deterministic temp cache path under os.TempDir() (writable tmpfs even on
// read-only OCI containers) so FFmpeg's subtitles filter can burn it in.
func (a *schedulerTranscodeAdapter) materializeBurnSubtitle(ctx context.Context, subs []mediaplane.SubtitleMeta, subIdx int) (string, error) {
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

const defaultBurnSubFontMaxBytes int64 = 32 << 20

// materializeBurnSubtitleFonts writes embedded font attachments (e.g. MKV ASS fonts)
// into a deterministic per-asset subdirectory inside the burn-subtitle cache dir so
// libass can load them via FFmpeg's `subtitles=...:fontsdir=...` option.
func (a *schedulerTranscodeAdapter) materializeBurnSubtitleFonts(
	ctx context.Context,
	assetID int64,
	mediaRev int32,
	attachments []mediaplane.AttachmentMeta,
) (string, error) {
	if a.blobs == nil || len(attachments) == 0 {
		return "", nil
	}
	var fonts []mediaplane.AttachmentMeta
	for _, att := range attachments {
		if isFontAttachment(att) {
			fonts = append(fonts, att)
		}
	}
	if len(fonts) == 0 {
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

func (a *schedulerTranscodeAdapter) ServeProgressive(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	req mediaplane.ProgressiveRequest,
) error {
	if a.scheduler != nil {
		slotCtx := ctx
		if r != nil && r.Context() != nil {
			slotCtx = r.Context()
		}
		release, slotErr := a.scheduler.AcquireDirectSlot(slotCtx)
		if slotErr != nil {
			if errors.Is(slotErr, compute.ErrPoolBusy) {
				return poolBusyError{err: slotErr, retryAfterSec: 2}
			}
			return slotErr
		}
		defer release()
	}

	if a.warmPool == nil || !a.warmPool.Enabled() {
		return errors.New("transcode: resident Rust media engine pool is not configured for progressive streaming")
	}
	var (
		inputReader io.ReadCloser
		inputMode   string
		inputPath   string
	)
	if f, ok, err := openConfinedLocalFile(ctx, req.Backend, req.Asset.RelPath); err != nil {
		return err
	} else if ok {
		defer func() { _ = f.Close() }()
		inputReader = f
		inputMode = "fd"
	} else {
		if req.Backend == nil {
			return mediaplane.ErrAssetNotFound
		}
		rc, err := req.Backend.OpenRange(ctx, req.Asset.RelPath, 0, 0)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		inputReader = rc
		inputMode = compute.InputModeDemuxStream
	}

	container := strings.ToLower(strings.TrimSpace(req.Container))
	if container == "" {
		container = "mp4"
	}
	progSpec := a.buildProgressiveSpec(inputPath, container, req)

	switch container {
	case "mkv":
		w.Header().Set("Content-Type", "video/x-matroska")
	case "webm":
		w.Header().Set("Content-Type", "video/webm")
	default:
		w.Header().Set("Content-Type", "video/mp4")
	}
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	hw := a.getLocalHardware()
	sel := hw.SelectBackend(ffmpeg.BackendRequest{
		SourceCodec:      progSpec.SourceCodec,
		SourceBitDepth:   progSpec.SourceBitDepth,
		SourceHDR:        progSpec.SourceHDR,
		SourceInterlaced: progSpec.SourceInterlaced,
		TargetCodec:      progSpec.VideoCodec,
		TargetBitDepth:   progSpec.TargetBitDepth,
	})
	payload := helperwire.JobStartPayload{
		JobID:                   fmt.Sprintf("prog-a%d-%d", req.Asset.AssetID, time.Now().UnixNano()),
		Mode:                    "progressive",
		InputMode:               inputMode,
		InputURL:                inputPath,
		OutputContainer:         container,
		OutputFraming:           helperwire.FramingRawFMP4,
		StartMS:                 progSpec.StartMS,
		VideoStreamIndex:        progSpec.VideoStreamIndex,
		AudioStreamIndex:        progSpec.AudioStreamIndex,
		VideoCodec:              progSpec.VideoCodec,
		AudioCodec:              progSpec.AudioCodec,
		TargetWidth:             progSpec.TargetWidth,
		TargetHeight:            progSpec.TargetHeight,
		VideoBitrateBPS:         progSpec.VideoBitrateBPS,
		TargetBitDepth:          progSpec.TargetBitDepth,
		AudioChannels:           progSpec.AudioChannels,
		AudioBitrateBPS:         progSpec.AudioBitrateBPS,
		SourceCodec:             progSpec.SourceCodec,
		SourceBitDepth:          progSpec.SourceBitDepth,
		SourceHDR:               progSpec.SourceHDR,
		SourceInterlaced:        progSpec.SourceInterlaced,
		VAAPIVulkanReverseHWMap: hw.Filters.VAAPIVulkanReverseHWMap,
		DecodeBackend:           sel.Decode,
		FilterBackend:           sel.Filter,
		EncodeBackend:           sel.Encode,
	}

	wroteHeader := false
	return a.warmPool.RunJob(ctx, payload, inputReader, func(outR io.Reader) (bool, error) {
		buf := make([]byte, 32<<10)
		for {
			n, rerr := outR.Read(buf)
			if n > 0 {
				if !wroteHeader {
					w.WriteHeader(http.StatusOK)
					wroteHeader = true
				}
				if _, werr := w.Write(buf[:n]); werr != nil {
					return true, werr
				}
			}
			if errors.Is(rerr, io.EOF) {
				return false, nil
			}
			if rerr != nil {
				return false, rerr
			}
		}
	})
}

func (a *schedulerTranscodeAdapter) buildProgressiveSpec(
	inputPath string,
	container string,
	req mediaplane.ProgressiveRequest,
) ffmpeg.ProgressiveSpec {
	vcodec, acodec, wPx, hPx, bps := inferTranscodeProfile(req.ProfileHash)
	targetBitDepth := 8
	audioChannels := 2
	audioIdx := req.AudioTrackIdx
	if decoded := resolveTranscodeSpec(nil, req.ProfileHash); decoded != nil {
		if decoded.VideoCodec != "" {
			vcodec = decoded.VideoCodec
		}
		if decoded.AudioCodec != "" {
			acodec = decoded.AudioCodec
		}
		if decoded.TargetWidth > 0 {
			wPx = decoded.TargetWidth
		}
		if decoded.TargetHeight > 0 {
			hPx = decoded.TargetHeight
		}
		if decoded.VideoBitrateBPS > 0 {
			bps = decoded.VideoBitrateBPS
		}
		if decoded.TargetBitDepth > 0 {
			targetBitDepth = decoded.TargetBitDepth
		}
		if decoded.AudioChannels > 0 {
			audioChannels = decoded.AudioChannels
		}
		if audioIdx < 0 && decoded.SelectedAudioIdx >= 0 {
			audioIdx = decoded.SelectedAudioIdx
		}
	}
	progSpec := ffmpeg.ProgressiveSpec{
		Input:            inputPath,
		Container:        container,
		VideoStreamIndex: 0,
		AudioStreamIndex: audioIdx,
		StartMS:          req.StartMS,
		VideoCodec:       vcodec,
		TargetWidth:      wPx,
		TargetHeight:     hPx,
		VideoBitrateBPS:  bps,
		TargetBitDepth:   targetBitDepth,
		AudioCodec:       acodec,
		AudioChannels:    audioChannels,
	}
	if hw := a.getLocalHardware(); hw.Backend != "" {
		progSpec.Hardware = hw
	}
	if v := req.Asset.Video; v != nil {
		progSpec.VideoStreamIndex = v.Index
		progSpec.SourceCodec = v.Codec
		progSpec.SourceBitDepth = v.BitDepth
		progSpec.SourceChroma = v.Chroma
		progSpec.SourceHDR = classifySourceHDR(v.ColorTransfer, v.DVProfile)
		progSpec.SourceInterlaced = v.Interlaced
	}
	return progSpec
}

func resolveTranscodeSpec(spec *mediaplane.TranscodeSpec, profileHash string) *mediaplane.TranscodeSpec {
	if spec != nil {
		return spec
	}
	decoded, ok := playback.DecodeProfileToken(strings.TrimSpace(profileHash))
	if !ok {
		return nil
	}
	return &mediaplane.TranscodeSpec{
		VideoCodec:       decoded.VideoCodec,
		AudioCodec:       decoded.AudioCodec,
		TargetWidth:      decoded.TargetWidth,
		TargetHeight:     decoded.TargetHeight,
		VideoBitrateBPS:  decoded.VideoBitrateBPS,
		AudioChannels:    decoded.AudioChannels,
		TargetBitDepth:   decoded.TargetBitDepth,
		ToneMapSDR:       decoded.ToneMapSDR,
		SelectedAudioIdx: decoded.SelectedAudioIdx,
		BurnSubtitleIdx:  decoded.BurnSubtitleIdx,
	}
}

func findSubtitleMeta(subs []mediaplane.SubtitleMeta, idx int) (mediaplane.SubtitleMeta, bool) {
	for _, sub := range subs {
		if sub.Index == idx {
			return sub, true
		}
	}
	return mediaplane.SubtitleMeta{}, false
}

func isBitmapSubtitleCodec(codec string) bool {
	return canonicalBitmapSubtitleCodec(codec) != ""
}

func canonicalBitmapSubtitleCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "hdmv_pgs_subtitle", "pgssub":
		return "pgs"
	case "dvdsub", "dvd_subtitle", "vobsub":
		return "dvdsub"
	case "dvbsub", "dvb_subtitle":
		return "dvbsub"
	default:
		return ""
	}
}

// openConfinedLocalFile opens a read-only *os.File directly inside the storage
// backend's os.Root (when backed by POSIXBackend / storage.SeekableOpener) so
// goby-gpu-helper receives the descriptor via SCM_RIGHTS with zero symlink TOCTOU.
func openConfinedLocalFile(ctx context.Context, backend storage.Backend, relPath string) (*os.File, bool, error) {
	so, ok := backend.(storage.SeekableOpener)
	if !ok || so == nil {
		return nil, false, nil
	}
	rsc, _, err := so.OpenSeekable(ctx, relPath)
	if err != nil {
		return nil, false, err
	}
	f, isFile := rsc.(*os.File)
	if !isFile || f == nil {
		_ = rsc.Close()
		return nil, false, nil
	}
	return f, true, nil
}

func resolvePOSIXInputPath(backend storage.Backend, relPath string) (string, error) {
	posix, ok := backend.(*storage.POSIXBackend)
	if !ok || posix == nil {
		return "", nil
	}
	return posix.ConfinedPath(relPath)
}

func inferTranscodeProfile(profileHash string) (vcodec, acodec string, width, height int, bitrateBPS int64) {
	lower := strings.ToLower(profileHash)
	vcodec = "h264"
	switch {
	case strings.Contains(lower, "hevc"), strings.Contains(lower, "h265"):
		vcodec = "hevc"
	case strings.Contains(lower, "av1"):
		vcodec = "av1"
	}
	acodec = "aac"
	if strings.Contains(lower, "opus") {
		acodec = "opus"
	}
	switch {
	case strings.HasPrefix(lower, "2160p"):
		return vcodec, acodec, 3840, 2160, 20_000_000
	case strings.HasPrefix(lower, "1080p-8m"):
		return vcodec, acodec, 1920, 1080, 8_000_000
	case strings.HasPrefix(lower, "1080p"):
		return vcodec, acodec, 1920, 1080, 4_000_000
	case strings.HasPrefix(lower, "720p"):
		return vcodec, acodec, 1280, 720, 3_000_000
	case strings.HasPrefix(lower, "480p"):
		return vcodec, acodec, 854, 480, 1_500_000
	default:
		return vcodec, acodec, 1920, 1080, 4_000_000
	}
}

func classifySourceHDR(colorTransfer string, dvProfile int) string {
	if dvProfile > 0 {
		return ffmpeg.HDRDolbyVision
	}
	switch strings.ToLower(strings.TrimSpace(colorTransfer)) {
	case "smpte2084", "pq":
		return ffmpeg.HDR10
	case "arib-std-b67", "hlg":
		return ffmpeg.HDRHLG
	default:
		return ffmpeg.HDRNone
	}
}

// --- Adapter: catalog.Service -> adminapi.CatalogStatsProvider ---

type catalogMetricsAdapter struct {
	svc *catalog.Service
}

func (a catalogMetricsAdapter) CatalogMetrics() adminapi.CatalogMetricsSnapshot {
	if a.svc == nil {
		return adminapi.CatalogMetricsSnapshot{}
	}
	st := a.svc.Stats()
	return adminapi.CatalogMetricsSnapshot{
		LoadedShards:   st.LoadedShards,
		DegradedShards: st.DegradedShards,
		TotalItems:     st.TotalItems,
		MemoryBytes:    st.MemoryBytes,
		MaxMemoryBytes: st.MaxMemoryBytes,
		CachedUsers:    st.CachedUsers,
		PatchCount:     st.PatchCount,
		RebuildCount:   st.RebuildCount,
	}
}

// --- Adapter: metadata.Service -> adminapi.MetadataAdmin ---

type metadataAdminAdapter struct {
	svc *metadata.Service
}

var _ adminapi.MetadataAdmin = (*metadataAdminAdapter)(nil)

func (a *metadataAdminAdapter) GetMetadata(ctx context.Context, itemID int64) (adminapi.MetadataDocument, error) {
	stored, err := a.svc.Get(ctx, itemID)
	if err != nil {
		return adminapi.MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) UpdateMetadata(
	ctx context.Context,
	itemID int64,
	doc metacodec.CanonicalMetadata,
	lockFields []string,
) (adminapi.MetadataDocument, error) {
	stored, err := a.svc.UpdateManual(ctx, itemID, doc, lockFields)
	if err != nil {
		return adminapi.MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) ImportMetadata(
	ctx context.Context,
	itemID int64,
	format string,
	r io.Reader,
) (adminapi.MetadataDocument, error) {
	stored, err := a.svc.ImportReader(ctx, itemID, format, r)
	if err != nil {
		return adminapi.MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) ExportMetadata(
	ctx context.Context,
	itemID int64,
	format string,
	w io.Writer,
) (string, error) {
	if err := a.svc.ExportItem(ctx, itemID, format, w); err != nil {
		return "", mapMetadataAdminError(err)
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "emby_nfo":
		return "application/xml; charset=utf-8", nil
	default:
		// Both "goby" and "plex" codecs encode JSON documents.
		return "application/json; charset=utf-8", nil
	}
}

func (a *metadataAdminAdapter) ListMetadataProviders(_ context.Context) []string {
	return a.svc.ProviderNames()
}

func (a *metadataAdminAdapter) SearchMetadata(
	ctx context.Context,
	provider string,
	req adminapi.MetadataSearchRequest,
) ([]adminapi.MetadataCandidate, error) {
	cands, err := a.svc.SearchProviders(ctx, provider, metadata.ProviderSearchRequest{
		Query:    req.Query,
		Kind:     req.Kind,
		Year:     req.Year,
		Language: req.Language,
	})
	if err != nil {
		return nil, mapMetadataAdminError(err)
	}
	out := make([]adminapi.MetadataCandidate, len(cands))
	for i, c := range cands {
		out[i] = adminapi.MetadataCandidate{
			Provider:      c.Provider,
			ExternalID:    c.ExternalID,
			Title:         c.Title,
			OriginalTitle: c.OriginalTitle,
			Year:          c.Year,
			Overview:      c.Overview,
			PosterURL:     c.PosterURL,
			Kind:          c.Kind,
			Confidence:    c.Confidence,
		}
	}
	return out, nil
}

func (a *metadataAdminAdapter) ScrapeMetadata(
	ctx context.Context,
	itemID int64,
	provider string,
	externalID string,
	unlockAll bool,
) (adminapi.MetadataDocument, error) {
	doc, locks, err := a.svc.ReidentifyItem(ctx, itemID, provider, externalID, unlockAll)
	if err != nil {
		return adminapi.MetadataDocument{}, mapMetadataAdminError(err)
	}
	if locks == nil {
		locks = []string{}
	}
	return adminapi.MetadataDocument{
		ItemID:       itemID,
		Metadata:     doc,
		LockedFields: locks,
	}, nil
}

func (a *metadataAdminAdapter) UnlockMetadataFields(
	ctx context.Context,
	itemID int64,
	fields []string,
	unlockAll bool,
) (adminapi.MetadataDocument, error) {
	var (
		stored metadata.StoredMetadata
		err    error
	)
	if unlockAll {
		stored, err = a.svc.UnlockAllFields(ctx, itemID)
	} else {
		stored, err = a.svc.UnlockFields(ctx, itemID, fields)
	}
	if err != nil {
		return adminapi.MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func toAdminMetadataDocument(stored metadata.StoredMetadata) adminapi.MetadataDocument {
	locks := stored.LockedFields
	if locks == nil {
		locks = []string{}
	}
	return adminapi.MetadataDocument{
		ItemID:       stored.ItemID,
		Metadata:     stored.Canonical,
		LockedFields: locks,
	}
}

func mapMetadataAdminError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, metadata.ErrNotFound) {
		return fmt.Errorf("%w: %v", adminapi.ErrMetadataNotFound, err)
	}
	if errors.Is(err, metadata.ErrUnknownProvider) {
		return fmt.Errorf("%w: %v", adminapi.ErrUnknownMetadataProvider, err)
	}
	return err
}

// --- Adapter: catalog.Service -> adminapi.IdentityGraphAdmin ---

type identityGraphAdminAdapter struct {
	svc *catalog.Service
}

var _ adminapi.IdentityGraphAdmin = (*identityGraphAdminAdapter)(nil)

func (a *identityGraphAdminAdapter) MergeItems(
	ctx context.Context,
	targetItemID int64,
	sourceItemIDs []int64,
) (adminapi.MergeItemsResult, error) {
	res, err := a.svc.MergeItems(ctx, targetItemID, sourceItemIDs)
	if err != nil {
		return adminapi.MergeItemsResult{}, mapIdentityGraphAdminError(err)
	}
	return adminapi.MergeItemsResult{
		TargetItemID:     res.TargetItemID,
		MergedSourceIDs:  res.MergedSourceIDs,
		MovedVersions:    res.MovedVersions,
		MergedPlaystates: res.MergedPlaystates,
		LibraryID:        res.LibraryID,
	}, nil
}

func (a *identityGraphAdminAdapter) SplitVersion(
	ctx context.Context,
	sourceItemID int64,
	versionID int64,
	title string,
) (adminapi.SplitVersionResult, error) {
	res, err := a.svc.SplitVersion(ctx, sourceItemID, versionID, title)
	if err != nil {
		return adminapi.SplitVersionResult{}, mapIdentityGraphAdminError(err)
	}
	return adminapi.SplitVersionResult{
		SourceItemID:     res.SourceItemID,
		NewItemID:        res.NewItemID,
		MovedVersionID:   res.MovedVersionID,
		CopiedPlaystates: res.CopiedPlaystates,
		LibraryID:        res.LibraryID,
	}, nil
}

func mapIdentityGraphAdminError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, catalog.ErrNotFound):
		return fmt.Errorf("%w: %v", adminapi.ErrIdentityItemNotFound, err)
	case errors.Is(err, catalog.ErrInvalidMerge):
		return fmt.Errorf("%w: %v", adminapi.ErrInvalidMergeRequest, err)
	case errors.Is(err, catalog.ErrCannotSplitSingleVersion):
		return fmt.Errorf("%w: %v", adminapi.ErrCannotSplitVersion, err)
	default:
		return err
	}
}

const defaultServerVideoCodecsTTL = 5 * time.Second

// serverVideoCodecProvider dynamically unions local probed encoders (software +
// local GPU hardware) with live healthy remote compute_workers encode
// capabilities, caching briefly and invalidating immediately on TopicWorkerState
// so GPU workers that start AFTER goby are immediately visible to PlaybackPlanner.
type serverVideoCodecProvider struct {
	localCodecs []string
	registry    *compute.WorkerRegistry
	now         func() time.Time
	ttl         time.Duration

	mu       sync.Mutex
	cached   []string
	cachedAt time.Time
	unsub    func()
}

func newServerVideoCodecProvider(
	localSWEncoders []string,
	localHW ffmpeg.HardwareMatrix,
	registry *compute.WorkerRegistry,
	eventBus bus.Bus,
	now func() time.Time,
) *serverVideoCodecProvider {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	baseLocal := mergeHardwareEncodeCodecs(localSWEncoders, localHW)
	p := &serverVideoCodecProvider{
		localCodecs: baseLocal,
		registry:    registry,
		now:         now,
		ttl:         defaultServerVideoCodecsTTL,
	}
	if eventBus != nil {
		p.unsub = eventBus.Subscribe(bus.TopicWorkerState, func(context.Context, bus.Event) {
			p.Invalidate()
		})
	}
	return p
}

// Invalidate clears the cached cluster codec union so the next Codecs() call
// queries live worker capabilities immediately.
func (p *serverVideoCodecProvider) Invalidate() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.cachedAt = time.Time{}
	p.mu.Unlock()
}

// Close detaches the bus.TopicWorkerState subscription cleanly.
func (p *serverVideoCodecProvider) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	unsub := p.unsub
	p.unsub = nil
	p.mu.Unlock()
	if unsub != nil {
		unsub()
	}
}

// Codecs returns the live canonical union of local and healthy remote worker
// video encode codecs.
func (p *serverVideoCodecProvider) Codecs() []string {
	if p == nil {
		return nil
	}
	now := p.now()
	p.mu.Lock()
	if !p.cachedAt.IsZero() && now.Sub(p.cachedAt) < p.ttl {
		out := append([]string(nil), p.cached...)
		p.mu.Unlock()
		return out
	}
	p.mu.Unlock()

	var clusterCodecs []string
	if p.registry != nil {
		qCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		clusterCodecs = p.registry.ClusterVideoCodecs(qCtx)
		cancel()
	}
	merged := mergeVideoCodecs(p.localCodecs, clusterCodecs)

	p.mu.Lock()
	p.cached = merged
	p.cachedAt = p.now()
	out := append([]string(nil), merged...)
	p.mu.Unlock()
	return out
}

// probeServerVideoCodecs returns the canonical union of locally compiled Rust
// media engine video encoders and active remote compute workers' verified
// hardware encoders.
func probeServerVideoCodecs(ctx context.Context, helperBin string, registry *compute.WorkerRegistry) []string {
	_, localCodecs := compute.ProbeHardwareWithEncoders(ctx, helperBin, ffmpeg.BackendSoftware, "")
	var clusterCodecs []string
	if registry != nil {
		clusterCodecs = registry.ClusterVideoCodecs(ctx)
	}
	return mergeVideoCodecs(localCodecs, clusterCodecs)
}

func mergeVideoCodecs(groups ...[]string) []string {
	seen := make(map[string]struct{}, 4)
	for _, group := range groups {
		for _, raw := range group {
			c := strings.ToLower(strings.TrimSpace(raw))
			switch c {
			case "":
				continue
			case "avc", "avc1":
				c = "h264"
			case "h265", "hev1", "hvc1":
				c = "hevc"
			case "av01":
				c = "av1"
			}
			seen[c] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for _, preferred := range []string{"h264", "hevc", "av1"} {
		if _, ok := seen[preferred]; ok {
			out = append(out, preferred)
			delete(seen, preferred)
		}
	}
	if len(seen) > 0 {
		rest := make([]string, 0, len(seen))
		for c := range seen {
			rest = append(rest, c)
		}
		sort.Strings(rest)
		out = append(out, rest...)
	}
	return out
}

// probeLocalVideoEncoders queries the Rust goby-gpu-helper (`--probe-hw`) for
// compiled-in software video encoders ("h264", "hevc", "av1") without invoking CLI ffmpeg.
func probeLocalVideoEncoders(helperBin string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, codecs := compute.ProbeHardwareWithEncoders(ctx, helperBin, ffmpeg.BackendSoftware, "")
	return codecs
}

func resolveLocalHelperBin(cfg Config, _ ffmpeg.HardwareMatrix) string {
	if explicit := strings.TrimSpace(cfg.HelperBin); explicit != "" {
		return explicit
	}
	if found, err := exec.LookPath("goby-gpu-helper"); err == nil {
		return found
	}
	return ""
}
