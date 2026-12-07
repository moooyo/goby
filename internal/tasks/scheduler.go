package tasks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/activity"
	"github.com/moooyo/goby/internal/catalogowner"
	"github.com/moooyo/goby/internal/library"
)

// Calendar misfires are counted exactly up to this bound. A longer range is
// suspended at its original next_fire_at, never approximated or silently lost.
const ScheduleCalendarMisfireLimit = 4096

var errCalendarMisfireLimit = errors.New("calendar misfire range exceeds the exact counting limit")

type scheduleDueRange struct {
	Count       int64
	First       time.Time
	Last        time.Time
	Penultimate time.Time
	Next        time.Time
}

// ScheduleClock lets a coordinator capture one database startup instant and
// reuse it for every initialization retry. The coordinator retains monotonic
// elapsed limits; publication also checks the persisted database deadline.
func (s *Store) ScheduleClock(ctx context.Context) (time.Time, error) {
	var now time.Time
	if err := s.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("read scheduler clock: %w", err)
	}
	if !supportedScheduleInstant(now) {
		return time.Time{}, ErrScheduleRange
	}
	return now.UTC(), nil
}

// InitializeSchedules follows scanner/run recovery. Timed rules skip every
// historical occurrence through the fixed startupAt, recording one exact range
// summary. Startup rules record a distinct event keyed by that same instant.
// Each rule commits independently; retries are safe after a partial pass.
func (s *Store) InitializeSchedules(ctx context.Context, startupAt time.Time) error {
	_, err := s.initializeSchedules(ctx, startupAt, analysisAdmissionBackoff{})
	return err
}

// A false result leaves the original startup instant in use for the next pass.
func (s *Store) initializeSchedules(ctx context.Context, startupAt time.Time, backoff analysisAdmissionBackoff) (bool, error) {
	startupAt, err := ceilScheduleTime(startupAt)
	if err != nil {
		return false, err
	}
	// Each active rule set is bounded by unique positions, not retained history.
	keys := s.scheduledExecutorKeys()
	rows, err := s.pool.Query(ctx, `SELECT t.id, d.key, t.task_id, t.kind FROM task_triggers t
        JOIN task_definitions d ON d.id = t.task_id
        WHERE d.key = ANY($1::text[]) AND d.enabled AND t.retired_at IS NULL
            AND t.calculation_error = '' AND t.created_at <= $2
        ORDER BY d.key, t.position, t.id LIMIT $3`, keys, startupAt, len(keys)*MaxTriggers)
	if err != nil {
		return false, fmt.Errorf("list startup task rules: %w", err)
	}
	type startupRule struct{ id, key, taskID, kind string }
	rules := make([]startupRule, 0, len(keys)*MaxTriggers)
	for rows.Next() {
		var rule startupRule
		if err := rows.Scan(&rule.id, &rule.key, &rule.taskID, &rule.kind); err != nil {
			rows.Close()
			return false, fmt.Errorf("read startup task rule: %w", err)
		}
		rules = append(rules, rule)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, fmt.Errorf("read startup task rules: %w", err)
	}
	deferred := []AnalysisDeferral{}
	blockedTasks := backoff.blockedStartupTasks()
	for _, rule := range rules {
		entry := AnalysisDeferral{TaskID: rule.taskID, TaskKey: rule.key, TriggerID: rule.id, Source: "startup"}
		if budget, blocked := blockedTasks[rule.taskID]; rule.kind == string(ScheduleStartup) && blocked {
			entry.BudgetExhausted = budget
			deferred, err = addAnalysisDeferral(deferred, entry)
		} else if cause := s.initializeSchedule(ctx, rule.id, rule.key, startupAt); cause != nil {
			found, ok := scheduledAnalysisDeferral(cause)
			if !ok {
				return false, cause
			}
			blockedTasks[found.TaskID] = found.BudgetExhausted
			deferred, err = backoff.deferOccurrence(deferred, found)
			if err == nil && yieldAfterAnalysisBudget(ctx, deferred) {
				return false, analysisDeferralResult(deferred)
			}
		}
		if err != nil {
			return false, err
		}
	}
	return true, analysisDeferralResult(deferred)
}

func (s *Store) initializeSchedule(ctx context.Context, id, key string, startupAt time.Time) error {
	return s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		definition, err := s.lockScheduledDefinition(tx, key)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var trigger Trigger
		err = decodeRow(tx.QueryRow(`SELECT to_jsonb(t) FROM task_triggers t
            WHERE id = $1 AND task_id = $2 AND retired_at IS NULL
                AND calculation_error = '' AND created_at <= $3 FOR UPDATE`, id, definition.ID, startupAt), &trigger)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if trigger.Kind == string(ScheduleSystemEvent) {
			return nil
		}
		if trigger.Kind == string(ScheduleStartup) {
			if err := ValidateSchedule(triggerScheduleRule(trigger)); err != nil {
				return pauseSchedule(tx, trigger.ID, err)
			}
			if _, err := s.admitScheduledOccurrence(tx, definition, trigger, startupAt, "startup", nil); err != nil {
				return deferAnalysisBudget(err, definition, trigger, "startup")
			}
			_, err := tx.Exec(`UPDATE task_triggers SET last_due_at = $2, updated_at = clock_timestamp() WHERE id = $1`, trigger.ID, startupAt)
			return err
		}
		if trigger.NextFireAt == nil {
			return pauseSchedule(tx, trigger.ID, invalidSchedule("timed trigger has no next occurrence"))
		}
		if trigger.NextFireAt.After(startupAt) {
			return nil
		}
		due, err := summarizeScheduleDue(triggerScheduleRule(trigger), *trigger.NextFireAt, startupAt)
		if err != nil {
			return pauseSchedule(tx, trigger.ID, err)
		}
		if err := recordMissedOccurrences(tx, trigger, due.First, due.Last, due.Count); err != nil {
			return err
		}
		return advanceSchedule(tx, trigger.ID, due)
	})
}

// DispatchDue processes a bounded number of rules using a fresh database clock
// per transaction. Delayed normal dispatch coalesces to its latest due instant:
// older occurrences become one exact missed summary, then the latest is either
// admitted or linked to an overlapping active run. The boolean reports any
// processed rule, including one suspended for a calculation error; it does not
// promise another due rule or a newly admitted run.
func (s *Store) DispatchDue(ctx context.Context, limit int) (bool, error) {
	return s.dispatchDue(ctx, limit, analysisAdmissionBackoff{})
}

func (s *Store) dispatchDue(ctx context.Context, limit int, backoff analysisAdmissionBackoff) (bool, error) {
	if limit == 0 {
		limit = DefaultPageLimit
	}
	if limit < 1 || limit > MaxPageLimit {
		return false, &ValidationError{Fields: map[string]string{"Limit": "dispatch limit must be between 1 and 200"}}
	}
	return dispatchSchedulePass(ctx, limit, len(analysisSelectionTaskKeys), backoff, s.dispatchOneSchedule)
}

func (s *Store) dispatchOneSchedule(ctx context.Context, excluded ...string) (bool, error) {
	// This pool read is only an idle hint. Concurrent edits or dispatchers can
	// change it; the owned transaction still selects and validates current work.
	var available bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_triggers t
        JOIN task_definitions d ON d.id = t.task_id
        WHERE d.key = ANY($1::text[]) AND d.enabled
            AND NOT (t.task_id = ANY(COALESCE($2::text[], '{}'::text[])))
            AND t.retired_at IS NULL AND t.calculation_error = ''
            AND t.kind <> 'startup' AND t.next_fire_at <= statement_timestamp())`,
		pgx.QueryExecModeCacheStatement, s.scheduledExecutorKeys(), excluded).Scan(&available); err != nil {
		return false, fmt.Errorf("check due task schedules: %w", err)
	}
	if !available {
		return false, nil
	}
	processed := false
	err := s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		// Lock every supported definition in the same fixed order as Reconcile,
		// before locking any trigger or run. Selecting across their due rules
		// prevents one definition from starving the other when limit is one.
		definitions := make(map[string]Definition, 2)
		ids := make([]string, 0, 2)
		for _, key := range s.scheduledExecutorKeys() {
			definition, err := s.lockScheduledDefinition(tx, key)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if slices.Contains(excluded, definition.ID) {
				continue
			}
			definitions[definition.ID] = definition
			ids = append(ids, definition.ID)
		}
		if len(ids) == 0 {
			return nil
		}
		var now time.Time
		if err := tx.QueryRow(`SELECT clock_timestamp()`).Scan(&now); err != nil {
			return fmt.Errorf("read dispatch clock: %w", err)
		}
		now = now.UTC()
		var trigger Trigger
		err := decodeRow(tx.QueryRow(`SELECT to_jsonb(t) FROM task_triggers t
            WHERE task_id = ANY($1::text[]) AND retired_at IS NULL AND calculation_error = ''
                AND kind <> 'startup' AND next_fire_at <= $2
            ORDER BY next_fire_at, position, id LIMIT 1 FOR UPDATE`, ids, now), &trigger)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		definition, exists := definitions[trigger.TaskID]
		if !exists {
			return ErrInconsistent
		}
		processed = true
		due, err := summarizeScheduleDue(triggerScheduleRule(trigger), *trigger.NextFireAt, now)
		if err != nil {
			return pauseSchedule(tx, trigger.ID, err)
		}
		if skipEmpty, skipErr := s.shouldSkipEmptyScheduledRun(tx, definition.Key); skipErr != nil {
			return skipErr
		} else if skipEmpty {
			return advanceSchedule(tx, trigger.ID, due)
		}
		if due.Count > 1 {
			if err := recordMissedOccurrences(tx, trigger, due.First, due.Penultimate, due.Count-1); err != nil {
				return err
			}
		}
		if _, err := s.admitScheduledOccurrence(tx, definition, trigger, due.Last, "schedule", nil); err != nil {
			return deferAnalysisBudget(err, definition, trigger, "schedule")
		}
		return advanceSchedule(tx, trigger.ID, due)
	})
	if err != nil {
		return false, err
	}
	return processed, nil
}

// shouldSkipEmptyScheduledRun avoids writing empty task_runs, task_occurrences,
// and activity_entries rows on periodic 15m/1h scan-ingest recovery ticks when
// the backing queue has no due work. Unavailable executors still admit normally
// so unavailability stays visible, and system-event/startup/manual triggers are
// unaffected.
func (s *Store) shouldSkipEmptyScheduledRun(tx catalogowner.OwnedTx, key string) (bool, error) {
	var query string
	switch key {
	case library.TaskLocalMetadataIngestKey:
		query = `SELECT EXISTS(SELECT 1 FROM local_metadata_ingest WHERE import_nfo AND nfo_retry_at<=clock_timestamp())`
	case library.TaskLocalArtworkIngestKey:
		query = `SELECT EXISTS(SELECT 1 FROM local_metadata_ingest WHERE import_images AND images_retry_at<=clock_timestamp())`
	case library.TaskOnlineMetadataIngestKey:
		query = `SELECT EXISTS(SELECT 1 FROM local_metadata_ingest WHERE enrich_online AND NOT import_nfo)`
	case library.TaskVideoSeekIngestKey:
		query = `SELECT EXISTS(SELECT 1 FROM video_seek_ingest WHERE indexes IS NULL AND retry_at<=clock_timestamp())
			OR EXISTS(SELECT 1 FROM audio_timing_ingest WHERE completed_at IS NULL AND retry_at<=clock_timestamp())`
	case library.TaskDolbyVisionVerificationKey:
		query = `SELECT EXISTS(SELECT 1 FROM dolby_vision_verifications WHERE evidence IS NULL AND retry_at<=clock_timestamp())`
	case library.TaskNFORecoveryKey:
		query = `SELECT EXISTS(SELECT 1 FROM local_nfo_recovery_work WHERE status IN ('pending','verify_outcome') AND retry_at<=clock_timestamp())`
	default:
		return false, nil
	}
	entry, ok := s.executors.lookup(key)
	if !ok || !entry.Executor.Available() {
		return false, nil
	}
	var hasDue bool
	if err := tx.QueryRow(query).Scan(&hasDue); err != nil {
		return false, err
	}
	return !hasDue, nil
}

// NextDue excludes suspended calculations while retaining their stored recovery
// positions. Startup is an event, and can never become a timed wakeup here.
func (s *Store) NextDue(ctx context.Context) (*time.Time, error) {
	return s.nextEligibleDue(ctx, nil)
}

type idlePollSnapshot struct {
	hasDue    bool
	hasEvent  bool
	nextDue   *time.Time
	hasActive bool
}

// idlePollSnapshot combines the four steady-state idle checks (due schedules,
// pending system events, next fire timestamp, and active runs) into one
// statement-cached pooled query so an idle coordinator avoids four separate
// round-trips per wakeup.
func (s *Store) idlePollSnapshot(ctx context.Context, excluded []string) (idlePollSnapshot, error) {
	var snap idlePollSnapshot
	err := s.pool.QueryRow(ctx, `SELECT
		EXISTS(SELECT 1 FROM task_triggers t
			JOIN task_definitions d ON d.id = t.task_id
			WHERE d.key = ANY($1::text[]) AND d.enabled
				AND NOT (t.task_id = ANY(COALESCE($2::text[], '{}'::text[])))
				AND t.retired_at IS NULL AND t.calculation_error = ''
				AND t.kind <> 'startup' AND t.next_fire_at <= statement_timestamp()),
		EXISTS(SELECT 1 FROM task_triggers t
			JOIN task_definitions d ON d.id = t.task_id
			JOIN task_system_events e ON e.name = t.system_event
			WHERE d.key = ANY($1::text[]) AND d.enabled
				AND NOT (t.task_id = ANY(COALESCE($2::text[], '{}'::text[])))
				AND t.kind = 'system_event' AND t.retired_at IS NULL
				AND t.calculation_error = '' AND t.last_event_sequence < e.sequence),
		(SELECT min(t.next_fire_at) FROM task_triggers t
			JOIN task_definitions d ON d.id = t.task_id
			WHERE d.key = ANY($1::text[]) AND d.enabled AND t.retired_at IS NULL
				AND NOT (t.task_id = ANY(COALESCE($2::text[], '{}'::text[])))
				AND t.calculation_error = '' AND t.kind <> 'startup'),
		EXISTS(SELECT 1 FROM task_runs WHERE state IN ('pending','running','stopping'))`,
		pgx.QueryExecModeCacheStatement, s.scheduledExecutorKeys(), excluded).
		Scan(&snap.hasDue, &snap.hasEvent, &snap.nextDue, &snap.hasActive)
	if err != nil {
		return idlePollSnapshot{}, fmt.Errorf("poll idle task coordinator state: %w", err)
	}
	utcPointer(&snap.nextDue)
	return snap, nil
}

func (s *Store) nextEligibleDue(ctx context.Context, excluded []string) (*time.Time, error) {
	var next *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT min(t.next_fire_at) FROM task_triggers t
        JOIN task_definitions d ON d.id = t.task_id
        WHERE d.key = ANY($1::text[]) AND d.enabled AND t.retired_at IS NULL
            AND NOT (t.task_id = ANY(COALESCE($2::text[], '{}'::text[])))
            AND t.calculation_error = '' AND t.kind <> 'startup'`, pgx.QueryExecModeCacheStatement, s.scheduledExecutorKeys(), excluded).Scan(&next); err != nil {
		return nil, fmt.Errorf("read next task occurrence: %w", err)
	}
	utcPointer(&next)
	return next, nil
}

func (s *Store) lockScheduledDefinition(tx catalogowner.OwnedTx, key string) (Definition, error) {
	if _, supported := library.TaskScanOptions(key); !supported {
		if entry, exists := s.executors.lookup(key); !exists || entry.AutomaticDisabled {
			return Definition{}, ErrNotFound
		}
	}
	var definition Definition
	err := decodeRow(tx.QueryRow(`SELECT to_jsonb(d) FROM task_definitions d
        WHERE key = $1 AND enabled FOR UPDATE`, key), &definition)
	return definition, err
}

// The persisted due is the ceiling of an exact occurrence. Subtracting one
// microsecond recovers its exclusive predecessor without losing 100 ns ticks.
// Intervals are at least one second, so this cannot merge legal occurrences.
func summarizeScheduleDue(rule ScheduleRule, storedNext, through time.Time) (scheduleDueRange, error) {
	var result scheduleDueRange
	storedNext, through = storedNext.UTC(), through.UTC()
	if storedNext.Nanosecond()%1000 != 0 || !supportedScheduleInstant(storedNext) ||
		!supportedScheduleInstant(through) || through.Before(storedNext) {
		return result, invalidSchedule("persisted due range is invalid")
	}
	prepared, err := prepareSchedule(rule)
	if err != nil {
		return result, err
	}
	cursor := storedNext.Add(-time.Microsecond)
	if prepared.kind == ScheduleInterval {
		summary, err := MissedIntervals(rule, cursor, through)
		if err != nil {
			return result, err
		}
		result.Count, result.First, result.Last, result.Next = summary.Count, summary.FirstDue, summary.LastDue, summary.Next
		if result.Count > 1 {
			result.Penultimate = result.Last.Add(-prepared.interval)
		}
	} else {
		due, err := nextSchedule(prepared, cursor)
		if err != nil {
			return result, err
		}
		result.First = due
		for !due.After(through) {
			if result.Count == ScheduleCalendarMisfireLimit {
				return scheduleDueRange{}, errCalendarMisfireLimit
			}
			result.Count++
			result.Penultimate, result.Last = result.Last, due
			due, err = nextSchedule(prepared, due)
			if err != nil {
				return scheduleDueRange{}, err
			}
		}
		result.Next = due
	}
	if result.Count < 1 {
		return scheduleDueRange{}, invalidSchedule("persisted due has no corresponding occurrence")
	}
	for _, value := range []*time.Time{&result.First, &result.Last, &result.Next} {
		*value, err = ceilScheduleTime(*value)
		if err != nil {
			return scheduleDueRange{}, err
		}
	}
	if result.Count > 1 {
		result.Penultimate, err = ceilScheduleTime(result.Penultimate)
		if err != nil {
			return scheduleDueRange{}, err
		}
	}
	if !result.First.Equal(storedNext) || !result.Next.After(through) {
		return scheduleDueRange{}, invalidSchedule("persisted due is not on the immutable schedule")
	}
	return result, nil
}

func pauseSchedule(tx catalogowner.OwnedTx, id string, cause error) error {
	code := "invalid_schedule"
	switch {
	case errors.Is(cause, errCalendarMisfireLimit):
		code = "calendar_misfire_limit"
	case errors.Is(cause, ErrScheduleRange):
		code = "schedule_range"
	case errors.Is(cause, ErrScheduleSearchLimit):
		code = "calendar_search_limit"
	}
	// Do not clear or advance next_fire_at/last_due_at. Replacement can reset
	// the error explicitly while the original recovery position stays visible.
	if _, err := tx.Exec(`UPDATE task_triggers SET calculation_error = $2,
        updated_at = clock_timestamp() WHERE id = $1`, id, code); err != nil {
		return fmt.Errorf("suspend task schedule calculation: %w", err)
	}
	return nil
}

func advanceSchedule(tx catalogowner.OwnedTx, id string, due scheduleDueRange) error {
	if _, err := tx.Exec(`UPDATE task_triggers SET next_fire_at = $2,
        last_due_at = $3, updated_at = clock_timestamp() WHERE id = $1`, id, due.Next, due.Last); err != nil {
		return fmt.Errorf("advance task schedule: %w", err)
	}
	return nil
}

func recordMissedOccurrences(tx catalogowner.OwnedTx, trigger Trigger, first, last time.Time, count int64) error {
	if count < 1 || last.Before(first) {
		return ErrInconsistent
	}
	id, err := randomID()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO task_occurrences
        (id,task_id,trigger_id,schedule_revision,due_at,last_due_at,occurrence_count,disposition)
        VALUES ($1,$2,$3,$4,$5,$6,$7,'missed')`, id, trigger.TaskID,
		trigger.ID, trigger.ScheduleRevision, first, last, count); err != nil {
		return fmt.Errorf("record missed task occurrences: %w", err)
	}
	return nil
}

type scheduledOccurrenceReceipt struct {
	RunID            *string
	Disposition      string
	ConsumedSequence int64
}

// The caller holds the definition and trigger locks, in that order. Admission,
// occurrence identity, library snapshot, and rule advancement share its fenced
// transaction; no public Start call can open a second owner transaction.
func (s *Store) admitScheduledOccurrence(tx catalogowner.OwnedTx, definition Definition, trigger Trigger, due time.Time, source string, scope *systemEventScope) (scheduledOccurrenceReceipt, error) {
	var receipt scheduledOccurrenceReceipt
	err := tx.QueryRow(`SELECT run_id,disposition FROM task_occurrences
        WHERE trigger_id = $1 AND schedule_revision = $2 AND due_at = $3`,
		trigger.ID, trigger.ScheduleRevision, due).Scan(&receipt.RunID, &receipt.Disposition)
	if err == nil {
		// Startup retries must not create a second run after the first one has
		// already completed (including an empty-library run).
		return receipt, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return scheduledOccurrenceReceipt{}, fmt.Errorf("read task occurrence receipt: %w", err)
	}
	input, err := normalizedTaskAnalysis(definition.Key, nil)
	if err != nil {
		return scheduledOccurrenceReceipt{}, err
	}
	binding, selectedLibraries, consumedSequence, err := s.prepareAnalysisAdmission(tx, definition.Key, source, input, nil, scope)
	if err != nil {
		return scheduledOccurrenceReceipt{}, err
	}
	var runID string
	var activeRaw []byte
	if isAnalysisTask(definition.Key) && source != "system_event" {
		err = tx.QueryRow(`SELECT id,to_jsonb(r) - 'request_fingerprint' FROM task_runs r WHERE task_id = $1
        AND state IN ('pending','running','stopping') FOR UPDATE`, definition.ID).Scan(&runID, &activeRaw)
	} else {
		err = tx.QueryRow(`SELECT id FROM task_runs WHERE task_id = $1
        AND state IN ('pending','running','stopping') FOR UPDATE`, definition.ID).Scan(&runID)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return scheduledOccurrenceReceipt{}, fmt.Errorf("read overlapping scheduled run: %w", err)
	}
	disposition := "overlap"
	if runID != "" && source == "system_event" && preservesOverlappingSystemEvent(definition.Key) {
		// Keep the event unconsumed until a fresh child snapshot can include
		// late requests, including a library absent from the active run.
		return scheduledOccurrenceReceipt{}, &analysisAdmissionDeferred{AnalysisDeferral: AnalysisDeferral{TaskID: definition.ID, TaskKey: definition.Key, TriggerID: trigger.ID, Source: source}}
	}
	if runID != "" && isAnalysisTask(definition.Key) {
		active, err := decodeRunData(activeRaw)
		if err != nil {
			return scheduledOccurrenceReceipt{}, err
		}
		if !sameAnalysisInput(active.AnalysisInput, input) || active.AnalysisConfigFingerprint != binding.ConfigurationFingerprint {
			// Retain this due occurrence for a later bounded scheduler retry;
			// never claim that a differently scoped run consumed it.
			return scheduledOccurrenceReceipt{}, &analysisAdmissionDeferred{AnalysisDeferral: AnalysisDeferral{TaskID: definition.ID, TaskKey: definition.Key, TriggerID: trigger.ID, Source: source}}
		}
	}
	if runID == "" {
		disposition = "admitted"
		runID, err = randomID()
		if err != nil {
			return scheduledOccurrenceReceipt{}, err
		}
		actorKind := ""
		if _, generic := s.executors.lookup(definition.Key); generic {
			actorKind = "system"
		}
		if _, err := tx.Exec(`INSERT INTO task_runs
            (id,task_id,state,source,task_key,task_emby_key,task_name,
			 actor_kind,analysis_input,analysis_config_fingerprint,
             trigger_id,trigger_revision,scheduled_for,max_runtime_ticks)
            VALUES ($1,$2,'pending',$3,$4,$5,$6,$11,$12,$13,$7,$8,$9,$10)`, runID, definition.ID,
			source, definition.Key, definition.EmbyKey, definition.Name, trigger.ID,
			trigger.ScheduleRevision, due, trigger.MaxRuntimeTicks, actorKind, analysisDatabaseInput(input), binding.ConfigurationFingerprint); err != nil {
			return scheduledOccurrenceReceipt{}, fmt.Errorf("admit scheduled task run: %w", err)
		}
		childCount, err := s.bindAnalysisChildren(tx, runID, definition.Key, input, binding, selectedLibraries, scope)
		if err != nil {
			return scheduledOccurrenceReceipt{}, fmt.Errorf("snapshot scheduled task libraries: %w", err)
		}
		var run Run
		if err := decodeRow(tx.QueryRow(`UPDATE task_runs SET total_children = $2 WHERE id = $1
            RETURNING to_jsonb(task_runs) - 'request_fingerprint'`, runID, childCount), &run); err != nil {
			return scheduledOccurrenceReceipt{}, fmt.Errorf("record scheduled task child count: %w", err)
		}
		if err := recordTaskActivity(tx, nil, activity.ActionTaskAdmitted, runID,
			trigger.ScheduleRevision, childCount, ""); err != nil {
			return scheduledOccurrenceReceipt{}, err
		}
		if _, err := refreshLockedRun(tx, run); err != nil {
			return scheduledOccurrenceReceipt{}, err
		}
	}
	id, err := randomID()
	if err != nil {
		return scheduledOccurrenceReceipt{}, err
	}
	if _, err := tx.Exec(`INSERT INTO task_occurrences
        (id,task_id,trigger_id,schedule_revision,due_at,disposition,run_id)
        VALUES ($1,$2,$3,$4,$5,$6,$7)`, id, definition.ID, trigger.ID, trigger.ScheduleRevision,
		due, disposition, runID); err != nil {
		return scheduledOccurrenceReceipt{}, fmt.Errorf("record scheduled task admission: %w", err)
	}
	return scheduledOccurrenceReceipt{RunID: &runID, Disposition: disposition, ConsumedSequence: consumedSequence}, nil
}
