package compute

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/moooyo/goby/internal/kernel/gpupool"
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

type producerPhase uint8

const (
	producerPending producerPhase = iota
	producerStarting
	producerRunning
)

// streamProducer tracks one in-flight producer for a streamIdentity across its
// pending -> starting -> running lifecycle. All fields are guarded by Scheduler.mu.
type streamProducer struct {
	key         streamIdentity
	owner       *sessionState // nil for background prefetch
	startSeg    int
	phase       producerPhase
	readyCh     chan struct{}
	readyClosed bool
	demand      int
	stream      *activeStream // non-nil once phase == producerRunning
}

// streamEntry holds the unified producer registry and per-stream notification
// channel for a single streamIdentity. All fields are guarded by Scheduler.mu.
type streamEntry struct {
	producers map[*streamProducer]struct{}
	notifyCh  chan struct{}
	watchers  int
}

type retainedArena struct {
	arena *segcache.ArenaFile
	epoch uint64
}

func releaseRetainedArenas(arenas []*segcache.ArenaFile) {
	for _, a := range arenas {
		if a != nil {
			a.UnpinPunch()
			_ = a.Release()
		}
	}
}

type slotCleanup struct {
	handle    *gpupool.Handle
	waiter    *slotWaiter
	audioSlot bool
}

func (c slotCleanup) nonEmpty() bool {
	return c.handle != nil || c.waiter != nil || c.audioSlot
}

func (c slotCleanup) release(s *Scheduler) {
	// Release the checked-out warm helper back to gpupool.idleList BEFORE waking
	// the next EDF waiter so it hits the warm affinity fast path immediately.
	if c.handle != nil {
		c.handle.Release()
	}
	if c.waiter != nil {
		c.waiter.grantCh <- struct{}{}
	}
	if c.audioSlot {
		s.releaseAudioSlot()
	}
}

type activeStream struct {
	sessionID         int64
	streamKey         streamIdentity
	warmStreamKey     string          // helper stream_key for warm CachedStreamSession affinity on release
	pinnedHandle      *gpupool.Handle // optional checked-out warm helper owned by Scheduler across same-session seek
	startSeg          int             // guarded by st.mu (mirrored to startSegAtom for lock-free reads)
	startSegAtom      atomic.Int32
	jumpStart         atomic.Bool  // only yield speculative work
	burstClamped      atomic.Bool  // rapid back-to-back seek clamped to 1 segment
	seekByTime        atomic.Bool  // current epoch's resolved SeekByTime flag (updated on OpSeek)
	intentRev         atomic.Int64 // current epoch's active intent revision (updated on OpSeek)
	startedAsPrefetch bool         // immutable after registration; gates speculative prefetch yield check without locking
	seekEpoch         atomic.Uint64

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	// Slot ownership and producer registry fields are guarded exclusively by Scheduler.mu.
	producer         *streamProducer
	holdsSlot        bool
	holdsBgSlot      bool
	holdsAudioSlot   bool
	slotOwner        *sessionState
	retainSlotOnExit bool

	mu            sync.Mutex
	liveSeek      LiveSeekController
	maxEmitted    int
	hasMedia      bool
	batchSize     atomic.Int32
	emitted       map[int]struct{}
	inFlight      map[int]*inFlightSegment
	arenas        []retainedArena // retained per seekEpoch while producer or activeReaders reference in-flight Arena parts
	readerEpochs  map[uint64]int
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
}

func newActiveStream(parent context.Context, sessionID int64, key streamIdentity, startSeg int) *activeStream {
	ctx, cancel := context.WithCancel(parent)
	st := &activeStream{
		sessionID:     sessionID,
		streamKey:     key,
		startSeg:      startSeg,
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
		maxEmitted:    -2,
		emitted:       make(map[int]struct{}),
		inFlight:      make(map[int]*inFlightSegment),
		ownerAttached: true,
		subs:          make(map[uint64]streamSubscription),
		emitCh:        make(chan struct{}),
	}
	st.startSegAtom.Store(int32(startSeg))
	return st
}

func (st *activeStream) setLiveSeek(ctrl LiveSeekController) {
	st.mu.Lock()
	st.liveSeek = ctrl
	st.mu.Unlock()
}

func (st *activeStream) clearLiveSeek() {
	st.mu.Lock()
	st.liveSeek = nil
	st.mu.Unlock()
}

func (st *activeStream) activeSeekEpoch() uint64 {
	return st.seekEpoch.Load()
}

func (st *activeStream) currentStartSeg() int {
	return int(st.startSegAtom.Load())
}

func (st *activeStream) windowBoundsForEpoch(partEpoch uint64) (startSeg int, batchSize int, ok bool) {
	st.mu.Lock()
	if curEpoch := st.seekEpoch.Load(); curEpoch > 0 && partEpoch < curEpoch {
		st.mu.Unlock()
		return 0, 0, false
	}
	startSeg = st.startSeg
	batchSize = int(st.batchSize.Load())
	st.mu.Unlock()
	return startSeg, batchSize, true
}

// liveSeekForSoleOwner returns the live OpSeek controller iff this stream is
// active, non-prefetch, un-preempted, un-trimmed, and has no subscribers from
// any other session (so seeking in-place never disrupts coalesced peers).
func (st *activeStream) liveSeekForSoleOwner(sessionID int64) (LiveSeekController, bool) {
	if sessionID <= 0 {
		return nil, false
	}
	select {
	case <-st.done:
		return nil, false
	default:
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.finished || st.preempted || st.trimmed || !st.ownerAttached || st.isPrefetch || st.liveSeek == nil {
		return nil, false
	}
	for _, sub := range st.subs {
		if sub.sessionID != sessionID {
			return nil, false
		}
	}
	return st.liveSeek, true
}

// prepareInPlaceSeek atomically resets stream coverage, in-flight segment map,
// active intent/seekByTime state, and seek epoch for an in-place OpSeek, and
// returns any superseded arenas that already have zero active readers so the
// caller can UnpinPunch+Release them outside Scheduler.mu. Caller must hold Scheduler.mu.
func (st *activeStream) prepareInPlaceSeek(
	targetSeg int,
	targetBatch int,
	jumpStart bool,
	burstClamped bool,
	seekByTime bool,
	intentRev int64,
) (uint64, []*segcache.ArenaFile) {
	st.mu.Lock()
	nextEpoch := st.seekEpoch.Add(1)
	st.startSeg = targetSeg
	st.startSegAtom.Store(int32(targetSeg))
	if targetBatch > 0 {
		st.batchSize.Store(int32(targetBatch))
	}
	st.jumpStart.Store(jumpStart)
	st.burstClamped.Store(burstClamped)
	st.seekByTime.Store(seekByTime)
	if intentRev > st.intentRev.Load() {
		st.intentRev.Store(intentRev)
	}
	st.maxEmitted = -2
	st.hasMedia = false
	clear(st.emitted)
	for idx, seg := range st.inFlight {
		seg.mu.Lock()
		if !seg.complete && seg.err == nil {
			seg.err = ErrPreempted
			close(seg.notify)
			seg.notify = make(chan struct{})
		}
		seg.mu.Unlock()
		delete(st.inFlight, idx)
	}
	pruned := st.pruneSupersededArenasLocked()
	st.mu.Unlock()
	if st.producer != nil {
		st.producer.startSeg = targetSeg
	}
	return nextEpoch, pruned
}

func (st *activeStream) retainArena(a *segcache.ArenaFile, epoch uint64) bool {
	if a == nil {
		return true
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if epoch < st.seekEpoch.Load() {
		return false
	}
	for i := range st.arenas {
		if st.arenas[i].arena == a {
			if epoch > st.arenas[i].epoch {
				st.arenas[i].epoch = epoch
			}
			return true
		}
	}
	if a.Acquire() {
		a.PinPunch()
		st.arenas = append(st.arenas, retainedArena{arena: a, epoch: epoch})
	}
	return true
}

func (st *activeStream) enterReader() uint64 {
	st.mu.Lock()
	ep := st.seekEpoch.Load()
	st.activeReaders++
	if st.readerEpochs == nil {
		st.readerEpochs = make(map[uint64]int, 2)
	}
	st.readerEpochs[ep]++
	st.mu.Unlock()
	return ep
}

func (st *activeStream) leaveReader(epoch uint64) {
	st.mu.Lock()
	if st.activeReaders > 0 {
		st.activeReaders--
	}
	if st.readerEpochs != nil {
		if n := st.readerEpochs[epoch] - 1; n <= 0 {
			delete(st.readerEpochs, epoch)
		} else {
			st.readerEpochs[epoch] = n
		}
	}
	toRelease := st.releaseArenasIfIdleLocked()
	st.mu.Unlock()
	releaseRetainedArenas(toRelease)
}

func (st *activeStream) pruneSupersededArenasLocked() []*segcache.ArenaFile {
	curEpoch := st.seekEpoch.Load()
	if curEpoch == 0 || len(st.arenas) == 0 {
		return nil
	}
	safeBefore := curEpoch
	for rEp, cnt := range st.readerEpochs {
		if cnt > 0 && rEp < safeBefore {
			safeBefore = rEp
		}
	}
	var (
		pruned []*segcache.ArenaFile
		kept   int
	)
	for _, ra := range st.arenas {
		if ra.epoch < safeBefore {
			pruned = append(pruned, ra.arena)
		} else {
			st.arenas[kept] = ra
			kept++
		}
	}
	for i := kept; i < len(st.arenas); i++ {
		st.arenas[i] = retainedArena{}
	}
	st.arenas = st.arenas[:kept]
	return pruned
}

func (st *activeStream) releaseArenasIfIdleLocked() []*segcache.ArenaFile {
	if len(st.arenas) == 0 {
		return nil
	}
	if st.finished && st.activeReaders == 0 {
		out := make([]*segcache.ArenaFile, len(st.arenas))
		for i, ra := range st.arenas {
			out[i] = ra.arena
		}
		st.arenas = nil
		return out
	}
	return st.pruneSupersededArenasLocked()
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

func (st *activeStream) getOrCreateInFlightForEpoch(segIdx int, partEpoch uint64) (*inFlightSegment, bool, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if partEpoch < st.seekEpoch.Load() {
		return nil, false, true
	}
	if _, alreadyEmitted := st.emitted[segIdx]; alreadyEmitted {
		return nil, true, false
	}
	return st.getOrCreateInFlightLocked(segIdx), false, false
}

func (st *activeStream) isPreempted() bool {
	st.mu.Lock()
	p := st.preempted
	st.mu.Unlock()
	return p
}

// inBatchWindow reports whether segIdx lies inside this short-batch stream's
// bounded output window [startSeg, startSeg+batchSize).
func (st *activeStream) inBatchWindow(segIdx int) bool {
	if segIdx < 0 {
		return true
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.preempted || segIdx < st.startSeg {
		return false
	}
	b := int(st.batchSize.Load())
	if b <= 0 {
		b = DefaultRemoteBatchSegments
	}
	return segIdx < st.startSeg+b
}

func (st *activeStream) recordEmitForEpoch(segIdx int, partEpoch uint64) bool {
	st.mu.Lock()
	if curEpoch := st.seekEpoch.Load(); curEpoch > 0 && partEpoch < curEpoch {
		st.mu.Unlock()
		return false
	}
	st.emitted[segIdx] = struct{}{}
	delete(st.inFlight, segIdx)
	if segIdx >= 0 && (!st.hasMedia || segIdx > st.maxEmitted) {
		st.hasMedia = true
		st.maxEmitted = segIdx
	}
	close(st.emitCh)
	st.emitCh = make(chan struct{})
	st.mu.Unlock()
	return true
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
	holdsAudioSlot bool
	pinnedHandle   *gpupool.Handle // checked-out warm helper retained across same-session seek; release outside s.mu
	gen            uint64
	genCh          chan struct{}
	pendingCount   int
	stream         *activeStream
	teardownStream *activeStream
	subs           map[*sessionSubRef]struct{}

	// In-flight start tracking so concurrent cold-start requests for the same
	// session and stream (e.g., init.mp4 + seg/0.m4s) coalesce instead of
	// preempting each other, and coalesced peer demand updates waiter urgency.
	pendingProducer *streamProducer
	waiter          *slotWaiter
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

func deliverCachedHandle(segIdx int, handle *segcache.SegmentHandle, writeHandle SegmentHandlePartSink) (int, error) {
	if handle == nil || handle.Len() == 0 {
		return 0, nil
	}
	if werr := writeHandle(cachedHeaderForSegment(segIdx, handle.Len()), handle); werr != nil {
		return 0, werr
	}
	return int(handle.Len()), nil
}

func deliverInFlightPart(p inFlightPart, writeHandle SegmentHandlePartSink) error {
	var hdr mediaframe.Header
	if p.hasHdr {
		hdr = p.hdr
	}
	var h segcache.SegmentHandle
	if p.arena != nil {
		h = segcache.BorrowedArenaHandle(p.arena, p.offset, p.length)
	} else {
		h = segcache.BorrowedBytesHandle(p.data)
	}
	return writeHandle(hdr, &h)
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
	var cleanup slotCleanup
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
		cleanup = s.maybeReleaseSlotLocked(sess)
	}
	s.mu.Unlock()
	cleanup.release(s)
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

func (s *Scheduler) streamFromActive(
	ctx context.Context,
	sess *sessionState,
	ref *sessionSubRef,
	st *activeStream,
	key segcache.SegmentKey,
	writeHandle SegmentHandlePartSink,
) (wroteBytes int, ok bool, err error) {
	readerEpoch := st.enterReader()
	defer st.leaveReader(readerEpoch)

	var writeFailed bool
	defer func() {
		detachOwner := sess != nil && (sess.id < 0 || (!ok && (ctx.Err() != nil || writeFailed)))
		s.unsubscribeFromStream(sess, ref, detachOwner)
	}()

	var subCancelCh <-chan struct{}
	if ref != nil {
		subCancelCh = ref.cancelCh
	}

	deliverFromCache := func() (int, bool, error) {
		h, hit := s.openCachedHandle(ctx, key)
		if !hit {
			return 0, false, nil
		}
		wrote, werr := deliverCachedHandle(key.Index, h, writeHandle)
		_ = h.Close()
		if werr != nil {
			writeFailed = true
			return wrote, false, werr
		}
		return wrote, true, nil
	}

	seg, alreadyEmitted := st.getOrCreateInFlight(key.Index)
	if alreadyEmitted {
		return deliverFromCache()
	}

	nextIdx := 0
	drainParts := func() (complete bool, segErr error, notify chan struct{}, werr error) {
		seg.mu.Lock()
		var pending []inFlightPart
		if nextIdx < len(seg.parts) {
			pending = append(pending, seg.parts[nextIdx:]...)
			nextIdx = len(seg.parts)
		}
		complete = seg.complete
		segErr = seg.err
		notify = seg.notify
		seg.mu.Unlock()

		for _, part := range pending {
			plen := part.byteLen()
			if plen == 0 {
				continue
			}
			if werr = deliverInFlightPart(part, writeHandle); werr != nil {
				writeFailed = true
				return complete, segErr, notify, werr
			}
			wroteBytes += plen
		}
		return complete, segErr, notify, nil
	}

	for {
		complete, segErr, notify, werr := drainParts()
		if werr != nil {
			return wroteBytes, false, werr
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
			complete, segErr, _, werr = drainParts()
			if werr != nil {
				return wroteBytes, false, werr
			}
			if complete {
				return wroteBytes, true, nil
			}
			if wroteBytes == 0 {
				if wrote, hit, cerr := deliverFromCache(); hit || cerr != nil {
					return wrote, hit, cerr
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

func (s *Scheduler) hasObsoleteSubLocked(sess *sessionState, targetKey streamIdentity, targetSeg int, targetIntentRev int64) bool {
	if sess == nil || len(sess.subs) == 0 {
		return false
	}
	for ref := range sess.subs {
		if targetIntentRev > 0 && ref.intentRev > targetIntentRev {
			continue
		}
		olderIntent := targetIntentRev > 0 && ref.intentRev < targetIntentRev
		if !olderIntent && s.isSubCompatible(ref, targetKey, targetSeg) {
			continue
		}
		return true
	}
	return false
}

func (s *Scheduler) hasObsoleteSessionPrefetchLocked(sessionID int64, lane string, sKey streamIdentity, targetSeg int, intentRev int64) bool {
	if sessionID <= 0 {
		return false
	}
	for stream := range s.batchLanes[sessionLaneKey{sessionID: sessionID, lane: lane}] {
		k := sessionStreamKey{sessionID: sessionID, streamKey: stream}
		bt := s.sessionBatches[k]
		if bt == nil {
			return true
		}
		if intentRev > 0 && bt.intentRev > intentRev {
			continue
		}
		olderIntent := intentRev > 0 && bt.intentRev < intentRev
		if !olderIntent && k.streamKey == sKey && targetSeg >= bt.batchStart && targetSeg < bt.batchStart+2*bt.batchLen {
			continue
		}
		return true
	}
	return false
}

func (s *Scheduler) observeCachedDemand(req SegmentRequest, sKey streamIdentity) {
	if req.SessionID <= 0 || req.SegmentIndex < 0 {
		return
	}
	if req.IntentRevision == 0 && s.activeSessionCount.Load() == 0 && s.activeBatchCount.Load() == 0 {
		return
	}
	lane := sessionLaneForTrack(req.Track)
	lKey := sessionLaneKey{sessionID: req.SessionID, lane: lane}

	// Read-only fast path avoids acquiring exclusive s.mu.Lock() on warm cache
	// hits when no session state, intent revision, or prefetch requires mutation.
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return
	}
	if req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision) {
		s.mu.RUnlock()
		return
	}
	needWrite := req.IntentRevision > 0 && req.IntentRevision > s.intentStates[lKey].intentRev
	if !needWrite {
		if sess := s.sessions[lKey]; sess != nil {
			if req.IntentRevision > sess.intentRev ||
				(sess.stream != nil && (sess.stream.streamKey != sKey || !sess.stream.inBatchWindow(req.SegmentIndex))) ||
				(sess.pendingProducer != nil && !pendingStartCovers(sess.pendingProducer.key, sess.pendingProducer.startSeg, sKey, req.SegmentIndex, s.cfg.MaxForwardSkipSegments)) ||
				s.hasObsoleteSubLocked(sess, sKey, req.SegmentIndex, req.IntentRevision) {
				needWrite = true
			}
		}
	}
	if !needWrite && s.hasObsoleteSessionPrefetchLocked(req.SessionID, lane, sKey, req.SegmentIndex, req.IntentRevision) {
		needWrite = true
	}
	s.mu.RUnlock()
	if !needWrite {
		return
	}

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

	sess := s.sessions[lKey]
	retired := false
	var cleanup slotCleanup

	if sess != nil {
		if req.IntentRevision > sess.intentRev {
			sess.intentRev = req.IntentRevision
		}
		if sess.stream != nil {
			if sess.stream.streamKey == sKey {
				if !sess.stream.inBatchWindow(req.SegmentIndex) {
					s.detachSessionStreamLocked(sess, false, true)
					retired = true
				}
			} else {
				s.detachSessionStreamLocked(sess, false, true)
				retired = true
			}
		}
		if sess.pendingProducer != nil && !pendingStartCovers(sess.pendingProducer.key, sess.pendingProducer.startSeg, sKey, req.SegmentIndex, s.cfg.MaxForwardSkipSegments) {
			sess.gen++
			close(sess.genCh)
			sess.genCh = make(chan struct{})
			s.clearSessionPendingProducerLocked(sess, nil)
			if sess.teardownStream != nil && sess.teardownStream.slotOwner == sess {
				sess.teardownStream.retainSlotOnExit = false
			}
			retired = true
		}
		if len(s.detachObsoleteSubsLocked(sess, sKey, req.SegmentIndex, req.IntentRevision)) > 0 {
			retired = true
		}
		if retired {
			cleanup = s.maybeReleaseSlotLocked(sess)
		}
	}

	s.cancelObsoleteSessionPrefetchesLocked(req.SessionID, lane, sKey, req.SegmentIndex, req.IntentRevision)
	s.mu.Unlock()
	cleanup.release(s)
}

func (s *Scheduler) getOrCreateStreamEntryLocked(sKey streamIdentity) *streamEntry {
	e := s.streams[sKey]
	if e == nil {
		e = &streamEntry{
			producers: make(map[*streamProducer]struct{}),
		}
		s.streams[sKey] = e
	}
	return e
}

func (s *Scheduler) pruneStreamEntryLocked(sKey streamIdentity, e *streamEntry) {
	if e != nil && len(e.producers) == 0 && e.watchers == 0 {
		delete(s.streams, sKey)
	}
}

// registerPendingProducerLocked registers a new pending producer for sess on
// sKey, aborting any previous pending producer held by sess. Caller holds s.mu.
func (s *Scheduler) registerPendingProducerLocked(sess *sessionState, sKey streamIdentity, startSeg int) *streamProducer {
	if sess.pendingProducer != nil {
		s.abortPendingProducerLocked(sess.pendingProducer)
	}
	prod := &streamProducer{
		key:      sKey,
		owner:    sess,
		startSeg: startSeg,
		phase:    producerPending,
		readyCh:  make(chan struct{}),
		demand:   1,
	}
	e := s.getOrCreateStreamEntryLocked(sKey)
	e.producers[prod] = struct{}{}
	sess.pendingProducer = prod
	return prod
}

func (s *Scheduler) abortPendingProducerLocked(prod *streamProducer) {
	if prod == nil || prod.phase == producerRunning {
		return
	}
	if e := s.streams[prod.key]; e != nil {
		delete(e.producers, prod)
		s.pruneStreamEntryLocked(prod.key, e)
	}
	if prod.owner != nil && prod.owner.pendingProducer == prod {
		prod.owner.pendingProducer = nil
	}
	prod.demand = 0
	if !prod.readyClosed && prod.readyCh != nil {
		prod.readyClosed = true
		close(prod.readyCh)
	}
}

// clearSessionPendingProducerLocked aborts sess's pending producer when it
// matches expected (or unconditionally when expected is nil). Caller holds s.mu.
func (s *Scheduler) clearSessionPendingProducerLocked(sess *sessionState, expected *streamProducer) {
	if sess == nil || sess.pendingProducer == nil {
		return
	}
	if expected != nil && sess.pendingProducer != expected {
		return
	}
	s.abortPendingProducerLocked(sess.pendingProducer)
}

// promoteProducerToRunningLocked transitions prod from pending/starting to
// running, wakes coalesced waiters, and notifies per-stream watchers. Caller holds s.mu.
func (s *Scheduler) promoteProducerToRunningLocked(prod *streamProducer, st *activeStream) {
	prod.phase = producerRunning
	prod.stream = st
	st.producer = prod
	if prod.owner != nil && prod.owner.pendingProducer == prod {
		prod.owner.pendingProducer = nil
	}
	e := s.getOrCreateStreamEntryLocked(prod.key)
	e.producers[prod] = struct{}{}
	s.activeStreamsCount.Add(1)
	if !prod.readyClosed && prod.readyCh != nil {
		prod.readyClosed = true
		close(prod.readyCh)
	}
	s.notifyStreamLocked(prod.key)
}

// registerRunningProducerLocked inserts a background/prefetch stream directly
// in producerRunning phase and notifies per-stream watchers. Caller holds s.mu.
func (s *Scheduler) registerRunningProducerLocked(sKey streamIdentity, st *activeStream) *streamProducer {
	prod := &streamProducer{
		key:         sKey,
		startSeg:    st.currentStartSeg(),
		phase:       producerRunning,
		readyClosed: true,
		stream:      st,
	}
	st.producer = prod
	e := s.getOrCreateStreamEntryLocked(sKey)
	e.producers[prod] = struct{}{}
	s.activeStreamsCount.Add(1)
	s.notifyStreamLocked(sKey)
	return prod
}

func (s *Scheduler) removeRunningProducerLocked(st *activeStream) {
	if st == nil || st.producer == nil {
		return
	}
	prod := st.producer
	st.producer = nil
	if e := s.streams[prod.key]; e != nil {
		if _, existed := e.producers[prod]; existed {
			delete(e.producers, prod)
			s.activeStreamsCount.Add(-1)
		}
		s.pruneStreamEntryLocked(prod.key, e)
	}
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
) slotCleanup {
	normSeg := targetSeg
	if normSeg < 0 {
		normSeg = 0
	}
	var cleanup slotCleanup
	if sess != nil {
		if intentRev > sess.intentRev {
			sess.intentRev = intentRev
		}
		if sess.stream != nil || sess.pendingCount > 0 || sess.pendingProducer != nil {
			sess.gen++
			close(sess.genCh)
			sess.genCh = make(chan struct{})
			s.clearSessionPendingProducerLocked(sess, nil)
			s.detachSessionStreamLocked(sess, false, true)
			if sess.teardownStream != nil && sess.teardownStream.slotOwner == sess {
				sess.teardownStream.retainSlotOnExit = false
			}
		}
		s.detachObsoleteSubsLocked(sess, targetKey, targetSeg, intentRev)
		if sess.id > 0 {
			s.cancelObsoleteSessionPrefetchesLocked(sess.id, sess.laneKey.lane, targetKey, normSeg, intentRev)
		}
		cleanup = s.maybeReleaseSlotLocked(sess)
	} else if sessionID > 0 {
		s.cancelObsoleteSessionPrefetchesLocked(sessionID, lane, targetKey, normSeg, intentRev)
	}
	return cleanup
}

func (s *Scheduler) enterStreamWatch(sKey streamIdentity) {
	s.mu.Lock()
	e := s.getOrCreateStreamEntryLocked(sKey)
	e.watchers++
	s.streamWatchers.Add(1)
	if e.notifyCh == nil {
		e.notifyCh = make(chan struct{})
	}
	s.mu.Unlock()
}

func (s *Scheduler) leaveStreamWatch(sKey streamIdentity) {
	s.mu.Lock()
	if e := s.streams[sKey]; e != nil {
		if e.watchers > 0 {
			e.watchers--
			s.streamWatchers.Add(-1)
		}
		if e.watchers == 0 {
			e.notifyCh = nil
			s.pruneStreamEntryLocked(sKey, e)
		}
	}
	s.mu.Unlock()
}

func (s *Scheduler) notifyStream(sKey streamIdentity) {
	if s.streamWatchers.Load() == 0 {
		return
	}
	s.mu.Lock()
	s.notifyStreamLocked(sKey)
	s.mu.Unlock()
}

func (s *Scheduler) notifyStreamLocked(sKey streamIdentity) {
	if s.streamWatchers.Load() == 0 {
		return
	}
	e := s.streams[sKey]
	if e == nil || e.notifyCh == nil {
		return
	}
	close(e.notifyCh)
	if e.watchers > 0 {
		e.notifyCh = make(chan struct{})
	} else {
		e.notifyCh = nil
		s.pruneStreamEntryLocked(sKey, e)
	}
}

func (s *Scheduler) streamNotifyCh(sKey streamIdentity) <-chan struct{} {
	s.mu.RLock()
	var ch <-chan struct{}
	if e := s.streams[sKey]; e != nil {
		ch = e.notifyCh
	}
	s.mu.RUnlock()
	return ch
}
