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
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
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

	defaultGridDurationMS            int64 = 4000
	defaultMaxPoolSlots                    = 8
	defaultQueueTimeout                    = 8 * time.Second
	defaultSeekBurstWindow                 = 300 * time.Millisecond
	defaultLookaheadSegments               = 6 // 24s lookahead on a 4s deterministic grid
	defaultMaxForwardSkipSegments          = 1 // preempt forward jumps skipping >=2 un-encoded segments (>=8s) instead of waiting linearly
	contendedSequentialBatchSegments       = 2 // bounded sequential batch under contention to amortize encoder cold starts while keeping jump fairness
	defaultIdleTimeout                     = 30 * time.Second
	maxSessionBatchTrackers                = 32768
	maxIntentStateEntries                  = 8192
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
	WindowSpec *hwspec.WindowTranscodeSpec
	AudioSpec  *hwspec.AudioTranscodeSpec

	// OpenLocalFile optionally opens a read-only *os.File confined inside the
	// storage backend's os.Root so local HelperPoolRunner passes it directly via
	// SCM_RIGHTS (InputMode: "fd") with zero symlink TOCTOU window.
	OpenLocalFile func(ctx context.Context) (*os.File, error)

	// OpenRemoteRangeURL optionally mints a single-use loopback HTTP Range URL
	// backed by BlockReadAheadCache so local HelperPoolRunner hands remote
	// MP4/MKV/exotic assets directly to Rust libavformat via InputModeRangeURL
	// with zero Go fMP4 re-muxing and zero io.Pipe copies.
	OpenRemoteRangeURL func(ctx context.Context) (url string, cleanup func(), err error)

	// SegmentSchedule aligns Tier-2 audio to Tier-1 natural GOP boundaries.
	// Video transcode always uses the fixed grid.
	SegmentSchedule []cmaf.SegmentSpec

	// MaxBatchSegments optionally clamps how many consecutive media segments a
	// dispatched batch/stream should emit starting at SegmentIndex (used by
	// Scheduler to stop right before segments already warm in segcache or
	// in-flight on a peer session). Zero uses the runner's default window.
	MaxBatchSegments int

	// SkipInitialCacheCheck hints that the caller (e.g. MediaPlane delivery fast
	// path) just probed segcache for SegmentIndex and missed, avoiding a
	// redundant immediate OpenSegment probe on entry to StreamSegmentHandles.
	SkipInitialCacheCheck bool

	// PinBurnAssets, when non-nil, acquires an active-worker lease on any
	// materialized burn-in subtitle file and font directory (re-materializing
	// if evicted before a delayed prefetch) so BurnSubtitleCache eviction never
	// deletes files still being read by a live transcode worker.
	PinBurnAssets func(ctx context.Context) (release func(), err error)
}

// limitBatchToEOF is shared by the scheduler's coverage and worker consumption.
func (r SegmentRequest) limitBatchToEOF(batch int) int {
	count := int64(len(r.SegmentSchedule))
	if count == 0 {
		count = cmaf.NewFixedGridSchedule(r.TotalDurationMS, r.GridDurationMS).Count()
	}
	if remaining := count - int64(max(0, r.SegmentIndex)); remaining > 0 {
		return int(min(int64(batch), remaining))
	}
	return batch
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

// BackendRunner executes a local CMAF transcode stream via the resident Rust
// goby-media-worker and invokes emitPart for each init (-1) and media (>=0)
// part with verbatim mediaframe.v1 Header metadata. Blocking inside emitPart
// applies backpressure when lookahead reaches the configured watermark.
type BackendRunner interface {
	RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error
}

// ArenaBackendRunner is optionally implemented by BackendRunner implementations
// (such as HelperPoolRunner) capable of emitting zero-copy Arena-backed parts
// directly from the resident Rust worker's shared memfd/tmpfs Arena FD.
type ArenaBackendRunner interface {
	RunStreamArenaFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, part StreamPart, isFinal bool) error) error
}

// LiveSeekController sends an in-band OpSeek control message to a live video
// transcode stream without canceling or reopening its encoder context.
type LiveSeekController interface {
	SendSeek(spec helperwire.SeekSpec) error
}

// SeekableArenaBackendRunner is optionally implemented by BackendRunner
// implementations (such as HelperPoolRunner) that execute directly on a
// caller-owned *gpupool.Handle, emit zero-copy Arena-backed parts, and support
// in-place OpSeek on a live video transcode stream while returning the
// still-checked-out handle so Scheduler can reuse the exact warm worker
// process across same-session seeks.
type SeekableArenaBackendRunner interface {
	RunSeekableStreamWithHandle(
		ctx context.Context,
		req SegmentRequest,
		handle *gpupool.Handle,
		onLiveSeek func(ctrl LiveSeekController),
		emitPart func(segIndex int, part StreamPart, isFinal bool) error,
	) (retained *gpupool.Handle, err error)
}

// BatchRunner is optionally implemented by BackendRunner implementations (such
// as HelperPoolRunner) that produce bounded short batches at full speed and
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
	hasStreamHistory bool           // true once this lane has started at least one media segment
	lastStreamKey    streamIdentity // streamIdentity of the most recent cold/seek stream
	lastStartSeg     int            // starting segment of the most recent cold/seek stream
	lastNextSeq      int            // expected next sequential segment after the most recent stream/batch
	lastSeekAt       time.Time      // rapid back-to-back seek burst detection across stream restarts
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
	InPlaceSeeks        int64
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
	usedSlots                int
	bgUsedSlots              int
	fgPendingStarts          int
	waitQueue                list.List
	waiterSeq                uint64
	warmKeys                 []string // LRU of recently-released warm stream keys (index 0 = oldest, len-1 = MRU)
	lastAffinityKey          string
	consecutiveAffinity      int
	consecutiveSeqPromotions int
	sessions                 map[sessionLaneKey]*sessionState
	streams                  map[streamIdentity]*streamEntry
	sessionBatches           map[sessionStreamKey]*batchTracker
	batchLanes               map[sessionLaneKey]map[streamIdentity]struct{}
	intentStates             map[sessionLaneKey]laneIntentState
	intentHistory            list.List
	prefetchSeq              uint64

	wg sync.WaitGroup

	ephemeralSeq        atomic.Uint64
	streamWatchers      atomic.Int32
	activeSessionCount  atomic.Int64
	activeBatchCount    atomic.Int64
	activeStreamsCount  atomic.Int64
	fgUsedSlots         atomic.Int64
	fgWaiters           atomic.Int64
	cacheHits           atomic.Int64
	coalescedWaits      atomic.Int64
	preemptions         atomic.Int64
	inPlaceSeeks        atomic.Int64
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
		runner:         runner,
		cache:          cache,
		cfg:            cfg,
		nodeID:         nodeID,
		now:            time.Now,
		baseCtx:        baseCtx,
		baseCancel:     baseCancel,
		prefetchSem:    make(chan struct{}, prefetchCap),
		audioSem:       audioSem,
		sessions:       make(map[sessionLaneKey]*sessionState),
		streams:        make(map[streamIdentity]*streamEntry),
		sessionBatches: make(map[sessionStreamKey]*batchTracker),
		batchLanes:     make(map[sessionLaneKey]map[streamIdentity]struct{}),
		intentStates:   make(map[sessionLaneKey]laneIntentState),
	}
	return s, nil
}

// FetchSegment returns the requested CMAF init (-1) or media (>=0) segment as a
// caller-owned byte slice by collecting parts from the canonical zero-copy
// StreamSegmentHandles path (retrying transparently if a coalesced peer stream
// is preempted mid-segment).
func (s *Scheduler) FetchSegment(ctx context.Context, rawReq SegmentRequest) ([]byte, error) {
	const maxFetchRetries = 4
	for attempt := range maxFetchRetries {
		var out []byte
		_, _, err := s.streamSegment(ctx, rawReq, func(_ mediaframe.Header, part *segcache.SegmentHandle) error {
			if part == nil || part.Len() == 0 {
				return nil
			}
			raw, berr := part.Bytes()
			if berr != nil {
				return berr
			}
			out = append(out, raw...)
			return nil
		})
		if err == nil {
			if out == nil {
				return []byte{}, nil
			}
			return out, nil
		}
		if ctx.Err() == nil && attempt+1 < maxFetchRetries && errors.Is(err, errPeerPreempted) {
			continue
		}
		return nil, err
	}
	return nil, errPeerPreempted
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
	return s.streamSegment(ctx, rawReq, writePart)
}

// ObserveCachedSegment updates committed media-segment demand for a warm cache
// hit served outside Scheduler (for example, by an outer delivery fast path)
// without performing any cache, origin, or runner I/O.
//
// Semantics:
//   - Call only for committed media segment hits (SegmentIndex >= 0, non-HEAD,
//     non-init, non-speculative). Calls with SessionID <= 0, SegmentIndex < 0,
//     invalid AssetID/ProfileHash/Mode, or on a closed Scheduler are safe no-ops.
//   - Requires only lightweight identity/timeline fields (no WindowSpec or
//     AudioSpec) and performs zero I/O (no segcache calls,
//     no origin opens, no prefetch launches).
//   - If the session owns a matching active stream on the same lane and
//     SegmentIndex falls within its sequential lookahead window, advances the
//     stream's playback cursor without retiring it.
//   - If SegmentIndex jumps outside that window (or switches stream identity on
//     that lane), detaches only this session's obsolete demand: cancels the
//     stream if no other subscribers remain (releasing its slot after teardown),
//     or keeps it alive to finish remaining subscribers' active segments while
//     trimming unneeded lookahead; and cancels obsolete pending starts,
//     subscriptions, and lane prefetches.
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

// ObserveCachedSegmentWithPrefetch updates committed media-segment demand for a
// warm cache hit served outside Scheduler and, when the session crosses its 50%
// batch watermark with an uncached gap ahead, lazily invokes buildPrefetchReq
// inside the async prefetch goroutine to fetch the next batch.
//
// Steady-state warm hits below the watermark (or when the next batch is already
// warm/in-flight) never invoke buildPrefetchReq.
func (s *Scheduler) ObserveCachedSegmentWithPrefetch(
	rawReq SegmentRequest,
	buildPrefetchReq func(ctx context.Context) (SegmentRequest, error),
) {
	if rawReq.SessionID <= 0 || rawReq.SegmentIndex < 0 {
		return
	}
	req, err := rawReq.normalized()
	if err != nil {
		return
	}
	sKey := streamIdentityFor(req)
	s.observeCachedDemand(req, sKey)
	if buildPrefetchReq != nil && !req.SeekByTime {
		s.maybePrefetchNextBatchWithBuilder(req, sKey, buildPrefetchReq)
	}
}

type startWindowClass struct {
	isJumpStart bool
	inSeekBurst bool
}

func (s *Scheduler) classifyStartWindow(
	state laneIntentState,
	req SegmentRequest,
	sKey streamIdentity,
	isSeek bool,
	now time.Time,
) startWindowClass {
	isSeq := state.hasStreamHistory &&
		!req.SeekByTime &&
		state.lastStreamKey == sKey &&
		req.SegmentIndex >= state.lastStartSeg &&
		req.SegmentIndex <= state.lastNextSeq
	isNonSeqJump := state.hasStreamHistory && !isSeq
	isJump := req.SeekByTime || isNonSeqJump || (isSeek && !isSeq)
	inBurst := s.cfg.SeekBurstWindow > 0 && isJump &&
		!state.lastSeekAt.IsZero() && now.Sub(state.lastSeekAt) <= s.cfg.SeekBurstWindow
	return startWindowClass{
		isJumpStart: isJump,
		inSeekBurst: inBurst,
	}
}

func (s *Scheduler) applyJumpAndBurstClampLocked(
	req *SegmentRequest,
	sess *sessionState,
	inSeekBurst bool,
	now time.Time,
	commitJump bool,
) {
	if req.SeekByTime && s.defaultBatchSize() > 1 {
		limit := true
		if req.SessionID > 0 && req.IntentRevision > 0 {
			state := s.intentStates[sess.laneKey]
			limit = state.noteJump(now, req.SegmentIndex)
			if commitJump {
				s.setIntentStateLocked(sess.laneKey, state)
			}
		}
		// Under contention (queued waiters or another foreground session
		// starting while slots are saturated), the next viewer's requested
		// segment takes precedence over speculative work after even a first jump.
		if limit || s.fgWaiters.Load() > 0 || (s.usedSlots >= s.cfg.MaxPoolSlots && s.fgPendingStarts > sess.pendingCount) {
			req.MaxBatchSegments = 1
		} else {
			req.SeekByTime = false // record the normal prefetch window
		}
	}
	if inSeekBurst && req.SegmentIndex >= 0 {
		req.MaxBatchSegments = 1
	}
}

func (s *Scheduler) applyPeerAndContentionClampLocked(
	req *SegmentRequest,
	sKey streamIdentity,
	baseBatch int,
	cacheLimit int,
	isJumpStart bool,
	useAudioPool bool,
) {
	if clamped := s.clampBatchAgainstPeersLocked(sKey, req.SegmentIndex, cacheLimit); clamped > 0 && clamped < baseBatch {
		req.MaxBatchSegments = clamped
		s.overlapSaves.Add(int64(baseBatch - clamped))
	}
	if !useAudioPool && s.hasForegroundWaitersLocked() {
		contendedCap := 1
		if !isJumpStart {
			contendedCap = contendedSequentialBatchSegments
		}
		if req.MaxBatchSegments <= 0 || req.MaxBatchSegments > contendedCap {
			req.MaxBatchSegments = contendedCap
		}
	}
}

func (s *Scheduler) openCachedHandle(ctx context.Context, key segcache.SegmentKey) (*segcache.SegmentHandle, bool) {
	h, err := segcache.OpenSegment(ctx, s.cache, key)
	if err != nil {
		return nil, false
	}
	return h, true
}

func (s *Scheduler) putSessionLocked(lKey sessionLaneKey, sess *sessionState) {
	if _, existed := s.sessions[lKey]; !existed {
		s.activeSessionCount.Add(1)
	}
	s.sessions[lKey] = sess
}

func (s *Scheduler) deleteSessionLocked(lKey sessionLaneKey) {
	if _, existed := s.sessions[lKey]; existed {
		delete(s.sessions, lKey)
		s.activeSessionCount.Add(-1)
	}
}

func (s *Scheduler) streamSegment(
	ctx context.Context,
	rawReq SegmentRequest,
	writeHandle SegmentHandlePartSink,
) (fromCache bool, totalBytes int, err error) {
	req, err := rawReq.normalized()
	if err != nil {
		return false, 0, err
	}
	key := req.CacheKey(req.SegmentIndex)
	sKey := streamIdentityFor(req)
	lane := sessionLaneForTrack(req.Track)

	serveCached := func(h *segcache.SegmentHandle, onAbort func(), observe bool) (bool, int, error) {
		defer h.Close()
		if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntent(req.SessionID, lane, req.IntentRevision) {
			if onAbort != nil {
				onAbort()
			}
			return false, 0, ErrPreempted
		}
		s.cacheHits.Add(1)
		if onAbort != nil {
			onAbort()
		}
		if observe && req.SessionID > 0 {
			s.observeCachedDemand(req, sKey)
			s.maybePrefetchNextBatch(req, sKey)
		}
		wrote, werr := deliverCachedHandle(req.SegmentIndex, h, writeHandle)
		return true, wrote, werr
	}

	// Reject strictly stale or already-stopped playback intents before mutating
	// any demand state or triggering prefetches.
	if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntent(req.SessionID, lane, req.IntentRevision) {
		return false, 0, ErrPreempted
	}

	var (
		checkedEvictedStream *activeStream
		skipCacheProbe       = req.SkipInitialCacheCheck
	)
	for {
		if err := ctx.Err(); err != nil {
			return false, 0, err
		}
		if req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntent(req.SessionID, lane, req.IntentRevision) {
			return false, 0, ErrPreempted
		}
		if skipCacheProbe {
			skipCacheProbe = false
		} else if h, hit := s.openCachedHandle(ctx, key); hit {
			return serveCached(h, nil, true)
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
				s.maybePrefetchNextBatch(req, sKey)
				wrote, ok, waitErr := s.streamFromActive(ctx, sess, subRef, st, key, writeHandle)
				if ok {
					return false, wrote, nil
				}
				if waitErr != nil {
					return false, wrote, waitErr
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
				if h, hit := s.openCachedHandle(ctx, key); hit {
					s.maybePrefetchNextBatch(req, sKey)
					return serveCached(h, nil, false)
				}
				checkedEvictedStream = st
				continue
			}
		}

		// 1b. Same-session cold-start / in-flight start coalescing: if this session
		// already has a stream start in flight for the same streamKey whose output
		// window covers req.SegmentIndex (e.g., concurrent init.mp4 + seg/0.m4s),
		// wait for that start to launch instead of preempting it.
		if sess != nil && sess.pendingProducer != nil && pendingStartCovers(sess.pendingProducer.key, sess.pendingProducer.startSeg, sKey, req.SegmentIndex, s.cfg.MaxForwardSkipSegments) {
			if req.IntentRevision > sess.intentRev {
				sess.intentRev = req.IntentRevision
			}
			waitCh := sess.pendingProducer.readyCh
			s.mu.Unlock()
			s.coalescedWaits.Add(1)
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return false, 0, ctx.Err()
			}
		}

		// 2. Cross-user coalescing via unified per-streamIdentity producer table:
		// reuse any running, starting, or pending producer covering (sKey, req.SegmentIndex),
		// retiring any obsolete stream owned by this session first.
		var ownStream *activeStream
		if sess != nil {
			ownStream = sess.stream
		}
		if prod := s.findCoveringProducerLocked(sKey, req.SegmentIndex, ownStream, sess); prod != nil {
			if prod.phase == producerRunning {
				peer := prod.stream
				retiredCleanup := s.retireObsoleteSessionLocked(sess, req.SessionID, lane, sKey, req.SegmentIndex, req.IntentRevision)
				if sess == nil && req.SessionID > 0 {
					lKey := sessionLaneKey{sessionID: req.SessionID, lane: lane}
					sess = &sessionState{
						id:        req.SessionID,
						laneKey:   lKey,
						intentRev: req.IntentRevision,
						genCh:     make(chan struct{}),
					}
					s.putSessionLocked(lKey, sess)
				}
				// Re-attach sess if retireObsoleteSessionLocked removed an empty entry.
				if sess != nil && req.SessionID > 0 && s.sessions[sess.laneKey] != sess {
					s.putSessionLocked(sess.laneKey, sess)
				}
				if sess != nil && req.IntentRevision > sess.intentRev {
					sess.intentRev = req.IntentRevision
				}
				subRef := s.subscribeToStreamLocked(sess, peer, req.SessionID, lane, req.SegmentIndex, req.IntentRevision)
				s.mu.Unlock()
				retiredCleanup.release(s)
				s.coalescedWaits.Add(1)
				wrote, ok, waitErr := s.streamFromActive(ctx, sess, subRef, peer, key, writeHandle)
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

			waitCh := prod.readyCh
			prod.demand++
			if prod.owner != nil && prod.owner.waiter != nil {
				if dl, ok := ctx.Deadline(); ok && dl.Before(prod.owner.waiter.deadline) {
					prod.owner.waiter.deadline = dl
				}
			}
			retiredCleanup := s.retireObsoleteSessionLocked(sess, req.SessionID, lane, sKey, req.SegmentIndex, req.IntentRevision)
			s.mu.Unlock()
			retiredCleanup.release(s)
			s.coalescedWaits.Add(1)
			var waitErr error
			select {
			case <-waitCh:
			case <-ctx.Done():
				waitErr = ctx.Err()
			}
			s.mu.Lock()
			if prod.phase != producerRunning && prod.demand > 1 {
				prod.demand--
			}
			s.mu.Unlock()
			if waitErr != nil {
				return false, 0, waitErr
			}
			continue
		}

		// 2b. Live seek-in-place (OpSeek) fast path for same-session, same-stream
		// video seeks when this session is the sole owner of a live seekable stream
		// and fairness does not require yielding the slot. Any profile/subtitle/codec
		// change, shared peer subscriber, finished stream, or SendSeek error falls
		// back seamlessly to Step 3 (warm-session OpCancel + OpRun).
		if sess != nil && sess.stream != nil &&
			req.Mode == ModeWindowCMAF &&
			req.SegmentIndex >= 0 &&
			req.SessionID > 0 &&
			sess.stream.streamKey == sKey &&
			sess.stream.warmStreamKey == StreamKeyForRequest(req) &&
			!s.shouldYieldReusedSlotLocked() {
			st := sess.stream
			if ctrl, ok := st.liveSeekForSoleOwner(req.SessionID); ok {
				seekReq := req
				now := s.nowTime()
				state := s.intentStates[sess.laneKey]
				winClass := s.classifyStartWindow(state, req, sKey, true, now)
				isJumpStart, inSeekBurst := winClass.isJumpStart, winClass.inSeekBurst
				s.applyJumpAndBurstClampLocked(&seekReq, sess, inSeekBurst, now, false)

				canInPlace := true
				var cacheLimit int
				if b := s.effectiveBatchSize(seekReq); b > 1 {
					s.mu.Unlock()
					cacheLimit = s.probeCacheBoundary(ctx, seekReq, seekReq.SegmentIndex, b)
					s.mu.Lock()
					if s.closed {
						s.mu.Unlock()
						return false, 0, ErrSchedulerClosed
					}
					if cerr := ctx.Err(); cerr != nil {
						s.mu.Unlock()
						return false, 0, cerr
					}
					if req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision) {
						s.mu.Unlock()
						return false, 0, ErrPreempted
					}
					if sess.stream != st || s.shouldYieldReusedSlotLocked() || s.findCoveringProducerLocked(sKey, req.SegmentIndex, st, sess) != nil {
						canInPlace = false
					} else if latestCtrl, stillOK := st.liveSeekForSoleOwner(req.SessionID); !stillOK {
						canInPlace = false
					} else {
						ctrl = latestCtrl
						s.applyPeerAndContentionClampLocked(&seekReq, sKey, b, cacheLimit, isJumpStart, false)
					}
				}

				if canInPlace {
					targetBatch := max(s.effectiveBatchSize(seekReq), 1)
					if req.IntentRevision > sess.intentRev {
						sess.intentRev = req.IntentRevision
					}
					prevState := s.intentStates[sess.laneKey]
					state = prevState
					if req.SeekByTime && req.IntentRevision > 0 && s.defaultBatchSize() > 1 {
						state.noteJump(now, req.SegmentIndex)
					}
					if s.cfg.SeekBurstWindow > 0 && isJumpStart {
						state.lastSeekAt = now
					}
					state.hasStreamHistory = true
					state.lastStreamKey = sKey
					state.lastStartSeg = req.SegmentIndex
					state.lastNextSeq = req.SegmentIndex + targetBatch
					s.setIntentStateLocked(sess.laneKey, state)

					sess.gen++
					close(sess.genCh)
					sess.genCh = make(chan struct{})

					for ref := range sess.subs {
						if ref.st == st {
							delete(sess.subs, ref)
							if !ref.closed {
								ref.closed = true
								close(ref.cancelCh)
							}
							st.removeSubscriber(ref.subID)
						}
					}
					s.detachObsoleteSubsLocked(sess, sKey, req.SegmentIndex, req.IntentRevision)
					s.cancelObsoleteSessionPrefetchesLocked(req.SessionID, lane, sKey, req.SegmentIndex, req.IntentRevision)

					nextEpoch, supersededArenas := st.prepareInPlaceSeek(
						req.SegmentIndex,
						targetBatch,
						isJumpStart,
						inSeekBurst,
						seekReq.SeekByTime,
						seekReq.IntentRevision,
					)
					subRef := s.subscribeToStreamLocked(sess, st, req.SessionID, lane, req.SegmentIndex, req.IntentRevision)
					seekSpec := buildSeekSpec(seekReq, targetBatch, nextEpoch)
					s.mu.Unlock()
					releaseRetainedArenas(supersededArenas)

					if seekErr := ctrl.SendSeek(seekSpec); seekErr != nil {
						s.unsubscribeFromStream(sess, subRef, false)
						if isSubCanceled(subRef.cancelCh) || errors.Is(seekErr, ErrStaleSeekEpoch) {
							return false, 0, ErrPreempted
						}
						s.mu.Lock()
						var oldSt *activeStream
						superseded := isSubCanceled(subRef.cancelCh) || st.activeSeekEpoch() != nextEpoch
						if !superseded {
							// Restore pre-OpSeek intent state so falling back to Step 3 does not
							// misclassify this same seek as a rapid back-to-back seek burst.
							curState := s.intentStates[sess.laneKey]
							restored := prevState
							if curState.intentRev > restored.intentRev {
								restored.intentRev = curState.intentRev
							}
							if curState.stoppedRev > restored.stoppedRev {
								restored.stoppedRev = curState.stoppedRev
							}
							s.setIntentStateLocked(sess.laneKey, restored)
							if sess.stream == st {
								oldSt = s.detachSessionStreamLocked(sess, true, false)
							}
						}
						s.mu.Unlock()
						if superseded {
							return false, 0, ErrPreempted
						}
						if oldSt != nil {
							select {
							case <-oldSt.done:
							case <-ctx.Done():
								return false, 0, ctx.Err()
							}
						}
						continue
					}

					s.preemptions.Add(1)
					s.inPlaceSeeks.Add(1)
					wrote, ok, waitErr := s.streamFromActive(ctx, sess, subRef, st, key, writeHandle)
					if ok {
						return false, wrote, nil
					}
					if waitErr != nil {
						return false, wrote, waitErr
					}
					if wrote > 0 {
						return false, wrote, io.ErrUnexpectedEOF
					}
					continue
				}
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
			s.putSessionLocked(lKey, sess)
		}
		if req.IntentRevision > sess.intentRev {
			sess.intentRev = req.IntentRevision
		}
		isSeek := sess.stream != nil || sess.teardownStream != nil || sess.pendingCount > 0 || sess.holdsSlot || len(sess.subs) > 0
		now := s.nowTime()
		inSeekBurst := false
		recordedStart := false
		isJumpStart := req.SeekByTime || isSeek
		if req.SegmentIndex >= 0 && req.SessionID > 0 {
			state := s.intentStates[sess.laneKey]
			winClass := s.classifyStartWindow(state, req, sKey, isSeek, now)
			isJumpStart, inSeekBurst = winClass.isJumpStart, winClass.inSeekBurst
			if s.cfg.SeekBurstWindow > 0 && isJumpStart {
				state.lastSeekAt = now
			}
			state.hasStreamHistory = true
			state.lastStreamKey = sKey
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

		normalizedStartSeg := max(0, req.SegmentIndex)
		myProd := s.registerPendingProducerLocked(sess, sKey, normalizedStartSeg)

		oldStream := s.detachSessionStreamLocked(sess, true, true)
		if oldStream == nil {
			oldStream = sess.teardownStream
		}
		s.detachObsoleteSubsLocked(sess, sKey, req.SegmentIndex, req.IntentRevision)
		if req.SessionID > 0 {
			s.cancelObsoleteSessionPrefetchesLocked(req.SessionID, lane, sKey, normalizedStartSeg, req.IntentRevision)
		}
		s.mu.Unlock()

		abortPending := func() {
			s.mu.Lock()
			sess.pendingCount--
			if s.fgPendingStarts > 0 {
				s.fgPendingStarts--
			}
			s.clearSessionPendingProducerLocked(sess, myProd)
			cleanup := s.maybeReleaseSlotLocked(sess)
			s.mu.Unlock()
			cleanup.release(s)
		}

		// Wait cleanly for any preempted stream's worker teardown so there are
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
			// Re-check segcache only after waiting for teardown in case another
			// session filled this segment while oldStream was exiting.
			if h, hit := s.openCachedHandle(ctx, key); hit {
				return serveCached(h, abortPending, false)
			}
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
		var (
			yieldedHandle *gpupool.Handle
			yieldedWaiter *slotWaiter
		)
		if sess.holdsSlot && s.shouldYieldReusedSlotLocked() {
			sess.holdsSlot = false
			yieldedHandle = sess.pinnedHandle
			sess.pinnedHandle = nil
			releasedWarmKey := StreamKeyForRequest(req)
			if oldStream != nil && oldStream.warmStreamKey != "" {
				releasedWarmKey = oldStream.warmStreamKey
			}
			yieldedWaiter = s.releaseSlotDeferredLocked(false, releasedWarmKey)
		}
		useAudioPool := s.usesDedicatedAudioPool(req.Mode)
		needAudioSlot := useAudioPool && !sess.holdsAudioSlot
		needSlot := !useAudioPool && !sess.holdsSlot
		s.mu.Unlock()
		yieldedHandle.Release()
		if yieldedWaiter != nil {
			yieldedWaiter.grantCh <- struct{}{}
		}

		acquiredAudioSlot := false
		releaseAudioIfHeld := func() {
			if acquiredAudioSlot {
				acquiredAudioSlot = false
				s.releaseAudioSlot()
			}
		}
		if needAudioSlot {
			waitedAudio, err := s.acquireAudioSlot(ctx, myGenCh)
			if err != nil {
				abortPending()
				return false, 0, err
			}
			acquiredAudioSlot = true
			if waitedAudio {
				if h, hit := s.openCachedHandle(ctx, key); hit {
					releaseAudioIfHeld()
					return serveCached(h, abortPending, true)
				}
			}
		}

		if needSlot {
			cachedHandle, peerReady, acquired, waitedSlot, acqErr := s.acquireSlotForSegment(ctx, myGenCh, sess, req, sKey, key)
			if cachedHandle != nil {
				return serveCached(cachedHandle, abortPending, true)
			}
			if peerReady {
				abortPending()
				continue
			}
			if !acquired {
				abortPending()
				return false, 0, acqErr
			}

			// Re-check segcache only if we queued for a slot in case a peer
			// filled the segment while we waited.
			if waitedSlot {
				if h, hit := s.openCachedHandle(ctx, key); hit {
					s.releaseSlot(false)
					return serveCached(h, abortPending, true)
				}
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
			if s.findCoveringRunningStreamLocked(sKey, req.SegmentIndex, nil) != nil {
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

		var releaseBurn func()
		releaseBurnIfHeld := func() {
			if releaseBurn != nil {
				releaseBurn()
				releaseBurn = nil
			}
		}
		if req.PinBurnAssets != nil {
			rb, pinErr := req.PinBurnAssets(ctx)
			if pinErr != nil {
				releaseAudioIfHeld()
				abortPending()
				return false, 0, pinErr
			}
			releaseBurn = rb
		}

		// Launch the new active stream while holding s.mu to transition pending -> starting -> running atomically.
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			releaseBurnIfHeld()
			releaseAudioIfHeld()
			abortPending()
			return false, 0, ErrSchedulerClosed
		}
		if cerr := ctx.Err(); cerr != nil {
			s.mu.Unlock()
			releaseBurnIfHeld()
			releaseAudioIfHeld()
			abortPending()
			return false, 0, cerr
		}
		if sess.gen != myGen || (req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) {
			s.mu.Unlock()
			releaseBurnIfHeld()
			releaseAudioIfHeld()
			abortPending()
			return false, 0, ErrPreempted
		}
		if useAudioPool && s.findCoveringRunningStreamLocked(sKey, req.SegmentIndex, nil) != nil {
			s.mu.Unlock()
			releaseBurnIfHeld()
			releaseAudioIfHeld()
			abortPending()
			continue
		}
		myProd.phase = producerStarting

		startReq := req
		startReq.PinBurnAssets = nil
		if startReq.SegmentIndex < 0 {
			startReq.SegmentIndex = 0
		}
		// The first cold alias often starts a normal viewing run. Limit only
		// repeated jumps on the same lane, not a producer already shared by
		// other viewers. Unversioned demands have no reliable intent history.
		s.applyJumpAndBurstClampLocked(&startReq, sess, inSeekBurst, s.nowTime(), true)
		// Probe the cache outside s.mu, then refine against in-flight peers.
		var cacheLimit int
		if b := s.effectiveBatchSize(startReq); b > 1 {
			s.mu.Unlock()
			cacheLimit = s.probeCacheBoundary(ctx, startReq, startReq.SegmentIndex, b)
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				releaseBurnIfHeld()
				releaseAudioIfHeld()
				abortPending()
				return false, 0, ErrSchedulerClosed
			}
			if cerr := ctx.Err(); cerr != nil {
				s.mu.Unlock()
				releaseBurnIfHeld()
				releaseAudioIfHeld()
				abortPending()
				return false, 0, cerr
			}
			if sess.gen != myGen || (req.SessionID > 0 && req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) {
				s.mu.Unlock()
				releaseBurnIfHeld()
				releaseAudioIfHeld()
				abortPending()
				return false, 0, ErrPreempted
			}
			s.applyPeerAndContentionClampLocked(&startReq, sKey, b, cacheLimit, isJumpStart, useAudioPool)
		}
		streamParent := reqid.WithContext(s.baseCtx, reqid.FromContext(ctx))
		st := newActiveStream(streamParent, sess.id, sKey, startReq.SegmentIndex)
		st.warmStreamKey = StreamKeyForRequest(startReq)
		st.pinnedHandle = sess.pinnedHandle
		sess.pinnedHandle = nil
		s.consumeWarmKeyLocked(st.warmStreamKey)
		st.jumpStart.Store(isJumpStart)
		st.burstClamped.Store(inSeekBurst)
		st.seekByTime.Store(startReq.SeekByTime)
		st.intentRev.Store(startReq.IntentRevision)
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
		extraAudioSlot := false
		if acquiredAudioSlot {
			acquiredAudioSlot = false
			if sess.holdsAudioSlot {
				sess.holdsAudioSlot = false
				extraAudioSlot = true
			}
			st.holdsAudioSlot = true
			st.slotOwner = sess
			st.retainSlotOnExit = true
		} else if sess.holdsAudioSlot {
			sess.holdsAudioSlot = false
			st.holdsAudioSlot = true
			st.slotOwner = sess
			st.retainSlotOnExit = true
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
		s.promoteProducerToRunningLocked(myProd, st)
		s.wg.Add(1)
		s.mu.Unlock()
		if extraAudioSlot {
			s.releaseAudioSlot()
		}

		streamBurnRelease := releaseBurn
		releaseBurn = nil
		go s.runActiveStream(st, startReq, streamBurnRelease)

		wrote, ok, waitErr := s.streamFromActive(ctx, sess, subRef, st, key, writeHandle)
		if ok {
			return false, wrote, nil
		}
		if wrote == 0 && errors.Is(waitErr, ErrPoolBusy) {
			s.poolBusyRejects.Add(1)
		}
		if waitErr != nil {
			return false, wrote, waitErr
		}
		return false, wrote, io.ErrUnexpectedEOF
	}
}

// ReleaseSession immediately detaches any active stream, pending seek,
// subscriber interest, or background batch prefetch for sessionID, waits for
// clean teardown of any local runners stopped by this release, and returns idle
// compute slots. Shared producers with remaining active subscribers stay alive
// to finish their active segments and release their slots upon exit.
func (s *Scheduler) ReleaseSession(sessionID int64) {
	s.releaseSession(sessionID, 0)
}

// ReleaseSessionIntent releases sessionID across all lanes when intentRevision
// is current (or newer than observed intent state), rejecting stale stops from
// older playback intent revisions before mutating state. When
// intentRevision <= 0, it behaves as an unconditional ReleaseSession.
func (s *Scheduler) ReleaseSessionIntent(sessionID int64, intentRevision int64) {
	if intentRevision < 0 {
		return
	}
	s.releaseSession(sessionID, intentRevision)
}

func (s *Scheduler) detachSessionLaneLocked(lKey sessionLaneKey) ([]*activeStream, slotCleanup) {
	var oldStreams []*activeStream
	if canceledPF := s.cancelSessionPrefetchesForLaneLocked(lKey.sessionID, lKey.lane); len(canceledPF) > 0 {
		oldStreams = append(oldStreams, canceledPF...)
	}
	sess, ok := s.sessions[lKey]
	if !ok {
		return oldStreams, slotCleanup{}
	}
	sess.gen++
	close(sess.genCh)
	sess.genCh = make(chan struct{})
	s.clearSessionPendingProducerLocked(sess, nil)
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
	cleanup := s.maybeReleaseSlotLocked(sess)
	if sess.pinnedHandle != nil {
		if cleanup.handle == nil {
			cleanup.handle = sess.pinnedHandle
		}
		sess.pinnedHandle = nil
	}
	return oldStreams, cleanup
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
	var (
		oldStreams []*activeStream
		cleanups   []slotCleanup
	)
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
		detached, cl := s.detachSessionLaneLocked(lKey)
		oldStreams = append(oldStreams, detached...)
		if cl.nonEmpty() {
			cleanups = append(cleanups, cl)
		}
	}
	s.mu.Unlock()

	for _, cl := range cleanups {
		cl.release(s)
	}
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
	oldStreams, cleanup := s.detachSessionLaneLocked(lKey)
	s.mu.Unlock()

	cleanup.release(s)
	for _, oldStream := range oldStreams {
		<-oldStream.done
	}
}

// Close cancels all active streams, waits for every runner goroutine to exit,
// and releases all compute pool slots.
func (s *Scheduler) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.wg.Wait()
		return nil
	}
	s.closed = true
	var (
		releasedHandles []*gpupool.Handle
		audioSlots      int
	)
	for _, sess := range s.sessions {
		sess.gen++
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		s.clearSessionPendingProducerLocked(sess, nil)
		if sess.pinnedHandle != nil {
			releasedHandles = append(releasedHandles, sess.pinnedHandle)
			sess.pinnedHandle = nil
		}
		if sess.holdsAudioSlot {
			sess.holdsAudioSlot = false
			audioSlots++
		}
		for ref := range sess.subs {
			if !ref.closed {
				ref.closed = true
				close(ref.cancelCh)
			}
		}
	}
	for _, entry := range s.streams {
		for prod := range entry.producers {
			if prod.phase == producerRunning && prod.stream != nil {
				prod.stream.cancel()
			} else {
				s.abortPendingProducerLocked(prod)
			}
		}
	}
	for k, bt := range s.sessionBatches {
		for _, cancelFn := range bt.cancels {
			cancelFn()
		}
		delete(s.sessionBatches, k)
	}
	s.activeBatchCount.Store(0)
	clear(s.batchLanes)
	s.warmKeys = nil
	s.mu.Unlock()

	for _, h := range releasedHandles {
		h.Release()
	}
	for range audioSlots {
		s.releaseAudioSlot()
	}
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
	for _, entry := range s.streams {
		for prod := range entry.producers {
			if prod.phase == producerRunning {
				activeStreams++
			}
		}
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
		InPlaceSeeks:        s.inPlaceSeeks.Load(),
		PoolBusyRejects:     s.poolBusyRejects.Load(),
		OverlapSaves:        s.overlapSaves.Load(),
		SeekSlotYields:      s.seekSlotYields.Load(),
		SeekLookaheadYields: s.seekLookaheadYields.Load(),
		BackgroundYields:    s.bgYields.Load(),
		DeadlinePromotions:  s.deadlinePromotions.Load(),
	}
}

func buildSeekSpec(req SegmentRequest, segmentCount int, seekEpoch uint64) helperwire.SeekSpec {
	gridMS := req.GridDurationMS
	if gridMS <= 0 {
		gridMS = defaultGridDurationMS
	}
	startMS := int64(req.SegmentIndex) * gridMS
	spec := helperwire.SeekSpec{
		StartSeg:        req.SegmentIndex,
		SegmentCount:    segmentCount,
		SeekEpoch:       seekEpoch,
		TotalDurationMS: req.TotalDurationMS,
		SegmentGridMS:   gridMS,
	}
	if req.WindowSpec != nil {
		if req.WindowSpec.StartMS > 0 {
			startMS = req.WindowSpec.StartMS
		}
		spec.PreRollMS = req.WindowSpec.PreRollMS
		spec.DurationMS = req.WindowSpec.DurationMS
	}
	spec.StartMS, spec.SeekAnchorMS = startMS, startMS
	spec.DurationMS = fixedGridBatchDuration(req.TotalDurationMS, gridMS, req.SegmentIndex, segmentCount, spec.DurationMS)
	return spec
}
