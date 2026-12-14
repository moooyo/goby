package compute

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/bus"
)

const (
	defaultWorkerStaleTTL     = 45 * time.Second
	defaultWorkerCacheTTL     = 15 * time.Second
	defaultWorkerUnhealthyTTL = 15 * time.Second
	defaultWorkerBusyTTL      = 150 * time.Millisecond
	maxWorkerCacheEntries     = 1024
)

var workerRegistrySeq atomic.Uint64

type noMatchingWorkerError string

func (e noMatchingWorkerError) Error() string           { return string(e) }
func (e noMatchingWorkerError) WorkerUnavailable() bool { return true }

var (
	// ErrWorkerNotFound indicates the target worker ID does not exist in the repository.
	ErrWorkerNotFound = errors.New("compute: worker not found")
	// ErrNoMatchingWorker indicates no healthy, non-draining remote worker satisfies
	// the requested capability matrix with available encode slots.
	ErrNoMatchingWorker error = noMatchingWorkerError("compute: no matching remote worker available")
)

// WorkerRecord represents one registered stateless goby-worker node and its
// real startup-probed hardware capability matrix.
type WorkerRecord struct {
	WorkerID      string                `json:"worker_id"`
	AdvertiseURL  string                `json:"advertise_url"`
	Capabilities  ffmpeg.HardwareMatrix `json:"capabilities"`
	EncodeSlots   int                   `json:"encode_slots"`
	FreeSlots     int                   `json:"free_slots"`
	EWMALoad      float32               `json:"ewma_load"`
	Draining      bool                  `json:"draining"`
	LastHeartbeat time.Time             `json:"last_heartbeat_at"`
}

// WorkerStateEvent is published onto bus.TopicWorkerState on registration,
// heartbeat, drain state transitions, and worker deletion.
type WorkerStateEvent struct {
	Action        string                 `json:"action"` // "heartbeat" | "draining" | "deleted"
	Origin        string                 `json:"origin,omitempty"`
	WorkerID      string                 `json:"worker_id"`
	AdvertiseURL  string                 `json:"advertise_url,omitempty"`
	Capabilities  *ffmpeg.HardwareMatrix `json:"capabilities,omitempty"`
	EncodeSlots   int                    `json:"encode_slots,omitempty"`
	FreeSlots     int                    `json:"free_slots,omitempty"`
	EWMALoad      float32                `json:"ewma_load,omitempty"`
	Draining      bool                   `json:"draining"`
	LastHeartbeat time.Time              `json:"last_heartbeat_at,omitempty"`
}

// CapabilityRequirement specifies the source and target transcode attributes
// used to match and rank remote workers.
type CapabilityRequirement struct {
	SourceCodec             string
	SourceBitDepth          int
	SourceChroma            string
	SourceHDR               string
	SourceInterlaced        bool
	PreserveHDR             bool
	TargetCodec             string
	TargetBitDepth          int
	BurnSubtitle            bool
	RequireHardware         bool
	RequireVAAPIDeinterlace bool
	RequireVulkanTonemap    bool
	RequireVulkanYadif      bool
	// PreferredWorkerID optionally pins routing to a warm session-affiliated
	// worker when it is healthy, non-draining, not busy-cooled, matches the
	// top capability tier, and has available slot headroom.
	PreferredWorkerID string
	// ReuseKey optionally steers cold requests from independent server nodes for
	// the same asset, revision, transcode spec, and segment window toward the
	// same eligible producer worker via deterministic rendezvous (HRW) ranking,
	// while preserving capability tiers, capacity availability (FreeSlots > 0),
	// and ranked failover. This is best-effort producer affinity and does not
	// guarantee cross-node exactly-once execution.
	ReuseKey string
}

// CapabilityRequirementFromPlan derives a remote worker CapabilityRequirement
// from a protocol-neutral playback asset descriptor and MediaPlan.
func CapabilityRequirementFromPlan(asset playback.AssetDescriptor, plan playback.MediaPlan) CapabilityRequirement {
	req := CapabilityRequirement{
		TargetCodec:    plan.TargetVideoCodec,
		TargetBitDepth: plan.TargetBitDepth,
		BurnSubtitle:   plan.SubtitleDelivery == playback.SubtitleBurnIn,
	}
	if asset.Video != nil {
		req.SourceCodec = asset.Video.Codec
		req.SourceBitDepth = asset.Video.BitDepth
		req.SourceChroma = asset.Video.Chroma
		req.SourceInterlaced = asset.Video.Interlaced
		switch {
		case asset.Video.DolbyVision:
			req.SourceHDR = ffmpeg.HDRDolbyVision
		case asset.Video.HDR:
			req.SourceHDR = ffmpeg.HDR10
			if !plan.ToneMapSDR && plan.TargetBitDepth >= 10 {
				req.PreserveHDR = true
			}
		}
	}
	return req
}

// WorkerRepository persists and queries stateless compute worker heartbeats.
// Each goby-worker owns admission for its own encode slots directly.
type WorkerRepository interface {
	UpsertHeartbeat(ctx context.Context, rec WorkerRecord) error
	MarkDraining(ctx context.Context, workerID string, draining bool) error
	Delete(ctx context.Context, workerID string) error
	ListActive(ctx context.Context, staleCutoff time.Time) ([]WorkerRecord, error)
}

// MemoryWorkerRepo is a thread-safe in-memory WorkerRepository for unit tests
// and single-node deployments without PostgreSQL worker persistence.
type MemoryWorkerRepo struct {
	mu      sync.RWMutex
	workers map[string]WorkerRecord
}

// NewMemoryWorkerRepo constructs an empty in-memory worker repository.
func NewMemoryWorkerRepo() *MemoryWorkerRepo {
	return &MemoryWorkerRepo{
		workers: make(map[string]WorkerRecord),
	}
}

// UpsertHeartbeat inserts or updates a worker heartbeat record while preserving
// any admin-initiated draining state until the worker is explicitly undrained or
// deregistered and re-registered.
func (r *MemoryWorkerRepo) UpsertHeartbeat(_ context.Context, rec WorkerRecord) error {
	rec, err := normalizeWorkerRecord(rec)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if existing, ok := r.workers[rec.WorkerID]; ok && existing.Draining {
		rec.Draining = true
	}
	r.workers[rec.WorkerID] = cloneWorkerRecord(rec)
	r.mu.Unlock()
	return nil
}

// MarkDraining updates a worker's draining flag.
func (r *MemoryWorkerRepo) MarkDraining(_ context.Context, workerID string, draining bool) error {
	workerID = strings.TrimSpace(workerID)
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.workers[workerID]
	if !ok {
		return ErrWorkerNotFound
	}
	rec.Draining = draining
	r.workers[workerID] = rec
	return nil
}

// Delete removes a worker record by ID.
func (r *MemoryWorkerRepo) Delete(_ context.Context, workerID string) error {
	workerID = strings.TrimSpace(workerID)
	r.mu.Lock()
	delete(r.workers, workerID)
	r.mu.Unlock()
	return nil
}

// ListActive returns all non-draining workers whose LastHeartbeat is at or after staleCutoff.
func (r *MemoryWorkerRepo) ListActive(_ context.Context, staleCutoff time.Time) ([]WorkerRecord, error) {
	r.mu.RLock()
	out := make([]WorkerRecord, 0, len(r.workers))
	for _, rec := range r.workers {
		if rec.Draining || rec.LastHeartbeat.Before(staleCutoff) {
			continue
		}
		out = append(out, cloneWorkerRecord(rec))
	}
	r.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].FreeSlots != out[j].FreeSlots {
			return out[i].FreeSlots > out[j].FreeSlots
		}
		if out[i].EWMALoad != out[j].EWMALoad {
			return out[i].EWMALoad < out[j].EWMALoad
		}
		return out[i].WorkerID < out[j].WorkerID
	})
	return out, nil
}

// PGWorkerRepo implements WorkerRepository over the RFC v1.2 PostgreSQL 17
// compute_workers table (created WITH fillfactor = 50 for HOT heartbeat updates).
type PGWorkerRepo struct {
	pool *pgxpool.Pool
}

// NewPGWorkerRepo creates a PostgreSQL-backed WorkerRepository.
func NewPGWorkerRepo(pool *pgxpool.Pool) *PGWorkerRepo {
	return &PGWorkerRepo{pool: pool}
}

// UpsertHeartbeat inserts or updates a worker row in compute_workers.
func (r *PGWorkerRepo) UpsertHeartbeat(ctx context.Context, rec WorkerRecord) error {
	rec, err := normalizeWorkerRecord(rec)
	if err != nil {
		return err
	}
	capsJSON, err := json.Marshal(rec.Capabilities)
	if err != nil {
		return fmt.Errorf("compute: marshal worker capabilities: %w", err)
	}
	_, err = r.pool.Exec(ctx, `
		INSERT INTO compute_workers (
			worker_id, advertise_url, capabilities,
			encode_slots, free_slots, ewma_load, draining, last_heartbeat_at
		) VALUES ($1, $2, $3::jsonb, $4, $5, $6, $7, $8)
		ON CONFLICT (worker_id) DO UPDATE SET
			advertise_url     = EXCLUDED.advertise_url,
			capabilities      = EXCLUDED.capabilities,
			encode_slots      = EXCLUDED.encode_slots,
			free_slots        = EXCLUDED.free_slots,
			ewma_load         = EXCLUDED.ewma_load,
			draining          = compute_workers.draining OR EXCLUDED.draining,
			last_heartbeat_at = EXCLUDED.last_heartbeat_at`,
		rec.WorkerID,
		rec.AdvertiseURL,
		string(capsJSON),
		rec.EncodeSlots,
		rec.FreeSlots,
		rec.EWMALoad,
		rec.Draining,
		rec.LastHeartbeat,
	)
	return err
}

// MarkDraining toggles the draining flag for workerID in compute_workers.
func (r *PGWorkerRepo) MarkDraining(ctx context.Context, workerID string, draining bool) error {
	workerID = strings.TrimSpace(workerID)
	tag, err := r.pool.Exec(ctx, `
		UPDATE compute_workers
		SET draining = $2
		WHERE worker_id = $1`,
		workerID, draining,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrWorkerNotFound
	}
	return nil
}

// Delete removes workerID from compute_workers.
func (r *PGWorkerRepo) Delete(ctx context.Context, workerID string) error {
	workerID = strings.TrimSpace(workerID)
	_, err := r.pool.Exec(ctx, `DELETE FROM compute_workers WHERE worker_id = $1`, workerID)
	return err
}

// ListActive returns all non-draining workers with last_heartbeat_at >= staleCutoff.
func (r *PGWorkerRepo) ListActive(ctx context.Context, staleCutoff time.Time) ([]WorkerRecord, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT worker_id, advertise_url, capabilities,
		       encode_slots, free_slots, ewma_load, draining, last_heartbeat_at
		FROM compute_workers
		WHERE NOT draining
		  AND last_heartbeat_at >= $1
		ORDER BY free_slots DESC, ewma_load ASC, worker_id ASC`,
		staleCutoff,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []WorkerRecord
	for rows.Next() {
		var (
			rec     WorkerRecord
			capsRaw []byte
		)
		if err := rows.Scan(
			&rec.WorkerID,
			&rec.AdvertiseURL,
			&capsRaw,
			&rec.EncodeSlots,
			&rec.FreeSlots,
			&rec.EWMALoad,
			&rec.Draining,
			&rec.LastHeartbeat,
		); err != nil {
			return nil, err
		}
		if len(capsRaw) > 0 {
			if err := json.Unmarshal(capsRaw, &rec.Capabilities); err != nil {
				return nil, fmt.Errorf("compute: decode worker %q capabilities: %w", rec.WorkerID, err)
			}
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// WorkerRegistry manages remote worker heartbeats, maintains an event-driven
// bounded in-memory worker snapshot cache synced over bus.TopicWorkerState,
// tracks dual-track local unhealthy/busy backoff and live slot telemetry, and
// selects ranked healthy workers for transcode capability requirements.
type WorkerRegistry struct {
	repo     WorkerRepository
	eventBus bus.Bus
	staleTTL time.Duration
	cacheTTL time.Duration
	originID string

	mu            sync.RWMutex
	now           func() time.Time
	unsub         func()
	workersCache  map[string]WorkerRecord
	cacheValid    bool
	cacheLoadedAt time.Time
	cacheEpoch    uint64
	backoffUntil  map[string]time.Time
	busyUntil     map[string]time.Time
	rrSeq         atomic.Uint64
}

// NewWorkerRegistry constructs a WorkerRegistry. If repo is nil, an in-memory
// MemoryWorkerRepo is used. If staleTTL <= 0, it defaults to 45s.
func NewWorkerRegistry(repo WorkerRepository, eventBus bus.Bus, staleTTL time.Duration) *WorkerRegistry {
	if repo == nil {
		repo = NewMemoryWorkerRepo()
	}
	if staleTTL <= 0 {
		staleTTL = defaultWorkerStaleTTL
	}
	reg := &WorkerRegistry{
		repo:         repo,
		eventBus:     eventBus,
		staleTTL:     staleTTL,
		cacheTTL:     defaultWorkerCacheTTL,
		originID:     fmt.Sprintf("wr-%d", workerRegistrySeq.Add(1)),
		now:          func() time.Time { return time.Now().UTC() },
		workersCache: make(map[string]WorkerRecord),
		backoffUntil: make(map[string]time.Time),
		busyUntil:    make(map[string]time.Time),
	}
	if eventBus != nil {
		reg.unsub = eventBus.Subscribe(bus.TopicWorkerState, reg.handleWorkerStateEvent)
	}
	return reg
}

// Close detaches the bus.TopicWorkerState subscription cleanly.
func (r *WorkerRegistry) Close() error {
	r.mu.Lock()
	unsub := r.unsub
	r.unsub = nil
	r.mu.Unlock()
	if unsub != nil {
		unsub()
	}
	return nil
}

// SetClock overrides the clock used for heartbeat timestamps, cache TTLs,
// unhealthy backoff windows, and stale cutoffs (for tests).
func (r *WorkerRegistry) SetClock(fn func() time.Time) {
	if fn != nil {
		r.mu.Lock()
		r.now = fn
		r.mu.Unlock()
	}
}

func (r *WorkerRegistry) nowTime() time.Time {
	r.mu.RLock()
	fn := r.now
	r.mu.RUnlock()
	return fn()
}

// Heartbeat records a worker registration/heartbeat, updates the local snapshot
// cache, and broadcasts TopicWorkerState.
func (r *WorkerRegistry) Heartbeat(ctx context.Context, rec WorkerRecord) error {
	if rec.LastHeartbeat.IsZero() {
		rec.LastHeartbeat = r.nowTime()
	}
	normalized, err := normalizeWorkerRecord(rec)
	if err != nil {
		return err
	}
	if err := r.repo.UpsertHeartbeat(ctx, normalized); err != nil {
		return err
	}

	now := r.nowTime()
	r.mu.Lock()
	r.cacheEpoch++
	if existing, ok := r.workersCache[normalized.WorkerID]; ok {
		if existing.Draining {
			normalized.Draining = true
		}
		if existing.AdvertiseURL != "" && existing.AdvertiseURL != normalized.AdvertiseURL {
			delete(r.backoffUntil, normalized.WorkerID)
		}
	}
	if r.cacheValid {
		r.upsertCacheEntryLocked(normalized, now)
	}
	if !normalized.Draining && normalized.FreeSlots > 0 {
		delete(r.busyUntil, normalized.WorkerID)
	}
	r.mu.Unlock()

	capsCopy := cloneWorkerRecord(normalized).Capabilities
	r.publish(ctx, WorkerStateEvent{
		Action:        "heartbeat",
		Origin:        r.originID,
		WorkerID:      normalized.WorkerID,
		AdvertiseURL:  normalized.AdvertiseURL,
		Capabilities:  &capsCopy,
		EncodeSlots:   normalized.EncodeSlots,
		FreeSlots:     normalized.FreeSlots,
		EWMALoad:      normalized.EWMALoad,
		Draining:      normalized.Draining,
		LastHeartbeat: normalized.LastHeartbeat,
	})
	return nil
}

// RegisterFromWire ingests a workerwire.RegisterRequest heartbeat payload.
func (r *WorkerRegistry) RegisterFromWire(ctx context.Context, req workerwire.RegisterRequest) error {
	return r.Heartbeat(ctx, WorkerRecord{
		WorkerID:      req.WorkerID,
		AdvertiseURL:  req.AdvertiseURL,
		Capabilities:  req.Capabilities,
		EncodeSlots:   req.EncodeSlots,
		FreeSlots:     req.FreeSlots,
		EWMALoad:      req.EWMALoad,
		Draining:      req.Draining,
		LastHeartbeat: r.nowTime(),
	})
}

// MarkDraining marks a worker as draining or active and broadcasts TopicWorkerState.
func (r *WorkerRegistry) MarkDraining(ctx context.Context, workerID string, draining bool) error {
	workerID = strings.TrimSpace(workerID)
	if err := r.repo.MarkDraining(ctx, workerID, draining); err != nil {
		return err
	}
	r.mu.Lock()
	r.cacheEpoch++
	if r.cacheValid {
		if rec, ok := r.workersCache[workerID]; ok {
			rec.Draining = draining
			r.workersCache[workerID] = rec
		} else if !draining {
			r.cacheValid = false
		}
	}
	r.mu.Unlock()

	r.publish(ctx, WorkerStateEvent{
		Action:   "draining",
		Origin:   r.originID,
		WorkerID: workerID,
		Draining: draining,
	})
	return nil
}

// Delete removes a worker and broadcasts TopicWorkerState.
func (r *WorkerRegistry) Delete(ctx context.Context, workerID string) error {
	workerID = strings.TrimSpace(workerID)
	if err := r.repo.Delete(ctx, workerID); err != nil {
		return err
	}
	r.mu.Lock()
	r.cacheEpoch++
	delete(r.workersCache, workerID)
	delete(r.backoffUntil, workerID)
	delete(r.busyUntil, workerID)
	r.mu.Unlock()

	r.publish(ctx, WorkerStateEvent{
		Action:   "deleted",
		Origin:   r.originID,
		WorkerID: workerID,
	})
	return nil
}

// MarkWorkerBusy places workerID in a short local cooldown (default 500ms) after
// a transient HTTP 503 slots_busy rejection without marking the worker unhealthy
// for 15s or touching PostgreSQL.
func (r *WorkerRegistry) MarkWorkerBusy(workerID string, cooldown time.Duration) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return
	}
	if cooldown <= 0 {
		cooldown = defaultWorkerBusyTTL
	}
	until := r.nowTime().Add(cooldown)
	r.mu.Lock()
	r.busyUntil[workerID] = until
	r.mu.Unlock()
}

// MarkWorkerDrainingLocal immediately flips the locally cached draining flag
// for workerID upon observing X-Goby-Worker-Reason: draining without waiting
// for the next periodic heartbeat or writing to PostgreSQL.
func (r *WorkerRegistry) MarkWorkerDrainingLocal(workerID string) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return
	}
	r.mu.Lock()
	r.cacheEpoch++
	if rec, ok := r.workersCache[workerID]; ok {
		rec.Draining = true
		rec.FreeSlots = 0
		r.workersCache[workerID] = rec
	}
	delete(r.busyUntil, workerID)
	r.mu.Unlock()
}

// ObserveWorkerFreeSlots updates the locally cached FreeSlots hint for workerID
// from a worker's live X-Goby-Worker-Free-Slots response header with zero DB writes.
func (r *WorkerRegistry) ObserveWorkerFreeSlots(workerID string, freeSlots int) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return
	}
	if freeSlots < 0 {
		freeSlots = 0
	}
	r.mu.Lock()
	if rec, ok := r.workersCache[workerID]; ok {
		if rec.EncodeSlots > 0 && freeSlots > rec.EncodeSlots {
			freeSlots = rec.EncodeSlots
		}
		rec.FreeSlots = freeSlots
		r.workersCache[workerID] = rec
	}
	if freeSlots > 0 {
		delete(r.busyUntil, workerID)
	}
	r.mu.Unlock()
}

// ReleaseWorkerSlotHint increments the locally cached FreeSlots hint for
// workerID by 1 (clamped to EncodeSlots) when a 200 OK stream completes so
// single-slot or busy workers do not appear stale at FreeSlots==0 between
// periodic heartbeats.
func (r *WorkerRegistry) ReleaseWorkerSlotHint(workerID string) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return
	}
	r.mu.Lock()
	if rec, ok := r.workersCache[workerID]; ok && !rec.Draining {
		if rec.EncodeSlots <= 0 || rec.FreeSlots < rec.EncodeSlots {
			rec.FreeSlots++
			r.workersCache[workerID] = rec
		}
		if rec.FreeSlots > 0 {
			delete(r.busyUntil, workerID)
		}
	}
	r.mu.Unlock()
}

// MarkWorkerUnhealthy places workerID in a temporary per-node failure backoff
// window so dead/unreachable workers are bypassed immediately without waiting
// for StaleTTL expiry.
func (r *WorkerRegistry) MarkWorkerUnhealthy(workerID string, backoff time.Duration) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return
	}
	if backoff <= 0 {
		backoff = defaultWorkerUnhealthyTTL
	}
	until := r.nowTime().Add(backoff)
	r.mu.Lock()
	r.backoffUntil[workerID] = until
	r.mu.Unlock()
}

// ListActive returns all non-draining workers whose heartbeat is within StaleTTL,
// served from the event-driven local snapshot cache when fresh.
func (r *WorkerRegistry) ListActive(ctx context.Context) ([]WorkerRecord, error) {
	now := r.nowTime()
	cutoff := now.Add(-r.staleTTL)

	r.mu.RLock()
	if r.cacheValid && !now.Before(r.cacheLoadedAt) && now.Sub(r.cacheLoadedAt) < r.cacheTTL {
		out := r.activeFromCacheLocked(cutoff)
		r.mu.RUnlock()
		return out, nil
	}
	epochBefore := r.cacheEpoch
	r.mu.RUnlock()

	workers, err := r.repo.ListActive(ctx, cutoff)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if r.cacheEpoch == epochBefore {
		r.replaceCacheLocked(workers, now)
		out := r.activeFromCacheLocked(cutoff)
		r.mu.Unlock()
		return out, nil
	}
	r.mu.Unlock()

	out := make([]WorkerRecord, 0, len(workers))
	for _, w := range workers {
		if w.Draining || w.LastHeartbeat.Before(cutoff) {
			continue
		}
		out = append(out, cloneWorkerRecord(w))
	}
	sortWorkerRecords(out)
	return out, nil
}

// SelectCandidates returns all eligible healthy, non-draining, non-backed-off,
// non-busy-cooled remote workers matching req, ranked by capability match score,
// highest free-slot headroom, and lowest EWMA load. When req.ReuseKey is set,
// equal-tier ties are broken deterministically via rendezvous (HRW) hashing so
// independent server nodes steer cold requests for the same asset, revision,
// transcode spec, and segment window toward the same available producer while
// preserving capacity ranking, spillover, and failover. When req.ReuseKey is
// empty, equal-tier ties use atomic round-robin rotation.
func (r *WorkerRegistry) SelectCandidates(ctx context.Context, req CapabilityRequirement) ([]WorkerRecord, error) {
	workers, err := r.ListActive(ctx)
	if err != nil {
		return nil, err
	}

	now := r.nowTime()
	reuseKey := strings.TrimSpace(req.ReuseKey)
	type scored struct {
		rec   WorkerRecord
		score int
		hrw   uint64
	}
	candidates := make([]scored, 0, len(workers))
	sawBusyMatch := false
	for _, w := range workers {
		if w.Draining || (w.EncodeSlots <= 0 && w.FreeSlots <= 0) {
			continue
		}
		if r.isBackedOff(w.WorkerID, now) {
			continue
		}
		ok, score := evaluateWorkerMatch(w.Capabilities, req)
		if !ok {
			continue
		}
		if r.isBusy(w.WorkerID, now) {
			sawBusyMatch = true
			continue
		}
		var hrw uint64
		if reuseKey != "" {
			hrw = rendezvousScore(reuseKey, w.WorkerID)
		}
		candidates = append(candidates, scored{rec: w, score: score, hrw: hrw})
	}
	if len(candidates) == 0 {
		if sawBusyMatch {
			return nil, ErrPoolBusy
		}
		return nil, ErrNoMatchingWorker
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		if candidates[i].rec.FreeSlots != candidates[j].rec.FreeSlots {
			return candidates[i].rec.FreeSlots > candidates[j].rec.FreeSlots
		}
		if reuseKey != "" {
			// Quantize EWMA load into coarse 0.25 bands when ReuseKey is active
			// so minor floating-point heartbeat jitter between equally free
			// workers does not break cross-node producer convergence, while
			// genuinely hot workers still yield to cool peers.
			if bi, bj := ewmaLoadBucket(candidates[i].rec.EWMALoad), ewmaLoadBucket(candidates[j].rec.EWMALoad); bi != bj {
				return bi < bj
			}
			if candidates[i].hrw != candidates[j].hrw {
				return candidates[i].hrw > candidates[j].hrw
			}
		}
		if candidates[i].rec.EWMALoad != candidates[j].rec.EWMALoad {
			return candidates[i].rec.EWMALoad < candidates[j].rec.EWMALoad
		}
		return candidates[i].rec.WorkerID < candidates[j].rec.WorkerID
	})

	// Promote PreferredWorkerID to index 0 when it is in the top capability tier.
	// Any unhealthy, draining, or busy-cooled worker was already filtered out above,
	// and a same-session seek on a warm worker preempts its own slot server-side.
	preferredID := strings.TrimSpace(req.PreferredWorkerID)
	promotedPreferred := false
	if preferredID != "" && len(candidates) > 1 {
		topScore := candidates[0].score
		for i := range candidates {
			if candidates[i].rec.WorkerID != preferredID {
				continue
			}
			if candidates[i].score == topScore {
				if i > 0 {
					chosen := candidates[i]
					copy(candidates[1:i+1], candidates[0:i])
					candidates[0] = chosen
				}
				promotedPreferred = true
			}
			break
		}
	}

	// Apply light atomic round-robin tie-breaking rotation only when no
	// deterministic cross-node ReuseKey was provided, so callers without a
	// content-addressed key still spread across equal-tier workers while
	// content-addressed cold requests converge across server nodes.
	if reuseKey == "" {
		startIdx := 0
		if promotedPreferred {
			startIdx = 1
		}
		for start := startIdx; start < len(candidates); {
			end := start + 1
			for end < len(candidates) &&
				candidates[end].score == candidates[start].score &&
				candidates[end].rec.FreeSlots == candidates[start].rec.FreeSlots &&
				candidates[end].rec.EWMALoad == candidates[start].rec.EWMALoad {
				end++
			}
			groupLen := end - start
			if groupLen > 1 && candidates[start].rec.FreeSlots > 0 {
				offset := int((r.rrSeq.Add(1) - 1) % uint64(groupLen))
				if offset > 0 {
					rotated := make([]scored, groupLen)
					copy(rotated, candidates[start+offset:end])
					copy(rotated[groupLen-offset:], candidates[start:start+offset])
					copy(candidates[start:end], rotated)
				}
			}
			start = end
		}
	}

	out := make([]WorkerRecord, len(candidates))
	for i := range candidates {
		out[i] = candidates[i].rec
	}
	return out, nil
}

func ewmaLoadBucket(load float32) int {
	if load <= 0 {
		return 0
	}
	return int(load * 4)
}

func rendezvousScore(reuseKey, workerID string) uint64 {
	var stackBuf [256]byte
	need := len(reuseKey) + 1 + len(workerID)
	var buf []byte
	if need <= len(stackBuf) {
		buf = stackBuf[:need]
	} else {
		buf = make([]byte, need)
	}
	n := copy(buf, reuseKey)
	buf[n] = 0
	copy(buf[n+1:], workerID)
	sum := sha256.Sum256(buf)
	return binary.BigEndian.Uint64(sum[:8])
}

// SelectWorker chooses the best healthy, non-draining remote worker matching
// req with available encode slots, preferring full hardware capability match,
// highest free-slot headroom, and lowest EWMA load.
func (r *WorkerRegistry) SelectWorker(ctx context.Context, req CapabilityRequirement) (WorkerRecord, error) {
	candidates, err := r.SelectCandidates(ctx, req)
	if err != nil {
		return WorkerRecord{}, err
	}
	return candidates[0], nil
}

// ClusterVideoCodecs returns the canonical union of verified video encode codecs
// across all currently active, non-draining workers.
func (r *WorkerRegistry) ClusterVideoCodecs(ctx context.Context) []string {
	workers, err := r.ListActive(ctx)
	if err != nil || len(workers) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, 4)
	for _, w := range workers {
		if w.Draining {
			continue
		}
		for _, enc := range w.Capabilities.Encode {
			if c := canonicalVideoCodec(enc.Codec); c != "" {
				seen[c] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for _, preferred := range []string{"h264", "hevc", "av1"} {
		if _, ok := seen[preferred]; ok {
			out = append(out, preferred)
			delete(seen, preferred)
		}
	}
	if len(seen) > 0 {
		rest := make([]string, 0, len(seen))
		for c := range seen {
			rest = append(rest, c)
		}
		sort.Strings(rest)
		out = append(out, rest...)
	}
	return out
}

func (r *WorkerRegistry) handleWorkerStateEvent(_ context.Context, ev bus.Event) {
	if len(ev.Payload) == 0 {
		return
	}
	var we WorkerStateEvent
	if err := json.Unmarshal(ev.Payload, &we); err != nil {
		return
	}
	workerID := strings.TrimSpace(we.WorkerID)
	if workerID == "" {
		return
	}
	if we.Origin != "" && we.Origin == r.originID {
		return
	}

	now := r.nowTime()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cacheEpoch++
	if !r.cacheValid {
		return
	}

	switch we.Action {
	case "heartbeat":
		hbTime := we.LastHeartbeat
		if hbTime.IsZero() {
			hbTime = now
		}
		if rec, ok := r.workersCache[workerID]; ok {
			if url := strings.TrimSpace(we.AdvertiseURL); url != "" {
				if rec.AdvertiseURL != "" && rec.AdvertiseURL != url {
					delete(r.backoffUntil, workerID)
				}
				rec.AdvertiseURL = url
			}
			if we.Capabilities != nil {
				rec.Capabilities = cloneHardwareMatrix(*we.Capabilities)
			}
			rec.EncodeSlots = max(0, we.EncodeSlots)
			rec.FreeSlots = max(0, we.FreeSlots)
			rec.EWMALoad = max(float32(0), we.EWMALoad)
			rec.Draining = rec.Draining || we.Draining
			rec.LastHeartbeat = hbTime.UTC()
			r.workersCache[workerID] = rec
			if !rec.Draining && rec.FreeSlots > 0 {
				delete(r.busyUntil, workerID)
			}
		} else if we.Capabilities != nil && strings.TrimSpace(we.AdvertiseURL) != "" {
			rec := WorkerRecord{
				WorkerID:      workerID,
				AdvertiseURL:  strings.TrimSpace(we.AdvertiseURL),
				Capabilities:  cloneHardwareMatrix(*we.Capabilities),
				EncodeSlots:   max(0, we.EncodeSlots),
				FreeSlots:     max(0, we.FreeSlots),
				EWMALoad:      max(float32(0), we.EWMALoad),
				Draining:      we.Draining,
				LastHeartbeat: hbTime.UTC(),
			}
			r.upsertCacheEntryLocked(rec, now)
			if !rec.Draining && rec.FreeSlots > 0 {
				delete(r.busyUntil, workerID)
			}
		} else {
			r.cacheValid = false
		}
	case "draining":
		if rec, ok := r.workersCache[workerID]; ok {
			rec.Draining = we.Draining
			r.workersCache[workerID] = rec
		} else if !we.Draining {
			r.cacheValid = false
		}
		if we.Draining {
			delete(r.busyUntil, workerID)
		}
	case "deleted":
		delete(r.workersCache, workerID)
		delete(r.backoffUntil, workerID)
		delete(r.busyUntil, workerID)
	default:
		r.cacheValid = false
	}
}

func (r *WorkerRegistry) isBackedOff(workerID string, now time.Time) bool {
	r.mu.RLock()
	until, ok := r.backoffUntil[workerID]
	r.mu.RUnlock()
	if !ok {
		return false
	}
	if now.Before(until) {
		return true
	}
	r.mu.Lock()
	if cur, exists := r.backoffUntil[workerID]; exists && !now.Before(cur) {
		delete(r.backoffUntil, workerID)
	}
	r.mu.Unlock()
	return false
}

func (r *WorkerRegistry) isBusy(workerID string, now time.Time) bool {
	r.mu.RLock()
	until, ok := r.busyUntil[workerID]
	r.mu.RUnlock()
	if !ok {
		return false
	}
	if now.Before(until) {
		return true
	}
	r.mu.Lock()
	if cur, exists := r.busyUntil[workerID]; exists && !now.Before(cur) {
		delete(r.busyUntil, workerID)
	}
	r.mu.Unlock()
	return false
}

func (r *WorkerRegistry) replaceCacheLocked(workers []WorkerRecord, now time.Time) {
	clear(r.workersCache)
	limit := min(len(workers), maxWorkerCacheEntries)
	for i := 0; i < limit; i++ {
		w := cloneWorkerRecord(workers[i])
		r.workersCache[w.WorkerID] = w
	}
	r.cacheValid = true
	r.cacheLoadedAt = now
}

func (r *WorkerRegistry) upsertCacheEntryLocked(rec WorkerRecord, now time.Time) {
	if _, exists := r.workersCache[rec.WorkerID]; !exists && len(r.workersCache) >= maxWorkerCacheEntries {
		cutoff := now.Add(-r.staleTTL)
		for id, existing := range r.workersCache {
			if existing.Draining || existing.LastHeartbeat.Before(cutoff) {
				delete(r.workersCache, id)
			}
		}
		if len(r.workersCache) >= maxWorkerCacheEntries {
			r.cacheValid = false
			return
		}
	}
	r.workersCache[rec.WorkerID] = cloneWorkerRecord(rec)
}

func (r *WorkerRegistry) activeFromCacheLocked(cutoff time.Time) []WorkerRecord {
	out := make([]WorkerRecord, 0, len(r.workersCache))
	for _, rec := range r.workersCache {
		if rec.Draining || rec.LastHeartbeat.Before(cutoff) {
			continue
		}
		out = append(out, cloneWorkerRecord(rec))
	}
	sortWorkerRecords(out)
	return out
}

func sortWorkerRecords(out []WorkerRecord) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].FreeSlots != out[j].FreeSlots {
			return out[i].FreeSlots > out[j].FreeSlots
		}
		if out[i].EWMALoad != out[j].EWMALoad {
			return out[i].EWMALoad < out[j].EWMALoad
		}
		return out[i].WorkerID < out[j].WorkerID
	})
}

func canonicalVideoCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "":
		return ""
	case "h264", "avc", "avc1":
		return "h264"
	case "hevc", "h265", "hev1", "hvc1":
		return "hevc"
	case "av1", "av01":
		return "av1"
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}

func cloneHardwareMatrix(m ffmpeg.HardwareMatrix) ffmpeg.HardwareMatrix {
	return cloneWorkerRecord(WorkerRecord{Capabilities: m}).Capabilities
}

func (r *WorkerRegistry) publish(ctx context.Context, ev WorkerStateEvent) {
	if r.eventBus == nil {
		return
	}
	_ = r.eventBus.Publish(ctx, bus.TopicWorkerState, ev)
}

func evaluateWorkerMatch(m ffmpeg.HardwareMatrix, req CapabilityRequirement) (bool, int) {
	backend := strings.ToLower(strings.TrimSpace(m.Backend))
	isHW := backend != "" && backend != ffmpeg.BackendSoftware

	srcDepth := req.SourceBitDepth
	if srcDepth <= 0 {
		srcDepth = 8
	}
	dstDepth := req.TargetBitDepth
	if dstDepth <= 0 {
		dstDepth = 8
	}
	hdr := normalizeHDRLabel(req.SourceHDR)

	// Hard filter requirements.
	if req.RequireVAAPIDeinterlace && !m.Filters.DeinterlaceVAAPI {
		return false, 0
	}
	if req.RequireVulkanTonemap && !m.Filters.VulkanLibplacebo {
		return false, 0
	}
	if req.RequireVulkanYadif && !m.Filters.VulkanYadif {
		return false, 0
	}

	// Target video encode capability.
	if req.TargetCodec != "" {
		if req.RequireHardware {
			if !isHW || !m.SupportsEncode(req.TargetCodec, dstDepth) {
				return false, 0
			}
		} else if isHW && len(m.Encode) > 0 && !m.SupportsEncode(req.TargetCodec, dstDepth) {
			return false, 0
		}
	} else if req.RequireHardware && !isHW {
		return false, 0
	}

	// Source video decode capability (Dolby Vision intentionally decodes in SW to preserve RPU).
	if req.RequireHardware && req.SourceCodec != "" && hdr != ffmpeg.HDRDolbyVision {
		if !m.SupportsDecode(req.SourceCodec, srcDepth, req.SourceChroma) {
			return false, 0
		}
	}
	if req.RequireHardware && hdr != ffmpeg.HDRNone && !req.PreserveHDR && !m.Filters.VulkanLibplacebo {
		return false, 0
	}
	// Score how completely the worker accelerates the requested pipeline via kernel/ffmpeg's
	// proven SelectBackend matrix.
	var sel ffmpeg.BackendSelection
	haveSel := false
	if req.SourceCodec != "" || req.TargetCodec != "" || hdr != ffmpeg.HDRNone || req.SourceInterlaced {
		sel = m.SelectBackend(ffmpeg.BackendRequest{
			SourceCodec:      req.SourceCodec,
			SourceBitDepth:   srcDepth,
			SourceChroma:     req.SourceChroma,
			SourceHDR:        hdr,
			SourceInterlaced: req.SourceInterlaced,
			PreserveHDR:      req.PreserveHDR,
			TargetCodec:      req.TargetCodec,
			TargetBitDepth:   dstDepth,
			BurnSubtitle:     req.BurnSubtitle,
		})
		haveSel = true
	}

	if req.RequireHardware && req.SourceInterlaced {
		hasHWDeinterlace := m.Filters.DeinterlaceVAAPI ||
			m.Filters.VulkanYadif ||
			(haveSel && sel.Filter != ffmpeg.BackendSoftware) ||
			((backend == ffmpeg.BackendCUDA || backend == ffmpeg.BackendNVENC) && m.Filters.ScaleCUDA) ||
			(backend == ffmpeg.BackendQSV && m.Filters.ScaleQSV)
		if !hasHWDeinterlace {
			return false, 0
		}
	}

	score := 0
	if haveSel {
		if sel.Encode != ffmpeg.BackendSoftware {
			score += 4
		}
		if sel.Filter != ffmpeg.BackendSoftware {
			score += 2
		}
		if sel.Decode != ffmpeg.BackendSoftware {
			score += 2
		}
		if sel.ZeroCopyVAAPI {
			score += 1
		}
	}
	return true, score
}

func normalizeHDRLabel(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "sdr", "none":
		return ffmpeg.HDRNone
	case "hdr10", "hdr10+", "hdr", "pq", "smpte2084":
		return ffmpeg.HDR10
	case "hlg", "arib-std-b67":
		return ffmpeg.HDRHLG
	case "dolbyvision", "dv", "dovi":
		return ffmpeg.HDRDolbyVision
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

func normalizeWorkerRecord(rec WorkerRecord) (WorkerRecord, error) {
	rec.WorkerID = strings.TrimSpace(rec.WorkerID)
	rec.AdvertiseURL = strings.TrimSpace(rec.AdvertiseURL)
	if rec.WorkerID == "" {
		return WorkerRecord{}, errors.New("compute: worker_id is required")
	}
	if rec.AdvertiseURL == "" {
		return WorkerRecord{}, errors.New("compute: advertise_url is required")
	}
	if rec.EncodeSlots < 0 {
		rec.EncodeSlots = 0
	}
	if rec.FreeSlots < 0 {
		rec.FreeSlots = 0
	}
	if rec.EWMALoad < 0 {
		rec.EWMALoad = 0
	}
	if rec.LastHeartbeat.IsZero() {
		rec.LastHeartbeat = time.Now().UTC()
	} else {
		rec.LastHeartbeat = rec.LastHeartbeat.UTC()
	}
	return rec, nil
}

func cloneWorkerRecord(rec WorkerRecord) WorkerRecord {
	cp := rec
	if len(rec.Capabilities.Decode) > 0 {
		cp.Capabilities.Decode = make([]ffmpeg.CodecCap, len(rec.Capabilities.Decode))
		for i, c := range rec.Capabilities.Decode {
			cp.Capabilities.Decode[i] = ffmpeg.CodecCap{
				Codec:       c.Codec,
				Profiles:    append([]string(nil), c.Profiles...),
				MaxBitDepth: c.MaxBitDepth,
				Chroma:      append([]string(nil), c.Chroma...),
			}
		}
	}
	if len(rec.Capabilities.Encode) > 0 {
		cp.Capabilities.Encode = make([]ffmpeg.CodecCap, len(rec.Capabilities.Encode))
		for i, c := range rec.Capabilities.Encode {
			cp.Capabilities.Encode[i] = ffmpeg.CodecCap{
				Codec:       c.Codec,
				Profiles:    append([]string(nil), c.Profiles...),
				MaxBitDepth: c.MaxBitDepth,
				Chroma:      append([]string(nil), c.Chroma...),
			}
		}
	}
	return cp
}
