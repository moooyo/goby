package compute

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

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
	if sessionID <= 0 || segIdx < 0 || s.activeStreamsCount.Load() == 0 {
		return
	}
	s.mu.RLock()
	sess := s.sessions[sessionLaneKey{sessionID: sessionID, lane: sessionLaneForTrack(sKey.track)}]
	var st *activeStream
	if sess != nil && sess.stream != nil && sess.stream.streamKey == sKey {
		st = sess.stream
	}
	s.mu.RUnlock()
	if st == nil {
		return
	}
	if !st.advanceCursorIfInWindow(segIdx, s.cfg.LookaheadSegments) {
		// Session sought outside the active stream's sequential window into cached
		// segments; cancel/retire the obsolete stream cleanly rather than waking
		// it to encode wasted intermediate segments.
		if st.markPreempted() {
			st.cancel()
			s.preemptions.Add(1)
		}
	}
}

// setPendingStartLocked replaces sess's in-flight pending start and maintains
// the pendingByStream index. Caller must hold s.mu.
func (s *Scheduler) setPendingStartLocked(sess *sessionState, sKey streamIdentity, startSeg int, ch chan struct{}) {
	if sess.pendingStartCh != nil {
		if m := s.pendingByStream[sess.pendingStreamKey]; m != nil {
			delete(m, sess)
			if len(m) == 0 {
				delete(s.pendingByStream, sess.pendingStreamKey)
			}
		}
		close(sess.pendingStartCh)
	}
	sess.pendingStreamKey = sKey
	sess.pendingStartSeg = startSeg
	sess.pendingStartCh = ch
	if ch != nil {
		m := s.pendingByStream[sKey]
		if m == nil {
			m = make(map[*sessionState]struct{})
			s.pendingByStream[sKey] = m
		}
		m[sess] = struct{}{}
	}
}

// clearPendingStartLocked removes sess from pendingByStream and closes its
// pendingStartCh when it matches expectedCh (or unconditionally when expectedCh
// is nil). Caller must hold s.mu.
func (s *Scheduler) clearPendingStartLocked(sess *sessionState, expectedCh chan struct{}) {
	if expectedCh != nil && sess.pendingStartCh != expectedCh {
		return
	}
	if sess.pendingStartCh == nil {
		return
	}
	if m := s.pendingByStream[sess.pendingStreamKey]; m != nil {
		delete(m, sess)
		if len(m) == 0 {
			delete(s.pendingByStream, sess.pendingStreamKey)
		}
	}
	close(sess.pendingStartCh)
	sess.pendingStartCh = nil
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
		s.clearPendingStartLocked(sess, nil)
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
	s.mu.RLock()
	ch := s.cacheNotify
	s.mu.RUnlock()
	return ch
}
