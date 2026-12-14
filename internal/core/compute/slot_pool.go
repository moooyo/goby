package compute

import (
	"container/list"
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
	// jumpFairnessWindow bounds how long discontinuous seeks on a lane stay
	// classified as repeated/continuous scrubbing.
	jumpFairnessWindow = 4 * time.Second
)

// slotWaiter represents a queued foreground request in a per-class FIFO list.
// Waiters keep their FIFO position across cacheNotify wakeups so cache activity
// never resets queue order or enables barging.
type slotWaiter struct {
	class   slotClass
	grantCh chan struct{}
	elem    *list.Element
	granted bool
	removed bool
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

func (s *Scheduler) enqueueSlotWaiterLocked(cls slotClass) *slotWaiter {
	w := &slotWaiter{
		class:   cls,
		grantCh: make(chan struct{}, 1),
	}
	w.elem = s.waitQueues[cls].PushBack(w)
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

func (s *Scheduler) popWaiterLocked(cls slotClass) *slotWaiter {
	front := s.waitQueues[cls].Front()
	if front == nil {
		return nil
	}
	w := s.waitQueues[cls].Remove(front).(*slotWaiter)
	w.elem = nil
	w.granted = true
	s.fgWaiters.Add(-1)
	return w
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
		return nil
	}
	if hasSeq && ((!hasSeek && !hasCont) || s.seqGrantStreak < sequentialFairBurst) {
		if hasSeek || hasCont {
			s.seqGrantStreak++
		} else {
			s.seqGrantStreak = 0
		}
		return s.popWaiterLocked(slotClassSequential)
	}
	if hasSeek && (!hasCont || s.seekGrantStreak < seekFairBurst) {
		s.seqGrantStreak = 0
		if hasCont {
			s.seekGrantStreak++
		} else {
			s.seekGrantStreak = 0
		}
		return s.popWaiterLocked(slotClassSeek)
	}
	if hasCont {
		s.seqGrantStreak = 0
		s.seekGrantStreak = 0
		return s.popWaiterLocked(slotClassContinuousSeek)
	}
	if hasSeq {
		s.seqGrantStreak = 0
		return s.popWaiterLocked(slotClassSequential)
	}
	s.seqGrantStreak = 0
	s.seekGrantStreak = 0
	return s.popWaiterLocked(slotClassSeek)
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
