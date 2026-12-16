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

	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	// InputModeDemuxStream streams a Demux-at-Edge container chunk to the local worker.
	InputModeDemuxStream = "demux_stream"
	// InputModeRangeURL supplies a direct HTTP/HTTPS URL (such as a presigned S3 URL).
	InputModeRangeURL = "range_url"

	// DefaultRemoteBatchSegments is the default short-batch length (16s at 4s grid)
	// dispatched to local workers so GPU encode slots are released promptly.
	DefaultRemoteBatchSegments = 4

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

// poisonAssetTracker tracks recent worker crashes per (AssetID, MediaRevision)
// with bounded LRU eviction and TTL expiry to block poison assets after repeated crashes.
type poisonAssetTracker struct {
	mu     sync.Mutex
	poison map[poisonAssetKey]poisonAssetEntry
}

func (t *poisonAssetTracker) isPoisoned(assetID int64, mediaRev int32, now time.Time, ttl time.Duration) bool {
	if t == nil || assetID <= 0 {
		return false
	}
	key := poisonAssetKey{assetID: assetID, mediaRev: mediaRev}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.poison == nil {
		return false
	}
	entry, ok := t.poison[key]
	if !ok {
		return false
	}
	if now.Sub(entry.lastCrash) > ttl {
		delete(t.poison, key)
		return false
	}
	return entry.strikes >= poisonAssetStrikeLimit
}

func (t *poisonAssetTracker) recordCrash(assetID int64, mediaRev int32, now time.Time, ttl time.Duration) int {
	if t == nil || assetID <= 0 {
		return 1
	}
	key := poisonAssetKey{assetID: assetID, mediaRev: mediaRev}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.poison == nil {
		t.poison = make(map[poisonAssetKey]poisonAssetEntry, 16)
	}
	entry := t.poison[key]
	if now.Sub(entry.lastCrash) > ttl {
		entry.strikes = 0
	}
	entry.strikes++
	entry.lastCrash = now

	if _, exists := t.poison[key]; !exists && len(t.poison) >= maxPoisonAssetEntries {
		var oldestKey poisonAssetKey
		var oldestTime time.Time
		hasOldest := false
		for k, v := range t.poison {
			if now.Sub(v.lastCrash) > ttl {
				delete(t.poison, k)
				continue
			}
			if !hasOldest || v.lastCrash.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastCrash
				hasOldest = true
			}
		}
		if len(t.poison) >= maxPoisonAssetEntries && hasOldest {
			delete(t.poison, oldestKey)
		}
	}
	t.poison[key] = entry
	return entry.strikes
}

func (t *poisonAssetTracker) clear(assetID int64, mediaRev int32) {
	if t == nil || assetID <= 0 {
		return
	}
	t.mu.Lock()
	if t.poison != nil {
		delete(t.poison, poisonAssetKey{assetID: assetID, mediaRev: mediaRev})
	}
	t.mu.Unlock()
}

// WriteEphemeralBurnSubtitle materializes inline burn-in text subtitle bytes
// into a temporary ASS/SSA file on local tmpfs for Rust libass consumption.
// SRT and WebVTT inputs are pre-converted to ASS via internal/kernel/subtitle
// so goby-media-worker always receives ASS/SSA. Callers must remove the
// returned path once the job finishes.
func WriteEphemeralBurnSubtitle(data []byte, ext string) (string, error) {
	if len(data) == 0 {
		return "", nil
	}
	if len(data) > hwspec.MaxInlineBurnSubtitleBytes {
		return "", fmt.Errorf("subtitle data exceeds %d byte cap", hwspec.MaxInlineBurnSubtitleBytes)
	}
	cleanExt := ".ass"
	convertCodec := ""
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), ".")) {
	case "ass":
		cleanExt = ".ass"
	case "ssa":
		cleanExt = ".ssa"
	case "vtt", "webvtt":
		convertCodec = "vtt"
	case "srt", "subrip", "":
		convertCodec = "srt"
	default:
		return "", fmt.Errorf("unsupported inline burn subtitle extension %q", ext)
	}
	outBytes := data
	if convertCodec != "" {
		converted, err := subtitle.ToASS(convertCodec, data)
		if err != nil {
			return "", err
		}
		outBytes = converted
	}
	f, err := os.CreateTemp("", "goby-burn-sub-*"+cleanExt)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.Write(outBytes); err != nil {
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

// isDeterministicInputErrorMessage reports whether an error message or Rust
// worker error code represents a deterministic bad/corrupt/unsupported input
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
	if err == nil || errors.Is(err, gpupool.ErrPoolBusy) || errors.Is(err, gpupool.ErrHelperUnavailable) || isDeterministicInputError(err) {
		return false
	}
	var jobErr gpupool.JobError
	if errors.As(err, &jobErr) {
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

// HelperPoolRunner executes local CMAF transcode jobs through a resident Rust
// goby-media-worker Pool (gpupool.Pool) with single transparent retry on
// unexpected worker death before any emission and a 2-strike poison-asset
// circuit breaker.
type HelperPoolRunner struct {
	Pool *gpupool.Pool
	// AudioPool optionally executes CPU-only ModeAudioCMAF jobs on a dedicated
	// lightweight software worker pool (zero GPU/VRAM context, scale-to-zero)
	// so audio transcodes never occupy GPU video worker slots. Falls back to
	// Pool when nil or disabled.
	AudioPool     *gpupool.Pool
	Hardware      hwspec.HardwareMatrix
	BatchSegments int           // short-batch size per dispatch; defaults to DefaultRemoteBatchSegments (4), <0 disables batching
	PoisonTTL     time.Duration // defaults to 5m
	Now           func() time.Time

	jobSeq atomic.Uint64
	poison poisonAssetTracker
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

// DedicatedAudioSlots reports the independent interactive CPU pool capacity
// available for ModeAudioCMAF when a separate AudioPool is enabled, allowing
// Scheduler to account audio transcodes without consuming video GPU slots.
func (r *HelperPoolRunner) DedicatedAudioSlots() int {
	if r == nil || r.AudioPool == nil || !r.AudioPool.Enabled() {
		return 0
	}
	return r.AudioPool.PoolSize()
}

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

// HasWarmStream reports whether the video helper pool currently has an idle
// warm helper pinned to streamKey.
func (r *HelperPoolRunner) HasWarmStream(streamKey string) bool {
	if r == nil || r.Pool == nil {
		return false
	}
	return r.Pool.HasWarmStream(streamKey)
}

// ReserveSeekHandoff pins the currently busy warm helper serving streamKey on
// the target pool for mode so a same-session seek reuses that exact helper
// process without releasing and re-acquiring a pool slot.
func (r *HelperPoolRunner) ReserveSeekHandoff(mode, streamKey string) *gpupool.SeekHandoff {
	pool := r.poolForMode(mode)
	if pool == nil || !pool.Enabled() {
		return nil
	}
	return pool.ReserveSeekHandoff(streamKey)
}

// BatchSize returns the bounded short-batch segment count produced per local
// worker dispatch (defaulting to DefaultRemoteBatchSegments = 4).
func (r *HelperPoolRunner) BatchSize() int {
	if r != nil && r.BatchSegments > 0 {
		return r.BatchSegments
	}
	return DefaultRemoteBatchSegments
}

// End finite-batch software video windows at the encoder rather than letting
// the worker encode into the next GOP until Go cancels after observing the
// batch boundary. Preserve shorter explicit windows and leave audio schedules
// and hardware pipelines alone.
func boundSoftwareBatch(p *helperwire.JobStartPayload, batch int) {
	if batch <= 0 || p.Mode != ModeWindowCMAF || p.AudioStreamIndex >= 0 || p.EncodeBackend != hwspec.BackendSoftware || p.GridDurationMS <= 0 {
		return
	}
	limitMS := int64(batch) * p.GridDurationMS
	if p.DurationMS <= 0 || p.DurationMS > limitMS {
		p.DurationMS = limitMS
	}
}

var (
	_ BackendRunner      = (*HelperPoolRunner)(nil)
	_ ArenaBackendRunner = (*HelperPoolRunner)(nil)
	_ BatchRunner        = (*HelperPoolRunner)(nil)
)

func StreamKeyForRequest(req SegmentRequest) string {
	if req.AssetID <= 0 {
		return ""
	}
	return fmt.Sprintf("a%d:r%d:%s:%s:%s", req.AssetID, req.MediaRevision, req.ProfileHash, req.Track, req.Timeline())
}

func resolveHelperInput(req SegmentRequest, specInput string) (mode, url string, ok bool) {
	if req.OpenLocalFile != nil {
		return "fd", "", true
	}
	if req.OpenRemoteRangeURL != nil {
		return InputModeRangeURL, "", true
	}
	if req.DemuxWindowReader != nil {
		return InputModeDemuxStream, "", true
	}
	in := strings.TrimSpace(specInput)
	if in == "" || in == "pipe:0" {
		return "", "", false
	}
	lower := strings.ToLower(in)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return InputModeRangeURL, in, true
	}
	return "local_file", in, true
}

// RunStreamFrames executes one continuous local Rust worker transcode stream,
// preserving verbatim mediaframe.v1 Header metadata on every emitted part.
func (r *HelperPoolRunner) RunStreamFrames(ctx context.Context, rawReq SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	return r.RunStreamArenaFrames(ctx, rawReq, func(segIndex int, part StreamPart, isFinal bool) error {
		raw, err := part.Bytes()
		if err != nil {
			return err
		}
		return emitPart(segIndex, part.Header, raw, isFinal)
	})
}

// RunStreamArenaFrames executes one continuous local Rust worker transcode
// stream backed by a per-job shared ArenaFile (memfd on Linux, unlinked temp
// file elsewhere) passed via SCM_RIGHTS so emitted media parts bypass Go heap
// copies completely. Helpers emitting inline frames remain fully supported.
func (r *HelperPoolRunner) RunStreamArenaFrames(ctx context.Context, rawReq SegmentRequest, emitPart func(segIndex int, part StreamPart, isFinal bool) error) error {
	targetPool := r.poolForMode(rawReq.Mode)
	if r == nil || targetPool == nil || !targetPool.Enabled() {
		return errors.New("compute: resident Rust media engine pool is not configured")
	}
	req, err := rawReq.normalized()
	if err != nil {
		return err
	}
	targetPool = r.poolForMode(req.Mode)
	if targetPool == nil || !targetPool.Enabled() {
		return errors.New("compute: resident Rust media engine pool is not configured")
	}
	if r.poison.isPoisoned(req.AssetID, req.MediaRevision, r.poisonNow(), r.poisonTTL()) {
		return fmt.Errorf("%w: asset %d rev %d blocked by poison-asset circuit breaker after repeated helper crashes",
			ErrUnsupportedInput, req.AssetID, req.MediaRevision)
	}

	var ephemeralSubTmp string
	defer func() {
		if ephemeralSubTmp != "" {
			_ = os.Remove(ephemeralSubTmp)
		}
	}()

	var specInput string
	switch req.Mode {
	case ModeWindowCMAF:
		if req.WindowSpec == nil {
			return fmt.Errorf("%w: window_spec is required for %s", ErrUnsupportedInput, ModeWindowCMAF)
		}
		s := *req.WindowSpec
		if s.BurnSubtitlePath == "" && len(s.BurnSubtitleData) > 0 {
			tmpPath, mErr := WriteEphemeralBurnSubtitle(s.BurnSubtitleData, s.BurnSubtitleExt)
			if mErr != nil {
				return fmt.Errorf("compute: materialize inline burn subtitle: %w", mErr)
			}
			ephemeralSubTmp = tmpPath
			s.BurnSubtitlePath = tmpPath
		}
		specInput = s.Input
		req.WindowSpec = &s
	case ModeAudioCMAF:
		if req.AudioSpec == nil {
			return fmt.Errorf("%w: audio_spec is required for %s", ErrUnsupportedInput, ModeAudioCMAF)
		}
		specInput = req.AudioSpec.Input
	default:
		return fmt.Errorf("%w: unsupported mode %q", ErrUnsupportedInput, req.Mode)
	}

	inputMode, inputURL, inputOK := resolveHelperInput(req, specInput)
	if !inputOK {
		return fmt.Errorf("%w: no usable input for goby-media-worker", ErrUnsupportedInput)
	}

	startSeg := max(0, req.SegmentIndex)
	nextJobID := func() string {
		return fmt.Sprintf("helper-s%d-a%d-g%d-%d", req.SessionID, req.AssetID, startSeg, r.jobSeq.Add(1))
	}
	basePayload, durMS, chunked, err := BuildHelperPayload(req, nextJobID(), inputMode, inputURL, r.Hardware)
	if err != nil {
		return err
	}

	maxSegs := r.BatchSize()
	if req.MaxBatchSegments > 0 && req.MaxBatchSegments < maxSegs {
		maxSegs = req.MaxBatchSegments
	}
	setActiveBatchSize(ctx, maxSegs)
	boundSoftwareBatch(&basePayload, maxSegs)

	consumeOpts := MediaFrameConsumeOptions{
		Chunked:     chunked,
		MaxSegments: maxSegs,
	}

	handoff := seekHandoffFromContext(ctx)
	defer handoff.Cancel()

	for attempt := range 2 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		payload := basePayload
		if attempt > 0 {
			payload.JobID = nextJobID()
		}

		inputReader, cleanupIn, openErr := openRunnerInput(ctx, req, &payload, durMS, maxSegs)
		if openErr != nil {
			return openErr
		}

		var (
			arena       *segcache.ArenaFile
			arenaOSFile *os.File
		)
		if a, aErr := segcache.NewArenaFile(); aErr == nil {
			arena = a
			arenaOSFile = a.File()
		}

		var attemptHandoff *gpupool.SeekHandoff
		if attempt == 0 && handoff != nil {
			attemptHandoff = handoff
			handoff = nil
		}
		emittedAny := false
		runErr := targetPool.RunJobWithArenaPinned(ctx, payload, inputReader, arenaOSFile, attemptHandoff, func(outR io.Reader) (bool, error) {
			return ConsumeMediaFrameArenaParts(outR, arena, consumeOpts, func(segIndex int, part StreamPart, isFinal bool) error {
				emittedAny = true
				return emitPart(segIndex, part, isFinal)
			})
		})
		if arena != nil {
			_ = arena.Release()
		}
		if cleanupIn != nil {
			cleanupIn()
		}

		if runErr == nil {
			r.poison.clear(req.AssetID, req.MediaRevision)
			return nil
		}
		if errors.Is(runErr, gpupool.ErrPoolBusy) {
			return fmt.Errorf("%w: %w", ErrPoolBusy, runErr)
		}
		var jobErr gpupool.JobError
		if errors.As(runErr, &jobErr) && jobErr.Code == "unsupported" {
			return fmt.Errorf("%w: %w", ErrUnsupportedInput, runErr)
		}
		if ctx.Err() == nil && isHelperCrashError(runErr) {
			strikes := r.poison.recordCrash(req.AssetID, req.MediaRevision, r.poisonNow(), r.poisonTTL())
			if !emittedAny && attempt == 0 && strikes < poisonAssetStrikeLimit {
				continue
			}
		}
		return runErr
	}
	return errors.New("compute: helper retry loop exhausted")
}

func openRunnerInput(
	ctx context.Context,
	req SegmentRequest,
	payload *helperwire.JobStartPayload,
	durMS int64,
	maxSegs int,
) (io.Reader, func(), error) {
	if req.OpenLocalFile != nil {
		f, err := req.OpenLocalFile(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("compute: open confined local file: %w", err)
		}
		payload.InputMode = "fd"
		payload.InputURL = ""
		return f, func() { _ = f.Close() }, nil
	}
	if req.OpenRemoteRangeURL != nil {
		rangeURL, cleanup, err := req.OpenRemoteRangeURL(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("compute: open remote range proxy: %w", err)
		}
		payload.InputMode = InputModeRangeURL
		payload.InputURL = rangeURL
		payload.InputFormat = ""
		return nil, cleanup, nil
	}
	if req.DemuxWindowReader != nil {
		demuxWinMS := durMS
		if demuxWinMS <= 0 && maxSegs > 0 {
			gridMS := req.GridDurationMS
			if gridMS <= 0 {
				gridMS = defaultHelperGridMS
			}
			demuxWinMS = int64(maxSegs) * gridMS
			startSeg := max(0, req.SegmentIndex)
			if req.Mode == ModeAudioCMAF && len(req.SegmentSchedule) > startSeg {
				endIdx := min(len(req.SegmentSchedule), startSeg+maxSegs+2)
				if schedWinMS := req.SegmentSchedule[endIdx-1].EndMS - req.SegmentSchedule[startSeg].StartMS; schedWinMS > demuxWinMS {
					demuxWinMS = schedWinMS
				}
			}
		}
		rc, preRollMS, err := req.DemuxWindowReader(ctx, payload.StartMS, demuxWinMS)
		if err != nil {
			return nil, nil, fmt.Errorf("compute: open demux window stream: %w", err)
		}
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
		return rc, func() { _ = rc.Close() }, nil
	}
	return nil, nil, nil
}
