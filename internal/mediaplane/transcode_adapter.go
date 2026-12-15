package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// TranscodeAdapterConfig configures a TranscodeAdapter bridging compute.Scheduler
// directly to mediaplane.TranscodeProvider and MediaFrameTranscodeProvider.
type TranscodeAdapterConfig struct {
	Scheduler       *compute.Scheduler
	CustomBlobs     blob.Store
	DerivedBlobs    blob.Store
	SharedFonts     *SharedFontLibrary
	Now             func() time.Time
	Logger          *slog.Logger
	BurnSubDir      string
	BurnSubMaxBytes int64
	BurnSubMaxFiles int
}

// TranscodeAdapter implements TranscodeProvider and MediaFrameTranscodeProvider
// directly on top of compute.Scheduler and compute.BurnSubtitleCache.
type TranscodeAdapter struct {
	scheduler *compute.Scheduler
	burnCache *compute.BurnSubtitleCache
	logger    *slog.Logger
}

var (
	_ TranscodeProvider                   = (*TranscodeAdapter)(nil)
	_ MediaFrameTranscodeProvider         = (*TranscodeAdapter)(nil)
	_ ZeroCopyMediaFrameTranscodeProvider = (*TranscodeAdapter)(nil)
)

// NewTranscodeAdapter constructs a mediaplane TranscodeAdapter.
func NewTranscodeAdapter(cfg TranscodeAdapterConfig) *TranscodeAdapter {
	var sharedFonts compute.FontMaterializer
	if cfg.SharedFonts != nil {
		sharedFonts = cfg.SharedFonts
	}
	return &TranscodeAdapter{
		scheduler: cfg.Scheduler,
		burnCache: compute.NewBurnSubtitleCache(compute.BurnSubtitleCacheConfig{
			CustomBlobs:  cfg.CustomBlobs,
			DerivedBlobs: cfg.DerivedBlobs,
			SharedFonts:  sharedFonts,
			Dir:          cfg.BurnSubDir,
			MaxBytes:     cfg.BurnSubMaxBytes,
			MaxFiles:     cfg.BurnSubMaxFiles,
			Now:          cfg.Now,
		}),
		logger: cfg.Logger,
	}
}

// CachesSegments reports that compute.Scheduler writes emitted segments into
// segcache.Store and coalesces in-flight requests directly.
func (a *TranscodeAdapter) CachesSegments() bool {
	return a.scheduler != nil
}

// ObserveCachedSegmentIntent forwards versioned cached-segment demand to the
// compute Scheduler without performing cache, origin, or worker I/O.
func (a *TranscodeAdapter) ObserveCachedSegmentIntent(sessionID int64, intentRevision int64, key segcache.SegmentKey, mode string, schedule []cmaf.SegmentSpec) {
	if a.scheduler == nil {
		return
	}
	a.scheduler.ObserveCachedSegment(compute.SegmentRequest{
		SessionID:       sessionID,
		IntentRevision:  intentRevision,
		AssetID:         key.AssetID,
		MediaRevision:   key.MediaRevision,
		ProfileHash:     key.ProfileHash,
		Track:           key.Track,
		SegmentIndex:    key.Index,
		GridDurationMS:  key.Timeline.GridMS,
		Mode:            mode,
		SegmentSchedule: schedule,
	})
}

// MaterializeBurnSubtitle materializes a text subtitle blob into the bounded
// tmpfs burn-in cache.
func (a *TranscodeAdapter) MaterializeBurnSubtitle(ctx context.Context, subs []SubtitleMeta, subIdx int) (string, error) {
	if a.burnCache == nil {
		return "", nil
	}
	inputs := make([]compute.BurnSubtitleInput, len(subs))
	for i, s := range subs {
		inputs[i] = compute.BurnSubtitleInput{Index: s.Index, Codec: s.Codec, BlobKey: s.BlobKey, IsExternal: s.IsExternal}
	}
	return a.burnCache.MaterializeSubtitle(ctx, inputs, subIdx)
}

// EnsureSegment produces or fetches a transcoded segment via compute.Scheduler.
func (a *TranscodeAdapter) EnsureSegment(ctx context.Context, req TranscodeRequest) ([]byte, error) {
	if a.scheduler == nil {
		return nil, ErrNoTranscoder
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

// StreamSegmentFrames streams verbatim mediaframe.v1 parts for a transcoded
// segment directly via compute.Scheduler.
func (a *TranscodeAdapter) StreamSegmentFrames(
	ctx context.Context,
	req TranscodeRequest,
	writePart func(hdr mediaframe.Header, payload []byte) error,
) (bool, error) {
	if a.scheduler == nil {
		return false, ErrNoTranscoder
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

// StreamSegmentHandles streams verbatim mediaframe.v1 parts as borrowed
// zero-copy *segcache.SegmentHandles directly via compute.Scheduler so HTTP
// delivery can flush live Arena parts and warm segcache hits via sendfile(2).
func (a *TranscodeAdapter) StreamSegmentHandles(
	ctx context.Context,
	req TranscodeRequest,
	writePart func(hdr mediaframe.Header, part *segcache.SegmentHandle) error,
) (bool, error) {
	if a.scheduler == nil {
		return false, ErrNoTranscoder
	}
	segReq, err := a.BuildSegmentRequest(ctx, req)
	if err != nil {
		return false, err
	}
	fromCache, _, err := a.scheduler.StreamSegmentHandles(ctx, segReq, writePart)
	if err != nil {
		return fromCache, mapComputeError(err)
	}
	return fromCache, nil
}

func mapComputeError(err error) error {
	switch {
	case errors.Is(err, compute.ErrPreempted):
		return fmt.Errorf("%w: %w", ErrRequestPreempted, err)
	case errors.Is(err, compute.ErrStreamIdle):
		return fmt.Errorf("%w: %w", ErrStreamIdle, err)
	default:
		return err
	}
}

// BuildSegmentRequest translates a TranscodeRequest into a compute.SegmentRequest
// with confined POSIX FD opening, Demux-at-Edge window metadata, and materialized
// burn-in subtitles/fonts.
func (a *TranscodeAdapter) BuildSegmentRequest(ctx context.Context, req TranscodeRequest) (compute.SegmentRequest, error) {
	var (
		inputPath     string
		openLocalFile func(context.Context) (*os.File, error)
	)
	if posix, ok := req.Backend.(*storage.POSIXBackend); ok && posix != nil {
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
		SeekByTime:      req.SeekByTime,
		SessionID:       req.Claims.PlaybackSession(),
		IntentRevision:  req.Claims.IntentRevision,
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

	if openLocalFile == nil && req.DemuxWindowReader != nil {
		segReq.DemuxWindowReader = req.DemuxWindowReader
		segReq.DemuxInputFormat = req.DemuxInputFormat
		segReq.DemuxRemapped = req.DemuxInputFormat != "matroska"
		if inputPath == "" {
			inputPath = "pipe:0"
		}
	}

	resolvedSpec := resolveTranscodeSpec(req.Spec, req.ProfileHash)

	switch req.Mode {
	case TranscodeModeAudioCMAF:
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
		segReq.AudioSpec = &hwspec.AudioTranscodeSpec{
			Input:             inputPath,
			AudioStreamIndex:  audioIdx,
			AudioCodec:        audioCodec,
			Channels:          channels,
			BitrateBPS:        DefaultAudioBitrateBPS(audioCodec, channels),
			StartMS:           req.StartMS,
			DurationMS:        audioDurCapMS,
			SegmentDurationMS: req.GridMS,
		}
	case TranscodeModeWindowCMAF:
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
					if segReq.DemuxInputFormat != "matroska" {
						segReq.DemuxWindowReader = nil
						segReq.DemuxInputFormat = ""
						segReq.DemuxRemapped = false
					}
				} else if p, bErr := a.MaterializeBurnSubtitle(ctx, req.Asset.Subtitles, resolvedSpec.BurnSubtitleIdx); bErr == nil && p != "" {
					burnSubPath = p
					if len(req.Asset.Attachments) > 0 || a.burnCache.HasSharedFonts() {
						atts := make([]compute.BurnAttachmentInput, len(req.Asset.Attachments))
						for i, att := range req.Asset.Attachments {
							atts[i] = compute.BurnAttachmentInput{
								Filename: att.Filename,
								MimeType: att.MimeType,
								BlobKey:  att.BlobKey,
							}
						}
						if fdir, fErr := a.burnCache.MaterializeFonts(ctx, req.Asset.AssetID, req.Asset.MediaRevision, atts, p); fErr == nil && fdir != "" {
							burnSubFontsDir = fdir
						} else if fErr != nil && a.logger != nil {
							a.logger.Warn("failed to materialize burn subtitle fonts",
								"asset_id", req.Asset.AssetID,
								"err", fErr,
							)
						}
					}
					if inlineBytes, ext, ok := compute.ReadInlineBurnSubtitleFile(p); ok {
						burnSubData = inlineBytes
						burnSubExt = ext
					} else {
						segReq.DemuxWindowReader = nil
						segReq.DemuxInputFormat = ""
						segReq.DemuxRemapped = false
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

		wSpec := &hwspec.WindowTranscodeSpec{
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
			(wSpec.SourceHDR == hwspec.HDR10 || wSpec.SourceHDR == hwspec.HDRHLG ||
				(wSpec.SourceHDR == hwspec.HDRDolbyVision && hwspec.IsHDR10CompatibleDolbyVision(wSpec.DVProfile, wSpec.DVBLCompatID))) &&
			wSpec.TargetBitDepth >= 10 {
			wSpec.PreserveHDR = true
		}
		segReq.WindowSpec = wSpec
	default:
		return compute.SegmentRequest{}, ErrInvalidRequest
	}

	return segReq, nil
}

func resolveTranscodeSpec(spec *TranscodeSpec, profileHash string) *TranscodeSpec {
	if spec != nil {
		return spec
	}
	decoded, ok := playback.DecodeProfileToken(strings.TrimSpace(profileHash))
	if !ok {
		return nil
	}
	return &TranscodeSpec{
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

func findSubtitleMeta(subs []SubtitleMeta, idx int) (SubtitleMeta, bool) {
	for _, sub := range subs {
		if sub.Index == idx {
			return sub, true
		}
	}
	return SubtitleMeta{}, false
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
		return hwspec.HDRDolbyVision
	}
	switch strings.ToLower(strings.TrimSpace(colorTransfer)) {
	case "smpte2084", "pq":
		return hwspec.HDR10
	case "arib-std-b67", "hlg":
		return hwspec.HDRHLG
	default:
		return hwspec.HDRNone
	}
}
