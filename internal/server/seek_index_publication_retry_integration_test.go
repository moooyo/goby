//go:build linux

package server

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/tasks"
)

// Stop the test worker just before its tentative write, after it has given up
// its analysis read lease. The test can now fill the exact publication lane
// with real independently owned foreground phases, not an injected error.
type seekPublicationCheckpoint struct {
	item  atomic.Pointer[string]
	enter chan chan struct{}
}

func (p *seekPublicationCheckpoint) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	item := p.item.Load()
	if item == nil || !strings.HasPrefix(q.SQL, "UPDATE video_seek_ingest SET indexes=") || len(q.Args) == 0 || q.Args[0] != *item {
		return ctx
	}
	proceed := make(chan struct{})
	select {
	case p.enter <- proceed:
	case <-ctx.Done():
		return ctx
	}
	select {
	case <-proceed:
	case <-ctx.Done():
	}
	return ctx
}

func (*seekPublicationCheckpoint) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func holdSeekPublicationLane(t *testing.T, ctx context.Context, readers []*library.MediaSourceReadIO) func() {
	t.Helper()
	stop := make(chan struct{})
	finished := make(chan error, len(readers))
	entered := make(chan struct{}, len(readers))
	var once sync.Once
	release := func() {
		t.Helper()
		once.Do(func() {
			close(stop)
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			for range readers {
				select {
				case err := <-finished:
					if err != nil {
						t.Error(err)
					}
				case <-timer.C:
					t.Error("foreground test readers did not finish")
					return
				}
			}
		})
	}
	t.Cleanup(release)
	for _, reader := range readers {
		go func() {
			finished <- reader.Run(ctx, func(work context.Context) error {
				entered <- struct{}{}
				select {
				case <-stop:
					return nil
				case <-work.Done():
					return work.Err()
				}
			})
		}()
	}
	wait := time.NewTimer(3 * time.Second)
	defer wait.Stop()
	for range readers {
		select {
		case <-entered:
		case <-wait.C:
			t.Fatal("could not establish three foreground phases on the test root")
		}
	}
	return release
}

func TestHTTPSeekIndexPublicationRetryWithoutPlaybackYield(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refusals   int
		wantRun    tasks.RunState
		wantCode   string
		wantWrites int
	}{
		{"recovers automatically", 1, tasks.RunCompleted, "", 2},
		{"exhausts short budget", 4, tasks.RunFailed, "seek_publish_busy", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, accounts := newClientSessionHTTPAccounts(t)
			trace := &seekPublicationCheckpoint{enter: make(chan chan struct{})}
			poolConfig := f.pool.Config()
			poolConfig.ConnConfig.Tracer = trace
			pool, err := pgxpool.NewWithConfig(f.ctx, poolConfig)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			f.pool = pool
			root := t.TempDir()
			probe, _, ffmpeg, log := fastIngestFixtureTools(t, t.TempDir())
			cfg := f.cfg
			cfg.MediaRoots, cfg.FFprobePath, cfg.FFmpegPath = []string{root}, probe, ffmpeg
			cfg.FastLibraryIngest = true
			fastIngestReopen(t, f, cfg)
			if err := f.app.taskManager.Close(f.ctx); err != nil {
				t.Fatal(err)
			}
			paths := []string{filepath.Join(root, "First.mp4"), filepath.Join(root, "Second.mp4")}
			for _, path := range paths {
				writeFastIngestFile(t, path, []byte("owned seek retry fixture"), 0600)
			}
			lib, err := f.app.library.CreateLibrary(f.ctx, "Seek publication", "movies", []string{root})
			if err != nil {
				t.Fatal(err)
			}
			(&streamHTTPFixture{f: f}).rescan(t, lib.ID)
			first := fastIngestItem(t, f, accounts.viewer.userID, lib.ID, paths[0]).ID
			last := fastIngestItem(t, f, accounts.viewer.userID, lib.ID, paths[1]).ID
			if first > last {
				first, last = last, first
			}
			trace.item.Store(&last)
			file, source, err := f.app.library.OpenMedia(f.ctx, accounts.viewer.userID, first, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			const rootLaneCapacity = library.OriginalMediaReadRootOwnersLimit
			readers := make([]*library.MediaSourceReadIO, 0, rootLaneCapacity)
			for range rootLaneCapacity {
				reader, err := f.app.library.PrepareMediaSourceIO(f.ctx, source)
				if err != nil {
					t.Fatal(err)
				}
				readers = append(readers, reader)
				t.Cleanup(func() {
					if err := reader.Close(); err != nil {
						t.Error(err)
					}
				})
			}
			var scanID string
			if err := pool.QueryRow(f.ctx, `SELECT scan_job_id FROM video_seek_ingest WHERE item_id=$1`, last).Scan(&scanID); err != nil {
				t.Fatal(err)
			}
			// Admit the real scan event before starting the coordinator. Keep
			// unrelated executors idle so the only lane contention is explicit.
			registry, err := tasks.NewExecutorRegistry(tasks.ExecutorRegistration{
				Key: library.TaskVideoSeekIngestKey, Name: "Index seek points", Executor: videoSeekIngestExecutor{f.app},
			})
			if err != nil {
				t.Fatal(err)
			}
			store, err := tasks.New(pool, f.app.library, registry)
			if err != nil {
				t.Fatal(err)
			}
			if admitted, err := store.DispatchSystemEvents(f.ctx, tasks.MaxPageLimit); err != nil || !admitted {
				t.Fatalf("admit the completed scan event: %t %v", admitted, err)
			}
			definition, err := store.GetByKey(f.ctx, library.TaskVideoSeekIngestKey)
			if err != nil || definition.CurrentRun == nil || definition.CurrentRun.Source != "system_event" {
				t.Fatalf("missing automatic seek snapshot: %v", err)
			}
			runID := definition.CurrentRun.ID
			manager, err := tasks.NewManager(store, f.app.library, tasks.ManagerOptions{Logger: f.log})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				trace.item.Store(nil)
				if err := manager.Close(f.ctx); err != nil {
					t.Error(err)
				}
			}()
			var previousToken string
			attempts := tc.refusals
			if tc.wantRun == tasks.RunCompleted {
				attempts++
			}
			for index := range attempts {
				var proceed chan struct{}
				select {
				case proceed = <-trace.enter:
				case <-time.After(12 * time.Second):
					t.Fatalf("no automatic seek publication attempt %d", index+1)
				}
				var release func()
				func() {
					defer close(proceed)
					var token string
					var retries, processed, updated int
					if err := pool.QueryRow(f.ctx, `SELECT executor_token,seek_publish_retries,scanned,updated
						FROM task_run_children WHERE run_id=$1 AND library_id=$2 AND state='running'`, runID, lib.ID).
						Scan(&token, &retries, &processed, &updated); err != nil {
						t.Fatal(err)
					}
					if token == previousToken || retries != index || processed != 1 || updated != 1 {
						t.Fatalf("retry did not retain the run and committed sibling: retries=%d progress=%d/%d", retries, processed, updated)
					}
					previousToken = token
					if index < tc.refusals {
						release = holdSeekPublicationLane(t, f.ctx, readers)
					}
				}()
				if release == nil {
					continue
				}
				if index < 3 {
					scheduledTaskHTTPWait(t, &scheduledTaskHTTPFixture{serverFixture: f}, "clean publication rollback and waiting child", func() bool {
						var waiting bool
						if err := pool.QueryRow(f.ctx, `SELECT c.state='waiting' AND c.executor_token IS NULL AND c.started_at IS NULL
							AND c.seek_not_before IS NOT NULL AND c.seek_publish_retries=$2 AND c.scanned=1 AND c.updated=1
							AND q.indexes IS NULL AND q.retry_at='-infinity' FROM task_run_children c CROSS JOIN video_seek_ingest q
							WHERE c.run_id=$1 AND q.item_id=$3`, runID, index+1, last).Scan(&waiting); err != nil {
							t.Fatal(err)
						}
						return waiting
					})
				} else {
					fastIngestWaitRun(t, f, runID, tasks.RunFailed)
				}
				release()
			}
			fastIngestWaitRun(t, f, runID, tc.wantRun)
			var writes, pending, retries int
			var code string
			if err := pool.QueryRow(f.ctx, `SELECT c.seek_publish_retries,c.error_code,
				(SELECT count(*) FROM video_seek_ingest WHERE scan_job_id=$2 AND indexes IS NOT NULL),
				(SELECT count(*) FROM video_seek_ingest WHERE scan_job_id=$2 AND indexes IS NULL AND retry_at='-infinity')
				FROM task_run_children c WHERE c.run_id=$1`, runID, scanID).Scan(&retries, &code, &writes, &pending); err != nil {
				t.Fatal(err)
			}
			if writes != tc.wantWrites || pending != 2-writes || code != tc.wantCode || retries != min(tc.refusals, 3) ||
				strings.Count(fastIngestToolLog(t, log), "index\n") != attempts+1 {
				t.Fatalf("wrong terminal seek work: published=%d pending=%d retries=%d code=%q", writes, pending, retries, code)
			}
		})
	}
}
