package subtitlecache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExtractionCacheWorkerPoolNoHeadOfLineBlocking(t *testing.T) {
	cache, path, tool := subtitleCacheFixture(t)

	keyA1 := Key{Item: "item-a", Source: "src-a", Index: 1, Codec: "ass", Format: "ass", Tool: path}
	keyA2 := Key{Item: "item-a", Source: "src-a", Index: 2, Codec: "ass", Format: "ass", Tool: path}
	keyB := Key{Item: "item-b", Source: "src-b", Index: 1, Codec: "ass", Format: "ass", Tool: path}

	payloadA1 := []byte("source-a-track-1")
	payloadA2 := []byte("source-a-track-2")
	payloadB := []byte("source-b-track-1")

	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	var releaseAOnce sync.Once
	unblockA := func() { releaseAOnce.Do(func() { close(releaseA) }) }
	defer unblockA()

	var loadsA atomic.Int32
	loadA := func(ctx context.Context, _ *ExtractionTiming) (BundleResult, error) {
		loadsA.Add(1)
		close(startedA)
		select {
		case <-releaseA:
			return BundleResult{
				Tracks: []Track{
					{Index: 1, Codec: "ass", Format: "ass", Data: payloadA1},
					{Index: 2, Codec: "ass", Format: "ass", Data: payloadA2},
				},
			}, nil
		case <-ctx.Done():
			return BundleResult{}, ctx.Err()
		}
	}

	type readResult struct {
		data []byte
		obs  CacheObservation
		err  error
	}
	doneA1 := make(chan readResult, 1)
	go func() {
		data, obs, err := cache.ReadBundle(context.Background(), "req-a1", keyA1, tool, "", 5*time.Second, loadA)
		doneA1 <- readResult{data: data, obs: obs, err: err}
	}()
	waitSubtitleCache(t, startedA)

	if m := cache.Metrics(); m.InFlight != 1 || m.Queued != 0 {
		t.Fatalf("metrics while Source A is blocked = %+v, want InFlight=1 Queued=0", m)
	}

	// A second caller asking for a sibling track of Source A must coalesce onto
	// Source A's single in-flight extraction.
	doneA2 := make(chan readResult, 1)
	go func() {
		data, obs, err := cache.ReadBundle(context.Background(), "req-a2", keyA2, tool, "", 5*time.Second, loadA)
		doneA2 <- readResult{data: data, obs: obs, err: err}
	}()

	// While Source A is still blocked, Source B must run concurrently on another
	// worker and complete without head-of-line blocking.
	gotB, obsB, err := cache.ReadBundle(context.Background(), "req-b", keyB, tool, "", 2*time.Second, func(context.Context, *ExtractionTiming) (BundleResult, error) {
		return BundleResult{
			Tracks: []Track{{Index: 1, Codec: "ass", Format: "ass", Data: payloadB}},
		}, nil
	})
	if err != nil {
		t.Fatalf("Source B extraction failed while Source A was blocked: %v", err)
	}
	if !bytes.Equal(gotB, payloadB) || obsB.Lookup != "queued" {
		t.Fatalf("Source B unexpected result: data=%q obs=%+v", gotB, obsB)
	}

	// Source A must still be blocked when Source B finished.
	select {
	case res := <-doneA1:
		t.Fatalf("Source A completed before release: %+v", res)
	case res := <-doneA2:
		t.Fatalf("Source A sibling completed before release: %+v", res)
	default:
	}

	unblockA()

	select {
	case res := <-doneA1:
		if res.err != nil || !bytes.Equal(res.data, payloadA1) || res.obs.Lookup != "queued" {
			t.Fatalf("Source A track 1 unexpected result: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Source A track 1 did not complete after release")
	}

	select {
	case res := <-doneA2:
		if res.err != nil || !bytes.Equal(res.data, payloadA2) {
			t.Fatalf("Source A track 2 unexpected result: %+v", res)
		}
		if res.obs.Lookup != "joined" && res.obs.Lookup != "hit" {
			t.Fatalf("Source A track 2 expected joined/hit lookup, got %+v", res.obs)
		}
		if res.obs.ID != "req-a1" {
			t.Fatalf("Source A track 2 expected attempt ID req-a1, got %+v", res.obs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Source A track 2 did not complete after release")
	}

	if loads := loadsA.Load(); loads != 1 {
		t.Fatalf("Source A loader invoked %d times, want 1", loads)
	}
	if m := cache.Metrics(); m.InFlight != 0 || m.Queued != 0 {
		t.Fatalf("metrics after completion = %+v, want InFlight=0 Queued=0", m)
	}
}

func TestExtractionCacheWorkerPoolConcurrentCapacityAndMetrics(t *testing.T) {
	cache, path, tool := subtitleCacheFixture(t)

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	started := make([]chan struct{}, subtitleExtractionWorkers)
	activeEntries := make([]*ExtractionEntry, subtitleExtractionWorkers)
	for i := range subtitleExtractionWorkers {
		started[i] = make(chan struct{})
		idx := i
		key := Key{Item: fmt.Sprintf("item-%d", idx), Source: fmt.Sprintf("src-%d", idx), Index: 1, Codec: "ass", Format: "ass", Tool: path}
		entry, lookup, err := cache.findOrQueueBundle(key, tool, "", func(ctx context.Context, _ *ExtractionTiming) (BundleResult, error) {
			close(started[idx])
			select {
			case <-release:
				return BundleResult{
					Tracks: []Track{{Index: 1, Codec: "ass", Format: "ass", Data: fmt.Appendf(nil, "payload-%d", idx)}},
				}, nil
			case <-ctx.Done():
				return BundleResult{}, ctx.Err()
			}
		}, fmt.Sprintf("req-%d", idx))
		if err != nil || lookup != "queued" {
			t.Fatalf("queue worker %d: lookup=%q err=%v", idx, lookup, err)
		}
		activeEntries[idx] = entry
	}

	for i := range subtitleExtractionWorkers {
		waitSubtitleCache(t, started[i])
	}

	if m := cache.Metrics(); m.InFlight != subtitleExtractionWorkers || m.Queued != 0 {
		t.Fatalf("metrics with full worker pool = %+v, want InFlight=%d Queued=0", m, subtitleExtractionWorkers)
	}

	extraKey := Key{Item: "item-extra", Source: "src-extra", Index: 1, Codec: "ass", Format: "ass", Tool: path}
	extraEntry, lookup, err := cache.findOrQueueBundle(extraKey, tool, "", func(context.Context, *ExtractionTiming) (BundleResult, error) {
		return BundleResult{
			Tracks: []Track{{Index: 1, Codec: "ass", Format: "ass", Data: []byte("payload-extra")}},
		}, nil
	}, "req-extra")
	if err != nil || lookup != "queued" {
		t.Fatalf("queue extra work: lookup=%q err=%v", lookup, err)
	}

	// Metrics must report exact running workers (not len(inflightSources), which
	// also includes the queued bundle entry).
	if m := cache.Metrics(); m.InFlight != subtitleExtractionWorkers || m.Queued != 1 {
		t.Fatalf("metrics with 1 queued behind full pool = %+v, want InFlight=%d Queued=1", m, subtitleExtractionWorkers)
	}

	unblock()

	for i, entry := range activeEntries {
		waitSubtitleCache(t, entry.ready)
		data, _, err := cache.ReadBundle(context.Background(), "", entry.key, tool, "", time.Second, nil)
		want := fmt.Sprintf("payload-%d", i)
		if err != nil || string(data) != want {
			t.Fatalf("worker %d result = %q, %v; want %q", i, data, err, want)
		}
	}
	waitSubtitleCache(t, extraEntry.ready)
	extraData, _, err := cache.ReadBundle(context.Background(), "", extraKey, tool, "", time.Second, nil)
	if err != nil || string(extraData) != "payload-extra" {
		t.Fatalf("extra entry result = %q, %v; want %q", extraData, err, "payload-extra")
	}
	if m := cache.Metrics(); m.InFlight != 0 || m.Queued != 0 {
		t.Fatalf("metrics after pool drained = %+v, want InFlight=0 Queued=0", m)
	}
}

func TestExtractionCacheCloseDrainsMultipleActiveWorkers(t *testing.T) {
	cache := NewExtractionCache(nil, nil)
	path, tool := subtitleCacheTestTool(t)

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer func() {
		unblock()
		_ = cache.Close(context.Background())
	}()

	started := make([]chan struct{}, subtitleExtractionWorkers)
	canceled := make([]chan struct{}, subtitleExtractionWorkers)
	var exited atomic.Int32

	for i := range subtitleExtractionWorkers {
		started[i] = make(chan struct{})
		canceled[i] = make(chan struct{})
		idx := i
		key := Key{Item: fmt.Sprintf("close-item-%d", idx), Source: fmt.Sprintf("close-src-%d", idx), Tool: path}
		if _, _, err := cache.findOrQueue(key, tool, func(ctx context.Context, _ *ExtractionTiming) ([]byte, error) {
			close(started[idx])
			<-ctx.Done()
			close(canceled[idx])
			<-release
			exited.Add(1)
			return nil, ctx.Err()
		}, fmt.Sprintf("close-req-%d", idx)); err != nil {
			t.Fatalf("queue close worker %d: %v", idx, err)
		}
	}

	for i := range subtitleExtractionWorkers {
		waitSubtitleCache(t, started[i])
	}
	if m := cache.Metrics(); m.InFlight != subtitleExtractionWorkers {
		t.Fatalf("InFlight before Close = %d, want %d", m.InFlight, subtitleExtractionWorkers)
	}

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer shortCancel()
	if err := cache.Close(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bounded Close returned %v, want context.DeadlineExceeded", err)
	}

	for i := range subtitleExtractionWorkers {
		waitSubtitleCache(t, canceled[i])
	}
	if got := exited.Load(); got != 0 {
		t.Fatalf("workers exited before release: %d", got)
	}

	unblock()

	drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer drainCancel()
	if err := cache.Close(drainCtx); err != nil {
		t.Fatalf("Close after releasing all workers returned %v", err)
	}
	if got := exited.Load(); got != subtitleExtractionWorkers {
		t.Fatalf("workers exited after Close = %d, want %d", got, subtitleExtractionWorkers)
	}
	if m := cache.Metrics(); m.InFlight != 0 || m.Queued != 0 {
		t.Fatalf("metrics after Close = %+v, want InFlight=0 Queued=0", m)
	}
}

func TestExtractionCacheRetireSourceWaitsForMultipleConcurrentWorkers(t *testing.T) {
	cache, path, tool := subtitleCacheFixture(t)

	started := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	canceled := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	release := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	var once [2]sync.Once
	unblock := func(i int) { once[i].Do(func() { close(release[i]) }) }
	defer func() {
		unblock(0)
		unblock(1)
	}()

	for i := range 2 {
		idx := i
		key := Key{Item: "shared-item", Source: "shared-src", Index: idx + 1, Codec: "ass", Format: "ass", Tool: path}
		if _, _, err := cache.findOrQueue(key, tool, func(ctx context.Context, _ *ExtractionTiming) ([]byte, error) {
			close(started[idx])
			<-ctx.Done()
			close(canceled[idx])
			<-release[idx]
			return nil, ctx.Err()
		}, ""); err != nil {
			t.Fatalf("queue track %d: %v", idx+1, err)
		}
	}

	waitSubtitleCache(t, started[0])
	waitSubtitleCache(t, started[1])

	join := cache.RetireSource("shared-item", "shared-src")
	if join == nil {
		t.Fatal("RetireSource returned nil for active workers")
	}
	waitSubtitleCache(t, canceled[0])
	waitSubtitleCache(t, canceled[1])

	waitDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		waitDone <- join.WaitRetirement(ctx)
	}()

	// Releasing only one of the two concurrent workers must not complete retirement.
	unblock(0)
	select {
	case err := <-waitDone:
		t.Fatalf("WaitRetirement returned while second worker was still active: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	unblock(1)
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("WaitRetirement returned %v after both workers exited", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitRetirement did not complete after both workers exited")
	}
}
