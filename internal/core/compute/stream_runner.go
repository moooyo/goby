package compute

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/segcache"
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

func (s *Scheduler) nextPeerEventSeq() uint64 {
	return s.peerEventSeq.Add(1)
}

func (s *Scheduler) isStaleLocalIntent(sessionID int64, lane string, intentRev int64) bool {
	if sessionID <= 0 || intentRev <= 0 {
		return false
	}
	s.mu.RLock()
	stale := s.isStaleLocalIntentLocked(sessionID, lane, intentRev)
	s.mu.RUnlock()
	return stale
}

func (s *Scheduler) maxSessionIntentRevLocked(sessionID int64) int64 {
	v := s.intentStates[sessionLaneKey{sessionID: sessionID, lane: "video"}].intentRev
	a := s.intentStates[sessionLaneKey{sessionID: sessionID, lane: "audio"}].intentRev
	return max(v, a)
}

func (s *Scheduler) isStaleLocalIntentLocked(sessionID int64, lane string, intentRev int64) bool {
	if sessionID <= 0 || intentRev <= 0 {
		return false
	}
	st, ok := s.intentStates[sessionLaneKey{sessionID: sessionID, lane: lane}]
	if !ok {
		return false
	}
	if st.intentRev > 0 && intentRev < st.intentRev {
		return true
	}
	if st.stoppedRev > 0 && intentRev <= st.stoppedRev {
		return true
	}
	return false
}

// Keep an LRU of historical lanes instead of scanning every viewer under mu
// on each admission. A lane may become active after being queued; unqueue it
// lazily and put it back only when its session is released. Live sessions
// never lose their ordering fence even if they alone exceed the history cap.
func (s *Scheduler) setIntentStateLocked(key sessionLaneKey, st laneIntentState) {
	st.history = s.intentStates[key].history
	if st.history != nil {
		s.intentHistory.MoveToBack(st.history)
	} else if s.sessions[key] == nil {
		st.history = s.intentHistory.PushBack(key)
	}
	s.intentStates[key] = st
	for len(s.intentStates) > maxIntentStateEntries && s.intentHistory.Len() > 1 {
		old := s.intentHistory.Remove(s.intentHistory.Front()).(sessionLaneKey)
		if s.sessions[old] == nil {
			delete(s.intentStates, old)
		} else {
			active := s.intentStates[old]
			active.history = nil
			s.intentStates[old] = active
		}
	}
}

func (s *Scheduler) recordLocalIntentLocked(sessionID int64, lane string, intentRev int64) bool {
	if sessionID <= 0 || intentRev <= 0 {
		return false
	}
	k := sessionLaneKey{sessionID: sessionID, lane: lane}
	prev := s.intentStates[k]
	advanced := intentRev > prev.intentRev
	if advanced {
		prev.intentRev = intentRev
	}
	prev.lastNodeID = s.nodeID
	s.setIntentStateLocked(k, prev)
	return advanced
}

func (s *Scheduler) isPeerSeqFreshLocked(nodeID string, sessionID int64, lane string, seq uint64) bool {
	prev := s.peerSeenSeq[peerSeqKey{nodeID: nodeID, sessionID: sessionID, lane: lane}]
	if seq == 0 {
		return prev == 0
	}
	return seq > prev
}

func (s *Scheduler) commitPeerSeqLocked(nodeID string, sessionID int64, lane string, seq uint64) {
	k := peerSeqKey{nodeID: nodeID, sessionID: sessionID, lane: lane}
	if _, exists := s.peerSeenSeq[k]; !exists && len(s.peerSeenSeq) >= maxPeerSeenEntries {
		for evictKey := range s.peerSeenSeq {
			delete(s.peerSeenSeq, evictKey)
			break
		}
	}
	s.peerSeenSeq[k] = seq
}

// acceptPeerIntentLocked orders an incoming cross-node control event by
// playback instance, intent revision, lane, and operation scope alongside
// per-sender sequence monotonicity. Stale, duplicate, or ambiguous events are
// rejected before mutating any scheduler state.
func (s *Scheduler) acceptPeerIntentLocked(
	pe seekPreemptEvent,
	op bus.SeekPreemptOp,
	lane string,
	sess *sessionState,
) bool {
	if !s.isPeerSeqFreshLocked(pe.NodeID, pe.SessionID, lane, pe.Seq) {
		return false
	}

	lKey := sessionLaneKey{sessionID: pe.SessionID, lane: lane}
	state := s.intentStates[lKey]
	hasPeerRev := pe.IntentRevision > 0
	hasLocalRev := state.intentRev > 0

	switch {
	case hasPeerRev && hasLocalRev:
		if pe.IntentRevision < state.intentRev {
			return false
		}
		if pe.IntentRevision == state.intentRev {
			if op == bus.SeekPreemptOpStopAll {
				if state.stoppedRev >= pe.IntentRevision {
					return false
				}
				state.stoppedRev = pe.IntentRevision
				state.lastNodeID = pe.NodeID
				s.setIntentStateLocked(lKey, state)
				s.commitPeerSeqLocked(pe.NodeID, pe.SessionID, lane, pe.Seq)
				return true
			}
			if state.stoppedRev >= pe.IntentRevision {
				return false
			}
			if state.lastNodeID == pe.NodeID {
				s.setIntentStateLocked(lKey, state)
				s.commitPeerSeqLocked(pe.NodeID, pe.SessionID, lane, pe.Seq)
				return true
			}
			// Different origin nodes emitting the same intent revision have
			// ambiguous causal order: preserve the current valid local consumer
			// and let bounded idle leases expire genuinely abandoned demand.
			if sess != nil && sess.intentRev < pe.IntentRevision {
				s.commitPeerSeqLocked(pe.NodeID, pe.SessionID, lane, pe.Seq)
				return true
			}
			return false
		}
		state.intentRev = pe.IntentRevision
		if op == bus.SeekPreemptOpStopAll {
			state.stoppedRev = pe.IntentRevision
		}
		state.lastNodeID = pe.NodeID
		s.setIntentStateLocked(lKey, state)
		s.commitPeerSeqLocked(pe.NodeID, pe.SessionID, lane, pe.Seq)
		return true

	case hasPeerRev && !hasLocalRev:
		state.intentRev = pe.IntentRevision
		if op == bus.SeekPreemptOpStopAll {
			state.stoppedRev = pe.IntentRevision
		}
		state.lastNodeID = pe.NodeID
		s.setIntentStateLocked(lKey, state)
		s.commitPeerSeqLocked(pe.NodeID, pe.SessionID, lane, pe.Seq)
		return true

	case !hasPeerRev && hasLocalRev:
		if op != bus.SeekPreemptOpStopAll {
			return false
		}
		if state.intentRev > state.stoppedRev {
			state.stoppedRev = state.intentRev
		}
		state.lastNodeID = pe.NodeID
		s.setIntentStateLocked(lKey, state)
		s.commitPeerSeqLocked(pe.NodeID, pe.SessionID, lane, pe.Seq)
		return true

	default:
		if op != bus.SeekPreemptOpStopAll && sess != nil && (len(sess.subs) > 0 || sess.pendingCount > 0) {
			return false
		}
		s.commitPeerSeqLocked(pe.NodeID, pe.SessionID, lane, pe.Seq)
		return true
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
	if pe.SessionID <= 0 || pe.NodeID == "" || pe.NodeID == s.nodeID || pe.IntentRevision < 0 {
		return
	}
	op := pe.Op
	switch op {
	case bus.SeekPreemptOpSeek, bus.SeekPreemptOpDetach, bus.SeekPreemptOpStopAll:
	default:
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if op == bus.SeekPreemptOpStopAll {
		if pe.IntentRevision > 0 && s.maxSessionIntentRevLocked(pe.SessionID) > pe.IntentRevision {
			s.mu.Unlock()
			return
		}
		for _, lane := range []string{"video", "audio"} {
			sess := s.sessions[sessionLaneKey{sessionID: pe.SessionID, lane: lane}]
			if !s.acceptPeerIntentLocked(pe, op, lane, sess) {
				continue
			}
			s.cancelSessionPrefetchesForLaneLocked(pe.SessionID, lane)
			if sess == nil {
				continue
			}
			sess.gen++
			close(sess.genCh)
			sess.genCh = make(chan struct{})
			s.clearPendingStartLocked(sess, nil)
			s.detachSessionStreamLocked(sess, false, true)
			if sess.teardownStream != nil && sess.teardownStream.slotOwner == sess {
				sess.teardownStream.retainSlotOnExit = false
			}
			s.detachAllSubsLocked(sess)
			s.maybeReleaseSlotLocked(sess)
		}
		s.mu.Unlock()
		return
	}

	lane := pe.Lane
	if lane == "" {
		lane = sessionLaneForStreamKey(pe.StreamKey)
	}
	if lane != "video" && lane != "audio" {
		s.mu.Unlock()
		return
	}
	sess := s.sessions[sessionLaneKey{sessionID: pe.SessionID, lane: lane}]
	if !s.acceptPeerIntentLocked(pe, op, lane, sess) {
		s.mu.Unlock()
		return
	}

	// Whole-lane detach (no replacement StreamKey) detaches all demand on this
	// lane while leaving sibling lanes and shared producers with other
	// subscribers intact.
	if op == bus.SeekPreemptOpDetach && pe.StreamKey == "" {
		s.cancelSessionPrefetchesForLaneLocked(pe.SessionID, lane)
		if sess != nil {
			sess.gen++
			close(sess.genCh)
			sess.genCh = make(chan struct{})
			s.clearPendingStartLocked(sess, nil)
			s.detachSessionStreamLocked(sess, false, true)
			if sess.teardownStream != nil && sess.teardownStream.slotOwner == sess {
				sess.teardownStream.retainSlotOnExit = false
			}
			s.detachAllSubsLocked(sess)
			s.maybeReleaseSlotLocked(sess)
		}
		s.mu.Unlock()
		return
	}

	s.cancelSessionPrefetchesByKeyLocked(pe.SessionID, lane, pe.StreamKey, pe.TargetSegment, pe.IntentRevision)

	if sess == nil {
		s.mu.Unlock()
		return
	}

	newerIntent := pe.IntentRevision > 0 && sess.intentRev < pe.IntentRevision
	preemptStream := false
	if sess.stream != nil {
		if sess.stream.streamKey.String() != pe.StreamKey ||
			!sess.stream.covers(pe.TargetSegment, s.cfg.MaxForwardSkipSegments) ||
			(op == bus.SeekPreemptOpSeek && newerIntent) {
			preemptStream = true
		}
	}
	preemptPending := false
	if sess.pendingStartCh != nil {
		if sess.pendingStreamKey.String() != pe.StreamKey ||
			(pe.TargetSegment >= 0 && (pe.TargetSegment < sess.pendingStartSeg || pe.TargetSegment > sess.pendingStartSeg+s.cfg.MaxForwardSkipSegments)) ||
			newerIntent {
			preemptPending = true
		}
	}
	detachedSubs := s.detachObsoleteSubsByKeyLocked(sess, pe.StreamKey, pe.TargetSegment, pe.IntentRevision)
	if pe.IntentRevision > sess.intentRev {
		sess.intentRev = pe.IntentRevision
	}
	if !preemptStream && !preemptPending && len(detachedSubs) == 0 {
		s.mu.Unlock()
		return
	}

	if preemptPending {
		sess.gen++
		close(sess.genCh)
		sess.genCh = make(chan struct{})
		s.clearPendingStartLocked(sess, nil)
		if sess.teardownStream != nil && sess.teardownStream.slotOwner == sess {
			sess.teardownStream.slotOwner = nil
		}
	}
	if preemptStream && sess.stream != nil {
		s.detachSessionStreamLocked(sess, false, true)
	}
	s.maybeReleaseSlotLocked(sess)
	s.mu.Unlock()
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

func (s *Scheduler) runActiveStream(st *activeStream, req SegmentRequest) {
	defer s.wg.Done()

	runErr := s.runStreamCore(st, req)
	s.finishStream(st, runErr)
}

func (s *Scheduler) runStreamCore(st *activeStream, req SegmentRequest) error {
	if b := s.effectiveBatchSize(req); b > 0 {
		st.batchSize.Store(int32(b))
	}
	runCtx := withBatchModeRecorder(st.ctx, &st.batchSize)

	recordedBatch := false
	segStart := s.nowTime()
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

		if !isFinal {
			if len(chunk) > 0 {
				seg.mu.Lock()
				seg.parts = append(seg.parts, inFlightPart{hdr: hdr, hasHdr: hasHdr, data: chunk})
				seg.totalSize += len(chunk)
				close(seg.notify)
				seg.notify = make(chan struct{})
				seg.mu.Unlock()
			}
			return nil
		}

		// Final chunk/marker for segIdx: assemble the complete immutable raw fMP4
		// segment bytes, verify the stream was not canceled/preempted, commit ONCE
		// to segcache, then mark complete and wake all progressive subscribers.
		seg.mu.Lock()
		if len(chunk) > 0 {
			seg.parts = append(seg.parts, inFlightPart{hdr: hdr, hasHdr: hasHdr, data: chunk})
			seg.totalSize += len(chunk)
		}
		var completeBytes []byte
		assembled := len(seg.parts) > 1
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
		seg.mu.Unlock()

		if err := st.ctx.Err(); err != nil {
			return err
		}
		if st.isPreempted() {
			return ErrPreempted
		}

		key := req.CacheKey(segIdx)
		if len(completeBytes) > 0 {
			putCtx := context.WithoutCancel(st.ctx)
			var err error
			if assembled {
				err = segcache.PutOwned(putCtx, s.cache, key, completeBytes)
			} else {
				// A single part still aliases the runner and live subscribers.
				err = s.cache.Put(putCtx, key, completeBytes)
			}
			if err != nil {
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
		if segIdx >= 0 {
			now := s.nowTime()
			s.recordSegCost(req.Mode, now.Sub(segStart))
			segStart = now
		}

		// If the initiating owner detached while other subscribers kept this
		// producer alive, finish only demanded segments and trim unneeded lookahead.
		if st.shouldTrimAfterEmit(segIdx) {
			return errBatchComplete
		}

		// Init segment does not count toward the media lookahead watermark.
		if segIdx < 0 {
			return nil
		}

		curBatch = int(st.batchSize.Load())
		if curBatch > 0 {
			if segIdx+1 < st.startSeg+curBatch && s.fgWaiters.Load() > 0 {
				if (st.startedAsPrefetch || st.jumpStart || st.isContinuousSeek) && s.yieldSpeculativeLookahead(st, segIdx) {
					return errBatchComplete
				}
			}
			if !recordedBatch && req.SessionID > 0 && !req.SeekByTime {
				recordedBatch = true
				s.mu.Lock()
				if st.isAttachedOwner() {
					s.recordBatchWindowLocked(req.SessionID, st.streamKey, st.startSeg, curBatch, req.IntentRevision)
				}
				s.mu.Unlock()
			}
			// Short-batch mode: stop early if the very next segment in the batch
			// became warm in segcache (e.g. finished by an overlapping peer session)
			// before we reach the batch ceiling.
			if segIdx+1 < st.startSeg+curBatch {
				if segcache.Resident(s.cache, req.CacheKey(segIdx+1)) {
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
			if segcache.Resident(s.cache, req.CacheKey(segIdx+1)) {
				s.overlapSaves.Add(1)
				return errBatchComplete
			}
		}

		// Continuous mode: apply backpressure once lookahead watermark (cursor + LookaheadSegments) is reached.
		for {
			if err := st.ctx.Err(); err != nil {
				return err
			}
			if st.shouldTrimAfterEmit(segIdx) {
				return errBatchComplete
			}
			if segIdx < st.getCursor()+s.cfg.LookaheadSegments {
				segStart = s.nowTime()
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

	runErr := s.runner.RunStreamFrames(runCtx, req, emitPart)
	if errors.Is(runErr, errBatchComplete) {
		return nil
	}
	return runErr
}

// A foreground viewer may queue while a jump, continuous seek, or background
// prefetch/materialization stream is encoding. Shrink coverage atomically with
// subscriber admission so we never cut off an already-subscribed peer.
func (s *Scheduler) yieldSpeculativeLookahead(st *activeStream, segIdx int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fgWaiters.Load() == 0 {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	isBg := st.isPrefetch
	if !isBg && !st.jumpStart && !st.isContinuousSeek {
		return false
	}
	if st.hasUnemittedSubscriberLocked() {
		return false
	}
	st.trimmed = true
	if st.batchSize.Load() > 0 {
		st.batchSize.Store(int32(segIdx - st.startSeg + 1))
	}
	if isBg {
		s.bgYields.Add(1)
	} else {
		s.seekLookaheadYields.Add(1)
	}
	return true
}

func (s *Scheduler) finishStream(st *activeStream, runErr error) {
	st.mu.Lock()
	st.finished = true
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

	// Detach stream and release capacity exactly once AFTER executor exit and
	// BEFORE closing st.done so waiters observe updated slot ownership.
	s.mu.Lock()
	if m := s.byStream[st.streamKey]; m != nil {
		if _, existed := m[st]; existed {
			delete(m, st)
			s.activeStreamsCount.Add(-1)
		}
		if len(m) == 0 {
			delete(s.byStream, st.streamKey)
		}
	}
	owner := st.slotOwner
	retainSlot := st.retainSlotOnExit
	st.slotOwner = nil
	st.retainSlotOnExit = false
	if owner != nil {
		if owner.stream == st {
			owner.stream = nil
		}
		if owner.teardownStream == st {
			owner.teardownStream = nil
		}
	}
	if st.holdsSlot {
		st.holdsSlot = false
		isBg := st.holdsBgSlot
		st.holdsBgSlot = false
		if owner != nil && retainSlot && !s.closed && owner.pendingCount > 0 && !owner.holdsSlot && !isBg && !s.shouldYieldReusedSlotLocked() {
			owner.holdsSlot = true
		} else {
			s.releaseSlotLocked(isBg)
		}
	}
	if owner != nil {
		s.maybeReleaseSlotLocked(owner)
	}
	s.mu.Unlock()

	close(st.done)
}

// Cancellation is on the seek path. Index only the affected session/lane,
// not every viewer in the process. Both mutations require s.mu.
func (s *Scheduler) addBatchLocked(k sessionStreamKey, bt *batchTracker) bool {
	if _, exists := s.sessionBatches[k]; !exists && len(s.sessionBatches) >= maxSessionBatchTrackers {
		for old, tracker := range s.sessionBatches {
			if len(tracker.cancels) == 0 {
				s.removeBatchLocked(old)
				break
			}
		}
		if len(s.sessionBatches) >= maxSessionBatchTrackers {
			return false
		}
	}
	lane := sessionLaneKey{sessionID: k.sessionID, lane: sessionLaneForTrack(k.streamKey.track)}
	if s.batchLanes[lane] == nil {
		s.batchLanes[lane] = make(map[streamIdentity]struct{})
	}
	s.batchLanes[lane][k.streamKey] = struct{}{}
	s.sessionBatches[k] = bt
	return true
}

func (s *Scheduler) removeBatchLocked(k sessionStreamKey) {
	delete(s.sessionBatches, k)
	lane := sessionLaneKey{sessionID: k.sessionID, lane: sessionLaneForTrack(k.streamKey.track)}
	delete(s.batchLanes[lane], k.streamKey)
	if len(s.batchLanes[lane]) == 0 {
		delete(s.batchLanes, lane)
	}
}

func (s *Scheduler) recordBatchWindowLocked(sessionID int64, sKey streamIdentity, batchStart, batchLen int, intentRev int64) {
	if sessionID <= 0 || batchLen <= 0 || s.closed {
		return
	}
	k := sessionStreamKey{sessionID: sessionID, streamKey: sKey}
	bt := s.sessionBatches[k]
	if bt == nil {
		bt = &batchTracker{
			batchStart:      batchStart,
			batchLen:        batchLen,
			prefetchedStart: -1,
			intentRev:       intentRev,
			cancels:         make(map[uint64]func() *activeStream),
		}
		s.addBatchLocked(k, bt)
		return
	}
	if intentRev > 0 && bt.intentRev > intentRev {
		return
	}
	if intentRev > bt.intentRev {
		bt.intentRev = intentRev
		bt.windowGen++
	}
	if batchStart != bt.batchStart {
		// Only overwrite batchStart when advancing to a non-prefetched cold/seek batch,
		// not when a background prefetch records its own window ahead of current playback.
		if bt.prefetchedStart != batchStart {
			bt.batchStart = batchStart
			bt.prefetchedStart = -1
			bt.windowGen++
		}
	}
	if bt.batchLen != batchLen {
		bt.batchLen = batchLen
		bt.windowGen++
	}
}

func (s *Scheduler) cancelSessionPrefetchesForLaneLocked(sessionID int64, lane string) []*activeStream {
	if sessionID <= 0 {
		return nil
	}
	var canceled []*activeStream
	for stream := range s.batchLanes[sessionLaneKey{sessionID: sessionID, lane: lane}] {
		k := sessionStreamKey{sessionID: sessionID, streamKey: stream}
		bt := s.sessionBatches[k]
		if bt == nil {
			s.removeBatchLocked(k)
			continue
		}
		for _, cancelFn := range bt.cancels {
			if st := cancelFn(); st != nil {
				canceled = append(canceled, st)
			}
		}
		s.removeBatchLocked(k)
	}
	return canceled
}

func (s *Scheduler) cancelObsoleteSessionPrefetchesLocked(sessionID int64, lane string, sKey streamIdentity, targetSeg int, intentRev int64) bool {
	if sessionID <= 0 {
		return false
	}
	canceledAny := false
	for stream := range s.batchLanes[sessionLaneKey{sessionID: sessionID, lane: lane}] {
		k := sessionStreamKey{sessionID: sessionID, streamKey: stream}
		bt := s.sessionBatches[k]
		if bt == nil {
			s.removeBatchLocked(k)
			continue
		}
		if intentRev > 0 && bt.intentRev > intentRev {
			continue
		}
		olderIntent := intentRev > 0 && bt.intentRev < intentRev
		if !olderIntent && k.streamKey == sKey && targetSeg >= bt.batchStart && targetSeg < bt.batchStart+2*bt.batchLen {
			continue
		}
		for _, cancelFn := range bt.cancels {
			cancelFn()
			canceledAny = true
		}
		s.removeBatchLocked(k)
	}
	return canceledAny
}

func (s *Scheduler) cancelSessionPrefetchesByKeyLocked(sessionID int64, lane string, streamKeyStr string, targetSeg int, intentRev int64) {
	if sessionID <= 0 {
		return
	}
	for stream := range s.batchLanes[sessionLaneKey{sessionID: sessionID, lane: lane}] {
		k := sessionStreamKey{sessionID: sessionID, streamKey: stream}
		bt := s.sessionBatches[k]
		if bt == nil {
			s.removeBatchLocked(k)
			continue
		}
		if intentRev > 0 && bt.intentRev > intentRev {
			continue
		}
		olderIntent := intentRev > 0 && bt.intentRev < intentRev
		if !olderIntent && k.streamKey.String() == streamKeyStr && targetSeg >= bt.batchStart && targetSeg < bt.batchStart+2*bt.batchLen {
			continue
		}
		for _, cancelFn := range bt.cancels {
			cancelFn()
		}
		s.removeBatchLocked(k)
	}
}

func (s *Scheduler) maybePrefetchNextBatch(req SegmentRequest, sKey streamIdentity) {
	if req.SeekByTime || req.SessionID <= 0 || req.SegmentIndex < 0 {
		return
	}

	lane := sessionLaneForTrack(req.Track)
	k := sessionStreamKey{sessionID: req.SessionID, streamKey: sKey}
	s.mu.RLock()
	if s.closed || (req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) {
		s.mu.RUnlock()
		return
	}
	if bt := s.sessionBatches[k]; bt != nil {
		if bt.batchLen <= 0 || (req.SegmentIndex >= bt.batchStart && req.SegmentIndex < bt.batchStart+bt.batchLen/2) {
			s.mu.RUnlock()
			return
		}
	} else if s.defaultBatchSize() <= 0 {
		s.mu.RUnlock()
		return
	}
	s.mu.RUnlock()

	s.mu.Lock()
	if s.closed || (req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) {
		s.mu.Unlock()
		return
	}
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
			intentRev:       req.IntentRevision,
			cancels:         make(map[uint64]func() *activeStream),
		}
		if !s.addBatchLocked(k, bt) {
			s.mu.Unlock()
			return
		}
	} else if req.IntentRevision > bt.intentRev {
		bt.intentRev = req.IntentRevision
		bt.windowGen++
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
		bt.windowGen++
	} else if req.SegmentIndex >= bt.batchStart+batchLen {
		if req.SegmentIndex < bt.batchStart+2*batchLen {
			bt.batchStart += batchLen
			bt.windowGen++
		} else {
			for id, cancelFn := range bt.cancels {
				cancelFn()
				delete(bt.cancels, id)
			}
			bt.batchStart = req.SegmentIndex
			bt.prefetchedStart = -1
			bt.windowGen++
		}
	}

	watermark := bt.batchStart + batchLen/2
	if req.SegmentIndex < watermark {
		s.mu.Unlock()
		return
	}

	origBT := bt
	origBatchStart := bt.batchStart
	origIntentRev := bt.intentRev
	origWindowGen := bt.windowGen
	nextStart := bt.batchStart + batchLen
	windowEnd := nextStart + batchLen
	if len(req.SegmentSchedule) > 0 {
		windowEnd = min(windowEnd, len(req.SegmentSchedule))
	} else if req.TotalDurationMS > 0 {
		windowEnd = min(windowEnd, int(hls.FixedGridCount(req.TotalDurationMS, req.GridDurationMS)))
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
		if !segcache.Resident(s.cache, req.CacheKey(nextStart)) {
			break
		}
		nextStart++
	}
	if nextStart >= windowEnd {
		return
	}

	s.mu.Lock()
	if s.closed || (req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) {
		s.mu.Unlock()
		return
	}
	bt = s.sessionBatches[k]
	if bt != origBT || bt.windowGen != origWindowGen || bt.batchStart != origBatchStart || bt.batchLen != batchLen || bt.intentRev != origIntentRev || bt.prefetchedStart == nextStart {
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
	bt.cancels[pfID] = func() *activeStream {
		pfCancel()
		return nil
	}
	// Account for the reservation before Close can begin waiting. Even a
	// cache hit or a rejected permit must retire the reservation.
	s.wg.Add(1)
	s.mu.Unlock()

	cleanupPrefetch := func(resetMark bool) {
		defer s.wg.Done()
		pfCancel()
		s.mu.Lock()
		if curBT := s.sessionBatches[k]; curBT == origBT {
			delete(curBT.cancels, pfID)
			if resetMark && curBT.prefetchedStart == nextStart {
				curBT.prefetchedStart = -1
			}
		}
		s.mu.Unlock()
	}

	// Re-check cache right before taking a prefetch permit.
	if segcache.Resident(s.cache, nextKey) {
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
	go func() {
		resetMark := true
		defer func() {
			<-s.prefetchSem
			cleanupPrefetch(resetMark)
		}()

		if pfCtx.Err() != nil {
			return
		}
		if !s.acquirePrefetchSlot() {
			return
		}
		slotReleased := false
		releaseSlot := func() {
			if !slotReleased {
				slotReleased = true
				s.releaseSlot(true)
			}
		}
		defer releaseSlot()

		// Re-check cache and active streams after acquiring slot to avoid duplicate work.
		if segcache.Resident(s.cache, nextKey) {
			resetMark = false
			return
		}
		pfCacheLimit := s.defaultBatchSize()
		if pfCacheLimit > 1 {
			pfCacheLimit = s.probeCacheBoundary(pfCtx, prefetchReq, nextStart, pfCacheLimit)
		}

		s.mu.Lock()
		hasPeer := s.findCoveringPeerLocked(sKey, nextStart, nil) != nil
		if s.closed || pfCtx.Err() != nil || s.hasForegroundWaitersLocked() || s.sessionBatches[k] != origBT ||
			(req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) ||
			hasPeer {
			if hasPeer {
				resetMark = false
			}
			s.mu.Unlock()
			return
		}
		if b := s.defaultBatchSize(); b > 1 {
			if clamped := s.clampBatchAgainstPeersLocked(sKey, nextStart, pfCacheLimit); clamped > 0 && clamped < b {
				prefetchReq.MaxBatchSegments = clamped
				s.overlapSaves.Add(int64(b - clamped))
			}
		}
		st := newActiveStream(s.baseCtx, req.SessionID, sKey, nextStart)
		st.startedAsPrefetch = true
		st.isPrefetch = true
		st.holdsSlot = true
		st.holdsBgSlot = true
		slotReleased = true
		origBT.cancels[pfID] = func() *activeStream {
			pfCancel()
			if st.detachPrefetch() {
				st.cancel()
				return st
			}
			return nil
		}
		if b := s.effectiveBatchSize(prefetchReq); b > 0 {
			st.batchSize.Store(int32(b))
		}
		if s.byStream[sKey] == nil {
			s.byStream[sKey] = make(map[*activeStream]struct{})
		}
		s.byStream[sKey][st] = struct{}{}
		s.activeStreamsCount.Add(1)
		s.notifyCacheUpdateLocked()
		s.mu.Unlock()

		runErr := s.runStreamCore(st, prefetchReq)
		if runErr == nil || segcache.Resident(s.cache, nextKey) {
			resetMark = false
		}
		s.finishStream(st, runErr)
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

// acquireSlotForSegment acquires a pool slot through the bounded deadline- and
// cost-aware fair arbiter while keeping the waiter's queue entry across
// cacheNotify wakeups so peers filling segcache or starting a covering stream
// wake waiters immediately without barging or priority inversion.
func (s *Scheduler) acquireSlotForSegment(
	ctx context.Context,
	preemptCh <-chan struct{},
	sess *sessionState,
	req SegmentRequest,
	sKey streamIdentity,
	key segcache.SegmentKey,
	cls slotClass,
	seqContinuation bool,
) (cachedData []byte, peerReady bool, acquired bool, err error) {
	// At a cold burst the fair queues are still empty. Give already-runnable
	// sequential requests one turn before a jump/scrub can take a slot.
	// Never sleep, hold a slot or disturb the order of existing waiters.
	if (cls == slotClassSeek || cls == slotClassContinuousSeek) && s.fgWaiters.Load() == 0 {
		runtime.Gosched()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false, false, ErrSchedulerClosed
	}
	if s.tryFastAcquireForegroundSlotLocked() {
		s.mu.Unlock()
		return nil, false, true, nil
	}
	now := s.nowTime()
	spec := s.buildSlotDemandSpecLocked(ctx, sess, req, cls, seqContinuation, now)
	w := s.enqueueSlotWaiterLocked(spec, now)
	s.mu.Unlock()

	timer := time.NewTimer(s.cfg.QueueTimeout)
	defer timer.Stop()

	for {
		notifyCh := s.cacheNotifyCh()
		if data, cerr := segcache.LocalStore(s.cache).Get(ctx, key); cerr == nil {
			s.cancelSlotWaiter(w)
			return data, false, false, nil
		}
		s.mu.RLock()
		hasPeer := !s.closed && s.findCoveringPeerLocked(sKey, key.Index, nil) != nil
		s.mu.RUnlock()
		if hasPeer {
			s.cancelSlotWaiter(w)
			return nil, true, false, nil
		}

		select {
		case <-w.grantCh:
			return nil, false, true, nil
		case <-notifyCh:
			continue
		case <-preemptCh:
			s.cancelSlotWaiter(w)
			return nil, false, false, ErrPreempted
		case <-ctx.Done():
			s.cancelSlotWaiter(w)
			return nil, false, false, ctx.Err()
		case <-s.baseCtx.Done():
			s.cancelSlotWaiter(w)
			return nil, false, false, ErrSchedulerClosed
		case <-timer.C:
			if data, cerr := segcache.LocalStore(s.cache).Get(ctx, key); cerr == nil {
				s.cancelSlotWaiter(w)
				return data, false, false, nil
			}
			s.cancelSlotWaiter(w)
			s.poolBusyRejects.Add(1)
			return nil, false, false, ErrPoolBusy
		}
	}
}

func (s *Scheduler) acquirePrefetchSlot() bool {
	s.mu.Lock()
	ok := s.tryAcquirePrefetchSlotLocked()
	s.mu.Unlock()
	return ok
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

func (s *Scheduler) findCoveringPendingStartSessionLocked(sKey streamIdentity, segIdx int, exclude *sessionState) *sessionState {
	maxSkip := s.crossSessionForwardSkip()
	for peerSess := range s.pendingByStream[sKey] {
		if peerSess == exclude || peerSess.pendingStartCh == nil {
			continue
		}
		if pendingStartCovers(peerSess.pendingStreamKey, peerSess.pendingStartSeg, sKey, segIdx, maxSkip) {
			return peerSess
		}
	}
	return nil
}

func (s *Scheduler) findCoveringPendingStartLocked(sKey streamIdentity, segIdx int, exclude *sessionState) chan struct{} {
	if peerSess := s.findCoveringPendingStartSessionLocked(sKey, segIdx, exclude); peerSess != nil {
		return peerSess.pendingStartCh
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
		if segcache.Resident(s.cache, req.CacheKey(startSeg+k)) {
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

// waitBusyBackoff waits up to wait before retrying after a backend ErrPoolBusy
// rejection while still waking early if key becomes warm in local segcache or
// a covering peer stream launches. Unrelated cacheNotify events (such as other
// sessions retrying) do not break the backoff timer, preventing busy-spin storms.
func (s *Scheduler) waitBusyBackoff(
	ctx context.Context,
	preemptCh <-chan struct{},
	sKey streamIdentity,
	key segcache.SegmentKey,
	wait time.Duration,
) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()

	_, hasResident := segcache.LocalStore(s.cache).(interface {
		Resident(segcache.SegmentKey) bool
	})
	for {
		notifyCh := s.cacheNotifyCh()
		if hasResident {
			if segcache.Resident(s.cache, key) {
				return nil
			}
		} else if _, cerr := segcache.LocalStore(s.cache).Get(ctx, key); cerr == nil {
			return nil
		}
		s.mu.RLock()
		hasPeer := !s.closed && s.findCoveringPeerLocked(sKey, key.Index, nil) != nil
		s.mu.RUnlock()
		if hasPeer {
			return nil
		}

		select {
		case <-notifyCh:
			continue
		case <-timer.C:
			return nil
		case <-preemptCh:
			return ErrPreempted
		case <-ctx.Done():
			return ctx.Err()
		case <-s.baseCtx.Done():
			return ErrSchedulerClosed
		}
	}
}

// maybeReleaseSlotLocked returns the session's compute slot to the fair slot
// arbiter once neither an active stream nor any pending seek/start goroutine
// remains, and removes the session entry once any draining teardownStream and
// active subscriptions have also exited. Caller must hold s.mu.
func (s *Scheduler) maybeReleaseSlotLocked(sess *sessionState) {
	if sess.stream == nil && sess.pendingCount == 0 {
		if sess.holdsSlot {
			sess.holdsSlot = false
			s.releaseSlotLocked(false)
		}
		if sess.teardownStream == nil && len(sess.subs) == 0 && s.sessions[sess.laneKey] == sess {
			delete(s.sessions, sess.laneKey)
			if st, ok := s.intentStates[sess.laneKey]; ok {
				s.setIntentStateLocked(sess.laneKey, st)
			}
		}
	}
}
