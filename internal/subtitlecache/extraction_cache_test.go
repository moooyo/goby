package subtitlecache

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

func subtitleCacheFixture(t *testing.T) (*ExtractionCache, string, os.FileInfo) {
	t.Helper()
	cache := NewExtractionCache(nil, nil)
	path, tool := subtitleCacheTestTool(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := cache.Close(ctx); err != nil {
			t.Errorf("close subtitle cache: %v", err)
		}
	})
	return cache, path, tool
}

func subtitleCacheTestTool(t *testing.T) (string, os.FileInfo) {
	t.Helper()
	tool := filepath.Join(t.TempDir(), "subtitle-tool")
	if err := os.WriteFile(tool, []byte("subtitle tool"), 0o700); err != nil {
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
	key := Key{Item: "item", Source: "source", Index: 5, Codec: "ass", Format: "ass", Tool: path}
	start, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	raw := []byte("an immutable result")
	load := func(ctx context.Context, _ *ExtractionTiming) ([]byte, error) {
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
	if _, _, err := cache.Read(context.Background(), "", key, tool, FastWait, nil); !errors.Is(err, ErrPreparing) || calls.Load() != 0 {
		t.Fatal("a cold cache observation admitted extraction")
	}
	request, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, _, err := cache.Read(request, "", key, tool, FastWait, load); result <- err }()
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
	if _, _, err := cache.Read(context.Background(), "", key, tool, FastWait, nil); !errors.Is(err, ErrPreparing) {
		t.Fatal("a pending cache observation blocked on the worker or served partial data")
	}
	close(release)
	waitSubtitleCache(t, entry.ready)
	raw[0] = 'X'
	data, _, err := cache.Read(context.Background(), "", key, tool, FastWait, load)
	if err != nil || string(data) != "an immutable result" || calls.Load() != 1 {
		t.Fatal("shared result did not survive the caller or was aliased to the worker buffer")
	}
	for _, other := range []Key{
		{Item: key.Item, Source: key.Source, Index: 6, Codec: key.Codec, Format: key.Format, Tool: key.Tool},
		{Item: key.Item, Source: key.Source, Index: key.Index, Codec: key.Codec, Format: "vtt", Tool: key.Tool},
		{Item: key.Item, Source: "other", Index: key.Index, Codec: key.Codec, Format: key.Format, Tool: key.Tool},
	} {
		if _, _, err := cache.Read(context.Background(), "", other, tool, FastWait, nil); !errors.Is(err, ErrPreparing) {
			t.Fatal("an independently versioned track, format or source reused the cached result")
		}
	}
	if err := os.WriteFile(path, []byte("replacement subtitle tool"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.Read(context.Background(), "", key, subtitleCacheToolInfo(t, path), FastWait, nil); !errors.Is(err, ErrPreparing) {
		t.Fatal("a changed executable reused the cached result")
	}
}

func TestSubtitleExtractionCacheBoundsQueueAndJoinsRetirement(t *testing.T) {
	cache, path, tool := subtitleCacheFixture(t)
	key := Key{Item: "matching", Source: "source", Tool: path}
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	load := func(ctx context.Context, _ *ExtractionTiming) ([]byte, error) {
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
	releaseFillers := make(chan struct{})
	defer close(releaseFillers)
	for i := 1; i < subtitleExtractionWorkers; i++ {
		fillerEntered := make(chan struct{})
		fillerKey := Key{Item: fmt.Sprintf("blocker-%d", i), Source: "blocker", Tool: path}
		_, _, err := cache.findOrQueue(fillerKey, tool, func(ctx context.Context, _ *ExtractionTiming) ([]byte, error) {
			close(fillerEntered)
			<-releaseFillers
			return nil, context.Canceled
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		waitSubtitleCache(t, fillerEntered)
	}
	ready := func(context.Context, *ExtractionTiming) ([]byte, error) { return []byte("unaffected"), nil }
	var entries []*ExtractionEntry
	for index := 1; index <= subtitleExtractionQueueSize; index++ {
		queued := key
		queued.Index = index
		if index == 1 {
			queued.Item = "unrelated"
		}
		entry, _, err := cache.findOrQueue(queued, tool, ready, "")
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
	if _, obs, err := cache.Read(context.Background(), "", Key{Item: "overflow", Tool: path}, tool, FastWait, ready); !errors.Is(err, ErrBusy) ||
		obs != (CacheObservation{Lookup: "not_admitted"}) {
		t.Fatalf("a saturated queue assigned an attempt to rejected work: %+v, %v", obs, err)
	}
	if duplicate, lookup, err := cache.findOrQueue(key, tool, load, "waiter"); err != nil || duplicate != running || lookup != "joined" {
		t.Fatal("a saturated queue did not coalesce an admitted track")
	}
	join := cache.RetireSource(key.Item, key.Source)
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
	if err := cache.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bounded close did not wait for real cleanup: %v", err)
	}
	if _, _, err := cache.findOrQueue(key, tool, load, ""); !errors.Is(err, library.ErrUnavailable) {
		t.Fatal("closed cache admitted a worker")
	}
}

func TestSubtitleExtractionCacheFencesUncertainRetirement(t *testing.T) {
	cache := NewExtractionCache(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() { _ = cache.Close(ctx) }()
	path := filepath.Join(t.TempDir(), "subtitle-tool")
	if err := os.WriteFile(path, []byte("subtitle tool"), 0o700); err != nil {
		t.Fatal(err)
	}
	tool := subtitleCacheToolInfo(t, path)
	key := Key{Item: "item", Source: "source", Tool: path}
	started := make(chan struct{})
	active, _, err := cache.findOrQueue(key, tool, func(ctx context.Context, _ *ExtractionTiming) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return []byte("must not publish"), media.ErrProcessRetirementUnknown
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	waitSubtitleCache(t, started)
	join := cache.RetireSource(key.Item, key.Source)
	if join != active || !errors.Is(join.WaitRetirement(ctx), media.ErrProcessRetirementUnknown) {
		t.Fatal("source publication accepted an uncertain worker as retired")
	}
	if _, _, err := cache.Read(ctx, "", Key{Item: "next", Tool: path}, tool, FastWait, func(context.Context, *ExtractionTiming) ([]byte, error) {
		return []byte("must not run"), nil
	}); !errors.Is(err, library.ErrUnavailable) {
		t.Fatal("an uncertain retirement allowed a replacement worker")
	}
	if !errors.Is(cache.Close(ctx), media.ErrProcessRetirementUnknown) {
		t.Fatal("shutdown did not retain the worker retirement fault")
	}
}

func TestSubtitleExtractionCacheLimitsRetentionAndNeverCachesAuthorityErrors(t *testing.T) {
	cache, path, tool := subtitleCacheFixture(t)
	load := func(context.Context, *ExtractionTiming) ([]byte, error) {
		return bytes.Repeat([]byte("x"), media.MaxSubtitleExtractionBytes), nil
	}
	key := Key{Item: "item", Source: "source", Tool: path}
	for index := 0; index <= subtitleExtractionBytes/media.MaxSubtitleExtractionBytes; index++ {
		key.Index = index
		entry, _, err := cache.findOrQueue(key, tool, load, "")
		if err != nil {
			t.Fatal(err)
		}
		waitSubtitleCache(t, entry.ready)
	}
	key.Index = 0
	if _, _, err := cache.Read(context.Background(), "", key, tool, FastWait, nil); !errors.Is(err, ErrPreparing) {
		t.Fatal("the oldest track was not evicted to respect the byte cap")
	}
	if retained := cache.RetainedBytes(); retained != subtitleExtractionBytes {
		t.Fatalf("cache retained %d bytes, want %d", retained, subtitleExtractionBytes)
	}
	load = func(context.Context, *ExtractionTiming) ([]byte, error) { return []byte("ready"), nil }
	for index := 0; index <= subtitleExtractionEntries; index++ {
		entry, _, err := cache.findOrQueue(Key{Item: fmt.Sprintf("item-%d", index), Tool: path}, tool, load, "")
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
	key.Item = "authorization-revoked"
	entry, _, err := cache.findOrQueue(key, tool, func(context.Context, *ExtractionTiming) ([]byte, error) { return nil, library.ErrForbidden }, "")
	if err != nil {
		t.Fatal(err)
	}
	waitSubtitleCache(t, entry.ready)
	if _, _, err := cache.Read(context.Background(), "", key, tool, FastWait, nil); !errors.Is(err, ErrPreparing) {
		t.Fatal("a revoked caller contaminated shared state for a later authorized caller")
	}
}

func TestSubtitlePreparationCorrelatesWaitersWithOneSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reports := make(chan PreparationSettlement, 4)
		path, tool := subtitleCacheTestTool(t)
		cache := NewExtractionCache(func(r PreparationSettlement) { reports <- r }, nil)
		key := Key{Item: "item", Source: "source", Tool: path}
		started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
		defer func() {
			close(finished)
			if err := cache.Close(context.Background()); err != nil {
				t.Errorf("close subtitle timing fixture: %v", err)
			}
		}()
		load := func(ctx context.Context, timing *ExtractionTiming) ([]byte, error) {
			close(started)
			timing.Source.Begin()
			select {
			case <-release:
			case <-finished:
				return nil, context.Canceled
			}
			timing.Source.EndNow()
			return []byte("ready"), ctx.Err()
		}
		if _, obs, err := cache.Read(context.Background(), "head", key, tool, FastWait, nil); !errors.Is(err, ErrPreparing) || obs != (CacheObservation{Lookup: "not_admitted"}) {
			t.Fatalf("cold HEAD admitted or adopted an attempt: %+v, %v", obs, err)
		}
		origin, cancel := context.WithCancel(context.Background())
		defer cancel()
		initiatorDone := make(chan struct{})
		var originalObservation CacheObservation
		var originalError error
		go func() {
			defer close(initiatorDone)
			_, originalObservation, originalError = cache.Read(origin, "admitting-get", key, tool, NativeWait, load)
		}()
		<-started
		cancel()
		<-initiatorDone
		if !errors.Is(originalError, context.Canceled) || originalObservation != (CacheObservation{ID: "admitting-get", Lookup: "queued"}) {
			t.Fatalf("cancelled initiator lost its own cache observation: %+v, %v", originalObservation, originalError)
		}
		_, anotherTool := subtitleCacheTestTool(t)
		if _, obs, err := cache.Read(context.Background(), "mismatched-tool", key, anotherTool, FastWait, load); !errors.Is(err, ErrPreparing) ||
			obs != (CacheObservation{Lookup: "not_admitted"}) {
			t.Fatalf("mismatched tool adopted an active attempt: %+v, %v", obs, err)
		}
		for _, wait := range []time.Duration{FastWait, NativeWait} {
			begin := time.Now()
			if _, obs, err := cache.Read(context.Background(), "poll", key, tool, wait, load); !errors.Is(err, ErrPreparing) ||
				obs != (CacheObservation{ID: "admitting-get", Lookup: "joined"}) || time.Since(begin) != wait {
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
		data, obs, err := cache.Read(context.Background(), "ready-get", key, tool, FastWait, load)
		record := <-reports
		if err != nil || string(data) != "ready" || obs.ID != "admitting-get" || obs.ReadyAt != record.At || obs.ReadyAt.Before(joinStarted) ||
			record.ID != obs.ID || record.Outcome != "ready" || record.Dequeued.Before(record.Queued) || record.Publishing.Before(record.Timing.Source.End) ||
			record.Timing.Source.End.Sub(record.Timing.Source.Start) != FastWait+NativeWait {
			t.Fatalf("incorrect shared readiness or timings: %+v, %+v, %v", obs, record, err)
		}
		time.Sleep(time.Second)
		if _, hit, err := cache.Read(context.Background(), "hit", key, tool, FastWait, load); err != nil || hit.Lookup != "hit" || hit.ID != obs.ID || hit.ReadyAt != record.At {
			t.Fatal("an LRU touch overwrote the readiness witness or attempt ID")
		}
		cache.RetireSource(key.Item, key.Source)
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
				reports := make(chan PreparationSettlement, 4)
				path, tool := subtitleCacheTestTool(t)
				cache := NewExtractionCache(func(r PreparationSettlement) { reports <- r }, nil)
				started, release, releaseFillers, abort := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
				defer func() {
					close(abort)
					_ = cache.Close(context.Background())
				}()
				key := Key{Item: "active", Source: "source", Tool: path}
				active, _, err := cache.findOrQueue(key, tool, func(ctx context.Context, tr *ExtractionTiming) ([]byte, error) {
					close(started)
					tr.Source.Begin()
					select {
					case <-release:
					case <-abort:
					}
					tr.Source.EndNow()
					if retire == "retirement_unknown" {
						return nil, media.ErrProcessRetirementUnknown
					}
					return []byte("raw"), ctx.Err()
				}, "active-get")
				if err != nil {
					t.Fatal(err)
				}
				<-started
				for i := 1; i < subtitleExtractionWorkers; i++ {
					fillerStarted := make(chan struct{})
					fillerKey := Key{Item: fmt.Sprintf("blocker-%d", i), Source: "blocker", Tool: path}
					_, _, err := cache.findOrQueue(fillerKey, tool, func(ctx context.Context, _ *ExtractionTiming) ([]byte, error) {
						close(fillerStarted)
						select {
						case <-releaseFillers:
						case <-abort:
						}
						if err := ctx.Err(); err != nil {
							return nil, err
						}
						return nil, context.Canceled
					}, "")
					if err != nil {
						t.Fatal(err)
					}
					<-fillerStarted
				}
				time.Sleep(time.Second)
				queued := key
				queued.Item = "queued"
				var opened atomic.Bool
				entry, _, err := cache.findOrQueue(queued, tool, func(context.Context, *ExtractionTiming) ([]byte, error) {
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
					cache.RetireSource(queued.Item, queued.Source)
					if cache.RetireSource(key.Item, key.Source) != active {
						t.Fatal("retirement lost the active owner")
					}
				case "shutdown":
					cache.BeginClose()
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
				close(releaseFillers)
				settlements := make(map[string]PreparationSettlement)
				for range 2 {
					r := <-reports
					if _, ok := settlements[r.ID]; ok {
						t.Fatal("attempt settled twice")
					}
					settlements[r.ID] = r
				}
				q := settlements["queued-get"]
				if opened.Load() || q.Outcome != wanted || !q.Timing.Source.Start.IsZero() || q.At.Before(q.Queued) {
					t.Fatalf("queued result invented worker work: %+v", q)
				}
				if a := settlements["active-get"]; a.Outcome != retire || a.Timing.Source.End.IsZero() {
					t.Fatalf("active result lost the actual retirement path: %+v", a)
				}
				if retire == "expired" {
					if q.Dequeued.Sub(q.Queued) < media.BackgroundSubtitleExtractionTimeout {
						t.Fatal("queue expiry was measured from worker start")
					}
					if _, obs, err := cache.Read(context.Background(), "", queued, tool, FastWait, nil); err == nil || obs.Lookup != "backoff" || obs.ID != q.ID || !obs.ReadyAt.IsZero() {
						t.Fatal("negative cache hit was reported as ready bytes")
					}
				} else if !q.Dequeued.IsZero() || !q.Publishing.IsZero() {
					t.Fatal("pre-start cancellation fabricated dequeue or publication")
				}
				if err := cache.Close(context.Background()); errors.Is(err, media.ErrProcessRetirementUnknown) != (retire == "retirement_unknown") {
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
	cache := NewExtractionCache(nil, nil)
	defer func() { _ = cache.Close(context.Background()) }()

	key := Key{Item: "item-1", Source: "source-1", Index: 1, Codec: "srt", Format: "vtt", Tool: path}
	first := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nhello\n")
	second := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nupdated payload\n")

	cache.warmFromDisk(key, tool, first)
	if gotAfterFirst := cache.RetainedBytes(); gotAfterFirst != len(first) {
		t.Fatalf("bytes after initial warmFromDisk = %d, want %d", gotAfterFirst, len(first))
	}

	// Concurrent/repeat warmFromDisk with the same tool must not double-charge bytes.
	cache.warmFromDisk(key, tool, first)
	if gotAfterRepeat := cache.RetainedBytes(); gotAfterRepeat != len(first) {
		t.Fatalf("bytes after duplicate warmFromDisk = %d, want %d", gotAfterRepeat, len(first))
	}

	// Replacing a finished entry under a different tool must deduct the old bytes.
	cache.warmFromDisk(key, newerTool, second)
	if gotAfterReplace := cache.RetainedBytes(); gotAfterReplace != len(second) {
		t.Fatalf("bytes after replacing warmFromDisk entry = %d, want %d", gotAfterReplace, len(second))
	}
}
