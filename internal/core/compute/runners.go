package compute

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/kernel/workerwire"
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
	Fallback      ProgressiveBackendRunner // optional test-only fallback when helper declines a job
	BatchSegments int                      // short-batch size per dispatch; defaults to DefaultRemoteBatchSegments (4), <0 disables batching
	PoisonTTL     time.Duration            // defaults to 5m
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
	_ ProgressiveBackendRunner = (*HelperPoolRunner)(nil)
	_ MediaFrameBackendRunner  = (*HelperPoolRunner)(nil)
	_ BatchRunner              = (*HelperPoolRunner)(nil)
	_ ProgressiveBackendRunner = (*RemoteWorkerRunner)(nil)
	_ MediaFrameBackendRunner  = (*RemoteWorkerRunner)(nil)
	_ ProgressiveBackendRunner = (*HybridRunner)(nil)
	_ MediaFrameBackendRunner  = (*HybridRunner)(nil)
	_ BatchRunner              = (*RemoteWorkerRunner)(nil)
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

// assembleChunkEmitter adapts a whole-segment emit callback to a progressive
// chunk emitter by buffering partial chunks per segIndex until isFinal is true.
func assembleChunkEmitter(emit func(segIndex int, data []byte) error) func(segIndex int, chunk []byte, isFinal bool) error {
	pending := make(map[int][]byte)
	return func(segIndex int, chunk []byte, isFinal bool) error {
		if !isFinal {
			if len(chunk) > 0 {
				pending[segIndex] = append(pending[segIndex], chunk...)
			}
			return nil
		}
		buf, had := pending[segIndex]
		if had {
			delete(pending, segIndex)
			if len(chunk) > 0 {
				buf = append(buf, chunk...)
			}
			return emit(segIndex, buf)
		}
		return emit(segIndex, chunk)
	}
}

// RunStream executes one continuous local Rust helper transcode stream and emits
// init.mp4 (index -1) followed by complete media segments starting at startSeg.
func (r *HelperPoolRunner) RunStream(ctx context.Context, rawReq SegmentRequest, emit func(segIndex int, data []byte) error) error {
	return r.RunStreamProgressive(ctx, rawReq, assembleChunkEmitter(emit))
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
		if mf, ok := r.Fallback.(MediaFrameBackendRunner); ok {
			return mf.RunStreamFrames(ctx, rawReq, emitPart)
		}
		return r.Fallback.RunStreamProgressive(ctx, rawReq, func(segIndex int, chunk []byte, isFinal bool) error {
			return emitPart(segIndex, mediaframe.Header{}, chunk, isFinal)
		})
	}
	return errors.New("compute: resident Rust media engine pool is not configured")
}

// RunStreamProgressive executes one continuous local Rust helper transcode stream,
// emitting init.mp4 (index -1) followed by progressive moof+mdat chunks grouped
// onto deterministic GridDurationMS segment boundaries.
func (r *HelperPoolRunner) RunStreamProgressive(ctx context.Context, rawReq SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error {
	return r.RunStreamFrames(ctx, rawReq, func(segIndex int, _ mediaframe.Header, payload []byte, isFinal bool) error {
		return emitChunk(segIndex, payload, isFinal)
	})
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

// RemoteWorkerRunner dispatches short-batch CMAF transcode jobs to healthy
// stateless goby-worker nodes selected from WorkerRegistry over mutual HMAC-SHA256
// authenticated HTTP streaming with worker-owned slot admission and ranked failover.
type RemoteWorkerRunner struct {
	Registry         *WorkerRegistry
	Auth             *workerwire.Authenticator
	CallerID         string
	Client           *http.Client
	BatchSegments    int           // short-batch size per dispatch; defaults to DefaultRemoteBatchSegments (4)
	WindowSegments   int           // optional fallback when BatchSegments == 0
	RequireHardware  bool
	MaxAttempts      int           // max candidate HTTP dispatch attempts; defaults to 3
	UnhealthyBackoff time.Duration // local backoff duration on transport/5xx error; defaults to 15s
	BusyBackoff      time.Duration // short local cooldown on 503 slots_busy; defaults to 500ms
	AffinityTTL      time.Duration // session->worker pin TTL; defaults to 5m (negative disables pinning)
	Now              func() time.Time

	jobSeq           atomic.Uint64
	affinityMu       sync.Mutex
	affinity         map[string]workerAffinityEntry
	affinityHits     atomic.Int64
	affinityMisses   atomic.Int64
	affinityFailover atomic.Int64
}

// AffinityStats returns point-in-time session-pinned remote worker routing metrics.
func (r *RemoteWorkerRunner) AffinityStats() RemoteAffinityStats {
	if r == nil {
		return RemoteAffinityStats{}
	}
	r.affinityMu.Lock()
	pinned := len(r.affinity)
	r.affinityMu.Unlock()
	return RemoteAffinityStats{
		Hits:      r.affinityHits.Load(),
		Misses:    r.affinityMisses.Load(),
		Failovers: r.affinityFailover.Load(),
		Pinned:    pinned,
	}
}

func (r *RemoteWorkerRunner) affinityNow() time.Time {
	if r != nil && r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *RemoteWorkerRunner) affinityTTL() time.Duration {
	if r == nil || r.AffinityTTL == 0 {
		return defaultRemoteAffinityTTL
	}
	if r.AffinityTTL < 0 {
		return 0
	}
	return r.AffinityTTL
}

func remoteAffinityKey(req SegmentRequest) string {
	sk := StreamKeyForRequest(req)
	if req.SessionID > 0 {
		return fmt.Sprintf("s%d:%s", req.SessionID, sk)
	}
	return sk
}

func (r *RemoteWorkerRunner) lookupPinnedWorker(key string) string {
	ttl := r.affinityTTL()
	if ttl <= 0 || key == "" {
		return ""
	}
	now := r.affinityNow()
	r.affinityMu.Lock()
	defer r.affinityMu.Unlock()
	if r.affinity == nil {
		return ""
	}
	entry, ok := r.affinity[key]
	if !ok {
		return ""
	}
	if now.Sub(entry.lastUsed) > ttl {
		delete(r.affinity, key)
		return ""
	}
	return entry.workerID
}

func (r *RemoteWorkerRunner) pinWorker(key, workerID string) {
	ttl := r.affinityTTL()
	if ttl <= 0 || key == "" || workerID == "" {
		return
	}
	now := r.affinityNow()
	r.affinityMu.Lock()
	defer r.affinityMu.Unlock()
	if r.affinity == nil {
		r.affinity = make(map[string]workerAffinityEntry, 64)
	}
	if len(r.affinity) >= maxRemoteAffinityEntries {
		// Evict expired entries first, then oldest entry if still full.
		var oldestKey string
		var oldestTime time.Time
		for k, v := range r.affinity {
			if now.Sub(v.lastUsed) > ttl {
				delete(r.affinity, k)
				continue
			}
			if oldestKey == "" || v.lastUsed.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastUsed
			}
		}
		if len(r.affinity) >= maxRemoteAffinityEntries && oldestKey != "" {
			delete(r.affinity, oldestKey)
		}
	}
	r.affinity[key] = workerAffinityEntry{workerID: workerID, lastUsed: now}
}

func (r *RemoteWorkerRunner) unpinWorker(key, workerID string) {
	if key == "" {
		return
	}
	r.affinityMu.Lock()
	if r.affinity != nil {
		if cur, ok := r.affinity[key]; ok && (workerID == "" || cur.workerID == workerID) {
			delete(r.affinity, key)
		}
	}
	r.affinityMu.Unlock()
}

// BatchSize returns the short-batch segment count produced per remote worker
// dispatch (defaulting to DefaultRemoteBatchSegments = 4).
func (r *RemoteWorkerRunner) BatchSize() int {
	if r == nil {
		return 0
	}
	if r.BatchSegments > 0 {
		return r.BatchSegments
	}
	if r.WindowSegments > 0 {
		return r.WindowSegments
	}
	return DefaultRemoteBatchSegments
}

func (r *RemoteWorkerRunner) unhealthyBackoff() time.Duration {
	if r.UnhealthyBackoff > 0 {
		return r.UnhealthyBackoff
	}
	return defaultWorkerUnhealthyTTL
}

func (r *RemoteWorkerRunner) busyBackoff() time.Duration {
	if r.BusyBackoff > 0 {
		return r.BusyBackoff
	}
	return defaultWorkerBusyTTL
}

// JobSpecDigestHex computes the SHA-256 hex digest of the raw X-Goby-Job-Spec
// JSON payload used as bodyHashHex in mutual HMAC-SHA256 workerwire signatures.
func JobSpecDigestHex(specJSON []byte) string {
	sum := sha256.Sum256(specJSON)
	return hex.EncodeToString(sum[:])
}

// RunStream selects ranked matching remote workers and emits complete CMAF
// segments by delegating to RunStreamProgressive.
func (r *RemoteWorkerRunner) RunStream(ctx context.Context, rawReq SegmentRequest, emit func(segIndex int, data []byte) error) error {
	return r.RunStreamProgressive(ctx, rawReq, assembleChunkEmitter(emit))
}

// RunStreamProgressive selects ranked matching remote workers and streams
// progressive raw CMAF chunks by delegating to RunStreamFrames.
func (r *RemoteWorkerRunner) RunStreamProgressive(ctx context.Context, rawReq SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error {
	return r.RunStreamFrames(ctx, rawReq, func(segIndex int, _ mediaframe.Header, payload []byte, isFinal bool) error {
		return emitChunk(segIndex, payload, isFinal)
	})
}

// RunStreamFrames selects ranked matching remote workers, streams either a
// Demux-at-Edge chunk (demux_stream) or a scoped fallback Range URL (range_url)
// to POST <advertise_url>/worker/v1/transcode/window where the worker itself
// enforces encode-slot admission with zero database writes, forwards each
// verbatim mediaframe.v1 part immediately, and seamlessly fails over across
// candidates on HTTP 503/5xx or transport errors before any frame is emitted.
func (r *RemoteWorkerRunner) RunStreamFrames(ctx context.Context, rawReq SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	if r.Registry == nil {
		return errors.New("compute: worker registry is required")
	}
	if r.Auth == nil {
		return errors.New("compute: workerwire authenticator is required")
	}

	req, err := rawReq.normalized()
	if err != nil {
		return err
	}
	if req.DemuxWindowReader == nil && strings.TrimSpace(req.SourceRangeURL) == "" {
		return fmt.Errorf("%w: remote worker requires DemuxWindowReader or SourceRangeURL", ErrUnsupportedInput)
	}

	startSeg := req.SegmentIndex
	if startSeg < 0 {
		startSeg = 0
	}
	useAudioSchedule := req.Mode == ModeAudioCMAF && len(req.SegmentSchedule) > startSeg
	startMS := int64(startSeg) * req.GridDurationMS
	if useAudioSchedule {
		startMS = req.SegmentSchedule[startSeg].StartMS
	}

	capReq := CapabilityRequirement{
		RequireHardware: r.RequireHardware,
	}
	if req.Mode == ModeWindowCMAF {
		if req.WindowSpec == nil {
			return fmt.Errorf("%w: window_spec is required for %s", ErrUnsupportedInput, ModeWindowCMAF)
		}
		if req.WindowSpec.StartMS > 0 {
			startMS = req.WindowSpec.StartMS
		}
		if req.WindowSpec.BurnSubtitlePath != "" && len(req.WindowSpec.BurnSubtitleData) == 0 {
			return fmt.Errorf("%w: local-only burn subtitle path cannot be dispatched to remote worker", ErrUnsupportedInput)
		}
		capReq.SourceCodec = req.WindowSpec.SourceCodec
		capReq.SourceBitDepth = req.WindowSpec.SourceBitDepth
		capReq.SourceChroma = req.WindowSpec.SourceChroma
		capReq.SourceHDR = req.WindowSpec.SourceHDR
		capReq.SourceInterlaced = req.WindowSpec.SourceInterlaced
		capReq.PreserveHDR = req.WindowSpec.PreserveHDR
		capReq.TargetCodec = req.WindowSpec.VideoCodec
		capReq.TargetBitDepth = req.WindowSpec.TargetBitDepth
		capReq.BurnSubtitle = req.WindowSpec.BurnSubtitlePath != "" || len(req.WindowSpec.BurnSubtitleData) > 0 || req.WindowSpec.BurnSubtitleCodec != ""
	} else if req.AudioSpec == nil {
		return fmt.Errorf("%w: audio_spec is required for %s", ErrUnsupportedInput, ModeAudioCMAF)
	} else if !useAudioSchedule && req.AudioSpec.StartMS > 0 {
		startMS = req.AudioSpec.StartMS
	}

	affinityKey := remoteAffinityKey(req)
	preferredWorkerID := r.lookupPinnedWorker(affinityKey)
	capReq.PreferredWorkerID = preferredWorkerID

	candidates, err := r.Registry.SelectCandidates(ctx, capReq)
	if err != nil {
		return err
	}

	windowSegs := r.BatchSize()
	if req.MaxBatchSegments > 0 && req.MaxBatchSegments < windowSegs {
		windowSegs = req.MaxBatchSegments
	}
	setActiveBatchSize(ctx, windowSegs)
	windowMS := int64(windowSegs) * req.GridDurationMS
	if useAudioSchedule {
		endIdx := min(len(req.SegmentSchedule), startSeg+windowSegs+2)
		if schedWinMS := req.SegmentSchedule[endIdx-1].EndMS - startMS; schedWinMS > windowMS {
			windowMS = schedWinMS
		}
	}

	maxAttempts := r.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxRemoteFailoverAttempts
	}

	var (
		attempts int
		sawBusy  bool
		lastErr  error
	)

	for _, worker := range candidates {
		if attempts >= maxAttempts {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		attempts++
		emittedAny, retryable, attemptErr := r.runCandidateStream(
			ctx, req, worker, startSeg, startMS, useAudioSchedule, windowSegs, windowMS, emitPart,
		)
		if attemptErr == nil || emittedAny {
			r.pinWorker(affinityKey, worker.WorkerID)
			if preferredWorkerID != "" {
				if worker.WorkerID == preferredWorkerID {
					r.affinityHits.Add(1)
				} else {
					r.affinityFailover.Add(1)
				}
			} else {
				r.affinityMisses.Add(1)
			}
			return attemptErr
		}
		if worker.WorkerID == preferredWorkerID {
			r.unpinWorker(affinityKey, worker.WorkerID)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !retryable {
			return attemptErr
		}
		if errors.Is(attemptErr, ErrPoolBusy) {
			sawBusy = true
		} else if !errors.Is(attemptErr, ErrNoMatchingWorker) {
			lastErr = attemptErr
		}
	}

	if lastErr != nil {
		return lastErr
	}
	if sawBusy {
		return ErrPoolBusy
	}
	return ErrNoMatchingWorker
}

func (r *RemoteWorkerRunner) runCandidateStream(
	ctx context.Context,
	req SegmentRequest,
	worker WorkerRecord,
	startSeg int,
	startMS int64,
	useAudioSchedule bool,
	windowSegs int,
	windowMS int64,
	emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error,
) (emittedAny bool, retryable bool, err error) {
	jobHdr := workerwire.WindowJobHeader{
		JobID:          fmt.Sprintf("s%d-a%d-g%d-%d", req.SessionID, req.AssetID, startSeg, r.jobSeq.Add(1)),
		SessionID:      req.SessionID,
		StreamKey:      StreamKeyForRequest(req),
		Mode:           req.Mode,
		StartSegment:   startSeg,
		WindowSegments: windowSegs,
	}
	if useAudioSchedule {
		endIdx := min(len(req.SegmentSchedule), startSeg+windowSegs+2)
		sched := make([]workerwire.SegmentWindow, 0, endIdx-startSeg)
		for _, seg := range req.SegmentSchedule[startSeg:endIdx] {
			sched = append(sched, workerwire.SegmentWindow{
				StartMS: seg.StartMS,
				EndMS:   seg.EndMS,
			})
		}
		jobHdr.SegmentSchedule = sched
	}

	var (
		body           io.ReadCloser
		contentType    string
		demuxPreRollMS int64
	)

	if req.DemuxWindowReader != nil {
		rc, preRollMS, derr := req.DemuxWindowReader(ctx, startMS, windowMS)
		if derr != nil {
			return false, false, fmt.Errorf("compute: open demux window stream: %w", derr)
		}
		defer rc.Close()
		body = rc
		demuxPreRollMS = max(int64(0), preRollMS)
		jobHdr.InputMode = InputModeDemuxStream
		jobHdr.DemuxInputFormat = req.DemuxInputFormat
		contentType = "application/octet-stream"
	} else {
		jobHdr.InputMode = InputModeRangeURL
		jobHdr.SourceRangeURL = strings.TrimSpace(req.SourceRangeURL)
		contentType = "application/json"
	}

	var burnSubPreamble []byte
	if req.Mode == ModeWindowCMAF {
		spec := *req.WindowSpec
		if len(spec.BurnSubtitleData) > 0 {
			// Never leak node-local temp paths to stateless remote workers and
			// carry inline subtitle bytes in a length-prefixed body preamble so
			// X-Goby-Job-Spec stays well below the 64 KiB HTTP header cap.
			spec.BurnSubtitlePath = ""
			preamble, pErr := workerwire.EncodeBurnSubtitlePreamble(spec.BurnSubtitleData)
			if pErr != nil {
				return false, false, fmt.Errorf("compute: encode burn subtitle preamble: %w", pErr)
			}
			burnSubPreamble = preamble
			jobHdr.BurnSubtitleInBody = true
			jobHdr.BurnSubtitleSHA256 = JobSpecDigestHex(spec.BurnSubtitleData)
			spec.BurnSubtitleData = nil
		}
		if spec.GridDurationMS <= 0 {
			spec.GridDurationMS = req.GridDurationMS
		}
		if spec.StartMS == 0 && startMS > 0 {
			spec.StartMS = startMS
		}
		if jobHdr.InputMode == InputModeDemuxStream {
			spec.Input = "pipe:0"
			spec.PreRollMS = demuxPreRollMS
			if req.DemuxInputFormat != "" {
				spec.InputFormat = req.DemuxInputFormat
			}
			if req.DemuxRemapped {
				spec.VideoStreamIndex = 0
				if spec.AudioStreamIndex >= 0 {
					spec.AudioStreamIndex = 1
				}
			}
		} else if spec.Input == "" {
			spec.Input = jobHdr.SourceRangeURL
		}
		jobHdr.WindowSpec = &spec
	} else {
		spec := *req.AudioSpec
		if spec.SegmentDurationMS <= 0 {
			spec.SegmentDurationMS = req.GridDurationMS
		}
		if useAudioSchedule {
			spec.StartMS = startMS
		} else if spec.StartMS == 0 && startMS > 0 {
			spec.StartMS = startMS
		}
		if jobHdr.InputMode == InputModeDemuxStream {
			spec.Input = "pipe:0"
			spec.PreRollMS = demuxPreRollMS
			if req.DemuxInputFormat != "" {
				spec.InputFormat = req.DemuxInputFormat
			}
			if req.DemuxRemapped {
				spec.AudioStreamIndex = 0
			}
		} else if spec.Input == "" {
			spec.Input = jobHdr.SourceRangeURL
		}
		jobHdr.AudioSpec = &spec
	}

	specJSON, mErr := json.Marshal(jobHdr)
	if mErr != nil {
		return false, false, fmt.Errorf("compute: marshal remote job header: %w", mErr)
	}

	endpoint := strings.TrimRight(worker.AdvertiseURL, "/") + RemoteWorkerWindowPath
	var reqBody io.Reader
	switch {
	case len(burnSubPreamble) > 0 && body != nil:
		reqBody = io.MultiReader(bytes.NewReader(burnSubPreamble), body)
		contentType = "application/octet-stream"
	case len(burnSubPreamble) > 0:
		reqBody = bytes.NewReader(burnSubPreamble)
		contentType = "application/octet-stream"
	case body != nil:
		reqBody = body
	}
	httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, reqBody)
	if reqErr != nil {
		return false, false, fmt.Errorf("compute: build remote worker request: %w", reqErr)
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set("Accept", mediaframe.ContentType)
	httpReq.Header.Set(HeaderJobSpec, string(specJSON))
	reqid.InjectHTTP(ctx, httpReq.Header)

	callerID := strings.TrimSpace(r.CallerID)
	if callerID == "" {
		callerID = defaultRemoteCallerID
	}
	now := time.Now().UTC()
	if r.Now != nil {
		now = r.Now()
	}
	if signErr := r.Auth.SignRequest(httpReq, callerID, JobSpecDigestHex(specJSON), now); signErr != nil {
		return false, false, fmt.Errorf("compute: sign remote worker request: %w", signErr)
	}

	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, doErr := client.Do(httpReq)
	if doErr != nil {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
		return false, true, remoteUnreachableError{
			err: fmt.Errorf("compute: remote worker %q request failed: %w", worker.WorkerID, doErr),
		}
	}
	defer resp.Body.Close()

	if rawFree := strings.TrimSpace(resp.Header.Get(workerwire.HeaderWorkerFreeSlots)); rawFree != "" {
		if freeSlots, parseErr := strconv.Atoi(rawFree); parseErr == nil && freeSlots >= 0 {
			r.Registry.ObserveWorkerFreeSlots(worker.WorkerID, freeSlots)
		}
	}

	switch {
	case resp.StatusCode == http.StatusOK:
		defer r.Registry.ReleaseWorkerSlotHint(worker.WorkerID)
	case resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		reason := strings.ToLower(strings.TrimSpace(resp.Header.Get(workerwire.HeaderWorkerReason)))
		if reason == workerwire.WorkerReasonDraining {
			r.Registry.MarkWorkerDrainingLocal(worker.WorkerID)
			return false, true, ErrNoMatchingWorker
		}
		r.Registry.MarkWorkerBusy(worker.WorkerID, r.busyBackoff())
		return false, true, ErrPoolBusy
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, false, workerwire.ErrUnauthorized
	case resp.StatusCode >= http.StatusInternalServerError:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(snippet))
		// Never blacklist healthy GPU workers on deterministic bad/corrupt media input.
		if isDeterministicInputErrorMessage(msg) {
			return false, false, fmt.Errorf("%w: remote worker %q returned HTTP %d: %s", ErrUnsupportedInput, worker.WorkerID, resp.StatusCode, msg)
		}
		r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
		if msg != "" {
			return false, true, remoteUnreachableError{
				err: fmt.Errorf("compute: remote worker %q returned HTTP %d: %s", worker.WorkerID, resp.StatusCode, msg),
			}
		}
		return false, true, remoteUnreachableError{
			err: fmt.Errorf("compute: remote worker %q returned HTTP %d", worker.WorkerID, resp.StatusCode),
		}
	default:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(snippet))
		if msg != "" {
			return false, false, fmt.Errorf("compute: remote worker %q returned HTTP %d: %s", worker.WorkerID, resp.StatusCode, msg)
		}
		return false, false, fmt.Errorf("compute: remote worker %q returned HTTP %d", worker.WorkerID, resp.StatusCode)
	}

	if strings.HasPrefix(resp.Header.Get("Content-Type"), mediaframe.ContentType) {
		var emitErr error
		_, mfErr := ConsumeMediaFrameStreamParts(resp.Body, MediaFrameConsumeOptions{
			Chunked:    true,
			RequireEOS: true,
		}, func(segIdx int, hdr mediaframe.Header, data []byte, isFinal bool) error {
			emittedAny = true
			if err := emitPart(segIdx, hdr, data, isFinal); err != nil {
				emitErr = err
				return err
			}
			return nil
		})
		if emitErr != nil {
			return emittedAny, false, emitErr
		}
		if mfErr == nil {
			return emittedAny, false, nil
		}
		if ctx.Err() != nil {
			return emittedAny, false, ctx.Err()
		}
		if isDeterministicInputErrorMessage(mfErr.Error()) {
			return emittedAny, false, fmt.Errorf("%w: remote worker %q stream error: %v", ErrUnsupportedInput, worker.WorkerID, mfErr)
		}
		r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
		wrapped := fmt.Errorf("compute: remote worker %q mediaframe stream error: %w", worker.WorkerID, mfErr)
		if !emittedAny {
			return false, true, remoteUnreachableError{err: wrapped}
		}
		return true, false, wrapped
	}

	for {
		frame, ferr := workerwire.ReadSegmentFrame(resp.Body)
		if errors.Is(ferr, io.EOF) {
			if ctx.Err() != nil {
				return emittedAny, false, ctx.Err()
			}
			r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
			truncErr := fmt.Errorf("compute: remote worker %q stream truncated before end marker: %w", worker.WorkerID, io.ErrUnexpectedEOF)
			if !emittedAny {
				return false, true, remoteUnreachableError{err: truncErr}
			}
			return true, false, truncErr
		}
		if ferr != nil {
			if ctx.Err() != nil {
				return emittedAny, false, ctx.Err()
			}
			r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
			if !emittedAny {
				return false, true, remoteUnreachableError{
					err: fmt.Errorf("compute: read remote segment frame: %w", ferr),
				}
			}
			return true, false, fmt.Errorf("compute: read remote segment frame: %w", ferr)
		}
		if frame.IsStreamEndOK() {
			return emittedAny, false, nil
		}
		if frame.IsStreamError() {
			msg := strings.TrimSpace(string(frame.Data))
			if msg == "" {
				msg = "remote worker stream error"
			}
			// Distinguish deterministic bad-input failures from worker/GPU faults so a
			// single corrupt file never blacklists healthy remote workers.
			if isDeterministicInputErrorMessage(msg) {
				return emittedAny, false, fmt.Errorf("%w: remote worker %q stream error: %s", ErrUnsupportedInput, worker.WorkerID, msg)
			}
			r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
			streamErr := fmt.Errorf("compute: remote worker %q stream error: %s", worker.WorkerID, msg)
			if !emittedAny {
				return false, true, remoteUnreachableError{err: streamErr}
			}
			return true, false, streamErr
		}
		var (
			mfHdr   mediaframe.Header
			payload = frame.Data
		)
		if frame.IsMediaFrame() {
			var decErr error
			mfHdr, payload, decErr = mediaframe.DecodeFrameBytes(frame.Data)
			if decErr != nil {
				r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
				corruptErr := fmt.Errorf("compute: decode remote mediaframe from %q: %w", worker.WorkerID, decErr)
				if !emittedAny {
					return false, true, remoteUnreachableError{err: corruptErr}
				}
				return true, false, corruptErr
			}
		}
		emittedAny = true
		if emitErr := emitPart(int(frame.Index), mfHdr, payload, frame.IsFinal()); emitErr != nil {
			return true, false, emitErr
		}
	}
}

// StreamKeyForRequest returns the canonical per-stream identity key used to
// scope warm AVFilterGraph reuse strictly to consecutive seeks/continuations of
// the same asset, revision, profile, and track.
func StreamKeyForRequest(req SegmentRequest) string {
	if req.AssetID <= 0 {
		return ""
	}
	return fmt.Sprintf("a%d:r%d:%s:%s", req.AssetID, req.MediaRevision, req.ProfileHash, req.Track)
}

// HybridRunner dispatches transcode streams to healthy remote goby-worker nodes
// via Remote when available, and seamlessly falls back to Local execution
// (warm Rust GPU pool or local FFmpeg) when no healthy remote worker is
// available, all remote workers are busy, or remote workers are unreachable
// before any segment is emitted.
type HybridRunner struct {
	Remote *RemoteWorkerRunner
	Local  ProgressiveBackendRunner
}

// RunStream attempts remote worker execution first (preferring GPU/stateless
// pool capacity) and falls back to Local on ErrNoMatchingWorker, ErrPoolBusy,
// or unreachable/502 worker errors before any segment has been emitted.
func (h *HybridRunner) RunStream(ctx context.Context, req SegmentRequest, emit func(segIndex int, data []byte) error) error {
	return h.RunStreamProgressive(ctx, req, assembleChunkEmitter(emit))
}

// RunStreamProgressive attempts progressive remote worker streaming first and
// falls back to Local on ErrNoMatchingWorker, ErrPoolBusy, or unreachable/502
// worker errors before any chunk has been emitted.
func (h *HybridRunner) RunStreamProgressive(ctx context.Context, req SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error {
	return h.RunStreamFrames(ctx, req, func(segIndex int, _ mediaframe.Header, payload []byte, isFinal bool) error {
		return emitChunk(segIndex, payload, isFinal)
	})
}

// RunStreamFrames preserves verbatim mediaframe.v1 Header metadata across both
// remote goby-worker streaming and local HelperPoolRunner fallback.
func (h *HybridRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	localOnlySub := req.Mode == ModeWindowCMAF && req.WindowSpec != nil &&
		req.WindowSpec.BurnSubtitlePath != "" && len(req.WindowSpec.BurnSubtitleData) == 0
	if !localOnlySub && h.Remote != nil && h.Remote.Registry != nil && h.Remote.Auth != nil &&
		(strings.TrimSpace(req.SourceRangeURL) != "" || req.DemuxWindowReader != nil) {
		emitted := false
		err := h.Remote.RunStreamFrames(ctx, req, func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error {
			emitted = true
			return emitPart(segIndex, hdr, payload, isFinal)
		})
		if err == nil {
			return nil
		}
		if emitted || ctx.Err() != nil || h.Local == nil || !shouldFallbackToLocal(err) || !canRunLocally(req) {
			return err
		}
	}
	if h.Local == nil {
		return ErrNoMatchingWorker
	}
	localBatch := 0
	if br, ok := h.Local.(BatchRunner); ok {
		localBatch = br.BatchSize()
	}
	setActiveBatchSize(ctx, localBatch)
	localReq := req
	localReq.SourceRangeURL = ""
	if localInputAvailable(localReq) {
		localReq.DemuxWindowReader = nil
	}
	if mfLocal, ok := h.Local.(MediaFrameBackendRunner); ok {
		return mfLocal.RunStreamFrames(ctx, localReq, emitPart)
	}
	return h.Local.RunStreamProgressive(ctx, localReq, func(segIndex int, chunk []byte, isFinal bool) error {
		return emitPart(segIndex, mediaframe.Header{}, chunk, isFinal)
	})
}

func shouldFallbackToLocal(err error) bool {
	return errors.Is(err, ErrNoMatchingWorker) ||
		errors.Is(err, ErrPoolBusy) ||
		isRemoteUnreachableError(err)
}

func canRunLocally(req SegmentRequest) bool {
	return localInputAvailable(req) || req.DemuxWindowReader != nil
}

func localInputAvailable(req SegmentRequest) bool {
	if req.OpenLocalFile != nil {
		return true
	}
	var in string
	switch req.Mode {
	case ModeWindowCMAF:
		if req.WindowSpec != nil {
			in = strings.TrimSpace(req.WindowSpec.Input)
		}
	case ModeAudioCMAF:
		if req.AudioSpec != nil {
			in = strings.TrimSpace(req.AudioSpec.Input)
		}
	}
	if in == "" || in == "pipe:0" {
		return false
	}
	return !strings.HasPrefix(in, "http://") && !strings.HasPrefix(in, "https://")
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
