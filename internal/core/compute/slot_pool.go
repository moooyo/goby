package compute

import (
	"container/list"
	"context"
	"time"
)

// slotClass classifies foreground Scheduler compute slot demand for weighted
// fair admission. Background watermark prefetches acquire opportunistically via
// acquirePrefetchSlot without queueing against foreground requests.
type slotClass int

const (
	slotClassSequential slotClass = iota
	slotClassSeek
	slotClassContinuousSeek
	slotClassCount
)

const (
	// sequentialFairBurst caps consecutive sequential grants while seeks wait so
	// normal sequential playback gets strong priority without starving seekers.
	sequentialFairBurst = 3
	// seekFairBurst caps consecutive committed-seek grants while continuous
	// scrubbers wait so active scrubbers still make bounded progress.
	seekFairBurst = 2
	// maxSeqUrgentBurst bounds consecutive deadline-urgent sequential grants when
	// another class also has a deadline-urgent waiter so urgent seeks never starve.
	maxSeqUrgentBurst = sequentialFairBurst + 2
	// maxUrgentCrossClassBurst bounds consecutive cross-class deadline rescues so
	// short-deadline seeks cannot starve sequential playback.
	maxUrgentCrossClassBurst = 1
	// maxDemandBoostWaiters caps the shared-demand priority credit for a hot cold
	// start so a popular segment cannot starve solo viewers.
	maxDemandBoostWaiters = 8
	// jumpFairnessWindow bounds how long discontinuous seeks on a lane stay
	// classified as repeated/continuous scrubbing.
	jumpFairnessWindow = 4 * time.Second

	defaultVideoSegCostPrior = 50 * time.Millisecond
	defaultAudioSegCostPrior = 10 * time.Millisecond
	minObservedSegCost       = 1 * time.Millisecond
	maxObservedSegCost       = 30 * time.Second
	minPriorityCreditUnit    = 25 * time.Millisecond
	maxPriorityCreditUnit    = 500 * time.Millisecond
	minUrgentDeadlineMargin  = 250 * time.Millisecond
)

type slotDemandSpec struct {
	class           slotClass
	owner           *sessionState
	hardDeadline    time.Time
	waitBudget      time.Duration
	estSegCost      time.Duration
	estBatchCost    time.Duration
	seqContinuation bool
	demandCount     int
}

// slotWaiter represents a queued foreground request in a per-class wait list.
// Waiters keep their queue entry across cacheNotify wakeups so cache activity
// never resets arrival order or enables barging, while bounded deadline,
// observable shared demand, sequential continuity, and estimated cost govern
// selection without starvation.
type slotWaiter struct {
	class           slotClass
	owner           *sessionState
	seq             uint64
	enqueuedAt      time.Time
	hardDeadline    time.Time
	waitBudget      time.Duration
	estSegCost      time.Duration
	estBatchCost    time.Duration
	seqContinuation bool
	demandCount     int
	grantCh         chan struct{}
	elem            *list.Element
	granted         bool
	removed         bool
}

func (s *Scheduler) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Scheduler) recordSegCost(mode string, d time.Duration) {
	if s == nil {
		return
	}
	if d < minObservedSegCost {
		d = minObservedSegCost
	} else if d > maxObservedSegCost {
		d = maxObservedSegCost
	}
	target := &s.videoSegCostNS
	if mode == ModeAudioCMAF {
		target = &s.audioSegCostNS
	}
	sample := d.Nanoseconds()
	for {
		prev := target.Load()
		next := sample
		if prev > 0 {
			next = (prev*3 + sample) / 4
		}
		if target.CompareAndSwap(prev, next) {
			return
		}
	}
}

func (s *Scheduler) estimatedSegCost(mode string) time.Duration {
	if s != nil {
		if mode == ModeAudioCMAF {
			if ns := s.audioSegCostNS.Load(); ns > 0 {
				return time.Duration(ns)
			}
			return defaultAudioSegCostPrior
		}
		if ns := s.videoSegCostNS.Load(); ns > 0 {
			return time.Duration(ns)
		}
	}
	if mode == ModeAudioCMAF {
		return defaultAudioSegCostPrior
	}
	return defaultVideoSegCostPrior
}

func (s *Scheduler) buildSlotDemandSpecLocked(
	ctx context.Context,
	sess *sessionState,
	req SegmentRequest,
	cls slotClass,
	seqContinuation bool,
	now time.Time,
) slotDemandSpec {
	queueTimeout := s.cfg.QueueTimeout
	if queueTimeout <= 0 {
		queueTimeout = defaultQueueTimeout
	}
	hardDeadline := now.Add(queueTimeout)
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok && dl.Before(hardDeadline) {
			hardDeadline = dl
		}
	}
	waitBudget := hardDeadline.Sub(now)
	if waitBudget < 0 {
		waitBudget = 0
	}

	segCost := s.estimatedSegCost(req.Mode)
	estBatch := s.effectiveBatchSize(req)
	if estBatch <= 0 {
		estBatch = 1
	}
	// Under contention, time-addressed jumps and repeated scrubbers are clamped
	// or trimmed after their demanded segment, so their expected slot hold is 1.
	if req.SeekByTime || cls == slotClassContinuousSeek {
		estBatch = 1
	}
	estFirstCost := segCost
	estBatchCost := segCost * time.Duration(estBatch)
	if req.SegmentIndex < 0 {
		estFirstCost = max(minObservedSegCost, segCost/2)
		estBatchCost = estFirstCost
	}

	demandCount := 1
	if sess != nil && sess.pendingDemand > demandCount {
		demandCount = sess.pendingDemand
	}

	return slotDemandSpec{
		class:           cls,
		owner:           sess,
		hardDeadline:    hardDeadline,
		waitBudget:      waitBudget,
		estSegCost:      estFirstCost,
		estBatchCost:    estBatchCost,
		seqContinuation: seqContinuation,
		demandCount:     demandCount,
	}
}

// PlaybackPressure reports whether interactive foreground playback currently
// has queued waiters or saturates all scheduler compute slots. Idle sessions
// without held compute slots and background prefetch work alone return false.
// This method is lock-free and allocation-free.
func (s *Scheduler) PlaybackPressure() bool {
	if s == nil {
		return false
	}
	return s.fgWaiters.Load() > 0 || s.fgUsedSlots.Load() >= int64(s.cfg.MaxPoolSlots)
}

func (s *Scheduler) maxPrefetchSlots() int {
	if s.cfg.MaxPoolSlots <= 1 {
		return 1
	}
	return max(1, s.cfg.MaxPoolSlots/2)
}

func (s *Scheduler) hasForegroundWaitersLocked() bool {
	return s.waitQueues[slotClassSequential].Len() > 0 ||
		s.waitQueues[slotClassSeek].Len() > 0 ||
		s.waitQueues[slotClassContinuousSeek].Len() > 0
}

func (s *Scheduler) tryFastAcquireForegroundSlotLocked() bool {
	if s.closed || s.usedSlots >= s.cfg.MaxPoolSlots || s.hasForegroundWaitersLocked() {
		return false
	}
	s.usedSlots++
	s.fgUsedSlots.Store(int64(s.usedSlots - s.bgUsedSlots))
	return true
}

func (s *Scheduler) tryAcquirePrefetchSlotLocked() bool {
	if s.closed || s.hasForegroundWaitersLocked() {
		return false
	}
	if s.bgUsedSlots >= s.maxPrefetchSlots() || s.usedSlots >= s.cfg.MaxPoolSlots {
		return false
	}
	s.usedSlots++
	s.bgUsedSlots++
	return true
}

func (s *Scheduler) enqueueSlotWaiterLocked(spec slotDemandSpec, now time.Time) *slotWaiter {
	s.waiterSeq++
	demand := spec.demandCount
	if demand < 1 {
		demand = 1
	}
	w := &slotWaiter{
		class:           spec.class,
		owner:           spec.owner,
		seq:             s.waiterSeq,
		enqueuedAt:      now,
		hardDeadline:    spec.hardDeadline,
		waitBudget:      spec.waitBudget,
		estSegCost:      spec.estSegCost,
		estBatchCost:    spec.estBatchCost,
		seqContinuation: spec.seqContinuation,
		demandCount:     demand,
		grantCh:         make(chan struct{}, 1),
	}
	w.elem = s.waitQueues[spec.class].PushBack(w)
	if spec.owner != nil {
		spec.owner.waiter = w
	}
	s.fgWaiters.Add(1)
	return w
}

func (s *Scheduler) cancelSlotWaiter(w *slotWaiter) {
	if w == nil {
		return
	}
	s.mu.Lock()
	s.cancelSlotWaiterLocked(w)
	s.mu.Unlock()
}

func (s *Scheduler) cancelSlotWaiterLocked(w *slotWaiter) {
	if w == nil || w.removed {
		return
	}
	w.removed = true
	if w.owner != nil && w.owner.waiter == w {
		w.owner.waiter = nil
	}
	if w.granted {
		s.releaseSlotLocked(false)
		return
	}
	if w.elem != nil {
		s.waitQueues[w.class].Remove(w.elem)
		w.elem = nil
	}
	s.fgWaiters.Add(-1)
}

func (s *Scheduler) removeWaiterLocked(w *slotWaiter) *slotWaiter {
	if w == nil {
		return nil
	}
	if w.elem != nil {
		s.waitQueues[w.class].Remove(w.elem)
		w.elem = nil
	}
	if w.owner != nil && w.owner.waiter == w {
		w.owner.waiter = nil
	}
	w.granted = true
	s.fgWaiters.Add(-1)
	return w
}

func (s *Scheduler) waiterUrgentMarginLocked(w *slotWaiter) time.Duration {
	queueTimeout := s.cfg.QueueTimeout
	if queueTimeout <= 0 {
		queueTimeout = defaultQueueTimeout
	}
	maxMargin := queueTimeout / 4
	if maxMargin <= 0 {
		maxMargin = minUrgentDeadlineMargin
	}
	baseMargin := max(2*w.estSegCost, minUrgentDeadlineMargin)
	return min(maxMargin, baseMargin)
}

func (s *Scheduler) isWaiterUrgentLocked(w *slotWaiter, now time.Time) (bool, time.Duration) {
	if w == nil || w.hardDeadline.IsZero() {
		return false, 0
	}
	remaining := w.hardDeadline.Sub(now)
	if remaining <= 0 {
		return false, 0
	}
	slack := remaining - w.estSegCost
	return slack <= s.waiterUrgentMarginLocked(w), slack
}

func (s *Scheduler) waiterVirtualDeadlineLocked(w *slotWaiter) time.Time {
	unit := min(max(w.estSegCost, minPriorityCreditUnit), maxPriorityCreditUnit)
	queueTimeout := s.cfg.QueueTimeout
	if queueTimeout <= 0 {
		queueTimeout = defaultQueueTimeout
	}
	maxCredit := min(4*unit, queueTimeout/2)

	var shift time.Duration
	if w.waitBudget > 0 && w.waitBudget < queueTimeout {
		shift += min(queueTimeout-w.waitBudget, 2*unit)
	}
	if w.demandCount > 1 {
		extra := min(w.demandCount-1, maxDemandBoostWaiters-1)
		shift += min(time.Duration(extra)*unit, 2*unit)
	}
	if w.seqContinuation {
		shift += unit
	}
	if extraCost := w.estBatchCost - w.estSegCost; extraCost > 0 {
		shift -= min(extraCost/2, unit)
	}
	if shift > maxCredit {
		shift = maxCredit
	} else if shift < -unit {
		shift = -unit
	}
	return w.enqueuedAt.Add(-shift)
}

func (s *Scheduler) findMostUrgentInClassLocked(cls slotClass, now time.Time) (*slotWaiter, time.Duration, time.Time) {
	var (
		best      *slotWaiter
		bestSlack time.Duration
		bestVD    time.Time
	)
	for e := s.waitQueues[cls].Front(); e != nil; e = e.Next() {
		w := e.Value.(*slotWaiter)
		urgent, slack := s.isWaiterUrgentLocked(w, now)
		if !urgent {
			continue
		}
		vd := s.waiterVirtualDeadlineLocked(w)
		if best == nil ||
			slack < bestSlack ||
			(slack == bestSlack && (vd.Before(bestVD) || (vd.Equal(bestVD) && w.seq < best.seq))) {
			best = w
			bestSlack = slack
			bestVD = vd
		}
	}
	return best, bestSlack, bestVD
}

func (s *Scheduler) popBestWaiterInClassLocked(cls slotClass) *slotWaiter {
	front := s.waitQueues[cls].Front()
	if front == nil {
		return nil
	}
	best := front.Value.(*slotWaiter)
	bestVD := s.waiterVirtualDeadlineLocked(best)
	for e := front.Next(); e != nil; e = e.Next() {
		w := e.Value.(*slotWaiter)
		vd := s.waiterVirtualDeadlineLocked(w)
		if vd.Before(bestVD) || (vd.Equal(bestVD) && w.seq < best.seq) {
			best = w
			bestVD = vd
		}
	}
	if best.elem != front {
		s.deadlinePromotions.Add(1)
	}
	return s.removeWaiterLocked(best)
}

func (s *Scheduler) pickNextWaiterLocked() *slotWaiter {
	if s.closed {
		return nil
	}
	hasSeq := s.waitQueues[slotClassSequential].Len() > 0
	hasSeek := s.waitQueues[slotClassSeek].Len() > 0
	hasCont := s.waitQueues[slotClassContinuousSeek].Len() > 0
	if !hasSeq && !hasSeek && !hasCont {
		s.seqGrantStreak = 0
		s.seekGrantStreak = 0
		s.urgentGrantStreak = 0
		s.urgentCrossClassStreak = 0
		return nil
	}

	now := s.nowTime()

	// Bounded deadline-urgency rescue: when a live waiter's remaining slack
	// approaches its queue or context deadline, prioritize it while strictly
	// bounding cross-class overrides so no class can starve.
	var (
		urgSeq   *slotWaiter
		urgSeek  *slotWaiter
		urgCont  *slotWaiter
		seqSlack time.Duration
		sSlack   time.Duration
		cSlack   time.Duration
		sVD      time.Time
		cVD      time.Time
	)
	if hasSeq {
		urgSeq, seqSlack, _ = s.findMostUrgentInClassLocked(slotClassSequential, now)
	}
	if hasSeek {
		urgSeek, sSlack, sVD = s.findMostUrgentInClassLocked(slotClassSeek, now)
	}
	if hasCont {
		urgCont, cSlack, cVD = s.findMostUrgentInClassLocked(slotClassContinuousSeek, now)
	}
	urgOther := urgSeek
	otherSlack := sSlack
	if urgCont != nil && (urgOther == nil || cSlack < sSlack || (cSlack == sSlack && cVD.Before(sVD))) {
		urgOther = urgCont
		otherSlack = cSlack
	}

	// If a non-sequential waiter is strictly closer to expiring than even the
	// most urgent sequential waiter, allow a single bounded rescue before
	// returning priority to sequential playback.
	rescueOtherFirst := urgOther != nil && urgSeq != nil && otherSlack < seqSlack && s.urgentCrossClassStreak < maxUrgentCrossClassBurst
	if urgSeq != nil && !rescueOtherFirst && (!(hasSeek || hasCont) || s.urgentGrantStreak < maxSeqUrgentBurst) {
		if hasSeek || hasCont {
			s.urgentGrantStreak++
		} else {
			s.urgentGrantStreak = 0
		}
		s.urgentCrossClassStreak = 0
		if hasSeek || hasCont {
			if s.seqGrantStreak < sequentialFairBurst {
				s.seqGrantStreak++
			}
		} else {
			s.seqGrantStreak = 0
		}
		if urgSeq.elem != s.waitQueues[slotClassSequential].Front() || ((hasSeek || hasCont) && s.seqGrantStreak >= sequentialFairBurst) {
			s.deadlinePromotions.Add(1)
		}
		return s.removeWaiterLocked(urgSeq)
	}
	if urgOther != nil && s.urgentCrossClassStreak < maxUrgentCrossClassBurst {
		s.urgentCrossClassStreak++
		s.urgentGrantStreak = 0
		s.seqGrantStreak = 0
		if urgOther.class == slotClassContinuousSeek {
			s.seekGrantStreak = 0
		}
		if hasSeq || urgOther.elem != s.waitQueues[urgOther.class].Front() {
			s.deadlinePromotions.Add(1)
		}
		return s.removeWaiterLocked(urgOther)
	}

	s.urgentGrantStreak = 0
	s.urgentCrossClassStreak = 0

	if hasSeq && ((!hasSeek && !hasCont) || s.seqGrantStreak < sequentialFairBurst) {
		if hasSeek || hasCont {
			s.seqGrantStreak++
		} else {
			s.seqGrantStreak = 0
		}
		return s.popBestWaiterInClassLocked(slotClassSequential)
	}
	if hasSeek && (!hasCont || s.seekGrantStreak < seekFairBurst) {
		s.seqGrantStreak = 0
		if hasCont {
			s.seekGrantStreak++
		} else {
			s.seekGrantStreak = 0
		}
		return s.popBestWaiterInClassLocked(slotClassSeek)
	}
	if hasCont {
		s.seqGrantStreak = 0
		s.seekGrantStreak = 0
		return s.popBestWaiterInClassLocked(slotClassContinuousSeek)
	}
	if hasSeq {
		s.seqGrantStreak = 0
		return s.popBestWaiterInClassLocked(slotClassSequential)
	}
	s.seqGrantStreak = 0
	s.seekGrantStreak = 0
	return s.popBestWaiterInClassLocked(slotClassSeek)
}

func (s *Scheduler) releaseSlot(isBg bool) {
	s.mu.Lock()
	s.releaseSlotLocked(isBg)
	s.mu.Unlock()
}

func (s *Scheduler) releaseSlotLocked(isBg bool) {
	if s.usedSlots > 0 {
		s.usedSlots--
	}
	if isBg && s.bgUsedSlots > 0 {
		s.bgUsedSlots--
	}

	if w := s.pickNextWaiterLocked(); w != nil {
		s.usedSlots++
		s.fgUsedSlots.Store(int64(s.usedSlots - s.bgUsedSlots))
		w.grantCh <- struct{}{}
		return
	}
	s.fgUsedSlots.Store(int64(s.usedSlots - s.bgUsedSlots))
}

// shouldYieldReusedSlotLocked decides whether a session finishing teardown of
// its preempted stream must return its compute slot to the fair arbiter instead
// of retaining it privately. When no other foreground request is waiting, slot
// reuse proceeds immediately (preserving zero-429 same-session scrubbing); when
// another foreground viewer is queued, the slot is yielded to prevent hoarding.
func (s *Scheduler) shouldYieldReusedSlotLocked() bool {
	if !s.hasForegroundWaitersLocked() {
		return false
	}
	s.seekSlotYields.Add(1)
	return true
}

func (s *Scheduler) sequentialSpan() int {
	return max(2, max(s.defaultBatchSize(), s.cfg.LookaheadSegments))
}

func (s *Scheduler) isSequentialContinuationLocked(
	sess *sessionState,
	req SegmentRequest,
	sKey streamIdentity,
	now time.Time,
) bool {
	if req.SessionID <= 0 || req.SeekByTime || req.SegmentIndex <= 0 || sess == nil {
		return false
	}
	state := s.intentStates[sess.laneKey]
	if state.lastDemandAt.IsZero() || state.lastDemandStream != sKey {
		return false
	}
	seg := req.SegmentIndex
	span := s.sequentialSpan()
	if seg <= state.lastDemandSeg || seg-state.lastDemandSeg > span {
		return false
	}
	grid := time.Duration(req.GridDurationMS) * time.Millisecond
	if grid <= 0 {
		grid = time.Duration(defaultGridDurationMS) * time.Millisecond
	}
	maxGap := max(jumpFairnessWindow, time.Duration(span*2)*grid)
	return now.Sub(state.lastDemandAt) <= maxGap
}

func (s *Scheduler) classifySlotDemandLocked(
	sess *sessionState,
	req SegmentRequest,
	sKey streamIdentity,
	isSeek bool,
	now time.Time,
) slotClass {
	if req.SessionID <= 0 {
		if req.SeekByTime {
			return slotClassSeek
		}
		return slotClassSequential
	}

	seg := max(0, req.SegmentIndex)
	state := s.intentStates[sess.laneKey]
	isRecent := !state.lastDemandAt.IsZero() && now.Sub(state.lastDemandAt) < jumpFairnessWindow
	// isSeek also covers teardown of a previous batch still holding a slot.
	// Advancing by one batch on the same stream is sequential in either case.
	isSequentialStep := !state.lastDemandAt.IsZero() && state.lastDemandStream == sKey &&
		seg >= state.lastDemandSeg && seg-state.lastDemandSeg <= s.sequentialSpan()

	var cls slotClass
	switch {
	case req.SeekByTime:
		recentJump := !state.lastJumpAt.IsZero() && now.Sub(state.lastJumpAt) < jumpFairnessWindow && state.lastJumpIndex != seg
		if (isRecent && state.discontStreak >= 1) || recentJump {
			cls = slotClassContinuousSeek
			state.discontStreak++
		} else {
			cls = slotClassSeek
			state.discontStreak = 1
		}
	case isSequentialStep || (!isSeek && !isRecent):
		cls = slotClassSequential
		state.discontStreak = 0
	case isRecent && state.discontStreak > 0:
		cls = slotClassContinuousSeek
		state.discontStreak++
	default:
		cls = slotClassSeek
		state.discontStreak = 1
	}

	state.lastDemandAt = now
	state.lastDemandSeg = seg
	state.lastDemandStream = sKey
	s.setIntentStateLocked(sess.laneKey, state)
	return cls
}

func (s *Scheduler) noteCachedDemandFairnessLocked(lKey sessionLaneKey, sKey streamIdentity, segIdx int, now time.Time) {
	if lKey.sessionID <= 0 || segIdx < 0 {
		return
	}
	state := s.intentStates[lKey]
	seqSpan := s.sequentialSpan()
	hasPrev := !state.lastDemandAt.IsZero()
	isSequential := !hasPrev || (state.lastDemandStream == sKey && segIdx >= state.lastDemandSeg && segIdx <= state.lastDemandSeg+seqSpan)
	if isSequential {
		state.discontStreak = 0
	} else if now.Sub(state.lastDemandAt) < jumpFairnessWindow {
		state.discontStreak++
	} else {
		state.discontStreak = 1
	}
	state.lastDemandAt = now
	state.lastDemandSeg = segIdx
	state.lastDemandStream = sKey
	s.setIntentStateLocked(lKey, state)
}
