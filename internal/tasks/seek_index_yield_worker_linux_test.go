//go:build linux

package tasks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
)

type seekYieldProbe struct{}

func (seekYieldProbe) CacheVersion() int             { return media.CurrentProbeVersion }
func (seekYieldProbe) ProbeFileJoinedContract() bool { return true }
func (seekYieldProbe) ProbeFile(_ context.Context, file *os.File) (media.Info, error) {
	info, err := file.Stat()
	if err != nil {
		return media.Info{}, err
	}
	return media.Info{Container: "mov,mp4", DurationTicks: 4 * media.TicksPerSecond, FormatStartKnown: true,
		Size: info.Size(), ProbeVersion: media.CurrentProbeVersion, FileChangeTimeNs: media.FileChangeTime(info),
		Streams: []media.Stream{{Index: 0, Codec: "h264", CodecType: "video", Width: 64, Height: 64,
			PixelFormat: "yuv420p", BitDepth: 8, TimeBase: "1/1000"}}}, nil
}

func TestSeekIndexYieldWorkerReleasesClaimAndKeepsSourceAge(t *testing.T) {
	ctx, pool, previous, _, actor, _ := taskRepository(t, 0)
	if err := previous.Close(ctx); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	path, marker, executable := filepath.Join(root, "Film.mp4"), filepath.Join(t.TempDir(), "analyzed"), filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(path, []byte("owned synthetic video"), 0600); err != nil {
		t.Fatal(err)
	}
	// Use the real process/FD gateway. A failing tool intentionally publishes
	// the normal no-index cooldown, making an actual attempted read observable.
	if err := os.WriteFile(executable, []byte(fmt.Sprintf(`#!/bin/sh
case "$*" in
-version) printf 'fixture ffmpeg\n';;
*framehash*) printf 'read\n' >> %q; exit 1;;
esac
`, marker)), 0700); err != nil {
		t.Fatal(err)
	}
	owner, err := library.New(pool, seekYieldProbe{}, []string{root}, library.WithDeferredVideoSeek(), library.WithSeekIndexYield())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := owner.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	registry, err := NewExecutorRegistry(ExecutorRegistration{Key: library.TaskVideoSeekIngestKey, Name: "Index seek points", Executor: libraryBatchTestExecutor{}})
	if err != nil {
		t.Fatal(err)
	}
	store, err := New(pool, owner, registry)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	lib, err := owner.CreateLibrary(ctx, "Yield source", "movies", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	scan := func() library.Job {
		t.Helper()
		admitted, err := owner.StartScan(ctx, lib.ID)
		if err != nil {
			t.Fatal(err)
		}
		wait, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			job, err := owner.GetJob(wait, admitted.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch job.Status {
			case "Completed":
				if job.FinishedAt == nil || job.Error != "" || job.Scanned != 1 {
					t.Fatalf("invalid scan completion: %+v", job)
				}
				return job
			case "Queued", "Running":
			default:
				t.Fatalf("scan ended in %s", job.Status)
			}
			select {
			case <-wait.Done():
				t.Fatal("scan did not finish")
			case <-tick.C:
			}
		}
	}
	type stamp struct {
		item, job, revision string
		queued, completed   time.Time
	}
	read := func() stamp {
		t.Helper()
		var s stamp
		if err := pool.QueryRow(ctx, `SELECT q.item_id,q.scan_job_id,q.source_revision,q.queued_at,
			COALESCE(q.first_completed_at,j.finished_at) FROM video_seek_ingest q JOIN scan_jobs j ON j.id=q.scan_job_id`).
			Scan(&s.item, &s.job, &s.revision, &s.queued, &s.completed); err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := scan()
	original := read()
	warm := scan()
	pending := read()
	// An unchanged warm rescan skips rewriting video_seek_ingest when the row is
	// already queued under a completed scan job, preserving both source age and
	// the initial grace window.
	if original.job != first.ID || warm.ID == first.ID || pending.job != original.job || pending.revision != original.revision ||
		!pending.queued.Equal(original.queued) || !pending.completed.Equal(*first.FinishedAt) {
		t.Fatalf("a same-source warm scan refreshed the age or grace window: first=%s warm=%s original=%+v pending=%+v",
			first.ID, warm.ID, original, pending)
	}
	file, source, err := owner.OpenMedia(ctx, actor.Principal.User.ID, pending.item, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	// End the initial grace before this controlled playback demand. Backdate
	// only private fixture timestamps; never advance the host or server clock.
	if _, err := pool.Exec(ctx, `UPDATE video_seek_ingest SET queued_at=clock_timestamp()-interval '10 seconds',
		first_completed_at=clock_timestamp()-interval '5 seconds' WHERE item_id=$1`, pending.item); err != nil {
		t.Fatal(err)
	}
	startups := owner.SeekIndexStartupSource(source)
	start := func() *library.SeekIndexStartup {
		t.Helper()
		hint := startups.Begin(time.Now().Add(library.SeekIndexStartupWindow))
		if hint == nil {
			t.Fatal("verified source did not support a playback hint")
		}
		t.Cleanup(hint.Release)
		return hint
	}
	startupAt, err := store.ScheduleClock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InitializeSchedules(ctx, startupAt); err != nil {
		t.Fatal(err)
	}
	definition, err := store.GetByKey(ctx, library.TaskVideoSeekIngestKey)
	if err != nil || definition.CurrentRun == nil || definition.CurrentRun.Source != "startup" {
		t.Fatalf("startup did not admit pending seek work: %+v %v", definition.CurrentRun, err)
	}
	run, err := store.BeginRun(ctx, definition.CurrentRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.ListChildren(ctx, run.ID, Page{})
	if err != nil || len(page.Items) != 1 || page.Items[0].LibraryID != lib.ID {
		t.Fatalf("wrong seek child snapshot: %+v %v", page, err)
	}
	child := page.Items[0]
	claim := func(token string) Work {
		t.Helper()
		if _, err := store.claimExecution(ctx, run.ID, child.ID, token); err != nil {
			t.Fatal(err)
		}
		work, err := store.executionWork(ctx, run, child, token)
		if err != nil {
			t.Fatal(err)
		}
		return work
	}
	attempt := func(work Work, token string) error {
		return owner.BuildIngestedVideoSeekIndexes(ctx, child.ID, lib.ID, executable, work.Fence, func(p library.ProviderProgress) error {
			return store.updateExecutionProgress(ctx, run.ID, child.ID, token, Progress{Processed: p.Processed, Updated: p.Updated})
		})
	}
	const firstToken = "00000000000000000000000000000001"
	work := claim(firstToken)
	initialHint := start()
	cause := attempt(work, firstToken)
	if until, busy, ok := library.SeekIndexRetryOutcome(cause); !ok || busy || until.IsZero() {
		t.Fatalf("real worker did not report a clean yield: %v", cause)
	}
	if err := store.finishExecution(ctx, run.ID, child.ID, firstToken, cause, false); err != nil {
		t.Fatal(err)
	}
	var parked bool
	if err := pool.QueryRow(ctx, `SELECT state='waiting' AND executor_token IS NULL AND started_at IS NULL
		AND seek_not_before IS NOT NULL AND scanned=0 FROM task_run_children WHERE id=$1`, child.ID).Scan(&parked); err != nil || !parked {
		t.Fatalf("yield did not durably release its attempt: %v, %v", parked, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("yielded worker launched an analyzer")
	}
	initialHint.Release()
	// Simulate reaching the age cap while same-domain play demand is present.
	// Preserve the child identity; normal dispatch still requires a new token.
	if _, err := pool.Exec(ctx, `UPDATE video_seek_ingest SET queued_at=clock_timestamp()-interval '30 seconds' WHERE item_id=$1`, pending.item); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_run_children SET seek_not_before=clock_timestamp() WHERE id=$1`, child.ID); err != nil {
		t.Fatal(err)
	}
	current := claim(seekIndexYieldRetryToken)
	if err := owner.WithOwnedTx(ctx, work.Fence); !errors.Is(err, context.Canceled) {
		t.Fatalf("a displaced token could still publish: %v", err)
	}
	start()
	if err := attempt(current, seekIndexYieldRetryToken); err != nil {
		t.Fatalf("source still yielded at the original age cap: %v", err)
	}
	if err := store.finishExecution(ctx, run.ID, child.ID, seekIndexYieldRetryToken, nil, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "read\n" {
		t.Fatalf("resumed attempt did not analyze exactly once: %q, %v", data, err)
	}
	var cooldown bool
	if err := pool.QueryRow(ctx, `SELECT indexes IS NULL AND isfinite(retry_at) AND retry_at>clock_timestamp()+interval '23 hours'
		FROM video_seek_ingest WHERE item_id=$1`, pending.item).Scan(&cooldown); err != nil || !cooldown {
		t.Fatalf("normal no-index cooldown was confused with playback yield: %v, %v", cooldown, err)
	}
	finished, err := store.GetRun(ctx, run.ID)
	if err != nil || finished.State != RunCompleted || finished.Scanned != 1 || finished.Updated != 0 {
		t.Fatalf("retried attempt lost its single completion: %+v %v", finished, err)
	}
	if err := os.WriteFile(path, []byte("physically changed source with new length"), 0600); err != nil {
		t.Fatal(err)
	}
	replaced := scan()
	fresh := read()
	if fresh.item != pending.item || fresh.job != replaced.ID || fresh.revision == pending.revision ||
		!fresh.queued.After(original.queued) || !fresh.completed.Equal(*replaced.FinishedAt) {
		t.Fatal("replacement source inherited the prior revision's age")
	}
	if err := pool.QueryRow(ctx, `SELECT retry_at='-infinity' FROM video_seek_ingest WHERE item_id=$1`, fresh.item).Scan(&cooldown); err != nil || !cooldown {
		t.Fatalf("replacement source inherited the prior retry: %v, %v", cooldown, err)
	}
}
