package compute

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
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
	s.setIntentStateLocked(k, prev)
	return advanced
}

const (
	maxInlineInitSegmentBytes    = 32 << 10
	maxCompactTranscodeArenaSize = 512 * 1024
)

var errBatchComplete = errors.New("compute: short batch complete")

func (s *Scheduler) defaultBatchSize() int {
	if s.cfg.BatchSegments > 0 {
		return s.cfg.BatchSegments
	}
	if br, ok := s.runner.(BatchRunner); ok {
		if b := br.BatchSize(); b > 0 {
			return b
		}
	}
	return DefaultRemoteBatchSegments
}

func (s *Scheduler) effectiveBatchSize(req SegmentRequest) int {
	b := s.defaultBatchSize()
	if req.MaxBatchSegments > 0 {
		b = min(b, req.MaxBatchSegments)
	}
	return req.limitBatchToEOF(b)
}

func (s *Scheduler) runActiveStream(st *activeStream, req SegmentRequest, releaseBurn func()) {
	defer s.wg.Done()
	if releaseBurn != nil {
		defer releaseBurn()
	}

	runErr := s.runStreamCore(st, req)
	s.finishStream(st, runErr)
}

func (s *Scheduler) runStreamCore(st *activeStream, req SegmentRequest) error {
	if b := s.effectiveBatchSize(req); b > 0 {
		st.batchSize.Store(int32(b))
	}
	runCtx := withBatchModeRecorder(st.ctx, &st.batchSize)

	var recordedEpoch uint64 = ^uint64(0)
	emitArenaPart := func(segIdx int, part StreamPart, isFinal bool) error {
		if err := st.ctx.Err(); err != nil {
			return err
		}
		if st.isPreempted() {
			return ErrPreempted
		}
		curEpoch := st.activeSeekEpoch()
		partEpoch := uint64(part.Header.StreamEpoch)
		if curEpoch > 0 && partEpoch < curEpoch {
			// Discard stale pre-seek fragments still draining from the output
			// pipe before the worker's in-place SeekReset barrier arrives.
			return nil
		}

		startSeg, curBatch, epochOK := st.windowBoundsForEpoch(partEpoch)
		if !epochOK {
			return nil
		}
		if curBatch > 0 && segIdx >= startSeg+curBatch {
			return errBatchComplete
		}

		seg, alreadyEmitted, staleEpoch := st.getOrCreateInFlightForEpoch(segIdx, partEpoch)
		if staleEpoch || alreadyEmitted {
			return nil
		}

		if part.Arena != nil && !st.retainArena(part.Arena, partEpoch) {
			return nil
		}

		hdr := part.Header
		hasHdr := segIdx >= 0 && hdr.Type == mediaframe.TypePart
		plen := int(part.Len())

		if !isFinal {
			if plen > 0 {
				seg.mu.Lock()
				seg.parts = append(seg.parts, inFlightPart{
					hdr:    hdr,
					hasHdr: hasHdr,
					data:   part.Data,
					arena:  part.Arena,
					offset: part.Offset,
					length: part.Length,
				})
				seg.totalSize += plen
				close(seg.notify)
				seg.notify = make(chan struct{})
				seg.mu.Unlock()
			}
			return nil
		}

		// Final chunk/marker for segIdx: if all parts are contiguous in the same
		// ArenaFile, register directly into segcache with zero Go heap allocation
		// or byte copying; otherwise assemble the immutable byte slice once.
		seg.mu.Lock()
		if plen > 0 {
			seg.parts = append(seg.parts, inFlightPart{
				hdr:    hdr,
				hasHdr: hasHdr,
				data:   part.Data,
				arena:  part.Arena,
				offset: part.Offset,
				length: part.Length,
			})
			seg.totalSize += plen
		}
		var (
			coalesced arenaRangeCoalescer
			readErr   error
		)
		for _, p := range seg.parts {
			if err := coalesced.add(p.arena, p.offset, p.length, p.data, seg.totalSize); err != nil {
				readErr = err
				break
			}
		}
		if readErr == nil && segIdx == -1 {
			// Copy small init.mp4 out of the shared ArenaFile so a ~1 KiB init
			// segment never pins a multi-segment memfd batch in segcache.
			readErr = coalesced.materializeIfAtMost(maxInlineInitSegmentBytes)
		}
		seg.mu.Unlock()
		if readErr != nil {
			return readErr
		}

		if err := st.ctx.Err(); err != nil {
			return err
		}
		if st.isPreempted() {
			return ErrPreempted
		}

		key := req.CacheKey(segIdx)
		if coalesced.arena != nil && coalesced.length > 0 {
			putCtx := context.WithoutCancel(st.ctx)
			batchCap := curBatch
			if batchCap <= 0 {
				batchCap = s.defaultBatchSize()
			}
			var perr error
			if req.Mode == ModeAudioCMAF || batchCap <= 1 || coalesced.length <= maxCompactTranscodeArenaSize {
				// Compact audio, single-segment seek bursts, and small segments into
				// RingStore's rotating shared ArenaFile pool so transient per-batch
				// memfd FDs are released promptly while keeping zero-copy sendfile(2).
				perr = segcache.PutArenaSegmentCompact(putCtx, s.cache, key, coalesced.arena, coalesced.offset, coalesced.length)
			} else {
				perr = segcache.PutArenaSegment(putCtx, s.cache, key, coalesced.arena, coalesced.offset, coalesced.length)
			}
			if perr != nil {
				return perr
			}
			s.notifyStream(st.streamKey)
		} else if len(coalesced.buf) > 0 {
			putCtx := context.WithoutCancel(st.ctx)
			var err error
			if coalesced.assembled {
				err = segcache.PutOwned(putCtx, s.cache, key, coalesced.buf)
			} else {
				// A single part still aliases the runner and live subscribers.
				err = s.cache.Put(putCtx, key, coalesced.buf)
			}
			if err != nil {
				return err
			}
			s.notifyStream(st.streamKey)
		}

		seg.mu.Lock()
		seg.complete = true
		close(seg.notify)
		seg.notify = make(chan struct{})
		seg.mu.Unlock()

		if !st.recordEmitForEpoch(segIdx, partEpoch) {
			return nil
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

		startSeg, curBatch, epochOK = st.windowBoundsForEpoch(partEpoch)
		if !epochOK {
			return nil
		}
		if curBatch <= 0 {
			curBatch = s.defaultBatchSize()
		}
		if segIdx+1 < startSeg+curBatch && !s.usesDedicatedAudioPool(req.Mode) && s.fgWaiters.Load() > 0 {
			shouldYield := st.jumpStart.Load() || st.startedAsPrefetch || (segIdx-startSeg+1) >= contendedSequentialBatchSegments
			if shouldYield && s.yieldSpeculativeLookahead(st, segIdx) {
				return errBatchComplete
			}
		}
		if recordedEpoch != curEpoch && req.SessionID > 0 && !st.seekByTime.Load() && !st.burstClamped.Load() {
			recordedEpoch = curEpoch
			s.mu.Lock()
			if st.isAttachedOwner() {
				activeRev := st.intentRev.Load()
				if bt := s.sessionBatches[sessionStreamKey{sessionID: req.SessionID, streamKey: st.streamKey}]; bt != nil && bt.intentRev > activeRev {
					activeRev = bt.intentRev
				}
				if activeRev == 0 || !s.isStaleLocalIntentLocked(req.SessionID, sessionLaneForTrack(req.Track), activeRev) {
					s.recordBatchWindowLocked(req.SessionID, st.streamKey, startSeg, curBatch, activeRev)
				}
			}
			s.mu.Unlock()
		}
		// Stop early if the very next segment in the batch is already warm in
		// segcache (e.g. finished by an overlapping peer session) before we reach
		// the batch ceiling.
		if segIdx+1 < startSeg+curBatch {
			if segcache.Resident(s.cache, req.CacheKey(segIdx+1)) {
				s.overlapSaves.Add(int64((startSeg + curBatch) - (segIdx + 1)))
				return errBatchComplete
			}
		}
		// Never stall on lookahead backpressure so the worker completes the
		// bounded short batch at full speed and releases its GPU slot immediately.
		return nil
	}

	var runErr error
	if sr, ok := s.runner.(SeekableArenaBackendRunner); ok {
		inHandle := st.pinnedHandle
		st.pinnedHandle = nil
		var retained *gpupool.Handle
		retained, runErr = sr.RunSeekableStreamWithHandle(runCtx, req, inHandle, st.setLiveSeek, emitArenaPart)
		st.clearLiveSeek()
		st.pinnedHandle = retained
	} else {
		if st.pinnedHandle != nil {
			st.pinnedHandle.Release()
			st.pinnedHandle = nil
		}
		if ar, ok := s.runner.(ArenaBackendRunner); ok {
			runErr = ar.RunStreamArenaFrames(runCtx, req, emitArenaPart)
		} else {
			runErr = s.runner.RunStreamFrames(runCtx, req, func(segIdx int, hdr mediaframe.Header, chunk []byte, isFinal bool) error {
				return emitArenaPart(segIdx, StreamPart{Header: hdr, Data: chunk}, isFinal)
			})
		}
	}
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
	st.liveSeek = nil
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
	releaseArenas := st.releaseArenasIfIdleLocked()
	st.mu.Unlock()
	releaseRetainedArenas(releaseArenas)
	st.cancel()

	retainedHandle := st.pinnedHandle
	st.pinnedHandle = nil
	var (
		handlesToRelease []*gpupool.Handle
		waitersToWake    []*slotWaiter
	)
	audioSlotsToRelease := 0

	// Detach stream and release capacity exactly once AFTER executor exit and
	// BEFORE closing st.done so waiters observe updated slot ownership.
	s.mu.Lock()
	s.removeRunningProducerLocked(st)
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
	if st.holdsAudioSlot {
		st.holdsAudioSlot = false
		if owner != nil && retainSlot && !s.closed && owner.pendingCount > 0 && !owner.holdsAudioSlot {
			owner.holdsAudioSlot = true
			if retainedHandle != nil && retainedHandle.Alive() {
				if owner.pinnedHandle != nil {
					handlesToRelease = append(handlesToRelease, owner.pinnedHandle)
				}
				owner.pinnedHandle = retainedHandle
				retainedHandle = nil
			}
		} else {
			audioSlotsToRelease++
		}
	}
	if st.holdsSlot {
		st.holdsSlot = false
		isBg := st.holdsBgSlot
		st.holdsBgSlot = false
		if owner != nil && retainSlot && !s.closed && owner.pendingCount > 0 && !owner.holdsSlot && !isBg && !s.shouldYieldReusedSlotLocked() {
			owner.holdsSlot = true
			if retainedHandle != nil && retainedHandle.Alive() {
				if owner.pinnedHandle != nil {
					handlesToRelease = append(handlesToRelease, owner.pinnedHandle)
				}
				owner.pinnedHandle = retainedHandle
				retainedHandle = nil
			}
		} else if w := s.releaseSlotDeferredLocked(isBg, st.warmStreamKey); w != nil {
			waitersToWake = append(waitersToWake, w)
		}
	}
	if owner != nil {
		oc := s.maybeReleaseSlotLocked(owner)
		if oc.handle != nil {
			handlesToRelease = append(handlesToRelease, oc.handle)
		}
		if oc.waiter != nil {
			waitersToWake = append(waitersToWake, oc.waiter)
		}
		if oc.audioSlot {
			audioSlotsToRelease++
		}
	}
	s.mu.Unlock()

	// Return warm gpupool.Handles to idleList BEFORE waking queued EDF waiters
	// so saturated workers hit the warm affinity fast path in gpupool.Checkout.
	if retainedHandle != nil {
		retainedHandle.Release()
	}
	for _, h := range handlesToRelease {
		h.Release()
	}
	for _, w := range waitersToWake {
		w.grantCh <- struct{}{}
	}
	for range audioSlotsToRelease {
		s.releaseAudioSlot()
	}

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
	if _, existed := s.sessionBatches[k]; !existed {
		s.activeBatchCount.Add(1)
	}
	s.sessionBatches[k] = bt
	return true
}

func (s *Scheduler) removeBatchLocked(k sessionStreamKey) {
	if _, existed := s.sessionBatches[k]; existed {
		delete(s.sessionBatches, k)
		s.activeBatchCount.Add(-1)
	}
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

func (s *Scheduler) maybePrefetchNextBatch(req SegmentRequest, sKey streamIdentity) {
	s.maybePrefetchNextBatchWithBuilder(req, sKey, nil)
}

func (s *Scheduler) maybePrefetchNextBatchWithBuilder(
	req SegmentRequest,
	sKey streamIdentity,
	buildReq func(ctx context.Context) (SegmentRequest, error),
) {
	if req.SeekByTime || req.SessionID <= 0 || req.SegmentIndex < 0 {
		return
	}

	lane := sessionLaneForTrack(req.Track)
	k := sessionStreamKey{sessionID: req.SessionID, streamKey: sKey}
	var (
		origBT         *batchTracker
		origBatchStart int
		origIntentRev  int64
		origWindowGen  uint64
		batchLen       int
		nextStart      int
		probedFromRead bool
	)

	s.mu.RLock()
	if s.closed || (req.IntentRevision > 0 && s.isStaleLocalIntentLocked(req.SessionID, lane, req.IntentRevision)) {
		s.mu.RUnlock()
		return
	}
	if bt := s.sessionBatches[k]; bt != nil {
		if bt.batchLen <= 0 {
			s.mu.RUnlock()
			return
		}
		if req.SegmentIndex >= bt.batchStart && req.SegmentIndex < bt.batchStart+bt.batchLen && req.IntentRevision <= bt.intentRev {
			if req.SegmentIndex < bt.batchStart+bt.batchLen/2 || bt.prefetchedStart >= bt.batchStart+bt.batchLen {
				s.mu.RUnlock()
				return
			}
			origBT = bt
			origBatchStart = bt.batchStart
			origIntentRev = bt.intentRev
			origWindowGen = bt.windowGen
			batchLen = bt.batchLen
			nextStart = bt.batchStart + bt.batchLen
			probedFromRead = true
		}
	} else if s.defaultBatchSize() <= 0 {
		s.mu.RUnlock()
		return
	}
	s.mu.RUnlock()

	if !probedFromRead {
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
		batchLen = bt.batchLen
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

		origBT = bt
		origBatchStart = bt.batchStart
		origIntentRev = bt.intentRev
		origWindowGen = bt.windowGen
		nextStart = bt.batchStart + batchLen
		s.mu.Unlock()
	}

	windowEnd := nextStart + batchLen
	if len(req.SegmentSchedule) > 0 {
		windowEnd = min(windowEnd, len(req.SegmentSchedule))
	} else if req.TotalDurationMS > 0 {
		windowEnd = int(min(int64(windowEnd), cmaf.NewFixedGridSchedule(req.TotalDurationMS, req.GridDurationMS).Count()))
	}
	if nextStart >= windowEnd {
		return
	}

	// Advance nextStart past any prefix of the next batch window that is already
	// warm in shared segcache so staggered sessions prefetch only the uncached gap
	// instead of abandoning prefetch or re-encoding warm segments.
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
	bt := s.sessionBatches[k]
	if bt != origBT || bt.windowGen != origWindowGen || bt.batchStart != origBatchStart || bt.batchLen != batchLen || bt.intentRev != origIntentRev || bt.prefetchedStart == nextStart {
		s.mu.Unlock()
		return
	}
	nextKey := req.CacheKey(nextStart)
	if s.findCoveringProducerLocked(sKey, nextStart, nil, nil) != nil {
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

	useAudioPool := s.usesDedicatedAudioPool(req.Mode)
	var prefetchReq SegmentRequest
	if buildReq == nil {
		prefetchReq = cloneRequestForSegment(req, nextStart)
	}
	go func() {
		resetMark := true
		defer func() {
			<-s.prefetchSem
			cleanupPrefetch(resetMark)
		}()

		if pfCtx.Err() != nil {
			return
		}
		if useAudioPool {
			if !s.tryAcquireAudioPrefetchSlot() {
				return
			}
		} else if !s.acquirePrefetchSlot() {
			return
		}
		slotReleased := false
		releaseSlot := func() {
			if !slotReleased {
				slotReleased = true
				if useAudioPool {
					s.releaseAudioSlot()
				} else {
					s.releaseSlot(true)
				}
			}
		}
		defer releaseSlot()

		// Re-check cache and active streams after acquiring slot to avoid duplicate work.
		if segcache.Resident(s.cache, nextKey) {
			resetMark = false
			return
		}
		if buildReq != nil {
			built, berr := buildReq(pfCtx)
			if berr != nil {
				return
			}
			normBuilt, nerr := built.normalized()
			if nerr != nil {
				return
			}
			prefetchReq = cloneRequestForSegment(normBuilt, nextStart)
		}
		pfCacheLimit := s.defaultBatchSize()
		if pfCacheLimit > 1 {
			pfCacheLimit = s.probeCacheBoundary(pfCtx, prefetchReq, nextStart, pfCacheLimit)
		}
		var releaseBurn func()
		if prefetchReq.PinBurnAssets != nil {
			rb, pinErr := prefetchReq.PinBurnAssets(pfCtx)
			if pinErr != nil {
				return
			}
			releaseBurn = rb
			prefetchReq.PinBurnAssets = nil
			defer func() {
				if releaseBurn != nil {
					releaseBurn()
				}
			}()
		}

		s.mu.Lock()
		hasPeer := s.findCoveringProducerLocked(sKey, nextStart, nil, nil) != nil
		if s.closed || pfCtx.Err() != nil || (!useAudioPool && s.hasForegroundWaitersLocked()) || s.sessionBatches[k] != origBT ||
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
		st.warmStreamKey = StreamKeyForRequest(prefetchReq)
		st.startedAsPrefetch = true
		st.isPrefetch = true
		st.intentRev.Store(req.IntentRevision)
		if useAudioPool {
			st.holdsAudioSlot = true
		} else {
			st.holdsSlot = true
			st.holdsBgSlot = true
		}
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
		s.registerRunningProducerLocked(sKey, st)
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
			ws.StartMS += deltaMS
		} else {
			ws.StartMS = int64(targetSeg) * cp.GridDurationMS
		}
		if ws.DurationMS > 0 {
			ws.DurationMS -= deltaMS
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
		if as.DurationMS > 0 && len(cp.SegmentSchedule) == 0 {
			as.DurationMS -= deltaMS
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
) (cachedHandle *segcache.SegmentHandle, peerReady bool, acquired bool, waited bool, err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false, false, false, ErrSchedulerClosed
	}
	if s.tryFastAcquireForegroundSlotLocked() {
		s.mu.Unlock()
		return nil, false, true, false, nil
	}
	now := s.nowTime()
	spec := s.buildSlotDemandSpecLocked(ctx, sess, req, now)
	w := s.enqueueSlotWaiterLocked(spec, now)
	s.mu.Unlock()

	timer := time.NewTimer(s.cfg.QueueTimeout)
	defer timer.Stop()

	s.enterStreamWatch(sKey)
	defer s.leaveStreamWatch(sKey)

	for {
		notifyCh := s.streamNotifyCh(sKey)
		if h, hit := s.openCachedHandle(ctx, key); hit {
			s.cancelSlotWaiter(w)
			return h, false, false, true, nil
		}
		s.mu.RLock()
		hasPeer := !s.closed && s.findCoveringRunningStreamLocked(sKey, key.Index, nil) != nil
		s.mu.RUnlock()
		if hasPeer {
			s.cancelSlotWaiter(w)
			return nil, true, false, true, nil
		}

		select {
		case <-w.grantCh:
			return nil, false, true, true, nil
		case <-notifyCh:
			continue
		case <-preemptCh:
			s.cancelSlotWaiter(w)
			return nil, false, false, true, ErrPreempted
		case <-ctx.Done():
			s.cancelSlotWaiter(w)
			return nil, false, false, true, ctx.Err()
		case <-s.baseCtx.Done():
			s.cancelSlotWaiter(w)
			return nil, false, false, true, ErrSchedulerClosed
		case <-timer.C:
			if h, hit := s.openCachedHandle(ctx, key); hit {
				s.cancelSlotWaiter(w)
				return h, false, false, true, nil
			}
			s.cancelSlotWaiter(w)
			s.poolBusyRejects.Add(1)
			return nil, false, false, true, ErrPoolBusy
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

func (s *Scheduler) findCoveringRunningStreamLocked(sKey streamIdentity, segIdx int, exclude *activeStream) *activeStream {
	e := s.streams[sKey]
	if e == nil {
		return nil
	}
	maxSkip := s.crossSessionForwardSkip()
	for prod := range e.producers {
		if prod.phase != producerRunning || prod.stream == nil || prod.stream == exclude {
			continue
		}
		if prod.stream.covers(segIdx, maxSkip) {
			return prod.stream
		}
	}
	return nil
}

// findCoveringProducerLocked searches s.streams[sKey] for a producer covering
// segIdx, preferring an already-running stream over a pending/starting producer.
// Caller must hold s.mu (read or write).
func (s *Scheduler) findCoveringProducerLocked(
	sKey streamIdentity,
	segIdx int,
	excludeStream *activeStream,
	excludeOwner *sessionState,
) *streamProducer {
	e := s.streams[sKey]
	if e == nil {
		return nil
	}
	maxSkip := s.crossSessionForwardSkip()
	var pendingMatch *streamProducer
	for prod := range e.producers {
		if prod.phase == producerRunning {
			if prod.stream != nil && prod.stream != excludeStream && prod.stream.covers(segIdx, maxSkip) {
				return prod
			}
			continue
		}
		if pendingMatch == nil && prod.owner != excludeOwner &&
			pendingStartCovers(prod.key, prod.startSeg, sKey, segIdx, maxSkip) {
			pendingMatch = prod
		}
	}
	return pendingMatch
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
	e := s.streams[sKey]
	if e == nil {
		return limit
	}
	for k := 1; k < limit; k++ {
		target := startSeg + k
		for prod := range e.producers {
			if prod.phase == producerRunning && prod.stream != nil && prod.stream.covers(target, s.cfg.MaxForwardSkipSegments) {
				return k
			}
		}
	}
	return limit
}

// maybeReleaseSlotLocked returns the session's compute slot to the fair slot
// arbiter once neither an active stream nor any pending seek/start goroutine
// remains, removes the session entry once any draining teardownStream and
// active subscriptions have also exited, and returns any pinned helper handle
// that the caller must Release() after unlocking s.mu. Caller must hold s.mu.
func (s *Scheduler) maybeReleaseSlotLocked(sess *sessionState) slotCleanup {
	var cleanup slotCleanup
	if sess.stream == nil && sess.pendingCount == 0 {
		if sess.pinnedHandle != nil {
			cleanup.handle = sess.pinnedHandle
			sess.pinnedHandle = nil
		}
		if sess.holdsSlot {
			sess.holdsSlot = false
			cleanup.waiter = s.releaseSlotDeferredLocked(false, "")
		}
		if sess.holdsAudioSlot {
			sess.holdsAudioSlot = false
			cleanup.audioSlot = true
		}
		if sess.teardownStream == nil && len(sess.subs) == 0 && s.sessions[sess.laneKey] == sess {
			s.deleteSessionLocked(sess.laneKey)
			if st, ok := s.intentStates[sess.laneKey]; ok {
				s.setIntentStateLocked(sess.laneKey, st)
			}
		}
	}
	return cleanup
}
