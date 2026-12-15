package compute

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/platform/segcache"
)

var schedulerNodeSeq atomic.Uint64

const (
	// ModeAudioCMAF executes Tier 2 Demuxed Hybrid audio-only CMAF transcoding.
	ModeAudioCMAF = "audio_cmaf"
	// ModeWindowCMAF executes Tier 3 Windowed Deterministic-Grid CMAF transcoding.
	ModeWindowCMAF = "window_cmaf"

	defaultGridDurationMS         int64 = 4000
	defaultMaxPoolSlots                 = 8
	defaultQueueTimeout                 = 8 * time.Second
	defaultSeekBurstWindow              = 300 * time.Millisecond
	defaultLookaheadSegments            = 6 // 24s lookahead on a 4s deterministic grid
	defaultMaxForwardSkipSegments       = 1 // preempt forward jumps skipping >=2 un-encoded segments (>=8s) instead of waiting linearly
	defaultIdleTimeout                  = 30 * time.Second
	maxSessionBatchTrackers             = 4096
	maxPeerSeenEntries                  = 8192
	maxIntentStateEntries               = 8192
)

type poolBusyError string

func (e poolBusyError) Error() string          { return string(e) }
func (e poolBusyError) PoolExhausted() bool    { return true }
func (e poolBusyError) RetryAfterSeconds() int { return 2 }

type preemptedError string

func (e preemptedError) Error() string          { return string(e) }
func (e preemptedError) RequestPreempted() bool { return true }

type streamIdleError string

func (e streamIdleError) Error() string    { return string(e) }
func (e streamIdleError) StreamIdle() bool { return true }

var (
	// ErrPoolBusy maps to HTTP 503 + Retry-After when distinct concurrent
	// sessions exceed the physical hardware transcode pool capacity.
	ErrPoolBusy error = poolBusyError("compute: hardware transcode pool busy")
	// ErrUnsupportedInput indicates an unsupported mode or missing transcode specification.
	ErrUnsupportedInput = errors.New("compute: unsupported input")
	// ErrPreempted indicates a pending seek request was superseded by a newer seek
	// for the same playback session.
	ErrPreempted error = preemptedError("compute: request preempted by newer seek")
	// ErrSchedulerClosed is returned when the scheduler has been shut down.
	ErrSchedulerClosed = errors.New("compute: scheduler closed")
	// ErrStreamIdle indicates a paused stream timed out without playback cursor progress.
	ErrStreamIdle error = streamIdleError("compute: active stream idle timeout")
	// errPeerPreempted signals that a cross-user coalesced peer stream was
	// preempted by its owner's seek after emitting partial chunks. It wraps
	// io.ErrUnexpectedEOF (NOT ErrPreempted) so innocent bystander sessions are
	// never misclassified as self-preempted and buffered FetchSegment callers
	// can cleanly discard partial bytes and retry.
	errPeerPreempted = fmt.Errorf("compute: coalesced peer stream preempted: %w", io.ErrUnexpectedEOF)
)

// SegmentRequest describes a deterministic CMAF init (-1) or media (>=0) segment request.
type SegmentRequest struct {
	SeekByTime      bool // time-addressed foreground demand; does not change cache keys
	SessionID       int64
	IntentRevision  int64 // monotonic per playback instance; 0 for unversioned callers
	AssetID         int64
	MediaRevision   int32
	ProfileHash     string
	Track           string // "video", "audio-1", "muxed"
	SegmentIndex    int    // -1 for init.mp4, >=0 for segN.m4s
	GridDurationMS  int64  // defaults to 4000
	TotalDurationMS int64

	Mode       string // "audio_cmaf" | "window_cmaf"
	WindowSpec *ffmpeg.WindowTranscodeSpec
	AudioSpec  *ffmpeg.AudioTranscodeSpec

	// DemuxWindowReader optionally supplies a Demux-at-Edge container chunk stream
	// for mainstream (~95%) indexable containers (MP4/MKV), returning the reader
	// and exact keyframe preRollMS before startMS. When nil, the local worker
	// falls back to direct POSIX fd / URL reads.
	DemuxWindowReader func(ctx context.Context, startMS int64, windowMS int64) (rc io.ReadCloser, preRollMS int64, err error)

	// DemuxInputFormat optionally specifies the FFmpeg input format (e.g. "mp4")
	// used strictly when DemuxWindowReader streams into pipe:0.
	DemuxInputFormat string

	// DemuxRemapped reports whether DemuxWindowReader emits a single- or dual-track
	// remuxed fMP4 stream where video is track 0 and audio is track 1 (or track 0
	// in ModeAudioCMAF), so stream indices are remapped only when using pipe:0.
	DemuxRemapped bool

	// OpenLocalFile optionally opens a read-only *os.File confined inside the
	// storage backend's os.Root so local HelperPoolRunner passes it directly via
	// SCM_RIGHTS (InputMode: "fd") with zero symlink TOCTOU window.
	OpenLocalFile func(ctx context.Context) (*os.File, error)

	// SegmentSchedule optionally provides exact natural-GOP [StartMS, EndMS)
	// boundaries per segment index. When non-empty in ModeAudioCMAF, runners
	// anchor to SegmentSchedule[startSeg].StartMS and align audio fragments to
	// exact Tier 1 video segment boundaries.
	SegmentSchedule []cmaf.SegmentSpec

	// MaxBatchSegments optionally clamps how many consecutive media segments a
	// dispatched batch/stream should emit starting at SegmentIndex (used by
	// Scheduler to stop right before segments already warm in segcache or
	// in-flight on a peer session). Zero uses the runner's default window.
	MaxBatchSegments int
}

func (r SegmentRequest) Timeline() segcache.Timeline {
	grid := r.GridDurationMS
	if grid <= 0 {
		grid = defaultGridDurationMS
	}
	return segcache.Timeline{GridMS: grid, Natural: len(r.SegmentSchedule) > 0}
}

// CacheKey builds the canonical shared segcache.SegmentKey for segIndex.
func (r SegmentRequest) CacheKey(segIndex int) segcache.SegmentKey {
	track := r.Track
	if track == "" {
		track = "muxed"
	}
	return segcache.SegmentKey{
		Timeline:      r.Timeline(),
		AssetID:       r.AssetID,
		MediaRevision: r.MediaRevision,
		ProfileHash:   r.ProfileHash,
		Track:         track,
		Index:         segIndex,
	}
}

func (r SegmentRequest) normalized() (SegmentRequest, error) {
	if r.AssetID <= 0 {
		return r, fmt.Errorf("%w: asset_id must be positive", ErrUnsupportedInput)
	}
	if r.IntentRevision < 0 {
		return r, fmt.Errorf("%w: intent_revision %d out of range", ErrUnsupportedInput, r.IntentRevision)
	}
	if r.ProfileHash == "" {
		return r, fmt.Errorf("%w: profile_hash is required", ErrUnsupportedInput)
	}
	if r.SegmentIndex < -1 {
		return r, fmt.Errorf("%w: segment_index %d out of range", ErrUnsupportedInput, r.SegmentIndex)
	}
	if r.Mode != ModeAudioCMAF && r.Mode != ModeWindowCMAF {
		return r, fmt.Errorf("%w: unsupported mode %q", ErrUnsupportedInput, r.Mode)
	}
	if r.Track == "" {
		r.Track = "muxed"
	}
	if r.GridDurationMS <= 0 {
		r.GridDurationMS = defaultGridDurationMS
	}
	if r.SegmentIndex < 0 {
		r.SeekByTime = false
	}
	return r, nil
}

// SegmentChunkSink receives progressive CMAF chunk bytes as they arrive during
// an in-flight transcode segment, or the complete cached segment on a warm hit.
type SegmentChunkSink func(chunk []byte) error

// SegmentPartSink receives progressive CMAF parts paired with verbatim
// mediaframe.v1 Header metadata (when produced by Rust goby-gpu-helper or
// served from warm segcache; hdr.Type == 0 when absent).
type SegmentPartSink func(hdr mediaframe.Header, payload []byte) error

// SegmentHandlePartSink receives progressive CMAF parts paired with verbatim
// mediaframe.v1 Header metadata and a borrowed zero-copy *segcache.SegmentHandle
// (enabling kernel sendfile(2) via WriteTo). Callers must not retain or close
// part after the callback returns.
type SegmentHandlePartSink func(hdr mediaframe.Header, part *segcache.SegmentHandle) error

// StreamPart carries one emitted CMAF init or media part backed either by an
// inline byte slice (Data != nil) or a zero-copy byte range inside a shared
// segcache.ArenaFile (Arena != nil, [Offset, Offset+Length)).
type StreamPart struct {
	Header mediaframe.Header
	Data   []byte
	Arena  *segcache.ArenaFile
	Offset int64
	Length int64
}

// Len returns the exact byte length of the part payload.
func (p StreamPart) Len() int64 {
	if p.Arena != nil {
		return p.Length
	}
	return int64(len(p.Data))
}

// Bytes materializes the part payload as a byte slice (zero-copy when inline).
func (p StreamPart) Bytes() ([]byte, error) {
	if p.Arena != nil {
		return p.Arena.ReadRange(p.Offset, p.Length)
	}
	return p.Data, nil
}

// BackendRunner executes a CMAF transcode stream (either via local resident
// Rust goby-gpu-helper or a remote goby-worker) and invokes emitPart for each
// init (-1) and media (>=0) part with verbatim mediaframe.v1 Header metadata.
// Blocking inside emitPart applies stdout/TCP backpressure when lookahead
// reaches the configured watermark.
type BackendRunner interface {
	RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error
}

// ArenaBackendRunner is optionally implemented by BackendRunner implementations
// (such as HelperPoolRunner) capable of emitting zero-copy Arena-backed parts
// directly from the resident Rust worker's shared memfd/tmpfs Arena FD.
type ArenaBackendRunner interface {
	RunStreamArenaFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, part StreamPart, isFinal bool) error) error
}

// BatchRunner is optionally implemented by BackendRunner implementations (such
// as RemoteWorkerRunner) that produce bounded short batches at full speed and
// immediately release GPU slots upon batch completion instead of holding slots
// across client pauses.
type BatchRunner interface {
	BatchSize() int
}

// SchedulerConfig configures capacity governance, burst-seek batch clamping,
// lookahead backpressure, short-batch prefetching, and immediate same-session
// seek preemption for Scheduler.
type SchedulerConfig struct {
	MaxPoolSlots           int           // defaults to 8
	QueueTimeout           time.Duration // defaults to 8s
	SeekBurstWindow        time.Duration // rapid back-to-back seek window for single-segment batch clamping (defaults to 300ms; negative disables burst clamping)
	LookaheadSegments      int           // defaults to 6 (24s on 4s grid)
	MaxForwardSkipSegments int           // max un-encoded segments to wait through ahead of encode frontier before preempting (defaults to 1)
	BatchSegments          int           // optional short-batch length override (inferred from BatchRunner when 0)
	IdleTimeout            time.Duration // defaults to 30s; negative disables idle expiry
	NodeID                 string        // local node identifier for diagnostics
}

// laneIntentState tracks playback intent ordering and rapid seek-burst history
// per (sessionID, lane) independently of sessionState lifetime so removing an
// idle or short-batch sessionState entry never resets intent monotonicity or
// burst clamping state.
type laneIntentState struct {
	lastJumpAt       time.Time // cold, time-addressed starts only; bounded by intent history
	lastJumpIndex    int
	hasStreamHistory bool      // true once this lane has started at least one media segment
	lastStartSeg     int       // starting segment of the most recent cold/seek stream
	lastNextSeq      int       // expected next sequential segment after the most recent stream/batch
	lastSeekAt       time.Time // rapid back-to-back seek burst detection across stream restarts
	intentRev        int64
	stoppedRev       int64
	history          *list.Element
}

// Allow enough time to finish a software segment between jumps. Unlike
// SeekBurstWindow (rapid back-to-back scrub burst clamping), this longer window
// bounds speculative work across slower SeekByTime jumps.
func (st *laneIntentState) noteJump(now time.Time, index int) bool {
	const window = 4 * time.Second
	repeated := !st.lastJumpAt.IsZero() && now.Sub(st.lastJumpAt) < window && st.lastJumpIndex != index
	st.lastJumpAt, st.lastJumpIndex = now, index
	return repeated
}

// SchedulerStats captures point-in-time scheduler utilization and event counters.
type SchedulerStats struct {
	ActiveSessions      int
	ActiveStreams       int
	UsedSlots           int
	MaxSlots            int
	BackgroundUsedSlots int
	ForegroundWaiters   int
	CacheHits           int64
	CoalescedWaits      int64
	Preemptions         int64
	PoolBusyRejects     int64
	OverlapSaves        int64
	SeekSlotYields      int64
	SeekLookaheadYields int64
	BackgroundYields    int64
	DeadlinePromotions  int64
}

// Scheduler coordinates windowed CMAF transcoding across sessions with:
//   - shared segcache.Store reuse and cross-user in-flight coalescing,
//   - continuous sequential streaming paused at the lookahead watermark via emit backpressure,
//   - short-batch worker production with 50%-watermark async prefetching,
//   - immediate same-session seek preemption, rapid-burst single-segment batch clamping, and zero-429 slot reuse,
//   - bounded cross-user hardware pool protection returning ErrPoolBusy on saturation.
type Scheduler struct {
	runner BackendRunner
	cache  segcache.Store
	cfg    SchedulerConfig
	nodeID string
	now    func() time.Time

	baseCtx    context.Context
	baseCancel context.CancelFunc

	prefetchSem chan struct{}
	audioSem    chan struct{}

	mu                       sync.RWMutex
	closed                   bool
	cacheNotify              chan struct{}
	usedSlots                int
	bgUsedSlots              int
	fgPendingStarts          int
	waitQueue                list.List
	waiterSeq                uint64
	lastAffinityKey          string
	consecutiveAffinity      int
	consecutiveSeqPromotions int
	sessions        map[sessionLaneKey]*sessionState
	byStream        map[streamIdentity]map[*activeStream]struct{}
	pendingByStream map[streamIdentity]map[*sessionState]struct{}
	starting        map[segcache.SegmentKey]chan struct{}
	sessionBatches  map[sessionStreamKey]*batchTracker
	batchLanes      map[sessionLaneKey]map[streamIdentity]struct{}
	intentStates    map[sessionLaneKey]laneIntentState
	intentHistory   list.List
	prefetchSeq     uint64

	wg sync.WaitGroup

	ephemeralSeq       atomic.Uint64
	activeStreamsCount atomic.Int64
	fgUsedSlots         atomic.Int64
	fgWaiters           atomic.Int64
	cacheHits           atomic.Int64
	coalescedWaits      atomic.Int64
	preemptions         atomic.Int64
	poolBusyRejects     atomic.Int64
	overlapSaves        atomic.Int64
	seekSlotYields      atomic.Int64
	seekLookaheadYields atomic.Int64
	bgYields            atomic.Int64
	deadlinePromotions  atomic.Int64
}

// NewScheduler creates a compute Scheduler backed by runner and cache.
func NewScheduler(runner BackendRunner, cache segcache.Store, cfg SchedulerConfig) (*Scheduler, error) {
	if runner == nil {
		return nil, errors.New("compute: runner is required")
	}
	if cache == nil {
		var err error
		cache, err = segcache.NewRingStore(256<<20, "")
		if err != nil {
			return nil, err
		}
	}
	if cfg.MaxPoolSlots <= 0 {
		cfg.MaxPoolSlots = defaultMaxPoolSlots
	}
	if cfg.QueueTimeout <= 0 {
		cfg.QueueTimeout = defaultQueueTimeout
	}
	if cfg.SeekBurstWindow == 0 {
		cfg.SeekBurstWindow = defaultSeekBurstWindow
	} else if cfg.SeekBurstWindow < 0 {
		cfg.SeekBurstWindow = 0
	}
	if cfg.LookaheadSegments <= 0 {
		cfg.LookaheadSegments = defaultLookaheadSegments
	}
	if cfg.MaxForwardSkipSegments <= 0 {
		cfg.MaxForwardSkipSegments = min(defaultMaxForwardSkipSegments, cfg.LookaheadSegments)
	} else if cfg.MaxForwardSkipSegments > cfg.LookaheadSegments {
		cfg.MaxForwardSkipSegments = cfg.LookaheadSegments
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	} else if cfg.IdleTimeout < 0 {
		cfg.IdleTimeout = 0
	}
	nodeID := strings.TrimSpace(cfg.NodeID)
	if nodeID == "" {
		nodeID = fmt.Sprintf("sched-%d", schedulerNodeSeq.Add(1))
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	prefetchCap := max(cfg.MaxPoolSlots, 4)
	var audioSem chan struct{}
	if ar, ok := runner.(interface{ DedicatedAudioSlots() int }); ok {
		if audioSlots := ar.DedicatedAudioSlots(); audioSlots > 0 {
			audioSem = make(chan struct{}, audioSlots)
		}
	}
	s := &Scheduler{
		runner:          runner,
		cache:           cache,
		cfg:             cfg,
		nodeID:          nodeID,
		now:             time.Now,
		baseCtx:         baseCtx,
		baseCancel:      baseCancel,
		prefetchSem:     make(chan struct{}, prefetchCap),
		audioSem:        audioSem,
		cacheNotify:     make(chan struct{}),
		sessions:        make(map[sessionLaneKey]*sessionState),
		byStream:        make(map[streamIdentity]map[*activeStream]struct{}),
		pendingByStream: make(map[streamIdentity]map[*sessionState]struct{}),
		starting:        make(map[segcache.SegmentKey]chan struct{}),
		sessionBatches:  make(map[sessionStreamKey]*batchTracker),
		batchLanes:      make(map[sessionLaneKey]map[streamIdentity]struct{}),
		intentStates:    make(map[sessionLaneKey]laneIntentState),
	}
	return s, nil
}

// FetchSegment returns the requested CMAF init (-1) or media (>=0) segment,
// serving from segcache when warm, coalescing onto matching in-flight streams,
// advancing sequential streams smoothly, or preempting same-session obsolete
// streams on seek while reusing the session's already-held pool slot.
func (s *Scheduler) FetchSegment(ctx context.Context, rawReq SegmentRequest) ([]byte, error) {
	const maxFetchRetries = 4
	var failover segmentFailover
	for attempt := 0; attempt < maxFetchRetries; attempt++ {
		var (
			chunks [][]byte
			total  int
		)
		_, _, err := s.streamSegment(ctx, rawReq, func(chunk []byte) error {
			if len(chunk) == 0 {
				return nil
			}
			cp := make([]byte, len(chunk))
			copy(cp, chunk)
			chunks = append(chunks, cp)
			total += len(cp)
			return nil
		}, nil, nil, &failover)
		if ctx.Err() == nil && attempt+1 < maxFetchRetries {
			if errors.Is(err, errPeerPreempted) {
				continue
			}
			// Only a private buffer can discard a partial segment. Zero-byte
			// failures already used this same budget inside streamSegment.
			if total > 0 && failover.take(err) {
				continue
			}
		}
		if err != nil {
			return nil, failover.cause(err)
		}
		if len(chunks) == 1 {
			return chunks[0], nil
		}
		out := make([]byte, 0, total)
		for _, c := range chunks {
			out = append(out, c...)
		}
		return out, nil
	}
	return nil, errPeerPreempted
}

// segmentFailover tracks per-request retry state.
type segmentFailover struct {
	first error
}

func (f *segmentFailover) take(error) bool { return false }

func (f *segmentFailover) cause(err error) error { return err }

// StreamSegment streams the requested CMAF init (-1) or media (>=0) segment to
// writeChunk as raw fMP4 bytes. Warm cache hits invoke writeChunk once with
// fromCache=true; cold and coalesced in-flight requests invoke writeChunk
// progressively as each sub-segment moof+mdat chunk arrives until the segment
// completes.
func (s *Scheduler) StreamSegment(
	ctx context.Context,
	rawReq SegmentRequest,
	writeChunk func(chunk []byte) error,
) (fromCache bool, totalBytes int, err error) {
	if writeChunk == nil {
		return false, 0, fmt.Errorf("%w: writeChunk callback is required", ErrUnsupportedInput)
	}
	return s.streamSegment(ctx, rawReq, writeChunk, nil, nil, &segmentFailover{})
}

// StreamSegmentFrames streams the requested CMAF init (-1) or media (>=0)
// segment to writePart while preserving verbatim mediaframe.v1 Header metadata
// from live Rust/worker streams and emitting cached segments with FlagCached.
func (s *Scheduler) StreamSegmentFrames(
	ctx context.Context,
	rawReq SegmentRequest,
	writePart SegmentPartSink,
) (fromCache bool, totalBytes int, err error) {
	if writePart == nil {
		return false, 0, fmt.Errorf("%w: writePart callback is required", ErrUnsupportedInput)
	}
	return s.streamSegment(ctx, rawReq, nil, writePart, nil, &segmentFailover{})
}

// StreamSegmentHandles streams the requested CMAF init (-1) or media (>=0)
// segment to writePart using zero-copy *segcache.SegmentHandles so both live
// progressive Arena parts and warm segcache hits (Arena or NVMe spill) transfer
// directly via kernel sendfile(2) without copying whole segments into Go heap.
func (s *Scheduler) StreamSegmentHandles(
	ctx context.Context,
	rawReq SegmentRequest,
	writePart SegmentHandlePartSink,
) (fromCache bool, totalBytes int, err error) {
	if writePart == nil {
		return false, 0, fmt.Errorf("%w: writePart callback is required", ErrUnsupportedInput)
	}
	return s.streamSegment(ctx, rawReq, nil, nil, writePart, &segmentFailover{})
}

// ObserveCachedSegment updates committed media-segment demand for a warm cache
// hit served outside Scheduler (for example, by an outer delivery fast path)
// without performing any cache, origin, or runner I/O.
//
// Semantics:
//   - Call only for committed media segment hits (SegmentIndex >= 0, non-HEAD,
//     non-init, non-speculative). Calls with SessionID <= 0, SegmentIndex < 0,
//     invalid AssetID/ProfileHash/Mode, or on a closed Scheduler are safe no-ops.
//   - Requires only lightweight identity/timeline fields (no WindowSpec,
//     AudioSpec, or DemuxWindowReader) and performs zero I/O (no segcache calls,
//     no origin opens, no prefetch launches).
//   - If the session owns a matching active stream on the same lane and
//     SegmentIndex falls within its sequential lookahead window, advances the
//     stream's playback cursor without retiring it.
//   - If SegmentIndex jumps outside that window (or switches stream identity on
//     that lane), detaches only this session's obsolete demand: cancels the
//     stream if no other subscribers remain (releasing its slot after teardown),
//     or keeps it alive to finish remaining subscribers' active segments while
//     trimming unneeded lookahead; cancels obsolete pending starts,
//     subscriptions, and lane prefetches; and emits a non-blocking cross-node
//     seek preemption hint when local obsolete demand was retired.
func (s *Scheduler) ObserveCachedSegment(rawReq SegmentRequest) {
	if rawReq.SessionID <= 0 || rawReq.SegmentIndex < 0 {
		return
	}
	req, err := rawReq.normalized()
	if err != nil {
		return
	}
	s.observeCachedDemand(req, streamIdentityFor(req))
}

func (s *Scheduler) lookupCachedForDelivery(ctx context.Context, key segcache.SegmentKey, preferHandle bool) (*segcache.SegmentHandle, []byte, bool) {
	local := segcache.LocalStore(s.cache)
	if preferHandle {
		if h, err := segcache.OpenSegment(ctx, local, key); err == nil {
			return h, nil, true
		}
		return nil, nil, false
	}
	if data, err := local.Get(ctx, key); err == nil {
		return nil, data, true
	}
	return nil, nil, false
}

func (s *Scheduler) streamSegment(
	ctx context.Context,
	rawReq SegmentRequest,
	writeChunk SegmentChunkSink,
	writePart SegmentPartSink,
	writeHandle SegmentHandlePartSink,
	failover *segmentFailover,
) (fromCache bool, totalBytes int, err error) {
	req, err := rawReq.normalized()
	if err != nil {
		return false, 0, err
	}
	key := req.CacheKey(req.SegmentIndex)
	sKey := streamIdentityFor(req)
	lane := sessionLaneForTrack(req.Track)
	preferHandle := writeHandle != nil

	// Reject strictly stale or already-stopped playback intents before mutating
	// any demand state or triggering prefetches.
	if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntent(req.SessionID, lane, req.IntentRevision) {
		return false, 0, ErrPreempted
	}

	// Fast path: warm segment hit in shared segcache (zero chunked overhead).
	if cachedHandle, cachedData, hit := s.lookupCachedForDelivery(ctx, key, preferHandle); hit {
		if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntent(req.SessionID, lane, req.IntentRevision) {
			_ = cachedHandle.Close()
			return false, 0, ErrPreempted
		}
		s.cacheHits.Add(1)
		s.observeCachedDemand(req, sKey)
		s.maybePrefetchNextBatch(req, sKey)
		wrote, werr := deliverCached(req.SegmentIndex, cachedHandle, cachedData, writeChunk, writePart, writeHandle)
		_ = cachedHandle.Close()
		if werr != nil {
			return true, wrote, werr
		}
		return true, wrote, nil
	}

	var (
		checkedEvictedStream *activeStream
		busyDeadline         time.Time
		busyBackoff          = 25 * time.Millisecond
	)
	waitForExit := func(st *activeStream, gen <-chan struct{}) error {
		select {
		case <-st.done:
			return nil
		case <-gen:
			return ErrPreempted
		case <-ctx.Done():
			return ctx.Err()
		case <-s.baseCtx.Done():
			return ErrSchedulerClosed
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, 0, err
		}
		if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntent(req.SessionID, lane, req.IntentRevision) {
			return false, 0, ErrPreempted
		}
		if cachedHandle, cachedData, hit := s.lookupCachedForDelivery(ctx, key, preferHandle); hit {
			if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntent(req.SessionID, lane, req.IntentRevision) {
				_ = cachedHandle.Close()
				return false, 0, ErrPreempted
			}
			s.cacheHits.Add(1)
			s.observeCachedDemand(req, sKey)
			s.maybePrefetchNextBatch(req, sKey)
			wrote, werr := deliverCached(req.SegmentIndex, cachedHandle, cachedData, writeChunk, writePart, writeHandle)
			_ = cachedHandle.Close()
			if werr != nil {
				return true, wrote, werr
			}
			return true, wrote, nil
		}

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return false, 0, ErrSchedulerClosed
		}
		if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision) {
			s.mu.Unlock()
			return false, 0, ErrPreempted
		}
		intentAdvanced := req.SessionID > 0 && req.IntentRevision > 0 && s.recordLocalIntentLocked(req.SessionID, lane, req.IntentRevision)

		var sess *sessionState
		if req.SessionID > 0 {
			sess = s.sessions[sessionLaneKey{sessionID: req.SessionID, lane: lane}]
		}

		// 1. In-window sequential playback on the session's existing active stream.
		if sess != nil && sess.stream != nil && sess.stream.streamKey == sKey {
			st := sess.stream
			if st.covers(req.SegmentIndex, s.cfg.MaxForwardSkipSegments) {
				if req.IntentRevision > sess.intentRev {
					sess.intentRev = req.IntentRevision
				}
				if intentAdvanced {
					s.cancelObsoleteSessionPrefetchesLocked(req.SessionID, lane, sKey, max(0, req.SegmentIndex), req.IntentRevision)
				}
				subRef := s.subscribeToStreamLocked(sess, st, req.SessionID, lane, req.SegmentIndex, req.IntentRevision)
				s.mu.Unlock()
				st.advanceCursorIfInWindow(req.SegmentIndex, s.cfg.LookaheadSegments)
				s.maybePrefetchNextBatch(req, sKey)
				wrote, ok, waitErr := s.streamFromActive(ctx, sess, subRef, st, key, writeChunk, writePart, writeHandle)
				if ok {
					return false, wrote, nil
				}
				if wrote == 0 && failover.take(waitErr) {
					if err := waitForExit(st, nil); err != nil {
						return false, 0, err
					}
					continue
				}
				if waitErr != nil {
					return false, wrote, failover.cause(waitErr)
				}
				if wrote > 0 {
					return false, wrote, io.ErrUnexpectedEOF
				}
				// Stream ended cleanly before producing key; re-check cache or restart.
				continue
			}
			// Guard against the race where st emitted key into segcache after our
			// pre-lock cache check and before we acquired s.mu.
			if st != checkedEvictedStream && st.hasEmitted(req.SegmentIndex) {
				if req.IntentRevision > sess.intentRev {
					sess.intentRev = req.IntentRevision
				}
				if intentAdvanced {
					s.cancelObsoleteSessionPrefetchesLocked(req.SessionID, lane, sKey, max(0, req.SegmentIndex), req.IntentRevision)
				}
				s.mu.Unlock()
				if cachedHandle, cachedData, hit := s.lookupCachedForDelivery(ctx, key, preferHandle); hit {
					s.cacheHits.Add(1)
					st.advanceCursorIfInWindow(req.SegmentIndex, s.cfg.LookaheadSegments)
					s.maybePrefetchNextBatch(req, sKey)
					wrote, werr := deliverCached(req.SegmentIndex, cachedHandle, cachedData, writeChunk, writePart, writeHandle)
					_ = cachedHandle.Close()
					if werr != nil {
						return true, wrote, werr
					}
					return true, wrote, nil
				}
				checkedEvictedStream = st
				continue
			}
		}

		// 1b. Same-session cold-start / in-flight start coalescing: if this session
		// already has a stream start in flight for the same streamKey whose output
		// window covers req.SegmentIndex (e.g., concurrent init.mp4 + seg/0.m4s),
		// wait for that start to launch instead of preempting it.
		if sess != nil && sess.pendingStartCh != nil && pendingStartCovers(sess.pendingStreamKey, sess.pendingStartSeg, sKey, req.SegmentIndex, s.cfg.MaxForwardSkipSegments) {
			if req.IntentRevision > sess.intentRev {
				sess.intentRev = req.IntentRevision
			}
			waitCh := sess.pendingStartCh
			s.mu.Unlock()
			s.coalescedWaits.Add(1)
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return false, 0, ctx.Err()
			}
		}

		// 2. Cross-user coalescing: reuse an existing in-flight stream covering
		// (sKey, req.SegmentIndex) even when this session currently holds a slot
		// for an obsolete stream (retiring the obsolete stream first so its slot
		// is returned to the pool instead of spawning a duplicate transcode).
		var ownStream *activeStream
		if sess != nil {
			ownStream = sess.stream
		}
		if peer := s.findCoveringPeerLocked(sKey, req.SegmentIndex, ownStream); peer != nil {
			s.retireObsoleteSessionLocked(sess, req.SessionID, lane, sKey, req.SegmentIndex, req.IntentRevision)
			if sess == nil && req.SessionID > 0 {
				lKey := sessionLaneKey{sessionID: req.SessionID, lane: lane}
				sess = &sessionState{
					id:        req.SessionID,
					laneKey:   lKey,
					intentRev: req.IntentRevision,
					genCh:     make(chan struct{}),
				}
				s.sessions[lKey] = sess
			}
			// Re-attach sess if retireObsoleteSessionLocked removed an empty entry.
			if sess != nil && req.SessionID > 0 && s.sessions[sess.laneKey] != sess {
				s.sessions[sess.laneKey] = sess
			}
			if sess != nil && req.IntentRevision > sess.intentRev {
				sess.intentRev = req.IntentRevision
			}
			subRef := s.subscribeToStreamLocked(sess, peer, req.SessionID, lane, req.SegmentIndex, req.IntentRevision)
			s.mu.Unlock()
			s.coalescedWaits.Add(1)
			peer.advanceCursorIfInWindow(req.SegmentIndex, s.cfg.LookaheadSegments)
			wrote, ok, waitErr := s.streamFromActive(ctx, sess, subRef, peer, key, writeChunk, writePart, writeHandle)
			if ok {
				return false, wrote, nil
			}
			if ctx.Err() != nil {
				return false, wrote, ctx.Err()
			}
			if isSubCanceled(subRef.cancelCh) {
				return false, wrote, ErrPreempted
			}
			if wrote > 0 {
				if errors.Is(waitErr, ErrPreempted) {
					return false, wrote, errPeerPreempted
				}
				if waitErr != nil {
					return false, wrote, waitErr
				}
				return false, wrote, io.ErrUnexpectedEOF
			}
			// Peer ended before emitting any chunk; retry cleanly.
			continue
		}
		if peerSess := s.findCoveringPendingStartSessionLocked(sKey, req.SegmentIndex, sess); peerSess != nil {
			peerPendingCh := peerSess.pendingStartCh
			peerSess.pendingDemand++
			if peerSess.waiter != nil {
				if dl, ok := ctx.Deadline(); ok && dl.Before(peerSess.waiter.deadline) {
					peerSess.waiter.deadline = dl
				}
			}
			s.retireObsoleteSessionLocked(sess, req.SessionID, lane, sKey, req.SegmentIndex, req.IntentRevision)
			s.mu.Unlock()
			s.coalescedWaits.Add(1)
			var waitErr error
			select {
			case <-peerPendingCh:
			case <-ctx.Done():
				waitErr = ctx.Err()
			}
			s.mu.Lock()
			if peerSess.pendingStartCh == peerPendingCh && peerSess.pendingDemand > 1 {
				peerSess.pendingDemand--
			}
			s.mu.Unlock()
			if waitErr != nil {
				return false, 0, waitErr
			}
			continue
		}
		if startCh, ok := s.starting[key]; ok {
			s.retireObsoleteSessionLocked(sess, req.SessionID, lane, sKey, req.SegmentIndex, req.IntentRevision)
			s.mu.Unlock()
			s.coalescedWaits.Add(1)
			select {
			case <-startCh:
				continue
			case <-ctx.Done():
				return false, 0, ctx.Err()
			}
		}

		// 3. Cold start or same-session seek preemption.
		// Anonymous / zero-session requests receive an isolated negative ephemeral
		// session ID so concurrent SessionID==0 callers never collide on s.sessions[0]
		// or preempt one another.
		if sess == nil {
			sessID := req.SessionID
			if sessID <= 0 {
				sessID = -int64(s.ephemeralSeq.Add(1))
			}
			lKey := sessionLaneKey{sessionID: sessID, lane: lane}
			sess = &sessionState{
				id:        sessID,
				laneKey:   lKey,
				intentRev: req.IntentRevision,
				genCh:     make(chan struct{}),
			}
			s.sessions[lKey] = sess
		}
		if req.IntentRevision > sess.intentRev {
			sess.intentRev = req.IntentRevision
		}
		isSeek := sess.stream != nil || sess.teardownStream != nil || sess.pendingCount > 0 || sess.holdsSlot || len(sess.subs) > 0
		now := s.nowTime()
		inSeekBurst := false
		recordedStart := false
		if s.cfg.SeekBurstWindow > 0 && req.SegmentIndex >= 0 && req.SessionID > 0 {
			state := s.intentStates[sess.laneKey]
			isNonSequentialJump := state.hasStreamHistory &&
				(req.SegmentIndex < state.lastStartSeg || req.SegmentIndex > state.lastNextSeq)
			isSeekEvent := isSeek || req.SeekByTime || isNonSequentialJump
			recentSeek := !state.lastSeekAt.IsZero() && now.Sub(state.lastSeekAt) <= s.cfg.SeekBurstWindow
			if isSeekEvent {
				if recentSeek {
					inSeekBurst = true
				}
				state.lastSeekAt = now
			}
			state.hasStreamHistory = true
			state.lastStartSeg = req.SegmentIndex
			state.lastNextSeq = req.SegmentIndex + 1
			s.setIntentStateLocked(sess.laneKey, state)
			recordedStart = true
		}
		sess.gen++
		myGen := sess.gen
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		myGenCh := sess.genCh
		sess.pendingCount++
		s.fgPendingStarts++

		normalizedStartSeg := req.SegmentIndex
		if normalizedStartSeg < 0 {
			normalizedStartSeg = 0
		}
		myPendingStartCh := make(chan struct{})
		s.setPendingStartLocked(sess, sKey, normalizedStartSeg, myPendingStartCh)

		oldStream := s.detachSessionStreamLocked(sess, true, true)
		if oldStream == nil {
			oldStream = sess.teardownStream
		}
		s.detachObsoleteSubsLocked(sess, sKey, req.SegmentIndex, req.IntentRevision)
		if req.SessionID > 0 {
			s.cancelObsoleteSessionPrefetchesLocked(req.SessionID, lane, sKey, normalizedStartSeg, req.IntentRevision)
		}

		var myStartCh chan struct{}
		if _, exists := s.starting[key]; !exists {
			myStartCh = make(chan struct{})
			s.starting[key] = myStartCh
		}
		s.mu.Unlock()

		releaseStartSignal := func() {
			if myStartCh == nil {
				return
			}
			s.mu.Lock()
			if s.starting[key] == myStartCh {
				delete(s.starting, key)
				close(myStartCh)
			}
			myStartCh = nil
			s.mu.Unlock()
		}

		abortPending := func() {
			s.mu.Lock()
			sess.pendingCount--
			if s.fgPendingStarts > 0 {
				s.fgPendingStarts--
			}
			s.clearPendingStartLocked(sess, myPendingStartCh)
			s.maybeReleaseSlotLocked(sess)
			if myStartCh != nil && s.starting[key] == myStartCh {
				delete(s.starting, key)
				close(myStartCh)
				myStartCh = nil
			}
			s.mu.Unlock()
		}

		// Wait cleanly for any preempted stream's FFmpeg/worker teardown so there are
		// zero overlapping processes for this session.
		if oldStream != nil {
			select {
			case <-oldStream.done:
			case <-myGenCh:
				abortPending()
				return false, 0, ErrPreempted
			case <-ctx.Done():
				abortPending()
				return false, 0, ctx.Err()
			}
		}

		// Re-check segcache in case another session filled this segment during teardown.
		if cachedHandle, cachedData, hit := s.lookupCachedForDelivery(ctx, key, preferHandle); hit {
			s.cacheHits.Add(1)
			abortPending()
			wrote, werr := deliverCached(req.SegmentIndex, cachedHandle, cachedData, writeChunk, writePart, writeHandle)
			_ = cachedHandle.Close()
			if werr != nil {
				return true, wrote, werr
			}
			return true, wrote, nil
		}

		// Determine whether this session must acquire a new global pool slot or can
		// reuse its already-held slot (zero 429 / ErrPoolBusy on same-session seek!).
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			abortPending()
			return false, 0, ErrSchedulerClosed
		}
		if sess.gen != myGen || (req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) {
			s.mu.Unlock()
			abortPending()
			return false, 0, ErrPreempted
		}
		if sess.holdsSlot && s.shouldYieldReusedSlotLocked() {
			sess.holdsSlot = false
			s.releaseSlotWithAffinityLocked(false, StreamKeyForRequest(req))
		}
		useAudioPool := s.usesDedicatedAudioPool(req.Mode)
		needSlot := !useAudioPool && !sess.holdsSlot
		s.mu.Unlock()

		acquiredAudioSlot := false
		releaseAudioIfHeld := func() {
			if acquiredAudioSlot {
				acquiredAudioSlot = false
				s.releaseAudioSlot()
			}
		}
		if useAudioPool {
			if err := s.acquireAudioSlot(ctx, myGenCh); err != nil {
				abortPending()
				return false, 0, err
			}
			acquiredAudioSlot = true
			if cachedHandle, cachedData, hit := s.lookupCachedForDelivery(ctx, key, preferHandle); hit {
				releaseAudioIfHeld()
				if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntent(req.SessionID, lane, req.IntentRevision) {
					_ = cachedHandle.Close()
					abortPending()
					return false, 0, ErrPreempted
				}
				s.cacheHits.Add(1)
				abortPending()
				s.observeCachedDemand(req, sKey)
				s.maybePrefetchNextBatch(req, sKey)
				wrote, werr := deliverCached(req.SegmentIndex, cachedHandle, cachedData, writeChunk, writePart, writeHandle)
				_ = cachedHandle.Close()
				if werr != nil {
					return true, wrote, werr
				}
				return true, wrote, nil
			}
		}

		if needSlot {
			cachedHandle, cachedData, peerReady, acquired, acqErr := s.acquireSlotForSegment(ctx, myGenCh, sess, req, sKey, key, preferHandle)
			if cachedHandle != nil || cachedData != nil {
				if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntent(req.SessionID, lane, req.IntentRevision) {
					_ = cachedHandle.Close()
					abortPending()
					return false, 0, ErrPreempted
				}
				s.cacheHits.Add(1)
				abortPending()
				s.observeCachedDemand(req, sKey)
				s.maybePrefetchNextBatch(req, sKey)
				wrote, werr := deliverCached(req.SegmentIndex, cachedHandle, cachedData, writeChunk, writePart, writeHandle)
				_ = cachedHandle.Close()
				if werr != nil {
					return true, wrote, werr
				}
				return true, wrote, nil
			}
			if peerReady {
				abortPending()
				continue
			}
			if !acquired {
				abortPending()
				return false, 0, acqErr
			}

			// Re-check segcache immediately after winning a pool slot in case a
			// peer filled the segment while we were queued.
			if cachedHandle, cachedData, hit := s.lookupCachedForDelivery(ctx, key, preferHandle); hit {
				s.releaseSlot(false)
				if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntent(req.SessionID, lane, req.IntentRevision) {
					_ = cachedHandle.Close()
					abortPending()
					return false, 0, ErrPreempted
				}
				s.cacheHits.Add(1)
				abortPending()
				s.observeCachedDemand(req, sKey)
				s.maybePrefetchNextBatch(req, sKey)
				wrote, werr := deliverCached(req.SegmentIndex, cachedHandle, cachedData, writeChunk, writePart, writeHandle)
				_ = cachedHandle.Close()
				if werr != nil {
					return true, wrote, werr
				}
				return true, wrote, nil
			}

			s.mu.Lock()
			if s.closed {
				s.releaseSlotLocked(false)
				s.mu.Unlock()
				abortPending()
				return false, 0, ErrSchedulerClosed
			}
			if cerr := ctx.Err(); cerr != nil {
				s.releaseSlotLocked(false)
				s.mu.Unlock()
				abortPending()
				return false, 0, cerr
			}
			if sess.gen != myGen || (req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) {
				s.releaseSlotLocked(false)
				s.mu.Unlock()
				abortPending()
				return false, 0, ErrPreempted
			}
			// Re-check covering peers after winning a pool slot so we coalesce
			// instead of starting a duplicate encode.
			if s.findCoveringPeerLocked(sKey, req.SegmentIndex, nil) != nil {
				s.releaseSlotLocked(false)
				s.mu.Unlock()
				abortPending()
				continue
			}
			if sess.holdsSlot {
				s.releaseSlotLocked(false)
			} else {
				sess.holdsSlot = true
			}
			s.mu.Unlock()
		}

		// Launch the new active stream while holding s.mu to transition pendingCount -> stream atomically.
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			releaseAudioIfHeld()
			abortPending()
			return false, 0, ErrSchedulerClosed
		}
		if cerr := ctx.Err(); cerr != nil {
			s.mu.Unlock()
			releaseAudioIfHeld()
			abortPending()
			return false, 0, cerr
		}
		if sess.gen != myGen || (req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) {
			s.mu.Unlock()
			releaseAudioIfHeld()
			abortPending()
			return false, 0, ErrPreempted
		}
		if useAudioPool && s.findCoveringPeerLocked(sKey, req.SegmentIndex, nil) != nil {
			s.mu.Unlock()
			releaseAudioIfHeld()
			abortPending()
			continue
		}

		startReq := req
		if startReq.SegmentIndex < 0 {
			startReq.SegmentIndex = 0
		}
		// The first cold alias often starts a normal viewing run. Limit only
		// repeated jumps on the same lane, not a producer already shared by
		// other viewers. Unversioned demands have no reliable intent history.
		if startReq.SeekByTime && s.defaultBatchSize() > 1 {
			limit := true
			if req.SessionID > 0 && req.IntentRevision > 0 {
				state := s.intentStates[sess.laneKey]
				limit = state.noteJump(s.nowTime(), req.SegmentIndex)
				s.setIntentStateLocked(sess.laneKey, state)
			}
			// Under contention (queued waiters or another foreground session
			// starting while slots are saturated), the next viewer's requested
			// segment takes precedence over speculative work after even a first jump.
			if limit || s.fgWaiters.Load() > 0 || (s.usedSlots >= s.cfg.MaxPoolSlots && s.fgPendingStarts > sess.pendingCount) {
				startReq.MaxBatchSegments = 1
			} else {
				startReq.SeekByTime = false // record the normal prefetch window
			}
		}
		// Rapid back-to-back seeks within SeekBurstWindow clamp to a single segment
		// so scrubbing never wastes GPU time on speculative lookahead.
		if inSeekBurst && req.SegmentIndex >= 0 {
			startReq.MaxBatchSegments = 1
		}
		// Probe the cache outside s.mu, then refine against in-flight peers.
		var cacheLimit int
		if b := s.effectiveBatchSize(startReq); b > 1 {
			s.mu.Unlock()
			cacheLimit = s.probeCacheBoundary(ctx, startReq, startReq.SegmentIndex, b)
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				releaseAudioIfHeld()
				abortPending()
				return false, 0, ErrSchedulerClosed
			}
			if cerr := ctx.Err(); cerr != nil {
				s.mu.Unlock()
				releaseAudioIfHeld()
				abortPending()
				return false, 0, cerr
			}
			if sess.gen != myGen || (req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) {
				s.mu.Unlock()
				releaseAudioIfHeld()
				abortPending()
				return false, 0, ErrPreempted
			}
			if clamped := s.clampBatchAgainstPeersLocked(sKey, startReq.SegmentIndex, cacheLimit); clamped > 0 && clamped < b {
				startReq.MaxBatchSegments = clamped
				s.overlapSaves.Add(int64(b - clamped))
			}
			if !useAudioPool && s.hasForegroundWaitersLocked() && (startReq.MaxBatchSegments <= 0 || startReq.MaxBatchSegments > 1) {
				startReq.MaxBatchSegments = 1
			}
		}
		streamParent := reqid.WithContext(s.baseCtx, reqid.FromContext(ctx))
		st := newActiveStream(streamParent, sess.id, sKey, startReq.SegmentIndex)
		st.warmStreamKey = StreamKeyForRequest(startReq)
		st.jumpStart = req.SeekByTime
		st.burstClamped = inSeekBurst
		if b := s.effectiveBatchSize(startReq); b > 0 {
			st.batchSize.Store(int32(b))
		}
		if recordedStart && req.SessionID > 0 {
			state := s.intentStates[sess.laneKey]
			if state.lastStartSeg == req.SegmentIndex {
				span := max(s.effectiveBatchSize(startReq), 1)
				state.lastNextSeq = req.SegmentIndex + span
				s.setIntentStateLocked(sess.laneKey, state)
			}
		}
		if acquiredAudioSlot {
			acquiredAudioSlot = false
			st.holdsAudioSlot = true
			st.slotOwner = sess
		} else if sess.holdsSlot {
			sess.holdsSlot = false
			st.holdsSlot = true
			st.slotOwner = sess
			st.retainSlotOnExit = true
		}
		subRef := s.subscribeToStreamLocked(sess, st, sess.id, lane, req.SegmentIndex, req.IntentRevision)
		sess.stream = st
		sess.pendingCount--
		if s.fgPendingStarts > 0 {
			s.fgPendingStarts--
		}
		s.clearPendingStartLocked(sess, myPendingStartCh)
		if s.byStream[sKey] == nil {
			s.byStream[sKey] = make(map[*activeStream]struct{})
		}
		s.byStream[sKey][st] = struct{}{}
		s.activeStreamsCount.Add(1)
		s.notifyCacheUpdateLocked()
		if myStartCh != nil && s.starting[key] == myStartCh {
			delete(s.starting, key)
			close(myStartCh)
			myStartCh = nil
		}
		s.wg.Add(1)
		s.mu.Unlock()
		releaseStartSignal()

		go s.runActiveStream(st, startReq)

		wrote, ok, waitErr := s.streamFromActive(ctx, sess, subRef, st, key, writeChunk, writePart, writeHandle)
		if ok {
			return false, wrote, nil
		}
		if wrote == 0 && failover.take(waitErr) {
			if err := waitForExit(st, myGenCh); err != nil {
				return false, 0, err
			}
			continue
		}
		if wrote == 0 && errors.Is(waitErr, ErrPoolBusy) {
			if busyDeadline.IsZero() {
				busyDeadline = time.Now().Add(s.cfg.QueueTimeout)
			}
			if remaining := time.Until(busyDeadline); remaining > 0 {
				wait := min(busyBackoff, remaining)
				if berr := s.waitBusyBackoff(ctx, myGenCh, sKey, key, wait); berr != nil {
					return false, 0, berr
				}
				if busyBackoff < 150*time.Millisecond {
					busyBackoff *= 2
				}
				continue
			}
			s.poolBusyRejects.Add(1)
		}
		if waitErr != nil {
			return false, wrote, failover.cause(waitErr)
		}
		return false, wrote, io.ErrUnexpectedEOF
	}
}

// ReleaseSession immediately detaches any active stream, pending seek,
// subscriber interest, or background batch prefetch for sessionID, broadcasts
// an unconditional cross-node StopAll preemption event over the ephemeral bus so
// peer Compute Owner nodes also detach the session immediately, waits for clean
// teardown of any local runners stopped by this release, and returns idle
// compute slots. Shared producers with remaining active subscribers stay alive
// to finish their active segments and release their slots upon exit.
func (s *Scheduler) ReleaseSession(sessionID int64) {
	s.releaseSession(sessionID, 0)
}

// ReleaseSessionIntent releases sessionID across all lanes when intentRevision
// is current (or newer than observed intent state), rejecting stale stops from
// older playback intent revisions before mutating state or broadcasting to
// peers. When intentRevision <= 0, it behaves as an unconditional ReleaseSession.
func (s *Scheduler) ReleaseSessionIntent(sessionID int64, intentRevision int64) {
	if intentRevision < 0 {
		return
	}
	s.releaseSession(sessionID, intentRevision)
}

func (s *Scheduler) releaseSession(sessionID int64, intentRevision int64) {
	if sessionID <= 0 {
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if intentRevision > 0 && s.maxSessionIntentRevLocked(sessionID) > intentRevision {
		s.mu.Unlock()
		return
	}
	var oldStreams []*activeStream
	appliedAny := false
	for _, lane := range []string{"video", "audio"} {
		lKey := sessionLaneKey{sessionID: sessionID, lane: lane}
		if intentRevision > 0 {
			st := s.intentStates[lKey]
			if st.intentRev > intentRevision || st.stoppedRev >= intentRevision {
				continue
			}
			s.setIntentStateLocked(lKey, laneIntentState{
				intentRev:  intentRevision,
				stoppedRev: intentRevision,
			})
		} else if st, ok := s.intentStates[lKey]; ok && st.intentRev > st.stoppedRev {
			st.stoppedRev = st.intentRev
			s.setIntentStateLocked(lKey, st)
		}
		appliedAny = true
		if canceledPF := s.cancelSessionPrefetchesForLaneLocked(sessionID, lane); len(canceledPF) > 0 {
			oldStreams = append(oldStreams, canceledPF...)
		}
		sess, ok := s.sessions[lKey]
		if !ok {
			continue
		}
		sess.gen++
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		s.clearPendingStartLocked(sess, nil)
		if canceled := s.detachSessionStreamLocked(sess, false, false); canceled != nil {
			oldStreams = append(oldStreams, canceled)
		}
		if sess.teardownStream != nil {
			if sess.teardownStream.slotOwner == sess {
				sess.teardownStream.retainSlotOnExit = false
			}
			oldStreams = append(oldStreams, sess.teardownStream)
		}
		if canceledSubs := s.detachAllSubsLocked(sess); len(canceledSubs) > 0 {
			oldStreams = append(oldStreams, canceledSubs...)
		}
		s.maybeReleaseSlotLocked(sess)
	}
	_ = appliedAny
	s.mu.Unlock()

	for _, oldStream := range oldStreams {
		<-oldStream.done
	}
}

// DetachSessionLane detaches only the specified playback lane ("video" or
// "audio", or any track name normalized to its lane) for sessionID when
// intentRevision is not stale, preserving sibling lanes and any shared producer
// still serving other active subscribers.
func (s *Scheduler) DetachSessionLane(sessionID int64, trackOrLane string, intentRevision int64) {
	if sessionID <= 0 || intentRevision < 0 {
		return
	}
	lane := sessionLaneForTrack(trackOrLane)
	lKey := sessionLaneKey{sessionID: sessionID, lane: lane}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if intentRevision > 0 {
		if s.isStaleLocalIntentLocked(sessionID, lane, intentRevision) {
			s.mu.Unlock()
			return
		}
		s.recordLocalIntentLocked(sessionID, lane, intentRevision)
	}
	var oldStreams []*activeStream
	if canceledPF := s.cancelSessionPrefetchesForLaneLocked(sessionID, lane); len(canceledPF) > 0 {
		oldStreams = append(oldStreams, canceledPF...)
	}
	if sess, ok := s.sessions[lKey]; ok {
		sess.gen++
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		s.clearPendingStartLocked(sess, nil)
		if canceled := s.detachSessionStreamLocked(sess, false, false); canceled != nil {
			oldStreams = append(oldStreams, canceled)
		}
		if sess.teardownStream != nil {
			if sess.teardownStream.slotOwner == sess {
				sess.teardownStream.retainSlotOnExit = false
			}
			oldStreams = append(oldStreams, sess.teardownStream)
		}
		if canceledSubs := s.detachAllSubsLocked(sess); len(canceledSubs) > 0 {
			oldStreams = append(oldStreams, canceledSubs...)
		}
		s.maybeReleaseSlotLocked(sess)
	}
	s.mu.Unlock()

	for _, oldStream := range oldStreams {
		<-oldStream.done
	}
}

// Close cancels all active streams, detaches bus subscriptions, waits for every
// runner goroutine to exit, and releases all compute pool slots.
func (s *Scheduler) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.wg.Wait()
		return nil
	}
	s.closed = true
	for _, sess := range s.sessions {
		sess.gen++
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		s.clearPendingStartLocked(sess, nil)
		for ref := range sess.subs {
			if !ref.closed {
				ref.closed = true
				close(ref.cancelCh)
			}
		}
	}
	for _, streams := range s.byStream {
		for st := range streams {
			st.cancel()
		}
	}
	for k, ch := range s.starting {
		delete(s.starting, k)
		close(ch)
	}
	for k, bt := range s.sessionBatches {
		for _, cancelFn := range bt.cancels {
			cancelFn()
		}
		delete(s.sessionBatches, k)
	}
	clear(s.batchLanes)
	s.mu.Unlock()

	s.baseCancel()
	s.wg.Wait()
	return nil
}

// Stats returns a point-in-time snapshot of scheduler utilization and counters.
func (s *Scheduler) Stats() SchedulerStats {
	s.mu.RLock()
	uniqueSessions := make(map[int64]struct{}, len(s.sessions))
	for lk := range s.sessions {
		uniqueSessions[lk.sessionID] = struct{}{}
	}
	activeSessions := len(uniqueSessions)
	activeStreams := 0
	for _, m := range s.byStream {
		activeStreams += len(m)
	}
	usedSlots := s.usedSlots
	bgUsedSlots := s.bgUsedSlots
	s.mu.RUnlock()

	return SchedulerStats{
		ActiveSessions:      activeSessions,
		ActiveStreams:       activeStreams,
		UsedSlots:           usedSlots,
		MaxSlots:            s.cfg.MaxPoolSlots,
		BackgroundUsedSlots: bgUsedSlots,
		ForegroundWaiters:   int(s.fgWaiters.Load()),
		CacheHits:           s.cacheHits.Load(),
		CoalescedWaits:      s.coalescedWaits.Load(),
		Preemptions:         s.preemptions.Load(),
		PoolBusyRejects:     s.poolBusyRejects.Load(),
		OverlapSaves:        s.overlapSaves.Load(),
		SeekSlotYields:      s.seekSlotYields.Load(),
		SeekLookaheadYields: s.seekLookaheadYields.Load(),
		BackgroundYields:    s.bgYields.Load(),
		DeadlinePromotions:  s.deadlinePromotions.Load(),
	}
}
