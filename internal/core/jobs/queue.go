package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	_ Queue           = (*PGQueue)(nil)
	_ BatchEnqueuer   = (*PGQueue)(nil)
	_ TxBatchEnqueuer = (*PGQueue)(nil)
	_ PrunableQueue   = (*PGQueue)(nil)
	_ Queue           = (*MemoryQueue)(nil)
	_ BatchEnqueuer   = (*MemoryQueue)(nil)
	_ PrunableQueue   = (*MemoryQueue)(nil)
)

const (
	maintenanceBatchLimit = 500
	maxEnqueueBatchRows   = 4096
)

const (
	pgEnqueueSQL = `
		INSERT INTO jobs (kind, resource_key, priority, payload, max_attempts, run_after)
		VALUES ($1, $2, $3, $4::jsonb, $5, COALESCE($6::timestamptz, now()))
		ON CONFLICT (kind, resource_key) WHERE state = 'queued'
		DO NOTHING
		RETURNING id`

	pgEnqueueBatchSQL = `
		INSERT INTO jobs (kind, resource_key, priority, payload, max_attempts, run_after)
		SELECT k, rk, p, pl::jsonb, ma, COALESCE(ra, now())
		FROM unnest($1::text[], $2::text[], $3::smallint[], $4::text[], $5::integer[], $6::timestamptz[])
		     AS t(k, rk, p, pl, ma, ra)
		ON CONFLICT (kind, resource_key) WHERE state = 'queued'
		DO NOTHING`

	pgClaimNextSQL = `
		WITH next_job AS (
			SELECT id
			FROM jobs
			WHERE state = 'queued'
			  AND kind = ANY($1::text[])
			  AND run_after <= now()
			ORDER BY priority ASC, run_after ASC, id ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE jobs j
		SET state = 'running',
		    attempts = j.attempts + 1,
		    lease_owner = $2,
		    lease_until = now() + ($3::double precision * interval '1 second'),
		    updated_at = now()
		FROM next_job
		WHERE j.id = next_job.id
		RETURNING j.id, j.kind, j.resource_key, j.priority, j.state, j.payload,
		          j.attempts, j.max_attempts, j.run_after, j.lease_owner,
		          j.lease_until, j.last_error, j.created_at, j.updated_at`

	pgExtendLeaseSQL = `
		UPDATE jobs
		SET lease_until = now() + ($3::double precision * interval '1 second'),
		    updated_at = now()
		WHERE id = $1 AND state = 'running' AND lease_owner = $2 AND lease_until > now()`

	pgCompleteSQL = `
		UPDATE jobs
		SET state = 'done', lease_owner = '', lease_until = NULL, updated_at = now()
		WHERE id = $1 AND state = 'running' AND lease_owner = $2 AND lease_until > now()`

	pgReleaseSQL = `
		UPDATE jobs j
		SET state = CASE
				WHEN EXISTS (
					SELECT 1 FROM jobs q
					WHERE q.state = 'queued'
					  AND q.kind = j.kind
					  AND q.resource_key = j.resource_key
					  AND q.id <> j.id
				) THEN 'done'
				ELSE 'queued'
			END,
		    attempts = CASE
				WHEN EXISTS (
					SELECT 1 FROM jobs q
					WHERE q.state = 'queued'
					  AND q.kind = j.kind
					  AND q.resource_key = j.resource_key
					  AND q.id <> j.id
				) THEN j.attempts
				ELSE GREATEST(j.attempts - 1, 0)
			END,
		    lease_owner = '',
		    lease_until = NULL,
		    updated_at = now()
		WHERE j.id = $1 AND j.state = 'running' AND j.lease_owner = $2 AND j.lease_until > now()`

	pgReleaseSupersededSQL = `
		UPDATE jobs
		SET state = 'done', lease_owner = '', lease_until = NULL, updated_at = now()
		WHERE id = $1 AND state = 'running' AND lease_owner = $2 AND lease_until > now()`

	pgFailSQL = `
		UPDATE jobs j
		SET state = CASE
				WHEN j.attempts >= j.max_attempts THEN 'failed'
				WHEN EXISTS (
					SELECT 1 FROM jobs q
					WHERE q.state = 'queued'
					  AND q.kind = j.kind
					  AND q.resource_key = j.resource_key
					  AND q.id <> j.id
				) THEN 'failed'
				ELSE 'queued'
			END,
		    run_after = CASE
				WHEN j.attempts >= j.max_attempts THEN j.run_after
				WHEN EXISTS (
					SELECT 1 FROM jobs q
					WHERE q.state = 'queued'
					  AND q.kind = j.kind
					  AND q.resource_key = j.resource_key
					  AND q.id <> j.id
				) THEN j.run_after
				ELSE now() + ($4::double precision * interval '1 second')
			END,
		    lease_owner = '',
		    lease_until = NULL,
		    last_error = $3,
		    updated_at = now()
		WHERE j.id = $1 AND j.state = 'running' AND j.lease_owner = $2 AND j.lease_until > now()`

	pgFailSupersededSQL = `
		UPDATE jobs
		SET state = 'failed', lease_owner = '', lease_until = NULL, last_error = $3, updated_at = now()
		WHERE id = $1 AND state = 'running' AND lease_owner = $2 AND lease_until > now()`

	pgReclaimExpiredSQL = `
		WITH locked AS (
			SELECT id, kind, resource_key, attempts, max_attempts
			FROM jobs
			WHERE state = 'running' AND lease_until IS NOT NULL AND lease_until < now()
			FOR UPDATE SKIP LOCKED
			LIMIT $1
		),
		ranked AS (
			SELECT id, kind, resource_key, attempts, max_attempts,
			       ROW_NUMBER() OVER (PARTITION BY kind, resource_key ORDER BY id DESC) AS rn
			FROM locked
		)
		UPDATE jobs j
		SET state = CASE
				WHEN r.attempts >= r.max_attempts THEN 'failed'
				WHEN r.rn > 1 THEN 'failed'
				WHEN EXISTS (
					SELECT 1 FROM jobs q
					WHERE q.state = 'queued'
					  AND q.kind = r.kind
					  AND q.resource_key = r.resource_key
					  AND q.id <> r.id
				) THEN 'failed'
				ELSE 'queued'
			END,
		    lease_owner = '',
		    lease_until = NULL,
		    last_error = 'lease expired',
		    updated_at = now()
		FROM ranked r
		WHERE j.id = r.id`

	pgPruneFinishedSQL = `
		DELETE FROM jobs
		WHERE ctid IN (
			SELECT ctid
			FROM jobs
			WHERE state IN ('done', 'failed')
			  AND updated_at < now() - ($1::double precision * interval '1 second')
			FOR UPDATE SKIP LOCKED
			LIMIT $2
		)`
)

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func nonNegativeSeconds(d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return d.Seconds()
}

// PGQueue implements Queue over PostgreSQL 17 using FOR UPDATE SKIP LOCKED on
// the dedicated background connection pool.
type PGQueue struct {
	pool *pgxpool.Pool
}

// NewPGQueue creates a PostgreSQL-backed distributed job queue.
func NewPGQueue(pool *pgxpool.Pool) *PGQueue {
	return &PGQueue{pool: pool}
}

// Enqueue inserts a job unless a queued job with the same (kind, resource_key)
// already exists. When a job with the same key is currently running, one
// pending follow-up job is queued so webhooks/rescans are never silently dropped.
func (q *PGQueue) Enqueue(ctx context.Context, req EnqueueRequest) (int64, bool, error) {
	if req.Kind == "" || req.ResourceKey == "" {
		return 0, false, errors.New("jobs: kind and resource_key are required")
	}
	if req.Priority == 0 {
		req.Priority = 100
	}
	if req.MaxAttempts <= 0 {
		req.MaxAttempts = 5
	}
	var runAfter *time.Time
	if !req.RunAfter.IsZero() {
		ts := req.RunAfter.UTC()
		runAfter = &ts
	}
	payload := json.RawMessage(`{}`)
	if req.Payload != nil {
		raw, err := json.Marshal(req.Payload)
		if err != nil {
			return 0, false, err
		}
		payload = raw
	}

	var id int64
	err := q.pool.QueryRow(ctx, pgEnqueueSQL,
		req.Kind, req.ResourceKey, req.Priority, string(payload), req.MaxAttempts, runAfter,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// BatchEnqueuer is an optional bulk-insert extension implemented by PGQueue to
// enqueue up to a batch of jobs in one PostgreSQL UNNEST round-trip.
type BatchEnqueuer interface {
	EnqueueBatch(ctx context.Context, reqs []EnqueueRequest) (int, error)
}

// TxBatchEnqueuer is an optional extension implemented by PostgreSQL-backed
// queues that can enqueue a batch of jobs inside a caller-managed transaction
// so domain writes and required background work commit atomically.
type TxBatchEnqueuer interface {
	EnqueueBatchTx(ctx context.Context, tx pgx.Tx, reqs []EnqueueRequest) (int, error)
}

type pgExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

type enqueueBatchColumns struct {
	kinds     []string
	keys      []string
	prios     []int16
	payloads  []string
	maxAtts   []int
	runAfters []*time.Time
}

func prepareEnqueueBatchColumns(reqs []EnqueueRequest) (enqueueBatchColumns, error) {
	if len(reqs) == 0 {
		return enqueueBatchColumns{}, nil
	}
	type dedupKey struct {
		kind        string
		resourceKey string
	}
	seen := make(map[dedupKey]struct{}, len(reqs))
	cols := enqueueBatchColumns{
		kinds:     make([]string, 0, len(reqs)),
		keys:      make([]string, 0, len(reqs)),
		prios:     make([]int16, 0, len(reqs)),
		payloads:  make([]string, 0, len(reqs)),
		maxAtts:   make([]int, 0, len(reqs)),
		runAfters: make([]*time.Time, 0, len(reqs)),
	}
	for _, req := range reqs {
		if req.Kind == "" || req.ResourceKey == "" {
			return enqueueBatchColumns{}, errors.New("jobs: kind and resource_key are required")
		}
		dk := dedupKey{kind: req.Kind, resourceKey: req.ResourceKey}
		if _, dup := seen[dk]; dup {
			continue
		}
		seen[dk] = struct{}{}

		prio := req.Priority
		if prio == 0 {
			prio = 100
		}
		maxAtt := req.MaxAttempts
		if maxAtt <= 0 {
			maxAtt = 5
		}
		var runAfter *time.Time
		if !req.RunAfter.IsZero() {
			ts := req.RunAfter.UTC()
			runAfter = &ts
		}
		payload := `{}`
		if req.Payload != nil {
			raw, err := json.Marshal(req.Payload)
			if err != nil {
				return enqueueBatchColumns{}, err
			}
			payload = string(raw)
		}
		cols.kinds = append(cols.kinds, req.Kind)
		cols.keys = append(cols.keys, req.ResourceKey)
		cols.prios = append(cols.prios, prio)
		cols.payloads = append(cols.payloads, payload)
		cols.maxAtts = append(cols.maxAtts, maxAtt)
		cols.runAfters = append(cols.runAfters, runAfter)
	}
	return cols, nil
}

func enqueueBatchExec(ctx context.Context, execer pgExecer, reqs []EnqueueRequest) (int, error) {
	if len(reqs) == 0 {
		return 0, nil
	}
	if execer == nil {
		return 0, errors.New("jobs: nil pg execer")
	}
	cols, err := prepareEnqueueBatchColumns(reqs)
	if err != nil {
		return 0, err
	}
	total := 0
	for start := 0; start < len(cols.kinds); start += maxEnqueueBatchRows {
		end := min(start+maxEnqueueBatchRows, len(cols.kinds))
		tag, err := execer.Exec(ctx, pgEnqueueBatchSQL,
			cols.kinds[start:end],
			cols.keys[start:end],
			cols.prios[start:end],
			cols.payloads[start:end],
			cols.maxAtts[start:end],
			cols.runAfters[start:end],
		)
		if err != nil {
			return total, err
		}
		total += int(tag.RowsAffected())
	}
	return total, nil
}

// EnqueueBatchTx inserts a slice of deduplicated jobs inside tx using bounded
// PostgreSQL UNNEST statements.
func EnqueueBatchTx(ctx context.Context, tx pgx.Tx, reqs []EnqueueRequest) (int, error) {
	return enqueueBatchExec(ctx, tx, reqs)
}

// EnqueueBatch inserts a slice of deduplicated jobs in bounded UNNEST statements.
func (q *PGQueue) EnqueueBatch(ctx context.Context, reqs []EnqueueRequest) (int, error) {
	if q == nil || q.pool == nil {
		return 0, errors.New("jobs: nil pg pool")
	}
	return enqueueBatchExec(ctx, q.pool, reqs)
}

// EnqueueBatchTx inserts a slice of deduplicated jobs inside an existing
// PostgreSQL transaction so catalog writes and job registration commit atomically.
func (q *PGQueue) EnqueueBatchTx(ctx context.Context, tx pgx.Tx, reqs []EnqueueRequest) (int, error) {
	return EnqueueBatchTx(ctx, tx, reqs)
}

// ClaimNext atomically claims the highest-priority runnable job using SKIP LOCKED
// and PostgreSQL server-side now() + interval arithmetic.
func (q *PGQueue) ClaimNext(ctx context.Context, workerID string, kinds []string, lease time.Duration) (*Job, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	var j Job
	var payloadBytes []byte
	err := q.pool.QueryRow(ctx, pgClaimNextSQL,
		kinds, workerID, nonNegativeSeconds(lease),
	).Scan(
		&j.ID, &j.Kind, &j.ResourceKey, &j.Priority, &j.State, &payloadBytes,
		&j.Attempts, &j.MaxAttempts, &j.RunAfter, &j.LeaseOwner,
		&j.LeaseUntil, &j.LastError, &j.CreatedAt, &j.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j.Payload = payloadBytes
	return &j, nil
}

// ExtendLease renews the worker's lease on a running job using PostgreSQL now().
// Returns ErrLeaseLost if the job is no longer running or owned by workerID.
func (q *PGQueue) ExtendLease(ctx context.Context, jobID int64, workerID string, lease time.Duration) error {
	tag, err := q.pool.Exec(ctx, pgExtendLeaseSQL,
		jobID, workerID, nonNegativeSeconds(lease),
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// Complete marks a running job as done. Returns ErrLeaseLost if workerID no longer owns the lease.
func (q *PGQueue) Complete(ctx context.Context, jobID int64, workerID string) error {
	tag, err := q.pool.Exec(ctx, pgCompleteSQL,
		jobID, workerID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// Release returns an in-flight running job back to queued on graceful worker
// shutdown without burning an attempt. If a follow-up job for the same
// (kind, resource_key) is already queued, the released job is marked done instead
// to respect the queued-only dedup index.
func (q *PGQueue) Release(ctx context.Context, jobID int64, workerID string) error {
	tag, err := q.pool.Exec(ctx, pgReleaseSQL, jobID, workerID)
	if isUniqueViolation(err) {
		tag, err = q.pool.Exec(ctx, pgReleaseSupersededSQL, jobID, workerID)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// Fail records an error and either requeues with PostgreSQL server-side backoff
// or transitions to failed. Returns ErrLeaseLost if workerID no longer owns the lease.
func (q *PGQueue) Fail(ctx context.Context, jobID int64, workerID string, errMsg string, retryAfter time.Duration) error {
	if retryAfter < 0 {
		tag, err := q.pool.Exec(ctx, pgFailSupersededSQL, jobID, workerID, errMsg)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLeaseLost
		}
		return nil
	}
	tag, err := q.pool.Exec(ctx, pgFailSQL,
		jobID, workerID, errMsg, nonNegativeSeconds(retryAfter),
	)
	if isUniqueViolation(err) {
		tag, err = q.pool.Exec(ctx, pgFailSupersededSQL, jobID, workerID, errMsg)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// ReclaimExpired returns up to maintenanceBatchLimit expired running jobs back
// to queued (or failed) state using FOR UPDATE SKIP LOCKED to avoid multi-node
// lock contention or statement timeouts.
func (q *PGQueue) ReclaimExpired(ctx context.Context) (int64, error) {
	tag, err := q.pool.Exec(ctx, pgReclaimExpiredSQL, maintenanceBatchLimit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// PruneFinished deletes up to maintenanceBatchLimit done and failed jobs whose
// updated_at is older than olderThan using PostgreSQL server-side now() and
// FOR UPDATE SKIP LOCKED.
func (q *PGQueue) PruneFinished(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, nil
	}
	tag, err := q.pool.Exec(ctx, pgPruneFinishedSQL, olderThan.Seconds(), maintenanceBatchLimit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ListRecent returns up to limit recent jobs ordered by updated_at DESC, id DESC,
// optionally filtered by state and kind.
func (q *PGQueue) ListRecent(ctx context.Context, limit int, state JobState, kind string) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > maintenanceBatchLimit {
		limit = maintenanceBatchLimit
	}
	rows, err := q.pool.Query(ctx, `
		SELECT id, kind, resource_key, priority, state, payload,
		       attempts, max_attempts, run_after, lease_owner,
		       lease_until, last_error, created_at, updated_at
		FROM jobs
		WHERE ($1 = '' OR state = $1)
		  AND ($2 = '' OR kind = $2)
		ORDER BY updated_at DESC, id DESC
		LIMIT $3`,
		string(state), kind, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Job, 0)
	for rows.Next() {
		var (
			j            Job
			payloadBytes []byte
			leaseUntil   *time.Time
		)
		if err := rows.Scan(
			&j.ID, &j.Kind, &j.ResourceKey, &j.Priority, &j.State, &payloadBytes,
			&j.Attempts, &j.MaxAttempts, &j.RunAfter, &j.LeaseOwner,
			&leaseUntil, &j.LastError, &j.CreatedAt, &j.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if len(payloadBytes) > 0 {
			j.Payload = append(json.RawMessage(nil), payloadBytes...)
		}
		if leaseUntil != nil {
			j.LeaseUntil = *leaseUntil
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Publish the result and terminal state under the same lease check. A
// delayed export cannot overwrite a replacement worker's input or output.
func (q *PGQueue) CompleteWithResult(ctx context.Context, jobID int64, workerID string, result json.RawMessage) error {
	tag, err := q.pool.Exec(ctx, `UPDATE jobs
		SET payload=$3::jsonb, state='done', lease_owner='', lease_until=NULL, updated_at=now()
		WHERE id=$1 AND state='running' AND lease_owner=$2 AND lease_until > now()`, jobID, workerID, string(result))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// CountByState returns the current counts of queued, running, and failed jobs.
func (q *PGQueue) CountByState(ctx context.Context) (queued, running, failed int64, err error) {
	if q == nil || q.pool == nil {
		return 0, 0, 0, nil
	}
	rows, err := q.pool.Query(ctx, `
		SELECT state, COUNT(*)
		FROM jobs
		WHERE state IN ('queued', 'running', 'failed')
		GROUP BY state
	`)
	if err != nil {
		return 0, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var cnt int64
		if scanErr := rows.Scan(&state, &cnt); scanErr != nil {
			return 0, 0, 0, scanErr
		}
		switch JobState(state) {
		case StateQueued:
			queued = cnt
		case StateRunning:
			running = cnt
		case StateFailed:
			failed = cnt
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, 0, err
	}
	return queued, running, failed, nil
}

// MemoryQueue is an in-memory Queue implementation for unit and multi-node tests.
type MemoryQueue struct {
	mu     sync.Mutex
	nextID int64
	jobs   map[int64]*Job
}

// NewMemoryQueue creates a thread-safe in-memory job queue.
func NewMemoryQueue() *MemoryQueue {
	return &MemoryQueue{jobs: make(map[int64]*Job)}
}

func (m *MemoryQueue) Enqueue(_ context.Context, req EnqueueRequest) (int64, bool, error) {
	if req.Kind == "" || req.ResourceKey == "" {
		return 0, false, errors.New("jobs: kind and resource_key are required")
	}
	if req.Priority == 0 {
		req.Priority = 100
	}
	if req.MaxAttempts <= 0 {
		req.MaxAttempts = 5
	}
	runAfter := req.RunAfter
	if runAfter.IsZero() {
		runAfter = time.Now().UTC()
	}
	payload := json.RawMessage(`{}`)
	if req.Payload != nil {
		raw, err := json.Marshal(req.Payload)
		if err != nil {
			return 0, false, err
		}
		payload = raw
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.jobs {
		if existing.Kind == req.Kind && existing.ResourceKey == req.ResourceKey &&
			existing.State == StateQueued {
			return existing.ID, false, nil
		}
	}
	m.nextID++
	now := time.Now().UTC()
	m.jobs[m.nextID] = &Job{
		ID:          m.nextID,
		Kind:        req.Kind,
		ResourceKey: req.ResourceKey,
		Priority:    req.Priority,
		State:       StateQueued,
		Payload:     payload,
		MaxAttempts: req.MaxAttempts,
		RunAfter:    runAfter,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	return m.nextID, true, nil
}

func (m *MemoryQueue) ClaimNext(_ context.Context, workerID string, kinds []string, lease time.Duration) (*Job, error) {
	kindSet := make(map[string]struct{}, len(kinds))
	for _, k := range kinds {
		kindSet[k] = struct{}{}
	}
	now := time.Now().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()
	candidates := make([]*Job, 0)
	for _, j := range m.jobs {
		if j.State != StateQueued {
			continue
		}
		if _, ok := kindSet[j.Kind]; !ok {
			continue
		}
		if j.RunAfter.After(now) {
			continue
		}
		candidates = append(candidates, j)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Priority != candidates[j].Priority {
			return candidates[i].Priority < candidates[j].Priority
		}
		if !candidates[i].RunAfter.Equal(candidates[j].RunAfter) {
			return candidates[i].RunAfter.Before(candidates[j].RunAfter)
		}
		return candidates[i].ID < candidates[j].ID
	})
	picked := candidates[0]
	picked.State = StateRunning
	picked.Attempts++
	picked.LeaseOwner = workerID
	picked.LeaseUntil = now.Add(lease)
	picked.UpdatedAt = now
	cp := *picked
	cp.Payload = append(json.RawMessage(nil), picked.Payload...)
	return &cp, nil
}

func (m *MemoryQueue) EnqueueBatch(ctx context.Context, reqs []EnqueueRequest) (int, error) {
	inserted := 0
	for _, req := range reqs {
		_, ok, err := m.Enqueue(ctx, req)
		if err != nil {
			return inserted, err
		}
		if ok {
			inserted++
		}
	}
	return inserted, nil
}

func (m *MemoryQueue) ExtendLease(_ context.Context, jobID int64, workerID string, lease time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[jobID]
	now := time.Now().UTC()
	if j == nil || j.State != StateRunning || j.LeaseOwner != workerID || !j.LeaseUntil.After(now) {
		return ErrLeaseLost
	}
	j.LeaseUntil = now.Add(lease)
	j.UpdatedAt = now
	return nil
}

func (m *MemoryQueue) Complete(_ context.Context, jobID int64, workerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[jobID]
	now := time.Now().UTC()
	if j == nil || j.State != StateRunning || j.LeaseOwner != workerID || !j.LeaseUntil.After(now) {
		return ErrLeaseLost
	}
	j.State = StateDone
	j.LeaseOwner = ""
	j.LeaseUntil = time.Time{}
	j.UpdatedAt = now
	return nil
}

func (m *MemoryQueue) hasQueuedDuplicateLocked(kind, resourceKey string, excludeID int64) bool {
	for _, existing := range m.jobs {
		if existing.ID != excludeID && existing.State == StateQueued &&
			existing.Kind == kind && existing.ResourceKey == resourceKey {
			return true
		}
	}
	return false
}

func (m *MemoryQueue) Release(_ context.Context, jobID int64, workerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[jobID]
	now := time.Now().UTC()
	if j == nil || j.State != StateRunning || j.LeaseOwner != workerID || !j.LeaseUntil.After(now) {
		return ErrLeaseLost
	}
	if m.hasQueuedDuplicateLocked(j.Kind, j.ResourceKey, j.ID) {
		j.State = StateDone
	} else {
		j.State = StateQueued
		if j.Attempts > 0 {
			j.Attempts--
		}
	}
	j.LeaseOwner = ""
	j.LeaseUntil = time.Time{}
	j.UpdatedAt = now
	return nil
}

func (m *MemoryQueue) Fail(_ context.Context, jobID int64, workerID string, errMsg string, retryAfter time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[jobID]
	now := time.Now().UTC()
	if j == nil || j.State != StateRunning || j.LeaseOwner != workerID || !j.LeaseUntil.After(now) {
		return ErrLeaseLost
	}
	if retryAfter < 0 || j.Attempts >= j.MaxAttempts || m.hasQueuedDuplicateLocked(j.Kind, j.ResourceKey, j.ID) {
		j.State = StateFailed
	} else {
		j.State = StateQueued
		j.RunAfter = now.Add(retryAfter)
	}
	j.LeaseOwner = ""
	j.LeaseUntil = time.Time{}
	j.LastError = errMsg
	j.UpdatedAt = now
	return nil
}

func (m *MemoryQueue) ReclaimExpired(_ context.Context) (int64, error) {
	now := time.Now().UTC()
	var count int64
	m.mu.Lock()
	defer m.mu.Unlock()
	expired := make([]*Job, 0)
	for _, j := range m.jobs {
		if j.State == StateRunning && !j.LeaseUntil.IsZero() && j.LeaseUntil.Before(now) {
			expired = append(expired, j)
		}
	}
	// Process newest IDs first to match PGQueue's ROW_NUMBER() ORDER BY id DESC.
	sort.Slice(expired, func(i, j int) bool { return expired[i].ID > expired[j].ID })
	for _, j := range expired {
		if j.Attempts >= j.MaxAttempts || m.hasQueuedDuplicateLocked(j.Kind, j.ResourceKey, j.ID) {
			j.State = StateFailed
		} else {
			j.State = StateQueued
		}
		j.LeaseOwner = ""
		j.LeaseUntil = time.Time{}
		j.LastError = "lease expired"
		j.UpdatedAt = now
		count++
		if count >= maintenanceBatchLimit {
			break
		}
	}
	return count, nil
}

// PruneFinished deletes up to maintenanceBatchLimit done and failed jobs whose
// UpdatedAt is older than olderThan.
func (m *MemoryQueue) PruneFinished(_ context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().Add(-olderThan)
	var count int64
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, j := range m.jobs {
		if (j.State == StateDone || j.State == StateFailed) && j.UpdatedAt.Before(cutoff) {
			delete(m.jobs, id)
			count++
			if count >= maintenanceBatchLimit {
				break
			}
		}
	}
	return count, nil
}

// ListRecent returns up to limit recent jobs ordered by UpdatedAt DESC, ID DESC,
// optionally filtered by state and kind.
func (m *MemoryQueue) ListRecent(_ context.Context, limit int, state JobState, kind string) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > maintenanceBatchLimit {
		limit = maintenanceBatchLimit
	}
	m.mu.Lock()
	out := make([]Job, 0, len(m.jobs))
	for _, j := range m.jobs {
		if state != "" && j.State != state {
			continue
		}
		if kind != "" && j.Kind != kind {
			continue
		}
		cp := *j
		if len(j.Payload) > 0 {
			cp.Payload = append(json.RawMessage(nil), j.Payload...)
		}
		out = append(out, cp)
	}
	m.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryQueue) CompleteWithResult(_ context.Context, jobID int64, workerID string, result json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[jobID]
	now := time.Now().UTC()
	if j == nil || j.State != StateRunning || j.LeaseOwner != workerID || !j.LeaseUntil.After(now) {
		return ErrLeaseLost
	}
	if !json.Valid(result) {
		return errors.New("jobs: invalid result JSON")
	}
	j.Payload = append(json.RawMessage(nil), result...)
	j.State, j.LeaseOwner, j.LeaseUntil, j.UpdatedAt = StateDone, "", time.Time{}, now
	return nil
}

// CountByState returns the current counts of queued, running, and failed jobs.
func (m *MemoryQueue) CountByState(_ context.Context) (queued, running, failed int64, err error) {
	if m == nil {
		return 0, 0, 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		switch j.State {
		case StateQueued:
			queued++
		case StateRunning:
			running++
		case StateFailed:
			failed++
		}
	}
	return queued, running, failed, nil
}
