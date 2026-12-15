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

// HasWarmStream reports whether an idle warm helper in this pool currently
// retains a cached StreamSession pinned to streamKey.
func (p *Pool) HasWarmStream(streamKey string) bool {
	if p == nil || streamKey == "" {
		return false
	}
	p.idleMu.Lock()
	defer p.idleMu.Unlock()
	for _, h := range p.idleList {
		if h.lastStreamKey == streamKey {
			return true
		}
	}
	return false
}

// WarmStreamKeys returns the stream keys currently pinned on idle warm helpers
// in this pool (most recently used first).
func (p *Pool) WarmStreamKeys() []string {
	if p == nil {
		return nil
	}
	p.idleMu.Lock()
	defer p.idleMu.Unlock()
	if len(p.idleList) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.idleList))
	for i := len(p.idleList) - 1; i >= 0; i-- {
		if k := p.idleList[i].lastStreamKey; k != "" {
			out = append(out, k)
		}
	}
	return out
}

func (p *Pool) claimHelperForStreamLocked(h *warmHelper, streamKey string, exactHit bool) {
	if streamKey != "" {
		if exactHit {
			p.sessionHits.Add(1)
		} else {
			p.sessionMisses.Add(1)
		}
	}
	h.activeStreamKey = streamKey
}

// handoffHelperLocked delivers a warm or newly spawned helper directly to a
// queued waiter (preferring an exact streamKey affinity match, else FIFO head)
// without broadcast wakeups or re-locking. Caller must hold p.idleMu.
func (p *Pool) handoffHelperLocked(h *warmHelper) bool {
	front := p.waiters.Front()
	if front == nil {
		return false
	}
	chosen := front
	exactHit := false
	if h.lastStreamKey != "" {
		for e := front; e != nil; e = e.Next() {
			w := e.Value.(*poolWaiter)
			if w.streamKey == h.lastStreamKey {
				chosen = e
				exactHit = true
				break
			}
		}
	}
	w := chosen.Value.(*poolWaiter)
	p.waiters.Remove(chosen)
	w.elem = nil
	w.granted = true
	p.waiting.Add(-1)

	h.stateMu.Lock()
	if h.retired || h.busy {
		h.stateMu.Unlock()
		w.granted = false
		w.elem = p.waiters.PushFront(w)
		p.waiting.Add(1)
		return false
	}
	h.busy = true
	h.stateMu.Unlock()

	p.claimHelperForStreamLocked(h, w.streamKey, exactHit)
	p.busy.Add(1)
	w.grantCh <- h
	return true
}

// popIdleLocked selects an idle helper under p.idleMu:
//  1. Exact streamKey affinity match (highest priority — hits warm StreamSession).
//  2. Prefers a cold helper (lastStreamKey == "") first, then falls back to the
//     least-recently-used (index 0) idle helper so active users' warm sessions stay pinned.
func (p *Pool) popIdleLocked(streamKey string) (*warmHelper, bool) {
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
		for i, h := range p.idleList {
			if h.lastStreamKey == "" {
				pickIdx = i
				break
			}
		}
		if pickIdx < 0 {
			pickIdx = 0 // LRU eviction
		}
	}

	h := p.idleList[pickIdx]
	copy(p.idleList[pickIdx:], p.idleList[pickIdx+1:])
	p.idleList[len(p.idleList)-1] = nil
	p.idleList = p.idleList[:len(p.idleList)-1]

	h.stateMu.Lock()
	if h.retired || h.busy {
		h.stateMu.Unlock()
		return nil, false
	}
	h.busy = true
	h.stateMu.Unlock()

	p.claimHelperForStreamLocked(h, streamKey, exactHit)
	return h, true
}

func (p *Pool) acquireHelperForStream(ctx context.Context, streamKey string) (*warmHelper, error) {
	if p.cfg.HelperBin == "" || p.isClosed() {
		return nil, ErrHelperUnavailable
	}

	wait := p.cfg.AcquireWait
	if wait <= 0 {
		wait = defaultAcquireWait
	}

	p.idleMu.Lock()
	for len(p.idleList) > 0 {
		if h, ok := p.popIdleLocked(streamKey); ok {
			p.idleMu.Unlock()
			p.busy.Add(1)
			return h, nil
		}
	}
	w := &poolWaiter{
		streamKey: streamKey,
		grantCh:   make(chan *warmHelper, 1),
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
			// A helper was handed off concurrently; return it cleanly so none leaks.
			if h := <-w.grantCh; h != nil {
				p.releaseHelper(h, false)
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

func (p *Pool) releaseHelper(h *warmHelper, countJob bool) {
	p.busy.Add(-1)
	closed := p.isClosed()

	p.idleMu.Lock()
	if !closed && h.activeStreamKey != "" {
		h.lastStreamKey = h.activeStreamKey
	}
	h.activeStreamKey = ""
	h.stateMu.Lock()
	if countJob {
		h.jobsServed++
	}
	h.busy = false
	h.lastUsedAt = time.Now()
	shouldRetire := closed || h.retired || h.jobsServed >= p.cfg.MaxJobsPerHelper
	if !shouldRetire && len(p.idleList) < p.cfg.PoolSize {
		h.stateMu.Unlock()
		if !p.handoffHelperLocked(h) {
			p.idleList = append(p.idleList, h)
		}
		p.idleMu.Unlock()
		return
	}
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

func (p *Pool) retireHelperAndRespawn(h *warmHelper) {
	p.busy.Add(-1)
	closed := p.isClosed()

	p.idleMu.Lock()
	h.activeStreamKey = ""
	h.stateMu.Lock()
	h.busy = false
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
		if !p.addHelper(h, true) {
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
			canReap = !h.retired && !h.busy && !h.disposed &&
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
		if !p.handoffHelperLocked(h) {
			p.idleList = append(p.idleList, h)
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
		} else if sel.Filter == hwspec.BackendVulkan && sel.Encode != hwspec.BackendVulkan {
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
