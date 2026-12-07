//go:build linux

package transcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/diagnostics"
)

func cacheAccountingWaitFixture(t *testing.T, tune func(*Options)) (*Manager, *managedJob, func()) {
	t.Helper()
	options := managerTestOptions(t, func(_ context.Context, _, dir string, _ *os.File, _ Plan, _ int, _ func(Progress)) (RunResult, error) {
		return RunResult{}, publishManagerTestOutput(dir, 188)
	})
	options.IdleTimeout, options.pollInterval = time.Hour, 250*time.Millisecond
	if tune != nil {
		tune(&options)
	}
	m := newTestManager(t, options)
	job := addJobLockingOutput(t, m, 1, false)
	// Use a real bounded census. Keep subsequent maintenance behind the
	// filesystem lifetime gate, without delaying admission under Manager.mu.
	m.filesMu.Lock()
	var once sync.Once
	release := func() { once.Do(m.filesMu.Unlock) }
	t.Cleanup(release)
	for n := 1; n <= 24; n++ {
		writeCacheTestFile(t, filepath.Join(m.cache.RootPath(), job.record.ID, fmt.Sprintf("segment-%06d.ts", n)), "payload")
	}
	observed, err := m.cache.MaintainPlanJob(job.record.ID, job.record.Spec.Plan, 6)
	if err != nil || !observed.pending {
		t.Fatalf("bounded native inventory was not pending: %+v, %v", observed, err)
	}
	m.mu.Lock()
	m.setAccountingPendingLocked(job, true)
	m.bytes += max(0, observed.bytes-job.record.OutputBytes)
	job.record.OutputBytes = max(job.record.OutputBytes, observed.bytes)
	m.mu.Unlock()
	return m, job, release
}

type cacheAccountingWaitResult struct {
	record  Record
	err     error
	failure diagnostics.PlaybackFailure
	elapsed time.Duration
}

func startCacheAccountingWait(t *testing.T, m *Manager, ctx context.Context, spec Spec) (*os.File, <-chan cacheAccountingWaitResult) {
	t.Helper()
	input := managerTestInput(t)
	results := make(chan cacheAccountingWaitResult, 1)
	go func() {
		var f diagnostics.PlaybackFailure
		start := time.Now()
		record, err := m.Ensure(diagnostics.WithPlaybackFailureCapture(WithCacheAccountingWait(ctx), &f), spec, input)
		results <- cacheAccountingWaitResult{record, err, f, time.Since(start)}
	}()
	return input, results
}

func observeCacheAccountingWait(t *testing.T, m *Manager, after chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		changed, jobs := m.accountingChanged, len(m.jobs)
		m.mu.Unlock()
		if jobs != 1 {
			t.Fatal("an accounting waiter reserved a job before clearance")
		}
		if changed != nil && changed != after {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("admission never subscribed to the pending cache state")
}

func readCacheAccountingWait(t *testing.T, results <-chan cacheAccountingWaitResult) cacheAccountingWaitResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(4 * time.Second):
		t.Fatal("admission did not finish in a bounded window")
		return cacheAccountingWaitResult{}
	}
}

func requireCacheAccountingRejection(t *testing.T, m *Manager, input *os.File, result cacheAccountingWaitResult, want error) {
	t.Helper()
	if !errors.Is(result.err, want) || result.record.ID != "" {
		t.Fatalf("unexpected result: %+v, want %v", result, want)
	}
	assertManagerInputClosed(t, input)
	repo := m.options.Repository.(*managerTestRepository)
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if len(repo.records) != 0 {
		t.Fatal("a rejected admission reached durable creation")
	}
}

type accountingRoute struct {
	close func() error
}

func (r accountingRoute) Context(ctx context.Context) context.Context { return ctx }
func (r accountingRoute) Close() error                                { return r.close() }

func TestManagerCacheAccountingWait(t *testing.T) {
	spec := managerTestSpec(2)
	t.Run("actual_census_drains", func(t *testing.T) {
		m, _, release := cacheAccountingWaitFixture(t, nil)
		input, results := startCacheAccountingWait(t, m, context.Background(), spec)
		observeCacheAccountingWait(t, m, nil)
		otherInput, otherResults := startCacheAccountingWait(t, m, context.Background(), spec)
		release()
		result := readCacheAccountingWait(t, results)
		if result.err != nil || result.record.ID == "" || result.failure.Stage != "" {
			t.Fatalf("drained census did not resume admission: %+v", result)
		}
		if other := readCacheAccountingWait(t, otherResults); other.err != nil || other.record.ID != result.record.ID {
			t.Fatalf("concurrent admission did not reuse the exact job: %+v", other)
		}
		finished := managerTestWaitFinished(t, m, result.record.ID)
		if finished.State != "completed" {
			t.Fatalf("resumed producer state = %s", finished.State)
		}
		handle, err := m.TryOpen(finished.Spec.Scope, finished.ID, "segment-000000.ts")
		if err != nil {
			t.Fatal(err)
		}
		info, err := handle.Stat()
		_ = handle.Close()
		if err != nil || info.Size() != 188 {
			t.Fatalf("resumed job did not publish its segment: %v", err)
		}
		assertManagerInputClosed(t, input)
		assertManagerInputClosed(t, otherInput)
	})
	t.Run("wait_budget_survives_wakeups", func(t *testing.T) {
		m, _, _ := cacheAccountingWaitFixture(t, nil)
		input, results := startCacheAccountingWait(t, m, context.Background(), spec)
		observeCacheAccountingWait(t, m, nil)
		// Simulate other relevant accounting notifications while the census
		// is still incomplete. Restarting a timer on each wake must fail.
		for range 3 {
			time.Sleep(210 * time.Millisecond)
			m.mu.Lock()
			prior := m.accountingChanged
			m.notifyAccountingChangedLocked()
			m.mu.Unlock()
			observeCacheAccountingWait(t, m, prior)
		}
		result := readCacheAccountingWait(t, results)
		requireCacheAccountingRejection(t, m, input, result, ErrCacheAccountingWaitTimeout)
		if result.err != ErrCacheAccountingWaitTimeout || !errors.Is(result.err, ErrOutputUnavailable) || result.elapsed < cacheAccountingWaitBudget ||
			result.elapsed > 1450*time.Millisecond || result.failure != (diagnostics.PlaybackFailure{Stage: "hls_cache_accounting", ErrorClass: "accounting_pending"}) {
			t.Fatalf("incorrect timeout or classification: %+v", result)
		}
	})
	t.Run("late_census_clear_cannot_admit", func(t *testing.T) {
		m, job, _ := cacheAccountingWaitFixture(t, nil)
		input, results := startCacheAccountingWait(t, m, context.Background(), spec)
		observeCacheAccountingWait(t, m, nil)
		m.mu.Lock()
		// Hold the observation mutex through expiry, then clear the census
		// before the waiter can examine the new state.
		time.Sleep(cacheAccountingWaitBudget + 20*time.Millisecond)
		m.setAccountingPendingLocked(job, false)
		m.mu.Unlock()
		result := readCacheAccountingWait(t, results)
		requireCacheAccountingRejection(t, m, input, result, ErrCacheAccountingWaitTimeout)
		if result.err != ErrCacheAccountingWaitTimeout {
			t.Fatalf("late clearance did not produce a clean timeout: %v", result.err)
		}
	})
	for _, tc := range []struct {
		name   string
		want   error
		class  string
		change func(*Manager, *managedJob, context.CancelFunc)
	}{
		{"cancel", context.Canceled, "", func(_ *Manager, _ *managedJob, cancel context.CancelFunc) { cancel() }},
		{"unknown", ErrOutputUnavailable, "accounting_unknown", func(m *Manager, job *managedJob, _ context.CancelFunc) {
			m.mu.Lock()
			m.markAccountingUnknownLocked(job)
			m.mu.Unlock()
		}},
		{"unhealthy", ErrOutputUnavailable, "cache_unavailable", func(m *Manager, _ *managedJob, _ context.CancelFunc) {
			m.mu.Lock()
			m.markCacheFailedLocked()
			m.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, job, _ := cacheAccountingWaitFixture(t, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			input, results := startCacheAccountingWait(t, m, ctx, spec)
			observeCacheAccountingWait(t, m, nil)
			tc.change(m, job, cancel)
			result := readCacheAccountingWait(t, results)
			requireCacheAccountingRejection(t, m, input, result, tc.want)
			if errors.Is(result.err, ErrCacheAccountingWaitTimeout) || result.failure.ErrorClass != tc.class || result.elapsed >= cacheAccountingWaitBudget {
				t.Fatalf("hard failure or cancellation was presented as transient: %+v", result)
			}
		})
	}
	t.Run("shutdown", func(t *testing.T) {
		m, _, release := cacheAccountingWaitFixture(t, nil)
		input, results := startCacheAccountingWait(t, m, context.Background(), spec)
		observeCacheAccountingWait(t, m, nil)
		closed := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			closed <- m.Close(ctx)
		}()
		result := readCacheAccountingWait(t, results)
		release()
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
		requireCacheAccountingRejection(t, m, input, result, ErrManagerClosed)
	})
	t.Run("parent_deadline", func(t *testing.T) {
		m, _, _ := cacheAccountingWaitFixture(t, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		input, results := startCacheAccountingWait(t, m, ctx, spec)
		requireCacheAccountingRejection(t, m, input, readCacheAccountingWait(t, results), context.DeadlineExceeded)
	})
	t.Run("rechecks_space_and_source", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			want       error
			space      int64
			revalidate error
		}{
			{"free_space", ErrQuota, 1 << 60, nil},
			{"source_revoked", ErrInvalidInput, 1, ErrInvalidInput},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var prepares, closes atomic.Int32
				m, _, release := cacheAccountingWaitFixture(t, func(o *Options) {
					o.MinFreeBytes = tc.space
					o.SourceRead = func(_ context.Context, _ context.Context, _ Spec, input *os.File) (SourceReadLifetime, error) {
						count := prepares.Add(1)
						if count == 2 && closes.Load() != 0 {
							return nil, errors.New("old source owner retired before replacement")
						}
						if count > 1 && tc.revalidate != nil {
							return nil, tc.revalidate
						}
						return accountingRoute{func() error {
							closes.Add(1)
							if tc.revalidate != nil {
								_, err := input.Stat()
								if !errors.Is(err, os.ErrClosed) {
									return errors.New("last source owner retired before its descriptor")
								}
							}
							return nil
						}}, nil
					}
				})
				input, results := startCacheAccountingWait(t, m, context.Background(), spec)
				observeCacheAccountingWait(t, m, nil)
				release()
				result := readCacheAccountingWait(t, results)
				requireCacheAccountingRejection(t, m, input, result, tc.want)
				wantCloses := int32(2)
				if tc.revalidate != nil {
					wantCloses = 1
				}
				if result.err != tc.want || prepares.Load() != 2 || closes.Load() != wantCloses || result.failure.ErrorClass != "" {
					t.Fatalf("authority was not renewed, or an earlier observation hid the failure: %+v", result)
				}
			})
		}
	})
	t.Run("mixed_input_cleanup_is_not_a_clean_timeout", func(t *testing.T) {
		cleanupErr := errors.New("test source retirement failed")
		m, _, _ := cacheAccountingWaitFixture(t, func(o *Options) {
			o.SourceRead = func(context.Context, context.Context, Spec, *os.File) (SourceReadLifetime, error) {
				return accountingRoute{func() error { return cleanupErr }}, nil
			}
		})
		input, results := startCacheAccountingWait(t, m, context.Background(), spec)
		result := readCacheAccountingWait(t, results)
		requireCacheAccountingRejection(t, m, input, result, cleanupErr)
		if result.err == ErrCacheAccountingWaitTimeout || !errors.Is(result.err, ErrOutputUnavailable) {
			t.Fatalf("joined cleanup error was classified as a clean wait timeout: %v", result.err)
		}
	})
}

func TestManagerCacheAccountingReclaimReleasesLocksOnAbnormalStopCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func()
	}{
		{"panic", func() { panic("abnormal Stop check") }},
		{"goexit", runtime.Goexit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := managerTestOptions(t, nil)
			options.PlaybackStopped = func(Spec) bool { tc.stop(); return false }
			m := newJobLockingManagerWithOptions(t, options)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				defer func() { _ = recover() }()
				_, _, _ = m.reclaimForAdmission(context.Background(), managerTestSpec(2), true)
			}()
			managerAccessWait(t, finished, "an abnormal Stop callback to unwind")
			if !m.mu.TryLock() {
				// The worker already exited. Release the failed test's lock so
				// the fixture can shut its real manager down.
				m.mu.Unlock()
				t.Fatal("an abnormal Stop callback stranded the manager lock")
			}
			failed := m.cacheFailed
			m.mu.Unlock()
			if !failed || !m.filesMu.TryLock() {
				t.Fatal("an abnormal Stop callback lost its fence or retained the filesystem lock")
			}
			m.filesMu.Unlock()
		})
	}
}

func TestManagerCacheAccountingWaitAfterFilesystemProbe(t *testing.T) {
	var checks atomic.Int32
	beforeProbe := make(chan struct{})
	options := managerTestOptions(t, nil)
	options.PlaybackStopped = func(Spec) bool {
		if checks.Add(1) == 1 {
			close(beforeProbe)
		}
		return false
	}
	m := newJobLockingManagerWithOptions(t, options)
	job := addJobLockingOutput(t, m, 1, false)
	m.filesMu.Lock()
	var once sync.Once
	release := func() { once.Do(m.filesMu.Unlock) }
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, results := startCacheAccountingWait(t, m, ctx, managerTestSpec(2))
	managerAccessWait(t, beforeProbe, "the first admission check")
	m.mu.Lock()
	m.setAccountingPendingLocked(job, true)
	m.mu.Unlock()
	release()
	observeCacheAccountingWait(t, m, nil)
	if !m.filesMu.TryLock() {
		t.Fatal("post-filesystem accounting wait retained a filesystem gate")
	}
	m.filesMu.Unlock()
	if checks.Load() < 2 {
		t.Fatal("post-filesystem accounting wait missed the final check")
	}
	cancel()
	requireCacheAccountingRejection(t, m, input, readCacheAccountingWait(t, results), context.Canceled)
}
