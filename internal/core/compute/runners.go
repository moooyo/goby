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
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf/stream"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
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
)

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

// HelperPoolRunner executes local CMAF transcode jobs exclusively through a
// resident Rust goby-gpu-helper Pool (gpupool.Pool), zero CLI ffmpeg forks.
type HelperPoolRunner struct {
	Pool         *gpupool.Pool
	Hardware     ffmpeg.HardwareMatrix
	SplitterOpts stream.StreamSplitOptions
	jobSeq       atomic.Uint64
}

var (
	_ ProgressiveBackendRunner = (*HelperPoolRunner)(nil)
	_ ProgressiveBackendRunner = (*RemoteWorkerRunner)(nil)
	_ ProgressiveBackendRunner = (*HybridRunner)(nil)
	_ BatchRunner              = (*RemoteWorkerRunner)(nil)
)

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

// RunStreamProgressive executes one continuous local Rust helper transcode stream,
// emitting init.mp4 (index -1) followed by progressive moof+mdat chunks grouped
// onto deterministic GridDurationMS segment boundaries.
func (r *HelperPoolRunner) RunStreamProgressive(ctx context.Context, rawReq SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error {
	if r == nil || r.Pool == nil || !r.Pool.Enabled() {
		return errors.New("compute: resident Rust media engine pool is not configured")
	}
	req, err := rawReq.normalized()
	if err != nil {
		return err
	}

	startSeg := req.SegmentIndex
	if startSeg < 0 {
		startSeg = 0
	}
	gridMS := req.GridDurationMS
	if gridMS <= 0 {
		gridMS = 4000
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

	payload := helperwire.JobStartPayload{
		JobID:                   fmt.Sprintf("helper-s%d-a%d-g%d-%d", req.SessionID, req.AssetID, startSeg, r.jobSeq.Add(1)),
		StreamKey:               StreamKeyForRequest(req),
		Mode:                    req.Mode,
		VideoStreamIndex:        -1,
		AudioStreamIndex:        -1,
		VAAPIVulkanReverseHWMap: r.Hardware.Filters.VAAPIVulkanReverseHWMap,
	}
	var (
		durMS   int64
		chunked bool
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
		if s.GridDurationMS <= 0 {
			s.GridDurationMS = gridMS
		}
		gridMS = s.GridDurationMS
		if s.StartMS == 0 && startMS > 0 {
			s.StartMS = startMS
		} else if s.StartMS > 0 {
			startMS = s.StartMS
		}
		if chunkMS := ffmpeg.EffectiveChunkDurationMS(s.GridDurationMS, s.ChunkDurationMS); chunkMS > 0 && chunkMS < s.GridDurationMS {
			chunked = true
		}
		hw := r.Hardware
		if s.Hardware.Backend != "" {
			hw = s.Hardware
		}
		sel := hw.SelectBackend(ffmpeg.BackendRequest{
			SourceCodec:      s.SourceCodec,
			SourceBitDepth:   s.SourceBitDepth,
			SourceChroma:     s.SourceChroma,
			SourceHDR:        s.SourceHDR,
			SourceInterlaced: s.SourceInterlaced,
			PreserveHDR:      s.PreserveHDR,
			TargetCodec:      s.VideoCodec,
			TargetBitDepth:   s.TargetBitDepth,
			BurnSubtitle:     s.BurnSubtitlePath != "" || strings.TrimSpace(s.BurnSubtitleCodec) != "",
		})
		payload.InputMode = "local_file"
		payload.InputURL = s.Input
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.Input)), "http://") ||
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.Input)), "https://") {
			payload.InputMode = InputModeRangeURL
		}
		payload.InputFormat = s.InputFormat
		payload.StartMS = s.StartMS
		payload.PreRollMS = s.PreRollMS
		payload.DurationMS = s.DurationMS
		payload.GridDurationMS = s.GridDurationMS
		payload.ChunkDurationMS = s.ChunkDurationMS
		payload.VideoStreamIndex = s.VideoStreamIndex
		payload.AudioStreamIndex = s.AudioStreamIndex
		payload.VideoCodec = s.VideoCodec
		payload.AudioCodec = s.AudioCodec
		payload.TargetWidth = s.TargetWidth
		payload.TargetHeight = s.TargetHeight
		payload.VideoBitrateBPS = s.VideoBitrateBPS
		payload.TargetBitDepth = s.TargetBitDepth
		payload.AudioChannels = s.AudioChannels
		payload.AudioBitrateBPS = s.AudioBitrateBPS
		payload.AudioSampleRate = s.AudioSampleRate
		payload.SourceCodec = s.SourceCodec
		payload.SourceBitDepth = s.SourceBitDepth
		payload.SourceHDR = s.SourceHDR
		payload.SourceInterlaced = s.SourceInterlaced
		payload.PreserveHDR = s.PreserveHDR
		payload.DecodeBackend = sel.Decode
		payload.FilterBackend = sel.Filter
		payload.EncodeBackend = sel.Encode
		payload.Threads = s.Threads
		payload.BurnSubtitlePath = s.BurnSubtitlePath
		payload.BurnSubtitleCodec = s.BurnSubtitleCodec
		if s.BurnSubtitleStreamIndex >= 0 {
			idx := s.BurnSubtitleStreamIndex
			payload.BurnSubtitleStreamIndex = &idx
		}
		durMS = s.DurationMS

	case ModeAudioCMAF:
		if req.AudioSpec == nil {
			return fmt.Errorf("%w: audio_spec is required for %s", ErrUnsupportedInput, ModeAudioCMAF)
		}
		s := *req.AudioSpec
		if s.SegmentDurationMS <= 0 {
			s.SegmentDurationMS = gridMS
		}
		if useAudioSchedule {
			s.StartMS = startMS
		} else if s.StartMS == 0 && startMS > 0 {
			s.StartMS = startMS
		} else if s.StartMS > 0 {
			startMS = s.StartMS
		}
		payload.InputMode = "local_file"
		payload.InputURL = s.Input
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.Input)), "http://") ||
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.Input)), "https://") {
			payload.InputMode = InputModeRangeURL
		}
		payload.InputFormat = s.InputFormat
		payload.StartMS = s.StartMS
		payload.PreRollMS = s.PreRollMS
		payload.DurationMS = s.DurationMS
		payload.GridDurationMS = s.SegmentDurationMS
		payload.AudioStreamIndex = s.AudioStreamIndex
		payload.AudioCodec = s.AudioCodec
		payload.AudioChannels = s.Channels
		payload.AudioBitrateBPS = s.BitrateBPS
		payload.AudioSampleRate = s.SampleRate
		durMS = s.DurationMS

	default:
		return fmt.Errorf("%w: unsupported mode %q", ErrUnsupportedInput, req.Mode)
	}

	var demuxRC io.ReadCloser
	if req.DemuxWindowReader != nil {
		rc, preRollMS, derr := req.DemuxWindowReader(ctx, payload.StartMS, durMS)
		if derr != nil {
			return fmt.Errorf("compute: open demux window stream: %w", derr)
		}
		demuxRC = rc
		defer demuxRC.Close()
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
	}

	splitOpts := r.SplitterOpts
	if splitOpts.AnchorStartMS <= 0 && startMS > 0 {
		splitOpts.AnchorStartMS = startMS
	}
	if splitOpts.StartSequence == 0 {
		splitOpts.StartSequence = uint32(startSeg + 1)
	}

	return r.Pool.RunJob(ctx, payload, demuxRC, func(outR io.Reader) (bool, error) {
		if useAudioSchedule {
			aligner := stream.NewAudioScheduleAligner(outR, req.SegmentSchedule[startSeg:], uint32(startSeg+1), splitOpts)
			initSeg, ierr := aligner.ReadInit()
			if ierr != nil {
				if errors.Is(ierr, io.EOF) {
					return false, nil
				}
				return false, ierr
			}
			if err := emitChunk(-1, initSeg, true); err != nil {
				return false, err
			}
			segIdx := startSeg
			for {
				frag, ferr := aligner.NextAlignedFragment()
				if errors.Is(ferr, io.EOF) {
					return false, nil
				}
				if ferr != nil {
					return false, ferr
				}
				if err := emitChunk(segIdx, frag.Bytes, true); err != nil {
					return false, err
				}
				segIdx++
			}
		}
		splitter := stream.NewStreamSplitter(outR, splitOpts)
		initSeg, ierr := splitter.ReadInit()
		if ierr != nil {
			if errors.Is(ierr, io.EOF) {
				return false, nil
			}
			return false, ierr
		}
		if err := emitChunk(-1, initSeg, true); err != nil {
			return false, err
		}
		chunker := stream.NewSegmentChunker(splitter, startSeg, gridMS, chunked)
		for {
			ch, ferr := chunker.NextChunk()
			if errors.Is(ferr, io.EOF) {
				return false, nil
			}
			if ferr != nil {
				return false, ferr
			}
			if err := emitChunk(ch.Index, ch.Data, ch.IsFinal); err != nil {
				return false, err
			}
		}
	})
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

// RunStreamProgressive selects ranked matching remote workers, streams either a
// Demux-at-Edge chunk (demux_stream) or a scoped fallback Range URL (range_url)
// to POST <advertise_url>/worker/v1/transcode/window where the worker itself
// enforces encode-slot admission with zero database writes, forwards each
// progressive SegmentFrame chunk immediately, and seamlessly fails over across
// candidates on HTTP 503/5xx or transport errors before any frame is emitted.
func (r *RemoteWorkerRunner) RunStreamProgressive(ctx context.Context, rawReq SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error {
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
			ctx, req, worker, startSeg, startMS, useAudioSchedule, windowSegs, windowMS, emitChunk,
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
	emitChunk func(segIndex int, chunk []byte, isFinal bool) error,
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
		r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
		msg := strings.TrimSpace(string(snippet))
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
			r.Registry.MarkWorkerUnhealthy(worker.WorkerID, r.unhealthyBackoff())
			streamErr := fmt.Errorf("compute: remote worker %q stream error: %s", worker.WorkerID, msg)
			if !emittedAny {
				return false, true, remoteUnreachableError{err: streamErr}
			}
			return true, false, streamErr
		}
		emittedAny = true
		if emitErr := emitChunk(int(frame.Index), frame.Data, frame.IsFinal()); emitErr != nil {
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
	localOnlySub := req.Mode == ModeWindowCMAF && req.WindowSpec != nil &&
		req.WindowSpec.BurnSubtitlePath != "" && len(req.WindowSpec.BurnSubtitleData) == 0
	if !localOnlySub && h.Remote != nil && h.Remote.Registry != nil && h.Remote.Auth != nil &&
		(strings.TrimSpace(req.SourceRangeURL) != "" || req.DemuxWindowReader != nil) {
		emitted := false
		err := h.Remote.RunStreamProgressive(ctx, req, func(segIndex int, chunk []byte, isFinal bool) error {
			emitted = true
			return emitChunk(segIndex, chunk, isFinal)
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
	return h.Local.RunStreamProgressive(ctx, localReq, emitChunk)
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

type boundedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func newBoundedBuffer(maxBytes int) *boundedBuffer {
	return &boundedBuffer{max: maxBytes}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
