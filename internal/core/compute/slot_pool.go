package compute

import (
	"container/list"
	"context"
	"time"
)

// slotDemandSpec describes a queued foreground playhead demand awaiting a
// compute slot in strict Earliest Deadline First (EDF) order.
type slotDemandSpec struct {
	owner    *sessionState
	deadline time.Time
}

// slotWaiter represents a queued foreground playhead request in the single EDF
// wait queue. Waiters keep their queue entry across cacheNotify wakeups so
// cache activity never resets arrival order or enables barging.
type slotWaiter struct {
	owner      *sessionState
	seq        uint64
	enqueuedAt time.Time
	deadline   time.Time
	grantCh    chan struct{}
	elem       *list.Element
	granted    bool
	removed    bool
}

func (s *Scheduler) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Scheduler) buildSlotDemandSpecLocked(
	ctx context.Context,
	sess *sessionState,
	now time.Time,
) slotDemandSpec {
	queueTimeout := s.cfg.QueueTimeout
	if queueTimeout <= 0 {
		queueTimeout = defaultQueueTimeout
	}
	deadline := now.Add(queueTimeout)
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
	}
	return slotDemandSpec{
		owner:    sess,
		deadline: deadline,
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
	return s.waitQueue.Len() > 0
}

func (s *Scheduler) tryFastAcquireForegroundSlotLocked() bool {
	if s.closed || s.usedSlots >= s.cfg.MaxPoolSlots || s.hasForegroundWaitersLocked() {
		return false
	}
	s.usedSlots++
	s.fgUsedSlots.Store(int64(s.usedSlots - s.bgUsedSlots))
	return true
}

// tryAcquirePrefetchSlotLocked grants a speculative prefetch slot strictly only
// when no immediate playhead demand is queued and prefetch usage stays within
// its background ceiling.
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
	w := &slotWaiter{
		owner:      spec.owner,
		seq:        s.waiterSeq,
		enqueuedAt: now,
		deadline:   spec.deadline,
		grantCh:    make(chan struct{}, 1),
	}
	w.elem = s.waitQueue.PushBack(w)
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
		s.waitQueue.Remove(w.elem)
		w.elem = nil
	}
	s.fgWaiters.Add(-1)
}

func (s *Scheduler) removeWaiterLocked(w *slotWaiter) *slotWaiter {
	if w == nil {
		return nil
	}
	if w.elem != nil {
		s.waitQueue.Remove(w.elem)
		w.elem = nil
	}
	if w.owner != nil && w.owner.waiter == w {
		w.owner.waiter = nil
	}
	w.granted = true
	s.fgWaiters.Add(-1)
	return w
}

// pickNextWaiterLocked selects the queued immediate-playhead waiter with the
// earliest deadline (EDF), breaking ties by FIFO arrival sequence.
func (s *Scheduler) pickNextWaiterLocked() *slotWaiter {
	if s.closed {
		return nil
	}
	front := s.waitQueue.Front()
	if front == nil {
		return nil
	}
	best := front.Value.(*slotWaiter)
	for e := front.Next(); e != nil; e = e.Next() {
		w := e.Value.(*slotWaiter)
		if w.deadline.Before(best.deadline) || (w.deadline.Equal(best.deadline) && w.seq < best.seq) {
			best = w
		}
	}
	if best.elem != front {
		s.deadlinePromotions.Add(1)
	}
	return s.removeWaiterLocked(best)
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
// its preempted stream must return its compute slot to the EDF queue instead
// of retaining it privately. When no other foreground request is waiting, slot
// reuse proceeds immediately; under contention the slot is yielded to the EDF
// queue.
func (s *Scheduler) shouldYieldReusedSlotLocked() bool {
	if !s.hasForegroundWaitersLocked() {
		return false
	}
	s.seekSlotYields.Add(1)
	return true
}
