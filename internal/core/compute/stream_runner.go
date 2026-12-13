package compute

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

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
			s.clearPendingStartLocked(sess, nil)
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
		s.clearPendingStartLocked(sess, nil)
	}
	if preemptStream && sess.stream != nil {
		if sess.stream.markPreempted() {
			sess.stream.cancel()
			s.preemptions.Add(1)
		}
	}
	s.mu.Unlock()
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
		if _, existed := m[st]; existed {
			delete(m, st)
			s.activeStreamsCount.Add(-1)
		}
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

	k := sessionStreamKey{sessionID: req.SessionID, streamKey: sKey}
	s.mu.RLock()
	if s.closed {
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
	if s.closed {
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
		s.activeStreamsCount.Add(1)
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
		s.mu.RLock()
		hasPeer := !s.closed && s.findCoveringPeerLocked(sKey, key.Index, nil) != nil
		s.mu.RUnlock()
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
	for peerSess := range s.pendingByStream[sKey] {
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
