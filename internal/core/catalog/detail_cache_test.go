package catalog

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countingDetailRepo struct {
	calls atomic.Int64
	title atomic.Value
	delay time.Duration
}

func (r *countingDetailRepo) ListLibraries(context.Context) ([]LibraryView, error) {
	return []LibraryView{{ID: 1, Name: "Movies", Kind: "movie"}}, nil
}

func (r *countingDetailRepo) LoadLibraryShard(context.Context, int64) (LibraryShardData, error) {
	t, _ := r.title.Load().(string)
	return LibraryShardData{
		Library: LibraryView{ID: 1, Name: "Movies", Kind: "movie"},
		Items:   []ItemSummary{{ID: 42, LibraryID: 1, Kind: KindMovie, Title: t}},
	}, nil
}

func (r *countingDetailRepo) LoadUserState(context.Context, int64) (map[int64]UserItemSummary, error) {
	return map[int64]UserItemSummary{}, nil
}

func (r *countingDetailRepo) GetItemDetail(ctx context.Context, itemID int64) (*ItemDetail, error) {
	r.calls.Add(1)
	if r.delay > 0 {
		select {
		case <-time.After(r.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	t, _ := r.title.Load().(string)
	return &ItemDetail{
		ItemSummary: ItemSummary{
			ID:        itemID,
			LibraryID: 1,
			Kind:      KindMovie,
			Title:     t,
			Tags:      []string{"sci-fi"},
		},
		Overview:    "overview-" + t,
		Genres:      []string{"Action", "Sci-Fi"},
		Tags:        []string{"sci-fi"},
		Studios:     []string{"Syncopy"},
		ExternalIDs: map[string]string{"tmdb": "27205"},
		Ratings:     map[string]float32{"imdb": 8.8},
		Versions: []MediaVersion{
			{
				ID:        10,
				ItemID:    itemID,
				Label:     "4K Remux",
				IsDefault: true,
				Assets: []MediaAsset{
					{
						ID:        100,
						VersionID: 10,
						Streams: []MediaStream{
							{AssetID: 100, StreamIndex: 0, Kind: "video", Codec: "hevc"},
						},
						Attachments: []MediaAttachment{
							{AssetID: 100, Filename: "font.ttf", BlobKey: "blob-font"},
						},
					},
				},
			},
		},
		Entities: []EntityCredit{
			{EntityID: 500, Kind: "person", Name: "Christopher Nolan", Role: "Director"},
		},
		Markers: []MediaMarker{
			{AssetID: 100, Kind: "intro", StartMS: 0, EndMS: 90_000, Title: "Opening"},
		},
	}, nil
}

func (r *countingDetailRepo) QueryLongTail(context.Context, UserAccess, LongTailFilter) ([]ItemSummary, int, error) {
	return nil, 0, nil
}

func (r *countingDetailRepo) QueryLibraryFallback(context.Context, UserAccess, int64, ItemKind, SortField, bool, int, int) ([]ItemSummary, int, error) {
	return nil, 0, nil
}

func TestGetDetailCacheHitAndDeltaInvalidation(t *testing.T) {
	ctx := context.Background()
	repo := &countingDetailRepo{}
	repo.title.Store("Initial")

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	access1 := UserAccess{UserID: 1, AllLibraries: true}
	accessDenied := UserAccess{UserID: 2, AllowedLibraries: map[int64]struct{}{99: {}}}

	// First call loads from repo; subsequent calls hit cache with zero repo calls.
	d1, err := svc.GetDetail(ctx, access1, 42)
	if err != nil || d1.Title != "Initial" {
		t.Fatalf("first GetDetail: %+v err=%v", d1, err)
	}
	for i := 0; i < 10; i++ {
		d, err := svc.GetDetail(ctx, access1, 42)
		if err != nil || d.Title != "Initial" {
			t.Fatalf("cached GetDetail #%d: %+v err=%v", i, d, err)
		}
	}
	if got := repo.calls.Load(); got != 1 {
		t.Fatalf("expected 1 repo call with warm detail cache, got %d", got)
	}

	// Verify DetailCacheBytes is reported in Service.Stats().
	st := svc.Stats()
	if st.DetailCacheBytes <= 0 || st.TotalMemoryBytes != st.MemoryBytes+st.UserStateBytes+st.DetailCacheBytes {
		t.Fatalf("unexpected Stats memory accounting: %+v", st)
	}

	// Cached entries must still enforce per-user RBAC.
	if _, err := svc.GetDetail(ctx, accessDenied, 42); err != ErrForbidden {
		t.Fatalf("expected ErrForbidden for unauthorized user on cached detail, got %v", err)
	}

	// Playstate writes must reflect immediately even when ItemDetail is cached.
	svc.ApplyPlaystate(1, 42, UserItemSummary{PositionMS: 12345})
	dPlay, err := svc.GetDetail(ctx, access1, 42)
	if err != nil || dPlay.UserState.PositionMS != 12345 {
		t.Fatalf("expected live playstate overlay on cached detail, got %+v err=%v", dPlay, err)
	}

	// Single-item invalidation forces fresh reload.
	repo.title.Store("UpdatedItem")
	svc.InvalidateDetail(42)
	d2, err := svc.GetDetail(ctx, access1, 42)
	if err != nil || d2.Title != "UpdatedItem" {
		t.Fatalf("expected fresh detail after InvalidateDetail, got %+v err=%v", d2, err)
	}
	if got := repo.calls.Load(); got != 2 {
		t.Fatalf("expected 2 repo calls after InvalidateDetail, got %d", got)
	}

	// Library refresh invalidates all cached details for that library.
	repo.title.Store("RefreshedLib")
	if err := svc.RefreshLibrary(ctx, 1); err != nil {
		t.Fatalf("RefreshLibrary: %v", err)
	}
	d3, err := svc.GetDetail(ctx, access1, 42)
	if err != nil || d3.Title != "RefreshedLib" {
		t.Fatalf("expected fresh detail after RefreshLibrary, got %+v err=%v", d3, err)
	}
	if got := repo.calls.Load(); got != 3 {
		t.Fatalf("expected 3 repo calls after RefreshLibrary, got %d", got)
	}
}

func TestDetailCacheTrueLRUEviction(t *testing.T) {
	// Per-shard cap = 2 (totalCap = 2 * 16 = 32).
	cache := newDetailCache(2 * detailCacheShards)

	// Find 3 distinct itemIDs that map to the same shard.
	targetShard := cache.shard(1)
	sameShardIDs := []int64{1}
	for id := int64(2); len(sameShardIDs) < 3; id++ {
		if cache.shard(id) == targetShard {
			sameShardIDs = append(sameShardIDs, id)
		}
	}
	idA, idB, idC := sameShardIDs[0], sameShardIDs[1], sameShardIDs[2]

	cache.Set(&ItemDetail{ItemSummary: ItemSummary{ID: idA, LibraryID: 1, Title: "A"}})
	cache.Set(&ItemDetail{ItemSummary: ItemSummary{ID: idB, LibraryID: 1, Title: "B"}})

	// Accessing A promotes it to MRU so B becomes the LRU victim.
	if got, ok := cache.Get(idA); !ok || got.Title != "A" {
		t.Fatalf("expected hit for A, got ok=%v detail=%+v", ok, got)
	}

	// Inserting C must evict B (LRU), keeping A and C.
	cache.Set(&ItemDetail{ItemSummary: ItemSummary{ID: idC, LibraryID: 1, Title: "C"}})

	if _, ok := cache.Get(idB); ok {
		t.Fatalf("expected LRU item B (id=%d) to be evicted, but it remained cached", idB)
	}
	if got, ok := cache.Get(idA); !ok || got.Title != "A" {
		t.Fatalf("expected promoted MRU item A (id=%d) to stay cached, got ok=%v", idA, ok)
	}
	if got, ok := cache.Get(idC); !ok || got.Title != "C" {
		t.Fatalf("expected new item C (id=%d) to stay cached, got ok=%v", idC, ok)
	}
}

func TestDetailCacheSafetyTTL(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	cache := newDetailCacheWithOptions(64, 10*time.Minute, clock)
	cache.Set(&ItemDetail{ItemSummary: ItemSummary{ID: 77, LibraryID: 1, Title: "TTL Item"}})
	if cache.EstimatedBytes() <= 0 {
		t.Fatalf("expected positive EstimatedBytes after Set, got %d", cache.EstimatedBytes())
	}

	// Still fresh just before 10m.
	advance(9*time.Minute + 59*time.Second)
	if got, ok := cache.Get(77); !ok || got.Title != "TTL Item" {
		t.Fatalf("expected cache hit before TTL expiry, got ok=%v", ok)
	}

	// Expired at 10m -> miss and bytes reclaimed.
	advance(1 * time.Second)
	if _, ok := cache.Get(77); ok {
		t.Fatalf("expected cache miss after safety TTL expiry")
	}
	if cache.EstimatedBytes() != 0 {
		t.Fatalf("expected EstimatedBytes=0 after TTL eviction, got %d", cache.EstimatedBytes())
	}
}

func TestDetailCacheDeepCopyIsolation(t *testing.T) {
	ctx := context.Background()
	repo := &countingDetailRepo{}
	repo.title.Store("Inception")

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	acc := UserAccess{UserID: 1, AllLibraries: true}

	// Load and aggressively mutate every slice, map, and nested structure on the returned detail.
	d1, err := svc.GetDetail(ctx, acc, 42)
	if err != nil {
		t.Fatalf("GetDetail #1: %v", err)
	}
	d1.ItemSummary.Tags[0] = "CORRUPTED"
	d1.Genres[0] = "CORRUPTED"
	d1.Tags[0] = "CORRUPTED"
	d1.Studios[0] = "CORRUPTED"
	d1.ExternalIDs["tmdb"] = "CORRUPTED"
	d1.Ratings["imdb"] = 0.1
	d1.Versions[0].Label = "CORRUPTED"
	d1.Versions[0].Assets[0].Streams[0].Codec = "CORRUPTED"
	d1.Versions[0].Assets[0].Attachments[0].Filename = "CORRUPTED"
	d1.Entities[0].Name = "CORRUPTED"
	d1.Markers[0].Title = "CORRUPTED"

	// Subsequent read from cache must see completely intact original values.
	d2, err := svc.GetDetail(ctx, acc, 42)
	if err != nil {
		t.Fatalf("GetDetail #2: %v", err)
	}
	if repo.calls.Load() != 1 {
		t.Fatalf("expected cache hit (1 repo call), got %d", repo.calls.Load())
	}
	if d2.ItemSummary.Tags[0] != "sci-fi" ||
		d2.Genres[0] != "Action" ||
		d2.Tags[0] != "sci-fi" ||
		d2.Studios[0] != "Syncopy" ||
		d2.ExternalIDs["tmdb"] != "27205" ||
		d2.Ratings["imdb"] != 8.8 ||
		d2.Versions[0].Label != "4K Remux" ||
		d2.Versions[0].Assets[0].Streams[0].Codec != "hevc" ||
		d2.Versions[0].Assets[0].Attachments[0].Filename != "font.ttf" ||
		d2.Entities[0].Name != "Christopher Nolan" ||
		d2.Markers[0].Title != "Opening" {
		t.Fatalf("caller mutation leaked into cached ItemDetail: %+v", d2)
	}
}

func TestGetDetailSingleflightCoalescing(t *testing.T) {
	ctx := context.Background()
	repo := &countingDetailRepo{delay: 25 * time.Millisecond}
	repo.title.Store("Coalesced Movie")

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	// Pre-populate distinct playstates for multiple users to verify per-caller isolation.
	for uid := int64(1); uid <= 10; uid++ {
		svc.ApplyPlaystate(uid, 42, UserItemSummary{PositionMS: uid * 1000, LastPlayedUnix: uid * 100})
	}

	const concurrency = 100
	var wg sync.WaitGroup
	errCh := make(chan error, concurrency)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%10 == 9 {
				// Unauthorized caller must still receive ErrForbidden.
				denied := UserAccess{UserID: int64(idx + 100), AllowedLibraries: map[int64]struct{}{999: {}}}
				_, err := svc.GetDetail(ctx, denied, 42)
				if !errors.Is(err, ErrForbidden) {
					errCh <- errors.New("expected ErrForbidden for denied caller")
				}
				return
			}
			uid := int64((idx % 10) + 1)
			det, err := svc.GetDetail(ctx, UserAccess{UserID: uid, AllLibraries: true}, 42)
			if err != nil {
				errCh <- err
				return
			}
			if det.Title != "Coalesced Movie" || det.UserState.PositionMS != uid*1000 {
				errCh <- errors.New("unexpected coalesced detail or user state")
				return
			}
			// Mutate returned detail concurrently to verify zero shared slices/maps across waiters.
			det.Genres[0] = "MUTATED"
			det.ExternalIDs["tmdb"] = "MUTATED"
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if got := repo.calls.Load(); got != 1 {
		t.Fatalf("expected singleflight to coalesce %d concurrent misses into 1 repo call, got %d", concurrency, got)
	}
}

func TestDetailCacheDeepCopiesPlayableSegmentsAndUserInvalidation(t *testing.T) {
	c := newDetailCache(32)
	c.Set(&ItemDetail{
		ItemSummary: ItemSummary{ID: 77, LibraryID: 1, Kind: KindEpisode, Title: "Episode 02"},
		Versions: []MediaVersion{{
			ID:        10,
			ItemID:    77,
			Label:     "default",
			IsDefault: true,
			Segments: []PlayableSegment{
				{VersionID: 10, PartIndex: 0, AssetID: 900, StartMS: 1200000, EndMS: 2400000},
			},
		}},
	})

	got, ok := c.Get(77)
	if !ok || len(got.Versions) != 1 || len(got.Versions[0].Segments) != 1 {
		t.Fatalf("expected cached playable segment, got ok=%v detail=%+v", ok, got)
	}
	got.Versions[0].Segments[0].StartMS = 999999

	again, ok := c.Get(77)
	if !ok || again.Versions[0].Segments[0].StartMS != 1200000 {
		t.Fatalf("cached PlayableSegment mutated via caller slice: %+v", again)
	}

	idx := NewIndex(DefaultIndexConfig())
	idx.ApplyUserStateDelta(11, 77, UserItemSummary{Watched: true, PlayCount: 2})
	if _, err := idx.getOrLoadUserStates(context.Background(), 11, func(context.Context, int64) (map[int64]UserItemSummary, error) {
		return map[int64]UserItemSummary{77: {Watched: true, PlayCount: 2}}, nil
	}); err != nil {
		t.Fatalf("getOrLoadUserStates: %v", err)
	}
	if idx.Stats().CachedUsers != 1 {
		t.Fatalf("CachedUsers = %d, want 1", idx.Stats().CachedUsers)
	}
	idx.InvalidateUser(11)
	if idx.Stats().CachedUsers != 0 {
		t.Fatalf("expected CachedUsers=0 after InvalidateUser, got %d", idx.Stats().CachedUsers)
	}
}

type blockingDetailRepo struct {
	countingDetailRepo
	inLoad      chan struct{}
	releaseLoad chan struct{}
	inLoadOnce  sync.Once
}

func (r *blockingDetailRepo) GetItemDetail(ctx context.Context, itemID int64) (*ItemDetail, error) {
	r.calls.Add(1)
	r.inLoadOnce.Do(func() { close(r.inLoad) })
	select {
	case <-r.releaseLoad:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &ItemDetail{
		ItemSummary: ItemSummary{
			ID:        itemID,
			LibraryID: 1,
			Kind:      KindMovie,
			Title:     "Detached Flight Movie",
		},
		Overview: "Survives first caller cancel",
	}, nil
}

func TestLoadDetailSingleflightFirstCallerCancelDoesNotFailWaiters(t *testing.T) {
	repo := &blockingDetailRepo{
		inLoad:      make(chan struct{}),
		releaseLoad: make(chan struct{}),
	}
	repo.title.Store("Detached Flight Movie")

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
	if err := svc.RefreshAll(context.Background()); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := svc.GetDetail(ctx1, UserAccess{UserID: 1, AllLibraries: true}, 42)
		err1Ch <- err
	}()

	<-repo.inLoad

	det2Ch := make(chan *ItemDetail, 1)
	err2Ch := make(chan error, 1)
	go func() {
		d, err := svc.GetDetail(context.Background(), UserAccess{UserID: 2, AllLibraries: true}, 42)
		if err != nil {
			err2Ch <- err
			return
		}
		det2Ch <- d
	}()

	time.Sleep(15 * time.Millisecond)
	cancel1()

	if err1 := <-err1Ch; !errors.Is(err1, context.Canceled) {
		t.Fatalf("expected Caller 1 to receive context.Canceled, got %v", err1)
	}

	close(repo.releaseLoad)

	select {
	case err2 := <-err2Ch:
		t.Fatalf("coalesced Caller 2 failed after Caller 1 canceled: %v", err2)
	case d2 := <-det2Ch:
		if d2 == nil || d2.Title != "Detached Flight Movie" {
			t.Fatalf("unexpected Caller 2 detail: %+v", d2)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for coalesced Caller 2")
	}

	if got := repo.calls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 singleflight repo call, got %d", got)
	}
}

func TestDetailCacheEvictToBytesGlobalLRU(t *testing.T) {
	var tick atomic.Int64
	tick.Store(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixNano())
	clock := func() time.Time { return time.Unix(0, tick.Add(int64(time.Millisecond))) }

	cache := newDetailCacheWithOptions(128, 10*time.Minute, clock)
	for id := int64(1); id <= 64; id++ {
		cache.Set(&ItemDetail{
			ItemSummary: ItemSummary{ID: id, LibraryID: 1, Title: "Detail Item"},
			Overview:    "Rich metadata payload for LRU eviction test",
			ArtworkURLs: map[string]string{"poster": "/img/poster.jpg"},
		})
	}

	// Promote item 1 to MRU.
	if _, ok := cache.Get(1); !ok {
		t.Fatalf("expected hit for item 1")
	}

	fullBytes := cache.EstimatedBytes()
	target := fullBytes / 2
	freed := cache.EvictToBytes(target)
	if freed <= 0 || cache.EstimatedBytes() > target {
		t.Fatalf("EvictToBytes(%d) failed: freed=%d remaining=%d full=%d", target, freed, cache.EstimatedBytes(), fullBytes)
	}
	if _, ok := cache.Get(1); !ok {
		t.Fatalf("expected promoted MRU item 1 to remain cached after EvictToBytes")
	}

	cache.EvictToBytes(0)
	if cache.Len() != 0 || cache.EstimatedBytes() != 0 {
		t.Fatalf("expected empty detailCache after EvictToBytes(0), got len=%d bytes=%d", cache.Len(), cache.EstimatedBytes())
	}
}

type pointStateCountingRepo struct {
	countingDetailRepo
	userStateCalls atomic.Int64
}

func (r *pointStateCountingRepo) LoadUserItemStates(_ context.Context, _ int64, _ []int64) (map[int64]UserItemSummary, error) {
	r.userStateCalls.Add(1)
	return map[int64]UserItemSummary{}, nil
}

func TestGetDetailStaticSkipsUserStateLookupAndEnforcesRBAC(t *testing.T) {
	repo := &pointStateCountingRepo{}
	repo.title.Store("Static Fastpath Movie")
	svc := NewService(nil, repo)

	allowed := UserAccess{UserID: 7, AllLibraries: true}
	det, err := svc.GetDetailStatic(context.Background(), allowed, 42)
	if err != nil || det == nil || det.Title != "Static Fastpath Movie" {
		t.Fatalf("first GetDetailStatic = (%+v, %v)", det, err)
	}
	if _, err := svc.GetDetailStatic(context.Background(), allowed, 42); err != nil {
		t.Fatalf("second GetDetailStatic: %v", err)
	}
	if got := repo.calls.Load(); got != 1 {
		t.Fatalf("GetItemDetail calls = %d, want 1 (cached)", got)
	}
	if got := repo.userStateCalls.Load(); got != 0 {
		t.Fatalf("LoadUserItemStates calls = %d, want 0 for GetDetailStatic", got)
	}

	// RBAC blocked tag must still return ErrForbidden on cache hit.
	blocked := UserAccess{UserID: 7, AllLibraries: true, BlockedTags: []string{"sci-fi"}}
	if _, err := svc.GetDetailStatic(context.Background(), blocked, 42); !errors.Is(err, ErrForbidden) {
		t.Fatalf("blocked GetDetailStatic err = %v, want ErrForbidden", err)
	}
}
