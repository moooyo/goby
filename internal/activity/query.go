package activity

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Row is the read-only result supplied by an already authorized transaction.
// A function adapter avoids coupling this package to the catalog owner types.
type Row interface {
	Scan(...any) error
}

const queryEntriesProjection = `COALESCE((
	SELECT jsonb_agg(jsonb_build_object(
		'ID',p.id,'Date',p.created_at,'Action',p.action,'Severity',p.severity,'Source',p.source,
		'Actor',jsonb_build_object('Kind',p.actor_kind,'ID',p.actor_id,'CredentialID',p.actor_credential_id),
		'Resource',jsonb_build_object('Kind',p.resource_kind,'ID',p.resource_id),
		'RequestID',p.request_id,'Revision',p.revision,'PreviousRevision',p.previous_revision,
		'ObservationFingerprint',p.observation_fingerprint,'Count',p.affected_count,
		'State',p.state,'ChangedFields',p.changed_fields,
		'ActorName',COALESCE((SELECT u.name FROM users u WHERE p.actor_kind = 'user' AND u.id = p.actor_id LIMIT 1),''),
		'ResourceName',COALESCE(i.name,''),
		'ResourceMediaType',CASE WHEN i.type = 'Audio' THEN 'Audio'
			WHEN i.type IN ('Movie','Episode','Video','MusicVideo') THEN 'Video' ELSE '' END)
		ORDER BY p.created_at DESC,p.id DESC)
	FROM page p
	LEFT JOIN LATERAL (SELECT name, type FROM items WHERE p.action IN ('playback.started','playback.stopped')
		AND p.resource_kind = 'item' AND id = p.resource_id LIMIT 1) i ON true
), '[]'::jsonb)`

const queryEntriesUnfiltered = `WITH filtered AS (
	SELECT id,created_at,action,severity,source,actor_kind,actor_id,actor_credential_id,
		resource_kind,resource_id,request_id,revision,previous_revision,observation_fingerprint,affected_count,state,changed_fields
	FROM activity_entries
), page AS MATERIALIZED (
	SELECT * FROM filtered ORDER BY created_at DESC,id DESC LIMIT $1 OFFSET $2
)
SELECT (SELECT COALESCE(sum(row_count), 0)::bigint FROM activity_entry_counts), ` + queryEntriesProjection

func buildFilteredActivityQuery(minDate any, severity, action, actorID string) string {
	conditions := make([]string, 0, 4)
	if minDate != nil {
		conditions = append(conditions, "created_at >= $1::timestamptz")
	} else {
		conditions = append(conditions, "$1::timestamptz IS NULL")
	}
	if severity != "" {
		conditions = append(conditions, "severity = $2::text")
	} else {
		conditions = append(conditions, "$2::text = ''")
	}
	if action != "" {
		conditions = append(conditions, "action = $3::text")
	} else {
		conditions = append(conditions, "$3::text = ''")
	}
	if actorID != "" {
		conditions = append(conditions, "actor_id = $4::text")
	} else {
		conditions = append(conditions, "$4::text = ''")
	}
	whereClause := strings.Join(conditions, " AND ")
	// Keep the exact "WITH filtered AS (" prefix and reference filtered once so
	// PostgreSQL inlines it into the matching date/filter index scan instead of
	// materializing all matching rows.
	return `WITH filtered AS (
	SELECT id,created_at,action,severity,source,actor_kind,actor_id,actor_credential_id,
		resource_kind,resource_id,request_id,revision,previous_revision,observation_fingerprint,affected_count,state,changed_fields
	FROM activity_entries
	WHERE ` + whereClause + `
), page AS MATERIALIZED (
	SELECT * FROM filtered ORDER BY created_at DESC,id DESC LIMIT $5 OFFSET $6
)
SELECT (SELECT count(*) FROM activity_entries WHERE ` + whereClause + `), ` + queryEntriesProjection
}

// QueryOwned returns a bounded page and matching total from one SQL snapshot.
// Its owner supplies authorization and transaction lifetime. MinDate is
// inclusive even between PostgreSQL microseconds: round the lower bound up,
// never down, before pgx encodes it at database precision.
func QueryOwned(queryRow func(string, ...any) Row, options QueryOptions) (Page, error) {
	if queryRow == nil {
		return Page{}, ErrUnavailable
	}
	if options.Limit == 0 {
		options.Limit = DefaultPageLimit
	}
	if options.StartIndex < 0 || options.StartIndex > MaxStartIndex ||
		options.Limit < 1 || options.Limit > MaxPageLimit ||
		(options.Severity != "" && !validSeverity(options.Severity)) ||
		(options.Action != "" && !validAction(options.Action)) || !validIdentifier(options.ActorID, true) {
		return Page{}, ErrInvalidInput
	}
	var minDate any
	if options.MinDate != nil {
		date := options.MinDate.UTC()
		if date.Year() < 1 || date.Year() > 9999 {
			return Page{}, ErrInvalidInput
		}
		if date.Nanosecond()%1000 != 0 {
			date = date.Truncate(time.Microsecond).Add(time.Microsecond)
		}
		if date.Year() > 9999 {
			return Page{}, ErrInvalidInput
		}
		minDate = date
	}
	result := Page{Items: []Entry{}, StartIndex: options.StartIndex, Limit: options.Limit}
	var raw []byte
	var row Row
	if minDate == nil && options.Severity == "" && options.Action == "" && options.ActorID == "" {
		row = queryRow(queryEntriesUnfiltered, options.Limit, options.StartIndex)
	} else {
		statement := buildFilteredActivityQuery(minDate, string(options.Severity), string(options.Action), options.ActorID)
		row = queryRow(statement, minDate, string(options.Severity), string(options.Action), options.ActorID, options.Limit, options.StartIndex)
	}
	if row == nil {
		return Page{}, ErrUnavailable
	}
	if err := row.Scan(&result.TotalRecordCount, &raw); err != nil {
		return Page{}, fmt.Errorf("query activity entries: %w", err)
	}
	if err := json.Unmarshal(raw, &result.Items); err != nil {
		return Page{}, fmt.Errorf("decode activity entries: %w", err)
	}
	if result.Items == nil {
		result.Items = []Entry{}
	}
	for index := range result.Items {
		entry := &result.Items[index]
		entry.Date = entry.Date.UTC()
		if entry.ChangedFields == nil {
			entry.ChangedFields = []Field{}
		}
		if !validDisplayName(entry.ActorName) {
			entry.ActorName = ""
		}
		if !validItemDisplayName(entry.ResourceName) {
			entry.ResourceName = ""
		}
		if entry.ResourceMediaType != "Audio" && entry.ResourceMediaType != "Video" {
			entry.ResourceMediaType = ""
		}
		entry.Name, entry.Overview = description(entry.Action, entry.State)
		if entry.Action == ActionPlaybackStarted || entry.Action == ActionPlaybackStopped {
			if !ValidPlaybackObservation(entry.Event) {
				return Page{}, fmt.Errorf("%w: stored playback activity is invalid", ErrUnavailable)
			}
		}
		if entry.Action == ActionLibraryRootBindingUpdated {
			if _, err := eventArguments(entry.Event); err != nil {
				return Page{}, fmt.Errorf("%w: stored root binding activity is invalid", ErrUnavailable)
			}
			entry.Overview = fmt.Sprintf("A registered media directory binding changed from revision %d to %d. Observation fingerprint: %s.",
				entry.PreviousRevision, entry.Revision, entry.ObservationFingerprint)
		}
	}
	return result, nil
}

func validItemDisplayName(value string) bool {
	return len(value) <= 1024 && utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

func validDisplayName(value string) bool {
	if !utf8.ValidString(value) || utf8.RuneCountInString(value) > 128 {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func description(action Action, state State) (string, string) {
	switch action {
	case ActionUserCreated:
		return "User created", "A user account was created."
	case ActionUserUpdated:
		return "User updated", "A user account or its access policy was updated."
	case ActionUserDeleted:
		return "User deleted", "A user account and its associated user state were deleted."
	case ActionUserPasswordReset:
		return "User password reset", "A user password was reset and affected credentials were revoked."
	case ActionSessionLogin:
		return "Session issued", "A login completed and its session was issued."
	case ActionSessionRevoked:
		return "Session revoked", "A session was revoked."
	case ActionPlaybackStarted:
		return "Playback started", "An authorized player reported playback starting."
	case ActionPlaybackStopped:
		return "Playback stopped", "An authorized player's playback stop was committed."
	case ActionApplicationKeyCreated:
		return "Application key created", "An application key was created."
	case ActionApplicationKeyRevealed:
		return "Application key revealed", "An application key was decrypted and prepared for authorized display."
	case ActionApplicationKeyRevoked:
		return "Application key revoked", "An application key was revoked."
	case ActionDeviceUpdated:
		return "Device updated", "Device display options were updated."
	case ActionDeviceRemoved:
		return "Device removed", "A device registration was removed and its affected sessions were revoked."
	case ActionLibraryCreated:
		return "Library created", "A media library was registered."
	case ActionLibraryUpdated:
		return "Library updated", "A media library name, registered directories, or scan options were updated."
	case ActionLibraryRemoved:
		return "Library removed", "A media library was removed from the catalog; media files were retained."
	case ActionLibraryRootBindingUpdated:
		return "Library root binding updated", "A registered media directory binding was updated."
	case ActionScanRequested:
		return "Library scan requested", "A library scan was durably queued."
	case ActionScanCancelRequested:
		return "Scan cancellation requested", "A library scan cancellation request was persisted."
	case ActionScanFinished:
		return terminalDescription("Library scan", state)
	case ActionMetadataUpdated:
		return "Metadata updated", "Item metadata controls were updated."
	case ActionItemDeleted:
		return "Media deleted", "An authorized media deletion was committed to the catalog."
	case ActionSubtitleDeleted:
		return "Subtitle deleted", "An authorized external subtitle deletion was committed to the catalog."
	case ActionSettingsUpdated:
		return "Server settings updated", "Supported server settings were updated."
	case ActionTaskAdmitted:
		return "Task admitted", "A new task execution was durably admitted."
	case ActionTaskCancelRequested:
		return "Task cancellation requested", "A task cancellation request was persisted."
	case ActionTaskFinished:
		return terminalDescription("Task", state)
	case ActionTaskScheduleUpdated:
		return "Task schedule updated", "A task schedule was replaced."
	case ActionBackupRequested:
		return "Backup requested", "A backup was durably queued."
	case ActionBackupCancelRequested:
		return "Backup cancellation requested", "A backup cancellation request was persisted."
	case ActionBackupFinished:
		return terminalDescription("Backup", state)
	case ActionBackupPublished:
		return "Backup available", "An encrypted backup was published and is ready to download."
	case ActionBackupImported:
		return "Backup imported", "A backup was imported into the managed backup inventory."
	case ActionBackupDeleteRequested:
		return "Backup deletion requested", "A backup deletion request was persisted."
	case ActionBackupDeleted:
		return "Backup deleted", "A backup was removed from the managed backup inventory."
	case ActionBackupDownloaded:
		return "Backup download prepared", "A backup was prepared for an authorized download."
	case ActionRestoreRequested:
		return "Restore requested", "A restore planning request was persisted."
	case ActionRestorePlanned:
		return "Restore planned", "A restore plan was prepared."
	case ActionRestoreApplyRequested:
		return "Restore application requested", "A restore application request was persisted."
	case ActionRestoreApplied:
		return "Restore applied", "A restored database was activated."
	case ActionRestoreRollbackRequested:
		return "Restore rollback requested", "A restore rollback request was persisted."
	case ActionRestoreCancelRequested:
		return "Restore cancellation requested", "A restore cancellation request was persisted."
	case ActionRestoreFailed:
		return "Restore failed", "A restore attempt failed."
	default:
		return "Activity recorded", "A server activity was recorded."
	}
}

func terminalDescription(subject string, state State) (string, string) {
	switch state {
	case StateCompleted:
		return subject + " completed", "The execution completed."
	case StateFailed:
		return subject + " failed", "The execution failed."
	case StateCancelled:
		return subject + " cancelled", "The execution was cancelled."
	case StateInterrupted:
		return subject + " interrupted", "The execution was interrupted."
	default:
		return subject + " finished", "The execution reached a terminal state."
	}
}
