package gpupool

import (
	"context"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/helperwire"
)

func (p *Pool) notifyIdleLocked() {
	close(p.idleWake)
	p.idleWake = make(chan struct{})
}

// popIdleLocked selects an idle session slot under p.idleMu:
//  1. Exact streamKey affinity match (highest priority — hits warm StreamSession).
//  2. If requireExact is false: prefers a cold slot (lastStreamKey == "") first,
//     then falls back to the least-recently-used (index 0) idle slot so active
//     users' warm sessions stay pinned.
func (p *Pool) popIdleLocked(streamKey string, requireExact bool) (*helperSlot, bool) {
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
		if requireExact {
			return nil, false
		}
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
	deadline := time.Now().Add(wait)
	var affinityDeadline time.Time
	affinityChecked := false
	isWaiting := false
	defer func() {
		if isWaiting {
			p.waiting.Add(-1)
		}
	}()

	for {
		p.idleMu.Lock()
		// Fast path: exact stream affinity hit in idleList.
		if streamKey != "" {
			if slot, ok := p.popIdleLocked(streamKey, true); ok {
				p.idleMu.Unlock()
				p.busy.Add(1)
				return slot, true
			}
		}

		// If the exact stream is currently busy on a slot (e.g. a concurrent seek
		// just sent OpCancel and is ~0.5ms away from releasing that slot), wait
		// briefly for that exact slot rather than evicting another user's warm session.
		waitForExact := false
		if streamKey != "" && p.busyByStream[streamKey] != nil {
			now := time.Now()
			if !affinityChecked {
				affinityChecked = true
				grace := defaultAffinityGraceWait
				if rem := time.Until(deadline); rem < grace {
					grace = rem
				}
				if grace > 0 {
					affinityDeadline = now.Add(grace)
				}
			}
			if !affinityDeadline.IsZero() && now.Before(affinityDeadline) {
				waitForExact = true
			}
		}

		if !waitForExact {
			if slot, ok := p.popIdleLocked(streamKey, false); ok {
				p.idleMu.Unlock()
				p.busy.Add(1)
				return slot, true
			}
		}

		wake := p.idleWake
		p.idleMu.Unlock()

		if !isWaiting {
			isWaiting = true
			p.waiting.Add(1)
		}
		if !waitForExact {
			p.tryStartDemandSpawn()
		}

		waitUntil := deadline
		if waitForExact && affinityDeadline.Before(waitUntil) {
			waitUntil = affinityDeadline
		}
		rem := time.Until(waitUntil)
		if rem <= 0 {
			if waitForExact {
				// Grace window expired; re-loop once to take any idle LRU slot.
				continue
			}
			return nil, false
		}
		timer := time.NewTimer(rem)
		select {
		case <-wake:
			timer.Stop()
		case <-timer.C:
			if !waitForExact {
				return nil, false
			}
		case <-ctx.Done():
			timer.Stop()
			return nil, false
		case <-p.poolCtx.Done():
			timer.Stop()
			return nil, false
		}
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
		p.notifyIdleLocked()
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
		p.idleList = append(p.idleList, slot)
		p.notifyIdleLocked()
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
			p.idleMu.Lock()
			p.notifyIdleLocked()
			p.idleMu.Unlock()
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
		p.idleList = append(p.idleList, &helperSlot{helper: h})
		p.notifyIdleLocked()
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

// HelperSupportsJob reports whether the resident goby-gpu-helper can execute
// payload without rejecting it with FallbackOK. Running this check BEFORE
// starting input pumping ensures single-pass demux_stream bodies are never
// partially consumed before falling back to CLI FFmpeg.
func HelperSupportsJob(payload helperwire.JobStartPayload, hw ffmpeg.HardwareMatrix, ready *helperwire.ReadyPayload) bool {
	switch payload.Mode {
	case "audio_cmaf":
		ac := strings.ToLower(strings.TrimSpace(payload.AudioCodec))
		return ac == "aac" || ac == "opus" || ac == "libopus"

	case "window_cmaf", "progressive":
		fg := payload.FilterGraph
		if strings.Contains(fg, "overlay=") {
			return false
		}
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
		sel := hw.SelectBackend(ffmpeg.BackendRequest{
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

		if sel.Filter == ffmpeg.BackendVulkan && payload.SourceInterlaced {
			return false
		}
		if isHDR && !preserveHDR {
			if isDV && (sel.Filter != ffmpeg.BackendVulkan || !hw.Filters.VulkanLibplacebo) {
				return false
			}
			if sel.Filter == ffmpeg.BackendVulkan && ready != nil {
				rb := normalizePoolHWBackend(ready.HWBackend)
				if !ready.HWContextWarm || (rb != ffmpeg.BackendVAAPI && rb != ffmpeg.BackendVulkan && rb != ffmpeg.BackendCUDA && rb != ffmpeg.BackendQSV) {
					return false
				}
			}
		} else if sel.Filter == ffmpeg.BackendVulkan {
			return false
		}

		if !helperSupportsVideoCodec(vcodec, sel.Encode) {
			return false
		}
		if ready != nil {
			if sel.Encode != "" && sel.Encode != ffmpeg.BackendSoftware {
				if !ready.HWContextWarm || normalizePoolHWBackend(ready.HWBackend) != normalizePoolHWBackend(sel.Encode) {
					return false
				}
			}
			if sel.Decode != "" && sel.Decode != ffmpeg.BackendSoftware {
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
	if eb == "" || eb == ffmpeg.BackendSoftware {
		switch c {
		case "h264", "avc", "hevc", "h265", "av1", "vp9", "mpeg4":
			return true
		default:
			return false
		}
	}
	if eb == ffmpeg.BackendVideoToolbox {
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
