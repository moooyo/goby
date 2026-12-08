package workerproto

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

const (
	// DefaultHeartbeatTTL is the default duration after which a worker without
	// a fresh heartbeat is treated as expired and excluded from scheduling.
	DefaultHeartbeatTTL = 30 * time.Second
)

var (
	// ErrNoEligibleWorker is returned when no healthy, non-expired worker
	// satisfies the dispatch requirements and has available slot capacity.
	ErrNoEligibleWorker = errors.New("workerproto: no eligible worker available")
	// ErrWorkerNotFound is returned when referencing an unregistered worker ID.
	ErrWorkerNotFound = errors.New("workerproto: worker not found")
	// ErrWorkerUnavailable is returned when reserving a slot on an unhealthy or
	// expired worker.
	ErrWorkerUnavailable = errors.New("workerproto: worker is unhealthy or expired")
	// ErrWorkerAtCapacity is returned when reserving a slot on a worker with no
	// remaining capacity for the requested job kind.
	ErrWorkerAtCapacity = errors.New("workerproto: worker at capacity")
)

// RegistryOptions configures a worker Registry.
type RegistryOptions struct {
	// HeartbeatTTL controls how long a worker remains eligible after its most
	// recent registration or heartbeat. Defaults to DefaultHeartbeatTTL (30s).
	HeartbeatTTL time.Duration
	// Now overrides the clock used for heartbeat expiry and timestamps.
	// Defaults to time.Now().UTC().
	Now func() time.Time
}

// DispatchRequirements specifies the job class and optional hardware
// capabilities required to schedule a lease.
type DispatchRequirements struct {
	Kind            JobKind
	RequiredBackend string
	RequiredEncoder string
}

// Validate checks that r specifies a known JobKind and valid optional constraints.
func (r DispatchRequirements) Validate() error {
	if !r.Kind.Valid() {
		return fmt.Errorf("%w: %q", ErrUnknownJobKind, r.Kind)
	}
	if r.RequiredBackend != "" && !ValidBackend(r.RequiredBackend) {
		return fmt.Errorf("%w: %q", ErrUnknownBackend, r.RequiredBackend)
	}
	if r.RequiredEncoder != "" {
		if err := validateCodecName("required_encoder", r.RequiredEncoder); err != nil {
			return err
		}
	}
	return nil
}

// WorkerSnapshot is an immutable point-in-time view of a registered worker.
type WorkerSnapshot struct {
	WorkerID         string               `json:"worker_id"`
	BaseURL          string               `json:"base_url"`
	Capabilities     HardwareCapabilities `json:"capabilities"`
	ActiveEncode     int                  `json:"active_encode"`
	ActiveAnalysis   int                  `json:"active_analysis"`
	ReservedEncode   int                  `json:"reserved_encode"`
	ReservedAnalysis int                  `json:"reserved_analysis"`
	LoadAverage      float64              `json:"load_average"`
	Healthy          bool                 `json:"healthy"`
	RegisteredAt     time.Time            `json:"registered_at"`
	LastHeartbeatAt  time.Time            `json:"last_heartbeat_at"`
}

// EffectiveEncode returns the sum of heartbeat-reported active encode slots and
// locally reserved in-flight encode slots.
func (s WorkerSnapshot) EffectiveEncode() int {
	return s.ActiveEncode + s.ReservedEncode
}

// EffectiveAnalysis returns the sum of heartbeat-reported active analysis slots
// and locally reserved in-flight analysis slots.
func (s WorkerSnapshot) EffectiveAnalysis() int {
	return s.ActiveAnalysis + s.ReservedAnalysis
}

type workerEntry struct {
	workerID         string
	baseURL          string
	capabilities     HardwareCapabilities
	activeEncode     int
	activeAnalysis   int
	reservedEncode   int
	reservedAnalysis int
	loadAverage      float64
	healthy          bool
	registeredAt     time.Time
	lastHeartbeatAt  time.Time
}

func (e *workerEntry) snapshot() WorkerSnapshot {
	return WorkerSnapshot{
		WorkerID:         e.workerID,
		BaseURL:          e.baseURL,
		Capabilities:     e.capabilities.Clone(),
		ActiveEncode:     e.activeEncode,
		ActiveAnalysis:   e.activeAnalysis,
		ReservedEncode:   e.reservedEncode,
		ReservedAnalysis: e.reservedAnalysis,
		LoadAverage:      e.loadAverage,
		Healthy:          e.healthy,
		RegisteredAt:     e.registeredAt,
		LastHeartbeatAt:  e.lastHeartbeatAt,
	}
}

// Registry maintains a concurrency-safe table of registered remote workers,
// tracks heartbeats and local in-flight slot reservations, and selects the
// least-loaded eligible worker for dispatch.
type Registry struct {
	mu           sync.RWMutex
	heartbeatTTL time.Duration
	nowFn        func() time.Time
	workers      map[string]*workerEntry
}

// NewRegistry creates a new worker Registry with the supplied options.
func NewRegistry(opts RegistryOptions) *Registry {
	ttl := opts.HeartbeatTTL
	if ttl <= 0 {
		ttl = DefaultHeartbeatTTL
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Registry{
		heartbeatTTL: ttl,
		nowFn:        nowFn,
		workers:      make(map[string]*workerEntry),
	}
}

func (r *Registry) currentTime() time.Time {
	if r.nowFn != nil {
		return r.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (r *Registry) ttl() time.Duration {
	if r.heartbeatTTL > 0 {
		return r.heartbeatTTL
	}
	return DefaultHeartbeatTTL
}

func (r *Registry) isExpiredLocked(entry *workerEntry, now time.Time) bool {
	return now.Sub(entry.lastHeartbeatAt) > r.ttl()
}

// Register validates and inserts or refreshes a worker registration.
// A newly registered worker starts healthy with its heartbeat clock initialized
// to the registry's current time.
func (r *Registry) Register(reg WorkerRegistration) error {
	if err := reg.Validate(); err != nil {
		return err
	}
	now := r.currentTime()
	registeredAt := reg.RegisteredAt.UTC()
	if reg.RegisteredAt.IsZero() {
		registeredAt = now
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.workers == nil {
		r.workers = make(map[string]*workerEntry)
	}
	if existing, ok := r.workers[reg.WorkerID]; ok {
		existing.baseURL = reg.BaseURL
		existing.capabilities = reg.Capabilities.Clone()
		existing.registeredAt = registeredAt
		existing.lastHeartbeatAt = now
		existing.healthy = true
		return nil
	}
	r.workers[reg.WorkerID] = &workerEntry{
		workerID:        reg.WorkerID,
		baseURL:         reg.BaseURL,
		capabilities:    reg.Capabilities.Clone(),
		healthy:         true,
		registeredAt:    registeredAt,
		lastHeartbeatAt: now,
	}
	return nil
}

// Heartbeat updates active slot counts, load average, health, and freshness
// for a registered worker.
func (r *Registry) Heartbeat(hb WorkerHeartbeat) error {
	if err := hb.Validate(); err != nil {
		return err
	}
	now := r.currentTime()

	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.workers[hb.WorkerID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrWorkerNotFound, hb.WorkerID)
	}
	entry.activeEncode = hb.ActiveEncode
	entry.activeAnalysis = hb.ActiveAnalysis
	entry.loadAverage = hb.LoadAverage
	entry.healthy = hb.Healthy
	entry.lastHeartbeatAt = now
	return nil
}

// Unregister removes workerID from the registry if present.
func (r *Registry) Unregister(workerID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.workers, workerID)
}

// SelectWorker chooses the least-loaded healthy, non-expired worker matching
// req with remaining slot capacity (accounting for both heartbeat-reported
// active jobs and local in-flight reservations). Ties in utilization ratio are
// broken deterministically by WorkerID in ascending lexicographical order.
func (r *Registry) SelectWorker(req DispatchRequirements) (WorkerSnapshot, error) {
	if err := req.Validate(); err != nil {
		return WorkerSnapshot{}, err
	}
	now := r.currentTime()

	r.mu.RLock()
	defer r.mu.RUnlock()

	var (
		best     *workerEntry
		bestUsed int
		bestMax  int
	)

	for _, entry := range r.workers {
		if !entry.healthy || r.isExpiredLocked(entry, now) {
			continue
		}
		if req.RequiredBackend != "" && !entry.capabilities.HasBackend(req.RequiredBackend) {
			continue
		}
		if req.RequiredEncoder != "" && !entry.capabilities.HasEncoder(req.RequiredEncoder) {
			continue
		}

		used, maxSlots := slotUsage(entry, req.Kind)
		if maxSlots <= 0 || used >= maxSlots {
			continue
		}

		if best == nil {
			best = entry
			bestUsed = used
			bestMax = maxSlots
			continue
		}

		// Compare exact utilization ratios used/maxSlots via cross-multiplication
		// to avoid floating-point rounding discrepancies.
		lhs := int64(used) * int64(bestMax)
		rhs := int64(bestUsed) * int64(maxSlots)
		if lhs < rhs || (lhs == rhs && entry.workerID < best.workerID) {
			best = entry
			bestUsed = used
			bestMax = maxSlots
		}
	}

	if best == nil {
		return WorkerSnapshot{}, ErrNoEligibleWorker
	}
	return best.snapshot(), nil
}

// ReserveSlot reserves one slot of the given JobKind on workerID to prevent
// over-subscription between worker selection and the worker's next heartbeat.
// The returned release function is idempotent and must be called once the
// dispatch finishes or fails.
func (r *Registry) ReserveSlot(workerID string, kind JobKind) (func(), error) {
	if !kind.Valid() {
		return nil, fmt.Errorf("%w: %q", ErrUnknownJobKind, kind)
	}
	now := r.currentTime()

	r.mu.Lock()
	defer r.mu.Unlock()

	entry, ok := r.workers[workerID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrWorkerNotFound, workerID)
	}
	if !entry.healthy || r.isExpiredLocked(entry, now) {
		return nil, fmt.Errorf("%w: %s", ErrWorkerUnavailable, workerID)
	}

	used, maxSlots := slotUsage(entry, kind)
	if maxSlots <= 0 || used >= maxSlots {
		return nil, fmt.Errorf("%w: %s", ErrWorkerAtCapacity, workerID)
	}

	switch kind {
	case JobKindTranscode:
		entry.reservedEncode++
	case JobKindAnalysis:
		entry.reservedAnalysis++
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			cur, exists := r.workers[workerID]
			if !exists || cur != entry {
				return
			}
			switch kind {
			case JobKindTranscode:
				if entry.reservedEncode > 0 {
					entry.reservedEncode--
				}
			case JobKindAnalysis:
				if entry.reservedAnalysis > 0 {
					entry.reservedAnalysis--
				}
			}
		})
	}
	return release, nil
}

// PruneExpired removes all workers whose last heartbeat is older than the
// configured HeartbeatTTL and returns the number of removed entries.
func (r *Registry) PruneExpired() int {
	now := r.currentTime()

	r.mu.Lock()
	defer r.mu.Unlock()

	pruned := 0
	for id, entry := range r.workers {
		if r.isExpiredLocked(entry, now) {
			delete(r.workers, id)
			pruned++
		}
	}
	return pruned
}

// Snapshot returns a deterministic, WorkerID-sorted slice of snapshots for all
// currently registered workers.
func (r *Registry) Snapshot() []WorkerSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]WorkerSnapshot, 0, len(r.workers))
	for _, entry := range r.workers {
		out = append(out, entry.snapshot())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].WorkerID < out[j].WorkerID
	})
	return out
}

func slotUsage(entry *workerEntry, kind JobKind) (used, maxSlots int) {
	switch kind {
	case JobKindTranscode:
		return entry.activeEncode + entry.reservedEncode, entry.capabilities.MaxEncodeSlots
	case JobKindAnalysis:
		return entry.activeAnalysis + entry.reservedAnalysis, entry.capabilities.MaxAnalysisSlots
	default:
		return 0, 0
	}
}
