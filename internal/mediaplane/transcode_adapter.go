package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// TranscodeAdapterConfig configures a TranscodeAdapter bridging compute.Scheduler
// directly to mediaplane.TranscodeProvider and ZeroCopyMediaFrameTranscodeProvider.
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

// TranscodeAdapter implements TranscodeProvider and ZeroCopyMediaFrameTranscodeProvider
// directly on top of compute.Scheduler and compute.BurnSubtitleCache.
type TranscodeAdapter struct {
	scheduler *compute.Scheduler
	burnCache *compute.BurnSubtitleCache
	logger    *slog.Logger
}

var (
	_ TranscodeProvider                   = (*TranscodeAdapter)(nil)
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

// ObserveCachedSegmentAndPrefetch updates Scheduler demand for a warm segcache
// hit and triggers non-blocking 50%-watermark async prefetching, building the
// full compute.SegmentRequest lazily ONLY when the batch tracker decides to
// launch a prefetch job.
func (a *TranscodeAdapter) ObserveCachedSegmentAndPrefetch(
	sessionID int64,
	intentRevision int64,
	key segcache.SegmentKey,
	mode string,
	totalDurationMS int64,
	seekByTime bool,
	schedule []cmaf.SegmentSpec,
	buildReq func(context.Context) (TranscodeRequest, error),
) {
	if a.scheduler == nil {
		return
	}
	baseReq := compute.SegmentRequest{
		SeekByTime:      seekByTime,
		SessionID:       sessionID,
		IntentRevision:  intentRevision,
		AssetID:         key.AssetID,
		MediaRevision:   key.MediaRevision,
		ProfileHash:     key.ProfileHash,
		Track:           key.Track,
		SegmentIndex:    key.Index,
		GridDurationMS:  key.Timeline.GridMS,
		TotalDurationMS: totalDurationMS,
		Mode:            mode,
		SegmentSchedule: schedule,
	}
	if buildReq == nil {
		a.scheduler.ObserveCachedSegment(baseReq)
		return
	}
	a.scheduler.ObserveCachedSegmentWithPrefetch(baseReq, func(pfCtx context.Context) (compute.SegmentRequest, error) {
		tReq, err := buildReq(pfCtx)
		if err != nil {
			return compute.SegmentRequest{}, err
		}
		return a.BuildSegmentRequest(pfCtx, tReq)
	})
}

// MaterializeBurnSubtitle materializes a text subtitle blob into the bounded
// tmpfs burn-in cache.
func (a *TranscodeAdapter) MaterializeBurnSubtitle(ctx context.Context, subs []SubtitleMeta, subIdx int) (string, error) {
	if a.burnCache == nil {
		return "", nil
	}
	return a.burnCache.MaterializeSubtitle(ctx, subs, subIdx)
}

// EnsureSegment produces or fetches a transcoded segment via compute.Scheduler.
func (a *TranscodeAdapter) EnsureSegment(ctx context.Context, req TranscodeRequest) ([]byte, error) {
	if a.scheduler == nil {
		return nil, ErrNoTranscoder
	}
	segReq, releaseBuild, err := a.buildSegmentRequestWithLease(ctx, req)
	if err != nil {
		return nil, err
	}
	defer releaseBuild()
	data, err := a.scheduler.FetchSegment(ctx, segReq)
	if err != nil {
		return nil, mapComputeError(err)
	}
	return data, nil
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
	segReq, releaseBuild, err := a.buildSegmentRequestWithLease(ctx, req)
	if err != nil {
		return false, err
	}
	defer releaseBuild()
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
// with confined POSIX FD opening, remote loopback range proxy attachment, and
// materialized burn-in subtitles/fonts.
func (a *TranscodeAdapter) BuildSegmentRequest(ctx context.Context, req TranscodeRequest) (compute.SegmentRequest, error) {
	segReq, releaseBuild, err := a.buildSegmentRequestWithLease(ctx, req)
	if releaseBuild != nil {
		releaseBuild()
	}
	return segReq, err
}

func (a *TranscodeAdapter) buildSegmentRequestWithLease(ctx context.Context, req TranscodeRequest) (compute.SegmentRequest, func(), error) {
	noop := func() {}
	var openLocalFile func(context.Context) (*os.File, error)
	if posix, ok := req.Backend.(*storage.POSIXBackend); ok && posix != nil {
		if req.Asset.FileSize <= 0 {
			if _, err := posix.Stat(ctx, req.Asset.RelPath); err != nil {
				return compute.SegmentRequest{}, noop, err
			}
		} else if _, err := storage.CleanRelPath(req.Asset.RelPath); err != nil {
			return compute.SegmentRequest{}, noop, err
		}
		relPath := req.Asset.RelPath
		openLocalFile = func(openCtx context.Context) (*os.File, error) {
			f, _, err := openConfinedLocalFile(openCtx, posix, relPath)
			return f, err
		}
	}
	totalDurMS := resolveMediaWindow(ctx, &req.Claims, req.Asset.DurationMS).durationMS
	segReq := compute.SegmentRequest{
		SeekByTime:            req.SeekByTime,
		SessionID:             req.Claims.PlaybackSession(),
		IntentRevision:        req.Claims.IntentRevision,
		AssetID:               req.Asset.AssetID,
		MediaRevision:         req.Asset.MediaRevision,
		ProfileHash:           req.ProfileHash,
		Track:                 req.Track,
		SegmentIndex:          req.SegmentIndex,
		GridDurationMS:        req.GridMS,
		TotalDurationMS:       totalDurMS,
		Mode:                  req.Mode,
		SegmentSchedule:       req.SegmentSchedule,
		OpenLocalFile:         openLocalFile,
		SkipInitialCacheCheck: req.SkipInitialCacheCheck,
	}

	if openLocalFile == nil && req.OpenRemoteRangeURL != nil {
		segReq.OpenRemoteRangeURL = req.OpenRemoteRangeURL
	}

	resolvedSpec := resolveTranscodeSpec(req.Spec, req.ProfileHash)
	releaseBuild := noop

	switch req.Mode {
	case TranscodeModeAudioCMAF:
		aSpec := &hwspec.AudioTranscodeSpec{
			AudioStreamIndex:  max(0, req.AudioTrackIdx),
			AudioCodec:        "aac",
			Channels:          2,
			StartMS:           req.StartMS,
			SegmentDurationMS: req.GridMS,
		}
		if resolvedSpec != nil {
			if resolvedSpec.AudioCodec != "" {
				aSpec.AudioCodec = resolvedSpec.AudioCodec
			}
			if resolvedSpec.AudioChannels > 0 {
				aSpec.Channels = resolvedSpec.AudioChannels
			}
		} else if ap, ok := playback.DecodeAudioProfileToken(strings.TrimSpace(req.ProfileHash)); ok {
			aSpec.AudioCodec = ap.AudioCodec
			if ap.AudioChannels > 0 {
				aSpec.Channels = ap.AudioChannels
			}
		}
		if len(req.SegmentSchedule) == 0 && totalDurMS > 0 {
			aSpec.DurationMS = totalDurMS - int64(max(0, req.SegmentIndex))*req.GridMS
		}
		aSpec.BitrateBPS = hwspec.DefaultAudioBitrateBPS(aSpec.AudioCodec, aSpec.Channels)
		segReq.AudioSpec = aSpec
	case TranscodeModeWindowCMAF:
		isVideoOnly := req.Track == "video" || strings.HasPrefix(req.Track, "video@") || req.AudioTrackIdx < 0
		wSpec := &hwspec.WindowTranscodeSpec{
			AudioStreamIndex: req.AudioTrackIdx,
			StartMS:          req.StartMS,
			GridDurationMS:   req.GridMS,
			VideoCodec:       "h264",
			TargetWidth:      1920,
			TargetHeight:     1080,
			VideoBitrateBPS:  4_000_000,
			TargetBitDepth:   8,
			AudioCodec:       "aac",
			AudioChannels:    2,
		}
		if resolvedSpec != nil {
			if resolvedSpec.VideoCodec != "" {
				wSpec.VideoCodec = resolvedSpec.VideoCodec
			}
			if resolvedSpec.AudioCodec != "" {
				wSpec.AudioCodec = resolvedSpec.AudioCodec
			} else if resolvedSpec.SelectedAudioIdx < 0 {
				isVideoOnly = true
			}
			if resolvedSpec.TargetWidth > 0 {
				wSpec.TargetWidth = resolvedSpec.TargetWidth
			}
			if resolvedSpec.TargetHeight > 0 {
				wSpec.TargetHeight = resolvedSpec.TargetHeight
			}
			if resolvedSpec.VideoBitrateBPS > 0 {
				wSpec.VideoBitrateBPS = resolvedSpec.VideoBitrateBPS
			}
			if resolvedSpec.AudioChannels > 0 {
				wSpec.AudioChannels = resolvedSpec.AudioChannels
			}
			if resolvedSpec.TargetBitDepth > 0 {
				wSpec.TargetBitDepth = resolvedSpec.TargetBitDepth
			}
			if !isVideoOnly && resolvedSpec.SelectedAudioIdx >= 0 {
				wSpec.AudioStreamIndex = resolvedSpec.SelectedAudioIdx
			}
			if resolvedSpec.BurnSubtitleIdx >= 0 {
				rel, bErr := a.attachBurnSubtitle(ctx, req.Asset, resolvedSpec.BurnSubtitleIdx, wSpec)
				if bErr != nil {
					return compute.SegmentRequest{}, noop, bErr
				}
				if rel != nil {
					releaseBuild = rel
					burnSubPath := wSpec.BurnSubtitlePath
					burnFontsDir := wSpec.BurnSubtitleFontsDir
					assetCopy := req.Asset
					subIdx := resolvedSpec.BurnSubtitleIdx
					segReq.PinBurnAssets = func(pinCtx context.Context) (func(), error) {
						if a.burnCache == nil {
							return func() {}, nil
						}
						if r, ok := a.burnCache.PinIfPresent(burnSubPath, burnFontsDir); ok {
							return r, nil
						}
						// Re-materialize if an unpinned path was evicted before a delayed prefetch.
						var tmpSpec hwspec.WindowTranscodeSpec
						r, rErr := a.attachBurnSubtitle(pinCtx, assetCopy, subIdx, &tmpSpec)
						if rErr != nil {
							return nil, rErr
						}
						if r == nil {
							return func() {}, nil
						}
						return r, nil
					}
				}
			}
		}

		if isVideoOnly {
			wSpec.AudioCodec = ""
			wSpec.AudioStreamIndex = -1
			wSpec.AudioChannels = 0
		} else if wSpec.AudioCodec != "" && !strings.EqualFold(wSpec.AudioCodec, "copy") {
			wSpec.AudioBitrateBPS = hwspec.DefaultAudioBitrateBPS(wSpec.AudioCodec, wSpec.AudioChannels)
		}
		if remaining := totalDurMS - int64(max(0, req.SegmentIndex))*req.GridMS; remaining > 0 {
			wSpec.DurationMS = remaining
		}
		if v := req.Asset.Video; v != nil {
			wSpec.VideoStreamIndex = v.Index
			wSpec.SourceCodec = v.Codec
			wSpec.SourceBitDepth = v.BitDepth
			wSpec.SourceChroma = v.Chroma
			wSpec.SourceHDR = classifySourceHDR(v.ColorTransfer, v.DVProfile)
			wSpec.DVProfile = v.DVProfile
			wSpec.DVBLCompatID = v.DVBLCompatID
			wSpec.SourceInterlaced = v.Interlaced
		}
		if resolvedSpec != nil && wSpec.ShouldPreserveHDR(resolvedSpec.ToneMapSDR) {
			wSpec.PreserveHDR = true
		}
		segReq.WindowSpec = wSpec
	default:
		releaseBuild()
		return compute.SegmentRequest{}, noop, ErrInvalidRequest
	}

	return segReq, releaseBuild, nil
}

func (a *TranscodeAdapter) attachBurnSubtitle(ctx context.Context, asset AssetMeta, subIdx int, wSpec *hwspec.WindowTranscodeSpec) (func(), error) {
	if sub, ok := findSubtitleMeta(asset.Subtitles, subIdx); ok {
		if bc := subtitle.CanonicalBitmapSubtitleCodec(sub.Codec); bc != "" {
			wSpec.BurnSubtitleStreamIndex = sub.Index
			wSpec.BurnSubtitleCodec = bc
			return nil, nil
		}
	}
	if a.burnCache == nil {
		return nil, fmt.Errorf("%w: burn subtitle cache unavailable for track %d", ErrTrackNotFound, subIdx)
	}
	p, releaseSub, bErr := a.burnCache.AcquireSubtitle(ctx, asset.Subtitles, subIdx)
	if bErr != nil {
		return nil, fmt.Errorf("mediaplane: materialize burn subtitle %d: %w", subIdx, bErr)
	}
	if p == "" {
		releaseSub()
		return nil, fmt.Errorf("%w: burn subtitle track %d unavailable", ErrTrackNotFound, subIdx)
	}
	wSpec.BurnSubtitlePath = p
	var releaseFonts func()
	if len(asset.Attachments) > 0 || a.burnCache.HasSharedFonts() {
		if fdir, relF, fErr := a.burnCache.AcquireFonts(ctx, asset.AssetID, asset.MediaRevision, asset.Attachments, p); fErr == nil && fdir != "" {
			wSpec.BurnSubtitleFontsDir = fdir
			releaseFonts = relF
		} else if fErr != nil && a.logger != nil {
			a.logger.Warn("failed to materialize burn subtitle fonts",
				"asset_id", asset.AssetID,
				"err", fErr,
			)
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if releaseFonts != nil {
				releaseFonts()
			}
			releaseSub()
		})
	}, nil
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

// DefaultAudioBitrateBPS returns a channel-scaled default audio bitrate in bits
// per second for AAC and Opus transcodes when no explicit bitrate is provided.
func DefaultAudioBitrateBPS(codec string, channels int) int64 {
	return hwspec.DefaultAudioBitrateBPS(codec, channels)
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
