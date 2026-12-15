package compute

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type streamIdentity struct {
	assetID       int64
	mediaRevision int32
	profileHash   string
	track         string
	timeline      segcache.Timeline
	mode          string
}

func (k streamIdentity) String() string {
	return fmt.Sprintf("%d:%d:%s:%s:%s:%s", k.assetID, k.mediaRevision, k.profileHash, k.track, k.timeline.String(), k.mode)
}

func streamIdentityFor(req SegmentRequest) streamIdentity {
	return streamIdentity{
		assetID:       req.AssetID,
		mediaRevision: req.MediaRevision,
		profileHash:   req.ProfileHash,
		track:         req.Track,
		timeline:      req.Timeline(),
		mode:          req.Mode,
	}
}

type inFlightPart struct {
	hdr    mediaframe.Header
	hasHdr bool
	data   []byte
	arena  *segcache.ArenaFile
	offset int64
	length int64
}

func (p inFlightPart) byteLen() int {
	if p.arena != nil {
		return int(p.length)
	}
	return len(p.data)
}

type inFlightSegment struct {
	mu        sync.Mutex
	parts     []inFlightPart
	totalSize int
	complete  bool
	err       error
	notify    chan struct{}
}

type streamSubscription struct {
	id        uint64
	sessionID int64
	lane      string
	intentRev int64
	segIdx    int
	cancelCh  chan struct{}
}

type activeStream struct {
	sessionID         int64
	streamKey         streamIdentity
	warmStreamKey     string // helper stream_key for warm CachedStreamSession affinity on release
	startSeg          int
	jumpStart         bool // immutable after registration; only yield speculative work
	burstClamped      bool // immutable after registration; rapid back-to-back seek clamped to 1 segment
	startedAsPrefetch bool // immutable after registration; gates speculative prefetch yield check without locking

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	// Slot ownership fields are guarded exclusively by Scheduler.mu.
	holdsSlot        bool
	holdsBgSlot      bool
	holdsAudioSlot   bool
	slotOwner        *sessionState
	retainSlotOnExit bool

	mu            sync.Mutex
	cursor        int
	maxEmitted    int
	hasMedia      bool
	batchSize     atomic.Int32
	emitted       map[int]struct{}
	inFlight      map[int]*inFlightSegment
	arenas        []*segcache.ArenaFile // retained while producer or activeReaders reference in-flight Arena parts
	activeReaders int
	ownerAttached bool
	isPrefetch    bool
	trimmed       bool
	finished      bool
	subs          map[uint64]streamSubscription
	nextSubID     uint64
	preempted     bool
	err           error
	emitCh        chan struct{}
	cursorWake    chan struct{}
}

func newActiveStream(parent context.Context, sessionID int64, key streamIdentity, startSeg int) *activeStream {
	ctx, cancel := context.WithCancel(parent)
	return &activeStream{
		sessionID:     sessionID,
		streamKey:     key,
		startSeg:      startSeg,
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
		cursor:        startSeg,
		maxEmitted:    -2,
		emitted:       make(map[int]struct{}),
		inFlight:      make(map[int]*inFlightSegment),
		ownerAttached: true,
		subs:          make(map[uint64]streamSubscription),
		emitCh:        make(chan struct{}),
		cursorWake:    make(chan struct{}, 1),
	}
}

func (st *activeStream) retainArena(a *segcache.ArenaFile) {
	if a == nil {
		return
	}
	st.mu.Lock()
	for _, existing := range st.arenas {
		if existing == a {
			st.mu.Unlock()
			return
		}
	}
	if a.Acquire() {
		st.arenas = append(st.arenas, a)
	}
	st.mu.Unlock()
}

func (st *activeStream) enterReader() {
	st.mu.Lock()
	st.activeReaders++
	st.mu.Unlock()
}

func (st *activeStream) leaveReader() {
	st.mu.Lock()
	if st.activeReaders > 0 {
		st.activeReaders--
	}
	toRelease := st.releaseArenasIfIdleLocked()
	st.mu.Unlock()
	for _, a := range toRelease {
		_ = a.Release()
	}
}

func (st *activeStream) releaseArenasIfIdleLocked() []*segcache.ArenaFile {
	if !st.finished || st.activeReaders > 0 || len(st.arenas) == 0 {
		return nil
	}
	out := st.arenas
	st.arenas = nil
	return out
}

func (st *activeStream) addSubscriber(sessionID int64, lane string, segIdx int, intentRev int64, cancelCh chan struct{}) uint64 {
	st.mu.Lock()
	st.nextSubID++
	id := st.nextSubID
	st.subs[id] = streamSubscription{
		id:        id,
		sessionID: sessionID,
		lane:      lane,
		intentRev: intentRev,
		segIdx:    segIdx,
		cancelCh:  cancelCh,
	}
	st.mu.Unlock()
	return id
}

func (st *activeStream) hasUnemittedSubscriberLocked() bool {
	for _, sub := range st.subs {
		if _, alreadyEmitted := st.emitted[sub.segIdx]; !alreadyEmitted {
			return true
		}
	}
	return false
}

func (st *activeStream) removeSubscriber(subID uint64) bool {
	st.mu.Lock()
	if _, ok := st.subs[subID]; !ok {
		st.mu.Unlock()
		return false
	}
	delete(st.subs, subID)
	shouldCancel := !st.ownerAttached && !st.isPrefetch && !st.hasUnemittedSubscriberLocked() && !st.preempted
	if shouldCancel {
		st.preempted = true
	}
	st.mu.Unlock()
	if !shouldCancel {
		select {
		case st.cursorWake <- struct{}{}:
		default:
		}
	}
	return shouldCancel
}

func (st *activeStream) detachOwner() bool {
	st.mu.Lock()
	st.ownerAttached = false
	shouldCancel := !st.isPrefetch && !st.hasUnemittedSubscriberLocked() && !st.preempted
	if shouldCancel {
		st.preempted = true
	}
	st.mu.Unlock()
	select {
	case st.cursorWake <- struct{}{}:
	default:
	}
	return shouldCancel
}

func (st *activeStream) detachPrefetch() bool {
	st.mu.Lock()
	st.ownerAttached = false
	st.isPrefetch = false
	shouldCancel := !st.hasUnemittedSubscriberLocked() && !st.preempted
	if shouldCancel {
		st.preempted = true
	}
	st.mu.Unlock()
	select {
	case st.cursorWake <- struct{}{}:
	default:
	}
	return shouldCancel
}

func (st *activeStream) isAttachedOwner() bool {
	st.mu.Lock()
	attached := st.ownerAttached && !st.isPrefetch
	st.mu.Unlock()
	return attached
}

func (st *activeStream) shouldTrimAfterEmit(segIdx int) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.ownerAttached || st.isPrefetch {
		return false
	}
	for _, sub := range st.subs {
		if _, alreadyEmitted := st.emitted[sub.segIdx]; !alreadyEmitted && sub.segIdx > segIdx {
			return false
		}
	}
	return true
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
	if st.preempted || st.trimmed || st.finished {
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
	// A detached/draining producer only finishes segments already demanded by
	// active subscribers (or currently in flight) and does not extend its range.
	if !st.ownerAttached && !st.isPrefetch {
		maxWanted := -2
		for _, sub := range st.subs {
			if sub.segIdx > maxWanted {
				maxWanted = sub.segIdx
			}
		}
		for idx := range st.inFlight {
			if idx > maxWanted {
				maxWanted = idx
			}
		}
		return segIdx <= maxWanted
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

type sessionSubRef struct {
	st        *activeStream
	subID     uint64
	segIdx    int
	intentRev int64
	cancelCh  chan struct{}
	closed    bool
}

type sessionState struct {
	id             int64
	laneKey        sessionLaneKey
	intentRev      int64
	holdsSlot      bool
	gen            uint64
	genCh          chan struct{}
	pendingCount   int
	stream         *activeStream
	teardownStream *activeStream
	subs           map[*sessionSubRef]struct{}

	// In-flight start tracking so concurrent cold-start requests for the same
	// session and stream (e.g., init.mp4 + seg/0.m4s) coalesce instead of
	// preempting each other, and coalesced peer demand updates waiter urgency.
	pendingStreamKey streamIdentity
	pendingStartSeg  int
	pendingStartCh   chan struct{}
	pendingDemand    int
	waiter           *slotWaiter
}

type sessionStreamKey struct {
	sessionID int64
	streamKey streamIdentity
}

type batchTracker struct {
	batchStart      int
	batchLen        int
	prefetchedStart int
	intentRev       int64
	windowGen       uint64
	cancels         map[uint64]func() *activeStream
}

func cachedHeaderForSegment(segIdx int, size int64) mediaframe.Header {
	hdr := mediaframe.Header{
		Version:    mediaframe.Version1,
		Type:       mediaframe.TypePart,
		Flags:      mediaframe.FlagCached | mediaframe.FlagFinalPart,
		SegIndex:   uint32(max(0, segIdx)),
		PartIndex:  0,
		PayloadLen: uint32(size),
	}
	if segIdx < 0 {
		hdr.Type = mediaframe.TypeInit
		hdr.Flags = mediaframe.FlagCached
		hdr.SegIndex = mediaframe.NoSegment
		hdr.PartIndex = mediaframe.NoPart
	}
	return hdr
}

func deliverCached(
	segIdx int,
	handle *segcache.SegmentHandle,
	data []byte,
	writeChunk SegmentChunkSink,
	writePart SegmentPartSink,
	writeHandle SegmentHandlePartSink,
) (int, error) {
	if writeHandle != nil {
		if handle == nil {
			if len(data) == 0 {
				return 0, nil
			}
			b := segcache.BorrowedBytesHandle(data)
			handle = &b
		}
		if handle.Len() == 0 {
			return 0, nil
		}
		if werr := writeHandle(cachedHeaderForSegment(segIdx, handle.Len()), handle); werr != nil {
			return 0, werr
		}
		return int(handle.Len()), nil
	}
	return deliverCachedSegment(segIdx, data, writeChunk, writePart)
}

func deliverCachedSegment(segIdx int, data []byte, writeChunk SegmentChunkSink, writePart SegmentPartSink) (int, error) {
	if writePart != nil {
		if len(data) == 0 {
			return 0, nil
		}
		if werr := writePart(cachedHeaderForSegment(segIdx, int64(len(data))), data); werr != nil {
			return 0, werr
		}
		return len(data), nil
	}
	if werr := writeChunk(data); werr != nil {
		return 0, werr
	}
	return len(data), nil
}

func deliverInFlightPart(
	p inFlightPart,
	writeChunk SegmentChunkSink,
	writePart SegmentPartSink,
	writeHandle SegmentHandlePartSink,
) error {
	var hdr mediaframe.Header
	if p.hasHdr {
		hdr = p.hdr
	}
	if writeHandle != nil {
		var h segcache.SegmentHandle
		if p.arena != nil {
			h = segcache.BorrowedArenaHandle(p.arena, p.offset, p.length)
		} else {
			h = segcache.BorrowedBytesHandle(p.data)
		}
		return writeHandle(hdr, &h)
	}
	data := p.data
	if p.arena != nil {
		raw, err := p.arena.ReadRange(p.offset, p.length)
		if err != nil {
			return err
		}
		data = raw
	}
	if writePart != nil {
		return writePart(hdr, data)
	}
	return writeChunk(data)
}

func (s *Scheduler) subscribeToStreamLocked(
	sess *sessionState,
	st *activeStream,
	sessionID int64,
	lane string,
	segIdx int,
	intentRev int64,
) *sessionSubRef {
	cancelCh := make(chan struct{})
	subID := st.addSubscriber(sessionID, lane, segIdx, intentRev, cancelCh)
	ref := &sessionSubRef{
		st:        st,
		subID:     subID,
		segIdx:    segIdx,
		intentRev: intentRev,
		cancelCh:  cancelCh,
	}
	if sess != nil {
		if sess.subs == nil {
			sess.subs = make(map[*sessionSubRef]struct{})
		}
		sess.subs[ref] = struct{}{}
	}
	return ref
}

func sessionHasSubsOnStreamLocked(sess *sessionState, st *activeStream) bool {
	if sess == nil || len(sess.subs) == 0 {
		return false
	}
	for ref := range sess.subs {
		if ref.st == st {
			return true
		}
	}
	return false
}

func (s *Scheduler) unsubscribeFromStream(sess *sessionState, ref *sessionSubRef, detachOwner bool) {
	if ref == nil {
		return
	}
	s.mu.Lock()
	if sess != nil && sess.subs != nil {
		delete(sess.subs, ref)
	}
	shouldCancel := ref.st.removeSubscriber(ref.subID)
	if detachOwner && sess != nil && sess.stream == ref.st && sess.pendingCount == 0 && !sessionHasSubsOnStreamLocked(sess, ref.st) {
		s.detachSessionStreamLocked(sess, false, false)
		shouldCancel = false
	}
	if sess != nil {
		s.maybeReleaseSlotLocked(sess)
	}
	s.mu.Unlock()
	if shouldCancel {
		ref.st.cancel()
	}
}

func isSubCanceled(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// detachSessionStreamLocked detaches sess from its owned activeStream. If other
// active subscribers remain on the stream, the producer stays alive to finish
// their segments (trimming unneeded lookahead) and retains its own pool slot
// until its executor exits. If no other subscribers remain, the stream is
// canceled immediately and returned so callers can wait for teardown.
// Caller must hold s.mu.
func (s *Scheduler) detachSessionStreamLocked(sess *sessionState, preserveSlotForSeek bool, countPreemption bool) *activeStream {
	if sess == nil || sess.stream == nil {
		return nil
	}
	st := sess.stream
	sess.stream = nil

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

	shouldCancel := st.detachOwner()
	if shouldCancel {
		if preserveSlotForSeek && st.slotOwner == sess {
			sess.teardownStream = st
			st.retainSlotOnExit = true
		} else if st.slotOwner == sess {
			st.retainSlotOnExit = false
		}
		st.cancel()
		if countPreemption {
			s.preemptions.Add(1)
		}
		return st
	}

	if st.slotOwner == sess {
		st.retainSlotOnExit = false
	}
	return nil
}

func (s *Scheduler) detachAllSubsLocked(sess *sessionState) []*activeStream {
	if sess == nil || len(sess.subs) == 0 {
		return nil
	}
	var canceled []*activeStream
	for ref := range sess.subs {
		delete(sess.subs, ref)
		if !ref.closed {
			ref.closed = true
			close(ref.cancelCh)
		}
		if ref.st.removeSubscriber(ref.subID) {
			ref.st.cancel()
			canceled = append(canceled, ref.st)
		}
	}
	return canceled
}

func (s *Scheduler) isSubCompatible(ref *sessionSubRef, targetKey streamIdentity, targetSeg int) bool {
	if ref.st.streamKey != targetKey {
		return false
	}
	if ref.segIdx == targetSeg || ref.segIdx < 0 || targetSeg < 0 {
		return true
	}
	return ref.st.covers(targetSeg, s.cfg.MaxForwardSkipSegments)
}

func (s *Scheduler) detachObsoleteSubsLocked(sess *sessionState, targetKey streamIdentity, targetSeg int, targetIntentRev int64) []*activeStream {
	if sess == nil || len(sess.subs) == 0 {
		return nil
	}
	var canceled []*activeStream
	for ref := range sess.subs {
		if targetIntentRev > 0 && ref.intentRev > targetIntentRev {
			continue
		}
		olderIntent := targetIntentRev > 0 && ref.intentRev < targetIntentRev
		if !olderIntent && s.isSubCompatible(ref, targetKey, targetSeg) {
			continue
		}
		delete(sess.subs, ref)
		if !ref.closed {
			ref.closed = true
			close(ref.cancelCh)
		}
		if ref.st.removeSubscriber(ref.subID) {
			ref.st.cancel()
			canceled = append(canceled, ref.st)
		}
	}
	return canceled
}

func (s *Scheduler) detachObsoleteSubsByKeyLocked(sess *sessionState, targetKeyStr string, targetSeg int, targetIntentRev int64) []*activeStream {
	if sess == nil || len(sess.subs) == 0 {
		return nil
	}
	var canceled []*activeStream
	for ref := range sess.subs {
		if targetIntentRev > 0 && ref.intentRev > targetIntentRev {
			continue
		}
		olderIntent := targetIntentRev > 0 && ref.intentRev < targetIntentRev
		compatible := !olderIntent && targetKeyStr != "" && ref.st.streamKey.String() == targetKeyStr &&
			(ref.segIdx == targetSeg || ref.segIdx < 0 || targetSeg < 0 || ref.st.covers(targetSeg, s.cfg.MaxForwardSkipSegments))
		if compatible {
			continue
		}
		delete(sess.subs, ref)
		if !ref.closed {
			ref.closed = true
			close(ref.cancelCh)
		}
		if ref.st.removeSubscriber(ref.subID) {
			ref.st.cancel()
			canceled = append(canceled, ref.st)
		}
	}
	return canceled
}

func (s *Scheduler) streamFromActive(
	ctx context.Context,
	sess *sessionState,
	ref *sessionSubRef,
	st *activeStream,
	key segcache.SegmentKey,
	writeChunk SegmentChunkSink,
	writePart SegmentPartSink,
	writeHandle SegmentHandlePartSink,
) (wroteBytes int, ok bool, err error) {
	st.enterReader()
	defer st.leaveReader()

	var writeFailed bool
	defer func() {
		detachOwner := sess != nil && (sess.id < 0 || (!ok && (ctx.Err() != nil || writeFailed)))
		s.unsubscribeFromStream(sess, ref, detachOwner)
	}()

	preferHandle := writeHandle != nil
	var subCancelCh <-chan struct{}
	if ref != nil {
		subCancelCh = ref.cancelCh
	}

	seg, alreadyEmitted := st.getOrCreateInFlight(key.Index)
	if alreadyEmitted {
		if cachedHandle, cachedData, hit := s.lookupCachedForDelivery(ctx, key, preferHandle); hit {
			wrote, werr := deliverCached(key.Index, cachedHandle, cachedData, writeChunk, writePart, writeHandle)
			_ = cachedHandle.Close()
			if werr != nil {
				writeFailed = true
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
			plen := part.byteLen()
			if plen == 0 {
				continue
			}
			if werr := deliverInFlightPart(part, writeChunk, writePart, writeHandle); werr != nil {
				writeFailed = true
				return wroteBytes, false, werr
			}
			wroteBytes += plen
		}

		if complete {
			return wroteBytes, true, nil
		}
		if segErr != nil {
			return wroteBytes, false, segErr
		}
		if isSubCanceled(subCancelCh) {
			return wroteBytes, false, ErrPreempted
		}

		select {
		case <-ctx.Done():
			return wroteBytes, false, ctx.Err()
		case <-subCancelCh:
			return wroteBytes, false, ErrPreempted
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
				plen := part.byteLen()
				if plen == 0 {
					continue
				}
				if werr := deliverInFlightPart(part, writeChunk, writePart, writeHandle); werr != nil {
					writeFailed = true
					return wroteBytes, false, werr
				}
				wroteBytes += plen
			}
			if complete {
				return wroteBytes, true, nil
			}
			if wroteBytes == 0 {
				if cachedHandle, cachedData, hit := s.lookupCachedForDelivery(ctx, key, preferHandle); hit {
					wrote, werr := deliverCached(key.Index, cachedHandle, cachedData, writeChunk, writePart, writeHandle)
					_ = cachedHandle.Close()
					if werr != nil {
						writeFailed = true
						return wrote, false, werr
					}
					return wrote, true, nil
				}
			}
			if segErr != nil {
				return wroteBytes, false, segErr
			}
			if isSubCanceled(subCancelCh) {
				return wroteBytes, false, ErrPreempted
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

func (s *Scheduler) observeCachedDemand(req SegmentRequest, sKey streamIdentity) {
	if req.SessionID <= 0 || req.SegmentIndex < 0 {
		return
	}
	lane := sessionLaneForTrack(req.Track)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision) {
		s.mu.Unlock()
		return
	}
	if req.IntentRevision > 0 {
		s.recordLocalIntentLocked(req.SessionID, lane, req.IntentRevision)
	}

	sess := s.sessions[sessionLaneKey{sessionID: req.SessionID, lane: lane}]
	retired := false

	if sess != nil {
		if req.IntentRevision > sess.intentRev {
			sess.intentRev = req.IntentRevision
		}
		if sess.stream != nil {
			if sess.stream.streamKey == sKey {
				if !sess.stream.advanceCursorIfInWindow(req.SegmentIndex, s.cfg.LookaheadSegments) {
					s.detachSessionStreamLocked(sess, false, true)
					retired = true
				}
			} else {
				s.detachSessionStreamLocked(sess, false, true)
				retired = true
			}
		}
		if sess.pendingStartCh != nil && !pendingStartCovers(sess.pendingStreamKey, sess.pendingStartSeg, sKey, req.SegmentIndex, s.cfg.MaxForwardSkipSegments) {
			sess.gen++
			close(sess.genCh)
			sess.genCh = make(chan struct{})
			s.clearPendingStartLocked(sess, nil)
			if sess.teardownStream != nil && sess.teardownStream.slotOwner == sess {
				sess.teardownStream.retainSlotOnExit = false
			}
			retired = true
		}
		if len(s.detachObsoleteSubsLocked(sess, sKey, req.SegmentIndex, req.IntentRevision)) > 0 {
			retired = true
		}
		if retired {
			s.maybeReleaseSlotLocked(sess)
		}
	}

	s.cancelObsoleteSessionPrefetchesLocked(req.SessionID, lane, sKey, req.SegmentIndex, req.IntentRevision)
	s.mu.Unlock()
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
		sess.pendingDemand = 1
		m := s.pendingByStream[sKey]
		if m == nil {
			m = make(map[*sessionState]struct{})
			s.pendingByStream[sKey] = m
		}
		m[sess] = struct{}{}
	} else {
		sess.pendingDemand = 0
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
	sess.pendingDemand = 0
}

// retireObsoleteSessionLocked detaches any obsolete active stream, pending
// seek, or obsolete subscriptions owned by sess before coalescing onto a peer's
// in-flight computation. Caller must hold s.mu.
func (s *Scheduler) retireObsoleteSessionLocked(
	sess *sessionState,
	sessionID int64,
	lane string,
	targetKey streamIdentity,
	targetSeg int,
	intentRev int64,
) {
	normSeg := targetSeg
	if normSeg < 0 {
		normSeg = 0
	}
	if sess != nil {
		if intentRev > sess.intentRev {
			sess.intentRev = intentRev
		}
		if sess.stream != nil || sess.pendingCount > 0 || sess.pendingStartCh != nil {
			sess.gen++
			close(sess.genCh)
			sess.genCh = make(chan struct{})
			s.clearPendingStartLocked(sess, nil)
			s.detachSessionStreamLocked(sess, false, true)
			if sess.teardownStream != nil && sess.teardownStream.slotOwner == sess {
				sess.teardownStream.retainSlotOnExit = false
			}
		}
		s.detachObsoleteSubsLocked(sess, targetKey, targetSeg, intentRev)
		if sess.id > 0 {
			s.cancelObsoleteSessionPrefetchesLocked(sess.id, sess.laneKey.lane, targetKey, normSeg, intentRev)
		}
		s.maybeReleaseSlotLocked(sess)
	} else if sessionID > 0 {
		s.cancelObsoleteSessionPrefetchesLocked(sessionID, lane, targetKey, normSeg, intentRev)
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
