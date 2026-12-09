package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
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
	defaultQueueTimeout            = 2 * time.Second
	defaultSeekDebounce            = 100 * time.Millisecond
	defaultLookaheadSegments       = 6 // 24s lookahead on a 4s deterministic grid
	defaultIdleTimeout             = 30 * time.Second
)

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

	// SourceRangeURL optionally carries a scoped read-only HTTP Range fallback ticket
	// for ~5% exotic containers dispatched to remote workers.
	SourceRangeURL string

	// SegmentSchedule optionally provides exact natural-GOP [StartMS, EndMS)
	// boundaries per segment index. When non-empty in ModeAudioCMAF, runners
	// anchor to SegmentSchedule[startSeg].StartMS and align audio fragments to
	// exact Tier 1 video segment boundaries.
	SegmentSchedule []cmaf.SegmentSpec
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

// BackendRunner executes a continuous CMAF transcode stream (either via local
// FFmpeg or a remote goby-worker) and invokes emit for each init (-1) and media
// (>=0) segment. Blocking inside emit applies stdout/TCP backpressure so FFmpeg
// pauses at ~0% CPU when lookahead reaches the configured watermark.
type BackendRunner interface {
	RunStream(ctx context.Context, req SegmentRequest, emit func(segIndex int, data []byte) error) error
}

// SchedulerConfig configures capacity governance, seek debouncing,
// lookahead backpressure, and optional cross-node seek preemption for Scheduler.
type SchedulerConfig struct {
	MaxPoolSlots      int           // defaults to 8
	QueueTimeout      time.Duration // defaults to 2s
	SeekDebounce      time.Duration // defaults to 100ms; negative disables debounce
	LookaheadSegments int           // defaults to 6 (24s on 4s grid)
	IdleTimeout       time.Duration // defaults to 30s; negative disables idle expiry
	EventBus          bus.Bus       // optional cross-node event bus for bus.TopicSeekPreempt
	NodeID            string        // local node identifier to ignore self-originated seek.preempt events
}

type seekPreemptEvent struct {
	NodeID        string `json:"node_id"`
	SessionID     int64  `json:"session_id"`
	StreamKey     string `json:"stream_key"`
	TargetSegment int    `json:"target_segment"`
	Gen           uint64 `json:"gen"`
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
	emitted    map[int]struct{}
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
		emitCh:     make(chan struct{}),
		cursorWake: make(chan struct{}, 1),
	}
}

func (st *activeStream) getCursor() int {
	st.mu.Lock()
	c := st.cursor
	st.mu.Unlock()
	return c
}

func (st *activeStream) advanceCursor(segIdx int) {
	if segIdx < 0 {
		return
	}
	st.mu.Lock()
	if segIdx > st.cursor {
		st.cursor = segIdx
	}
	st.mu.Unlock()
	select {
	case st.cursorWake <- struct{}{}:
	default:
	}
}

func (st *activeStream) recordEmit(segIdx int) {
	st.mu.Lock()
	st.emitted[segIdx] = struct{}{}
	if segIdx >= 0 && (!st.hasMedia || segIdx > st.maxEmitted) {
		st.hasMedia = true
		st.maxEmitted = segIdx
	}
	close(st.emitCh)
	st.emitCh = make(chan struct{})
	st.mu.Unlock()
}

func (st *activeStream) markPreempted() {
	st.mu.Lock()
	st.preempted = true
	st.mu.Unlock()
}

func (st *activeStream) hasEmitted(segIdx int) bool {
	st.mu.Lock()
	_, ok := st.emitted[segIdx]
	st.mu.Unlock()
	return ok
}

func (st *activeStream) covers(segIdx int, lookahead int) bool {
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
	// If the stream already passed segIdx and it was evicted from segcache,
	// a forward stream cannot re-emit it.
	if st.hasMedia && segIdx <= st.maxEmitted {
		return false
	}
	high := st.cursor
	if st.hasMedia && st.maxEmitted > high {
		high = st.maxEmitted
	}
	return segIdx <= high+lookahead
}

func pendingStartCovers(pendingKey streamIdentity, pendingStartSeg int, reqKey streamIdentity, reqSegIdx int, lookahead int) bool {
	if pendingKey != reqKey {
		return false
	}
	if reqSegIdx == -1 {
		// Every newly launched stream emits init.mp4 (-1) first regardless of startSeg.
		return true
	}
	return reqSegIdx >= pendingStartSeg && reqSegIdx <= pendingStartSeg+lookahead
}

type sessionState struct {
	id           int64
	holdsSlot    bool
	gen          uint64
	genCh        chan struct{}
	pendingCount int
	stream       *activeStream

	// In-flight start tracking so concurrent cold-start requests for the same
	// session and stream (e.g., init.mp4 + seg/0.m4s) coalesce instead of
	// preempting each other.
	pendingStreamKey streamIdentity
	pendingStartSeg  int
	pendingStartCh   chan struct{}
}

// Scheduler coordinates windowed CMAF transcoding across sessions with:
//   - shared segcache.Store reuse and cross-user in-flight coalescing,
//   - continuous sequential streaming paused at the lookahead watermark via emit backpressure,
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
	preemptPubCh chan seekPreemptEvent

	mu           sync.Mutex
	closed       bool
	unsubPreempt func()
	sessions     map[int64]*sessionState
	byStream     map[streamIdentity]map[*activeStream]struct{}
	starting     map[segcache.SegmentKey]chan struct{}

	wg sync.WaitGroup

	cacheHits       atomic.Int64
	coalescedWaits  atomic.Int64
	preemptions     atomic.Int64
	poolBusyRejects atomic.Int64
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
	if cfg.LookaheadSegments <= 0 {
		cfg.LookaheadSegments = defaultLookaheadSegments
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
	s := &Scheduler{
		runner:     runner,
		cache:      cache,
		cfg:        cfg,
		nodeID:     nodeID,
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
		poolSem:    make(chan struct{}, cfg.MaxPoolSlots),
		sessions:   make(map[int64]*sessionState),
		byStream:   make(map[streamIdentity]map[*activeStream]struct{}),
		starting:   make(map[segcache.SegmentKey]chan struct{}),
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
	req, err := rawReq.normalized()
	if err != nil {
		return nil, err
	}
	key := req.CacheKey(req.SegmentIndex)
	sKey := streamIdentity{
		assetID:       req.AssetID,
		mediaRevision: req.MediaRevision,
		profileHash:   req.ProfileHash,
		track:         req.Track,
		mode:          req.Mode,
	}

	// Fast path: warm segment hit in shared segcache.
	if data, err := s.cache.Get(ctx, key); err == nil {
		s.cacheHits.Add(1)
		s.advanceSessionCursorIfMatching(req.SessionID, sKey, req.SegmentIndex)
		return data, nil
	}

	var checkedEvictedStream *activeStream
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if data, err := s.cache.Get(ctx, key); err == nil {
			s.cacheHits.Add(1)
			s.advanceSessionCursorIfMatching(req.SessionID, sKey, req.SegmentIndex)
			return data, nil
		}

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, ErrSchedulerClosed
		}

		sess := s.sessions[req.SessionID]

		// 1. In-window sequential playback on the session's existing active stream.
		if sess != nil && sess.stream != nil && sess.stream.streamKey == sKey {
			st := sess.stream
			if st.covers(req.SegmentIndex, s.cfg.LookaheadSegments) {
				s.mu.Unlock()
				st.advanceCursor(req.SegmentIndex)
				data, ok, waitErr := s.waitForSegment(ctx, st, key)
				if ok {
					return data, nil
				}
				if waitErr != nil {
					return nil, waitErr
				}
				// Stream ended cleanly before producing key; re-check cache or restart.
				continue
			}
			// Guard against the race where st emitted key into segcache after our
			// pre-lock cache check and before we acquired s.mu.
			if st != checkedEvictedStream && st.hasEmitted(req.SegmentIndex) {
				s.mu.Unlock()
				if data, err := s.cache.Get(ctx, key); err == nil {
					s.cacheHits.Add(1)
					st.advanceCursor(req.SegmentIndex)
					return data, nil
				}
				checkedEvictedStream = st
				continue
			}
		}

		// 1b. Same-session cold-start / in-flight start coalescing: if this session
		// already has a stream start in flight for the same streamKey whose output
		// window covers req.SegmentIndex (e.g., concurrent init.mp4 + seg/0.m4s),
		// wait for that start to launch instead of preempting it.
		if sess != nil && sess.pendingStartCh != nil && pendingStartCovers(sess.pendingStreamKey, sess.pendingStartSeg, sKey, req.SegmentIndex, s.cfg.LookaheadSegments) {
			waitCh := sess.pendingStartCh
			s.mu.Unlock()
			s.coalescedWaits.Add(1)
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		// 2. Cross-user coalescing: reuse another active session's in-flight stream
		// covering this exact segment when this session does not already own a slot.
		if sess == nil || (!sess.holdsSlot && sess.stream == nil && sess.pendingCount == 0) {
			if peer := s.findCoveringPeerLocked(sKey, req.SegmentIndex); peer != nil {
				s.mu.Unlock()
				s.coalescedWaits.Add(1)
				peer.advanceCursor(req.SegmentIndex)
				data, ok, waitErr := s.waitForSegment(ctx, peer, key)
				if ok {
					return data, nil
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				// Peer was preempted, failed, or ended before our segment; retry cleanly.
				_ = waitErr
				continue
			}
			if startCh, ok := s.starting[key]; ok {
				s.mu.Unlock()
				s.coalescedWaits.Add(1)
				select {
				case <-startCh:
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}

		// 3. Cold start or same-session seek preemption.
		if sess == nil {
			sess = &sessionState{
				id:    req.SessionID,
				genCh: make(chan struct{}),
			}
			s.sessions[req.SessionID] = sess
		}
		isSeek := sess.stream != nil || sess.pendingCount > 0 || sess.holdsSlot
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
			oldStream.markPreempted()
			oldStream.cancel()
			s.preemptions.Add(1)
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

		// Coalesce rapid scrub ticks during the SeekDebounce window.
		if isSeek && s.cfg.SeekDebounce > 0 {
			timer := time.NewTimer(s.cfg.SeekDebounce)
			select {
			case <-timer.C:
			case <-myGenCh:
				timer.Stop()
				abortPending()
				return nil, ErrPreempted
			case <-ctx.Done():
				timer.Stop()
				abortPending()
				return nil, ctx.Err()
			}
		}

		// Wait cleanly for any preempted stream's FFmpeg/worker teardown so there are
		// zero overlapping processes for this session.
		if oldStream != nil {
			select {
			case <-oldStream.done:
			case <-myGenCh:
				abortPending()
				return nil, ErrPreempted
			case <-ctx.Done():
				abortPending()
				return nil, ctx.Err()
			}
		}

		// Re-check segcache in case another session filled this segment during debounce.
		if data, err := s.cache.Get(ctx, key); err == nil {
			s.cacheHits.Add(1)
			abortPending()
			return data, nil
		}

		// Determine whether this session must acquire a new global pool slot or can
		// reuse its already-held slot (zero 429 / ErrPoolBusy on same-session seek!).
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			abortPending()
			return nil, ErrSchedulerClosed
		}
		if sess.gen != myGen {
			s.mu.Unlock()
			abortPending()
			return nil, ErrPreempted
		}
		needSlot := !sess.holdsSlot
		s.mu.Unlock()

		if needSlot {
			acquired, acqErr := s.acquireSlot(ctx, myGenCh)
			if !acquired {
				abortPending()
				return nil, acqErr
			}

			s.mu.Lock()
			if s.closed {
				<-s.poolSem
				s.mu.Unlock()
				abortPending()
				return nil, ErrSchedulerClosed
			}
			if sess.gen != myGen {
				<-s.poolSem
				s.mu.Unlock()
				abortPending()
				return nil, ErrPreempted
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
			return nil, ErrSchedulerClosed
		}
		if sess.gen != myGen {
			s.mu.Unlock()
			abortPending()
			return nil, ErrPreempted
		}

		startReq := req
		if startReq.SegmentIndex < 0 {
			startReq.SegmentIndex = 0
		}
		st := newActiveStream(s.baseCtx, req.SessionID, sKey, startReq.SegmentIndex)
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
		if myStartCh != nil && s.starting[key] == myStartCh {
			delete(s.starting, key)
			close(myStartCh)
			myStartCh = nil
		}
		s.wg.Add(1)
		s.mu.Unlock()
		releaseStartSignal()

		go s.runActiveStream(sess, st, startReq)

		data, ok, waitErr := s.waitForSegment(ctx, st, key)
		if ok {
			return data, nil
		}
		if waitErr != nil {
			return nil, waitErr
		}
		return nil, io.ErrUnexpectedEOF
	}
}

// ReleaseSession immediately cancels any active stream or pending seek for
// sessionID, waits for clean runner teardown, and returns its compute slot.
func (s *Scheduler) ReleaseSession(sessionID int64) {
	s.mu.Lock()
	sess, ok := s.sessions[sessionID]
	if !ok {
		s.mu.Unlock()
		return
	}
	sess.gen++
	close(sess.genCh)
	sess.genCh = make(chan struct{})
	if sess.pendingStartCh != nil {
		close(sess.pendingStartCh)
		sess.pendingStartCh = nil
	}
	oldStream := sess.stream
	if oldStream != nil {
		oldStream.markPreempted()
		oldStream.cancel()
	}
	s.maybeReleaseSlotLocked(sess)
	s.mu.Unlock()

	if oldStream != nil {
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
	s.mu.Unlock()

	if unsub != nil {
		unsub()
	}
	s.baseCancel()
	s.wg.Wait()
	return nil
}

func (s *Scheduler) publishSeekPreempt(ev seekPreemptEvent) {
	if s.preemptPubCh == nil || ev.SessionID == 0 {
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
	if pe.SessionID == 0 || pe.NodeID == "" || pe.NodeID == s.nodeID {
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	sess := s.sessions[pe.SessionID]
	if sess == nil {
		s.mu.Unlock()
		return
	}

	preemptStream := false
	if sess.stream != nil {
		if sess.stream.streamKey.String() != pe.StreamKey ||
			!sess.stream.covers(pe.TargetSegment, s.cfg.LookaheadSegments) {
			preemptStream = true
		}
	}
	preemptPending := false
	if sess.pendingStartCh != nil {
		if sess.pendingStreamKey.String() != pe.StreamKey ||
			(pe.TargetSegment >= 0 && (pe.TargetSegment < sess.pendingStartSeg || pe.TargetSegment > sess.pendingStartSeg+s.cfg.LookaheadSegments)) {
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
		sess.stream.markPreempted()
		sess.stream.cancel()
		s.preemptions.Add(1)
	}
	s.mu.Unlock()
}

// Stats returns a point-in-time snapshot of scheduler utilization and counters.
func (s *Scheduler) Stats() SchedulerStats {
	s.mu.Lock()
	activeSessions := len(s.sessions)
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

func (s *Scheduler) runActiveStream(sess *sessionState, st *activeStream, req SegmentRequest) {
	defer s.wg.Done()

	emit := func(segIdx int, data []byte) error {
		if err := st.ctx.Err(); err != nil {
			return err
		}
		key := req.CacheKey(segIdx)
		if len(data) > 0 {
			if err := s.cache.Put(context.WithoutCancel(st.ctx), key, data); err != nil {
				return err
			}
		}
		st.recordEmit(segIdx)

		// Init segment does not count toward the media lookahead watermark.
		if segIdx < 0 {
			return nil
		}

		// Apply backpressure once lookahead watermark (cursor + LookaheadSegments) is reached.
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

	runErr := s.runner.RunStream(st.ctx, req, emit)

	st.mu.Lock()
	st.err = runErr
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
	if sess.stream == st {
		sess.stream = nil
	}
	s.maybeReleaseSlotLocked(sess)
	s.mu.Unlock()

	close(st.done)
}

func (s *Scheduler) waitForSegment(ctx context.Context, st *activeStream, key segcache.SegmentKey) ([]byte, bool, error) {
	for {
		if data, err := s.cache.Get(ctx, key); err == nil {
			return data, true, nil
		}

		st.mu.Lock()
		_, wasEmitted := st.emitted[key.Index]
		emitCh := st.emitCh
		st.mu.Unlock()

		if wasEmitted {
			if data, err := s.cache.Get(ctx, key); err == nil {
				return data, true, nil
			}
			return nil, false, nil
		}

		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-st.done:
			if data, err := s.cache.Get(ctx, key); err == nil {
				return data, true, nil
			}
			st.mu.Lock()
			preempted := st.preempted
			streamErr := st.err
			st.mu.Unlock()
			if preempted {
				return nil, false, ErrPreempted
			}
			if streamErr != nil && !errors.Is(streamErr, context.Canceled) {
				return nil, false, streamErr
			}
			return nil, false, nil
		case <-emitCh:
		}
	}
}

func (s *Scheduler) advanceSessionCursorIfMatching(sessionID int64, sKey streamIdentity, segIdx int) {
	if segIdx < 0 {
		return
	}
	s.mu.Lock()
	sess := s.sessions[sessionID]
	var st *activeStream
	if sess != nil && sess.stream != nil && sess.stream.streamKey == sKey {
		st = sess.stream
	}
	s.mu.Unlock()
	if st != nil {
		st.advanceCursor(segIdx)
	}
}

func (s *Scheduler) findCoveringPeerLocked(sKey streamIdentity, segIdx int) *activeStream {
	streams := s.byStream[sKey]
	for st := range streams {
		if st.covers(segIdx, s.cfg.LookaheadSegments) {
			return st
		}
	}
	return nil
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
		if s.sessions[sess.id] == sess {
			delete(s.sessions, sess.id)
		}
	}
}
