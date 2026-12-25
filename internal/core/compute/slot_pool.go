package compute

import (
	"container/list"
	"context"
	"time"
)

const (
	// urgentDeadlineSlack forces strict Earliest Deadline First ordering whenever
	// the tightest queued waiter has little remaining deadline slack.
	urgentDeadlineSlack = 2 * time.Second
	// sameDeadlineBand groups waiters whose deadlines fall in the same non-urgent
	// band (e.g., concurrent viewers sharing default QueueTimeout) so warm helper
	// session affinity and sequential-playback protection can break ties cleanly.
	sameDeadlineBand = 500 * time.Millisecond
	// maxConsecutiveAffinity bounds consecutive affinity promotions for the same
	// streamKey to prevent starving other streams in the same deadline band.
	maxConsecutiveAffinity = 2
	// maxConsecutiveSeqPromotions bounds how many consecutive sequential requests
	// may jump ahead of earlier-arrived scrubbing requests in the same band.
	maxConsecutiveSeqPromotions = 2
)

// slotDemandSpec describes a queued foreground playhead demand awaiting a
// compute slot in affinity-aware Earliest Deadline First (EDF) order.
type slotDemandSpec struct {
	owner     *sessionState
	deadline  time.Time
	streamKey string
	isJump    bool
}

// slotWaiter represents a queued foreground playhead request in the single EDF
// wait queue. Waiters keep their queue entry across cacheNotify wakeups so
// cache activity never resets arrival order or enables barging.
type slotWaiter struct {
	owner      *sessionState
	seq        uint64
	enqueuedAt time.Time
	deadline   time.Time
	streamKey  string
	isJump     bool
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

// recordWarmKeyLocked tracks a recently-released warm stream key inside
// Scheduler (single owner of slot accounting, EDF queues, and warm affinity).
// Caller must hold s.mu.
func (s *Scheduler) recordWarmKeyLocked(streamKey string) {
	if streamKey == "" || s.cfg.MaxPoolSlots <= 0 {
		return
	}
	for i, k := range s.warmKeys {
		if k == streamKey {
			copy(s.warmKeys[i:], s.warmKeys[i+1:])
			s.warmKeys[len(s.warmKeys)-1] = streamKey
			return
		}
	}
	idleCap := max(1, s.cfg.MaxPoolSlots-s.usedSlots)
	if len(s.warmKeys) >= idleCap {
		drop := len(s.warmKeys) - idleCap + 1
		copy(s.warmKeys, s.warmKeys[drop:])
		s.warmKeys = s.warmKeys[:len(s.warmKeys)-drop]
	}
	s.warmKeys = append(s.warmKeys, streamKey)
}

func (s *Scheduler) consumeWarmKeyLocked(streamKey string) {
	if len(s.warmKeys) == 0 {
		return
	}
	if streamKey != "" {
		for i := len(s.warmKeys) - 1; i >= 0; i-- {
			if s.warmKeys[i] == streamKey {
				copy(s.warmKeys[i:], s.warmKeys[i+1:])
				s.warmKeys = s.warmKeys[:len(s.warmKeys)-1]
				return
			}
		}
	}
	idleCap := max(0, s.cfg.MaxPoolSlots-s.usedSlots)
	if len(s.warmKeys) > idleCap {
		drop := len(s.warmKeys) - idleCap
		copy(s.warmKeys, s.warmKeys[drop:])
		s.warmKeys = s.warmKeys[:idleCap]
	}
}

func (s *Scheduler) hasWarmKeyLocked(streamKey string) bool {
	if streamKey == "" {
		return false
	}
	for _, k := range s.warmKeys {
		if k == streamKey {
			return true
		}
	}
	return false
}

func (s *Scheduler) usesDedicatedAudioPool(mode string) bool {
	return s != nil && s.audioSem != nil && mode == ModeAudioCMAF
}

func (s *Scheduler) acquireAudioSlot(ctx context.Context, preemptCh <-chan struct{}) (waited bool, err error) {
	if s == nil || s.audioSem == nil {
		return false, nil
	}
	select {
	case s.audioSem <- struct{}{}:
		return false, nil
	default:
	}
	timer := time.NewTimer(s.cfg.QueueTimeout)
	defer timer.Stop()
	select {
	case s.audioSem <- struct{}{}:
		return true, nil
	case <-preemptCh:
		return true, ErrPreempted
	case <-ctx.Done():
		return true, ctx.Err()
	case <-s.baseCtx.Done():
		return true, ErrSchedulerClosed
	case <-timer.C:
		s.poolBusyRejects.Add(1)
		return true, ErrPoolBusy
	}
}

func (s *Scheduler) tryAcquireAudioPrefetchSlot() bool {
	if s == nil || s.audioSem == nil {
		return false
	}
	select {
	case s.audioSem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *Scheduler) releaseAudioSlot() {
	if s == nil || s.audioSem == nil {
		return
	}
	select {
	case <-s.audioSem:
	default:
	}
}

func (s *Scheduler) buildSlotDemandSpecLocked(
	ctx context.Context,
	sess *sessionState,
	req SegmentRequest,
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
		owner:     sess,
		deadline:  deadline,
		streamKey: StreamKeyForRequest(req),
		isJump:    req.SeekByTime,
	}
}

// PlaybackPressure reports whether interactive foreground video playback
// currently has queued waiters or saturates all scheduler compute slots. Idle
// sessions without held compute slots, dedicated interactive audio pool jobs,
// and background prefetch work alone return false.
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
		streamKey:  spec.streamKey,
		isJump:     spec.isJump,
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

func waiterEarlierEDF(a, b *slotWaiter) bool {
	return a.deadline.Before(b.deadline) || (a.deadline.Equal(b.deadline) && a.seq < b.seq)
}

func (s *Scheduler) pickNextWaiterLocked() *slotWaiter {
	return s.pickNextWaiterWithAffinityLocked("")
}

// pickNextWaiterWithAffinityLocked selects the next queued immediate-playhead waiter:
//  1. Strict EDF whenever the tightest waiter has <= urgentDeadlineSlack left
//     or strictly leads the next candidate by > sameDeadlineBand.
//  2. Within the same non-urgent deadline band, prefers a warm helper affinity
//     match (w.streamKey == warmStreamKey, bounded to maxConsecutiveAffinity)
//     so Rust CachedStreamSession state stays hot across segments/seeks.
//  3. Within the same non-urgent deadline band, protects steady sequential
//     playback (!isJump) ahead of scrubbing jumps (isJump) up to
//     maxConsecutiveSeqPromotions before falling back to strict EDF.
func (s *Scheduler) pickNextWaiterWithAffinityLocked(warmStreamKey string) *slotWaiter {
	if s.closed {
		return nil
	}
	front := s.waitQueue.Front()
	if front == nil {
		return nil
	}
	earliest := front.Value.(*slotWaiter)
	for e := front.Next(); e != nil; e = e.Next() {
		w := e.Value.(*slotWaiter)
		if waiterEarlierEDF(w, earliest) {
			earliest = w
		}
	}

	now := s.nowTime()
	chosen := earliest
	usedAffinity := false
	usedSeqProtection := false

	if earliest.deadline.Sub(now) > urgentDeadlineSlack {
		bandCutoff := earliest.deadline.Add(sameDeadlineBand)
		var (
			bestAffSeq  *slotWaiter
			bestAffJump *slotWaiter
			bestSeq     *slotWaiter
		)
		hasWarmAffinity := func(streamKey string) bool {
			if streamKey == "" {
				return false
			}
			if s.lastAffinityKey == streamKey && s.consecutiveAffinity >= maxConsecutiveAffinity {
				return false
			}
			if warmStreamKey != "" && streamKey == warmStreamKey {
				return true
			}
			return s.hasWarmKeyLocked(streamKey)
		}

		for e := front; e != nil; e = e.Next() {
			w := e.Value.(*slotWaiter)
			if w.deadline.After(bandCutoff) {
				continue
			}
			if !w.isJump && (bestSeq == nil || waiterEarlierEDF(w, bestSeq)) {
				bestSeq = w
			}
			if hasWarmAffinity(w.streamKey) {
				if !w.isJump {
					if bestAffSeq == nil || waiterEarlierEDF(w, bestAffSeq) {
						bestAffSeq = w
					}
				} else if bestAffJump == nil || waiterEarlierEDF(w, bestAffJump) {
					bestAffJump = w
				}
			}
		}

		switch {
		case bestAffSeq != nil:
			chosen = bestAffSeq
			usedAffinity = true
		case bestSeq != nil && earliest.isJump && s.consecutiveSeqPromotions < maxConsecutiveSeqPromotions:
			chosen = bestSeq
			usedSeqProtection = true
		case bestAffJump != nil && (!earliest.isJump || bestSeq == nil || s.consecutiveSeqPromotions >= maxConsecutiveSeqPromotions):
			if earliest.isJump {
				chosen = bestAffJump
				usedAffinity = true
			}
		}
	}

	if usedAffinity {
		if s.lastAffinityKey == chosen.streamKey {
			s.consecutiveAffinity++
		} else {
			s.lastAffinityKey = chosen.streamKey
			s.consecutiveAffinity = 1
		}
	} else {
		s.consecutiveAffinity = 0
		s.lastAffinityKey = ""
	}
	if usedSeqProtection {
		s.consecutiveSeqPromotions++
	} else if chosen.isJump {
		s.consecutiveSeqPromotions = 0
	}

	if chosen.elem != front {
		s.deadlinePromotions.Add(1)
	}
	return s.removeWaiterLocked(chosen)
}

func (s *Scheduler) releaseSlot(isBg bool) {
	s.mu.Lock()
	s.releaseSlotWithAffinityLocked(isBg, "")
	s.mu.Unlock()
}

func (s *Scheduler) releaseSlotLocked(isBg bool) {
	s.releaseSlotWithAffinityLocked(isBg, "")
}

func (s *Scheduler) releaseSlotWithAffinityLocked(isBg bool, warmStreamKey string) {
	if w := s.releaseSlotDeferredLocked(isBg, warmStreamKey); w != nil {
		w.grantCh <- struct{}{}
	}
}

// releaseSlotDeferredLocked updates slot accounting and pops the next EDF waiter
// (if any) without waking it yet, allowing callers that also own a checked-out
// *gpupool.Handle to release the handle back to gpupool.idleList BEFORE waking
// the waiter so saturated workers hit the warm affinity fast path immediately.
func (s *Scheduler) releaseSlotDeferredLocked(isBg bool, warmStreamKey string) *slotWaiter {
	if s.usedSlots > 0 {
		s.usedSlots--
	}
	if isBg && s.bgUsedSlots > 0 {
		s.bgUsedSlots--
	}

	if w := s.pickNextWaiterWithAffinityLocked(warmStreamKey); w != nil {
		s.usedSlots++
		s.fgUsedSlots.Store(int64(s.usedSlots - s.bgUsedSlots))
		return w
	}
	if warmStreamKey != "" {
		s.recordWarmKeyLocked(warmStreamKey)
	}
	s.fgUsedSlots.Store(int64(s.usedSlots - s.bgUsedSlots))
	return nil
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
