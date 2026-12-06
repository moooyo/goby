//go:build linux

package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/media"
)

func TestIdleIngestBackoffAndNoChangeTargetedScanEvents(t *testing.T) {
	prober := mediaSourceTestProber{inner: &libraryFixtureProber{}}
	ctx, pool, defaultStore, root, _ := libraryIntegrationStore(t, prober)
	if err := defaultStore.Close(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := New(pool, prober, []string{root}, WithDeferredLocalMetadata(), WithDeferredVideoSeek())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	actor := metadataEditTestActor(t, ctx, pool, "idle-ingest-admin")

	moviePath := libraryIntegrationFile(t, root, "movies/Sample (2024)/Sample (2024).mkv", "video:idle-ingest-movie")
	nfoPath := filepath.Join(filepath.Dir(moviePath), "Sample (2024).nfo")
	if err := os.WriteFile(nfoPath, []byte("<movie><broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := DefaultLibraryOptions()
	opts.EnablePreviewGeneration = true
	lib, err := store.CreateLibraryWithOptionsAsAdministrator(ctx, actor, identity.AdministratorNative, "Movies", "movies", []string{filepath.Join(root, "movies")}, opts)
	if err != nil {
		t.Fatal(err)
	}
	job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if job.Added == 0 {
		t.Fatal("initial scan did not add movie")
	}

	var itemID string
	if err := pool.QueryRow(ctx, `SELECT id FROM items WHERE path=$1`, moviePath).Scan(&itemID); err != nil {
		t.Fatal(err)
	}

	// 1. Targeted scan with zero changes must not emit PreviewGenerationRequested.
	var seqBefore int64
	if err := pool.QueryRow(ctx, `SELECT sequence FROM task_system_events WHERE name='PreviewGenerationRequested'`).Scan(&seqBefore); err != nil {
		t.Fatal(err)
	}
	targetedJob, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{Paths: []string{filepath.Dir(moviePath)}})
	if err != nil {
		t.Fatal(err)
	}
	targetedDone := libraryIntegrationWaitJob(t, ctx, store, targetedJob.ID, "Completed")
	if targetedDone.Added != 0 || targetedDone.Updated != 0 {
		t.Fatalf("expected 0-change targeted scan, got added=%d updated=%d", targetedDone.Added, targetedDone.Updated)
	}
	var seqAfter int64
	if err := pool.QueryRow(ctx, `SELECT sequence FROM task_system_events WHERE name='PreviewGenerationRequested'`).Scan(&seqAfter); err != nil {
		t.Fatal(err)
	}
	if seqAfter != seqBefore {
		t.Fatalf("0-change targeted scan emitted PreviewGenerationRequested: before=%d after=%d", seqBefore, seqAfter)
	}

	// 2. Repeated invalid NFO ingest attempts must back off and settle to retry_at='infinity'.
	for attempt := 1; attempt <= localMetadataIngestMaxAttempts; attempt++ {
		_, childID, fence := seedIngestTaskRun(t, ctx, store, lib, TaskLocalMetadataIngestKey, "schedule")
		_ = store.ImportLocalScanMetadata(ctx, childID, lib.ID, fence, func(ProviderProgress) error { return nil })
		if attempt < localMetadataIngestMaxAttempts {
			if _, err := pool.Exec(ctx, `UPDATE local_metadata_ingest SET nfo_retry_at=clock_timestamp()-interval '1 second' WHERE item_id=$1`, itemID); err != nil {
				t.Fatal(err)
			}
		}
	}
	var attempts int
	var infinite bool
	if err := pool.QueryRow(ctx, `SELECT nfo_attempts, nfo_retry_at='infinity' FROM local_metadata_ingest WHERE item_id=$1`, itemID).Scan(&attempts, &infinite); err != nil {
		t.Fatal(err)
	}
	if attempts != localMetadataIngestMaxAttempts || !infinite {
		t.Fatalf("invalid NFO did not settle to infinite backoff: attempts=%d infinite=%v", attempts, infinite)
	}
	// Scheduled snapshot must now admit 0 children.
	var admitted int64
	if err := store.WithOwnedTx(ctx, func(tx OwnedTx) error {
		runID, err := randomID()
		if err != nil {
			return err
		}
		trigID, err := randomID()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE task_runs SET state='completed',finished_at=clock_timestamp() WHERE task_key=$1 AND state IN ('pending','running')`, TaskLocalMetadataIngestKey); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_definitions(id,key,name) VALUES(md5($1),$1,'NFO ingest') ON CONFLICT(key) DO NOTHING`, TaskLocalMetadataIngestKey); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_triggers(id,task_id,schedule_revision,position,kind,interval_ticks,anchor_at,next_fire_at)
			VALUES($1,(SELECT id FROM task_definitions WHERE key=$2),1,0,'interval',36000000000,clock_timestamp(),clock_timestamp()) ON CONFLICT DO NOTHING`, trigID, TaskLocalMetadataIngestKey); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_runs(id,task_id,task_key,task_emby_key,task_name,state,source,actor_kind,trigger_id,trigger_revision,scheduled_for)
			VALUES($1,(SELECT id FROM task_definitions WHERE key=$2),$2,$2,'NFO ingest','pending','schedule','system',(SELECT id FROM task_triggers WHERE task_id=(SELECT id FROM task_definitions WHERE key=$2) AND kind='interval' LIMIT 1),1,clock_timestamp())`, runID, TaskLocalMetadataIngestKey); err != nil {
			return err
		}
		admitted, err = SnapshotLocalMetadataIngestChildrenForLibraries(tx, runID, TaskLocalMetadataIngestKey, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if admitted != 0 {
		t.Fatalf("settled invalid NFO still admitted %d children on schedule", admitted)
	}

	// 3. Video seek ingest settles to terminal '[]' + 'infinity' on second no-index attempt.
	if _, err := pool.Exec(ctx, `INSERT INTO video_seek_ingest(item_id,scan_job_id,source_revision,index_version)
		SELECT i.id,$2,`+MediaOperationSourceRevisionSQL+`,$3 FROM items i WHERE i.id=$1
		ON CONFLICT(item_id) DO NOTHING`, itemID, job.ID, media.VideoSeekIndexVersion); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		_, childID, fence := seedIngestTaskRun(t, ctx, store, lib, TaskVideoSeekIngestKey, "schedule")
		if err := store.buildIngestedVideoSeekIndexes(ctx, childID, lib.ID, fence, func(ProviderProgress) error { return nil },
			func(context.Context, *os.File, media.Info) ([]media.VideoSeekIndex, error) { return nil, nil }); err != nil {
			t.Fatalf("seek attempt %d failed: %v", attempt, err)
		}
		if attempt == 1 {
			if _, err := pool.Exec(ctx, `UPDATE video_seek_ingest SET retry_at=clock_timestamp()-interval '1 second' WHERE item_id=$1`, itemID); err != nil {
				t.Fatal(err)
			}
		}
	}
	var seekSettled bool
	if err := pool.QueryRow(ctx, `SELECT indexes='[]'::jsonb AND retry_at='infinity' FROM video_seek_ingest WHERE item_id=$1`, itemID).Scan(&seekSettled); err != nil || !seekSettled {
		t.Fatalf("second no-index seek attempt did not settle to terminal empty array: settled=%v err=%v", seekSettled, err)
	}
}

func seedIngestTaskRun(t *testing.T, ctx context.Context, store *Store, lib Library, key, source string) (string, string, AnalysisFence) {
	t.Helper()
	runID, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	childID, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	trigID, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WithOwnedTx(ctx, func(tx OwnedTx) error {
		if _, err := tx.Exec(`UPDATE task_runs SET state='completed',finished_at=clock_timestamp() WHERE task_key=$1 AND state IN ('pending','running')`, key); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_definitions(id,key,name) VALUES(md5($1),$1,$1) ON CONFLICT(key) DO NOTHING`, key); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_triggers(id,task_id,schedule_revision,position,kind,interval_ticks,anchor_at,next_fire_at)
			VALUES($1,(SELECT id FROM task_definitions WHERE key=$2),1,0,'interval',36000000000,clock_timestamp(),clock_timestamp()) ON CONFLICT DO NOTHING`, trigID, key); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_runs(id,task_id,task_key,task_emby_key,task_name,state,source,actor_kind,trigger_id,trigger_revision,scheduled_for,started_at,total_children)
			VALUES($1,(SELECT id FROM task_definitions WHERE key=$2),$2,$2,$2,'running',$3,'system',(SELECT id FROM task_triggers WHERE task_id=(SELECT id FROM task_definitions WHERE key=$2) AND kind='interval' LIMIT 1),1,clock_timestamp(),clock_timestamp(),1)`, runID, key, source); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO task_run_children(id,run_id,library_id,library_name,ordinal,state,executor_token,started_at)
			VALUES($1,$2,$3,$4,0,'running',$1,clock_timestamp())`, childID, runID, lib.ID, lib.Name)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fence := func(tx OwnedTx) error {
		var ok bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM task_run_children WHERE id=$1 AND state='running')`, childID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return errors.New("not running")
		}
		return nil
	}
	return runID, childID, fence
}
