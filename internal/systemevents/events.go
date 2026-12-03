// Package systemevents records bounded, committed task signals. It contains no
// transport or task-execution dependency and accepts only trusted transactions.
package systemevents

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgconn"
)

type Event string

const (
	ServerStarted                        Event = "ServerStarted"
	LibraryChanged                       Event = "LibraryChanged"
	ConfigurationChanged                 Event = "ConfigurationChanged"
	IntroAnalysisRequested               Event = "IntroAnalysisRequested"
	PreviewGenerationRequested           Event = "PreviewGenerationRequested"
	BackgroundPreviewGenerationRequested Event = "BackgroundPreviewGenerationRequested"
	AudioWaveformGenerationRequested     Event = "AudioWaveformGenerationRequested"
	CreditsAnalysisRequested             Event = "CreditsAnalysisRequested"
	SubtitleTimelineGenerationRequested  Event = "SubtitleTimelineGenerationRequested"
	OnlineImagesRequested                Event = "OnlineImagesRequested"
	LocalMetadataIngestRequested         Event = "LocalMetadataIngestRequested"
	OnlineMetadataIngestRequested        Event = "OnlineMetadataIngestRequested"
	VideoSeekIngestRequested             Event = "VideoSeekIngestRequested"
	DolbyVisionVerificationRequested     Event = "DolbyVisionVerificationRequested"
	NFORecoveryRequested                 Event = "NFORecoveryRequested"
)

func Valid(event Event) bool {
	switch event {
	case ServerStarted, LibraryChanged, ConfigurationChanged, IntroAnalysisRequested, PreviewGenerationRequested,
		BackgroundPreviewGenerationRequested, AudioWaveformGenerationRequested, CreditsAnalysisRequested,
		SubtitleTimelineGenerationRequested, OnlineImagesRequested, LocalMetadataIngestRequested,
		OnlineMetadataIngestRequested, VideoSeekIngestRequested, DolbyVisionVerificationRequested, NFORecoveryRequested:
		return true
	default:
		return false
	}
}

type Exec func(string, ...any) (pgconn.CommandTag, error)

// Record changes only one of the durable counters. Because scoped_sequence is
// not advanced, consumers treat this sequence (and any range containing it) as
// globally scoped across all eligible libraries. Rollback rolls back the signal
// together with its source mutation.
func Record(exec Exec, event Event) error {
	if !Valid(event) || event == ServerStarted {
		return fmt.Errorf("invalid committed system event")
	}
	tag, err := exec(`UPDATE task_system_events SET sequence=sequence+1,
        occurred_at=clock_timestamp() WHERE name=$1`, string(event))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("system event counter is missing")
	}
	return nil
}

// RecordForLibrary advances the durable event counter and records libraryID as
// dirty at that exact sequence in a single statement without widening global
// scope to unrelated libraries. Any prior unscoped increments remain preserved
// via task_event_scope_cursors.global_sequence.
func RecordForLibrary(exec Exec, event Event, libraryID string) error {
	if !Valid(event) || event == ServerStarted || libraryID == "" {
		return fmt.Errorf("invalid library-scoped system event")
	}
	tag, err := exec(`WITH updated AS (
            UPDATE task_system_events SET sequence=sequence+1,
                occurred_at=clock_timestamp() WHERE name=$1
            RETURNING name, sequence - 1 AS base_sequence, sequence, occurred_at
        ),
        cursor AS (
            INSERT INTO task_event_scope_cursors (event_name, global_sequence, scoped_sequence, updated_at)
            SELECT name, base_sequence, sequence, occurred_at FROM updated
            ON CONFLICT (event_name) DO UPDATE
            SET global_sequence = CASE
                    WHEN task_event_scope_cursors.scoped_sequence < EXCLUDED.global_sequence
                    THEN GREATEST(task_event_scope_cursors.global_sequence, EXCLUDED.global_sequence)
                    ELSE task_event_scope_cursors.global_sequence
                END,
                scoped_sequence = EXCLUDED.scoped_sequence,
                updated_at = EXCLUDED.updated_at
        ),
        scope AS (
            INSERT INTO task_event_library_scopes (event_name, library_id, event_sequence, updated_at)
            SELECT updated.name, existing.id, updated.sequence, updated.occurred_at
            FROM updated JOIN libraries existing ON existing.id=$2
            ON CONFLICT (event_name, library_id) DO UPDATE
            SET event_sequence=EXCLUDED.event_sequence, updated_at=EXCLUDED.updated_at
        )
        SELECT name FROM updated`,
		string(event), libraryID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("system event counter is missing")
	}
	return nil
}

// RecordForLibraries marks each distinct non-empty library ID dirty at its own
// monotonic sequence so bounded multi-batch dispatch can partition large dirty
// sets cleanly across receipts without losing or repeating libraries.
func RecordForLibraries(exec Exec, event Event, libraryIDs []string) error {
	if !Valid(event) || event == ServerStarted {
		return fmt.Errorf("invalid library-scoped system event")
	}
	unique := make([]string, 0, len(libraryIDs))
	for _, id := range libraryIDs {
		if id != "" {
			unique = append(unique, id)
		}
	}
	slices.Sort(unique)
	unique = slices.Compact(unique)
	if len(unique) == 0 {
		return Record(exec, event)
	}
	if len(unique) == 1 {
		return RecordForLibrary(exec, event, unique[0])
	}
	delta := int64(len(unique))
	tag, err := exec(`WITH updated AS (
            UPDATE task_system_events SET sequence=sequence+$2,
                occurred_at=clock_timestamp() WHERE name=$1
            RETURNING name, sequence - $2::bigint AS base_sequence, sequence, occurred_at
        ),
        cursor AS (
            INSERT INTO task_event_scope_cursors (event_name, global_sequence, scoped_sequence, updated_at)
            SELECT name, base_sequence, sequence, occurred_at FROM updated
            ON CONFLICT (event_name) DO UPDATE
            SET global_sequence = CASE
                    WHEN task_event_scope_cursors.scoped_sequence < EXCLUDED.global_sequence
                    THEN GREATEST(task_event_scope_cursors.global_sequence, EXCLUDED.global_sequence)
                    ELSE task_event_scope_cursors.global_sequence
                END,
                scoped_sequence = EXCLUDED.scoped_sequence,
                updated_at = EXCLUDED.updated_at
        ),
        targets AS (
            SELECT lib.id, lib.ordinal
            FROM unnest($3::text[]) WITH ORDINALITY AS lib(id, ordinal)
            JOIN libraries existing ON existing.id = lib.id
        ),
        scope AS (
            INSERT INTO task_event_library_scopes (event_name, library_id, event_sequence, updated_at)
            SELECT updated.name, targets.id, updated.base_sequence + targets.ordinal, updated.occurred_at
            FROM updated CROSS JOIN targets
            ON CONFLICT (event_name, library_id) DO UPDATE
            SET event_sequence=EXCLUDED.event_sequence, updated_at=EXCLUDED.updated_at
        )
        SELECT name FROM updated`,
		string(event), delta, unique)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("system event counter is missing")
	}
	return nil
}

// RecordStartup binds retries to the manager's fixed startup clock. The last
// lifecycle identity is enough because catalog ownership permits one manager.
func RecordStartup(exec Exec, identity string) error {
	if identity == "" || len(identity) > 128 {
		return fmt.Errorf("invalid startup identity")
	}
	tag, err := exec(`WITH changed AS (UPDATE task_system_events SET sequence=sequence+1,
        occurred_at=clock_timestamp(), lifecycle_key=$1
        WHERE name='ServerStarted' AND lifecycle_key<>$1 RETURNING name)
        SELECT name FROM task_system_events WHERE name='ServerStarted'`, identity)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("startup event counter is missing")
	}
	return nil
}

type derivedKey struct{}

// WithDerived is reconstructed from durable task/scan ownership at worker
// creation, including recovered jobs. Task output must not recursively trigger
// another task; client catalog notifications remain unaffected.
func WithDerived(ctx context.Context) context.Context {
	return context.WithValue(ctx, derivedKey{}, true)
}
func IsDerived(ctx context.Context) bool { value, _ := ctx.Value(derivedKey{}).(bool); return value }
