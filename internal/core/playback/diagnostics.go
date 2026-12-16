package playback

import (
	"sync"
	"sync/atomic"
	"time"
)

const decisionShardCount = 64

// DefaultDecisionLogCapacity is the default number of recent playback decision
// traces retained in memory by DecisionLog.
const DefaultDecisionLogCapacity = 256

// DecisionTrace captures a structured, protocol-neutral audit record of one
// playback.Plan decision for diagnostics and observability.
type DecisionTrace struct {
	PlaybackID       int64            `json:"playback_id,string,omitempty"`
	IntentRevision   int64            `json:"intent_revision,omitempty"`
	VideoRoute       string           `json:"observed_video_route,omitempty"`
	AudioRoute       string           `json:"observed_audio_route,omitempty"`
	Presented        bool             `json:"presented,omitempty"`
	ShadowAssetID    int64            `json:"shadow_asset_id,omitempty"`
	ShadowTier       DeliveryTier     `json:"shadow_tier,omitempty"`
	VideoAction      TrackAction      `json:"video_action,omitempty"`
	AudioAction      TrackAction      `json:"audio_action,omitempty"`
	GridDurationMS   int64            `json:"grid_duration_ms,omitempty"`
	HasSubWindow     bool             `json:"has_sub_window,omitempty"`
	Timestamp        time.Time        `json:"timestamp"`
	Protocol         string           `json:"protocol"`
	UserID           int64            `json:"user_id"`
	SessionID        int64            `json:"session_id"`
	ItemID           int64            `json:"item_id"`
	AssetID          int64            `json:"asset_id"`
	Tier             DeliveryTier     `json:"tier"`
	ProfileHash      string           `json:"profile_hash"`
	AudioProfileHash string           `json:"audio_profile_hash,omitempty"`
	TranscodeReason  string           `json:"transcode_reason,omitempty"`
	SubtitleDelivery SubtitleDelivery `json:"subtitle_delivery"`
	SourceVideoCodec string           `json:"source_video_codec,omitempty"`
	SourceWidth      int              `json:"source_width,omitempty"`
	SourceHeight     int              `json:"source_height,omitempty"`
	SourceHDR        bool             `json:"source_hdr,omitempty"`
	TargetVideoCodec string           `json:"target_video_codec,omitempty"`
	TargetWidth      int              `json:"target_width,omitempty"`
	TargetHeight     int              `json:"target_height,omitempty"`
	TargetBitrateBPS int64            `json:"target_bitrate_bps,omitempty"`
	TargetAudioCodec string           `json:"target_audio_codec,omitempty"`
	TargetBitDepth   int              `json:"target_bit_depth,omitempty"`
	ToneMapSDR       bool             `json:"tone_map_sdr,omitempty"`
	PlanDurationUS   int64            `json:"plan_duration_us"`
}

// DecisionSummary reports cumulative playback planning counters across all
// recorded decisions (including entries evicted from the ring buffer).
type DecisionSummary struct {
	TotalPlans int64            `json:"total_plans"`
	ByTier     map[string]int64 `json:"by_tier"`
	ByReason   map[string]int64 `json:"by_reason"`
}

type decisionKey struct{ playbackID, intent, assetID int64 }

func (t DecisionTrace) key() decisionKey {
	return decisionKey{t.PlaybackID, t.IntentRevision, t.AssetID}
}

func decisionShardIndex(playbackID int64) int {
	h := uint64(playbackID) * 0x9e3779b97f4a7c15
	return int(h >> 58)
}

type observedRouteState struct {
	videoRoute string
	audioRoute string
	presented  bool
}

type observedRoute struct {
	state atomic.Pointer[observedRouteState]
}

type decisionShard struct {
	entries atomic.Pointer[map[decisionKey]*observedRoute]
	_       [120]byte // pad to 128B cache line to avoid false sharing
}

type ringSlot struct {
	trace DecisionTrace
	obs   *observedRoute
}

// DecisionLog bounds both planning traces and their execution lookup index.
// Record, Recent, and Summary synchronize on mu, while Observe (invoked on
// every media HTTP segment request) is completely lock-free across 64 padded
// copy-on-write shards and atomic observed-state pointers.
type DecisionLog struct {
	shards   [decisionShardCount]decisionShard
	mu       sync.RWMutex
	ring     []ringSlot
	head     int
	count    int
	total    int64
	byTier   map[string]int64
	byReason map[string]int64
}

// NewDecisionLog creates a DecisionLog retaining up to capacity recent traces.
// When capacity <= 0, DefaultDecisionLogCapacity (256) is used.
func NewDecisionLog(capacity int) *DecisionLog {
	if capacity <= 0 {
		capacity = DefaultDecisionLogCapacity
	}
	return &DecisionLog{
		ring:     make([]ringSlot, capacity),
		byTier:   make(map[string]int64),
		byReason: make(map[string]int64),
	}
}

func (l *DecisionLog) indexedCount() int {
	total := 0
	for i := range l.shards {
		if mp := l.shards[i].entries.Load(); mp != nil {
			total += len(*mp)
		}
	}
	return total
}

func (l *DecisionLog) updateShardLocked(
	shardIdx int,
	delKey decisionKey,
	delObs *observedRoute,
	addKey decisionKey,
	addObs *observedRoute,
) {
	sh := &l.shards[shardIdx]
	curPtr := sh.entries.Load()
	var cur map[decisionKey]*observedRoute
	if curPtr != nil {
		cur = *curPtr
	}

	shouldDelete := delObs != nil && cur[delKey] == delObs
	if !shouldDelete && addObs == nil {
		return
	}

	nextCap := len(cur)
	if addObs != nil {
		nextCap++
	}
	if shouldDelete && nextCap > 0 {
		nextCap--
	}
	if nextCap == 0 {
		sh.entries.Store(nil)
		return
	}
	next := make(map[decisionKey]*observedRoute, nextCap)
	for k, v := range cur {
		if shouldDelete && k == delKey {
			continue
		}
		next[k] = v
	}
	if addObs != nil {
		next[addKey] = addObs
	}
	sh.entries.Store(&next)
}

// Record appends trace to the bounded ring buffer and updates cumulative counters.
// Calling Record on a nil DecisionLog is a safe no-op.
func (l *DecisionLog) Record(trace DecisionTrace) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	capN := len(l.ring)
	if capN == 0 {
		capN = DefaultDecisionLogCapacity
		l.ring = make([]ringSlot, capN)
	}

	old := l.ring[l.head]
	var newObs *observedRoute
	if trace.PlaybackID > 0 {
		newObs = &observedRoute{}
		if trace.VideoRoute != "" || trace.AudioRoute != "" || trace.Presented {
			newObs.state.Store(&observedRouteState{
				videoRoute: trace.VideoRoute,
				audioRoute: trace.AudioRoute,
				presented:  trace.Presented,
			})
		}
	}

	oldActive := old.trace.PlaybackID > 0 && old.obs != nil
	newActive := newObs != nil
	if oldActive && newActive && decisionShardIndex(old.trace.PlaybackID) == decisionShardIndex(trace.PlaybackID) {
		l.updateShardLocked(decisionShardIndex(trace.PlaybackID), old.trace.key(), old.obs, trace.key(), newObs)
	} else {
		if oldActive {
			l.updateShardLocked(decisionShardIndex(old.trace.PlaybackID), old.trace.key(), old.obs, decisionKey{}, nil)
		}
		if newActive {
			l.updateShardLocked(decisionShardIndex(trace.PlaybackID), decisionKey{}, nil, trace.key(), newObs)
		}
	}

	l.ring[l.head] = ringSlot{trace: trace, obs: newObs}
	l.head = (l.head + 1) % capN
	if l.count < capN {
		l.count++
	}

	l.total++
	if l.byTier == nil {
		l.byTier = make(map[string]int64)
	}
	if l.byReason == nil {
		l.byReason = make(map[string]int64)
	}
	if trace.Tier != "" {
		l.byTier[string(trace.Tier)]++
	}
	if trace.TranscodeReason != "" {
		l.byReason[trace.TranscodeReason]++
	}
}

// Observe records only what this node witnessed. A served route does not
// establish hardware execution, nor does it prove the client presented a frame.
// Observe is completely lock-free and allocates zero bytes once steady-state
// routes are recorded.
func (l *DecisionLog) Observe(playbackID, intent, assetID int64, video, audio string, presented bool) {
	if l == nil || playbackID <= 0 {
		return
	}
	mp := l.shards[decisionShardIndex(playbackID)].entries.Load()
	if mp == nil {
		return
	}
	obs := (*mp)[decisionKey{playbackID: playbackID, intent: intent, assetID: assetID}]
	if obs == nil {
		return
	}
	for {
		cur := obs.state.Load()
		var (
			curVideo, curAudio string
			curPresented       bool
		)
		if cur != nil {
			curVideo, curAudio, curPresented = cur.videoRoute, cur.audioRoute, cur.presented
		}
		nextVideo := curVideo
		if video != "" {
			nextVideo = video
		}
		nextAudio := curAudio
		if audio != "" {
			nextAudio = audio
		}
		nextPresented := curPresented || presented
		if nextVideo == curVideo && nextAudio == curAudio && nextPresented == curPresented {
			return
		}
		next := &observedRouteState{
			videoRoute: nextVideo,
			audioRoute: nextAudio,
			presented:  nextPresented,
		}
		if obs.state.CompareAndSwap(cur, next) {
			return
		}
	}
}

// Recent returns up to limit most recent traces in newest-first order.
// If limit <= 0, all buffered traces are returned. Safe on a nil receiver.
func (l *DecisionLog) Recent(limit int) []DecisionTrace {
	if l == nil {
		return []DecisionTrace{}
	}
	l.mu.RLock()
	defer l.mu.RUnlock()

	if l.count == 0 {
		return []DecisionTrace{}
	}
	n := l.count
	if limit > 0 && limit < n {
		n = limit
	}
	capN := len(l.ring)
	out := make([]DecisionTrace, n)
	for i := 0; i < n; i++ {
		idx := (l.head - 1 - i) % capN
		if idx < 0 {
			idx += capN
		}
		slot := l.ring[idx]
		trace := slot.trace
		if slot.obs != nil {
			if st := slot.obs.state.Load(); st != nil {
				trace.VideoRoute = st.videoRoute
				trace.AudioRoute = st.audioRoute
				trace.Presented = st.presented
			}
		}
		out[i] = trace
	}
	return out
}

// Summary returns a snapshot copy of cumulative planning counters.
// Safe on a nil receiver.
func (l *DecisionLog) Summary() DecisionSummary {
	if l == nil {
		return DecisionSummary{
			ByTier:   make(map[string]int64),
			ByReason: make(map[string]int64),
		}
	}
	l.mu.RLock()
	defer l.mu.RUnlock()

	tiers := make(map[string]int64, len(l.byTier))
	for k, v := range l.byTier {
		tiers[k] = v
	}
	reasons := make(map[string]int64, len(l.byReason))
	for k, v := range l.byReason {
		reasons[k] = v
	}
	return DecisionSummary{
		TotalPlans: l.total,
		ByTier:     tiers,
		ByReason:   reasons,
	}
}

// TraceFromPlan builds a DecisionTrace from a completed playback.Plan call so
// protocol adapters and native handlers can record decisions in a single line.
func TraceFromPlan(
	protocol string,
	userID, sessionID, itemID int64,
	desc AssetDescriptor,
	plan MediaPlan,
	planDur time.Duration,
	now time.Time,
) DecisionTrace {
	ts := now
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}
	durUS := planDur.Microseconds()
	if durUS < 0 {
		durUS = 0
	}
	trace := DecisionTrace{
		VideoAction: plan.VideoAction, AudioAction: plan.AudioAction, GridDurationMS: plan.GridDurationMS, HasSubWindow: plan.HasSubWindow,
		Timestamp:        ts,
		Protocol:         protocol,
		UserID:           userID,
		SessionID:        sessionID,
		ItemID:           itemID,
		AssetID:          desc.AssetID,
		Tier:             plan.Tier,
		ProfileHash:      plan.ProfileHash,
		AudioProfileHash: plan.AudioProfileHash,
		TranscodeReason:  plan.TranscodeReason,
		SubtitleDelivery: plan.SubtitleDelivery,
		TargetVideoCodec: plan.TargetVideoCodec,
		TargetWidth:      plan.TargetWidth,
		TargetHeight:     plan.TargetHeight,
		TargetBitrateBPS: plan.TargetBitrateBPS,
		TargetAudioCodec: plan.TargetAudioCodec,
		TargetBitDepth:   plan.TargetBitDepth,
		ToneMapSDR:       plan.ToneMapSDR,
		PlanDurationUS:   durUS,
	}
	if desc.Video != nil {
		trace.SourceVideoCodec = normalize(desc.Video.Codec)
		trace.SourceWidth = desc.Video.Width
		trace.SourceHeight = desc.Video.Height
		trace.SourceHDR = desc.Video.HDR || desc.Video.DolbyVision
	}
	return trace
}
