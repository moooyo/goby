package compute

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
)

const (
	// HeaderJobSpec carries the JSON-encoded workerwire.WindowJobHeader on remote worker requests.
	HeaderJobSpec = "X-Goby-Job-Spec"

	// RemoteWorkerWindowPath is the HTTP path for streaming window transcodes on goby-worker.
	RemoteWorkerWindowPath = "/worker/v1/transcode/window"

	// InputModeDemuxStream streams a Demux-at-Edge container chunk in the HTTP request body.
	InputModeDemuxStream = "demux_stream"
	// InputModeRangeURL supplies a scoped read-only HTTP Range URL for exotic containers.
	InputModeRangeURL = "range_url"

	// DefaultRemoteBatchSegments is the default short-batch length (16s at 4s grid)
	// dispatched to stateless remote workers so GPU encode slots are released
	// immediately after each batch completes rather than held across client pauses.
	DefaultRemoteBatchSegments = 4

	maxStderrCaptureBytes            = 64 << 10
	defaultRemoteCallerID            = "goby-node"
	defaultMaxRemoteFailoverAttempts = 3
	defaultRemoteAffinityTTL         = 5 * time.Minute
	maxRemoteAffinityEntries         = 4096

	defaultPoisonAssetTTL  = 5 * time.Minute
	poisonAssetStrikeLimit = 2
	maxPoisonAssetEntries  = 1024
)

type poisonAssetKey struct {
	assetID  int64
	mediaRev int32
}

type poisonAssetEntry struct {
	strikes   int
	lastCrash time.Time
}

// isDeterministicInputErrorMessage reports whether an error message or Rust
// helper error code represents a deterministic bad/corrupt/unsupported input
// rather than a transient worker or GPU infrastructure failure.
func isDeterministicInputErrorMessage(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	if lower == "" {
		return false
	}
	for _, marker := range []string{
		"compute: unsupported input",
		"invalid_stream",
		"bad_input",
		"invalid_request",
		"pixel_bomb",
		"no_video_stream",
		"no_audio_stream",
		"invalid data found when processing input",
		"moov atom not found",
		"ebml header parsing failed",
		"corrupt input",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isDeterministicInputError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrUnsupportedInput) || isDeterministicInputErrorMessage(err.Error())
}

func isHelperCrashError(err error) bool {
	if err == nil || errors.Is(err, gpupool.ErrFallbackRequired) || isDeterministicInputError(err) {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, marker := range []string{
		"gpu helper ipc failed",
		"broken pipe",
		"unexpected eof",
		"read mediaframe: eof",
		"helper exited",
		"signal:",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// RemoteAffinityStats reports session-pinned worker routing counters for RemoteWorkerRunner.
type RemoteAffinityStats struct {
	Hits      int64 `json:"hits"`
	Misses    int64 `json:"misses"`
	Failovers int64 `json:"failovers"`
	Pinned    int   `json:"pinned"`
}

type workerAffinityEntry struct {
	workerID string
	lastUsed time.Time
}

type remoteUnreachableError struct {
	err error
}

func (e remoteUnreachableError) Error() string           { return e.err.Error() }
func (e remoteUnreachableError) Unwrap() error           { return e.err }
func (e remoteUnreachableError) WorkerUnreachable() bool { return true }

func isRemoteUnreachableError(err error) bool {
	var ue interface{ WorkerUnreachable() bool }
	return errors.As(err, &ue) && ue.WorkerUnreachable()
}

// HelperPoolRunner executes local CMAF transcode jobs through a resident Rust
// goby-gpu-helper Pool (gpupool.Pool) with zero CLI ffmpeg forks, single
// transparent retry on unexpected helper death before any emission, and a
// 2-strike poison-asset circuit breaker.
type HelperPoolRunner struct {
	Pool *gpupool.Pool
	// AudioPool optionally executes CPU-only ModeAudioCMAF jobs on a dedicated
	// lightweight software helper pool (zero GPU/VRAM context, scale-to-zero)
	// so audio transcodes never occupy GPU video helper slots. Falls back to
	// Pool when nil or disabled.
	AudioPool     *gpupool.Pool
	Hardware      ffmpeg.HardwareMatrix
	Fallback      BackendRunner // optional test-only fallback when helper declines a job
	BatchSegments int           // short-batch size per dispatch; defaults to DefaultRemoteBatchSegments (4), <0 disables batching
	PoisonTTL     time.Duration // defaults to 5m
	Now           func() time.Time

	jobSeq   atomic.Uint64
	poisonMu sync.Mutex
	poison   map[poisonAssetKey]poisonAssetEntry
}

// BatchSize returns the short-batch segment count produced per local helper
// dispatch (defaulting to DefaultRemoteBatchSegments = 4; negative disables
// batching for continuous streaming).
func (r *HelperPoolRunner) BatchSize() int {
	if r == nil || r.BatchSegments < 0 {
		return 0
	}
	if r.BatchSegments > 0 {
		return r.BatchSegments
	}
	return DefaultRemoteBatchSegments
}

func (r *HelperPoolRunner) poolForMode(mode string) *gpupool.Pool {
	if r == nil {
		return nil
	}
	if mode == ModeAudioCMAF && r.AudioPool != nil && r.AudioPool.Enabled() {
		return r.AudioPool
	}
	return r.Pool
}

var (
	_ BackendRunner = (*HelperPoolRunner)(nil)
	_ BatchRunner   = (*HelperPoolRunner)(nil)
	_ BackendRunner = (*RemoteWorkerRunner)(nil)
	_ BatchRunner   = (*RemoteWorkerRunner)(nil)
	_ BackendRunner = (*HybridRunner)(nil)
)

func (r *HelperPoolRunner) poisonNow() time.Time {
	if r != nil && r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *HelperPoolRunner) poisonTTL() time.Duration {
	if r != nil && r.PoisonTTL > 0 {
		return r.PoisonTTL
	}
	return defaultPoisonAssetTTL
}

func (r *HelperPoolRunner) isPoisonedAsset(assetID int64, mediaRev int32) bool {
	if r == nil || assetID <= 0 {
		return false
	}
	key := poisonAssetKey{assetID: assetID, mediaRev: mediaRev}
	now := r.poisonNow()
	ttl := r.poisonTTL()
	r.poisonMu.Lock()
	defer r.poisonMu.Unlock()
	if r.poison == nil {
		return false
	}
	entry, ok := r.poison[key]
	if !ok {
		return false
	}
	if now.Sub(entry.lastCrash) > ttl {
		delete(r.poison, key)
		return false
	}
	return entry.strikes >= poisonAssetStrikeLimit
}

func (r *HelperPoolRunner) recordAssetCrash(assetID int64, mediaRev int32) int {
	if r == nil || assetID <= 0 {
		return 1
	}
	key := poisonAssetKey{assetID: assetID, mediaRev: mediaRev}
	now := r.poisonNow()
	ttl := r.poisonTTL()
	r.poisonMu.Lock()
	defer r.poisonMu.Unlock()
	if r.poison == nil {
		r.poison = make(map[poisonAssetKey]poisonAssetEntry, 16)
	}
	entry := r.poison[key]
	if now.Sub(entry.lastCrash) > ttl {
		entry.strikes = 0
	}
	entry.strikes++
	entry.lastCrash = now

	if _, exists := r.poison[key]; !exists && len(r.poison) >= maxPoisonAssetEntries {
		var oldestKey poisonAssetKey
		var oldestTime time.Time
		hasOldest := false
		for k, v := range r.poison {
			if now.Sub(v.lastCrash) > ttl {
				delete(r.poison, k)
				continue
			}
			if !hasOldest || v.lastCrash.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastCrash
				hasOldest = true
			}
		}
		if len(r.poison) >= maxPoisonAssetEntries && hasOldest {
			delete(r.poison, oldestKey)
		}
	}
	r.poison[key] = entry
	return entry.strikes
}

func (r *HelperPoolRunner) clearAssetStrikes(assetID int64, mediaRev int32) {
	if r == nil || assetID <= 0 {
		return
	}
	r.poisonMu.Lock()
	if r.poison != nil {
		delete(r.poison, poisonAssetKey{assetID: assetID, mediaRev: mediaRev})
	}
	r.poisonMu.Unlock()
}

func resolveHelperInput(req SegmentRequest, specInput string) (mode, url string, ok bool) {
	if req.DemuxWindowReader != nil {
		return InputModeDemuxStream, "", true
	}
	if req.OpenLocalFile != nil {
		return "fd", "", true
	}
	in := strings.TrimSpace(specInput)
	if in == "" || in == "pipe:0" {
		if ru := strings.TrimSpace(req.SourceRangeURL); ru != "" {
			return InputModeRangeURL, ru, true
		}
		return "", "", false
	}
	lower := strings.ToLower(in)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return InputModeRangeURL, in, true
	}
	return "local_file", in, true
}

func (r *HelperPoolRunner) runFallbackFrames(ctx context.Context, rawReq SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	if r != nil && r.Fallback != nil {
		return r.Fallback.RunStreamFrames(ctx, rawReq, emitPart)
	}
	return errors.New("compute: resident Rust media engine pool is not configured")
}

// RunStreamFrames executes one continuous local Rust helper transcode stream,
// preserving verbatim mediaframe.v1 Header metadata on every emitted part.
func (r *HelperPoolRunner) RunStreamFrames(ctx context.Context, rawReq SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	targetPool := r.poolForMode(rawReq.Mode)
	if r == nil || targetPool == nil || !targetPool.Enabled() {
		return r.runFallbackFrames(ctx, rawReq, emitPart)
	}
	req, err := rawReq.normalized()
	if err != nil {
		return err
	}
	targetPool = r.poolForMode(req.Mode)
	if targetPool == nil || !targetPool.Enabled() {
		return r.runFallbackFrames(ctx, rawReq, emitPart)
	}
	if r.isPoisonedAsset(req.AssetID, req.MediaRevision) {
		return fmt.Errorf("%w: asset %d rev %d blocked by poison-asset circuit breaker after repeated helper crashes",
			ErrUnsupportedInput, req.AssetID, req.MediaRevision)
	}

	startSeg := req.SegmentIndex
	if startSeg < 0 {
		startSeg = 0
	}
	gridMS := req.GridDurationMS
	if gridMS <= 0 {
		gridMS = defaultHelperGridMS
	}
	useAudioSchedule := req.Mode == ModeAudioCMAF && len(req.SegmentSchedule) > startSeg
	startMS := int64(startSeg) * gridMS
	if useAudioSchedule {
		startMS = req.SegmentSchedule[startSeg].StartMS
	}

	var ephemeralSubTmp string
	defer func() {
		if ephemeralSubTmp != "" {
			_ = os.Remove(ephemeralSubTmp)
		}
	}()

	var (
		winSpec   *ffmpeg.WindowTranscodeSpec
		audSpec   *ffmpeg.AudioTranscodeSpec
		specInput string
	)
	switch req.Mode {
	case ModeWindowCMAF:
		if req.WindowSpec == nil {
			return fmt.Errorf("%w: window_spec is required for %s", ErrUnsupportedInput, ModeWindowCMAF)
		}
		s := *req.WindowSpec
		if s.BurnSubtitlePath == "" && len(s.BurnSubtitleData) > 0 {
			tmpPath, mErr := writeEphemeralBurnSubtitle(s.BurnSubtitleData, s.BurnSubtitleExt)
			if mErr != nil {
				return fmt.Errorf("compute: materialize inline burn subtitle: %w", mErr)
			}
			ephemeralSubTmp = tmpPath
			s.BurnSubtitlePath = tmpPath
		}
		specInput = s.Input
		winSpec = &s
	case ModeAudioCMAF:
		if req.AudioSpec == nil {
			return fmt.Errorf("%w: audio_spec is required for %s", ErrUnsupportedInput, ModeAudioCMAF)
		}
		s := *req.AudioSpec
		specInput = s.Input
		audSpec = &s
	default:
		return fmt.Errorf("%w: unsupported mode %q", ErrUnsupportedInput, req.Mode)
	}

	inputMode, inputURL, inputOK := resolveHelperInput(req, specInput)
	if !inputOK {
		targetPool.RecordFallback()
		return r.runFallbackFrames(ctx, rawReq, emitPart)
	}

	var audioSchedule []cmaf.SegmentSpec
	if useAudioSchedule {
		audioSchedule = req.SegmentSchedule[startSeg:]
	}
	basePayload, durMS, chunked, err := BuildHelperPayload(HelperPayloadInput{
		JobID:            fmt.Sprintf("helper-s%d-a%d-g%d-%d", req.SessionID, req.AssetID, startSeg, r.jobSeq.Add(1)),
		StreamKey:        StreamKeyForRequest(req),
		Mode:             req.Mode,
		InputMode:        inputMode,
		InputURL:         inputURL,
		DemuxInputFormat: req.DemuxInputFormat,
		StartMS:          startMS,
		StartSegment:     startSeg,
		GridDurationMS:   gridMS,
		UseAudioSchedule: useAudioSchedule,
		AudioSchedule:    audioSchedule,
		WindowSpec:       winSpec,
		AudioSpec:        audSpec,
	}, r.Hardware)
	if err != nil {
		return err
	}

	effectiveHW := r.Hardware
	if winSpec != nil && winSpec.Hardware.Backend != "" {
		effectiveHW = winSpec.Hardware
	}
	if !gpupool.HelperSupportsJob(basePayload, effectiveHW, nil) {
		targetPool.RecordFallback()
		if r.Fallback != nil {
			return r.runFallbackFrames(ctx, rawReq, emitPart)
		}
		return fmt.Errorf("%w: goby-gpu-helper does not support requested transcode pipeline", ErrUnsupportedInput)
	}

	maxSegs := r.BatchSize()
	if req.MaxBatchSegments > 0 && (maxSegs == 0 || req.MaxBatchSegments < maxSegs) {
		maxSegs = req.MaxBatchSegments
	}
	setActiveBatchSize(ctx, maxSegs)

	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		payload := basePayload
		if attempt > 0 {
			payload.JobID = fmt.Sprintf("helper-s%d-a%d-g%d-%d", req.SessionID, req.AssetID, startSeg, r.jobSeq.Add(1))
		}

		var (
			inputReader io.Reader
			cleanupIn   func()
		)
		if req.DemuxWindowReader != nil {
			demuxWinMS := durMS
			if demuxWinMS <= 0 && maxSegs > 0 {
				demuxWinMS = int64(maxSegs) * gridMS
				if useAudioSchedule {
					endIdx := min(len(req.SegmentSchedule), startSeg+maxSegs+2)
					if schedWinMS := req.SegmentSchedule[endIdx-1].EndMS - startMS; schedWinMS > demuxWinMS {
						demuxWinMS = schedWinMS
					}
				}
			}
			rc, preRollMS, derr := req.DemuxWindowReader(ctx, payload.StartMS, demuxWinMS)
			if derr != nil {
				return fmt.Errorf("compute: open demux window stream: %w", derr)
			}
			inputReader = rc
			cleanupIn = func() { _ = rc.Close() }
			payload.InputMode = InputModeDemuxStream
			payload.InputURL = ""
			payload.PreRollMS = max(int64(0), preRollMS)
			if req.DemuxInputFormat != "" {
				payload.InputFormat = req.DemuxInputFormat
			}
			if req.DemuxRemapped {
				if payload.Mode == ModeWindowCMAF {
					payload.VideoStreamIndex = 0
					if payload.AudioStreamIndex >= 0 {
						payload.AudioStreamIndex = 1
					}
				} else if payload.Mode == ModeAudioCMAF {
					payload.AudioStreamIndex = 0
				}
			}
		} else if req.OpenLocalFile != nil {
			f, ferr := req.OpenLocalFile(ctx)
			if ferr != nil {
				return fmt.Errorf("compute: open confined local file: %w", ferr)
			}
			inputReader = f
			cleanupIn = func() { _ = f.Close() }
			payload.InputMode = "fd"
			payload.InputURL = ""
		}

		emittedAny := false
		runErr := targetPool.RunJob(ctx, payload, inputReader, func(outR io.Reader) (bool, error) {
			return ConsumeMediaFrameStreamParts(outR, MediaFrameConsumeOptions{
				Chunked:     chunked,
				MaxSegments: maxSegs,
			}, func(segIndex int, hdr mediaframe.Header, data []byte, isFinal bool) error {
				emittedAny = true
				return emitPart(segIndex, hdr, data, isFinal)
			})
		})
		if cleanupIn != nil {
			cleanupIn()
		}

		if runErr == nil {
			r.clearAssetStrikes(req.AssetID, req.MediaRevision)
			return nil
		}
		if errors.Is(runErr, gpupool.ErrFallbackRequired) {
			if r.Fallback == nil && strings.Contains(runErr.Error(), "no idle warm helper") {
				return fmt.Errorf("%w: %v", ErrPoolBusy, runErr)
			}
			if r.Fallback != nil && !emittedAny {
				return r.runFallbackFrames(ctx, rawReq, emitPart)
			}
			return runErr
		}
		if ctx.Err() == nil && isHelperCrashError(runErr) {
			strikes := r.recordAssetCrash(req.AssetID, req.MediaRevision)
			if !emittedAny && attempt == 0 && strikes < poisonAssetStrikeLimit {
				continue
			}
		}
		return runErr
	}
	return errors.New("compute: helper retry loop exhausted")
}

func writeEphemeralBurnSubtitle(data []byte, ext string) (string, error) {
	if len(data) == 0 {
		return "", nil
	}
	if len(data) > ffmpeg.MaxInlineBurnSubtitleBytes {
		return "", fmt.Errorf("subtitle data exceeds %d byte cap", ffmpeg.MaxInlineBurnSubtitleBytes)
	}
	cleanExt := ".srt"
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), ".")) {
	case "ass":
		cleanExt = ".ass"
	case "ssa":
		cleanExt = ".ssa"
	case "vtt", "webvtt":
		cleanExt = ".vtt"
	case "srt", "subrip", "":
		cleanExt = ".srt"
	default:
		return "", fmt.Errorf("unsupported inline burn subtitle extension %q", ext)
	}
	f, err := os.CreateTemp("", "goby-burn-sub-*"+cleanExt)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}
