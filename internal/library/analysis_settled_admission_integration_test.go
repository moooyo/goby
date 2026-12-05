//go:build linux

package library

import (
	"encoding/json"
	"testing"
)

func TestPrepareAnalysisSkipSettledOmitsCurrentTargetsAndReopensOnChange(t *testing.T) {
	f := newAnalysisWorkFixture(t, 2)

	admitWith := func(key string, selection AnalysisSelection, opts AnalysisAdmissionOptions) (string, []string) {
		t.Helper()
		runID, err := randomID()
		if err != nil {
			t.Fatal(err)
		}
		taskID, err := randomID()
		if err != nil {
			t.Fatal(err)
		}
		input, _ := json.Marshal(selection)
		execution := analysisAdmissionTestIntroExecution()
		switch key {
		case TaskPreviewGenerationKey:
			execution = analysisAdmissionTestPreviewExecution()
		case TaskCreditsAnalysisKey:
			execution = analysisAdmissionTestCreditsExecution()
		}
		err = f.store.WithOwnedTx(f.ctx, func(tx OwnedTx) error {
			binding, err := PrepareAnalysisWithOptions(tx, key, selection, execution, opts)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE task_runs SET state='completed',finished_at=clock_timestamp() WHERE task_key=$1 AND state IN ('pending','running')`, key); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO task_definitions(id,key,name) VALUES($1,$2,'Analysis settled fixture') ON CONFLICT(key) DO UPDATE SET name=EXCLUDED.name`, taskID, key); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO task_runs(id,task_id,state,source,actor_user_id,actor_session_id,actor_kind,task_key,task_name,analysis_input,analysis_config_fingerprint)
				VALUES($1,(SELECT id FROM task_definitions WHERE key=$2),'pending','manual',$3,$4,'admin',$2,'Analysis settled fixture',$5,$6)`,
				runID, key, f.actor.User.ID, f.actor.SessionID, input, binding.ConfigurationFingerprint); err != nil {
				return err
			}
			if err := binding.Bind(tx, runID); err != nil {
				return err
			}
			_, err = binding.SnapshotChildren(tx, runID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := f.pool.Query(f.ctx, `SELECT id FROM task_run_children WHERE run_id=$1 ORDER BY ordinal`, runID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var children []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			children = append(children, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return runID, children
	}

	sel := AnalysisSelection{LibraryIDs: []string{f.library.ID}}

	// 1. Intro analysis: admit once, publish abstention, then verify SkipSettled creates 0 children.
	introRun, introChildren := admitWith(TaskIntroAnalysisKey, sel, AnalysisAdmissionOptions{SkipSettled: true})
	if len(introChildren) != 1 {
		t.Fatalf("cold intro admission created %d children, want 1", len(introChildren))
	}
	f.claim(t, introRun, introChildren[0])
	if err := f.store.PublishAnalysisAbstention(f.ctx, introChildren[0], f.fence(introChildren[0]), "insufficient_cohort"); err != nil {
		t.Fatal(err)
	}
	if _, skipped := admitWith(TaskIntroAnalysisKey, sel, AnalysisAdmissionOptions{SkipSettled: true}); len(skipped) != 0 {
		t.Fatalf("settled intro cohort admitted %d children, want 0", len(skipped))
	}
	forceSel := sel
	forceSel.Force = true
	if _, forced := admitWith(TaskIntroAnalysisKey, forceSel, AnalysisAdmissionOptions{SkipSettled: true}); len(forced) != 1 {
		t.Fatalf("forced intro admission created %d children, want 1", len(forced))
	}

	// 2. Preview generation: publish previews for both items, verify SkipSettled skips when cached
	// and re-admits when PreviewCached reports eviction.
	prevRun, prevChildren := admitWith(TaskPreviewGenerationKey, sel, AnalysisAdmissionOptions{SkipSettled: true})
	if len(prevChildren) != 2 {
		t.Fatalf("cold preview admission created %d children, want 2", len(prevChildren))
	}
	cachedKeys := make(map[string]string)
	for _, child := range prevChildren {
		f.claim(t, prevRun, child)
		work, err := f.store.GetAnalysisWork(f.ctx, child, f.fence(child))
		if err != nil {
			t.Fatal(err)
		}
		pubs := analysisWorkPreviewVariants(t, work)
		if err := f.store.PublishAnalysisPreview(f.ctx, child, f.fence(child), pubs); err != nil {
			t.Fatal(err)
		}
		for _, p := range pubs {
			cachedKeys[p.CacheKey] = p.Seal
		}
	}
	allCached := func(key, seal string) bool { return cachedKeys[key] == seal && seal != "" }
	if _, skipped := admitWith(TaskPreviewGenerationKey, sel, AnalysisAdmissionOptions{SkipSettled: true, PreviewCached: allCached}); len(skipped) != 0 {
		t.Fatalf("settled cached previews admitted %d children, want 0", len(skipped))
	}
	noneCached := func(string, string) bool { return false }
	if _, evicted := admitWith(TaskPreviewGenerationKey, sel, AnalysisAdmissionOptions{SkipSettled: true, PreviewCached: noneCached}); len(evicted) != 2 {
		t.Fatalf("evicted previews admitted %d children, want 2", len(evicted))
	}

	// 3. Credits analysis: publish results for both episodes, verify SkipSettled creates 0 children.
	credRun, credChildren := admitWith(TaskCreditsAnalysisKey, sel, AnalysisAdmissionOptions{SkipSettled: true})
	if len(credChildren) != 1 {
		t.Fatalf("cold credits admission created %d children, want 1", len(credChildren))
	}
	f.claim(t, credRun, credChildren[0])
	credWork, err := f.store.GetAnalysisWork(f.ctx, credChildren[0], f.fence(credChildren[0]))
	if err != nil {
		t.Fatal(err)
	}
	values := storedCreditsWorkValues(t, credWork, false)
	if err := f.store.PublishCreditsAnalysis(f.ctx, credChildren[0], f.fence(credChildren[0]), values, nil); err != nil {
		t.Fatal(err)
	}
	if _, skipped := admitWith(TaskCreditsAnalysisKey, sel, AnalysisAdmissionOptions{SkipSettled: true}); len(skipped) != 0 {
		t.Fatalf("settled credits cohort admitted %d children, want 0", len(skipped))
	}
}

func TestPrepareAnalysisSkipSettledConvergesAfterRepeatedFailures(t *testing.T) {
	f := newAnalysisWorkFixture(t, 2)

	admitWith := func(t *testing.T, key string, selection AnalysisSelection, opts AnalysisAdmissionOptions) (string, []string) {
		t.Helper()
		runID, err := randomID()
		if err != nil {
			t.Fatal(err)
		}
		taskID, err := randomID()
		if err != nil {
			t.Fatal(err)
		}
		input, _ := json.Marshal(selection)
		execution := analysisAdmissionTestIntroExecution()
		switch key {
		case TaskPreviewGenerationKey:
			execution = analysisAdmissionTestPreviewExecution()
		case TaskCreditsAnalysisKey:
			execution = analysisAdmissionTestCreditsExecution()
		}
		err = f.store.WithOwnedTx(f.ctx, func(tx OwnedTx) error {
			binding, err := PrepareAnalysisWithOptions(tx, key, selection, execution, opts)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE task_runs SET state='completed',finished_at=clock_timestamp() WHERE task_key=$1 AND state IN ('pending','running')`, key); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO task_definitions(id,key,name) VALUES($1,$2,'Analysis failure backoff fixture') ON CONFLICT(key) DO UPDATE SET name=EXCLUDED.name`, taskID, key); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO task_runs(id,task_id,state,source,actor_user_id,actor_session_id,actor_kind,task_key,task_name,analysis_input,analysis_config_fingerprint)
				VALUES($1,(SELECT id FROM task_definitions WHERE key=$2),'pending','manual',$3,$4,'admin',$2,'Analysis failure backoff fixture',$5,$6)`,
				runID, key, f.actor.User.ID, f.actor.SessionID, input, binding.ConfigurationFingerprint); err != nil {
				return err
			}
			if err := binding.Bind(tx, runID); err != nil {
				return err
			}
			_, err = binding.SnapshotChildren(tx, runID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := f.pool.Query(f.ctx, `SELECT id FROM task_run_children WHERE run_id=$1 ORDER BY ordinal`, runID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var children []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			children = append(children, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return runID, children
	}

	markChildren := func(t *testing.T, state string, children []string) {
		t.Helper()
		if _, err := f.pool.Exec(f.ctx, `UPDATE task_run_children SET state=$1,finished_at=clock_timestamp() WHERE id=ANY($2::text[])`, state, children); err != nil {
			t.Fatal(err)
		}
	}

	sel := AnalysisSelection{LibraryIDs: []string{f.library.ID}}

	for _, tc := range []struct {
		key          string
		wantChildren int
	}{
		{TaskIntroAnalysisKey, 1},
		{TaskCreditsAnalysisKey, 1},
		{TaskPreviewGenerationKey, 2},
	} {
		t.Run(tc.key, func(t *testing.T) {
			// Transient interruptions/cancellations do not exhaust the automatic failure budget.
			_, interrupted := admitWith(t, tc.key, sel, AnalysisAdmissionOptions{SkipSettled: true})
			if len(interrupted) != tc.wantChildren {
				t.Fatalf("initial admission = %d, want %d", len(interrupted), tc.wantChildren)
			}
			markChildren(t, "interrupted", interrupted)

			_, cancelled := admitWith(t, tc.key, sel, AnalysisAdmissionOptions{SkipSettled: true})
			if len(cancelled) != tc.wantChildren {
				t.Fatalf("after interrupted admission = %d, want %d", len(cancelled), tc.wantChildren)
			}
			markChildren(t, "cancelled", cancelled)

			// 1st failed attempt: automatic retry is still allowed once.
			_, fail1 := admitWith(t, tc.key, sel, AnalysisAdmissionOptions{SkipSettled: true})
			if len(fail1) != tc.wantChildren {
				t.Fatalf("before first failure admission = %d, want %d", len(fail1), tc.wantChildren)
			}
			markChildren(t, "failed", fail1)

			// 2nd failed attempt: budget reached, automatic admission must converge to 0.
			_, fail2 := admitWith(t, tc.key, sel, AnalysisAdmissionOptions{SkipSettled: true})
			if len(fail2) != tc.wantChildren {
				t.Fatalf("after 1st failure admission = %d, want %d", len(fail2), tc.wantChildren)
			}
			markChildren(t, "failed", fail2)

			if _, settled := admitWith(t, tc.key, sel, AnalysisAdmissionOptions{SkipSettled: true}); len(settled) != 0 {
				t.Fatalf("after %d failures automatic admission = %d, want 0", analysisAutomaticMaxFailures, len(settled))
			}

			// Manual / Force runs still admit previously failed targets.
			forceSel := sel
			forceSel.Force = true
			if _, forced := admitWith(t, tc.key, forceSel, AnalysisAdmissionOptions{SkipSettled: true}); len(forced) != tc.wantChildren {
				t.Fatalf("forced admission after failures = %d, want %d", len(forced), tc.wantChildren)
			}
			if _, manual := admitWith(t, tc.key, sel, AnalysisAdmissionOptions{SkipSettled: false}); len(manual) != tc.wantChildren {
				t.Fatalf("manual admission after failures = %d, want %d", len(manual), tc.wantChildren)
			}
		})
	}

	// Changing publication_epoch re-opens automatic admission for previously failed items.
	if _, err := f.pool.Exec(f.ctx, `UPDATE analysis_settings SET publication_epoch=publication_epoch+1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, reopened := admitWith(t, TaskIntroAnalysisKey, sel, AnalysisAdmissionOptions{SkipSettled: true}); len(reopened) != 1 {
		t.Fatalf("after publication_epoch bump admission = %d, want 1", len(reopened))
	}
}
