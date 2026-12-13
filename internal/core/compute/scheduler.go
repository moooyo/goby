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

	defaultGridDurationMS         int64 = 4000
	defaultMaxPoolSlots                 = 8
	defaultQueueTimeout                 = 8 * time.Second
	defaultSeekDebounce                 = 30 * time.Millisecond
	defaultSeekBurstWindow              = 300 * time.Millisecond
	defaultLookaheadSegments            = 6 // 24s lookahead on a 4s deterministic grid
	defaultMaxForwardSkipSegments       = 1 // preempt forward jumps skipping >=2 un-encoded segments (>=8s) instead of waiting linearly
	defaultIdleTimeout                  = 30 * time.Second
	maxSessionBatchTrackers             = 4096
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
	MaxPoolSlots           int           // defaults to 8
	QueueTimeout           time.Duration // defaults to 2s
	SeekDebounce           time.Duration // burst-seek debounce (defaults to 30ms; negative disables debounce)
	SeekBurstWindow        time.Duration // adaptive window for rapid back-to-back seeks (defaults to 300ms; negative forces unconditional debounce)
	LookaheadSegments      int           // defaults to 6 (24s on 4s grid)
	MaxForwardSkipSegments int           // max un-encoded segments to wait through ahead of encode frontier before preempting (defaults to 1)
	BatchSegments          int           // optional short-batch length override (inferred from BatchRunner when 0)
	IdleTimeout            time.Duration // defaults to 30s; negative disables idle expiry
	EventBus               bus.Bus       // optional cross-node event bus for bus.TopicSeekPreempt
	NodeID                 string        // local node identifier to ignore self-originated seek.preempt events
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
