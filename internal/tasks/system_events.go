package tasks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/catalogowner"
	"github.com/moooyo/goby/internal/systemevents"
)

type systemEventScope struct {
	scoped        bool
	eventName     string
	afterSequence int64
	upToSequence  int64
}

func resolveSystemEventScope(tx catalogowner.OwnedTx, eventName string, afterSequence, sequence int64) (systemEventScope, error) {
	var globalSequence, scopedSequence int64
	err := tx.QueryRow(`SELECT global_sequence, scoped_sequence
		FROM task_event_scope_cursors WHERE event_name=$1`, eventName).Scan(&globalSequence, &scopedSequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return systemEventScope{scoped: false}, nil
	}
	if err != nil {
		return systemEventScope{}, err
	}
	if globalSequence > afterSequence || scopedSequence < sequence {
		// Preserve full-library scope whenever an unscoped/global signal or direct
		// sequence update occurred in (afterSequence, sequence].
		return systemEventScope{scoped: false}, nil
	}
	return systemEventScope{
		scoped:        true,
		eventName:     eventName,
		afterSequence: afterSequence,
		upToSequence:  sequence,
	}, nil
}

func loadScopedLibraryIDs(tx catalogowner.OwnedTx, scope *systemEventScope) ([]string, error) {
	if scope == nil || !scope.scoped {
		return nil, nil
	}
	rows, err := tx.Query(`SELECT library_id FROM task_event_library_scopes
		WHERE event_name=$1 AND event_sequence>$2 AND event_sequence<=$3
		ORDER BY library_id`, scope.eventName, scope.afterSequence, scope.upToSequence)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// InitializeSystemEvents is retried with the same captured lifecycle clock.
// Ordinary catalog/settings events were recorded in their source transaction;
// startup is the sole event created by the task manager itself.
func (s *Store) InitializeSystemEvents(ctx context.Context, startupAt time.Time) error {
	if !supportedScheduleInstant(startupAt) || startupAt.IsZero() {
		return ErrInvalidInput
	}
	return s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		return systemevents.RecordStartup(tx.Exec, startupAt.UTC().Format(time.RFC3339Nano))
	})
}

// DispatchSystemEvents consumes a bounded number of trigger ranges. The signal
// is never deleted: independent rules have independent durable cursors. A
// callback loss, process crash, or retry cannot lose or execute a range twice.
func (s *Store) DispatchSystemEvents(ctx context.Context, limit int) (bool, error) {
	return s.dispatchSystemEvents(ctx, limit, analysisAdmissionBackoff{})
}

func (s *Store) dispatchSystemEvents(ctx context.Context, limit int, backoff analysisAdmissionBackoff) (bool, error) {
	if limit < 1 || limit > MaxPageLimit {
		return false, ErrInvalidInput
	}
	return dispatchSchedulePass(ctx, limit, maxSystemEventDeferrals, backoff, s.dispatchSystemEvent)
}

func (s *Store) dispatchSystemEvent(ctx context.Context, excluded ...string) (bool, error) {
	// An idle poll must not occupy the catalog owner. This hint carries no
	// trigger or event state into the authoritative transaction below.
	var available bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_triggers t
        JOIN task_definitions d ON d.id = t.task_id
        JOIN task_system_events e ON e.name = t.system_event
        WHERE d.key = ANY($1::text[]) AND d.enabled
            AND NOT (t.task_id = ANY(COALESCE($2::text[], '{}'::text[])))
            AND t.kind = 'system_event' AND t.retired_at IS NULL
            AND t.calculation_error = '' AND t.last_event_sequence < e.sequence)`,
		pgx.QueryExecModeCacheStatement, s.scheduledExecutorKeys(), excluded).Scan(&available); err != nil {
		return false, fmt.Errorf("check pending task system events: %w", err)
	}
	if !available {
		return false, nil
	}
	processed := false
	err := s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		definitions := make(map[string]Definition)
		ids := make([]string, 0)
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
		var trigger Trigger
		err := decodeRow(tx.QueryRow(`SELECT to_jsonb(t) FROM task_triggers t
            JOIN task_system_events e ON e.name=t.system_event
            WHERE t.task_id=ANY($1::text[]) AND t.kind='system_event'
                AND t.retired_at IS NULL AND t.calculation_error=''
                AND t.last_event_sequence < e.sequence
            ORDER BY e.occurred_at,t.created_at,t.id LIMIT 1 FOR UPDATE OF t`, ids), &trigger)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ValidateSchedule(triggerScheduleRule(trigger)); err != nil {
			return pauseSchedule(tx, trigger.ID, err)
		}
		var sequence int64
		var occurred time.Time
		if err := tx.QueryRow(`SELECT sequence,occurred_at FROM task_system_events WHERE name=$1`, *trigger.SystemEvent).Scan(&sequence, &occurred); err != nil {
			return err
		}
		if sequence <= trigger.LastEventSequence {
			return ErrInconsistent
		}
		scope, err := resolveSystemEventScope(tx, *trigger.SystemEvent, trigger.LastEventSequence, sequence)
		if err != nil {
			return err
		}
		// Occurrence identity is microsecond-precise. Preserve the actual source
		// clock separately while avoiding a collision from same-tick commits.
		due := occurred.UTC()
		if trigger.LastDueAt != nil && !due.After(*trigger.LastDueAt) {
			due = trigger.LastDueAt.Add(time.Microsecond)
		}
		receipt, err := s.admitScheduledOccurrence(tx, definitions[trigger.TaskID], trigger, due, "system_event", &scope)
		if err != nil {
			return deferAnalysisBudget(err, definitions[trigger.TaskID], trigger, "system_event")
		}
		if receipt.RunID == nil || (receipt.Disposition != "admitted" && receipt.Disposition != "overlap") {
			return ErrInconsistent
		}
		consumedSequence := sequence
		if receipt.ConsumedSequence > trigger.LastEventSequence && receipt.ConsumedSequence < consumedSequence {
			consumedSequence = receipt.ConsumedSequence
		}
		if _, err := tx.Exec(`INSERT INTO task_system_event_receipts
            (trigger_id,task_id,schedule_revision,system_event,first_sequence,last_sequence,occurred_at,run_id,disposition)
            VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, trigger.ID, trigger.TaskID, trigger.ScheduleRevision,
			*trigger.SystemEvent, trigger.LastEventSequence+1, consumedSequence, occurred, *receipt.RunID, receipt.Disposition); err != nil {
			return fmt.Errorf("record task event range: %w", err)
		}
		if _, err := tx.Exec(`UPDATE task_triggers SET last_event_sequence=$2,last_due_at=$3,
            updated_at=clock_timestamp() WHERE id=$1`, trigger.ID, consumedSequence, due); err != nil {
			return err
		}
		processed = true
		return nil
	})
	return processed, err
}
