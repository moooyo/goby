package tasks

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/catalogowner"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
)

// Store reads committed task state through its pool and performs every write
// through the same fenced transaction owner used by the scanner.
type Store struct {
	pool      *pgxpool.Pool
	owner     catalogowner.OwnedTransactions
	executors *ExecutorRegistry
}

func New(pool *pgxpool.Pool, owner catalogowner.OwnedTransactions, registries ...*ExecutorRegistry) (*Store, error) {
	if pool == nil || owner == nil {
		return nil, fmt.Errorf("%w: task pool and transaction owner are required", ErrInvalidInput)
	}
	if len(registries) > 1 {
		return nil, ErrInvalidInput
	}
	var registry *ExecutorRegistry
	if len(registries) == 1 {
		registry = registries[0]
	}
	return &Store{pool: pool, owner: owner, executors: registry}, nil
}

// Reconcile registers executable definitions and installs the initial automatic
// analysis schedules. It never creates a run or replaces administrator choices.
func (s *Store) Reconcile(ctx context.Context) error {
	definitions := []struct{ id, key, embyKey, name, description, category string }{
		{"", LibraryScanKey, LibraryScanEmbyKey, "Scan media library", "Scan all registered media libraries.", "Library"},
		{"", LibraryRefreshMediaKey, CompatibilityKey(LibraryRefreshMediaKey), "Refresh media details", "Refresh media details in all registered libraries, including unchanged files.", "Library"},
	}
	for _, key := range s.executorKeys()[2:] {
		entry, _ := s.executors.lookup(key)
		definitions = append(definitions, struct{ id, key, embyKey, name, description, category string }{"", entry.Key, CompatibilityKey(entry.Key), entry.Name, entry.Description, entry.Category})
	}
	for index := range definitions {
		id, err := randomID()
		if err != nil {
			return err
		}
		definitions[index].id = id
	}
	return s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		for _, definition := range definitions {
			_, err := tx.Exec(`INSERT INTO task_definitions
            (id, key, emby_key, name, description, category)
            VALUES ($1,$2,$3,$4,$5,$6)
            ON CONFLICT (key) DO UPDATE SET emby_key = EXCLUDED.emby_key,
                name = EXCLUDED.name, description = EXCLUDED.description,
                category = EXCLUDED.category, updated_at = clock_timestamp()
            WHERE (task_definitions.emby_key, task_definitions.name,
                task_definitions.description, task_definitions.category)
                IS DISTINCT FROM (EXCLUDED.emby_key, EXCLUDED.name,
					EXCLUDED.description, EXCLUDED.category)`, definition.id, definition.key, definition.embyKey, definition.name, definition.description, definition.category)
			if err != nil {
				return fmt.Errorf("register library task: %w", err)
			}
		}
		_, err := tx.Exec(`UPDATE task_definitions SET enabled = false,
            revision = revision + 1, updated_at = clock_timestamp()
            WHERE NOT (key = ANY($1::text[])) AND enabled`, s.executorKeys())
		if err != nil {
			return fmt.Errorf("disable unavailable task definitions: %w", err)
		}
		if err := s.installAnalysisSchedules(tx); err != nil {
			return err
		}
		if err := s.installOnlineImageSchedule(tx); err != nil {
			return err
		}
		return s.installScanIngestSchedules(tx)
	})
}

func (s *Store) checkTaskExecutor(key string, actor Actor) error {
	if _, supported := library.TaskScanOptions(key); !supported {
		_, exists := s.executors.lookup(key)
		if !exists {
			return ErrUnavailable
		}
	}
	if actor.Audience == identity.AdministratorEmby && CompatibilityKey(key) == "" {
		return identity.ErrClientSessionForbidden
	}
	return nil
}

// Each projection is one database statement, so its definition, active run,
// last result, and triggers share one MVCC snapshot.
const definitionProjection = `to_jsonb(d) || jsonb_build_object(
    'triggers', COALESCE((SELECT jsonb_agg(to_jsonb(t) ORDER BY t.position, t.id)
        FROM task_triggers t WHERE t.task_id = d.id AND t.retired_at IS NULL), '[]'::jsonb),
    'current_run', (SELECT to_jsonb(r) - 'request_fingerprint' FROM task_runs r
        WHERE r.task_id = d.id AND r.state IN ('pending','running','stopping')),
    'last_run', (SELECT to_jsonb(r) - 'request_fingerprint' FROM task_runs r
        WHERE r.task_id = d.id AND r.finished_at IS NOT NULL
        ORDER BY r.finished_at DESC, r.id DESC LIMIT 1))`

// Display reads serialize only their consumed run fields. Invalid omitted
// execution payloads do not break display, but complete reads still decode them.
const runSummaryProjection = `jsonb_build_object(
    'id', r.id, 'task_id', r.task_id, 'task_name', r.task_name,
    'state', r.state, 'source', r.source, 'request_id', r.request_id,
    'scheduled_for', r.scheduled_for, 'max_runtime_ticks', r.max_runtime_ticks,
    'created_at', r.created_at, 'started_at', r.started_at, 'deadline_at', r.deadline_at,
    'stop_requested_at', r.stop_requested_at, 'stop_reason', r.stop_reason,
    'finished_at', r.finished_at, 'error_code', r.error_code, 'error_message', r.error_message,
    'total_children', r.total_children, 'terminal_children', r.terminal_children,
    'completed_children', r.completed_children, 'failed_children', r.failed_children,
    'cancelled_children', r.cancelled_children, 'interrupted_children', r.interrupted_children,
    'unavailable_children', r.unavailable_children, 'scanned', r.scanned, 'added', r.added, 'updated', r.updated)`

const definitionSummaryProjection = `jsonb_build_object(
    'id', d.id, 'key', d.key, 'emby_key', d.emby_key,
    'name', d.name, 'description', d.description, 'category', d.category,
    'is_hidden', d.is_hidden, 'enabled', d.enabled, 'revision', d.revision,
    'schedule_timezone', d.schedule_timezone, 'created_at', d.created_at, 'updated_at', d.updated_at,
    'triggers', COALESCE((SELECT jsonb_agg(to_jsonb(t) ORDER BY t.position, t.id)
        FROM task_triggers t WHERE t.task_id = d.id AND t.retired_at IS NULL), '[]'::jsonb),
    'current_run', (SELECT ` + runSummaryProjection + ` FROM task_runs r
        WHERE r.task_id = d.id AND r.state IN ('pending','running','stopping')),
    'last_run', (SELECT ` + runSummaryProjection + ` FROM task_runs r
        WHERE r.task_id = d.id AND r.finished_at IS NOT NULL
        ORDER BY r.finished_at DESC, r.id DESC LIMIT 1))`

const definitionTargetColumns = `d.id, d.key, d.emby_key, d.enabled, d.revision, d.schedule_timezone`

func (s *Store) List(ctx context.Context, options ListOptions) ([]Definition, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(projection ORDER BY name, id), '[]'::jsonb)
        FROM (SELECT d.id, d.name, `+definitionProjection+` AS projection FROM task_definitions d
            WHERE ($1::boolean IS NULL OR d.is_hidden = $1)
                AND ($2::boolean IS NULL OR d.enabled = $2)) q`, options.IsHidden, options.IsEnabled).Scan(&raw)
	if err != nil {
		return nil, fmt.Errorf("list task definitions: %w", err)
	}
	var definitions []Definition
	if err := json.Unmarshal(raw, &definitions); err != nil {
		return nil, fmt.Errorf("decode task definitions: %w", err)
	}
	for index := range definitions {
		normalizeDefinition(&definitions[index])
	}
	return definitions, nil
}

func (s *Store) Get(ctx context.Context, id string) (Definition, error) {
	var definition Definition
	err := decodeRow(s.pool.QueryRow(ctx, "SELECT "+definitionProjection+" FROM task_definitions d WHERE d.id = $1", id), &definition)
	return definition, err
}

func (s *Store) GetByKey(ctx context.Context, key string) (Definition, error) {
	var definition Definition
	err := decodeRow(s.pool.QueryRow(ctx, "SELECT "+definitionProjection+" FROM task_definitions d WHERE d.key = $1", key), &definition)
	return definition, err
}

// ListSummaries returns display snapshots without loading execution payloads.
func (s *Store) ListSummaries(ctx context.Context, options ListOptions) ([]DefinitionSummary, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(projection ORDER BY name, id), '[]'::jsonb)
        FROM (SELECT d.id, d.name, `+definitionSummaryProjection+` AS projection FROM task_definitions d
            WHERE ($1::boolean IS NULL OR d.is_hidden = $1)
                AND ($2::boolean IS NULL OR d.enabled = $2)) q`, options.IsHidden, options.IsEnabled).Scan(&raw)
	if err != nil {
		return nil, fmt.Errorf("list task definitions: %w", err)
	}
	var definitions []DefinitionSummary
	if err := json.Unmarshal(raw, &definitions); err != nil {
		return nil, fmt.Errorf("decode task definitions: %w", err)
	}
	for index := range definitions {
		normalizeDefinitionSummary(&definitions[index])
	}
	return definitions, nil
}

func (s *Store) GetSummary(ctx context.Context, id string) (DefinitionSummary, error) {
	var definition DefinitionSummary
	err := decodeRow(s.pool.QueryRow(ctx, "SELECT "+definitionSummaryProjection+" FROM task_definitions d WHERE d.id = $1", id), &definition)
	return definition, err
}

// Target lookups do not decode nested state. The subsequent mutation still
// reads its live task state and preserves its actor locks and final checks.
func (s *Store) GetTarget(ctx context.Context, id string) (DefinitionTarget, error) {
	return scanDefinitionTarget(s.pool.QueryRow(ctx, "SELECT "+definitionTargetColumns+" FROM task_definitions d WHERE d.id = $1", id))
}

func (s *Store) GetTargetByKey(ctx context.Context, key string) (DefinitionTarget, error) {
	return scanDefinitionTarget(s.pool.QueryRow(ctx, "SELECT "+definitionTargetColumns+" FROM task_definitions d WHERE d.key = $1", key))
}

func scanDefinitionTarget(row rowScanner) (DefinitionTarget, error) {
	var definition DefinitionTarget
	err := row.Scan(&definition.ID, &definition.Key, &definition.EmbyKey, &definition.Enabled, &definition.Revision, &definition.ScheduleTimezone)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefinitionTarget{}, ErrNotFound
	}
	if err != nil {
		return DefinitionTarget{}, fmt.Errorf("read task resource: %w", err)
	}
	return definition, nil
}

func (s *Store) GetRun(ctx context.Context, id string) (Run, error) {
	var run Run
	err := decodeRow(s.pool.QueryRow(ctx, `SELECT to_jsonb(r) - 'request_fingerprint'
        FROM task_runs r WHERE id = $1`, id), &run)
	return run, err
}

func (s *Store) GetRunSummary(ctx context.Context, id string) (RunSummary, error) {
	var run RunSummary
	err := decodeRow(s.pool.QueryRow(ctx, "SELECT "+runSummaryProjection+" FROM task_runs r WHERE r.id = $1", id), &run)
	return run, err
}

func (s *Store) ListRuns(ctx context.Context, taskID string, page Page) (RunPage, error) {
	page, err := normalizePage(page)
	if err != nil {
		return RunPage{}, err
	}
	result := RunPage{Items: []Run{}, StartIndex: page.StartIndex, Limit: page.Limit}
	var exists bool
	var raw []byte
	err = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_definitions WHERE id = $1),
        (SELECT count(*) FROM task_runs WHERE task_id = $1),
        COALESCE((SELECT jsonb_agg(to_jsonb(p) - 'request_fingerprint' ORDER BY p.created_at DESC, p.id DESC)
            FROM (SELECT * FROM task_runs WHERE task_id = $1 ORDER BY created_at DESC, id DESC
                LIMIT $2 OFFSET $3) p), '[]'::jsonb)`, taskID, page.Limit, page.StartIndex).
		Scan(&exists, &result.TotalRecordCount, &raw)
	if err != nil {
		return RunPage{}, fmt.Errorf("list task runs: %w", err)
	}
	if !exists {
		return RunPage{}, ErrNotFound
	}
	if err := json.Unmarshal(raw, &result.Items); err != nil {
		return RunPage{}, fmt.Errorf("decode task runs: %w", err)
	}
	normalizeRuns(result.Items)
	return result, nil
}

func (s *Store) ListRunSummaries(ctx context.Context, taskID string, page Page) (RunSummaryPage, error) {
	page, err := normalizePage(page)
	if err != nil {
		return RunSummaryPage{}, err
	}
	result := RunSummaryPage{Items: []RunSummary{}, StartIndex: page.StartIndex, Limit: page.Limit}
	var exists bool
	var raw []byte
	err = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_definitions WHERE id = $1),
        (SELECT count(*) FROM task_runs WHERE task_id = $1),
        COALESCE((SELECT jsonb_agg(p.projection ORDER BY p.created_at DESC, p.id DESC)
            FROM (SELECT r.created_at, r.id, `+runSummaryProjection+` AS projection
                FROM task_runs r WHERE r.task_id = $1 ORDER BY r.created_at DESC, r.id DESC
                LIMIT $2 OFFSET $3) p), '[]'::jsonb)`, taskID, page.Limit, page.StartIndex).
		Scan(&exists, &result.TotalRecordCount, &raw)
	if err != nil {
		return RunSummaryPage{}, fmt.Errorf("list task runs: %w", err)
	}
	if !exists {
		return RunSummaryPage{}, ErrNotFound
	}
	if err := json.Unmarshal(raw, &result.Items); err != nil {
		return RunSummaryPage{}, fmt.Errorf("decode task runs: %w", err)
	}
	for index := range result.Items {
		normalizeRunSummary(&result.Items[index])
	}
	return result, nil
}

// ListActiveRuns provides a bounded page for an application-owned coordinator.
func (s *Store) ListActiveRuns(ctx context.Context, page Page) (RunPage, error) {
	page, err := normalizePage(page)
	if err != nil {
		return RunPage{}, err
	}
	result := RunPage{Items: []Run{}, StartIndex: page.StartIndex, Limit: page.Limit}
	var raw []byte
	err = s.pool.QueryRow(ctx, `SELECT
        (SELECT count(*) FROM task_runs WHERE state IN ('pending','running','stopping')),
        COALESCE((SELECT jsonb_agg(to_jsonb(p) - 'request_fingerprint' ORDER BY p.created_at, p.id)
            FROM (SELECT * FROM task_runs WHERE state IN ('pending','running','stopping')
                ORDER BY created_at, id LIMIT $1 OFFSET $2) p), '[]'::jsonb)`, pgx.QueryExecModeCacheStatement, page.Limit, page.StartIndex).
		Scan(&result.TotalRecordCount, &raw)
	if err != nil {
		return RunPage{}, fmt.Errorf("list active task runs: %w", err)
	}
	if err := json.Unmarshal(raw, &result.Items); err != nil {
		return RunPage{}, fmt.Errorf("decode active task runs: %w", err)
	}
	normalizeRuns(result.Items)
	return result, nil
}

func (s *Store) ListChildren(ctx context.Context, runID string, page Page) (ChildPage, error) {
	return s.listChildren(ctx, runID, page, false)
}

// Dispatch pages include every active worker, but not a seek child before its
// next eligible attempt. Administrative list pages still include that child.
func (s *Store) listDispatchableChildren(ctx context.Context, runID string, page Page) (ChildPage, error) {
	return s.listChildren(ctx, runID, page, true)
}

func (s *Store) listChildren(ctx context.Context, runID string, page Page, activeOnly bool) (ChildPage, error) {
	page, err := normalizePage(page)
	if err != nil {
		return ChildPage{}, err
	}
	result := ChildPage{Items: []Child{}, StartIndex: page.StartIndex, Limit: page.Limit}
	var exists bool
	var raw []byte
	// Split activeOnly into two static queries so PostgreSQL's generic prepared
	// statement plan keeps using task_run_children_dispatch_idx instead of
	// scanning every historical/completed child of the run. Dispatch paging uses
	// LIMIT + 1 rather than a full count(*) over every waiting child.
	query := `SELECT EXISTS(SELECT 1 FROM task_runs WHERE id = $1),
        (SELECT count(*) FROM task_run_children WHERE run_id = $1),
        COALESCE((SELECT jsonb_agg(to_jsonb(p) ORDER BY p.ordinal, p.id)
            FROM (SELECT * FROM task_run_children WHERE run_id = $1
                ORDER BY ordinal, id LIMIT $2 OFFSET $3) p), '[]'::jsonb)`
	limitArg := page.Limit
	if activeOnly {
		limitArg = page.Limit + 1
		query = `SELECT EXISTS(SELECT 1 FROM task_runs WHERE id = $1),
        0::bigint,
        COALESCE((SELECT jsonb_agg(to_jsonb(p) ORDER BY p.ordinal, p.id)
            FROM (SELECT * FROM task_run_children WHERE run_id = $1
                AND state IN ('waiting','queued','running') AND (seek_not_before IS NULL OR seek_not_before<=statement_timestamp())
                ORDER BY ordinal, id LIMIT $2 OFFSET $3) p), '[]'::jsonb)`
	}
	err = s.pool.QueryRow(ctx, query, runID, limitArg, page.StartIndex).
		Scan(&exists, &result.TotalRecordCount, &raw)
	if err != nil {
		return ChildPage{}, fmt.Errorf("list task children: %w", err)
	}
	if !exists {
		return ChildPage{}, ErrNotFound
	}
	if err := json.Unmarshal(raw, &result.Items); err != nil {
		return ChildPage{}, fmt.Errorf("decode task children: %w", err)
	}
	if activeOnly {
		if len(result.Items) > page.Limit {
			result.Items = result.Items[:page.Limit]
			result.TotalRecordCount = int64(page.StartIndex + page.Limit + 1)
		} else {
			result.TotalRecordCount = int64(page.StartIndex + len(result.Items))
		}
	}
	for index := range result.Items {
		normalizeChild(&result.Items[index])
	}
	return result, nil
}

type rowScanner interface{ Scan(...any) error }

func decodeRow(row rowScanner, value any) error {
	var raw []byte
	if err := row.Scan(&raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("read task resource: %w", err)
	}
	if err := json.Unmarshal(raw, value); err != nil {
		return fmt.Errorf("decode task resource: %w", err)
	}
	switch decoded := value.(type) {
	case *Definition:
		normalizeDefinition(decoded)
	case *DefinitionSummary:
		normalizeDefinitionSummary(decoded)
	case *Run:
		normalizeRun(decoded)
	case *RunSummary:
		normalizeRunSummary(decoded)
	case *Child:
		normalizeChild(decoded)
	}
	return nil
}

func utcPointer(value **time.Time) {
	if *value != nil {
		normalized := (*value).UTC()
		*value = &normalized
	}
}

func normalizeDefinition(value *Definition) {
	value.CreatedAt, value.UpdatedAt = value.CreatedAt.UTC(), value.UpdatedAt.UTC()
	value.Triggers = normalizeTriggers(value.Triggers)
	if value.CurrentRun != nil {
		normalizeRun(value.CurrentRun)
	}
	if value.LastRun != nil {
		normalizeRun(value.LastRun)
	}
}

func normalizeDefinitionSummary(value *DefinitionSummary) {
	value.CreatedAt, value.UpdatedAt = value.CreatedAt.UTC(), value.UpdatedAt.UTC()
	value.Triggers = normalizeTriggers(value.Triggers)
	if value.CurrentRun != nil {
		normalizeRunSummary(value.CurrentRun)
	}
	if value.LastRun != nil {
		normalizeRunSummary(value.LastRun)
	}
}

func normalizeTriggers(values []Trigger) []Trigger {
	if values == nil {
		return []Trigger{}
	}
	for index := range values {
		trigger := &values[index]
		trigger.CreatedAt, trigger.UpdatedAt = trigger.CreatedAt.UTC(), trigger.UpdatedAt.UTC()
		utcPointer(&trigger.AnchorAt)
		utcPointer(&trigger.NextFireAt)
		utcPointer(&trigger.LastDueAt)
		utcPointer(&trigger.RetiredAt)
	}
	return values
}

func normalizeRun(value *Run) {
	// Run decoding owns fresh selection storage, including nested definition
	// runs. Normalize its wire shape without crossing another copy boundary.
	if input := value.AnalysisInput; input != nil {
		if input.LibraryIDs == nil {
			input.LibraryIDs = []string{}
		}
		if input.ItemIDs == nil {
			input.ItemIDs = []string{}
		}
	}
	value.CreatedAt = value.CreatedAt.UTC()
	utcPointer(&value.ScheduledFor)
	utcPointer(&value.StartedAt)
	utcPointer(&value.DeadlineAt)
	utcPointer(&value.StopRequestedAt)
	utcPointer(&value.FinishedAt)
}

func normalizeRunSummary(value *RunSummary) {
	value.CreatedAt = value.CreatedAt.UTC()
	utcPointer(&value.ScheduledFor)
	utcPointer(&value.StartedAt)
	utcPointer(&value.DeadlineAt)
	utcPointer(&value.StopRequestedAt)
	utcPointer(&value.FinishedAt)
}

func normalizeRuns(values []Run) {
	for index := range values {
		normalizeRun(&values[index])
	}
}

func normalizeChild(value *Child) {
	value.CreatedAt = value.CreatedAt.UTC()
	utcPointer(&value.StartedAt)
	utcPointer(&value.FinishedAt)
	utcPointer(&value.SeekNotBefore)
}

// The explicit adapter changes only the query signature. It cannot expose a
// connection or replace the owned transaction's protected context.
type authorizationTx struct{ tx catalogowner.OwnedTx }

func (adapter authorizationTx) QueryRow(_ context.Context, statement string, args ...any) pgx.Row {
	return adapter.tx.QueryRow(statement, args...)
}

var _ identity.AuthorizationTx = authorizationTx{}

func checkActor(tx catalogowner.OwnedTx, actor Actor, lock bool) error {
	return identity.CheckAdministrator(context.Background(), authorizationTx{tx: tx}, actor.Principal, actor.Audience, lock)
}

func normalizePage(page Page) (Page, error) {
	if page.StartIndex < 0 || page.StartIndex > MaxStartIndex {
		return Page{}, &ValidationError{Fields: map[string]string{"StartIndex": "start index must be between 0 and 2147483647"}}
	}
	if page.Limit == 0 {
		page.Limit = DefaultPageLimit
	}
	if page.Limit < 1 || page.Limit > MaxPageLimit {
		return Page{}, &ValidationError{Fields: map[string]string{"Limit": "limit must be between 1 and 200"}}
	}
	return page, nil
}

func randomID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("create task identity: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}
