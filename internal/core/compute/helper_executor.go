package compute

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

// ErrHelperDeclined indicates the resident Rust helper pool declined a job
// during capability pre-check or execution (gpupool.ErrFallbackRequired) before
// emitting any output, allowing callers with a test fallback executor to take over.
var ErrHelperDeclined = errors.New("compute: resident Rust helper pool declined job")

// WriteEphemeralBurnSubtitle materializes inline burn-in text subtitle bytes
// into a temporary file on local tmpfs for Rust libass consumption. Callers
// must remove the returned path once the job finishes.
func WriteEphemeralBurnSubtitle(data []byte, ext string) (string, error) {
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

// BuildWindowJobHelperPayload translates a wire WindowJobHeader into the
// canonical helperwire.JobStartPayload shared by local goby nodes and stateless
// remote goby-worker nodes.
func BuildWindowJobHelperPayload(
	job workerwire.WindowJobHeader,
	hw ffmpeg.HardwareMatrix,
) (payload helperwire.JobStartPayload, chunked bool, err error) {
	inputURL := ""
	if job.InputMode == InputModeRangeURL {
		inputURL = job.SourceRangeURL
	}
	gridMS := defaultHelperGridMS
	if job.Mode == ModeWindowCMAF && job.WindowSpec != nil && job.WindowSpec.GridDurationMS > 0 {
		gridMS = job.WindowSpec.GridDurationMS
	} else if job.Mode == ModeAudioCMAF && job.AudioSpec != nil && job.AudioSpec.SegmentDurationMS > 0 {
		gridMS = job.AudioSpec.SegmentDurationMS
	}

	var startMS int64
	if job.Mode == ModeAudioCMAF && job.AudioSpec != nil && job.AudioSpec.StartMS == 0 && len(job.SegmentSchedule) > 0 && job.SegmentSchedule[0].StartMS > 0 {
		startMS = job.SegmentSchedule[0].StartMS
	}
	var audioSchedule []cmaf.SegmentSpec
	if job.Mode == ModeAudioCMAF && len(job.SegmentSchedule) > 0 {
		audioSchedule = make([]cmaf.SegmentSpec, len(job.SegmentSchedule))
		for i, sw := range job.SegmentSchedule {
			audioSchedule[i] = cmaf.SegmentSpec{StartMS: sw.StartMS, EndMS: sw.EndMS}
		}
	}

	payload, _, chunked, err = BuildHelperPayload(HelperPayloadInput{
		JobID:            job.JobID,
		StreamKey:        job.StreamKey,
		Mode:             job.Mode,
		InputMode:        job.InputMode,
		InputURL:         inputURL,
		DemuxInputFormat: job.DemuxInputFormat,
		StartMS:          startMS,
		StartSegment:     job.StartSegment,
		GridDurationMS:   gridMS,
		UseAudioSchedule: len(audioSchedule) > 0,
		AudioSchedule:    audioSchedule,
		WindowSpec:       job.WindowSpec,
		AudioSpec:        job.AudioSpec,
	}, hw)
	return payload, chunked, err
}

// HelperSupportsWindowJob reports whether a resident Rust helper pool can
// execute job under hw using the exact same gpupool.HelperSupportsJob contract
// across both local goby nodes and remote goby-worker nodes.
func HelperSupportsWindowJob(
	job workerwire.WindowJobHeader,
	hw ffmpeg.HardwareMatrix,
	ready *helperwire.ReadyPayload,
) bool {
	payload, _, err := BuildWindowJobHelperPayload(job, hw)
	if err != nil {
		return false
	}
	return gpupool.HelperSupportsJob(payload, hw, ready)
}

// HelperExecRequest holds the normalized parameters for executing a single
// CMAF transcode job through HelperExecutor.
type HelperExecRequest struct {
	Payload       helperwire.JobStartPayload
	EffectiveHW   ffmpeg.HardwareMatrix
	AssetID       int64
	MediaRevision int32
	ConsumeOpts   MediaFrameConsumeOptions
	CanRetryInput bool
	HasFallback   bool
	NextJobID     func() string
	OpenInput     func(ctx context.Context, attempt int, payload *helperwire.JobStartPayload) (io.Reader, func(), error)
	Emit          func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error
}

// PoisonAssetTracker tracks recent helper crashes per (AssetID, MediaRevision)
// with bounded LRU eviction and TTL expiry to block poison assets after
// repeated helper crashes.
type PoisonAssetTracker struct {
	mu     sync.Mutex
	poison map[poisonAssetKey]poisonAssetEntry
}

// IsPoisoned reports whether (assetID, mediaRev) has reached the 2-strike
// helper-crash limit within ttl.
func (t *PoisonAssetTracker) IsPoisoned(assetID int64, mediaRev int32, now time.Time, ttl time.Duration) bool {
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

// RecordCrash records a crash strike for (assetID, mediaRev) and returns the
// updated strike count within ttl.
func (t *PoisonAssetTracker) RecordCrash(assetID int64, mediaRev int32, now time.Time, ttl time.Duration) int {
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

// Clear removes crash strikes for (assetID, mediaRev) after a clean completion.
func (t *PoisonAssetTracker) Clear(assetID int64, mediaRev int32) {
	if t == nil || assetID <= 0 {
		return
	}
	t.mu.Lock()
	if t.poison != nil {
		delete(t.poison, poisonAssetKey{assetID: assetID, mediaRev: mediaRev})
	}
	t.mu.Unlock()
}

// HelperExecutor is the single canonical resident Rust helper execution core
// shared by local HelperPoolRunner (cmd/goby) and remote WarmPoolExecutor
// (cmd/goby-worker). It unifies GPU/CPU AudioPool routing, capability pre-checks,
// single transparent crash retries before first emission, and 2-strike
// poison-asset circuit breaking.
type HelperExecutor struct {
	Pool      *gpupool.Pool
	AudioPool *gpupool.Pool
	Hardware  ffmpeg.HardwareMatrix
	PoisonTTL time.Duration
	Now       func() time.Time
	// Poison optionally shares a caller-owned PoisonAssetTracker across
	// ephemeral HelperExecutor values; when nil, the embedded tracker is used.
	Poison *PoisonAssetTracker

	localPoison PoisonAssetTracker
}

func (e *HelperExecutor) poisonTracker() *PoisonAssetTracker {
	if e == nil {
		return nil
	}
	if e.Poison != nil {
		return e.Poison
	}
	return &e.localPoison
}

// PoolForMode returns the latency- and hardware-isolated helper pool for mode:
// CPU-only ModeAudioCMAF jobs route to AudioPool when enabled so they never
// occupy GPU encode slots or VRAM contexts; all other modes route to Pool.
func (e *HelperExecutor) PoolForMode(mode string) *gpupool.Pool {
	if e == nil {
		return nil
	}
	if mode == ModeAudioCMAF && e.AudioPool != nil && e.AudioPool.Enabled() {
		return e.AudioPool
	}
	return e.Pool
}

// HasDedicatedAudioPool reports whether a separate enabled CPU AudioPool is
// attached for ModeAudioCMAF jobs.
func (e *HelperExecutor) HasDedicatedAudioPool() bool {
	return e != nil && e.AudioPool != nil && e.AudioPool.Enabled() && e.AudioPool != e.Pool
}

func (e *HelperExecutor) poisonNow() time.Time {
	if e != nil && e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *HelperExecutor) poisonTTL() time.Duration {
	if e != nil && e.PoisonTTL > 0 {
		return e.PoisonTTL
	}
	return defaultPoisonAssetTTL
}

// IsPoisonedAsset reports whether (assetID, mediaRev) has tripped the 2-strike
// helper-crash circuit breaker within the active TTL window.
func (e *HelperExecutor) IsPoisonedAsset(assetID int64, mediaRev int32) bool {
	if e == nil {
		return false
	}
	return e.poisonTracker().IsPoisoned(assetID, mediaRev, e.poisonNow(), e.poisonTTL())
}

// RecordAssetCrash records a helper crash strike for (assetID, mediaRev) and
// returns the updated strike count within the active TTL window.
func (e *HelperExecutor) RecordAssetCrash(assetID int64, mediaRev int32) int {
	if e == nil {
		return 1
	}
	return e.poisonTracker().RecordCrash(assetID, mediaRev, e.poisonNow(), e.poisonTTL())
}

// ClearAssetStrikes clears poison-asset strikes for (assetID, mediaRev) after
// a successful job completion.
func (e *HelperExecutor) ClearAssetStrikes(assetID int64, mediaRev int32) {
	if e == nil {
		return
	}
	e.poisonTracker().Clear(assetID, mediaRev)
}

// Execute runs a single CMAF transcode job on the mode-appropriate resident
// helper pool with capability pre-checking, single transparent retry on
// pre-emission helper crash (when req.CanRetryInput is true), and 2-strike
// poison-asset circuit breaking.
func (e *HelperExecutor) Execute(ctx context.Context, req HelperExecRequest) error {
	targetPool := e.PoolForMode(req.Payload.Mode)
	if targetPool == nil || !targetPool.Enabled() {
		return ErrHelperDeclined
	}
	if e.IsPoisonedAsset(req.AssetID, req.MediaRevision) {
		return fmt.Errorf("%w: asset %d rev %d blocked by poison-asset circuit breaker after repeated helper crashes",
			ErrUnsupportedInput, req.AssetID, req.MediaRevision)
	}

	effectiveHW := req.EffectiveHW
	if effectiveHW.Backend == "" {
		effectiveHW = e.Hardware
	}
	if !gpupool.HelperSupportsJob(req.Payload, effectiveHW, nil) {
		targetPool.RecordFallback()
		if req.HasFallback {
			return ErrHelperDeclined
		}
		return fmt.Errorf("%w: goby-gpu-helper does not support requested transcode pipeline", ErrUnsupportedInput)
	}

	maxAttempts := 1
	if req.CanRetryInput {
		maxAttempts = 2
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		payload := req.Payload
		if attempt > 0 && req.NextJobID != nil {
			payload.JobID = req.NextJobID()
		}

		var (
			inputReader io.Reader
			cleanupIn   func()
		)
		if req.OpenInput != nil {
			r, cleanup, err := req.OpenInput(ctx, attempt, &payload)
			if err != nil {
				return err
			}
			inputReader = r
			cleanupIn = cleanup
		}

		emittedAny := false
		runErr := targetPool.RunJob(ctx, payload, inputReader, func(outR io.Reader) (bool, error) {
			return ConsumeMediaFrameStreamParts(outR, req.ConsumeOpts, func(segIndex int, hdr mediaframe.Header, data []byte, isFinal bool) error {
				emittedAny = true
				return req.Emit(segIndex, hdr, data, isFinal)
			})
		})
		if cleanupIn != nil {
			cleanupIn()
		}

		if runErr == nil {
			e.ClearAssetStrikes(req.AssetID, req.MediaRevision)
			return nil
		}
		if errors.Is(runErr, gpupool.ErrFallbackRequired) {
			if !req.HasFallback && strings.Contains(runErr.Error(), "no idle warm helper") {
				return fmt.Errorf("%w: %v", ErrPoolBusy, runErr)
			}
			if req.HasFallback && !emittedAny {
				return fmt.Errorf("%w: %w", ErrHelperDeclined, runErr)
			}
			return runErr
		}
		if ctx.Err() == nil && isHelperCrashError(runErr) {
			strikes := e.RecordAssetCrash(req.AssetID, req.MediaRevision)
			if !emittedAny && attempt+1 < maxAttempts && strikes < poisonAssetStrikeLimit {
				continue
			}
		}
		return runErr
	}
	return errors.New("compute: helper retry loop exhausted")
}
