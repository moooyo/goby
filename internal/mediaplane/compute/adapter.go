package compute

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	corecompute "github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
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

// AdapterConfig configures an Adapter bridging compute.Scheduler (and optional
// consistent-hash peer Router + resident warmPool) to mediaplane.TranscodeProvider.
type AdapterConfig struct {
	Scheduler       *corecompute.Scheduler
	Blobs           blob.Store
	SharedFonts     *mediaplane.SharedFontLibrary
	WarmPool        *gpupool.Pool
	InternalURL     string
	Signer          *ticket.Signer
	Now             func() time.Time
	ComputeRouter   *Router
	Logger          *slog.Logger
	LocalHardware   ffmpeg.HardwareMatrix
	BurnSubDir      string
	BurnSubMaxBytes int64
	BurnSubMaxFiles int
}

// Adapter implements mediaplane.TranscodeProvider and
// mediaplane.MediaFrameTranscodeProvider on top of compute.Scheduler,
// consistent-hash peer compute routing, burn-in subtitle/font tmpfs caching,
// and direct progressive streaming via the resident Rust media engine pool.
type Adapter struct {
	scheduler     *corecompute.Scheduler
	blobs         blob.Store
	sharedFonts   *mediaplane.SharedFontLibrary
	warmPool      *gpupool.Pool
	internalURL   string
	signer        *ticket.Signer
	now           func() time.Time
	computeRouter *Router
	logger        *slog.Logger

	burnSubDir      string
	burnSubMaxBytes int64
	burnSubMaxFiles int

	hwMu    sync.RWMutex
	localHW ffmpeg.HardwareMatrix
}

var (
	_ mediaplane.TranscodeProvider           = (*Adapter)(nil)
	_ mediaplane.MediaFrameTranscodeProvider = (*Adapter)(nil)
)

// NewAdapter constructs a mediaplane transcode Adapter.
func NewAdapter(cfg AdapterConfig) *Adapter {
	return &Adapter{
		scheduler:       cfg.Scheduler,
		blobs:           cfg.Blobs,
		sharedFonts:     cfg.SharedFonts,
		warmPool:        cfg.WarmPool,
		internalURL:     cfg.InternalURL,
		signer:          cfg.Signer,
		now:             cfg.Now,
		computeRouter:   cfg.ComputeRouter,
		logger:          cfg.Logger,
		burnSubDir:      cfg.BurnSubDir,
		burnSubMaxBytes: cfg.BurnSubMaxBytes,
		burnSubMaxFiles: cfg.BurnSubMaxFiles,
		localHW:         cfg.LocalHardware,
	}
}

// SetComputeRouter attaches a consistent-hash peer Router to the adapter.
func (a *Adapter) SetComputeRouter(r *Router) {
	if a == nil {
		return
	}
	a.computeRouter = r
}

// CachesSegments reports that compute.Scheduler already writes emitted segments
// into the shared segcache.Store and coalesces in-flight segment requests, so
// mediaplane skips wrapping EnsureSegment in segcache.GetOrCompute (avoiding
// duplicate L1/S3 Put writes).
func (a *Adapter) CachesSegments() bool {
	return a.scheduler != nil
}

// SetLocalHardware configures the local node's probed hardware acceleration
// matrix for direct progressive transcode streams.
func (a *Adapter) SetLocalHardware(hw ffmpeg.HardwareMatrix) {
	a.hwMu.Lock()
	a.localHW = hw
	a.hwMu.Unlock()
}

func (a *Adapter) getLocalHardware() ffmpeg.HardwareMatrix {
	a.hwMu.RLock()
	hw := a.localHW
	a.hwMu.RUnlock()
	return hw
}

// EnsureSegment produces or fetches a transcoded segment, routing to the
// stream's consistent-hash Compute Owner when cluster routing is active.
func (a *Adapter) EnsureSegment(ctx context.Context, req mediaplane.TranscodeRequest) ([]byte, error) {
	if a.scheduler == nil {
		return nil, mediaplane.ErrNoTranscoder
	}
	if a.computeRouter != nil {
		return a.computeRouter.RouteOrLocal(ctx, req)
	}
	return a.ensureSegmentLocal(ctx, req)
}

// StreamSegmentFrames streams verbatim mediaframe.v1 parts for a transcoded
// segment, routing through the consistent-hash Compute Owner when active.
func (a *Adapter) StreamSegmentFrames(
	ctx context.Context,
	req mediaplane.TranscodeRequest,
	writePart func(hdr mediaframe.Header, payload []byte) error,
) (bool, error) {
	if a.scheduler == nil {
		return false, mediaplane.ErrNoTranscoder
	}
	if a.computeRouter != nil {
		streamKey := OwnerKey(req.Asset.AssetID, req.Asset.MediaRevision, req.ProfileHash, req.Track)
		return a.computeRouter.RouteOrLocalMediaFrames(
			ctx,
			streamKey,
			req,
			func(lctx context.Context, onPart func(mediaframe.Header, []byte) error) (bool, error) {
				return a.StreamSegmentFramesLocal(lctx, req, onPart)
			},
			writePart,
		)
	}
	return a.StreamSegmentFramesLocal(ctx, req, writePart)
}

func (a *Adapter) ensureSegmentLocal(ctx context.Context, req mediaplane.TranscodeRequest) ([]byte, error) {
	if a.scheduler == nil {
		return nil, mediaplane.ErrNoTranscoder
	}
	segReq, err := a.BuildSegmentRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	data, err := a.scheduler.FetchSegment(ctx, segReq)
	if err != nil {
		return nil, mapComputeError(err)
	}
	return data, nil
}

// StreamSegmentFramesLocal executes a segment transcode directly on the local
// compute.Scheduler without peer forwarding.
func (a *Adapter) StreamSegmentFramesLocal(
	ctx context.Context,
	req mediaplane.TranscodeRequest,
	writePart func(hdr mediaframe.Header, payload []byte) error,
) (bool, error) {
	if a.scheduler == nil {
		return false, mediaplane.ErrNoTranscoder
	}
	segReq, err := a.BuildSegmentRequest(ctx, req)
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
	case errors.Is(err, corecompute.ErrPoolBusy):
		return poolBusyError{err: err, retryAfterSec: 2}
	case errors.Is(err, corecompute.ErrPreempted):
		return fmt.Errorf("%w: %w", mediaplane.ErrRequestPreempted, err)
	case errors.Is(err, corecompute.ErrStreamIdle):
		return fmt.Errorf("%w: %w", mediaplane.ErrStreamIdle, err)
	case errors.Is(err, corecompute.ErrNoMatchingWorker):
		return fmt.Errorf("%w: %w", mediaplane.ErrWorkerUnavailable, err)
	default:
		return err
	}
}

// BuildSegmentRequest translates a mediaplane.TranscodeRequest into a
// compute.SegmentRequest with confined POSIX FD opening, scoped internal Range
// URLs, Demux-at-Edge window metadata, and materialized burn-in subtitles/fonts.
func (a *Adapter) BuildSegmentRequest(ctx context.Context, req mediaplane.TranscodeRequest) (corecompute.SegmentRequest, error) {
	var (
		inputPath     string
		openLocalFile func(context.Context) (*os.File, error)
	)
	if posix, ok := req.Backend.(*storage.POSIXBackend); ok && posix != nil {
		// Validate path confinement via os.Root Stat and open read-only *os.File
		// handles directly inside os.Root on dispatch (eliminating ConfinedPath
		// symlink TOCTOU windows).
		if _, err := posix.Stat(ctx, req.Asset.RelPath); err != nil {
			return corecompute.SegmentRequest{}, err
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
	segReq := corecompute.SegmentRequest{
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
			BitrateBPS:        DefaultAudioBitrateBPS(audioCodec, channels),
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
				} else if p, bErr := a.MaterializeBurnSubtitle(ctx, req.Asset.Subtitles, resolvedSpec.BurnSubtitleIdx); bErr == nil && p != "" {
					burnSubPath = p
					if len(req.Asset.Attachments) > 0 || (a.sharedFonts != nil && a.sharedFonts.Count() > 0) {
						if fdir, fErr := a.materializeBurnSubtitleFonts(ctx, req.Asset.AssetID, req.Asset.MediaRevision, req.Asset.Attachments, p); fErr == nil && fdir != "" {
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

		var audioBitrateBPS int64
		if !isVideoOnly && acodec != "" && !strings.EqualFold(acodec, "copy") {
			audioBitrateBPS = DefaultAudioBitrateBPS(acodec, audioChannels)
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
			AudioBitrateBPS:         audioBitrateBPS,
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
			wSpec.DVProfile = v.DVProfile
			wSpec.SourceInterlaced = v.Interlaced
		}
		if resolvedSpec != nil && !resolvedSpec.ToneMapSDR &&
			(wSpec.SourceHDR == ffmpeg.HDR10 || wSpec.SourceHDR == ffmpeg.HDRHLG ||
				(wSpec.SourceHDR == ffmpeg.HDRDolbyVision && ffmpeg.IsHDR10CompatibleDolbyVision(wSpec.DVProfile, wSpec.DVBLCompatID))) &&
			wSpec.TargetBitDepth >= 10 {
			wSpec.PreserveHDR = true
		}
		segReq.WindowSpec = wSpec
	default:
		return corecompute.SegmentRequest{}, mediaplane.ErrInvalidRequest
	}

	return segReq, nil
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

// DefaultAudioBitrateBPS returns a channel-scaled default audio bitrate in bits
// per second for AAC and Opus transcodes when no explicit bitrate is provided.
func DefaultAudioBitrateBPS(codec string, channels int) int64 {
	if channels <= 0 {
		channels = 2
	}
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "opus", "libopus":
		switch {
		case channels <= 2:
			return 128_000
		case channels <= 4:
			return 192_000
		case channels <= 6:
			return 256_000
		default:
			return 384_000
		}
	default:
		switch {
		case channels <= 2:
			return 192_000
		case channels <= 4:
			return 256_000
		case channels <= 6:
			return 384_000
		default:
			return 512_000
		}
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
