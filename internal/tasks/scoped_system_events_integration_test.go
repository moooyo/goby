//go:build linux

package tasks

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/systemevents"
)

func TestScopedSystemEventsIsolateAnalysisLibraries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		event systemevents.Event
	}{
		{"intro", library.TaskIntroAnalysisKey, systemevents.IntroAnalysisRequested},
		{"preview", library.TaskPreviewGenerationKey, systemevents.PreviewGenerationRequested},
		{"credits", library.TaskCreditsAnalysisKey, systemevents.CreditsAnalysisRequested},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *analysisTestFixture
			if tc.key == library.TaskCreditsAnalysisKey {
				f = newCreditsAnalysisTestFixture(t)
			} else {
				f = newAnalysisTestFixture(t, 1)
			}
			enableTestAutomaticLibraries(t, f, tc.key, "library-1", "library-2")

			if err := f.owner.WithOwnedTx(f.ctx, func(tx library.OwnedTx) error {
				return systemevents.RecordForLibrary(tx.Exec, tc.event, "library-1")
			}); err != nil {
				t.Fatal(err)
			}
			if changed, err := f.store.DispatchSystemEvents(f.ctx, 10); err != nil || !changed {
				t.Fatalf("scoped %s event did not dispatch: changed=%t err=%v", tc.name, changed, err)
			}
			definition, err := f.store.Get(f.ctx, f.definitions[tc.key].ID)
			if err != nil || definition.CurrentRun == nil {
				t.Fatalf("missing scoped run for %s: %+v %v", tc.name, definition, err)
			}
			run := *definition.CurrentRun
			if run.AnalysisInput == nil || !reflect.DeepEqual(run.AnalysisInput.LibraryIDs, []string{"library-1"}) {
				t.Fatalf("scoped %s run selected unrelated libraries: %+v", tc.name, run.AnalysisInput)
			}
			children := f.children(t, run)
			if len(children) == 0 {
				t.Fatalf("scoped %s run created no children", tc.name)
			}
			for _, child := range children {
				if child.LibraryID != "library-1" {
					t.Fatalf("scoped %s children = %+v, want only library-1", tc.name, children)
				}
			}

			// Complete run 1, then verify an unscoped/global Record still selects all enabled libraries.
			if _, err := f.store.BeginRun(f.ctx, run.ID); err != nil {
				t.Fatal(err)
			}
			for _, child := range children {
				token, err := randomID()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.claimExecution(f.ctx, run.ID, child.ID, token); err != nil {
					t.Fatal(err)
				}
				if err := f.store.finishExecution(f.ctx, run.ID, child.ID, token, nil, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.owner.WithOwnedTx(f.ctx, func(tx library.OwnedTx) error {
				return systemevents.Record(tx.Exec, tc.event)
			}); err != nil {
				t.Fatal(err)
			}
			if changed, err := f.store.DispatchSystemEvents(f.ctx, 10); err != nil || !changed {
				t.Fatalf("global %s event did not dispatch: changed=%t err=%v", tc.name, changed, err)
			}
			definition, err = f.store.Get(f.ctx, f.definitions[tc.key].ID)
			if err != nil || definition.CurrentRun == nil || definition.CurrentRun.ID == run.ID {
				t.Fatalf("missing global fallback run for %s: %+v %v", tc.name, definition, err)
			}
			if definition.CurrentRun.AnalysisInput == nil || !reflect.DeepEqual(definition.CurrentRun.AnalysisInput.LibraryIDs, []string{"library-1", "library-2"}) {
				t.Fatalf("global %s run did not include all enabled libraries: %+v", tc.name, definition.CurrentRun.AnalysisInput)
			}

			// Complete run 2, then record an unscoped global signal followed by a
			// scoped RecordForLibrary before dispatch: the combined range must still
			// preserve global scope, and a subsequent scoped signal must isolate again.
			run2 := *definition.CurrentRun
			if _, err := f.store.BeginRun(f.ctx, run2.ID); err != nil {
				t.Fatal(err)
			}
			for _, child := range f.children(t, run2) {
				tok, err := randomID()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.claimExecution(f.ctx, run2.ID, child.ID, tok); err != nil {
					t.Fatal(err)
				}
				if err := f.store.finishExecution(f.ctx, run2.ID, child.ID, tok, nil, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.owner.WithOwnedTx(f.ctx, func(tx library.OwnedTx) error {
				if err := systemevents.Record(tx.Exec, tc.event); err != nil {
					return err
				}
				return systemevents.RecordForLibrary(tx.Exec, tc.event, "library-2")
			}); err != nil {
				t.Fatal(err)
			}
			if changed, err := f.store.DispatchSystemEvents(f.ctx, 10); err != nil || !changed {
				t.Fatalf("mixed global+scoped %s event did not dispatch: %t %v", tc.name, changed, err)
			}
			definition, err = f.store.Get(f.ctx, f.definitions[tc.key].ID)
			if err != nil || definition.CurrentRun == nil || definition.CurrentRun.ID == run2.ID {
				t.Fatalf("missing mixed run for %s: %+v %v", tc.name, definition, err)
			}
			if definition.CurrentRun.AnalysisInput == nil || !reflect.DeepEqual(definition.CurrentRun.AnalysisInput.LibraryIDs, []string{"library-1", "library-2"}) {
				t.Fatalf("mixed global+scoped %s run dropped global scope: %+v", tc.name, definition.CurrentRun.AnalysisInput)
			}
			run3 := *definition.CurrentRun
			if _, err := f.store.BeginRun(f.ctx, run3.ID); err != nil {
				t.Fatal(err)
			}
			for _, child := range f.children(t, run3) {
				tok, err := randomID()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.claimExecution(f.ctx, run3.ID, child.ID, tok); err != nil {
					t.Fatal(err)
				}
				if err := f.store.finishExecution(f.ctx, run3.ID, child.ID, tok, nil, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.owner.WithOwnedTx(f.ctx, func(tx library.OwnedTx) error {
				return systemevents.RecordForLibrary(tx.Exec, tc.event, "library-2")
			}); err != nil {
				t.Fatal(err)
			}
			if changed, err := f.store.DispatchSystemEvents(f.ctx, 10); err != nil || !changed {
				t.Fatalf("post-mixed scoped %s event did not dispatch: %t %v", tc.name, changed, err)
			}
			definition, err = f.store.Get(f.ctx, f.definitions[tc.key].ID)
			if err != nil || definition.CurrentRun == nil || definition.CurrentRun.ID == run3.ID {
				t.Fatalf("missing post-mixed scoped run for %s: %+v %v", tc.name, definition, err)
			}
			if definition.CurrentRun.AnalysisInput == nil || !reflect.DeepEqual(definition.CurrentRun.AnalysisInput.LibraryIDs, []string{"library-2"}) {
				t.Fatalf("post-mixed scoped %s run leaked unrelated libraries: %+v", tc.name, definition.CurrentRun.AnalysisInput)
			}
		})
	}
}

func TestScopedSystemEventsIsolateSidecarAndOnlineImageLibraries(t *testing.T) {
	f := newOnlineImagesScheduleFixture(t,
		ExecutorRegistration{Key: library.TaskBackgroundPreviewGenerationKey, Name: "Background previews", Executor: libraryBatchTestExecutor{}},
		ExecutorRegistration{Key: library.TaskAudioWaveformGenerationKey, Name: "Audio waveforms", Executor: libraryBatchTestExecutor{}},
		ExecutorRegistration{Key: library.TaskSubtitleTimelineGenerationKey, Name: "Subtitle timelines", Executor: libraryBatchTestExecutor{}},
		ExecutorRegistration{Key: library.TaskLocalMetadataIngestKey, Name: "Local NFO", Executor: libraryBatchTestExecutor{}},
		ExecutorRegistration{Key: library.TaskLocalArtworkIngestKey, Name: "Local artwork", Executor: libraryBatchTestExecutor{}},
	)
	f.addLibrary(t, "lib-a", "movies", true)
	f.addLibrary(t, "lib-b", "movies", true)
	if _, err := f.pool.Exec(f.ctx, `UPDATE libraries SET options=options||'{"EnableBackgroundPreviewGeneration":true,"EnableAudioWaveformGeneration":true,"EnableSubtitleTimelineGeneration":true}'::jsonb WHERE id IN ('lib-a','lib-b')`); err != nil {
		t.Fatal(err)
	}
	f.addItem(t, "movie-a", "lib-a", "", "Movie", "101")
	f.addItem(t, "movie-b", "lib-b", "", "Movie", "102")
	f.addItem(t, "movie-a-img", "lib-a", "", "Movie", "201")
	f.addItem(t, "movie-b-img", "lib-b", "", "Movie", "202")

	// Queue pending local metadata & artwork work for BOTH libraries to verify
	// two triggers sharing LocalMetadataIngestRequested both isolate to lib-a.
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO scan_jobs(id,library_id,status,created_at,started_at,finished_at) VALUES
		('scan-a','lib-a','Completed',clock_timestamp()-interval '2 seconds',clock_timestamp()-interval '2 seconds',clock_timestamp()-interval '1 second'),
		('scan-b','lib-b','Completed',clock_timestamp()-interval '2 seconds',clock_timestamp()-interval '2 seconds',clock_timestamp()-interval '1 second');
		INSERT INTO local_metadata_ingest(item_id,scan_job_id,source_key,directory_identity,index_number,parent_index_number,parent_number_defined,import_nfo,import_images,enrich_online) VALUES
		('movie-a','scan-a','src-a','dir-a',0,0,false,true,true,false),
		('movie-b','scan-b','src-b','dir-b',0,0,false,true,true,false)`); err != nil {
		t.Fatal(err)
	}

	events := []systemevents.Event{
		systemevents.OnlineImagesRequested,
		systemevents.BackgroundPreviewGenerationRequested,
		systemevents.AudioWaveformGenerationRequested,
		systemevents.SubtitleTimelineGenerationRequested,
		systemevents.LocalMetadataIngestRequested,
	}
	if err := f.owner.WithOwnedTx(f.ctx, func(tx library.OwnedTx) error {
		for _, event := range events {
			if err := systemevents.RecordForLibrary(tx.Exec, event, "lib-a"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if changed, err := f.store.DispatchSystemEvents(f.ctx, 20); err != nil || !changed {
		t.Fatalf("dispatch scoped sidecar/image/local-ingest events: changed=%t err=%v", changed, err)
	}

	for _, key := range []string{
		library.TaskOnlineImagesKey,
		library.TaskBackgroundPreviewGenerationKey,
		library.TaskAudioWaveformGenerationKey,
		library.TaskSubtitleTimelineGenerationKey,
		library.TaskLocalMetadataIngestKey,
		library.TaskLocalArtworkIngestKey,
	} {
		def, err := f.store.GetByKey(f.ctx, key)
		if err != nil || def.CurrentRun == nil {
			t.Fatalf("task %s did not admit a scoped run: %+v %v", key, def, err)
		}
		children, err := f.store.ListChildren(f.ctx, def.CurrentRun.ID, Page{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(children.Items) != 1 || children.Items[0].LibraryID != "lib-a" {
			t.Fatalf("task %s admitted children %+v, want only lib-a", key, children.Items)
		}
	}
}

func TestScopedSystemEventsOverlapPreservesLateDirtyLibrary(t *testing.T) {
	f := newAnalysisTestFixture(t, 1)
	enableTestAutomaticLibraries(t, f, library.TaskPreviewGenerationKey, "library-1", "library-2")

	if err := f.owner.WithOwnedTx(f.ctx, func(tx library.OwnedTx) error {
		return systemevents.RecordForLibrary(tx.Exec, systemevents.PreviewGenerationRequested, "library-1")
	}); err != nil {
		t.Fatal(err)
	}
	if changed, err := f.store.DispatchSystemEvents(f.ctx, 10); err != nil || !changed {
		t.Fatalf("first scoped preview dispatch failed: %t %v", changed, err)
	}
	def, err := f.store.Get(f.ctx, f.definitions[library.TaskPreviewGenerationKey].ID)
	if err != nil || def.CurrentRun == nil {
		t.Fatalf("missing first run: %+v %v", def, err)
	}
	firstRun := *def.CurrentRun
	firstChildren := f.children(t, firstRun)
	if len(firstChildren) != 1 || firstChildren[0].LibraryID != "library-1" {
		t.Fatalf("first run children = %+v, want only library-1", firstChildren)
	}

	// While run 1 is active for library-1, library-2 becomes dirty.
	if err := f.owner.WithOwnedTx(f.ctx, func(tx library.OwnedTx) error {
		return systemevents.RecordForLibrary(tx.Exec, systemevents.PreviewGenerationRequested, "library-2")
	}); err != nil {
		t.Fatal(err)
	}
	if changed, err := f.store.DispatchSystemEvents(f.ctx, 10); changed || err == nil {
		t.Fatalf("expected active-run overlap deferral, got changed=%t err=%v", changed, err)
	}

	// Complete run 1.
	if _, err := f.store.BeginRun(f.ctx, firstRun.ID); err != nil {
		t.Fatal(err)
	}
	token, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.claimExecution(f.ctx, firstRun.ID, firstChildren[0].ID, token); err != nil {
		t.Fatal(err)
	}
	if err := f.store.finishExecution(f.ctx, firstRun.ID, firstChildren[0].ID, token, nil, false); err != nil {
		t.Fatal(err)
	}

	// Follow-up dispatch must run ONLY library-2, not re-run library-1.
	if changed, err := f.store.DispatchSystemEvents(f.ctx, 10); err != nil || !changed {
		t.Fatalf("follow-up scoped preview dispatch failed: %t %v", changed, err)
	}
	def, err = f.store.Get(f.ctx, f.definitions[library.TaskPreviewGenerationKey].ID)
	if err != nil || def.CurrentRun == nil || def.CurrentRun.ID == firstRun.ID {
		t.Fatalf("missing follow-up run: %+v %v", def, err)
	}
	if def.CurrentRun.AnalysisInput == nil || !reflect.DeepEqual(def.CurrentRun.AnalysisInput.LibraryIDs, []string{"library-2"}) {
		t.Fatalf("follow-up run selected %+v, want only [library-2]", def.CurrentRun.AnalysisInput)
	}
}

func TestScopedSystemEventsBatchOver64DirtyAnalysisLibraries(t *testing.T) {
	f := newAnalysisTestFixture(t, 0)
	const totalLibraries = 67
	allIDs := make([]string, 0, totalLibraries)
	for i := 1; i <= totalLibraries; i++ {
		id := fmt.Sprintf("batch-lib-%03d", i)
		allIDs = append(allIDs, id)
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO libraries(id,name,collection_type) VALUES($1,$1,'tvshows')`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(f.ctx, `UPDATE libraries SET options=options||'{"EnableIntroDetection":true}'::jsonb WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
	}

	// Dirty all 67 libraries in a single RecordForLibraries call (verifies per-library
	// distinct event_sequence allocation enables clean >64 batching).
	if err := f.owner.WithOwnedTx(f.ctx, func(tx library.OwnedTx) error {
		return systemevents.RecordForLibraries(tx.Exec, systemevents.IntroAnalysisRequested, allIDs)
	}); err != nil {
		t.Fatal(err)
	}

	// Batch 1: must admit exactly 64 libraries without ErrAutomaticAnalysisSelectionLimit.
	// With limit=10, the second iteration sees the remaining 3 dirty libraries and
	// defers behind the now-active batch 1 run (not SelectionLimitExceeded).
	changed, err := f.store.DispatchSystemEvents(f.ctx, 10)
	if !changed || errors.Is(err, ErrAutomaticAnalysisSelectionLimit) {
		t.Fatalf("batch 1 dispatch failed: changed=%t err=%v", changed, err)
	}
	var deferrals *AnalysisDeferrals
	if !errors.As(err, &deferrals) || len(deferrals.Items) != 1 || deferrals.Items[0].SelectionLimitExceeded {
		t.Fatalf("expected active-overlap deferral for remaining 3 libraries, got err=%v deferrals=%+v", err, deferrals)
	}
	def, err := f.store.Get(f.ctx, f.definitions[library.TaskIntroAnalysisKey].ID)
	if err != nil || def.CurrentRun == nil {
		t.Fatalf("missing batch 1 run: %+v %v", def, err)
	}
	run1 := *def.CurrentRun
	if run1.AnalysisInput == nil || len(run1.AnalysisInput.LibraryIDs) != 64 {
		t.Fatalf("batch 1 admitted %d libraries, want 64", len(run1.AnalysisInput.LibraryIDs))
	}

	// Complete batch 1 cleanly (use Limit=100 since Page{} defaults to 50).
	if _, err := f.store.BeginRun(f.ctx, run1.ID); err != nil {
		t.Fatal(err)
	}
	batch1Children, err := f.store.ListChildren(f.ctx, run1.ID, Page{Limit: 100})
	if err != nil || len(batch1Children.Items) != 64 {
		t.Fatalf("batch 1 children count=%d err=%v, want 64", len(batch1Children.Items), err)
	}
	for _, child := range batch1Children.Items {
		token, err := randomID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.claimExecution(f.ctx, run1.ID, child.ID, token); err != nil {
			t.Fatal(err)
		}
		if err := f.store.finishExecution(f.ctx, run1.ID, child.ID, token, nil, false); err != nil {
			t.Fatal(err)
		}
	}

	// Batch 2: must admit the exact remaining 3 libraries and advance cursor to latest sequence.
	if changed, err := f.store.DispatchSystemEvents(f.ctx, 10); err != nil || !changed {
		t.Fatalf("batch 2 dispatch failed: changed=%t err=%v", changed, err)
	}
	def, err = f.store.Get(f.ctx, f.definitions[library.TaskIntroAnalysisKey].ID)
	if err != nil || def.CurrentRun == nil || def.CurrentRun.ID == run1.ID {
		t.Fatalf("missing batch 2 run: %+v %v", def, err)
	}
	run2 := *def.CurrentRun
	if run2.AnalysisInput == nil || len(run2.AnalysisInput.LibraryIDs) != 3 {
		t.Fatalf("batch 2 admitted %d libraries, want 3", len(run2.AnalysisInput.LibraryIDs))
	}

	combined := append(append([]string(nil), run1.AnalysisInput.LibraryIDs...), run2.AnalysisInput.LibraryIDs...)
	slices.Sort(combined)
	if !reflect.DeepEqual(combined, allIDs) {
		t.Fatalf("batched libraries did not partition all 67 dirty libraries cleanly: got=%d want=%d", len(combined), len(allIDs))
	}

	// No more pending sequence after batch 2.
	var cursor, sequence int64
	if err := f.pool.QueryRow(f.ctx, `SELECT t.last_event_sequence, e.sequence
		FROM task_triggers t JOIN task_system_events e ON e.name=t.system_event
		WHERE t.task_id=$1 AND t.retired_at IS NULL AND t.kind='system_event'`,
		f.definitions[library.TaskIntroAnalysisKey].ID).Scan(&cursor, &sequence); err != nil || cursor != sequence {
		t.Fatalf("cursor did not catch up after batch 2: cursor=%d sequence=%d err=%v", cursor, sequence, err)
	}
}

func TestScopedSystemEventsDeletedDirtyLibraryCompletesCleanly(t *testing.T) {
	f := newAnalysisTestFixture(t, 2)
	enableTestAutomaticLibraries(t, f, library.TaskPreviewGenerationKey, "library-1", "library-2")

	if err := f.owner.WithOwnedTx(f.ctx, func(tx library.OwnedTx) error {
		return systemevents.RecordForLibrary(tx.Exec, systemevents.PreviewGenerationRequested, "library-1")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.ctx, `DELETE FROM libraries WHERE id='library-1'`); err != nil {
		t.Fatal(err)
	}

	if changed, err := f.store.DispatchSystemEvents(f.ctx, 10); err != nil || !changed {
		t.Fatalf("dispatch after deleting dirty library failed: changed=%t err=%v", changed, err)
	}
	runs, err := f.store.ListRuns(f.ctx, f.definitions[library.TaskPreviewGenerationKey].ID, Page{Limit: 5})
	if err != nil || len(runs.Items) != 1 {
		t.Fatalf("expected 1 completed empty run, got %+v %v", runs, err)
	}
	if runs.Items[0].State != RunCompleted || runs.Items[0].TotalChildren != 0 {
		t.Fatalf("deleted dirty library unexpectedly woke clean library-2: %+v", runs.Items[0])
	}
}

func TestScopedSystemEventsCompletedScanOnlyWakesScannedLibrary(t *testing.T) {
	f := newManagerFixture(t)
	libs := f.addLibraries(t, 2)
	libA, libB := libs[0].id, libs[1].id
	if _, err := f.pool.Exec(f.ctx, `UPDATE libraries SET options=options||'{"EnableBackgroundPreviewGeneration":true,"EnableAudioWaveformGeneration":true,"EnableSubtitleTimelineGeneration":true}'::jsonb WHERE id IN ($1,$2)`, libA, libB); err != nil {
		t.Fatal(err)
	}
	registry, err := NewExecutorRegistry(
		ExecutorRegistration{Key: library.TaskBackgroundPreviewGenerationKey, Name: "Background previews", Executor: libraryBatchTestExecutor{}},
		ExecutorRegistration{Key: library.TaskAudioWaveformGenerationKey, Name: "Audio waveforms", Executor: libraryBatchTestExecutor{}},
		ExecutorRegistration{Key: library.TaskSubtitleTimelineGenerationKey, Name: "Subtitle timelines", Executor: libraryBatchTestExecutor{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	store, err := New(f.pool, f.catalog, registry)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reconcile(f.ctx); err != nil {
		t.Fatal(err)
	}

	// Scan ONLY libA and wait for completion.
	job, err := f.catalog.StartScan(f.ctx, libA)
	if err != nil {
		t.Fatal(err)
	}
	managerWait(t, f.ctx, "completed scan for libA", func(ctx context.Context) bool {
		current, err := f.catalog.GetJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Status == "Failed" || current.Status == "Cancelled" {
			t.Fatalf("unexpected scan failure: %+v", current)
		}
		return current.Status == "Completed"
	})

	if changed, err := store.DispatchSystemEvents(f.ctx, 10); err != nil || !changed {
		t.Fatalf("dispatch post-scan events failed: changed=%t err=%v", changed, err)
	}
	for _, key := range []string{
		library.TaskBackgroundPreviewGenerationKey,
		library.TaskAudioWaveformGenerationKey,
		library.TaskSubtitleTimelineGenerationKey,
	} {
		def, err := store.GetByKey(f.ctx, key)
		if err != nil || def.CurrentRun == nil {
			t.Fatalf("post-scan task %s did not admit run: %+v %v", key, def, err)
		}
		children, err := store.ListChildren(f.ctx, def.CurrentRun.ID, Page{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(children.Items) != 1 || children.Items[0].LibraryID != libA {
			t.Fatalf("post-scan task %s woke unexpected libraries: %+v (want only %s)", key, children.Items, libA)
		}
	}
}
