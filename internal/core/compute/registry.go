package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/bus"
)

const (
	defaultWorkerStaleTTL = 45 * time.Second
)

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
	Action       string  `json:"action"` // "heartbeat" | "draining" | "deleted"
	WorkerID     string  `json:"worker_id"`
	AdvertiseURL string  `json:"advertise_url,omitempty"`
	EncodeSlots  int     `json:"encode_slots,omitempty"`
	FreeSlots    int     `json:"free_slots,omitempty"`
	EWMALoad     float32 `json:"ewma_load,omitempty"`
	Draining     bool    `json:"draining"`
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

// WorkerRepository persists and queries stateless compute worker heartbeats.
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

// WorkerRegistry manages remote worker heartbeats, broadcasts cluster state
// changes over bus.TopicWorkerState, and selects the best healthy worker for a
// transcode capability requirement.
type WorkerRegistry struct {
	repo     WorkerRepository
	eventBus bus.Bus
	staleTTL time.Duration
	now      func() time.Time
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
	return &WorkerRegistry{
		repo:     repo,
		eventBus: eventBus,
		staleTTL: staleTTL,
		now:      func() time.Time { return time.Now().UTC() },
	}
}

// SetClock overrides the clock used for heartbeat timestamps and stale cutoffs (for tests).
func (r *WorkerRegistry) SetClock(fn func() time.Time) {
	if fn != nil {
		r.now = fn
	}
}

// Heartbeat records a worker registration/heartbeat and broadcasts TopicWorkerState.
func (r *WorkerRegistry) Heartbeat(ctx context.Context, rec WorkerRecord) error {
	if rec.LastHeartbeat.IsZero() {
		rec.LastHeartbeat = r.now()
	}
	if err := r.repo.UpsertHeartbeat(ctx, rec); err != nil {
		return err
	}
	r.publish(ctx, WorkerStateEvent{
		Action:       "heartbeat",
		WorkerID:     strings.TrimSpace(rec.WorkerID),
		AdvertiseURL: strings.TrimSpace(rec.AdvertiseURL),
		EncodeSlots:  rec.EncodeSlots,
		FreeSlots:    rec.FreeSlots,
		EWMALoad:     rec.EWMALoad,
		Draining:     rec.Draining,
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
		LastHeartbeat: r.now(),
	})
}

// MarkDraining marks a worker as draining or active and broadcasts TopicWorkerState.
func (r *WorkerRegistry) MarkDraining(ctx context.Context, workerID string, draining bool) error {
	if err := r.repo.MarkDraining(ctx, workerID, draining); err != nil {
		return err
	}
	r.publish(ctx, WorkerStateEvent{
		Action:   "draining",
		WorkerID: strings.TrimSpace(workerID),
		Draining: draining,
	})
	return nil
}

// Delete removes a worker and broadcasts TopicWorkerState.
func (r *WorkerRegistry) Delete(ctx context.Context, workerID string) error {
	if err := r.repo.Delete(ctx, workerID); err != nil {
		return err
	}
	r.publish(ctx, WorkerStateEvent{
		Action:   "deleted",
		WorkerID: strings.TrimSpace(workerID),
	})
	return nil
}

// ListActive returns all non-draining workers whose heartbeat is within StaleTTL.
func (r *WorkerRegistry) ListActive(ctx context.Context) ([]WorkerRecord, error) {
	cutoff := r.now().Add(-r.staleTTL)
	return r.repo.ListActive(ctx, cutoff)
}

// SelectWorker chooses the best healthy, non-draining remote worker matching
// req with available encode slots, preferring full hardware capability match,
// highest free-slot headroom, and lowest EWMA load.
func (r *WorkerRegistry) SelectWorker(ctx context.Context, req CapabilityRequirement) (WorkerRecord, error) {
	workers, err := r.ListActive(ctx)
	if err != nil {
		return WorkerRecord{}, err
	}

	type scored struct {
		rec   WorkerRecord
		score int
	}
	candidates := make([]scored, 0, len(workers))
	for _, w := range workers {
		if w.Draining || w.FreeSlots <= 0 {
			continue
		}
		ok, score := evaluateWorkerMatch(w.Capabilities, req)
		if !ok {
			continue
		}
		candidates = append(candidates, scored{rec: w, score: score})
	}
	if len(candidates) == 0 {
		return WorkerRecord{}, ErrNoMatchingWorker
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
	return candidates[0].rec, nil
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
