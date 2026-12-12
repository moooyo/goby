package compute

import (
	"context"
	"encoding/json"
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
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/segcache"
)

var schedulerNodeSeq atomic.Uint64

const (
	// ModeAudioCMAF executes Tier 2 Demuxed Hybrid audio-only CMAF transcoding.
	ModeAudioCMAF = "audio_cmaf"
	// ModeWindowCMAF executes Tier 3 Windowed Deterministic-Grid CMAF transcoding.
	ModeWindowCMAF = "window_cmaf"

	defaultGridDurationMS    int64 = 4000
	defaultMaxPoolSlots            = 8
	defaultQueueTimeout            = 8 * time.Second
	defaultSeekDebounce            = 30 * time.Millisecond
	defaultSeekBurstWindow         = 300 * time.Millisecond
	defaultLookaheadSegments       = 6 // 24s lookahead on a 4s deterministic grid
	defaultMaxForwardSkipSegments  = 1 // preempt forward jumps skipping >=2 un-encoded segments (>=8s) instead of waiting linearly
	defaultIdleTimeout             = 30 * time.Second
	maxSessionBatchTrackers        = 4096
)

type batchModeContextKey struct{}

func withBatchModeRecorder(ctx context.Context, rec *atomic.Int32) context.Context {
	return context.WithValue(ctx, batchModeContextKey{}, rec)
}

func setActiveBatchSize(ctx context.Context, batchSize int) {
	if ctx == nil {
		return
	}
	if rec, ok := ctx.Value(batchModeContextKey{}).(*atomic.Int32); ok && rec != nil {
		rec.Store(int32(batchSize))
	}
}

type preemptedError string

func (e preemptedError) Error() string          { return string(e) }
func (e preemptedError) RequestPreempted() bool { return true }

type streamIdleError string

func (e streamIdleError) Error() string    { return string(e) }
func (e streamIdleError) StreamIdle() bool { return true }

var (
	// ErrPoolBusy maps to HTTP 503 + Retry-After when distinct concurrent
	// sessions exceed the physical hardware transcode pool capacity.
	ErrPoolBusy = errors.New("compute: hardware transcode pool busy")
	// ErrUnsupportedInput indicates an unsupported mode or missing transcode specification.
	ErrUnsupportedInput = errors.New("compute: unsupported input")
	// ErrPreempted indicates a pending seek request was superseded by a newer seek
	// for the same playback session.
	ErrPreempted error = preemptedError("compute: request preempted by newer seek")
	// ErrSchedulerClosed is returned when the scheduler has been shut down.
	ErrSchedulerClosed = errors.New("compute: scheduler closed")
	// ErrStreamIdle indicates a paused stream timed out without playback cursor progress.
	ErrStreamIdle error = streamIdleError("compute: active stream idle timeout")
)

// SegmentRequest describes a deterministic CMAF init (-1) or media (>=0) segment request.
type SegmentRequest struct {
	SessionID       int64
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
	// and exact keyframe preRollMS before startMS. When nil, runners fall back
	// to local direct-read or SourceRangeURL for ~5% exotic containers.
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

	// SourceRangeURL optionally carries a scoped read-only HTTP Range fallback ticket
	// for ~5% exotic containers dispatched to remote workers.
	SourceRangeURL string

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

// CacheKey builds the canonical shared segcache.SegmentKey for segIndex.
func (r SegmentRequest) CacheKey(segIndex int) segcache.SegmentKey {
	track := r.Track
	if track == "" {
		track = "muxed"
	}
	return segcache.SegmentKey{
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
	return r, nil
}

// SegmentChunkSink receives progressive CMAF chunk bytes as they arrive during
// an in-flight transcode segment, or the complete cached segment on a warm hit.
type SegmentChunkSink func(chunk []byte) error

// SegmentPartSink receives progressive CMAF parts paired with verbatim
// mediaframe.v1 Header metadata (when produced by Rust goby-gpu-helper or
// decoded from a cached mediaframe.SegmentBundle; hdr.Type == 0 when absent).
type SegmentPartSink func(hdr mediaframe.Header, payload []byte) error

// BackendRunner executes a continuous CMAF transcode stream (either via local
// FFmpeg or a remote goby-worker) and invokes emit for each init (-1) and media
// (>=0) segment. Blocking inside emit applies stdout/TCP backpressure so FFmpeg
// pauses at ~0% CPU when lookahead reaches the configured watermark.
type BackendRunner interface {
	RunStream(ctx context.Context, req SegmentRequest, emit func(segIndex int, data []byte) error) error
}

// ProgressiveBackendRunner is optionally implemented by BackendRunner
// implementations capable of streaming sub-segment CMAF moof+mdat chunks
// progressively before the full deterministic segment completes.
type ProgressiveBackendRunner interface {
	RunStreamProgressive(ctx context.Context, req SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error
}

// MediaFrameBackendRunner is optionally implemented by BackendRunner
// implementations capable of streaming sub-segment CMAF parts paired with
// verbatim mediaframe.v1 Header metadata end-to-end.
type MediaFrameBackendRunner interface {
	RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error
}

// BatchRunner is optionally implemented by BackendRunner implementations (such
// as RemoteWorkerRunner) that produce bounded short batches at full speed and
// immediately release GPU slots upon batch completion instead of holding slots
// across client pauses.
type BatchRunner interface {
	BatchSize() int
}

// SchedulerConfig configures capacity governance, seek debouncing,
// lookahead backpressure, short-batch prefetching, and optional cross-node seek
// preemption for Scheduler.
type SchedulerConfig struct {
	MaxPoolSlots      int           // defaults to 8
	QueueTimeout      time.Duration // defaults to 2s
	SeekDebounce      time.Duration // burst-seek debounce (defaults to 30ms; negative disables debounce)
	SeekBurstWindow   time.Duration // adaptive window for rapid back-to-back seeks (defaults to 300ms; negative forces unconditional debounce)
	LookaheadSegments      int           // defaults to 6 (24s on 4s grid)
	MaxForwardSkipSegments int           // max un-encoded segments to wait through ahead of encode frontier before preempting (defaults to 1)
	BatchSegments          int           // optional short-batch length override (inferred from BatchRunner when 0)
	IdleTimeout       time.Duration // defaults to 30s; negative disables idle expiry
	EventBus          bus.Bus       // optional cross-node event bus for bus.TopicSeekPreempt
	NodeID            string        // local node identifier to ignore self-originated seek.preempt events
}

type seekPreemptEvent struct {
	NodeID        string `json:"node_id"`
	SessionID     int64  `json:"session_id"`
	StreamKey     string `json:"stream_key,omitempty"`
	TargetSegment int    `json:"target_segment,omitempty"`
	Gen           uint64 `json:"gen,omitempty"`
	StopAll       bool   `json:"stop_all,omitempty"`
}

// SchedulerStats captures point-in-time scheduler utilization and event counters.
type SchedulerStats struct {
	ActiveSessions  int
	ActiveStreams   int
	UsedSlots       int
	MaxSlots        int
	CacheHits       int64
	CoalescedWaits  int64
	Preemptions     int64
	PoolBusyRejects int64
	OverlapSaves    int64
}

type streamIdentity struct {
	assetID       int64
	mediaRevision int32
	profileHash   string
	track         string
	mode          string
}

func (k streamIdentity) String() string {
	return fmt.Sprintf("%d:%d:%s:%s:%s", k.assetID, k.mediaRevision, k.profileHash, k.track, k.mode)
}

type inFlightPart struct {
	hdr    mediaframe.Header
	hasHdr bool
	data   []byte
}

type inFlightSegment struct {
	mu        sync.Mutex
	parts     []inFlightPart
	totalSize int
	complete  bool
	err       error
	notify    chan struct{}
}

type activeStream struct {
	sessionID int64
	streamKey streamIdentity
	startSeg  int

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu         sync.Mutex
	cursor     int
	maxEmitted int
	hasMedia   bool
	batchSize  atomic.Int32
	emitted    map[int]struct{}
	inFlight   map[int]*inFlightSegment
	preempted  bool
	err        error
	emitCh     chan struct{}
	cursorWake chan struct{}
}

func newActiveStream(parent context.Context, sessionID int64, key streamIdentity, startSeg int) *activeStream {
	ctx, cancel := context.WithCancel(parent)
	return &activeStream{
		sessionID:  sessionID,
		streamKey:  key,
		startSeg:   startSeg,
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
		cursor:     startSeg,
		maxEmitted: -2,
		emitted:    make(map[int]struct{}),
		inFlight:   make(map[int]*inFlightSegment),
		emitCh:     make(chan struct{}),
		cursorWake: make(chan struct{}, 1),
	}
}

func (st *activeStream) getOrCreateInFlightLocked(segIdx int) *inFlightSegment {
	seg := st.inFlight[segIdx]
	if seg == nil {
		seg = &inFlightSegment{notify: make(chan struct{})}
		st.inFlight[segIdx] = seg
	}
	return seg
}

func (st *activeStream) getOrCreateInFlight(segIdx int) (*inFlightSegment, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, alreadyEmitted := st.emitted[segIdx]; alreadyEmitted {
		return nil, true
	}
	return st.getOrCreateInFlightLocked(segIdx), false
}

func (st *activeStream) isPreempted() bool {
	st.mu.Lock()
	p := st.preempted
	st.mu.Unlock()
	return p
}

func (st *activeStream) getCursor() int {
	st.mu.Lock()
	c := st.cursor
	st.mu.Unlock()
	return c
}

func (st *activeStream) advanceCursorIfInWindow(segIdx, lookahead int) bool {
	if segIdx < 0 {
		return true
	}
	st.mu.Lock()
	if st.preempted {
		st.mu.Unlock()
		return false
	}
	if segIdx < st.startSeg {
		st.mu.Unlock()
		return false
	}
	high := st.cursor
	if st.hasMedia && st.maxEmitted > high {
		high = st.maxEmitted
	}
	if segIdx > high+lookahead {
		st.mu.Unlock()
		return false
	}
	if segIdx > st.cursor {
		st.cursor = segIdx
	}
	st.mu.Unlock()
	select {
	case st.cursorWake <- struct{}{}:
	default:
	}
	return true
}

func (st *activeStream) recordEmit(segIdx int) {
	st.mu.Lock()
	st.emitted[segIdx] = struct{}{}
	delete(st.inFlight, segIdx)
	if segIdx >= 0 && (!st.hasMedia || segIdx > st.maxEmitted) {
		st.hasMedia = true
		st.maxEmitted = segIdx
	}
	close(st.emitCh)
	st.emitCh = make(chan struct{})
	st.mu.Unlock()
}

func (st *activeStream) markPreempted() bool {
	st.mu.Lock()
	wasPreempted := st.preempted
	st.preempted = true
	st.mu.Unlock()
	return !wasPreempted
}

func (st *activeStream) hasEmitted(segIdx int) bool {
	st.mu.Lock()
	_, ok := st.emitted[segIdx]
	st.mu.Unlock()
	return ok
}

func (st *activeStream) covers(segIdx int, maxForwardSkip int) bool {
	select {
	case <-st.done:
		return false
	default:
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.preempted {
		return false
	}
	if segIdx == -1 {
		_, alreadyEmitted := st.emitted[-1]
		return !alreadyEmitted
	}
	if segIdx < st.startSeg {
		return false
	}
	if b := int(st.batchSize.Load()); b > 0 && segIdx >= st.startSeg+b {
		return false
	}
	// If the stream already passed segIdx and it was evicted from segcache,
	// a forward stream cannot re-emit it.
	if st.hasMedia && segIdx <= st.maxEmitted {
		return false
	}
	// Measure forward distance from the active encode frontier (the segment being
	// encoded right now) rather than the 24s lookahead watermark, so short forward
	// seeks skipping 2+ un-encoded segments preempt immediately instead of waiting
	// linearly for unwanted intermediate segments to finish encoding.
	frontier := st.startSeg
	if st.hasMedia {
		frontier = st.maxEmitted + 1
	}
	return segIdx <= frontier+maxForwardSkip
}

func pendingStartCovers(pendingKey streamIdentity, pendingStartSeg int, reqKey streamIdentity, reqSegIdx int, maxForwardSkip int) bool {
	if pendingKey != reqKey {
		return false
	}
	if reqSegIdx == -1 {
		// Every newly launched stream emits init.mp4 (-1) first regardless of startSeg.
		return true
	}
	return reqSegIdx >= pendingStartSeg && reqSegIdx <= pendingStartSeg+maxForwardSkip
}

type sessionLaneKey struct {
	sessionID int64
	lane      string // "video" (video/muxed) or "audio" (demuxed audio track)
}

func sessionLaneForTrack(track string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(track)), "audio") {
		return "audio"
	}
	return "video"
}

func sessionLaneForStreamKey(streamKey string) string {
	if idx := strings.LastIndex(streamKey, ":"); idx >= 0 {
		return sessionLaneForTrack(streamKey[idx+1:])
	}
	return "video"
}

type sessionState struct {
	id           int64
	laneKey      sessionLaneKey
	holdsSlot    bool
	gen          uint64
	genCh        chan struct{}
	pendingCount int
	stream       *activeStream
	lastSeekAt   time.Time

	// In-flight start tracking so concurrent cold-start requests for the same
	// session and stream (e.g., init.mp4 + seg/0.m4s) coalesce instead of
	// preempting each other.
	pendingStreamKey streamIdentity
	pendingStartSeg  int
	pendingStartCh   chan struct{}
}

type sessionStreamKey struct {
	sessionID int64
	streamKey streamIdentity
}

type batchTracker struct {
	batchStart      int
	batchLen        int
	prefetchedStart int
	cancels         map[uint64]context.CancelFunc
}

// Scheduler coordinates windowed CMAF transcoding across sessions with:
//   - shared segcache.Store reuse and cross-user in-flight coalescing,
//   - continuous sequential streaming paused at the lookahead watermark via emit backpressure,
//   - short-batch worker production with 50%-watermark async prefetching,
//   - seek debounce and same-session preemption with zero-429 slot reuse,
//   - bounded cross-user hardware pool protection returning ErrPoolBusy on saturation.
type Scheduler struct {
	runner BackendRunner
	cache  segcache.Store
	cfg    SchedulerConfig
	nodeID string

	baseCtx    context.Context
	baseCancel context.CancelFunc

	poolSem      chan struct{}
	prefetchSem  chan struct{}
	preemptPubCh chan seekPreemptEvent

	mu             sync.Mutex
	closed         bool
	unsubPreempt   func()
	cacheNotify    chan struct{}
	sessions       map[sessionLaneKey]*sessionState
	byStream       map[streamIdentity]map[*activeStream]struct{}
	starting       map[segcache.SegmentKey]chan struct{}
	sessionBatches map[sessionStreamKey]*batchTracker
	prefetchSeq    uint64

	wg sync.WaitGroup

	ephemeralSeq    atomic.Uint64
	fgWaiters       atomic.Int64
	cacheHits       atomic.Int64
	coalescedWaits  atomic.Int64
	preemptions     atomic.Int64
	poolBusyRejects atomic.Int64
	overlapSaves    atomic.Int64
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
	if cfg.SeekDebounce == 0 {
		cfg.SeekDebounce = defaultSeekDebounce
	} else if cfg.SeekDebounce < 0 {
		cfg.SeekDebounce = 0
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
	s := &Scheduler{
		runner:         runner,
		cache:          cache,
		cfg:            cfg,
		nodeID:         nodeID,
		baseCtx:        baseCtx,
		baseCancel:     baseCancel,
		poolSem:        make(chan struct{}, cfg.MaxPoolSlots),
		prefetchSem:    make(chan struct{}, prefetchCap),
		cacheNotify:    make(chan struct{}),
		sessions:       make(map[sessionLaneKey]*sessionState),
		byStream:       make(map[streamIdentity]map[*activeStream]struct{}),
		starting:       make(map[segcache.SegmentKey]chan struct{}),
		sessionBatches: make(map[sessionStreamKey]*batchTracker),
	}
	if cfg.EventBus != nil {
		s.preemptPubCh = make(chan seekPreemptEvent, 64)
		s.unsubPreempt = cfg.EventBus.Subscribe(bus.TopicSeekPreempt, s.handleSeekPreemptEvent)
		s.wg.Add(1)
		go s.runPreemptPublisher()
	}
	return s, nil
}

// FetchSegment returns the requested CMAF init (-1) or media (>=0) segment,
// serving from segcache when warm, coalescing onto matching in-flight streams,
// advancing sequential streams smoothly, or preempting same-session obsolete
// streams on seek while reusing the session's already-held pool slot.
func (s *Scheduler) FetchSegment(ctx context.Context, rawReq SegmentRequest) ([]byte, error) {
	var (
		chunks [][]byte
		total  int
	)
	_, _, err := s.StreamSegment(ctx, rawReq, func(chunk []byte) error {
		if len(chunk) == 0 {
			return nil
		}
		cp := make([]byte, len(chunk))
		copy(cp, chunk)
		chunks = append(chunks, cp)
		total += len(cp)
		return nil
	})
	if err != nil {
		return nil, err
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

// StreamSegment streams the requested CMAF init (-1) or media (>=0) segment to
// writeChunk as raw fMP4 bytes (stripping any SegmentBundle header with zero
// copy). Warm cache hits invoke writeChunk once with fromCache=true; cold and
// coalesced in-flight requests invoke writeChunk progressively as each
// sub-segment moof+mdat chunk arrives until the segment completes.
func (s *Scheduler) StreamSegment(
	ctx context.Context,
	rawReq SegmentRequest,
	writeChunk func(chunk []byte) error,
) (fromCache bool, totalBytes int, err error) {
	if writeChunk == nil {
		return false, 0, fmt.Errorf("%w: writeChunk callback is required", ErrUnsupportedInput)
	}
	return s.streamSegment(ctx, rawReq, writeChunk, nil)
}

// StreamSegmentFrames streams the requested CMAF init (-1) or media (>=0)
// segment to writePart while preserving verbatim mediaframe.v1 Header metadata
// from both warm segcache SegmentBundle entries and live Rust/worker streams.
func (s *Scheduler) StreamSegmentFrames(
	ctx context.Context,
	rawReq SegmentRequest,
	writePart SegmentPartSink,
) (fromCache bool, totalBytes int, err error) {
	if writePart == nil {
		return false, 0, fmt.Errorf("%w: writePart callback is required", ErrUnsupportedInput)
	}
	return s.streamSegment(ctx, rawReq, nil, writePart)
}

func deliverCachedSegment(segIdx int, data []byte, writeChunk SegmentChunkSink, writePart SegmentPartSink) (int, error) {
	if writePart != nil {
		if parts, payload, ok := mediaframe.DecodeBundle(data); ok {
			wrote := 0
			for _, pm := range parts {
				slice, sok := pm.Slice(payload)
				if !sok || len(slice) == 0 {
					continue
				}
				hdr := mediaframe.Header{
					Version:    mediaframe.Version1,
					Type:       mediaframe.TypePart,
					Flags:      pm.Flags | mediaframe.FlagCached,
					SegIndex:   uint32(max(0, segIdx)),
					PartIndex:  pm.PartIndex,
					StartUS:    pm.StartUS,
					DurationUS: pm.DurationUS,
					PayloadLen: pm.Length,
				}
				if werr := writePart(hdr, slice); werr != nil {
					return wrote, werr
				}
				wrote += len(slice)
			}
			return wrote, nil
		}
		if werr := writePart(mediaframe.Header{}, data); werr != nil {
			return 0, werr
		}
		return len(data), nil
	}
	raw := mediaframe.RawPayload(data)
	if werr := writeChunk(raw); werr != nil {
		return 0, werr
	}
	return len(raw), nil
}

func (s *Scheduler) streamSegment(
	ctx context.Context,
	rawReq SegmentRequest,
	writeChunk SegmentChunkSink,
	writePart SegmentPartSink,
) (fromCache bool, totalBytes int, err error) {
	req, err := rawReq.normalized()
	if err != nil {
		return false, 0, err
	}
	key := req.CacheKey(req.SegmentIndex)
	sKey := streamIdentity{
		assetID:       req.AssetID,
		mediaRevision: req.MediaRevision,
		profileHash:   req.ProfileHash,
		track:         req.Track,
		mode:          req.Mode,
	}

	// Fast path: warm segment hit in shared segcache (zero chunked overhead).
	if data, cerr := s.cache.Get(ctx, key); cerr == nil {
		s.cacheHits.Add(1)
		s.advanceSessionCursorIfMatching(req.SessionID, sKey, req.SegmentIndex)
		s.maybePrefetchNextBatch(req, sKey)
		wrote, werr := deliverCachedSegment(req.SegmentIndex, data, writeChunk, writePart)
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
	for {
		if err := ctx.Err(); err != nil {
			return false, 0, err
		}
		if data, cerr := s.cache.Get(ctx, key); cerr == nil {
			s.cacheHits.Add(1)
			s.advanceSessionCursorIfMatching(req.SessionID, sKey, req.SegmentIndex)
			s.maybePrefetchNextBatch(req, sKey)
			wrote, werr := deliverCachedSegment(req.SegmentIndex, data, writeChunk, writePart)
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

		lane := sessionLaneForTrack(req.Track)
		var sess *sessionState
		if req.SessionID > 0 {
			sess = s.sessions[sessionLaneKey{sessionID: req.SessionID, lane: lane}]
		}

		// 1. In-window sequential playback on the session's existing active stream.
		if sess != nil && sess.stream != nil && sess.stream.streamKey == sKey {
			st := sess.stream
			if st.covers(req.SegmentIndex, s.cfg.MaxForwardSkipSegments) {
				s.mu.Unlock()
				st.advanceCursorIfInWindow(req.SegmentIndex, s.cfg.LookaheadSegments)
				s.maybePrefetchNextBatch(req, sKey)
				wrote, ok, waitErr := s.streamFromActive(ctx, st, key, writeChunk, writePart)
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
				s.mu.Unlock()
				if data, cerr := s.cache.Get(ctx, key); cerr == nil {
					s.cacheHits.Add(1)
					st.advanceCursorIfInWindow(req.SegmentIndex, s.cfg.LookaheadSegments)
					s.maybePrefetchNextBatch(req, sKey)
					wrote, werr := deliverCachedSegment(req.SegmentIndex, data, writeChunk, writePart)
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
			var preemptEv *seekPreemptEvent
			if sess != nil {
				preemptEv = s.retireObsoleteSessionLocked(sess, sKey, req.SegmentIndex)
			}
			s.mu.Unlock()
			if preemptEv != nil {
				s.publishSeekPreempt(*preemptEv)
			}
			s.coalescedWaits.Add(1)
			peer.advanceCursorIfInWindow(req.SegmentIndex, s.cfg.LookaheadSegments)
			wrote, ok, waitErr := s.streamFromActive(ctx, peer, key, writeChunk, writePart)
			if ok {
				return false, wrote, nil
			}
			if ctx.Err() != nil {
				return false, wrote, ctx.Err()
			}
			if wrote > 0 {
				if waitErr != nil {
					return false, wrote, waitErr
				}
				return false, wrote, io.ErrUnexpectedEOF
			}
			// Peer was preempted, failed, or ended before emitting any chunk; retry cleanly.
			_ = waitErr
			continue
		}
		if peerPendingCh := s.findCoveringPendingStartLocked(sKey, req.SegmentIndex, sess); peerPendingCh != nil {
			var preemptEv *seekPreemptEvent
			if sess != nil {
				preemptEv = s.retireObsoleteSessionLocked(sess, sKey, req.SegmentIndex)
			}
			s.mu.Unlock()
			if preemptEv != nil {
				s.publishSeekPreempt(*preemptEv)
			}
			s.coalescedWaits.Add(1)
			select {
			case <-peerPendingCh:
				continue
			case <-ctx.Done():
				return false, 0, ctx.Err()
			}
		}
		if startCh, ok := s.starting[key]; ok {
			var preemptEv *seekPreemptEvent
			if sess != nil {
				preemptEv = s.retireObsoleteSessionLocked(sess, sKey, req.SegmentIndex)
			}
			s.mu.Unlock()
			if preemptEv != nil {
				s.publishSeekPreempt(*preemptEv)
			}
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
				id:      sessID,
				laneKey: lKey,
				genCh:   make(chan struct{}),
			}
			s.sessions[lKey] = sess
		}
		isSeek := sess.stream != nil || sess.pendingCount > 0 || sess.holdsSlot
		applyDebounce := false
		if isSeek && s.cfg.SeekDebounce > 0 {
			now := time.Now()
			if s.cfg.SeekBurstWindow == 0 {
				// Explicit unconditional debounce mode (SeekBurstWindow < 0 configured).
				applyDebounce = true
			} else if !sess.lastSeekAt.IsZero() && now.Sub(sess.lastSeekAt) <= s.cfg.SeekBurstWindow {
				// Rapid back-to-back scrub burst: coalesce via SeekDebounce.
				applyDebounce = true
			}
			sess.lastSeekAt = now
		}
		sess.gen++
		myGen := sess.gen
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		myGenCh := sess.genCh
		sess.pendingCount++

		normalizedStartSeg := req.SegmentIndex
		if normalizedStartSeg < 0 {
			normalizedStartSeg = 0
		}
		if sess.pendingStartCh != nil {
			close(sess.pendingStartCh)
		}
		myPendingStartCh := make(chan struct{})
		sess.pendingStreamKey = sKey
		sess.pendingStartSeg = normalizedStartSeg
		sess.pendingStartCh = myPendingStartCh

		oldStream := sess.stream
		if oldStream != nil {
			if oldStream.markPreempted() {
				oldStream.cancel()
				s.preemptions.Add(1)
			}
		}
		if req.SessionID > 0 {
			s.cancelObsoleteSessionPrefetchesLocked(req.SessionID, sKey, normalizedStartSeg)
		}

		var myStartCh chan struct{}
		if _, exists := s.starting[key]; !exists {
			myStartCh = make(chan struct{})
			s.starting[key] = myStartCh
		}
		s.mu.Unlock()

		// Notify peer nodes immediately (non-blocking) so any obsolete stream
		// for this session on another node is preempted in milliseconds instead
		// of occupying a compute slot until IdleTimeout.
		s.publishSeekPreempt(seekPreemptEvent{
			NodeID:        s.nodeID,
			SessionID:     req.SessionID,
			StreamKey:     sKey.String(),
			TargetSegment: normalizedStartSeg,
			Gen:           myGen,
		})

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
			if sess.pendingStartCh == myPendingStartCh {
				close(sess.pendingStartCh)
				sess.pendingStartCh = nil
			}
			s.maybeReleaseSlotLocked(sess)
			if myStartCh != nil && s.starting[key] == myStartCh {
				delete(s.starting, key)
				close(myStartCh)
				myStartCh = nil
			}
			s.mu.Unlock()
		}

		// Coalesce rapid back-to-back scrub ticks during the adaptive SeekDebounce window.
		// Isolated first seeks start immediately (0ms debounce).
		if applyDebounce {
			timer := time.NewTimer(s.cfg.SeekDebounce)
			select {
			case <-timer.C:
			case <-myGenCh:
				timer.Stop()
				abortPending()
				return false, 0, ErrPreempted
			case <-ctx.Done():
				timer.Stop()
				abortPending()
				return false, 0, ctx.Err()
			}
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

		// Re-check segcache in case another session filled this segment during debounce.
		if data, cerr := s.cache.Get(ctx, key); cerr == nil {
			s.cacheHits.Add(1)
			abortPending()
			wrote, werr := deliverCachedSegment(req.SegmentIndex, data, writeChunk, writePart)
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
		if sess.gen != myGen {
			s.mu.Unlock()
			abortPending()
			return false, 0, ErrPreempted
		}
		needSlot := !sess.holdsSlot
		s.mu.Unlock()

		if needSlot {
			cachedData, peerReady, acquired, acqErr := s.acquireSlotForSegment(ctx, myGenCh, sKey, key)
			if cachedData != nil {
				s.cacheHits.Add(1)
				abortPending()
				s.advanceSessionCursorIfMatching(req.SessionID, sKey, req.SegmentIndex)
				s.maybePrefetchNextBatch(req, sKey)
				wrote, werr := deliverCachedSegment(req.SegmentIndex, cachedData, writeChunk, writePart)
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
			if data, cerr := s.cache.Get(ctx, key); cerr == nil {
				<-s.poolSem
				s.cacheHits.Add(1)
				abortPending()
				s.advanceSessionCursorIfMatching(req.SessionID, sKey, req.SegmentIndex)
				s.maybePrefetchNextBatch(req, sKey)
				wrote, werr := deliverCachedSegment(req.SegmentIndex, data, writeChunk, writePart)
				if werr != nil {
					return true, wrote, werr
				}
				return true, wrote, nil
			}

			s.mu.Lock()
			if s.closed {
				<-s.poolSem
				s.mu.Unlock()
				abortPending()
				return false, 0, ErrSchedulerClosed
			}
			if sess.gen != myGen {
				<-s.poolSem
				s.mu.Unlock()
				abortPending()
				return false, 0, ErrPreempted
			}
			// Re-check covering peers after winning a pool slot so we coalesce
			// instead of starting a duplicate encode.
			if s.findCoveringPeerLocked(sKey, req.SegmentIndex, nil) != nil {
				<-s.poolSem
				s.mu.Unlock()
				abortPending()
				continue
			}
			if sess.holdsSlot {
				<-s.poolSem
			} else {
				sess.holdsSlot = true
			}
			s.mu.Unlock()
		}

		// Launch the new active stream while holding s.mu to transition pendingCount -> stream atomically.
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			abortPending()
			return false, 0, ErrSchedulerClosed
		}
		if sess.gen != myGen {
			s.mu.Unlock()
			abortPending()
			return false, 0, ErrPreempted
		}

		startReq := req
		if startReq.SegmentIndex < 0 {
			startReq.SegmentIndex = 0
		}
		// Snapshot cache hits outside s.mu in a single pass right before launch,
		// then refine against in-flight peers under s.mu without doing I/O under lock.
		var cacheLimit int
		if b := s.defaultBatchSize(); b > 1 {
			s.mu.Unlock()
			cacheLimit = s.probeCacheBoundary(ctx, startReq, startReq.SegmentIndex, b)
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				abortPending()
				return false, 0, ErrSchedulerClosed
			}
			if sess.gen != myGen {
				s.mu.Unlock()
				abortPending()
				return false, 0, ErrPreempted
			}
			if clamped := s.clampBatchAgainstPeersLocked(sKey, startReq.SegmentIndex, cacheLimit); clamped > 0 && clamped < b {
				startReq.MaxBatchSegments = clamped
				s.overlapSaves.Add(int64(b - clamped))
			}
		}
		streamParent := reqid.WithContext(s.baseCtx, reqid.FromContext(ctx))
		st := newActiveStream(streamParent, sess.id, sKey, startReq.SegmentIndex)
		if b := s.effectiveBatchSize(startReq); b > 0 {
			st.batchSize.Store(int32(b))
		}
		sess.stream = st
		sess.pendingCount--
		if sess.pendingStartCh == myPendingStartCh {
			close(sess.pendingStartCh)
			sess.pendingStartCh = nil
		}
		if s.byStream[sKey] == nil {
			s.byStream[sKey] = make(map[*activeStream]struct{})
		}
		s.byStream[sKey][st] = struct{}{}
		s.notifyCacheUpdateLocked()
		if myStartCh != nil && s.starting[key] == myStartCh {
			delete(s.starting, key)
			close(myStartCh)
			myStartCh = nil
		}
		s.wg.Add(1)
		s.mu.Unlock()
		releaseStartSignal()

		go s.runActiveStream(sess, st, startReq)

		wrote, ok, waitErr := s.streamFromActive(ctx, st, key, writeChunk, writePart)
		if ok {
			return false, wrote, nil
		}
		if wrote == 0 && errors.Is(waitErr, ErrPoolBusy) {
			if busyDeadline.IsZero() {
				busyDeadline = time.Now().Add(s.cfg.QueueTimeout)
			}
			if remaining := time.Until(busyDeadline); remaining > 0 {
				wait := min(busyBackoff, remaining)
				notifyCh := s.cacheNotifyCh()
				timer := time.NewTimer(wait)
				select {
				case <-notifyCh:
					timer.Stop()
				case <-timer.C:
				case <-myGenCh:
					timer.Stop()
					return false, 0, ErrPreempted
				case <-ctx.Done():
					timer.Stop()
					return false, 0, ctx.Err()
				case <-s.baseCtx.Done():
					timer.Stop()
					return false, 0, ErrSchedulerClosed
				}
				if busyBackoff < 150*time.Millisecond {
					busyBackoff *= 2
				}
				continue
			}
		}
		if waitErr != nil {
			return false, wrote, waitErr
		}
		return false, wrote, io.ErrUnexpectedEOF
	}
}

// ReleaseSession immediately cancels any active stream, pending seek, or
// background batch prefetch for sessionID, broadcasts a cross-node StopAll
// preemption event over the ephemeral bus so peer Compute Owner nodes also stop
// the session immediately, waits for clean local runner teardown, and returns
// its compute slot.
func (s *Scheduler) ReleaseSession(sessionID int64) {
	if sessionID <= 0 {
		return
	}

	s.mu.Lock()
	s.cancelSessionPrefetchesLocked(sessionID)
	var oldStreams []*activeStream
	for _, lane := range []string{"video", "audio"} {
		sess, ok := s.sessions[sessionLaneKey{sessionID: sessionID, lane: lane}]
		if !ok {
			continue
		}
		sess.gen++
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		if sess.pendingStartCh != nil {
			close(sess.pendingStartCh)
			sess.pendingStartCh = nil
		}
		if sess.stream != nil {
			sess.stream.markPreempted()
			sess.stream.cancel()
			oldStreams = append(oldStreams, sess.stream)
		}
		s.maybeReleaseSlotLocked(sess)
	}
	s.mu.Unlock()

	s.publishSeekPreempt(seekPreemptEvent{
		NodeID:    s.nodeID,
		SessionID: sessionID,
		StopAll:   true,
	})

	for _, oldStream := range oldStreams {
		<-oldStream.done
	}
}

// AcquireDirectSlot reserves one compute slot from the shared hardware/transcode
// pool for a direct non-windowed stream (such as progressive transcoding).
// Callers must invoke the returned release function when the stream ends.
func (s *Scheduler) AcquireDirectSlot(ctx context.Context) (func(), error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrSchedulerClosed
	}
	s.mu.Unlock()

	acquired, err := s.acquireSlot(ctx, nil)
	if !acquired {
		return nil, err
	}

	s.mu.Lock()
	if s.closed {
		<-s.poolSem
		s.mu.Unlock()
		return nil, ErrSchedulerClosed
	}
	s.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			<-s.poolSem
		})
	}
	return release, nil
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
	unsub := s.unsubPreempt
	s.unsubPreempt = nil
	for _, sess := range s.sessions {
		sess.gen++
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		if sess.pendingStartCh != nil {
			close(sess.pendingStartCh)
			sess.pendingStartCh = nil
		}
		if sess.stream != nil {
			sess.stream.cancel()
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
	s.mu.Unlock()

	if unsub != nil {
		unsub()
	}
	s.baseCancel()
	s.wg.Wait()
	return nil
}

func (s *Scheduler) publishSeekPreempt(ev seekPreemptEvent) {
	if s.preemptPubCh == nil || ev.SessionID <= 0 {
		return
	}
	select {
	case s.preemptPubCh <- ev:
	default:
	}
}

func (s *Scheduler) runPreemptPublisher() {
	defer s.wg.Done()
	for {
		select {
		case <-s.baseCtx.Done():
			return
		case ev := <-s.preemptPubCh:
			pubCtx, cancel := context.WithTimeout(s.baseCtx, 2*time.Second)
			_ = s.cfg.EventBus.Publish(pubCtx, bus.TopicSeekPreempt, ev)
			cancel()
		}
	}
}

func (s *Scheduler) handleSeekPreemptEvent(_ context.Context, ev bus.Event) {
	if len(ev.Payload) == 0 {
		return
	}
	var pe seekPreemptEvent
	if err := json.Unmarshal(ev.Payload, &pe); err != nil {
		return
	}
	if pe.SessionID <= 0 || pe.NodeID == "" || pe.NodeID == s.nodeID {
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if pe.StopAll {
		s.cancelSessionPrefetchesLocked(pe.SessionID)
		for _, lane := range []string{"video", "audio"} {
			sess := s.sessions[sessionLaneKey{sessionID: pe.SessionID, lane: lane}]
			if sess == nil {
				continue
			}
			sess.gen++
			close(sess.genCh)
			sess.genCh = make(chan struct{})
			if sess.pendingStartCh != nil {
				close(sess.pendingStartCh)
				sess.pendingStartCh = nil
			}
			if sess.stream != nil {
				if sess.stream.markPreempted() {
					sess.stream.cancel()
					s.preemptions.Add(1)
				}
			}
			s.maybeReleaseSlotLocked(sess)
		}
		s.mu.Unlock()
		return
	}

	s.cancelSessionPrefetchesByKeyLocked(pe.SessionID, pe.StreamKey, pe.TargetSegment)

	sess := s.sessions[sessionLaneKey{sessionID: pe.SessionID, lane: sessionLaneForStreamKey(pe.StreamKey)}]
	if sess == nil {
		s.mu.Unlock()
		return
	}

	preemptStream := false
	if sess.stream != nil {
		if sess.stream.streamKey.String() != pe.StreamKey ||
			!sess.stream.covers(pe.TargetSegment, s.cfg.MaxForwardSkipSegments) {
			preemptStream = true
		}
	}
	preemptPending := false
	if sess.pendingStartCh != nil {
		if sess.pendingStreamKey.String() != pe.StreamKey ||
			(pe.TargetSegment >= 0 && (pe.TargetSegment < sess.pendingStartSeg || pe.TargetSegment > sess.pendingStartSeg+s.cfg.MaxForwardSkipSegments)) {
			preemptPending = true
		}
	}
	if !preemptStream && !preemptPending {
		s.mu.Unlock()
		return
	}

	if preemptPending {
		sess.gen++
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		close(sess.pendingStartCh)
		sess.pendingStartCh = nil
	}
	if preemptStream && sess.stream != nil {
		if sess.stream.markPreempted() {
			sess.stream.cancel()
			s.preemptions.Add(1)
		}
	}
	s.mu.Unlock()
}

// Stats returns a point-in-time snapshot of scheduler utilization and counters.
func (s *Scheduler) Stats() SchedulerStats {
	s.mu.Lock()
	uniqueSessions := make(map[int64]struct{}, len(s.sessions))
	for lk := range s.sessions {
		uniqueSessions[lk.sessionID] = struct{}{}
	}
	activeSessions := len(uniqueSessions)
	activeStreams := 0
	for _, m := range s.byStream {
		activeStreams += len(m)
	}
	usedSlots := len(s.poolSem)
	s.mu.Unlock()

	return SchedulerStats{
		ActiveSessions:  activeSessions,
		ActiveStreams:   activeStreams,
		UsedSlots:       usedSlots,
		MaxSlots:        s.cfg.MaxPoolSlots,
		CacheHits:       s.cacheHits.Load(),
		CoalescedWaits:  s.coalescedWaits.Load(),
		Preemptions:     s.preemptions.Load(),
		PoolBusyRejects: s.poolBusyRejects.Load(),
		OverlapSaves:    s.overlapSaves.Load(),
	}
}

func (s *Scheduler) acquireSlot(ctx context.Context, preemptCh <-chan struct{}) (bool, error) {
	// Fast non-blocking acquire when capacity is immediately available.
	select {
	case s.poolSem <- struct{}{}:
		return true, nil
	default:
	}

	timer := time.NewTimer(s.cfg.QueueTimeout)
	defer timer.Stop()

	select {
	case s.poolSem <- struct{}{}:
		return true, nil
	case <-preemptCh:
		return false, ErrPreempted
	case <-ctx.Done():
		return false, ctx.Err()
	case <-s.baseCtx.Done():
		return false, ErrSchedulerClosed
	case <-timer.C:
		s.poolBusyRejects.Add(1)
		return false, ErrPoolBusy
	}
}

var errBatchComplete = errors.New("compute: short batch complete")

func (s *Scheduler) defaultBatchSize() int {
	if s.cfg.BatchSegments > 0 {
		return s.cfg.BatchSegments
	}
	if br, ok := s.runner.(BatchRunner); ok {
		return br.BatchSize()
	}
	return 0
}

func (s *Scheduler) effectiveBatchSize(req SegmentRequest) int {
	b := s.defaultBatchSize()
	if req.MaxBatchSegments > 0 && (b == 0 || req.MaxBatchSegments < b) {
		return req.MaxBatchSegments
	}
	return b
}

func (s *Scheduler) runActiveStream(sess *sessionState, st *activeStream, req SegmentRequest) {
	defer s.wg.Done()

	runErr := s.runStreamCore(st, req)
	s.finishStream(st, runErr, sess)
}

func (s *Scheduler) runStreamCore(st *activeStream, req SegmentRequest) error {
	if b := s.effectiveBatchSize(req); b > 0 {
		st.batchSize.Store(int32(b))
	}
	runCtx := withBatchModeRecorder(st.ctx, &st.batchSize)

	recordedBatch := false
	emitPart := func(segIdx int, hdr mediaframe.Header, chunk []byte, isFinal bool) error {
		if err := st.ctx.Err(); err != nil {
			return err
		}
		if st.isPreempted() {
			return ErrPreempted
		}

		curBatch := int(st.batchSize.Load())
		if curBatch > 0 && segIdx >= st.startSeg+curBatch {
			return errBatchComplete
		}

		seg, alreadyEmitted := st.getOrCreateInFlight(segIdx)
		if alreadyEmitted {
			return nil
		}

		hasHdr := segIdx >= 0 && hdr.Type == mediaframe.TypePart
		var chunkCopy []byte
		if len(chunk) > 0 {
			chunkCopy = make([]byte, len(chunk))
			copy(chunkCopy, chunk)
		}

		if !isFinal {
			if len(chunkCopy) > 0 {
				seg.mu.Lock()
				seg.parts = append(seg.parts, inFlightPart{hdr: hdr, hasHdr: hasHdr, data: chunkCopy})
				seg.totalSize += len(chunkCopy)
				close(seg.notify)
				seg.notify = make(chan struct{})
				seg.mu.Unlock()
			}
			return nil
		}

		// Final chunk/marker for segIdx: assemble the complete immutable segment
		// (as a self-describing mediaframe.SegmentBundle when verbatim PartMeta
		// headers are present, or raw bytes for init.mp4 / legacy runners),
		// verify the stream was not canceled/preempted, commit ONCE to segcache,
		// then mark complete and wake all progressive subscribers.
		seg.mu.Lock()
		if len(chunkCopy) > 0 {
			seg.parts = append(seg.parts, inFlightPart{hdr: hdr, hasHdr: hasHdr, data: chunkCopy})
			seg.totalSize += len(chunkCopy)
		}
		var completeBytes []byte
		allHaveHdr := segIdx >= 0 && len(seg.parts) > 0
		for _, p := range seg.parts {
			if !p.hasHdr {
				allHaveHdr = false
				break
			}
		}
		if allHaveHdr {
			var bb mediaframe.BundleBuilder
			for _, p := range seg.parts {
				bb.AddPart(p.hdr, p.data)
			}
			completeBytes = bb.Build()
		} else {
			switch len(seg.parts) {
			case 0:
			case 1:
				completeBytes = seg.parts[0].data
			default:
				completeBytes = make([]byte, 0, seg.totalSize)
				for _, p := range seg.parts {
					completeBytes = append(completeBytes, p.data...)
				}
			}
		}
		seg.mu.Unlock()

		if err := st.ctx.Err(); err != nil {
			return err
		}
		if st.isPreempted() {
			return ErrPreempted
		}

		key := req.CacheKey(segIdx)
		if len(completeBytes) > 0 {
			if err := s.cache.Put(context.WithoutCancel(st.ctx), key, completeBytes); err != nil {
				return err
			}
			s.mu.Lock()
			s.notifyCacheUpdateLocked()
			s.mu.Unlock()
		}

		seg.mu.Lock()
		seg.complete = true
		close(seg.notify)
		seg.notify = make(chan struct{})
		seg.mu.Unlock()

		st.recordEmit(segIdx)

		// Init segment does not count toward the media lookahead watermark.
		if segIdx < 0 {
			return nil
		}

		curBatch = int(st.batchSize.Load())
		if curBatch > 0 {
			if !recordedBatch && req.SessionID > 0 {
				recordedBatch = true
				s.mu.Lock()
				s.recordBatchWindowLocked(req.SessionID, st.streamKey, st.startSeg, curBatch)
				s.mu.Unlock()
			}
			// Short-batch mode: stop early if the very next segment in the batch
			// became warm in segcache (e.g. finished by an overlapping peer session)
			// before we reach the batch ceiling.
			if segIdx+1 < st.startSeg+curBatch {
				if _, cerr := s.cache.Get(context.WithoutCancel(st.ctx), req.CacheKey(segIdx+1)); cerr == nil {
					s.overlapSaves.Add(int64((st.startSeg + curBatch) - (segIdx + 1)))
					return errBatchComplete
				}
			}
			// Never stall on lookahead backpressure so the worker completes the
			// batch at full speed and releases its GPU slot immediately.
			return nil
		}

		// Continuous mode: if segIdx+1 is already warm in shared segcache (encoded
		// by an earlier/staggered session), stop cleanly instead of re-encoding
		// already-cached segments.
		if segIdx >= st.startSeg {
			if _, cerr := s.cache.Get(context.WithoutCancel(st.ctx), req.CacheKey(segIdx+1)); cerr == nil {
				s.overlapSaves.Add(1)
				return errBatchComplete
			}
		}

		// Continuous mode: apply backpressure once lookahead watermark (cursor + LookaheadSegments) is reached.
		for {
			if err := st.ctx.Err(); err != nil {
				return err
			}
			if segIdx < st.getCursor()+s.cfg.LookaheadSegments {
				return nil
			}
			if s.cfg.IdleTimeout > 0 {
				timer := time.NewTimer(s.cfg.IdleTimeout)
				select {
				case <-st.ctx.Done():
					timer.Stop()
					return st.ctx.Err()
				case <-st.cursorWake:
					timer.Stop()
				case <-timer.C:
					return ErrStreamIdle
				}
			} else {
				select {
				case <-st.ctx.Done():
					return st.ctx.Err()
				case <-st.cursorWake:
				}
			}
		}
	}

	var runErr error
	if mfRunner, ok := s.runner.(MediaFrameBackendRunner); ok {
		runErr = mfRunner.RunStreamFrames(runCtx, req, emitPart)
	} else if progRunner, ok := s.runner.(ProgressiveBackendRunner); ok {
		runErr = progRunner.RunStreamProgressive(runCtx, req, func(segIdx int, chunk []byte, isFinal bool) error {
			return emitPart(segIdx, mediaframe.Header{}, chunk, isFinal)
		})
	} else {
		runErr = s.runner.RunStream(runCtx, req, func(segIdx int, data []byte) error {
			return emitPart(segIdx, mediaframe.Header{}, data, true)
		})
	}
	if errors.Is(runErr, errBatchComplete) {
		return nil
	}
	return runErr
}

func (s *Scheduler) finishStream(st *activeStream, runErr error, sess *sessionState) {
	st.mu.Lock()
	st.err = runErr
	finalSegErr := runErr
	if st.preempted {
		finalSegErr = ErrPreempted
	}
	for idx, seg := range st.inFlight {
		seg.mu.Lock()
		if !seg.complete && seg.err == nil {
			if finalSegErr != nil && !errors.Is(finalSegErr, context.Canceled) {
				seg.err = finalSegErr
			}
			close(seg.notify)
			seg.notify = make(chan struct{})
		}
		seg.mu.Unlock()
		delete(st.inFlight, idx)
	}
	st.mu.Unlock()
	st.cancel()

	// Detach stream and release slot BEFORE closing st.done so callers waiting on
	// st.done (preemption, ReleaseSession, Close) observe updated slot ownership.
	s.mu.Lock()
	if m := s.byStream[st.streamKey]; m != nil {
		delete(m, st)
		if len(m) == 0 {
			delete(s.byStream, st.streamKey)
		}
	}
	if sess != nil {
		if sess.stream == st {
			sess.stream = nil
		}
		s.maybeReleaseSlotLocked(sess)
	}
	s.mu.Unlock()

	close(st.done)
}

func (s *Scheduler) recordBatchWindowLocked(sessionID int64, sKey streamIdentity, batchStart, batchLen int) {
	if sessionID <= 0 || batchLen <= 0 || s.closed {
		return
	}
	k := sessionStreamKey{sessionID: sessionID, streamKey: sKey}
	bt := s.sessionBatches[k]
	if bt == nil {
		if len(s.sessionBatches) >= maxSessionBatchTrackers {
			for evictKey, evictBT := range s.sessionBatches {
				if len(evictBT.cancels) == 0 {
					delete(s.sessionBatches, evictKey)
					break
				}
			}
		}
		bt = &batchTracker{
			batchStart:      batchStart,
			batchLen:        batchLen,
			prefetchedStart: -1,
			cancels:         make(map[uint64]context.CancelFunc),
		}
		s.sessionBatches[k] = bt
		return
	}
	if batchStart != bt.batchStart {
		// Only overwrite batchStart when advancing to a non-prefetched cold/seek batch,
		// not when a background prefetch records its own window ahead of current playback.
		if bt.prefetchedStart != batchStart {
			bt.batchStart = batchStart
			bt.prefetchedStart = -1
		}
	}
	bt.batchLen = batchLen
}

func (s *Scheduler) cancelSessionPrefetchesLocked(sessionID int64) {
	if sessionID <= 0 {
		return
	}
	for k, bt := range s.sessionBatches {
		if k.sessionID != sessionID {
			continue
		}
		for _, cancelFn := range bt.cancels {
			cancelFn()
		}
		delete(s.sessionBatches, k)
	}
}

func (s *Scheduler) cancelObsoleteSessionPrefetchesLocked(sessionID int64, sKey streamIdentity, targetSeg int) {
	if sessionID <= 0 {
		return
	}
	for k, bt := range s.sessionBatches {
		if k.sessionID != sessionID {
			continue
		}
		if k.streamKey == sKey && targetSeg >= bt.batchStart && targetSeg < bt.batchStart+2*bt.batchLen {
			continue
		}
		for _, cancelFn := range bt.cancels {
			cancelFn()
		}
		delete(s.sessionBatches, k)
	}
}

func (s *Scheduler) cancelSessionPrefetchesByKeyLocked(sessionID int64, streamKeyStr string, targetSeg int) {
	if sessionID <= 0 {
		return
	}
	for k, bt := range s.sessionBatches {
		if k.sessionID != sessionID {
			continue
		}
		if k.streamKey.String() == streamKeyStr && targetSeg >= bt.batchStart && targetSeg < bt.batchStart+2*bt.batchLen {
			continue
		}
		for _, cancelFn := range bt.cancels {
			cancelFn()
		}
		delete(s.sessionBatches, k)
	}
}

func (s *Scheduler) maybePrefetchNextBatch(req SegmentRequest, sKey streamIdentity) {
	if req.SessionID <= 0 || req.SegmentIndex < 0 {
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	k := sessionStreamKey{sessionID: req.SessionID, streamKey: sKey}
	bt := s.sessionBatches[k]
	if bt == nil {
		bLen := s.defaultBatchSize()
		if bLen <= 0 {
			s.mu.Unlock()
			return
		}
		bt = &batchTracker{
			batchStart:      (req.SegmentIndex / bLen) * bLen,
			batchLen:        bLen,
			prefetchedStart: -1,
			cancels:         make(map[uint64]context.CancelFunc),
		}
		s.sessionBatches[k] = bt
	}
	batchLen := bt.batchLen
	if batchLen <= 0 {
		s.mu.Unlock()
		return
	}

	if req.SegmentIndex < bt.batchStart {
		// Backward seek into cached history: re-anchor tracker and cancel obsolete forward prefetches.
		for id, cancelFn := range bt.cancels {
			cancelFn()
			delete(bt.cancels, id)
		}
		bt.batchStart = req.SegmentIndex
		bt.prefetchedStart = -1
	} else if req.SegmentIndex >= bt.batchStart+batchLen {
		if req.SegmentIndex < bt.batchStart+2*batchLen {
			bt.batchStart += batchLen
		} else {
			for id, cancelFn := range bt.cancels {
				cancelFn()
				delete(bt.cancels, id)
			}
			bt.batchStart = req.SegmentIndex
			bt.prefetchedStart = -1
		}
	}

	watermark := bt.batchStart + batchLen/2
	if req.SegmentIndex < watermark {
		s.mu.Unlock()
		return
	}

	nextStart := bt.batchStart + batchLen
	windowEnd := nextStart + batchLen
	if req.Mode == ModeAudioCMAF && len(req.SegmentSchedule) > 0 && windowEnd > len(req.SegmentSchedule) {
		windowEnd = len(req.SegmentSchedule)
	}
	if req.TotalDurationMS > 0 && req.GridDurationMS > 0 {
		totalSegs := int((req.TotalDurationMS + req.GridDurationMS - 1) / req.GridDurationMS)
		if windowEnd > totalSegs {
			windowEnd = totalSegs
		}
	}
	if nextStart >= windowEnd {
		s.mu.Unlock()
		return
	}

	// Advance nextStart past any prefix of the next batch window that is already
	// warm in shared segcache so staggered sessions prefetch only the uncached gap
	// instead of abandoning prefetch or re-encoding warm segments.
	s.mu.Unlock()
	for nextStart < windowEnd {
		if _, cerr := s.cache.Get(s.baseCtx, req.CacheKey(nextStart)); cerr != nil {
			break
		}
		nextStart++
	}
	if nextStart >= windowEnd {
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	bt = s.sessionBatches[k]
	if bt == nil || bt.prefetchedStart == nextStart {
		s.mu.Unlock()
		return
	}
	nextKey := req.CacheKey(nextStart)
	if s.findCoveringPeerLocked(sKey, nextStart, nil) != nil ||
		s.findCoveringPendingStartLocked(sKey, nextStart, nil) != nil {
		bt.prefetchedStart = nextStart
		s.mu.Unlock()
		return
	}
	if _, starting := s.starting[nextKey]; starting {
		bt.prefetchedStart = nextStart
		s.mu.Unlock()
		return
	}

	pfCtx, pfCancel := context.WithCancel(s.baseCtx)
	s.prefetchSeq++
	pfID := s.prefetchSeq
	bt.prefetchedStart = nextStart
	bt.cancels[pfID] = pfCancel
	s.mu.Unlock()

	cleanupPrefetch := func(resetMark bool) {
		pfCancel()
		s.mu.Lock()
		if curBT := s.sessionBatches[k]; curBT != nil {
			delete(curBT.cancels, pfID)
			if resetMark && curBT.prefetchedStart == nextStart {
				curBT.prefetchedStart = -1
			}
		}
		s.mu.Unlock()
	}

	// Re-check cache right before taking a prefetch permit.
	if _, err := s.cache.Get(pfCtx, nextKey); err == nil {
		cleanupPrefetch(false)
		return
	}

	select {
	case s.prefetchSem <- struct{}{}:
	default:
		cleanupPrefetch(true)
		return
	}

	prefetchReq := cloneRequestForSegment(req, nextStart)

	s.wg.Add(1)
	go func() {
		defer func() {
			<-s.prefetchSem
			cleanupPrefetch(false)
			s.wg.Done()
		}()

		if !s.acquirePrefetchSlot() {
			s.mu.Lock()
			if curBT := s.sessionBatches[k]; curBT != nil && curBT.prefetchedStart == nextStart {
				curBT.prefetchedStart = -1
			}
			s.mu.Unlock()
			return
		}
		slotReleased := false
		releaseSlot := func() {
			if !slotReleased {
				slotReleased = true
				<-s.poolSem
			}
		}
		defer releaseSlot()

		// Re-check cache and active streams after acquiring slot to avoid duplicate work.
		if _, cerr := s.cache.Get(pfCtx, nextKey); cerr == nil {
			return
		}
		pfCacheLimit := s.defaultBatchSize()
		if pfCacheLimit > 1 {
			pfCacheLimit = s.probeCacheBoundary(pfCtx, prefetchReq, nextStart, pfCacheLimit)
		}

		s.mu.Lock()
		if s.closed || pfCtx.Err() != nil || s.findCoveringPeerLocked(sKey, nextStart, nil) != nil {
			s.mu.Unlock()
			return
		}
		if b := s.defaultBatchSize(); b > 1 {
			if clamped := s.clampBatchAgainstPeersLocked(sKey, nextStart, pfCacheLimit); clamped > 0 && clamped < b {
				prefetchReq.MaxBatchSegments = clamped
				s.overlapSaves.Add(int64(b - clamped))
			}
		}
		st := newActiveStream(pfCtx, req.SessionID, sKey, nextStart)
		if b := s.effectiveBatchSize(prefetchReq); b > 0 {
			st.batchSize.Store(int32(b))
		}
		if s.byStream[sKey] == nil {
			s.byStream[sKey] = make(map[*activeStream]struct{})
		}
		s.byStream[sKey][st] = struct{}{}
		s.notifyCacheUpdateLocked()
		s.mu.Unlock()

		runErr := s.runStreamCore(st, prefetchReq)
		// Release compute slot BEFORE closing st.done so callers observe updated slot usage.
		releaseSlot()
		s.finishStream(st, runErr, nil)
	}()
}

func cloneRequestForSegment(req SegmentRequest, targetSeg int) SegmentRequest {
	cp := req
	cp.MaxBatchSegments = 0
	origSeg := req.SegmentIndex
	if origSeg < 0 {
		origSeg = 0
	}
	cp.SegmentIndex = targetSeg
	deltaMS := int64(targetSeg-origSeg) * cp.GridDurationMS
	if cp.WindowSpec != nil {
		ws := *cp.WindowSpec
		if ws.StartMS > 0 {
			ws.StartMS = max(int64(0), ws.StartMS+deltaMS)
		} else {
			ws.StartMS = int64(targetSeg) * cp.GridDurationMS
		}
		cp.WindowSpec = &ws
	}
	if cp.AudioSpec != nil {
		as := *cp.AudioSpec
		if len(cp.SegmentSchedule) > targetSeg {
			as.StartMS = cp.SegmentSchedule[targetSeg].StartMS
		} else if as.StartMS > 0 {
			as.StartMS = max(int64(0), as.StartMS+deltaMS)
		} else {
			as.StartMS = int64(targetSeg) * cp.GridDurationMS
		}
		cp.AudioSpec = &as
	}
	return cp
}

func deliverInFlightPart(p inFlightPart, writeChunk SegmentChunkSink, writePart SegmentPartSink) error {
	if writePart != nil {
		if p.hasHdr {
			return writePart(p.hdr, p.data)
		}
		return writePart(mediaframe.Header{}, p.data)
	}
	return writeChunk(p.data)
}

func (s *Scheduler) streamFromActive(
	ctx context.Context,
	st *activeStream,
	key segcache.SegmentKey,
	writeChunk SegmentChunkSink,
	writePart SegmentPartSink,
) (wroteBytes int, ok bool, err error) {
	seg, alreadyEmitted := st.getOrCreateInFlight(key.Index)
	if alreadyEmitted {
		if data, cerr := s.cache.Get(ctx, key); cerr == nil {
			wrote, werr := deliverCachedSegment(key.Index, data, writeChunk, writePart)
			if werr != nil {
				return wrote, false, werr
			}
			return wrote, true, nil
		}
		return 0, false, nil
	}

	nextIdx := 0
	for {
		seg.mu.Lock()
		var pending []inFlightPart
		if nextIdx < len(seg.parts) {
			pending = append(pending, seg.parts[nextIdx:]...)
			nextIdx = len(seg.parts)
		}
		complete := seg.complete
		segErr := seg.err
		notify := seg.notify
		seg.mu.Unlock()

		for _, part := range pending {
			if len(part.data) == 0 {
				continue
			}
			if werr := deliverInFlightPart(part, writeChunk, writePart); werr != nil {
				return wroteBytes, false, werr
			}
			wroteBytes += len(part.data)
		}

		if complete {
			return wroteBytes, true, nil
		}
		if segErr != nil {
			return wroteBytes, false, segErr
		}

		select {
		case <-ctx.Done():
			return wroteBytes, false, ctx.Err()
		case <-notify:
		case <-st.done:
			seg.mu.Lock()
			var tail []inFlightPart
			if nextIdx < len(seg.parts) {
				tail = append(tail, seg.parts[nextIdx:]...)
				nextIdx = len(seg.parts)
			}
			complete = seg.complete
			segErr = seg.err
			seg.mu.Unlock()

			for _, part := range tail {
				if len(part.data) == 0 {
					continue
				}
				if werr := deliverInFlightPart(part, writeChunk, writePart); werr != nil {
					return wroteBytes, false, werr
				}
				wroteBytes += len(part.data)
			}
			if complete {
				return wroteBytes, true, nil
			}
			if wroteBytes == 0 {
				if data, cerr := s.cache.Get(ctx, key); cerr == nil {
					wrote, werr := deliverCachedSegment(key.Index, data, writeChunk, writePart)
					if werr != nil {
						return wrote, false, werr
					}
					return wrote, true, nil
				}
			}
			if segErr != nil {
				return wroteBytes, false, segErr
			}
			st.mu.Lock()
			preempted := st.preempted
			streamErr := st.err
			st.mu.Unlock()
			if preempted {
				return wroteBytes, false, ErrPreempted
			}
			if streamErr != nil && !errors.Is(streamErr, context.Canceled) {
				return wroteBytes, false, streamErr
			}
			if wroteBytes > 0 {
				return wroteBytes, false, io.ErrUnexpectedEOF
			}
			return 0, false, nil
		}
	}
}

func (s *Scheduler) advanceSessionCursorIfMatching(sessionID int64, sKey streamIdentity, segIdx int) {
	if sessionID <= 0 || segIdx < 0 {
		return
	}
	s.mu.Lock()
	sess := s.sessions[sessionLaneKey{sessionID: sessionID, lane: sessionLaneForTrack(sKey.track)}]
	if sess == nil || sess.stream == nil || sess.stream.streamKey != sKey {
		s.mu.Unlock()
		return
	}
	st := sess.stream
	if !st.advanceCursorIfInWindow(segIdx, s.cfg.LookaheadSegments) {
		// Session sought outside the active stream's sequential window into cached
		// segments; cancel/retire the obsolete stream cleanly rather than waking
		// it to encode wasted intermediate segments.
		if st.markPreempted() {
			st.cancel()
			s.preemptions.Add(1)
		}
	}
	s.mu.Unlock()
}

// retireObsoleteSessionLocked cancels any obsolete active stream or pending
// seek owned by sess before coalescing onto a peer's in-flight computation.
// Caller must hold s.mu.
func (s *Scheduler) retireObsoleteSessionLocked(sess *sessionState, targetKey streamIdentity, targetSeg int) *seekPreemptEvent {
	if sess == nil {
		return nil
	}
	retired := sess.stream != nil || sess.pendingCount > 0 || sess.pendingStartCh != nil
	if retired {
		sess.gen++
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		if sess.pendingStartCh != nil {
			close(sess.pendingStartCh)
			sess.pendingStartCh = nil
		}
		if sess.stream != nil {
			if sess.stream.markPreempted() {
				sess.stream.cancel()
				s.preemptions.Add(1)
			}
		}
	}
	s.maybeReleaseSlotLocked(sess)
	if !retired || sess.id <= 0 {
		return nil
	}
	normSeg := targetSeg
	if normSeg < 0 {
		normSeg = 0
	}
	return &seekPreemptEvent{
		NodeID:        s.nodeID,
		SessionID:     sess.id,
		StreamKey:     targetKey.String(),
		TargetSegment: normSeg,
		Gen:           sess.gen,
	}
}

func (s *Scheduler) notifyCacheUpdateLocked() {
	if s.cacheNotify != nil {
		close(s.cacheNotify)
		s.cacheNotify = make(chan struct{})
	}
}

func (s *Scheduler) cacheNotifyCh() <-chan struct{} {
	s.mu.Lock()
	ch := s.cacheNotify
	s.mu.Unlock()
	return ch
}

// acquireSlotForSegment acquires a pool slot while waking immediately if any
// peer fills key into segcache or starts a covering stream on sKey, avoiding
// unnecessary slot contention and 503 rejections during high-fanout bursts.
func (s *Scheduler) acquireSlotForSegment(
	ctx context.Context,
	preemptCh <-chan struct{},
	sKey streamIdentity,
	key segcache.SegmentKey,
) (cachedData []byte, peerReady bool, acquired bool, err error) {
	select {
	case s.poolSem <- struct{}{}:
		return nil, false, true, nil
	default:
	}

	s.fgWaiters.Add(1)
	defer s.fgWaiters.Add(-1)

	timer := time.NewTimer(s.cfg.QueueTimeout)
	defer timer.Stop()

	for {
		notifyCh := s.cacheNotifyCh()
		if data, cerr := s.cache.Get(ctx, key); cerr == nil {
			return data, false, false, nil
		}
		s.mu.Lock()
		hasPeer := !s.closed && s.findCoveringPeerLocked(sKey, key.Index, nil) != nil
		s.mu.Unlock()
		if hasPeer {
			return nil, true, false, nil
		}

		select {
		case s.poolSem <- struct{}{}:
			return nil, false, true, nil
		case <-notifyCh:
			continue
		case <-preemptCh:
			return nil, false, false, ErrPreempted
		case <-ctx.Done():
			return nil, false, false, ctx.Err()
		case <-s.baseCtx.Done():
			return nil, false, false, ErrSchedulerClosed
		case <-timer.C:
			if data, cerr := s.cache.Get(ctx, key); cerr == nil {
				return data, false, false, nil
			}
			s.poolBusyRejects.Add(1)
			return nil, false, false, ErrPoolBusy
		}
	}
}

func (s *Scheduler) acquirePrefetchSlot() bool {
	if s.fgWaiters.Load() > 0 {
		return false
	}
	select {
	case s.poolSem <- struct{}{}:
		if s.fgWaiters.Load() > 0 {
			<-s.poolSem
			return false
		}
		return true
	default:
		return false
	}
}

func (s *Scheduler) crossSessionForwardSkip() int {
	if b := s.defaultBatchSize(); b > 1 {
		return max(s.cfg.MaxForwardSkipSegments, b-1)
	}
	return max(s.cfg.MaxForwardSkipSegments, min(s.cfg.LookaheadSegments, 3))
}

func (s *Scheduler) findCoveringPeerLocked(sKey streamIdentity, segIdx int, exclude *activeStream) *activeStream {
	maxSkip := s.crossSessionForwardSkip()
	streams := s.byStream[sKey]
	for st := range streams {
		if st == exclude {
			continue
		}
		if st.covers(segIdx, maxSkip) {
			return st
		}
	}
	return nil
}

func (s *Scheduler) findCoveringPendingStartLocked(sKey streamIdentity, segIdx int, exclude *sessionState) chan struct{} {
	maxSkip := s.crossSessionForwardSkip()
	for _, peerSess := range s.sessions {
		if peerSess == exclude || peerSess.pendingStartCh == nil {
			continue
		}
		if pendingStartCovers(peerSess.pendingStreamKey, peerSess.pendingStartSeg, sKey, segIdx, maxSkip) {
			return peerSess.pendingStartCh
		}
	}
	return nil
}

// probeCacheBoundary scans [startSeg+1 .. startSeg+defaultBatch-1] in segcache
// without holding s.mu and returns the offset of the first already-warm segment
// (or defaultBatch if none are cached).
func (s *Scheduler) probeCacheBoundary(
	ctx context.Context,
	req SegmentRequest,
	startSeg int,
	defaultBatch int,
) int {
	for k := 1; k < defaultBatch; k++ {
		if _, err := s.cache.Get(ctx, req.CacheKey(startSeg+k)); err == nil {
			return k
		}
	}
	return defaultBatch
}

// clampBatchAgainstPeersLocked further clamps limit at the first segment already
// covered by an in-flight peer stream on sKey. Caller holds s.mu.
func (s *Scheduler) clampBatchAgainstPeersLocked(sKey streamIdentity, startSeg int, limit int) int {
	for k := 1; k < limit; k++ {
		target := startSeg + k
		for st := range s.byStream[sKey] {
			if st.covers(target, s.cfg.MaxForwardSkipSegments) {
				return k
			}
		}
	}
	return limit
}

// maybeReleaseSlotLocked returns the session's compute slot to poolSem only when
// neither an active stream nor any pending seek/start goroutine remains.
// Caller must hold s.mu.
func (s *Scheduler) maybeReleaseSlotLocked(sess *sessionState) {
	if sess.stream == nil && sess.pendingCount == 0 {
		if sess.holdsSlot {
			sess.holdsSlot = false
			<-s.poolSem
		}
		if s.sessions[sess.laneKey] == sess {
			delete(s.sessions, sess.laneKey)
		}
	}
}
