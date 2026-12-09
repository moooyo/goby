package compute

import (
	"context"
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
// heartbeat, drain state transitions, slot lease changes, and worker deletion.
type WorkerStateEvent struct {
	Action        string                 `json:"action"` // "heartbeat" | "draining" | "deleted" | "slot_reserved" | "slot_released"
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

// WorkerRepository persists and queries stateless compute worker heartbeats
// and atomic distributed encode slot leases.
type WorkerRepository interface {
	UpsertHeartbeat(ctx context.Context, rec WorkerRecord) error
	MarkDraining(ctx context.Context, workerID string, draining bool) error
	Delete(ctx context.Context, workerID string) error
	ListActive(ctx context.Context, staleCutoff time.Time) ([]WorkerRecord, error)
	ReserveWorkerSlot(ctx context.Context, workerID string) (bool, error)
	ReleaseWorkerSlot(ctx context.Context, workerID string) error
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

// UpsertHeartbeat inserts or updates a worker heartbeat record.
func (r *MemoryWorkerRepo) UpsertHeartbeat(_ context.Context, rec WorkerRecord) error {
	rec, err := normalizeWorkerRecord(rec)
	if err != nil {
		return err
	}
	r.mu.Lock()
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

// ReserveWorkerSlot atomically decrements free_slots by 1 if the worker is active
// and has available capacity.
func (r *MemoryWorkerRepo) ReserveWorkerSlot(_ context.Context, workerID string) (bool, error) {
	workerID = strings.TrimSpace(workerID)
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.workers[workerID]
	if !ok || rec.Draining || rec.FreeSlots <= 0 {
		return false, nil
	}
	rec.FreeSlots--
	r.workers[workerID] = rec
	return true, nil
}

// ReleaseWorkerSlot atomically increments free_slots up to encode_slots.
func (r *MemoryWorkerRepo) ReleaseWorkerSlot(_ context.Context, workerID string) error {
	workerID = strings.TrimSpace(workerID)
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.workers[workerID]
	if !ok {
		return nil
	}
	if rec.FreeSlots < rec.EncodeSlots {
		rec.FreeSlots++
		r.workers[workerID] = rec
	}
	return nil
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
			draining          = EXCLUDED.draining,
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

// ReserveWorkerSlot atomically decrements free_slots by 1 in compute_workers if
// the worker is not draining and has available capacity.
func (r *PGWorkerRepo) ReserveWorkerSlot(ctx context.Context, workerID string) (bool, error) {
	workerID = strings.TrimSpace(workerID)
	tag, err := r.pool.Exec(ctx, `
		UPDATE compute_workers
		SET free_slots = free_slots - 1
		WHERE worker_id = $1
		  AND NOT draining
		  AND free_slots > 0`,
		workerID,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseWorkerSlot atomically increments free_slots up to encode_slots in compute_workers.
func (r *PGWorkerRepo) ReleaseWorkerSlot(ctx context.Context, workerID string) error {
	workerID = strings.TrimSpace(workerID)
	_, err := r.pool.Exec(ctx, `
		UPDATE compute_workers
		SET free_slots = LEAST(encode_slots, free_slots + 1)
		WHERE worker_id = $1`,
		workerID,
	)
	return err
}

// WorkerRegistry manages remote worker heartbeats, maintains an event-driven
// bounded in-memory worker snapshot cache synced over bus.TopicWorkerState,
// coordinates atomic distributed slot leases, and selects ranked healthy workers
// for transcode capability requirements.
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
	if r.cacheValid {
		r.upsertCacheEntryLocked(normalized, now)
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
	r.mu.Unlock()

	r.publish(ctx, WorkerStateEvent{
		Action:   "deleted",
		Origin:   r.originID,
		WorkerID: workerID,
	})
	return nil
}

// ReserveSlot atomically claims one encode slot on workerID in the repository,
// updates the local snapshot cache, and broadcasts a slot_reserved delta.
func (r *WorkerRegistry) ReserveSlot(ctx context.Context, workerID string) (bool, error) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return false, nil
	}
	ok, err := r.repo.ReserveWorkerSlot(ctx, workerID)
	if err != nil {
		return false, err
	}
	if !ok {
		// Sync local cache so an exhausted worker is not repeatedly selected before
		// the next heartbeat or cache TTL expiry.
		r.mu.Lock()
		r.cacheEpoch++
		if rec, exists := r.workersCache[workerID]; exists && rec.FreeSlots > 0 {
			rec.FreeSlots = 0
			r.workersCache[workerID] = rec
		}
		r.mu.Unlock()
		return false, nil
	}

	var freeSlots int
	r.mu.Lock()
	r.cacheEpoch++
	if rec, exists := r.workersCache[workerID]; exists {
		if rec.FreeSlots > 0 {
			rec.FreeSlots--
		}
		freeSlots = rec.FreeSlots
		r.workersCache[workerID] = rec
	}
	r.mu.Unlock()

	r.publish(ctx, WorkerStateEvent{
		Action:    "slot_reserved",
		Origin:    r.originID,
		WorkerID:  workerID,
		FreeSlots: freeSlots,
	})
	return true, nil
}

// ReleaseSlot atomically releases one encode slot on workerID in the repository,
// updates the local snapshot cache, and broadcasts a slot_released delta.
func (r *WorkerRegistry) ReleaseSlot(ctx context.Context, workerID string) error {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return nil
	}
	if err := r.repo.ReleaseWorkerSlot(ctx, workerID); err != nil {
		return err
	}

	var freeSlots int
	r.mu.Lock()
	r.cacheEpoch++
	if rec, exists := r.workersCache[workerID]; exists {
		if rec.FreeSlots < rec.EncodeSlots {
			rec.FreeSlots++
		}
		freeSlots = rec.FreeSlots
		r.workersCache[workerID] = rec
	}
	r.mu.Unlock()

	r.publish(ctx, WorkerStateEvent{
		Action:    "slot_released",
		Origin:    r.originID,
		WorkerID:  workerID,
		FreeSlots: freeSlots,
	})
	return nil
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

// SelectCandidates returns all eligible healthy, non-draining, non-backed-off
// remote workers matching req with available encode slots, ranked by capability
// match score, highest free-slot headroom, and lowest EWMA load.
func (r *WorkerRegistry) SelectCandidates(ctx context.Context, req CapabilityRequirement) ([]WorkerRecord, error) {
	workers, err := r.ListActive(ctx)
	if err != nil {
		return nil, err
	}

	now := r.nowTime()
	type scored struct {
		rec   WorkerRecord
		score int
	}
	candidates := make([]scored, 0, len(workers))
	for _, w := range workers {
		if w.Draining || w.FreeSlots <= 0 {
			continue
		}
		if r.isBackedOff(w.WorkerID, now) {
			continue
		}
		ok, score := evaluateWorkerMatch(w.Capabilities, req)
		if !ok {
			continue
		}
		candidates = append(candidates, scored{rec: w, score: score})
	}
	if len(candidates) == 0 {
		return nil, ErrNoMatchingWorker
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		if candidates[i].rec.FreeSlots != candidates[j].rec.FreeSlots {
			return candidates[i].rec.FreeSlots > candidates[j].rec.FreeSlots
		}
		if candidates[i].rec.EWMALoad != candidates[j].rec.EWMALoad {
			return candidates[i].rec.EWMALoad < candidates[j].rec.EWMALoad
		}
		return candidates[i].rec.WorkerID < candidates[j].rec.WorkerID
	})

	out := make([]WorkerRecord, len(candidates))
	for i := range candidates {
		out[i] = candidates[i].rec
	}
	return out, nil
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
				rec.AdvertiseURL = url
			}
			if we.Capabilities != nil {
				rec.Capabilities = cloneHardwareMatrix(*we.Capabilities)
			}
			rec.EncodeSlots = max(0, we.EncodeSlots)
			rec.FreeSlots = max(0, we.FreeSlots)
			rec.EWMALoad = max(float32(0), we.EWMALoad)
			rec.Draining = we.Draining
			rec.LastHeartbeat = hbTime.UTC()
			r.workersCache[workerID] = rec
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
	case "deleted":
		delete(r.workersCache, workerID)
		delete(r.backoffUntil, workerID)
	case "slot_reserved":
		if rec, ok := r.workersCache[workerID]; ok {
			if rec.FreeSlots > 0 {
				rec.FreeSlots--
				r.workersCache[workerID] = rec
			}
		}
	case "slot_released":
		if rec, ok := r.workersCache[workerID]; ok {
			if rec.FreeSlots < rec.EncodeSlots {
				rec.FreeSlots++
				r.workersCache[workerID] = rec
			}
		}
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
	if req.RequireHardware && req.SourceInterlaced && !m.Filters.DeinterlaceVAAPI && !m.Filters.VulkanYadif {
		return false, 0
	}

	// Score how completely the worker accelerates the requested pipeline via kernel/ffmpeg's
	// proven SelectBackend matrix.
	score := 0
	if req.SourceCodec != "" || req.TargetCodec != "" || hdr != ffmpeg.HDRNone || req.SourceInterlaced {
		sel := m.SelectBackend(ffmpeg.BackendRequest{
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
