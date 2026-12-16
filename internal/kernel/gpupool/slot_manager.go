package gpupool

import (
	"container/list"
	"context"
	"strings"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
)

// SeekHandoff reserves direct ownership transfer of the warm resident helper
// currently serving a stream so a same-session seek reuses that exact helper
// process without releasing its slot back to idleList or competing with
// unrelated waiters.
//
// Callers must consume the reservation via RunJobWithArenaPinned or release it
// via Cancel() on every exit path so no helper is ever leaked.
type SeekHandoff struct {
	pool      *Pool
	helper    *warmHelper
	streamKey string
	ch        chan *warmHelper
	done      atomic.Bool
}

// ReserveSeekHandoff pins the currently busy stateful helper slot serving
// streamKey so that when its active job finishes or cancels, ownership transfers
// directly into the returned SeekHandoff. Works for both single-slot video
// helpers and the stateful audio slot inside multiplexed CPU helpers.
func (p *Pool) ReserveSeekHandoff(streamKey string) *SeekHandoff {
	if p == nil || streamKey == "" || p.isClosed() {
		return nil
	}
	helpers := p.snapshotHelpers()
	p.idleMu.Lock()
	defer p.idleMu.Unlock()
	for _, h := range helpers {
		if h == nil || h.activeStreamKey != streamKey || h.handoffCh != nil {
			continue
		}
		h.stateMu.Lock()
		eligible := !h.retired && h.statefulBusy
		h.stateMu.Unlock()
		if !eligible {
			continue
		}
		ch := make(chan *warmHelper, 1)
		h.handoffCh = ch
		h.handoffStreamKey = streamKey
		return &SeekHandoff{
			pool:      p,
			helper:    h,
			streamKey: streamKey,
			ch:        ch,
		}
	}
	return nil
}

// take waits for the reserved helper to be handed off or returns nil if the
// helper retired, ctx canceled, or the handoff was already consumed/canceled.
func (sh *SeekHandoff) take(ctx context.Context) *warmHelper {
	if sh == nil || !sh.done.CompareAndSwap(false, true) {
		return nil
	}
	select {
	case h, ok := <-sh.ch:
		if ok && h != nil {
			return h
		}
		return nil
	case <-ctx.Done():
	case <-sh.pool.poolCtx.Done():
	}
	sh.detachOrRelease()
	return nil
}

// Cancel aborts an unconsumed SeekHandoff reservation, returning the helper to
// the pool cleanly if releaseHelper already delivered it concurrently.
func (sh *SeekHandoff) Cancel() {
	if sh == nil || !sh.done.CompareAndSwap(false, true) {
		return
	}
	sh.detachOrRelease()
}

func (sh *SeekHandoff) detachOrRelease() {
	sh.pool.idleMu.Lock()
	cleared := false
	if sh.helper.handoffCh == sh.ch {
		sh.helper.handoffCh = nil
		sh.helper.handoffStreamKey = ""
		cleared = true
	}
	sh.pool.idleMu.Unlock()
	if cleared {
		return
	}
	// releaseHelper already took ownership of sh.ch and either delivered sh.helper
	// or closed sh.ch on retirement. Drain and return it so no helper leaks.
	if h, ok := <-sh.ch; ok && h != nil {
		sh.pool.releaseHelper(h, slotLease{lane: helperwire.LaneInteractive, stateful: true}, false)
	}
}

// PoolSize returns the configured maximum helper process count for this pool.
func (p *Pool) PoolSize() int {
	if p == nil {
		return 0
	}
	return p.cfg.PoolSize
}

// publishWarmKeysLocked publishes an immutable snapshot of warm stream keys
// currently pinned on helpers in p.idleList so HasWarmStream and WarmStreamKeys
// are 100% lock-free (eliminating Scheduler.mu -> Pool.idleMu lock nesting).
// Caller must hold p.idleMu.
func (p *Pool) publishWarmKeysLocked() {
	if len(p.idleList) == 0 {
		p.warmKeys.Store(nil)
		return
	}
	keys := make([]string, 0, len(p.idleList))
	for i := len(p.idleList) - 1; i >= 0; i-- {
		if k := p.idleList[i].lastStreamKey; k != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		p.warmKeys.Store(nil)
		return
	}
	p.warmKeys.Store(&keys)
}

// HasWarmStream reports (lock-free) whether an idle warm helper in this pool
// currently retains a cached StreamSession pinned to streamKey.
func (p *Pool) HasWarmStream(streamKey string) bool {
	if p == nil || streamKey == "" {
		return false
	}
	ptr := p.warmKeys.Load()
	if ptr == nil {
		return false
	}
	for _, k := range *ptr {
		if k == streamKey {
			return true
		}
	}
	return false
}

// WarmStreamKeys returns (lock-free) the stream keys currently pinned on idle
// warm helpers in this pool (most recently used first).
func (p *Pool) WarmStreamKeys() []string {
	if p == nil {
		return nil
	}
	ptr := p.warmKeys.Load()
	if ptr == nil || len(*ptr) == 0 {
		return nil
	}
	out := make([]string, len(*ptr))
	copy(out, *ptr)
	return out
}

func (h *warmHelper) slotLimit() int {
	if h == nil || h.maxSlots <= 1 {
		return 1
	}
	return h.maxSlots
}

func (h *warmHelper) canAcceptLocked(stateful bool) bool {
	if h.retired {
		return false
	}
	if h.slotLimit() <= 1 {
		return h.inFlight == 0
	}
	if stateful {
		return !h.statefulBusy
	}
	return h.statelessInFlight < h.slotLimit()
}

func (h *warmHelper) hasAnyCapacityLocked() bool {
	if h.retired {
		return false
	}
	if h.slotLimit() <= 1 {
		return h.inFlight == 0
	}
	return !h.statefulBusy || h.statelessInFlight < h.slotLimit()
}

func (h *warmHelper) claimSlotLocked(stateful bool) {
	if stateful {
		h.statefulBusy = true
	} else {
		h.statelessInFlight++
	}
	h.inFlight++
}

func (h *warmHelper) releaseSlotLocked(stateful bool) {
	if stateful {
		h.statefulBusy = false
	} else if h.statelessInFlight > 0 {
		h.statelessInFlight--
	}
	if h.inFlight > 0 {
		h.inFlight--
	}
}

func (p *Pool) isBackgroundLane(lane string) bool {
	return lane == helperwire.LaneBackground
}

func (p *Pool) canAdmitBackgroundLocked() bool {
	return p.cfg.BackgroundMaxConcurrent <= 0 || p.bgBusy < p.cfg.BackgroundMaxConcurrent
}

func (p *Pool) claimHelperForStreamLocked(h *warmHelper, lease slotLease, streamKey string, exactHit bool) {
	if lease.stateful {
		if streamKey != "" {
			if exactHit {
				p.sessionHits.Add(1)
			} else {
				p.sessionMisses.Add(1)
			}
		}
		h.activeStreamKey = streamKey
	}
	if p.isBackgroundLane(lease.lane) {
		p.bgBusy++
		p.bgBusyAtomic.Store(int64(p.bgBusy))
	}
}

func (p *Pool) removeFromIdleLocked(idx int) {
	h := p.idleList[idx]
	copy(p.idleList[idx:], p.idleList[idx+1:])
	p.idleList[len(p.idleList)-1] = nil
	p.idleList = p.idleList[:len(p.idleList)-1]
	h.inIdleList = false
	p.publishWarmKeysLocked()
}

func (p *Pool) removeHelperFromIdleLocked(h *warmHelper) {
	if !h.inIdleList {
		return
	}
	for i, item := range p.idleList {
		if item == h {
			p.removeFromIdleLocked(i)
			return
		}
	}
	h.inIdleList = false
}

// handoffFromQueueLocked tries to hand h directly to an eligible waiter in q
// (preferring an exact warm streamKey match for stateful jobs, else FIFO head).
// Caller must hold p.idleMu.
func (p *Pool) handoffFromQueueLocked(h *warmHelper, q *list.List) bool {
	front := q.Front()
	if front == nil {
		return false
	}
	h.stateMu.Lock()
	canStateful := h.canAcceptLocked(true)
	canStateless := h.canAcceptLocked(false)
	h.stateMu.Unlock()
	if !canStateful && !canStateless {
		return false
	}

	var chosen *list.Element
	exactHit := false
	if canStateful && h.lastStreamKey != "" {
		for e := front; e != nil; e = e.Next() {
			w := e.Value.(*poolWaiter)
			if w.lease.stateful && w.streamKey == h.lastStreamKey {
				chosen = e
				exactHit = true
				break
			}
		}
	}
	if chosen == nil {
		for e := front; e != nil; e = e.Next() {
			w := e.Value.(*poolWaiter)
			if (w.lease.stateful && canStateful) || (!w.lease.stateful && canStateless) {
				chosen = e
				break
			}
		}
	}
	if chosen == nil {
		return false
	}

	w := chosen.Value.(*poolWaiter)
	q.Remove(chosen)
	w.elem = nil
	w.granted = true
	p.waiting.Add(-1)

	h.stateMu.Lock()
	if !h.canAcceptLocked(w.lease.stateful) {
		h.stateMu.Unlock()
		w.granted = false
		w.elem = q.PushFront(w)
		p.waiting.Add(1)
		return false
	}
	h.claimSlotLocked(w.lease.stateful)
	stillHasCap := h.hasAnyCapacityLocked()
	h.stateMu.Unlock()

	if !stillHasCap {
		p.removeHelperFromIdleLocked(h)
	}
	p.claimHelperForStreamLocked(h, w.lease, w.streamKey, exactHit)
	p.busy.Add(1)
	w.grantCh <- h
	return true
}

// handoffHelperLocked delivers a warm or newly spawned helper directly to a
// queued waiter: interactive/audio waiters ALWAYS strictly precede background
// waiters, and background waiters respect BackgroundMaxConcurrent.
// Caller must hold p.idleMu.
func (p *Pool) handoffHelperLocked(h *warmHelper) bool {
	if p.handoffFromQueueLocked(h, &p.interactiveWaiters) {
		return true
	}
	if p.canAdmitBackgroundLocked() && p.handoffFromQueueLocked(h, &p.bgWaiters) {
		return true
	}
	return false
}

// drainBgWaitersFromIdleLocked wakes queued background waiters when a
// BackgroundMaxConcurrent permit opens up while another helper is already idle.
// Caller must hold p.idleMu.
func (p *Pool) drainBgWaitersFromIdleLocked() {
	for p.bgWaiters.Len() > 0 && p.canAdmitBackgroundLocked() && len(p.idleList) > 0 {
		progressed := false
		for i := 0; i < len(p.idleList); i++ {
			if p.handoffFromQueueLocked(p.idleList[i], &p.bgWaiters) {
				progressed = true
				break
			}
		}
		if !progressed {
			break
		}
	}
}

// pushIdleLocked ensures h is present in p.idleList when it has available
// capacity (deduplicated via h.inIdleList). Caller must hold p.idleMu.
func (p *Pool) pushIdleLocked(h *warmHelper) {
	if h.inIdleList || len(p.idleList) >= p.cfg.PoolSize {
		return
	}
	h.inIdleList = true
	p.idleList = append(p.idleList, h)
	p.publishWarmKeysLocked()
}

// popIdleLocked selects an available helper under p.idleMu for (lease, streamKey):
//   - Stateful jobs prefer exact streamKey affinity, then cold helper, then LRU.
//   - Stateless jobs prefer the helper with lowest statelessInFlight to spread CPU load.
func (p *Pool) popIdleLocked(lease slotLease, streamKey string) (*warmHelper, bool) {
	if len(p.idleList) == 0 {
		return nil, false
	}
	if p.isBackgroundLane(lease.lane) && !p.canAdmitBackgroundLocked() {
		return nil, false
	}

	pickIdx := -1
	exactHit := false
	if lease.stateful {
		if streamKey != "" {
			for i := len(p.idleList) - 1; i >= 0; i-- {
				h := p.idleList[i]
				if h.lastStreamKey != streamKey {
					continue
				}
				h.stateMu.Lock()
				ok := h.canAcceptLocked(true)
				h.stateMu.Unlock()
				if ok {
					pickIdx = i
					exactHit = true
					break
				}
			}
		}
		if pickIdx < 0 {
			for i, h := range p.idleList {
				if h.lastStreamKey != "" {
					continue
				}
				h.stateMu.Lock()
				ok := h.canAcceptLocked(true)
				h.stateMu.Unlock()
				if ok {
					pickIdx = i
					break
				}
			}
		}
		if pickIdx < 0 {
			for i, h := range p.idleList {
				h.stateMu.Lock()
				ok := h.canAcceptLocked(true)
				h.stateMu.Unlock()
				if ok {
					pickIdx = i
					break
				}
			}
		}
	} else {
		bestLoad := int(^uint(0) >> 1)
		for i, h := range p.idleList {
			h.stateMu.Lock()
			ok := h.canAcceptLocked(false)
			load := h.statelessInFlight
			h.stateMu.Unlock()
			if ok && load < bestLoad {
				bestLoad = load
				pickIdx = i
				if load == 0 {
					break
				}
			}
		}
	}
	if pickIdx < 0 {
		return nil, false
	}

	h := p.idleList[pickIdx]
	h.stateMu.Lock()
	if !h.canAcceptLocked(lease.stateful) {
		noCap := !h.hasAnyCapacityLocked()
		h.stateMu.Unlock()
		if noCap {
			p.removeFromIdleLocked(pickIdx)
		}
		return nil, false
	}
	h.claimSlotLocked(lease.stateful)
	stillHasCap := h.hasAnyCapacityLocked()
	h.stateMu.Unlock()

	if !stillHasCap {
		p.removeFromIdleLocked(pickIdx)
	}
	p.claimHelperForStreamLocked(h, lease, streamKey, exactHit)
	return h, true
}

func (p *Pool) acquireHelper(ctx context.Context, lease slotLease, streamKey string) (*warmHelper, error) {
	if p.cfg.HelperBin == "" || p.isClosed() {
		return nil, ErrHelperUnavailable
	}

	wait := p.cfg.AcquireWait
	if wait <= 0 {
		wait = defaultAcquireWait
	}

	isBg := p.isBackgroundLane(lease.lane)
	p.idleMu.Lock()
	// Background jobs never barge ahead of queued interactive waiters.
	canFastPop := !isBg || (p.interactiveWaiters.Len() == 0 && p.canAdmitBackgroundLocked())
	if canFastPop {
		if h, ok := p.popIdleLocked(lease, streamKey); ok {
			p.idleMu.Unlock()
			p.busy.Add(1)
			return h, nil
		}
	}

	q := &p.interactiveWaiters
	if isBg {
		q = &p.bgWaiters
	}
	w := &poolWaiter{
		streamKey: streamKey,
		lease:     lease,
		grantCh:   make(chan *warmHelper, 1),
	}
	w.elem = q.PushBack(w)
	p.waiting.Add(1)
	p.idleMu.Unlock()

	p.tryStartDemandSpawn()

	cancelWaiter := func() {
		p.idleMu.Lock()
		if w.removed {
			p.idleMu.Unlock()
			return
		}
		w.removed = true
		if w.granted {
			p.idleMu.Unlock()
			// A helper was handed off concurrently; return it cleanly so none leaks.
			if h := <-w.grantCh; h != nil {
				p.releaseHelper(h, w.lease, false)
			}
			return
		}
		if w.elem != nil {
			q.Remove(w.elem)
			w.elem = nil
		}
		p.waiting.Add(-1)
		p.idleMu.Unlock()
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case h := <-w.grantCh:
		if h == nil {
			return nil, ErrHelperUnavailable
		}
		return h, nil
	case <-timer.C:
		cancelWaiter()
		return nil, ErrPoolBusy
	case <-ctx.Done():
		cancelWaiter()
		return nil, ctx.Err()
	case <-p.poolCtx.Done():
		cancelWaiter()
		return nil, ErrHelperUnavailable
	}
}

func (p *Pool) releaseHelper(h *warmHelper, lease slotLease, countJob bool) {
	closed := p.isClosed()
	isBg := p.isBackgroundLane(lease.lane)

	p.idleMu.Lock()
	h.stateMu.Lock()
	if countJob {
		h.jobsServed++
	}
	h.lastUsedAt = time.Now()
	shouldRetire := closed || h.retired || h.jobsServed >= p.cfg.MaxJobsPerHelper

	// Fast pinned-helper seek handoff: when a same-session seek reserved this
	// exact warm stateful slot, keep statefulBusy == true and p.busy unchanged
	// and transfer ownership straight into h.handoffCh without touching idleList
	// or unrelated waiters.
	if !shouldRetire && lease.stateful && h.handoffCh != nil {
		ch := h.handoffCh
		targetKey := h.handoffStreamKey
		h.handoffCh = nil
		h.handoffStreamKey = ""
		h.stateMu.Unlock()
		if targetKey != "" {
			h.lastStreamKey = targetKey
		}
		if isBg && p.bgBusy > 0 {
			p.bgBusy--
			p.bgBusyAtomic.Store(int64(p.bgBusy))
		}
		p.claimHelperForStreamLocked(h, slotLease{lane: helperwire.LaneInteractive, stateful: true}, targetKey, true)
		ch <- h
		p.idleMu.Unlock()
		return
	}

	var failedHandoff chan *warmHelper
	if lease.stateful && h.handoffCh != nil {
		failedHandoff = h.handoffCh
		h.handoffCh = nil
		h.handoffStreamKey = ""
	}

	h.releaseSlotLocked(lease.stateful)
	p.busy.Add(-1)
	if isBg && p.bgBusy > 0 {
		p.bgBusy--
		p.bgBusyAtomic.Store(int64(p.bgBusy))
	}

	if lease.stateful && !h.statefulBusy {
		if !closed && h.activeStreamKey != "" {
			h.lastStreamKey = h.activeStreamKey
		}
		h.activeStreamKey = ""
	}

	if !shouldRetire {
		hasCap := h.hasAnyCapacityLocked()
		h.stateMu.Unlock()
		if failedHandoff != nil {
			close(failedHandoff)
		}
		for p.handoffHelperLocked(h) {
		}
		h.stateMu.Lock()
		hasCap = h.hasAnyCapacityLocked()
		h.stateMu.Unlock()
		if hasCap {
			p.pushIdleLocked(h)
		}
		if isBg {
			p.drainBgWaitersFromIdleLocked()
		}
		p.idleMu.Unlock()
		return
	}

	h.retired = true
	p.removeHelperFromIdleLocked(h)
	needRespawn := !closed && !h.respawned
	if needRespawn {
		h.respawned = true
	}
	claim := h.inFlight == 0 && !h.disposed
	if claim {
		h.disposed = true
	}
	h.stateMu.Unlock()
	if failedHandoff != nil {
		close(failedHandoff)
	}
	if isBg {
		p.drainBgWaitersFromIdleLocked()
	}
	p.idleMu.Unlock()

	if needRespawn {
		p.mu.Lock()
		if p.shouldRespawnLocked() && p.startBgLocked(p.respawnOne) {
			p.respawns.Add(1)
		}
		p.mu.Unlock()
	}

	if !claim {
		return
	}
	if !p.startBg(func() {
		defer p.unregisterHelper(h)
		h.shutdown(p.cfg.CancelTimeout)
	}) {
		defer p.unregisterHelper(h)
		h.shutdown(p.cfg.CancelTimeout)
	}
}

func (p *Pool) retireHelperAndRespawn(h *warmHelper, lease slotLease) {
	p.busy.Add(-1)
	closed := p.isClosed()
	isBg := p.isBackgroundLane(lease.lane)

	p.idleMu.Lock()
	var failedHandoff chan *warmHelper
	if h.handoffCh != nil {
		failedHandoff = h.handoffCh
		h.handoffCh = nil
		h.handoffStreamKey = ""
	}
	p.removeHelperFromIdleLocked(h)
	if lease.stateful {
		h.activeStreamKey = ""
	}
	if isBg && p.bgBusy > 0 {
		p.bgBusy--
		p.bgBusyAtomic.Store(int64(p.bgBusy))
	}
	h.stateMu.Lock()
	h.releaseSlotLocked(lease.stateful)
	h.retired = true
	needRespawn := !closed && !h.respawned
	if needRespawn {
		h.respawned = true
	}
	claim := !h.disposed
	if claim {
		h.disposed = true
	}
	h.stateMu.Unlock()
	if failedHandoff != nil {
		close(failedHandoff)
	}
	if isBg {
		p.drainBgWaitersFromIdleLocked()
	}
	p.idleMu.Unlock()

	if !claim {
		h.kill()
		return
	}
	doRespawn := false
	p.mu.Lock()
	if needRespawn && p.shouldRespawnLocked() {
		doRespawn = true
	}
	started := p.startBgLocked(func() {
		h.kill()
		p.unregisterHelper(h)
		if doRespawn && !p.isClosed() {
			p.respawnOne()
		}
	})
	if started && doRespawn {
		p.respawns.Add(1)
	}
	p.mu.Unlock()
	if !started {
		h.kill()
		p.unregisterHelper(h)
	}
}

func (p *Pool) startBgLocked(fn func()) bool {
	if p.closed {
		return false
	}
	p.bgWG.Add(1)
	go func() {
		defer p.bgWG.Done()
		fn()
	}()
	return true
}

func (p *Pool) startBg(fn func()) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.startBgLocked(fn)
}

func (p *Pool) countActiveHelpersLocked() int {
	activeHelpers := 0
	for existing := range p.allHelpers {
		existing.stateMu.Lock()
		isRetired := existing.retired
		existing.stateMu.Unlock()
		if !isRetired {
			activeHelpers++
		}
	}
	return activeHelpers
}

func (p *Pool) demandWaiterCount() int {
	p.idleMu.Lock()
	defer p.idleMu.Unlock()
	n := p.interactiveWaiters.Len()
	bgW := p.bgWaiters.Len()
	if bgW > 0 {
		if p.cfg.BackgroundMaxConcurrent <= 0 {
			n += bgW
		} else if rem := p.cfg.BackgroundMaxConcurrent - p.bgBusy; rem > 0 {
			n += min(bgW, rem)
		}
	}
	return n
}

func (p *Pool) shouldRespawnLocked() bool {
	if p.closed {
		return false
	}
	active := p.countActiveHelpersLocked()
	total := active + p.spawning
	if total >= p.cfg.PoolSize {
		return false
	}
	if total < p.minWarmProcs {
		return true
	}
	return p.waiting.Load() > 0
}

func (p *Pool) tryStartDemandSpawn() {
	waiting := p.demandWaiterCount()
	if waiting <= 0 {
		return
	}

	p.mu.Lock()
	if p.closed || !p.started {
		p.mu.Unlock()
		return
	}
	if !p.spawnCooldownUntil.IsZero() && time.Now().Before(p.spawnCooldownUntil) {
		p.mu.Unlock()
		return
	}
	active := p.countActiveHelpersLocked()
	if active+p.spawning >= p.cfg.PoolSize {
		p.mu.Unlock()
		return
	}
	if p.spawning >= waiting {
		p.mu.Unlock()
		return
	}
	p.spawning++
	p.bgWG.Add(1)
	p.mu.Unlock()

	go func() {
		defer p.bgWG.Done()
		h, err := p.spawnHelper(p.poolCtx)
		if err != nil {
			p.mu.Lock()
			if p.spawning > 0 {
				p.spawning--
			}
			p.spawnCooldownUntil = time.Now().Add(defaultSpawnFailCooldown)
			p.mu.Unlock()
			p.cfg.Logger.Warn("on-demand GPU helper spawn failed",
				"lane", p.cfg.Lane,
				"err", err,
			)
			return
		}
		if !p.addHelper(h, true) {
			h.shutdown(p.cfg.CancelTimeout)
			return
		}
		p.cfg.Logger.Info("on-demand GPU helper ready",
			"lane", p.cfg.Lane,
			"pid", h.pid,
			"hw_backend", h.ready.HWBackend,
			"hw_context_warm", h.ready.HWContextWarm,
			"slab_bytes", h.ready.SlabBytes,
		)
	}()
}

func (p *Pool) reapIdleHelpersLoop() {
	interval := p.cfg.IdleReapTimeout / 2
	if interval < minIdleReapInterval {
		interval = minIdleReapInterval
	}
	if interval > maxIdleReapInterval {
		interval = maxIdleReapInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.poolCtx.Done():
			return
		case <-ticker.C:
			p.reapIdleHelpersOnce(time.Now())
		}
	}
}

func (p *Pool) reapIdleHelpersOnce(now time.Time) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	excess := p.countActiveHelpersLocked() - p.minWarmProcs
	p.mu.Unlock()
	if excess <= 0 {
		return
	}

	var toReap []*warmHelper
	p.idleMu.Lock()
	kept := 0
	for _, h := range p.idleList {
		canReap := false
		if excess > 0 && !p.isClosed() {
			h.stateMu.Lock()
			canReap = !h.retired && h.inFlight == 0 && !h.disposed &&
				!h.lastUsedAt.IsZero() && now.Sub(h.lastUsedAt) >= p.cfg.IdleReapTimeout
			if canReap {
				h.retired = true
				h.disposed = true
				h.respawned = true
			}
			h.stateMu.Unlock()
		}
		if canReap {
			excess--
			h.inIdleList = false
			toReap = append(toReap, h)
		} else {
			p.idleList[kept] = h
			kept++
		}
	}
	for i := kept; i < len(p.idleList); i++ {
		p.idleList[i] = nil
	}
	p.idleList = p.idleList[:kept]
	if len(toReap) > 0 {
		p.publishWarmKeysLocked()
	}
	p.idleMu.Unlock()

	for _, h := range toReap {
		p.cfg.Logger.Info("reaping idle GPU helper",
			"lane", p.cfg.Lane,
			"pid", h.pid,
			"idle_timeout", p.cfg.IdleReapTimeout.String(),
		)
		h.shutdown(p.cfg.CancelTimeout)
		p.unregisterHelper(h)
	}
}

func (p *Pool) respawnOne() {
	backoff := p.cfg.RespawnBaseBackoff
	maxBackoff := p.cfg.RespawnMaxBackoff
	for attempt := 1; ; attempt++ {
		if p.isClosed() || p.poolCtx.Err() != nil {
			return
		}
		h, err := p.spawnHelper(p.poolCtx)
		if err == nil {
			if !p.addHelper(h, false) {
				h.shutdown(p.cfg.CancelTimeout)
				return
			}
			p.cfg.Logger.Info("warm GPU helper respawned",
				"lane", p.cfg.Lane,
				"attempt", attempt,
				"pid", h.pid,
				"hw_backend", h.ready.HWBackend,
				"hw_context_warm", h.ready.HWContextWarm,
			)
			return
		}
		p.cfg.Logger.Warn("warm GPU helper respawn attempt failed; retrying with exponential backoff",
			"lane", p.cfg.Lane,
			"attempt", attempt,
			"backoff", backoff,
			"err", err,
		)
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
			if backoff < maxBackoff {
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
		case <-p.poolCtx.Done():
			timer.Stop()
			return
		}
	}
}

func (p *Pool) addHelper(h *warmHelper, decSpawning bool) bool {
	p.mu.Lock()
	if decSpawning && p.spawning > 0 {
		p.spawning--
	}
	if p.closed {
		p.mu.Unlock()
		return false
	}
	// Count only non-draining helpers against PoolSize so shadow-spawned
	// replacements can enter idleList while an old helper finishes draining.
	if p.countActiveHelpersLocked() >= p.cfg.PoolSize {
		p.mu.Unlock()
		return false
	}
	p.allHelpers[h] = struct{}{}
	p.mu.Unlock()

	p.idleMu.Lock()
	added := false
	if len(p.idleList) < p.cfg.PoolSize {
		for p.handoffHelperLocked(h) {
		}
		h.stateMu.Lock()
		hasCap := h.hasAnyCapacityLocked()
		h.stateMu.Unlock()
		if hasCap {
			p.pushIdleLocked(h)
		}
		added = true
	}
	p.idleMu.Unlock()

	if !added {
		h.shutdown(p.cfg.CancelTimeout)
		p.unregisterHelper(h)
		return false
	}
	return true
}

func (p *Pool) unregisterHelper(h *warmHelper) {
	p.mu.Lock()
	delete(p.allHelpers, h)
	p.mu.Unlock()
}

func (p *Pool) snapshotHelpers() []*warmHelper {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := make([]*warmHelper, 0, len(p.allHelpers))
	for h := range p.allHelpers {
		list = append(list, h)
	}
	return list
}

func (p *Pool) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// HelperSupportsJob reports whether the resident goby-media-worker supports
// executing payload on the configured hardware matrix and optional warm helper.
func HelperSupportsJob(payload helperwire.JobStartPayload, hw hwspec.HardwareMatrix, ready *helperwire.ReadyPayload) bool {
	sel, needVulkanToneMap, ok := helperSupportsPipeline(payload, hw)
	if !ok {
		return false
	}
	if ready != nil {
		return helperReadyMatchesBackends(sel, needVulkanToneMap, ready)
	}
	return true
}

// helperSupportsPipeline validates payload's codecs, filters, and backend matrix
// once, reusing already-selected payload backends when present instead of
// re-running hw.SelectBackend redundantly.
func helperSupportsPipeline(payload helperwire.JobStartPayload, hw hwspec.HardwareMatrix) (sel hwspec.BackendSelection, needVulkanToneMap bool, ok bool) {
	switch payload.Mode {
	case "audio_cmaf":
		ac := strings.ToLower(strings.TrimSpace(payload.AudioCodec))
		return hwspec.BackendSelection{
			Decode: hwspec.BackendSoftware,
			Filter: hwspec.BackendSoftware,
			Encode: hwspec.BackendSoftware,
		}, false, ac == "aac" || ac == "opus" || ac == "libopus"

	case "window_cmaf":
		if bc := strings.TrimSpace(payload.BurnSubtitleCodec); bc != "" && !helperSupportsBitmapSubtitleCodec(bc) {
			return hwspec.BackendSelection{}, false, false
		}
		if payload.AudioCodec != "" && payload.AudioStreamIndex >= 0 {
			ac := strings.ToLower(strings.TrimSpace(payload.AudioCodec))
			if ac != "copy" && ac != "aac" && ac != "opus" && ac != "libopus" {
				return hwspec.BackendSelection{}, false, false
			}
		}

		vcodec := strings.ToLower(strings.TrimSpace(payload.VideoCodec))
		if vcodec == "" {
			vcodec = "h264"
		}
		if payload.DecodeBackend != "" && payload.FilterBackend != "" && payload.EncodeBackend != "" {
			sel = hwspec.BackendSelection{
				Decode: payload.DecodeBackend,
				Filter: payload.FilterBackend,
				Encode: payload.EncodeBackend,
			}
		} else {
			sel = hw.SelectBackend(hwspec.BackendRequest{
				SourceCodec:      payload.SourceCodec,
				SourceBitDepth:   payload.SourceBitDepth,
				SourceHDR:        payload.SourceHDR,
				DVProfile:        payload.DVProfile,
				DVBLCompatID:     payload.DVBLCompatID,
				SourceInterlaced: payload.SourceInterlaced,
				PreserveHDR:      payload.PreserveHDR,
				TargetCodec:      vcodec,
				TargetBitDepth:   payload.TargetBitDepth,
				BurnSubtitle:     payload.BurnSubtitlePath != "" || strings.TrimSpace(payload.BurnSubtitleCodec) != "",
			})
			if payload.DecodeBackend != "" {
				sel.Decode = payload.DecodeBackend
			}
			if payload.FilterBackend != "" {
				sel.Filter = payload.FilterBackend
			}
			if payload.EncodeBackend != "" {
				sel.Encode = payload.EncodeBackend
			}
		}

		hdr := strings.ToLower(strings.TrimSpace(payload.SourceHDR))
		isHDR := hdr != "" && hdr != "none" && hdr != "sdr"
		isDV := hdr == "dolbyvision" || hdr == "dolby_vision" || hdr == "dovi" || hdr == "dv"
		preserveHDR := payload.PreserveHDR && isHDR &&
			(!isDV || hwspec.IsHDR10CompatibleDolbyVision(payload.DVProfile, payload.DVBLCompatID)) &&
			vcodec != "h264" && vcodec != "avc"

		if sel.Filter == hwspec.BackendVulkan && !hw.Filters.VulkanLibplacebo {
			return hwspec.BackendSelection{}, false, false
		}
		if sel.Filter == hwspec.BackendVulkan && payload.SourceInterlaced && !hw.Filters.VulkanYadif {
			return hwspec.BackendSelection{}, false, false
		}
		if isHDR && !preserveHDR {
			if isDV && (sel.Filter != hwspec.BackendVulkan || !hw.Filters.VulkanLibplacebo) {
				return hwspec.BackendSelection{}, false, false
			}
			if sel.Filter == hwspec.BackendVulkan {
				needVulkanToneMap = true
			}
		} else if sel.Filter == hwspec.BackendVulkan && sel.Encode != hwspec.BackendVulkan && !payload.SourceInterlaced {
			return hwspec.BackendSelection{}, false, false
		}

		if !helperSupportsVideoCodec(vcodec, sel.Encode) {
			return hwspec.BackendSelection{}, false, false
		}
		return sel, needVulkanToneMap, true

	default:
		return hwspec.BackendSelection{}, false, false
	}
}

func helperReadyMatchesBackends(sel hwspec.BackendSelection, needVulkanToneMap bool, ready *helperwire.ReadyPayload) bool {
	if ready == nil {
		return true
	}
	if needVulkanToneMap {
		rb := normalizeHWBackend(ready.HWBackend)
		if !ready.HWContextWarm || (rb != hwspec.BackendVAAPI && rb != hwspec.BackendVulkan && rb != hwspec.BackendCUDA && rb != hwspec.BackendQSV) {
			return false
		}
	}
	if sel.Encode != "" && sel.Encode != hwspec.BackendSoftware {
		if !ready.HWContextWarm || normalizeHWBackend(ready.HWBackend) != normalizeHWBackend(sel.Encode) {
			return false
		}
	}
	if sel.Decode != "" && sel.Decode != hwspec.BackendSoftware {
		if !ready.HWContextWarm || normalizeHWBackend(ready.HWBackend) != normalizeHWBackend(sel.Decode) {
			return false
		}
	}
	return true
}

func helperSupportsBitmapSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "hdmv_pgs_subtitle", "pgssub",
		"vobsub", "dvd_subtitle", "dvdsub",
		"dvb_subtitle", "dvbsub":
		return true
	default:
		return false
	}
}

func helperSupportsVideoCodec(codec, encodeBackend string) bool {
	c := strings.ToLower(strings.TrimSpace(codec))
	eb := normalizeHWBackend(encodeBackend)
	if eb == "" || eb == hwspec.BackendSoftware {
		switch c {
		case "h264", "avc", "hevc", "h265", "av1", "vp9", "mpeg4":
			return true
		default:
			return false
		}
	}
	if eb == hwspec.BackendVideoToolbox {
		switch c {
		case "h264", "avc", "hevc", "h265":
			return true
		default:
			return false
		}
	}
	switch c {
	case "h264", "avc", "hevc", "h265", "av1":
		return true
	default:
		return false
	}
}
