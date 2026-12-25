package gpupool

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
)

// Handle represents an exclusively checked-out warm stateful helper process
// owned by the caller (e.g. compute.Scheduler across a same-session seek
// preempt-and-restart). Callers may run sequential transcode jobs on the same
// Handle via RunTranscode and MUST call Release() when done so the helper
// returns to the pool.
type Handle struct {
	pool   *Pool
	helper *warmHelper
	lease  slotLease

	mu          sync.Mutex
	released    bool
	retired     bool
	needsRetire bool
	streamKey   string
	ranOnce     bool
}

// Checkout acquires exclusive ownership of one warm stateful interactive helper
// process from p, preferring an exact streamKey affinity match, then a cold
// helper, then LRU. Any dead idle helper is retired on the fly and any spare
// PoolSize capacity (e.g. immediately after a helper retires or scales up) is
// replaced synchronously inside Checkout so slot-holding callers never observe
// spurious transient ErrPoolBusy.
func (p *Pool) Checkout(ctx context.Context, streamKey string) (*Handle, error) {
	if p == nil || p.cfg.HelperBin == "" || p.isClosed() {
		return nil, fmt.Errorf("%w: helper disabled", ErrHelperUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := strings.TrimSpace(streamKey)
	lease := slotLease{lane: helperwire.LaneInteractive, stateful: true}
	maxDeadRetries := max(2, p.cfg.PoolSize+1)
	deadSeen := 0

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if p.isClosed() {
			return nil, fmt.Errorf("%w: helper pool closed", ErrHelperUnavailable)
		}

		// 1. Fast path: pop a warm idle helper (preferring exact streamKey affinity).
		p.idleMu.Lock()
		h, ok := p.popIdleLocked(lease, key)
		p.idleMu.Unlock()
		if ok {
			p.busy.Add(1)
			if !h.isDead() {
				if deadSeen > 0 {
					p.ensureMinWarmRespawn()
				}
				return &Handle{
					pool:      p,
					helper:    h,
					lease:     lease,
					streamKey: key,
				}, nil
			}
			p.retireDeadHelperForReplacement(h, lease)
			deadSeen++
			if deadSeen > maxDeadRetries {
				p.ensureMinWarmRespawn()
				return nil, fmt.Errorf("%w: idle helper exited unexpectedly", ErrHelperUnavailable)
			}
			continue
		}

		// 2. Spare PoolSize capacity (retired/dead helper or elastic scale-up):
		// spawn and claim the replacement synchronously right here without
		// going through the short AcquireWait timer.
		if h, spawned, err := p.trySpawnDirectForCheckout(ctx, lease, key, deadSeen > 0); spawned {
			if err != nil {
				return nil, err
			}
			return &Handle{
				pool:      p,
				helper:    h,
				lease:     lease,
				streamKey: key,
			}, nil
		}

		// 3. All PoolSize slots are actively busy or already have a replacement
		// spawn in flight: wait event-driven for handoff.
		h, err := p.acquireHelper(ctx, lease, key)
		if err != nil {
			if deadSeen > 0 {
				p.ensureMinWarmRespawn()
			}
			return nil, err
		}
		if !h.isDead() {
			if deadSeen > 0 {
				p.ensureMinWarmRespawn()
			}
			return &Handle{
				pool:      p,
				helper:    h,
				lease:     lease,
				streamKey: key,
			}, nil
		}
		p.retireDeadHelperForReplacement(h, lease)
		deadSeen++
		if deadSeen > maxDeadRetries {
			p.ensureMinWarmRespawn()
			return nil, fmt.Errorf("%w: idle helper exited unexpectedly", ErrHelperUnavailable)
		}
	}
}

// Pool returns the owning Pool for this Handle.
func (h *Handle) Pool() *Pool {
	if h == nil {
		return nil
	}
	return h.pool
}

// PID returns the OS PID of the checked-out helper process.
func (h *Handle) PID() int {
	if h == nil || h.helper == nil {
		return 0
	}
	return h.helper.pid
}

// StreamKey returns the most recent stream key executed on this Handle.
func (h *Handle) StreamKey() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	k := h.streamKey
	h.mu.Unlock()
	return k
}

// Ready returns the ReadyPayload advertised by the checked-out helper process.
func (h *Handle) Ready() helperwire.ReadyPayload {
	if h == nil || h.helper == nil {
		return helperwire.ReadyPayload{}
	}
	return h.helper.ready
}

// ActiveJobID returns the control-wire sequence ID of the currently executing
// stateful job on this Handle, or 0 if no job is active or the Handle has been
// released or retired.
func (h *Handle) ActiveJobID() uint64 {
	if h == nil || h.helper == nil {
		return 0
	}
	h.mu.Lock()
	dead := h.released || h.retired
	h.mu.Unlock()
	if dead {
		return 0
	}
	return h.helper.activeJobSeq.Load()
}

// SendSeek sends an in-band OpSeek control message (with an optional shared
// Arena FD passed via SCM_RIGHTS) over the control socket without canceling
// the live job. Passing jobID == 0 targets the currently active job on this
// Handle; passing a non-zero jobID requires it to match the currently active
// job so late seeks from a completed job never disrupt a newly started OpRun.
func (h *Handle) SendSeek(jobID uint64, spec helperwire.SeekSpec, arenaFD *os.File) error {
	if h == nil || h.pool == nil || h.helper == nil {
		return fmt.Errorf("%w: nil helper handle", ErrHelperUnavailable)
	}
	h.mu.Lock()
	dead := h.released || h.retired
	h.mu.Unlock()
	if dead || h.pool.isClosed() {
		return fmt.Errorf("%w: helper handle already released or retired", ErrHelperUnavailable)
	}
	active := h.helper.activeJobSeq.Load()
	if active == 0 {
		return fmt.Errorf("%w: no active job on helper handle", ErrHelperUnavailable)
	}
	if jobID == 0 {
		jobID = active
	} else if jobID != active {
		return fmt.Errorf("%w: seek job %d does not match active job %d", ErrHelperUnavailable, jobID, active)
	}
	return h.helper.sendSeek(jobID, spec, arenaFD)
}

// Alive reports whether this Handle still owns a live, non-expired helper
// process eligible for another RunTranscode call.
func (h *Handle) Alive() bool {
	if h == nil || h.pool == nil || h.helper == nil {
		return false
	}
	h.mu.Lock()
	dead := h.released || h.retired || h.needsRetire
	h.mu.Unlock()
	if dead || h.pool.isClosed() {
		return false
	}
	select {
	case <-h.helper.waitDone:
		return false
	default:
		return true
	}
}

// Release returns the checked-out helper process back to its Pool (or retires
// and respawns it if expired or dead). Release is safe to call multiple times
// or on a nil Handle.
func (h *Handle) Release() {
	if h == nil || h.pool == nil || h.helper == nil {
		return
	}
	h.mu.Lock()
	if h.released || h.retired {
		h.mu.Unlock()
		return
	}
	h.released = true
	streamKey := h.streamKey
	forceRetire := h.needsRetire
	h.mu.Unlock()

	h.pool.releaseHelper(h.helper, h.lease, streamKey, false, forceRetire)
}

// RunTranscode executes one windowed CMAF transcode job directly on this
// checked-out helper process while retaining exclusive ownership of the Handle
// across clean completion or fast OpCancel so the caller can immediately issue
// a same-session seek on the exact same warm worker PID.
func (h *Handle) RunTranscode(
	ctx context.Context,
	payload helperwire.JobStartPayload,
	input io.Reader,
	arenaFile *os.File,
	consumeOutput func(r io.Reader) (earlyStop bool, err error),
) error {
	if h == nil || h.pool == nil || h.helper == nil {
		return fmt.Errorf("%w: nil helper handle", ErrHelperUnavailable)
	}
	if consumeOutput == nil {
		return errors.New("gpupool: consumeOutput callback is required")
	}
	h.mu.Lock()
	if h.released || h.retired {
		h.mu.Unlock()
		return fmt.Errorf("%w: helper handle already released", ErrHelperUnavailable)
	}
	prevKey := h.streamKey
	wasReused := h.ranOnce
	h.ranOnce = true
	h.mu.Unlock()

	streamKey := strings.TrimSpace(payload.StreamKey)
	if wasReused && streamKey != "" {
		if streamKey == prevKey {
			h.pool.sessionHits.Add(1)
		} else {
			h.pool.sessionMisses.Add(1)
		}
	}

	var inFile *os.File
	if f, ok := input.(*os.File); ok && f != nil && (payload.InputMode == "fd" || payload.InputMode == "local_file") {
		inFile = f
		input = nil
	} else if payload.InputMode == "local_file" && input == nil && payload.InputURL != "" {
		if f, err := os.Open(payload.InputURL); err == nil {
			inFile = f
			defer inFile.Close()
		}
	}

	_, needsRetire, retired, err := h.pool.execOnHelper(
		ctx,
		h.helper,
		h.lease,
		helperwire.JobKindTranscode,
		payload,
		inFile,
		input,
		arenaFile,
		true,
		consumeOutput,
		func(ready *helperwire.ReadyPayload) bool {
			return helperReadyMatchesPayload(payload, ready)
		},
		false,
		true,
	)

	h.mu.Lock()
	if streamKey != "" {
		h.streamKey = streamKey
	}
	if needsRetire {
		h.needsRetire = true
	}
	if retired {
		h.retired = true
	}
	h.mu.Unlock()

	return err
}

// PoolSize returns the configured maximum helper process count for this pool.
func (p *Pool) PoolSize() int {
	if p == nil {
		return 0
	}
	return p.cfg.PoolSize
}

func (h *warmHelper) isDead() bool {
	if h == nil {
		return true
	}
	select {
	case <-h.waitDone:
		return true
	default:
		return false
	}
}

func (h *warmHelper) slotLimit() int {
	if h == nil || h.maxSlots <= 1 {
		return 1
	}
	return h.maxSlots
}

func (h *warmHelper) canAcceptLocked(stateful bool) bool {
	if h.retired || h.inFlight >= h.slotLimit() {
		return false
	}
	if stateful {
		return !h.statefulBusy
	}
	return h.statelessInFlight < h.slotLimit()
}

func (h *warmHelper) hasAnyCapacityLocked() bool {
	if h.retired || h.inFlight >= h.slotLimit() {
		return false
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
	if lease.stateful && streamKey != "" {
		if exactHit {
			p.sessionHits.Add(1)
		} else {
			p.sessionMisses.Add(1)
		}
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

func (p *Pool) addLiveHelperLocked(h *warmHelper) {
	for _, existing := range p.liveHelpers {
		if existing == h {
			return
		}
	}
	p.liveHelpers = append(p.liveHelpers, h)
}

func (p *Pool) removeLiveHelperLocked(h *warmHelper) {
	for i, existing := range p.liveHelpers {
		if existing == h {
			copy(p.liveHelpers[i:], p.liveHelpers[i+1:])
			p.liveHelpers[len(p.liveHelpers)-1] = nil
			p.liveHelpers = p.liveHelpers[:len(p.liveHelpers)-1]
			return
		}
	}
}

func fnv32aString(s string) uint32 {
	const (
		offset32 uint32 = 2166136261
		prime32  uint32 = 16777619
	)
	h := offset32
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= prime32
	}
	return h
}

func statelessAffinityScore(keyHash uint32, pid int) uint32 {
	const prime32 uint32 = 16777619
	h := keyHash ^ uint32(pid)
	h *= prime32
	h ^= uint32(pid >> 16)
	h *= prime32
	return h
}

// pushIdleLocked ensures h is present in p.idleList when it has available
// capacity (deduplicated via h.inIdleList). Caller must hold p.idleMu.
func (p *Pool) pushIdleLocked(h *warmHelper) {
	if h.inIdleList || len(p.idleList) >= p.cfg.PoolSize {
		return
	}
	h.inIdleList = true
	p.idleList = append(p.idleList, h)
}

// popIdleLocked selects an available helper under p.idleMu for (lease, streamKey):
//   - Stateful jobs prefer exact streamKey affinity, then cold helper, then LRU.
//   - Stateless jobs apply bounded-load consistent hashing (preferring the
//     streamKey-hashed worker only while its load stays within minLoad+1) so
//     concurrent bursts on a hot asset spread smoothly across sibling workers.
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
		var preferred *warmHelper
		if streamKey != "" && len(p.liveHelpers) > 0 {
			keyHash := fnv32aString(streamKey)
			var bestScore uint32
			for _, lh := range p.liveHelpers {
				score := statelessAffinityScore(keyHash, lh.pid)
				if preferred == nil || score > bestScore || (score == bestScore && lh.pid < preferred.pid) {
					preferred = lh
					bestScore = score
				}
			}
		}
		bestLoad := int(^uint(0) >> 1)
		prefIdx := -1
		prefLoad := 0
		for i, h := range p.idleList {
			h.stateMu.Lock()
			ok := h.canAcceptLocked(false)
			load := h.inFlight
			h.stateMu.Unlock()
			if !ok {
				continue
			}
			if h == preferred {
				prefIdx = i
				prefLoad = load
			}
			if load < bestLoad {
				bestLoad = load
				pickIdx = i
			}
		}
		if prefIdx >= 0 && prefLoad <= bestLoad+1 {
			pickIdx = prefIdx
			exactHit = true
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

func (p *Pool) canAdmitBackground() bool {
	p.idleMu.Lock()
	ok := p.canAdmitBackgroundLocked()
	p.idleMu.Unlock()
	return ok
}

func (p *Pool) hasSpareOrSpawningCapacity() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || !p.started {
		return false
	}
	return p.countActiveHelpersLocked() < p.cfg.PoolSize || p.spawning > 0
}

// trySpawnDirectForCheckout synchronously spawns and claims a replacement
// helper inside Checkout whenever PoolSize has spare capacity (active +
// spawning < PoolSize), eliminating transient ErrPoolBusy races right after a
// helper retires or dies.
func (p *Pool) trySpawnDirectForCheckout(
	ctx context.Context,
	lease slotLease,
	streamKey string,
	countRespawn bool,
) (*warmHelper, bool, error) {
	p.mu.Lock()
	if p.closed || !p.started {
		p.mu.Unlock()
		return nil, false, nil
	}
	if p.countActiveHelpersLocked()+p.spawning >= p.cfg.PoolSize {
		p.mu.Unlock()
		return nil, false, nil
	}
	p.spawning++
	p.bgWG.Add(1)
	p.mu.Unlock()
	defer p.bgWG.Done()

	spawnCtx, cancelSpawn := context.WithCancel(p.poolCtx)
	stopCancel := context.AfterFunc(ctx, cancelSpawn)
	h, err := p.spawnHelper(spawnCtx)
	stopCancel()
	cancelSpawn()
	if err != nil {
		p.mu.Lock()
		if p.spawning > 0 {
			p.spawning--
		}
		p.mu.Unlock()
		if !p.isClosed() {
			p.ensureMinWarmRespawn()
		}
		if !p.isClosed() && ctx.Err() != nil {
			// Caller canceled while a peer waiter may be queued; ensure demand spawn runs.
			p.tryStartDemandSpawn()
			return nil, true, ctx.Err()
		}
		if p.isClosed() {
			return nil, true, ErrHelperUnavailable
		}
		return nil, true, fmt.Errorf("%w: %v", ErrHelperUnavailable, err)
	}

	p.mu.Lock()
	if p.spawning > 0 {
		p.spawning--
	}
	if p.closed || p.countActiveHelpersLocked() >= p.cfg.PoolSize {
		p.mu.Unlock()
		h.shutdown(p.cfg.CancelTimeout)
		if p.isClosed() {
			return nil, true, ErrHelperUnavailable
		}
		return nil, false, nil
	}
	h.stateMu.Lock()
	h.claimSlotLocked(lease.stateful)
	stillHasCap := h.hasAnyCapacityLocked()
	h.stateMu.Unlock()
	p.allHelpers[h] = struct{}{}
	p.mu.Unlock()

	if countRespawn {
		p.respawns.Add(1)
	}
	p.busy.Add(1)
	p.idleMu.Lock()
	p.addLiveHelperLocked(h)
	p.claimHelperForStreamLocked(h, lease, streamKey, false)
	if stillHasCap {
		for p.handoffHelperLocked(h) {
		}
		h.stateMu.Lock()
		stillHasCap = h.hasAnyCapacityLocked()
		h.stateMu.Unlock()
		if stillHasCap {
			p.pushIdleLocked(h)
		}
	}
	p.idleMu.Unlock()

	p.cfg.Logger.Info("on-demand GPU helper ready",
		"lane", p.cfg.Lane,
		"pid", h.pid,
		"hw_backend", h.ready.HWBackend,
		"hw_context_warm", h.ready.HWContextWarm,
		"slab_bytes", h.ready.SlabBytes,
	)
	return h, true, nil
}

// retireDeadHelperForReplacement immediately disposes a helper whose process
// has already exited (<-h.waitDone closed) without scheduling a competing
// background respawn, because the caller is about to obtain or synchronously
// spawn a live replacement.
func (p *Pool) retireDeadHelperForReplacement(h *warmHelper, lease slotLease) {
	p.busy.Add(-1)
	isBg := p.isBackgroundLane(lease.lane)

	p.idleMu.Lock()
	p.removeHelperFromIdleLocked(h)
	p.removeLiveHelperLocked(h)
	if isBg && p.bgBusy > 0 {
		p.bgBusy--
		p.bgBusyAtomic.Store(int64(p.bgBusy))
	}
	h.stateMu.Lock()
	h.releaseSlotLocked(lease.stateful)
	h.retired = true
	h.respawned = true
	claim := !h.disposed
	if claim {
		h.disposed = true
	}
	h.stateMu.Unlock()
	if isBg {
		p.drainBgWaitersFromIdleLocked()
	}
	p.idleMu.Unlock()

	if claim {
		h.kill()
		p.unregisterHelper(h)
	}
}

func (p *Pool) startRespawnLocked(countStat bool) bool {
	if !p.shouldRespawnLocked() {
		return false
	}
	p.spawning++
	if !p.startBgLocked(p.respawnOne) {
		p.spawning--
		return false
	}
	if countStat {
		p.respawns.Add(1)
	}
	return true
}

func (p *Pool) ensureMinWarmRespawn() {
	p.mu.Lock()
	p.startRespawnLocked(true)
	p.mu.Unlock()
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
				p.releaseHelper(h, w.lease, "", false, false)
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
	extendedForSpawn := false
	for {
		select {
		case h := <-w.grantCh:
			if h == nil {
				return nil, ErrHelperUnavailable
			}
			return h, nil
		case <-timer.C:
			// When active helpers < PoolSize (e.g. a helper just retired and its
			// replacement is actively spawning), extend once up to StartupTimeout
			// so callers holding a valid scheduler slot never hit spurious ErrPoolBusy.
			if !extendedForSpawn && (!isBg || p.canAdmitBackground()) && p.hasSpareOrSpawningCapacity() {
				extendedForSpawn = true
				p.tryStartDemandSpawn()
				extra := p.cfg.StartupTimeout
				if extra <= 0 {
					extra = defaultStartupTimeout
				}
				timer.Reset(extra)
				continue
			}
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
}

func (p *Pool) releaseHelper(h *warmHelper, lease slotLease, streamKey string, countJob bool, forceRetire bool) {
	closed := p.isClosed()
	isBg := p.isBackgroundLane(lease.lane)

	p.idleMu.Lock()
	h.stateMu.Lock()
	if countJob {
		h.jobsServed++
	}
	h.lastUsedAt = time.Now()
	shouldRetire := closed || forceRetire || h.retired || h.jobsServed >= p.cfg.MaxJobsPerHelper

	h.releaseSlotLocked(lease.stateful)
	p.busy.Add(-1)
	if isBg && p.bgBusy > 0 {
		p.bgBusy--
		p.bgBusyAtomic.Store(int64(p.bgBusy))
	}

	if lease.stateful && !h.statefulBusy && !closed && streamKey != "" {
		h.lastStreamKey = streamKey
	}

	if !shouldRetire {
		hasCap := h.hasAnyCapacityLocked()
		h.stateMu.Unlock()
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
	p.removeLiveHelperLocked(h)
	needRespawn := !closed && !h.respawned
	if needRespawn {
		h.respawned = true
	}
	claim := h.inFlight == 0 && !h.disposed
	forceKill := h.drainKillStarted
	if claim {
		h.disposed = true
	}
	h.stateMu.Unlock()
	if isBg {
		p.drainBgWaitersFromIdleLocked()
	}
	p.idleMu.Unlock()

	if needRespawn {
		p.mu.Lock()
		p.startRespawnLocked(true)
		p.mu.Unlock()
	}

	if !claim {
		return
	}
	disposeFn := func() {
		defer p.unregisterHelper(h)
		if forceKill {
			h.kill()
			return
		}
		h.shutdown(p.cfg.CancelTimeout)
	}
	if !p.startBg(disposeFn) {
		disposeFn()
	}
}

// retireHelperOnCancelTimeout retires a multiplexed helper after a single job's
// OpCancel timed out. Unlike single-job helpers (which SIGKILL immediately), if
// other healthy concurrent jobs are still running on h, h is removed from idle
// dispatch / liveHelpers and a replacement is spawned while healthy siblings
// drain up to MultiplexDrainTimeout before falling back to h.kill().
func (p *Pool) retireHelperOnCancelTimeout(h *warmHelper, lease slotLease) {
	p.busy.Add(-1)
	closed := p.isClosed()
	isBg := p.isBackgroundLane(lease.lane)

	p.idleMu.Lock()
	p.removeHelperFromIdleLocked(h)
	p.removeLiveHelperLocked(h)
	if isBg && p.bgBusy > 0 {
		p.bgBusy--
		p.bgBusyAtomic.Store(int64(p.bgBusy))
	}
	h.stateMu.Lock()
	h.releaseSlotLocked(lease.stateful)
	h.retired = true
	siblingsActive := h.inFlight > 0
	needRespawn := !closed && !h.respawned
	if needRespawn {
		h.respawned = true
	}
	claimNow := !siblingsActive && !h.disposed
	if claimNow {
		h.disposed = true
	}
	startWatchdog := siblingsActive && !h.disposed && !h.drainKillStarted
	if startWatchdog {
		h.drainKillStarted = true
	}
	h.stateMu.Unlock()
	if isBg {
		p.drainBgWaitersFromIdleLocked()
	}
	p.idleMu.Unlock()

	if needRespawn {
		p.mu.Lock()
		p.startRespawnLocked(true)
		p.mu.Unlock()
	}

	if !siblingsActive {
		if !claimNow {
			h.kill()
			return
		}
		killFn := func() {
			h.kill()
			p.unregisterHelper(h)
		}
		if !p.startBg(killFn) {
			killFn()
		}
		return
	}

	if !startWatchdog {
		return
	}
	drainCeiling := p.cfg.MultiplexDrainTimeout
	if drainCeiling <= 0 {
		drainCeiling = defaultMultiplexDrainTimeout
	}
	watchdogFn := func() {
		timer := time.NewTimer(drainCeiling)
		defer timer.Stop()
		select {
		case <-h.waitDone:
			return
		case <-p.poolCtx.Done():
		case <-timer.C:
		}
		h.stateMu.Lock()
		claim := !h.disposed
		if claim {
			h.disposed = true
		}
		h.stateMu.Unlock()
		h.kill()
		if claim {
			p.unregisterHelper(h)
		}
	}
	if !p.startBg(watchdogFn) {
		h.stateMu.Lock()
		claim := !h.disposed
		if claim {
			h.disposed = true
		}
		h.stateMu.Unlock()
		h.kill()
		if claim {
			p.unregisterHelper(h)
		}
	}
}

func (p *Pool) retireHelperAndRespawn(h *warmHelper, lease slotLease, _ string) {
	p.busy.Add(-1)
	closed := p.isClosed()
	isBg := p.isBackgroundLane(lease.lane)

	p.idleMu.Lock()
	p.removeHelperFromIdleLocked(h)
	p.removeLiveHelperLocked(h)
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
		p.spawning++
	}
	started := p.startBgLocked(func() {
		h.kill()
		p.unregisterHelper(h)
		if doRespawn {
			p.respawnOne()
		}
	})
	if !started && doRespawn && p.spawning > 0 {
		p.spawning--
	}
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
			p.removeLiveHelperLocked(h)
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
	spawningHeld := true
	defer func() {
		if spawningHeld {
			p.mu.Lock()
			if p.spawning > 0 {
				p.spawning--
			}
			p.mu.Unlock()
		}
	}()
	backoff := p.cfg.RespawnBaseBackoff
	maxBackoff := p.cfg.RespawnMaxBackoff
	for attempt := 1; ; attempt++ {
		if p.isClosed() || p.poolCtx.Err() != nil {
			return
		}
		h, err := p.spawnHelper(p.poolCtx)
		if err == nil {
			spawningHeld = false
			if !p.addHelper(h, true) {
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
	if p.closed {
		if decSpawning && p.spawning > 0 {
			p.spawning--
		}
		p.mu.Unlock()
		return false
	}
	// Count only non-draining helpers against PoolSize so shadow-spawned
	// replacements can enter idleList while an old helper finishes draining.
	if p.countActiveHelpersLocked() >= p.cfg.PoolSize {
		if decSpawning && p.spawning > 0 {
			p.spawning--
		}
		p.mu.Unlock()
		return false
	}
	p.allHelpers[h] = struct{}{}
	p.mu.Unlock()

	p.idleMu.Lock()
	added := false
	if len(p.idleList) < p.cfg.PoolSize {
		p.addLiveHelperLocked(h)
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

	// Release p.spawning only AFTER handoffHelperLocked/pushIdleLocked finishes
	// so waiters checking hasSpareOrSpawningCapacity cannot observe active ==
	// PoolSize and spawning == 0 before h is actually handed off.
	if decSpawning {
		p.mu.Lock()
		if p.spawning > 0 {
			p.spawning--
		}
		p.mu.Unlock()
	}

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
	p.idleMu.Lock()
	p.removeLiveHelperLocked(h)
	p.idleMu.Unlock()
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

// helperReadyMatchesPayload verifies that a warm helper's advertised hardware
// context matches the decode/filter/encode backends already selected by
// hwspec.HardwareMatrix.SelectBackend in compute.BuildHelperPayload.
func helperReadyMatchesPayload(payload helperwire.JobStartPayload, ready *helperwire.ReadyPayload) bool {
	if ready == nil {
		return true
	}
	rb := normalizeHWBackend(ready.HWBackend)
	if payload.FilterBackend == hwspec.BackendVulkan {
		if !ready.HWContextWarm || (rb != hwspec.BackendVAAPI && rb != hwspec.BackendVulkan && rb != hwspec.BackendCUDA && rb != hwspec.BackendQSV) {
			return false
		}
	}
	if payload.EncodeBackend != "" && payload.EncodeBackend != hwspec.BackendSoftware {
		if !ready.HWContextWarm || rb != normalizeHWBackend(payload.EncodeBackend) {
			return false
		}
	}
	if payload.DecodeBackend != "" && payload.DecodeBackend != hwspec.BackendSoftware {
		if !ready.HWContextWarm || rb != normalizeHWBackend(payload.DecodeBackend) {
			return false
		}
	}
	return true
}
