package gpupool

import (
	"context"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/helperwire"
)

// PoolSize returns the configured maximum helper process count for this pool.
func (p *Pool) PoolSize() int {
	if p == nil {
		return 0
	}
	return p.cfg.PoolSize
}

func (p *Pool) claimSlotForStreamLocked(slot *helperSlot, streamKey string, exactHit bool) {
	if streamKey != "" {
		if exactHit {
			p.sessionHits.Add(1)
		} else {
			p.sessionMisses.Add(1)
		}
		slot.activeStreamKey = streamKey
		p.busyByStream[streamKey] = slot
	} else {
		slot.activeStreamKey = ""
	}
}

// handoffSlotLocked delivers a warm or newly spawned helperSlot directly to a
// queued waiter (preferring an exact streamKey affinity match, else FIFO head)
// without broadcast wakeups or re-locking. Caller must hold p.idleMu and must
// ensure slot.helper is active and not draining/retired.
func (p *Pool) handoffSlotLocked(slot *helperSlot) bool {
	front := p.waiters.Front()
	if front == nil {
		return false
	}
	chosen := front
	exactHit := false
	if slot.lastStreamKey != "" {
		for e := front; e != nil; e = e.Next() {
			w := e.Value.(*poolSlotWaiter)
			if w.streamKey == slot.lastStreamKey {
				chosen = e
				exactHit = true
				break
			}
		}
	}
	w := chosen.Value.(*poolSlotWaiter)
	p.waiters.Remove(chosen)
	w.elem = nil
	w.granted = true
	p.waiting.Add(-1)

	slot.helper.stateMu.Lock()
	if slot.helper.draining || slot.helper.retired {
		slot.helper.stateMu.Unlock()
		// Put waiter back at front if the helper unexpectedly entered draining.
		w.granted = false
		w.elem = p.waiters.PushFront(w)
		p.waiting.Add(1)
		return false
	}
	slot.helper.activeJobs++
	slot.helper.stateMu.Unlock()

	p.claimSlotForStreamLocked(slot, w.streamKey, exactHit)
	p.busy.Add(1)
	w.grantCh <- slot
	return true
}

// popIdleLocked selects an idle session slot under p.idleMu:
//  1. Exact streamKey affinity match (highest priority — hits warm StreamSession).
//  2. Prefers a cold slot (lastStreamKey == "") first, then falls back to the
//     least-recently-used (index 0) idle slot so active users' warm sessions stay pinned.
func (p *Pool) popIdleLocked(streamKey string) (*helperSlot, bool) {
	if len(p.idleList) == 0 {
		return nil, false
	}
	pickIdx := -1
	exactHit := false
	if streamKey != "" {
		for i := len(p.idleList) - 1; i >= 0; i-- {
			if p.idleList[i].lastStreamKey == streamKey {
				pickIdx = i
				exactHit = true
				break
			}
		}
	}
	if pickIdx < 0 {
		for i, slot := range p.idleList {
			if slot.lastStreamKey == "" {
				pickIdx = i
				break
			}
		}
		if pickIdx < 0 {
			pickIdx = 0 // LRU eviction
		}
	}

	slot := p.idleList[pickIdx]
	copy(p.idleList[pickIdx:], p.idleList[pickIdx+1:])
	p.idleList[len(p.idleList)-1] = nil
	p.idleList = p.idleList[:len(p.idleList)-1]

	slot.helper.stateMu.Lock()
	if slot.helper.draining || slot.helper.retired {
		slot.helper.stateMu.Unlock()
		return nil, false
	}
	slot.helper.activeJobs++
	slot.helper.stateMu.Unlock()

	p.claimSlotForStreamLocked(slot, streamKey, exactHit)
	return slot, true
}

func (p *Pool) acquireSlotForStream(ctx context.Context, streamKey string) (*helperSlot, bool) {
	if p.cfg.HelperBin == "" || p.isClosed() {
		return nil, false
	}

	wait := p.cfg.AcquireWait
	if wait <= 0 {
		wait = defaultAcquireWait
	}

	p.idleMu.Lock()
	for len(p.idleList) > 0 {
		if slot, ok := p.popIdleLocked(streamKey); ok {
			p.idleMu.Unlock()
			p.busy.Add(1)
			return slot, true
		}
	}
	w := &poolSlotWaiter{
		streamKey: streamKey,
		grantCh:   make(chan *helperSlot, 1),
	}
	w.elem = p.waiters.PushBack(w)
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
			// A slot was handed off concurrently; return it cleanly so no slot leaks.
			if slot := <-w.grantCh; slot != nil {
				p.releaseSlot(slot, false, false)
			}
			return
		}
		if w.elem != nil {
			p.waiters.Remove(w.elem)
			w.elem = nil
		}
		p.waiting.Add(-1)
		p.idleMu.Unlock()
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case slot := <-w.grantCh:
		if slot == nil {
			return nil, false
		}
		return slot, true
	case <-timer.C:
		cancelWaiter()
		return nil, false
	case <-ctx.Done():
		cancelWaiter()
		return nil, false
	case <-p.poolCtx.Done():
		cancelWaiter()
		return nil, false
	}
}

func (p *Pool) clearBusyStreamLocked(slot *helperSlot, preserveAffinity bool) {
	if slot.activeStreamKey != "" {
		if p.busyByStream[slot.activeStreamKey] == slot {
			delete(p.busyByStream, slot.activeStreamKey)
		}
		if preserveAffinity {
			slot.lastStreamKey = slot.activeStreamKey
		}
		slot.activeStreamKey = ""
	}
}

func (p *Pool) removeIdleSlotsForHelperLocked(h *warmHelper) {
	n := 0
	for _, s := range p.idleList {
		if s.helper != h {
			p.idleList[n] = s
			n++
		}
	}
	for i := n; i < len(p.idleList); i++ {
		p.idleList[i] = nil
	}
	if n != len(p.idleList) {
		p.idleList = p.idleList[:n]
	}
}

func (p *Pool) releaseSlot(slot *helperSlot, countJob bool, forceRecycle bool) {
	p.busy.Add(-1)
	h := slot.helper
	closed := p.isClosed()

	p.idleMu.Lock()
	p.clearBusyStreamLocked(slot, !closed && !forceRecycle)
	h.stateMu.Lock()
	if countJob {
		h.jobsServed++
	}
	if h.activeJobs > 0 {
		h.activeJobs--
	}
	if h.activeJobs == 0 {
		h.lastUsedAt = time.Now()
	}
	shouldDrain := closed || forceRecycle || h.draining || h.jobsServed >= p.cfg.MaxJobsPerHelper
	if !shouldDrain && len(p.idleList) < p.maxSlots() {
		h.stateMu.Unlock()
		if !p.handoffSlotLocked(slot) {
			p.idleList = append(p.idleList, slot)
		}
		p.idleMu.Unlock()
		return
	}
	h.draining = true
	// Shadow-spawn (blue-green replacement): spawn a replacement helper on the
	// first drain transition when below MinWarmProcs or when callers are waiting,
	// eliminating pool blackouts during recycling without keeping burst helpers warm.
	needRespawn := !closed && !h.respawned
	if needRespawn {
		h.respawned = true
	}
	lastOut := h.activeJobs == 0 && !h.retired
	if lastOut {
		h.retired = true
	}
	h.stateMu.Unlock()
	p.removeIdleSlotsForHelperLocked(h)
	p.idleMu.Unlock()

	if needRespawn && p.shouldRespawn() {
		p.respawns.Add(1)
		p.bgWG.Add(1)
		go func() {
			defer p.bgWG.Done()
			p.respawnOne()
		}()
	}

	if !lastOut {
		return
	}
	p.unregisterHelper(h)
	p.bgWG.Add(1)
	go func() {
		defer p.bgWG.Done()
		h.shutdown(p.cfg.CancelTimeout)
	}()
}

func (p *Pool) retireSlotAndRespawn(slot *helperSlot, countRespawn bool) {
	p.busy.Add(-1)
	h := slot.helper
	closed := p.isClosed()

	p.idleMu.Lock()
	p.clearBusyStreamLocked(slot, false)
	h.stateMu.Lock()
	if h.activeJobs > 0 {
		h.activeJobs--
	}
	h.draining = true
	needRespawn := !closed && !h.respawned
	if needRespawn {
		h.respawned = true
	}
	firstRetire := !h.retired
	h.retired = true
	h.stateMu.Unlock()
	p.removeIdleSlotsForHelperLocked(h)
	p.idleMu.Unlock()

	p.unregisterHelper(h)
	if !firstRetire {
		h.kill()
		return
	}
	doRespawn := needRespawn && p.shouldRespawn()
	if doRespawn && countRespawn {
		p.respawns.Add(1)
	}
	p.bgWG.Add(1)
	go func() {
		defer p.bgWG.Done()
		h.kill()
		if doRespawn && !p.isClosed() {
			p.respawnOne()
		}
	}()
}

func (p *Pool) countActiveHelpersLocked() int {
	activeHelpers := 0
	for existing := range p.allHelpers {
		existing.stateMu.Lock()
		isDraining := existing.draining || existing.retired
		existing.stateMu.Unlock()
		if !isDraining {
			activeHelpers++
		}
	}
	return activeHelpers
}

func (p *Pool) shouldRespawn() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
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
	waiting := int(p.waiting.Load())
	if waiting <= 0 || p.spawning >= waiting {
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
		if !p.addSpawnedHelper(h) {
			h.shutdown(p.cfg.CancelTimeout)
			return
		}
		p.cfg.Logger.Info("on-demand GPU helper ready",
			"lane", p.cfg.Lane,
			"pid", h.pid,
			"hw_backend", h.ready.HWBackend,
			"hw_context_warm", h.ready.HWContextWarm,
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
	active := p.countActiveHelpersLocked()
	excess := active - p.minWarmProcs
	if excess <= 0 {
		p.mu.Unlock()
		return
	}
	candidates := make([]*warmHelper, 0, len(p.allHelpers))
	for h := range p.allHelpers {
		candidates = append(candidates, h)
	}
	p.mu.Unlock()

	for _, h := range candidates {
		if excess <= 0 || p.isClosed() {
			break
		}
		p.idleMu.Lock()
		h.stateMu.Lock()
		canReap := !h.draining && !h.retired && h.activeJobs == 0 &&
			!h.lastUsedAt.IsZero() && now.Sub(h.lastUsedAt) >= p.cfg.IdleReapTimeout
		if canReap {
			h.draining = true
			h.retired = true
			h.respawned = true
		}
		h.stateMu.Unlock()
		if canReap {
			p.removeIdleSlotsForHelperLocked(h)
		}
		p.idleMu.Unlock()

		if !canReap {
			continue
		}
		excess--
		p.unregisterHelper(h)
		p.cfg.Logger.Info("reaping idle GPU helper",
			"lane", p.cfg.Lane,
			"pid", h.pid,
			"idle_timeout", p.cfg.IdleReapTimeout.String(),
		)
		h.shutdown(p.cfg.CancelTimeout)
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
			if !p.addIdleHelper(h) {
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

func (p *Pool) addIdleHelper(h *warmHelper) bool {
	return p.addHelper(h, false)
}

func (p *Pool) addSpawnedHelper(h *warmHelper) bool {
	return p.addHelper(h, true)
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
	if len(p.idleList) < p.maxSlots() {
		slot := &helperSlot{helper: h}
		if !p.handoffSlotLocked(slot) {
			p.idleList = append(p.idleList, slot)
		}
		added = true
	}
	p.idleMu.Unlock()

	if !added {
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

// HelperSupportsJob reports whether the resident goby-media-worker can execute
// payload without rejecting it with FallbackOK. Running this check BEFORE
// starting input pumping ensures single-pass demux_stream bodies are never
// partially consumed before falling back to CLI FFmpeg.
func HelperSupportsJob(payload helperwire.JobStartPayload, hw hwspec.HardwareMatrix, ready *helperwire.ReadyPayload) bool {
	switch payload.Mode {
	case "audio_cmaf":
		ac := strings.ToLower(strings.TrimSpace(payload.AudioCodec))
		return ac == "aac" || ac == "opus" || ac == "libopus"

	case "window_cmaf":
		if bc := strings.TrimSpace(payload.BurnSubtitleCodec); bc != "" && !helperSupportsBitmapSubtitleCodec(bc) {
			return false
		}
		if payload.AudioCodec != "" && payload.AudioStreamIndex >= 0 {
			ac := strings.ToLower(strings.TrimSpace(payload.AudioCodec))
			if ac != "copy" && ac != "aac" && ac != "opus" && ac != "libopus" {
				return false
			}
		}

		vcodec := strings.ToLower(strings.TrimSpace(payload.VideoCodec))
		if vcodec == "" {
			vcodec = "h264"
		}
		sel := hw.SelectBackend(hwspec.BackendRequest{
			SourceCodec:      payload.SourceCodec,
			SourceBitDepth:   payload.SourceBitDepth,
			SourceHDR:        payload.SourceHDR,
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

		hdr := strings.ToLower(strings.TrimSpace(payload.SourceHDR))
		isHDR := hdr != "" && hdr != "none" && hdr != "sdr"
		isDV := hdr == "dolbyvision" || hdr == "dolby_vision" || hdr == "dovi" || hdr == "dv"
		preserveHDR := payload.PreserveHDR && isHDR && !isDV && vcodec != "h264" && vcodec != "avc"

		if sel.Filter == hwspec.BackendVulkan && !hw.Filters.VulkanLibplacebo {
			return false
		}
		if sel.Filter == hwspec.BackendVulkan && payload.SourceInterlaced && !hw.Filters.VulkanYadif {
			return false
		}
		if isHDR && !preserveHDR {
			if isDV && (sel.Filter != hwspec.BackendVulkan || !hw.Filters.VulkanLibplacebo) {
				return false
			}
			if sel.Filter == hwspec.BackendVulkan && ready != nil {
				rb := normalizePoolHWBackend(ready.HWBackend)
				if !ready.HWContextWarm || (rb != hwspec.BackendVAAPI && rb != hwspec.BackendVulkan && rb != hwspec.BackendCUDA && rb != hwspec.BackendQSV) {
					return false
				}
			}
		} else if sel.Filter == hwspec.BackendVulkan && sel.Encode != hwspec.BackendVulkan {
			return false
		}

		if !helperSupportsVideoCodec(vcodec, sel.Encode) {
			return false
		}
		if ready != nil {
			if sel.Encode != "" && sel.Encode != hwspec.BackendSoftware {
				if !ready.HWContextWarm || normalizePoolHWBackend(ready.HWBackend) != normalizePoolHWBackend(sel.Encode) {
					return false
				}
			}
			if sel.Decode != "" && sel.Decode != hwspec.BackendSoftware {
				if !ready.HWContextWarm || normalizePoolHWBackend(ready.HWBackend) != normalizePoolHWBackend(sel.Decode) {
					return false
				}
			}
		}
		return true

	default:
		return false
	}
}

func normalizePoolHWBackend(backend string) string {
	return normalizeHWBackend(backend)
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
	eb := normalizePoolHWBackend(encodeBackend)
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
