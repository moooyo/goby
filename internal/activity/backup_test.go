package activity_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/moooyo/goby/internal/activity"
)

const directBackupActivityInsert = `INSERT INTO activity_entries
	(action,severity,source,actor_kind,resource_kind,resource_id,state,changed_fields,revision,affected_count)
	VALUES ($1,'Info','system','system',$2,$3,$4,$5,$6,$7)`

func TestBackupRestoreActivityDatabaseRejectsInvalidFactsWithoutTypedWriter(t *testing.T) {
	ctx, pool := activityIntegrationPool(t, true)
	fixtures := []struct {
		action   string
		resource string
		states   []string
	}{
		{"backup.requested", "backup", []string{""}},
		{"backup.cancel_requested", "backup", []string{""}},
		{"backup.finished", "backup", []string{"completed", "failed", "cancelled", "interrupted"}},
		{"backup.imported", "backup", []string{""}},
		{"backup.delete_requested", "backup", []string{""}},
		{"backup.deleted", "backup", []string{""}},
		{"backup.downloaded", "backup", []string{""}},
		{"restore.requested", "restore", []string{""}},
		{"restore.planned", "restore", []string{""}},
		{"restore.apply_requested", "restore", []string{""}},
		{"restore.applied", "restore", []string{"completed"}},
		{"restore.rollback_requested", "restore", []string{""}},
		{"restore.cancel_requested", "restore", []string{""}},
		{"restore.failed", "restore", []string{"failed"}},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.action, func(t *testing.T) {
			for stateIndex, state := range []string{"", "completed", "failed", "cancelled", "interrupted", "unknown"} {
				allowed := false
				for _, permitted := range fixture.states {
					allowed = allowed || state == permitted
				}
				_, err := pool.Exec(ctx, directBackupActivityInsert, fixture.action, fixture.resource,
					fixture.action+"-state-"+strconv.Itoa(stateIndex), state, []string{}, int64(0), int64(0))
				if allowed {
					if err != nil {
						t.Fatalf("database rejected allowed state %q: %v", state, err)
					}
				} else {
					assertBackupActivitySQLState(t, err, "23514")
				}
			}
			for _, invalid := range []struct {
				name, resource, id string
				fields             []string
				revision, count    int64
			}{
				{"wrong resource", "user", "invalid-resource", []string{}, 0, 0},
				{"private path", fixture.resource, "/private/backup.enc", []string{}, 0, 0},
				{"known field", fixture.resource, "invalid-known-field", []string{"Name"}, 0, 0},
				{"secret field", fixture.resource, "invalid-secret-field", []string{"Passphrase=private-value"}, 0, 0},
				{"negative revision", fixture.resource, "invalid-revision", []string{}, -1, 0},
				{"negative count", fixture.resource, "invalid-count", []string{}, 0, -1},
			} {
				t.Run(invalid.name, func(t *testing.T) {
					_, err := pool.Exec(ctx, directBackupActivityInsert, fixture.action, invalid.resource,
						invalid.id, fixture.states[0], invalid.fields, invalid.revision, invalid.count)
					assertBackupActivitySQLState(t, err, "23514")
				})
			}
		})
	}
}

func assertBackupActivitySQLState(t *testing.T, err error, code string) {
	t.Helper()
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) || databaseError.Code != code {
		t.Fatalf("activity database failure = %v, want SQLSTATE %s", err, code)
	}
}

func TestBackupRestoreActivityUniquePhasesAllowRepeatedDownloadPreparation(t *testing.T) {
	ctx, pool := activityIntegrationPool(t, true)
	for _, event := range []activity.Event{
		{Action: activity.ActionBackupRequested, Resource: activity.Resource{Kind: activity.ResourceBackup}},
		{Action: activity.ActionBackupCancelRequested, Resource: activity.Resource{Kind: activity.ResourceBackup}},
		{Action: activity.ActionBackupFinished, Resource: activity.Resource{Kind: activity.ResourceBackup}, State: activity.StateCompleted},
		{Action: activity.ActionBackupImported, Resource: activity.Resource{Kind: activity.ResourceBackup}},
		{Action: activity.ActionBackupDeleteRequested, Resource: activity.Resource{Kind: activity.ResourceBackup}},
		{Action: activity.ActionBackupDeleted, Resource: activity.Resource{Kind: activity.ResourceBackup}},
		{Action: activity.ActionRestoreRequested, Resource: activity.Resource{Kind: activity.ResourceRestore}},
		{Action: activity.ActionRestorePlanned, Resource: activity.Resource{Kind: activity.ResourceRestore}},
		{Action: activity.ActionRestoreApplyRequested, Resource: activity.Resource{Kind: activity.ResourceRestore}},
		{Action: activity.ActionRestoreApplied, Resource: activity.Resource{Kind: activity.ResourceRestore}, State: activity.StateCompleted},
		{Action: activity.ActionRestoreRollbackRequested, Resource: activity.Resource{Kind: activity.ResourceRestore}},
		{Action: activity.ActionRestoreCancelRequested, Resource: activity.Resource{Kind: activity.ResourceRestore}},
		{Action: activity.ActionRestoreFailed, Resource: activity.Resource{Kind: activity.ResourceRestore}, State: activity.StateFailed},
	} {
		t.Run(string(event.Action), func(t *testing.T) {
			event.Source, event.Actor = activity.SourceSystem, activity.Actor{Kind: activity.ActorSystem}
			event.Resource.ID = "shared-persisted-operation-identity"
			insertActivityEvent(t, ctx, pool, event)
			tx := beginActivityTransaction(t, ctx, pool)
			assertBackupActivitySQLState(t, activity.Record(ctx, tx, event), "23505")
			if err := tx.Rollback(ctx); err != nil {
				t.Fatalf("roll back duplicate activity replay: %v", err)
			}
			event.Resource.ID = "different-persisted-operation-identity"
			insertActivityEvent(t, ctx, pool, event)
		})
	}
	for range 2 {
		insertActivityEvent(t, ctx, pool, activity.Event{Action: activity.ActionBackupDownloaded,
			Source: activity.SourceNative, Actor: activity.Actor{Kind: activity.ActorUser, ID: "private-actor-marker", CredentialID: "private-session-marker"},
			Resource: activity.Resource{Kind: activity.ResourceBackup, ID: "private-resource-marker"}, Revision: 7, Count: 1})
		insertActivityEvent(t, ctx, pool, activityTestEvent("repeatable-old-action"))
	}
	page := queryActivityPage(t, ctx, pool, activity.QueryOptions{Action: activity.ActionBackupDownloaded})
	if page.TotalRecordCount != 2 || len(page.Items) != 2 {
		t.Fatal("separate download preparations were incorrectly deduplicated")
	}
	for _, entry := range page.Items {
		for _, marker := range []string{entry.Actor.ID, entry.Actor.CredentialID, entry.Resource.ID} {
			if strings.Contains(entry.Name, marker) || strings.Contains(entry.Overview, marker) {
				t.Fatal("activity descriptions interpolated a private or request-selected value")
			}
		}
		if len(entry.ChangedFields) != 0 || entry.Name != "Backup download prepared" ||
			entry.Overview != "A backup was prepared for an authorized download." {
			t.Fatal("download activity did not preserve its bounded preparation-only description")
		}
	}
	if page := queryActivityPage(t, ctx, pool, activity.QueryOptions{Action: activity.ActionUserUpdated}); page.TotalRecordCount != 2 {
		t.Fatal("backup phase uniqueness changed repeatability of pre-existing actions")
	}
}
