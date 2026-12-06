package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
)

func newSubtitleExtractionCache(observe func(subtitlePreparationSettlement)) *subtitleExtractionCache {
	return newSubtitleExtractionCacheWithDisk(observe, nil)
}

func (c *subtitleExtractionCache) readBundle(ctx context.Context, key subtitleExtractionKey, tool os.FileInfo, toolDigest string, wait time.Duration, load subtitleBundleLoader) ([]byte, subtitleCacheObservation, error) {
	data, _, _, obs, err := c.readBundleWithParsed(ctx, key, tool, toolDigest, wait, load)
	return data, obs, err
}

func subtitleCacheFixture(t *testing.T) (*subtitleExtractionCache, string, os.FileInfo) {
	t.Helper()
	cache := newSubtitleExtractionCache(nil)
	path, tool := subtitleCacheTestTool(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := cache.close(ctx); err != nil {
			t.Errorf("close subtitle cache: %v", err)
		}
	})
	return cache, path, tool
}

func subtitleCacheTestTool(t *testing.T) (string, os.FileInfo) {
	t.Helper()
	tool := filepath.Join(t.TempDir(), "subtitle-tool")
	if err := os.WriteFile(tool, []byte("subtitle tool"), 0700); err != nil {
		t.Fatal(err)
	}
	return tool, subtitleCacheToolInfo(t, tool)
}

func subtitleCacheToolInfo(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func waitSubtitleCache(t *testing.T, ready <-chan struct{}) {
	t.Helper()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("subtitle work did not reach its expected state")
	}
}

func TestSubtitleExtractionCacheSharesDetachedWorkAndWitnesses(t *testing.T) {
	cache, path, tool := subtitleCacheFixture(t)
	key := subtitleExtractionKey{item: "item", source: "source", index: 5, codec: "ass", format: "ass", tool: path}
	start, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	raw := []byte("an immutable result")
	load := func(ctx context.Context, _ *subtitleExtractionTiming) ([]byte, error) {
		if calls.Add(1) != 1 {
			return nil, errors.New("duplicate extraction")
		}
		close(start)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return raw, nil
		}
	}
	if _, _, err := cache.read(context.Background(), key, tool, subtitleExtractionFastWait, nil); !errors.Is(err, errSubtitlePreparing) || calls.Load() != 0 {
		t.Fatal("a cold cache observation admitted extraction")
	}
	request, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, _, err := cache.read(request, key, tool, subtitleExtractionFastWait, load); result <- err }()
	waitSubtitleCache(t, start)
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled client held a request slot until extraction finished")
	}
	entry, _, err := cache.findOrQueue(key, tool, load, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.read(context.Background(), key, tool, subtitleExtractionFastWait, nil); !errors.Is(err, errSubtitlePreparing) {
		t.Fatal("a pending cache observation blocked on the worker or served partial data")
	}
	close(release)
	waitSubtitleCache(t, entry.ready)
	raw[0] = 'X'
	data, _, err := cache.read(context.Background(), key, tool, subtitleExtractionFastWait, load)
	if err != nil || string(data) != "an immutable result" || calls.Load() != 1 {
		t.Fatal("shared result did not survive the caller or was aliased to the worker buffer")
	}
	for _, other := range []subtitleExtractionKey{
		{item: key.item, source: key.source, index: 6, codec: key.codec, format: key.format, tool: key.tool},
		{item: key.item, source: key.source, index: key.index, codec: key.codec, format: "vtt", tool: key.tool},
		{item: key.item, source: "other", index: key.index, codec: key.codec, format: key.format, tool: key.tool},
	} {
		if _, _, err := cache.read(context.Background(), other, tool, subtitleExtractionFastWait, nil); !errors.Is(err, errSubtitlePreparing) {
			t.Fatal("an independently versioned track, format or source reused the cached result")
		}
	}
	if err := os.WriteFile(path, []byte("replacement subtitle tool"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.read(context.Background(), key, subtitleCacheToolInfo(t, path), subtitleExtractionFastWait, nil); !errors.Is(err, errSubtitlePreparing) {
		t.Fatal("a changed executable reused the cached result")
	}
}

func TestSubtitleExtractionCacheBoundsQueueAndJoinsRetirement(t *testing.T) {
	cache, path, tool := subtitleCacheFixture(t)
	key := subtitleExtractionKey{item: "matching", source: "source", tool: path}
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	load := func(ctx context.Context, _ *subtitleExtractionTiming) ([]byte, error) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
		return []byte("late result"), nil
	}
	running, _, err := cache.findOrQueue(key, tool, load, "")
	if err != nil {
		t.Fatal(err)
	}
	waitSubtitleCache(t, entered)
	ready := func(context.Context, *subtitleExtractionTiming) ([]byte, error) { return []byte("unaffected"), nil }
	var entries []*subtitleExtractionEntry
	for index := 1; index <= subtitleExtractionQueueSize; index++ {
		queued := key
		queued.index = index
		if index == 1 {
			queued.item = "unrelated"
		}
		entry, _, err := cache.findOrQueue(queued, tool, ready, "")
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
	if _, obs, err := cache.read(context.Background(), subtitleExtractionKey{item: "overflow", tool: path}, tool, subtitleExtractionFastWait, ready); !errors.Is(err, errSubtitleExtractionBusy) ||
		obs != (subtitleCacheObservation{lookup: "not_admitted"}) {
		t.Fatalf("a saturated queue assigned an attempt to rejected work: %+v, %v", obs, err)
	}
	if duplicate, lookup, err := cache.findOrQueue(key, tool, load, "waiter"); err != nil || duplicate != running || lookup != "joined" {
		t.Fatal("a saturated queue did not coalesce an admitted track")
	}
	join := cache.retireSource(key.item, key.source)
	waitSubtitleCache(t, canceled)
	if join != running {
		t.Fatal("publication did not join the exact active worker")
	}
	for _, entry := range entries[1:] {
		waitSubtitleCache(t, entry.ready)
	}
	select {
	case <-entries[0].ready:
		t.Fatal("unrelated queued work overtook the unfinished reader")
	case <-running.ready:
		t.Fatal("the source retired before actual worker return")
	default:
	}
	if _, _, err := cache.findOrQueue(key, tool, load, ""); !errors.Is(err, library.ErrSourceChanged) {
		t.Fatal("an extraction reopened while the retired worker had not joined")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := cache.close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bounded close did not wait for real cleanup: %v", err)
	}
	if _, _, err := cache.findOrQueue(key, tool, load, ""); !errors.Is(err, library.ErrUnavailable) {
		t.Fatal("closed cache admitted a worker")
	}
}

func TestSubtitleExtractionCacheFencesUncertainRetirement(t *testing.T) {
	cache := newSubtitleExtractionCache(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() { _ = cache.close(ctx) }()
	path := filepath.Join(t.TempDir(), "subtitle-tool")
	if err := os.WriteFile(path, []byte("subtitle tool"), 0700); err != nil {
		t.Fatal(err)
	}
	tool := subtitleCacheToolInfo(t, path)
	key := subtitleExtractionKey{item: "item", source: "source", tool: path}
	started := make(chan struct{})
	active, _, err := cache.findOrQueue(key, tool, func(ctx context.Context, _ *subtitleExtractionTiming) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return []byte("must not publish"), media.ErrProcessRetirementUnknown
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	waitSubtitleCache(t, started)
	join := cache.retireSource(key.item, key.source)
	if join != active || !errors.Is(join.waitRetirement(ctx), media.ErrProcessRetirementUnknown) {
		t.Fatal("source publication accepted an uncertain worker as retired")
	}
	if _, _, err := cache.read(ctx, subtitleExtractionKey{item: "next", tool: path}, tool, subtitleExtractionFastWait, func(context.Context, *subtitleExtractionTiming) ([]byte, error) {
		return []byte("must not run"), nil
	}); !errors.Is(err, library.ErrUnavailable) {
		t.Fatal("an uncertain retirement allowed a replacement worker")
	}
	if !errors.Is(cache.close(ctx), media.ErrProcessRetirementUnknown) {
		t.Fatal("shutdown did not retain the worker retirement fault")
	}
}

func TestSubtitleExtractionCacheLimitsRetentionAndNeverCachesAuthorityErrors(t *testing.T) {
	cache, path, tool := subtitleCacheFixture(t)
	load := func(context.Context, *subtitleExtractionTiming) ([]byte, error) {
		return bytes.Repeat([]byte("x"), media.MaxSubtitleExtractionBytes), nil
	}
	key := subtitleExtractionKey{item: "item", source: "source", tool: path}
	for index := 0; index <= subtitleExtractionBytes/media.MaxSubtitleExtractionBytes; index++ {
		key.index = index
		entry, _, err := cache.findOrQueue(key, tool, load, "")
		if err != nil {
			t.Fatal(err)
		}
		waitSubtitleCache(t, entry.ready)
	}
	key.index = 0
	if _, _, err := cache.read(context.Background(), key, tool, subtitleExtractionFastWait, nil); !errors.Is(err, errSubtitlePreparing) {
		t.Fatal("the oldest track was not evicted to respect the byte cap")
	}
	cache.mu.Lock()
	retained := cache.bytes
	cache.mu.Unlock()
	if retained != subtitleExtractionBytes {
		t.Fatalf("cache retained %d bytes, want %d", retained, subtitleExtractionBytes)
	}
	load = func(context.Context, *subtitleExtractionTiming) ([]byte, error) { return []byte("ready"), nil }
	for index := 0; index <= subtitleExtractionEntries; index++ {
		entry, _, err := cache.findOrQueue(subtitleExtractionKey{item: fmt.Sprintf("item-%d", index), tool: path}, tool, load, "")
		if err != nil {
			t.Fatal(err)
		}
		waitSubtitleCache(t, entry.ready)
	}
	cache.mu.Lock()
	retainedEntries := len(cache.entries)
	cache.mu.Unlock()
	if retainedEntries != subtitleExtractionEntries {
		t.Fatalf("cache retained %d entries, want %d", retainedEntries, subtitleExtractionEntries)
	}
	key.item = "authorization-revoked"
	entry, _, err := cache.findOrQueue(key, tool, func(context.Context, *subtitleExtractionTiming) ([]byte, error) { return nil, library.ErrForbidden }, "")
	if err != nil {
		t.Fatal(err)
	}
	waitSubtitleCache(t, entry.ready)
	if _, _, err := cache.read(context.Background(), key, tool, subtitleExtractionFastWait, nil); !errors.Is(err, errSubtitlePreparing) {
		t.Fatal("a revoked caller contaminated shared state for a later authorized caller")
	}
}

func TestSubtitlePreparationCorrelatesWaitersWithOneSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reports := make(chan subtitlePreparationSettlement, 4)
		path, tool := subtitleCacheTestTool(t)
		cache := newSubtitleExtractionCache(func(r subtitlePreparationSettlement) { reports <- r })
		key := subtitleExtractionKey{item: "item", source: "source", tool: path}
		started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
		defer func() {
			close(finished)
			if err := cache.close(context.Background()); err != nil {
				t.Errorf("close subtitle timing fixture: %v", err)
			}
		}()
		load := func(ctx context.Context, timing *subtitleExtractionTiming) ([]byte, error) {
			close(started)
			timing.source.begin()
			select {
			case <-release:
			case <-finished:
				return nil, context.Canceled
			}
			timing.source.endNow()
			return []byte("ready"), ctx.Err()
		}
		withID := func(id string) context.Context { return context.WithValue(context.Background(), requestIDKey, id) }
		if _, obs, err := cache.read(withID("head"), key, tool, subtitleExtractionFastWait, nil); !errors.Is(err, errSubtitlePreparing) || obs != (subtitleCacheObservation{lookup: "not_admitted"}) {
			t.Fatalf("cold HEAD admitted or adopted an attempt: %+v, %v", obs, err)
		}
		origin, cancel := context.WithCancel(withID("admitting-get"))
		defer cancel()
		initiatorDone := make(chan struct{})
		var originalObservation subtitleCacheObservation
		var originalError error
		go func() {
			defer close(initiatorDone)
			_, originalObservation, originalError = cache.read(origin, key, tool, subtitleExtractionNativeWait, load)
		}()
		<-started
		cancel()
		<-initiatorDone
		if !errors.Is(originalError, context.Canceled) || originalObservation != (subtitleCacheObservation{id: "admitting-get", lookup: "queued"}) {
			t.Fatalf("cancelled initiator lost its own cache observation: %+v, %v", originalObservation, originalError)
		}
		_, anotherTool := subtitleCacheTestTool(t)
		if _, obs, err := cache.read(withID("mismatched-tool"), key, anotherTool, subtitleExtractionFastWait, load); !errors.Is(err, errSubtitlePreparing) ||
			obs != (subtitleCacheObservation{lookup: "not_admitted"}) {
			t.Fatalf("mismatched tool adopted an active attempt: %+v, %v", obs, err)
		}
		for _, wait := range []time.Duration{subtitleExtractionFastWait, subtitleExtractionNativeWait} {
			begin := time.Now()
			if _, obs, err := cache.read(withID("poll"), key, tool, wait, load); !errors.Is(err, errSubtitlePreparing) ||
				obs != (subtitleCacheObservation{id: "admitting-get", lookup: "joined"}) || time.Since(begin) != wait {
				t.Fatalf("poll changed the attempt or wait budget: %+v, %v", obs, err)
			}
		}
		if len(reports) != 0 {
			t.Fatal("waiter cancellation or timeout was treated as task settlement")
		}
		joinStarted := time.Now()
		close(release)
		// Publication may win before this read takes the lock. Readiness is an
		// independent observation, not inferred from whether lookup was a hit.
		data, obs, err := cache.read(withID("ready-get"), key, tool, subtitleExtractionFastWait, load)
		record := <-reports
		if err != nil || string(data) != "ready" || obs.id != "admitting-get" || obs.readyAt != record.at || obs.readyAt.Before(joinStarted) ||
			record.id != obs.id || record.outcome != "ready" || record.dequeued.Before(record.queued) || record.publishing.Before(record.timing.source.end) ||
			record.timing.source.end.Sub(record.timing.source.start) != subtitleExtractionFastWait+subtitleExtractionNativeWait {
			t.Fatalf("incorrect shared readiness or timings: %+v, %+v, %v", obs, record, err)
		}
		time.Sleep(time.Second)
		if _, hit, err := cache.read(withID("hit"), key, tool, subtitleExtractionFastWait, load); err != nil || hit.lookup != "hit" || hit.id != obs.id || hit.readyAt != record.at {
			t.Fatal("an LRU touch overwrote the readiness witness or attempt ID")
		}
		cache.retireSource(key.item, key.source)
		synctest.Wait()
		if len(reports) != 0 {
			t.Fatal("ready-cache invalidation or a repeat read emitted another settlement")
		}
	})
}

func TestSubtitlePreparationSettlesExpiredAndRetiredTickets(t *testing.T) {
	for _, retire := range []string{"expired", "source_retired", "shutdown", "retirement_unknown"} {
		t.Run(retire, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reports := make(chan subtitlePreparationSettlement, 4)
				path, tool := subtitleCacheTestTool(t)
				cache := newSubtitleExtractionCache(func(r subtitlePreparationSettlement) { reports <- r })
				started, release, abort := make(chan struct{}), make(chan struct{}), make(chan struct{})
				defer func() {
					close(abort)
					_ = cache.close(context.Background())
				}()
				key := subtitleExtractionKey{item: "active", source: "source", tool: path}
				active, _, err := cache.findOrQueue(key, tool, func(ctx context.Context, tr *subtitleExtractionTiming) ([]byte, error) {
					close(started)
					tr.source.begin()
					select {
					case <-release:
					case <-abort:
					}
					tr.source.endNow()
					if retire == "retirement_unknown" {
						return nil, media.ErrProcessRetirementUnknown
					}
					return []byte("raw"), ctx.Err()
				}, "active-get")
				if err != nil {
					t.Fatal(err)
				}
				<-started
				time.Sleep(time.Second)
				queued := key
				queued.item = "queued"
				var opened atomic.Bool
				entry, _, err := cache.findOrQueue(queued, tool, func(context.Context, *subtitleExtractionTiming) ([]byte, error) {
					opened.Store(true)
					return []byte("unexpected"), nil
				}, "queued-get")
				if err != nil {
					t.Fatal(err)
				}
				wanted := retire
				switch retire {
				case "expired":
					time.Sleep(media.BackgroundSubtitleExtractionTimeout)
					synctest.Wait()
				case "source_retired":
					cache.retireSource(queued.item, queued.source)
					if cache.retireSource(key.item, key.source) != active {
						t.Fatal("retirement lost the active owner")
					}
				case "shutdown":
					cache.beginClose()
				case "retirement_unknown":
					wanted = "worker_unavailable"
				}
				select {
				case <-active.ready:
					t.Fatal("cancellation released the worker before actual return")
				default:
				}
				close(release)
				<-active.ready
				<-entry.ready
				settlements := make(map[string]subtitlePreparationSettlement)
				for range 2 {
					r := <-reports
					if _, ok := settlements[r.id]; ok {
						t.Fatal("attempt settled twice")
					}
					settlements[r.id] = r
				}
				q := settlements["queued-get"]
				if opened.Load() || q.outcome != wanted || !q.timing.source.start.IsZero() || q.at.Before(q.queued) {
					t.Fatalf("queued result invented worker work: %+v", q)
				}
				if a := settlements["active-get"]; a.outcome != retire || a.timing.source.end.IsZero() {
					t.Fatalf("active result lost the actual retirement path: %+v", a)
				}
				if retire == "expired" {
					if q.dequeued.Sub(q.queued) < media.BackgroundSubtitleExtractionTimeout {
						t.Fatal("queue expiry was measured from worker start")
					}
					if _, obs, err := cache.read(context.Background(), queued, tool, subtitleExtractionFastWait, nil); err == nil || obs.lookup != "backoff" || obs.id != q.id || !obs.readyAt.IsZero() {
						t.Fatal("negative cache hit was reported as ready bytes")
					}
				} else if !q.dequeued.IsZero() || !q.publishing.IsZero() {
					t.Fatal("pre-start cancellation fabricated dequeue or publication")
				}
				if err := cache.close(context.Background()); errors.Is(err, media.ErrProcessRetirementUnknown) != (retire == "retirement_unknown") {
					t.Fatalf("close changed worker retirement: %v", err)
				}
				if len(reports) != 0 {
					t.Fatal("shutdown emitted a second terminal record")
				}
			})
		})
	}
}

func TestSubtitleExtractionCacheWarmFromDiskAccounting(t *testing.T) {
	path, tool := subtitleCacheTestTool(t)
	_, newerTool := subtitleCacheTestTool(t)
	cache := newSubtitleExtractionCache(nil)
	defer func() { _ = cache.close(context.Background()) }()

	key := subtitleExtractionKey{item: "item-1", source: "source-1", index: 1, codec: "srt", format: "vtt", tool: path}
	first := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nhello\n")
	second := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nupdated payload\n")

	cache.warmFromDisk(key, tool, first)
	cache.mu.Lock()
	gotAfterFirst := cache.bytes
	cache.mu.Unlock()
	if gotAfterFirst != len(first) {
		t.Fatalf("bytes after initial warmFromDisk = %d, want %d", gotAfterFirst, len(first))
	}

	// Concurrent/repeat warmFromDisk with the same tool must not double-charge bytes.
	cache.warmFromDisk(key, tool, first)
	cache.mu.Lock()
	gotAfterRepeat := cache.bytes
	cache.mu.Unlock()
	if gotAfterRepeat != len(first) {
		t.Fatalf("bytes after duplicate warmFromDisk = %d, want %d", gotAfterRepeat, len(first))
	}

	// Replacing a finished entry under a different tool must deduct the old bytes.
	cache.warmFromDisk(key, newerTool, second)
	cache.mu.Lock()
	gotAfterReplace := cache.bytes
	cache.mu.Unlock()
	if gotAfterReplace != len(second) {
		t.Fatalf("bytes after replacing warmFromDisk entry = %d, want %d", gotAfterReplace, len(second))
	}
}
