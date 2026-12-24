package catalog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func richBenchmarkItemDetail(id int64) *ItemDetail {
	return &ItemDetail{
		ItemSummary: ItemSummary{
			ID:              id,
			LibraryID:       1,
			Kind:            KindMovie,
			Title:           "Dune: Part Two",
			SortTitle:       "dune part two",
			OriginalTitle:   "Dune: Part Two",
			ReleaseYear:     2024,
			PremiereDate:    "2024-03-01",
			CommunityRating: 8.6,
			PosterBlobKey:   "blob-poster-101",
			BackdropBlobKey: "blob-backdrop-101",
			DurationMS:      9960000,
			Tags:            []string{"sci-fi", "imax", "4k"},
		},
		Overview:    "Paul Atreides unites with Chani and the Fremen while seeking revenge against the conspirators who destroyed his family.",
		Tagline:     "Long live the fighters.",
		Genres:      []string{"Science Fiction", "Adventure", "Drama"},
		Tags:        []string{"sci-fi", "imax", "4k"},
		Studios:     []string{"Legendary Pictures", "Warner Bros. Pictures"},
		ExternalIDs: map[string]string{"tmdb": "693134", "imdb": "tt15239678"},
		Ratings:     map[string]float32{"tmdb": 8.3, "imdb": 8.6},
		Versions: []MediaVersion{
			{
				ID:        1001,
				ItemID:    id,
				Label:     "4K Remux HDR10",
				IsDefault: true,
				Assets: []MediaAsset{
					{
						ID:          5001,
						VersionID:   1001,
						LibraryID:   1,
						RelPath:     "Movies/Dune.Part.Two.2024.2160p.REMUX.mkv",
						FileSize:    72 << 30,
						Container:   "mkv",
						DurationMS:  9960000,
						BitrateBPS:  62000000,
						Status:      "active",
						ProbeSource: "rust",
						Streams: []MediaStream{
							{AssetID: 5001, StreamIndex: 0, Kind: "video", Codec: "hevc", Profile: "Main 10", BitDepth: 10, Width: 3840, Height: 2160, ColorSpace: "bt2020nc", ColorTransfer: "smpte2084"},
							{AssetID: 5001, StreamIndex: 1, Kind: "audio", Codec: "truehd", Channels: 8, ChannelLayout: "7.1", SampleRate: 48000, Language: "eng", IsDefault: true},
							{AssetID: 5001, StreamIndex: 2, Kind: "audio", Codec: "ac3", Channels: 6, ChannelLayout: "5.1", SampleRate: 48000, Language: "eng"},
							{AssetID: 5001, StreamIndex: 3, Kind: "subtitle", Codec: "pgs", Language: "eng", IsDefault: true},
							{AssetID: 5001, StreamIndex: 4, Kind: "subtitle", Codec: "ass", Language: "zho", BlobKey: "sub-zho-1"},
						},
						Attachments: []MediaAttachment{
							{AssetID: 5001, Filename: "NotoSans-Bold.ttf", MimeType: "font/ttf", BlobKey: "font-1"},
							{AssetID: 5001, Filename: "NotoSans-Regular.ttf", MimeType: "font/ttf", BlobKey: "font-2"},
						},
					},
				},
				Segments: []PlayableSegment{
					{VersionID: 1001, PartIndex: 0, AssetID: 5001, StartMS: 0, EndMS: 9960000},
				},
			},
			{
				ID:     1002,
				ItemID: id,
				Label:  "1080p Web-DL",
				Assets: []MediaAsset{
					{
						ID:          5002,
						VersionID:   1002,
						LibraryID:   1,
						RelPath:     "Movies/Dune.Part.Two.2024.1080p.WEB-DL.mkv",
						FileSize:    12 << 30,
						Container:   "mkv",
						DurationMS:  9960000,
						BitrateBPS:  10000000,
						Status:      "active",
						ProbeSource: "rust",
						Streams: []MediaStream{
							{AssetID: 5002, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080},
							{AssetID: 5002, StreamIndex: 1, Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", IsDefault: true},
						},
					},
				},
			},
		},
		Entities: []EntityCredit{
			{EntityID: 1, Kind: "person", Name: "Timothee Chalamet", Role: "Actor", CharacterName: "Paul Atreides", SortOrder: 1, ImageBlobKey: "portrait-1"},
			{EntityID: 2, Kind: "person", Name: "Zendaya", Role: "Actor", CharacterName: "Chani", SortOrder: 2, ImageBlobKey: "portrait-2"},
			{EntityID: 3, Kind: "person", Name: "Denis Villeneuve", Role: "Director", SortOrder: 3, ImageBlobKey: "portrait-3"},
		},
		Markers: []MediaMarker{
			{AssetID: 5001, Kind: "chapter", StartMS: 0, EndMS: 600000, Title: "Prologue"},
			{AssetID: 5001, Kind: "chapter", StartMS: 600000, EndMS: 1800000, Title: "Sietch Tabr"},
			{AssetID: 5001, Kind: "credits", StartMS: 9600000, EndMS: 9960000, Title: "End Credits"},
		},
	}
}

func TestFlatDetailCacheTTLShallowCopyAndInvalidation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	cache := newDetailCacheWithOptions(64, 60*time.Second, func() time.Time { return now })

	src := richBenchmarkItemDetail(101)
	src.UserState = UserItemSummary{Watched: true, PositionMS: 12345}
	cache.Set(src)
	if cache.Len() != 1 || cache.EstimatedBytes() <= 0 {
		t.Fatalf("cache stats after Set: len=%d bytes=%d", cache.Len(), cache.EstimatedBytes())
	}

	// Returned copy has zeroed UserState, isolated top-level fields, and zero-copy shared nested slices.
	got, ok := cache.Get(101)
	if !ok || got.Title != "Dune: Part Two" || got.UserState != (UserItemSummary{}) {
		t.Fatalf("Get(101) = (%+v, %v)", got, ok)
	}
	got.Title = "MUTATED"
	got.UserState = UserItemSummary{PositionMS: 99999, Favorite: true}
	got.PosterURL = "https://example.invalid/signed-u1"

	got2, ok := cache.Get(101)
	if !ok || got2.Title != "Dune: Part Two" || got2.UserState != (UserItemSummary{}) || got2.PosterURL != "" {
		t.Fatalf("top-level shallow copy isolation broken: %+v", got2)
	}
	if &got.Tags[0] != &got2.Tags[0] || &got.Versions[0] != &got2.Versions[0] || &got.Entities[0] != &got2.Entities[0] {
		t.Fatal("expected nested slices to be zero-copy shared immutable snapshots")
	}

	// TTL expiry drops entry cleanly.
	now = now.Add(61 * time.Second)
	if _, ok := cache.Get(101); ok {
		t.Fatal("expected entry to expire after TTL")
	}

	// Synchronous library invalidation clears only target library.
	cache.Set(&ItemDetail{ItemSummary: ItemSummary{ID: 1, LibraryID: 10, Title: "A"}})
	cache.Set(&ItemDetail{ItemSummary: ItemSummary{ID: 2, LibraryID: 20, Title: "B"}})
	cache.InvalidateLibrary(10)
	if _, ok := cache.Get(1); ok {
		t.Fatal("expected library 10 item to be invalidated")
	}
	if _, ok := cache.Get(2); !ok {
		t.Fatal("expected library 20 item to remain cached")
	}
}

func TestServiceGetDetailConcurrentUserStateIsolation(t *testing.T) {
	ctx := context.Background()
	repo := newMemRepo()
	d1 := richBenchmarkItemDetail(101)
	d2 := richBenchmarkItemDetail(102)
	d2.Title = "Arrival"
	repo.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, []ItemSummary{d1.ItemSummary, d2.ItemSummary})
	repo.setDetail(d1)
	repo.setDetail(d2)

	const numUsers = 8
	for u := int64(1); u <= numUsers; u++ {
		repo.setUserState(u, map[int64]UserItemSummary{
			101: {
				PositionMS:     u * 10_000,
				PlayCount:      int32(u),
				Favorite:       u%2 == 0,
				Watched:        u%3 == 0,
				LastPlayedUnix: 1_700_000_000_000 + u*1000,
			},
			102: {
				PositionMS:     u * 20_000,
				PlayCount:      int32(u + 10),
				Favorite:       u%2 == 1,
				LastPlayedUnix: 1_700_000_000_000 + u*2000,
			},
		})
	}

	svc := NewService(repo)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	// Overlay live write-through delta for odd users on item 101.
	for u := int64(1); u <= numUsers; u += 2 {
		svc.ApplyPlaystate(u, 101, UserItemSummary{
			PositionMS:     u*10_000 + 777,
			PlayCount:      int32(u + 1),
			Favorite:       true,
			LastPlayedUnix: 1_700_000_500_000 + u,
		})
	}

	var wg sync.WaitGroup
	errCh := make(chan error, numUsers*4)
	for u := int64(1); u <= numUsers; u++ {
		userID := u
		wg.Add(1)
		go func() {
			defer wg.Done()
			access := UserAccess{UserID: userID, AllLibraries: true}
			wantPos101 := userID * 10_000
			if userID%2 == 1 {
				wantPos101 += 777
			}
			wantPos102 := userID * 20_000

			for iter := 0; iter < 50; iter++ {
				det, err := svc.GetDetail(ctx, access, 101)
				if err != nil {
					errCh <- fmt.Errorf("user %d GetDetail(101): %w", userID, err)
					return
				}
				if det.UserState.PositionMS != wantPos101 {
					errCh <- fmt.Errorf("user %d GetDetail(101) position=%d want %d", userID, det.UserState.PositionMS, wantPos101)
					return
				}
				if len(det.Versions) != 2 || len(det.Versions[0].Assets[0].Streams) != 5 || det.ExternalIDs["imdb"] != "tt15239678" {
					errCh <- fmt.Errorf("user %d GetDetail(101) corrupted immutable nested fields", userID)
					return
				}
				// Top-level per-call writes must stay isolated.
				det.PosterURL = fmt.Sprintf("https://signed.local/u%d/iter%d", userID, iter)

				stat, err := svc.GetDetailStatic(ctx, access, 101)
				if err != nil {
					errCh <- fmt.Errorf("user %d GetDetailStatic(101): %w", userID, err)
					return
				}
				if stat.UserState != (UserItemSummary{}) || stat.PosterURL != "" {
					errCh <- fmt.Errorf("user %d GetDetailStatic leaked state: %+v", userID, stat.UserState)
					return
				}

				batch, err := svc.GetDetails(ctx, access, []int64{101, 102})
				if err != nil {
					errCh <- fmt.Errorf("user %d GetDetails: %w", userID, err)
					return
				}
				if batch[101].UserState.PositionMS != wantPos101 || batch[102].UserState.PositionMS != wantPos102 {
					errCh <- fmt.Errorf("user %d GetDetails positions=(%d,%d) want (%d,%d)",
						userID, batch[101].UserState.PositionMS, batch[102].UserState.PositionMS, wantPos101, wantPos102)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func BenchmarkDetailCacheGet(b *testing.B) {
	cache := newDetailCache(64)
	cache.Set(richBenchmarkItemDetail(101))

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		got, ok := cache.Get(101)
		if !ok || len(got.Versions) != 2 {
			b.Fatal("unexpected cache miss")
		}
	}
}

func BenchmarkServiceGetDetailHit(b *testing.B) {
	ctx := context.Background()
	repo := newMemRepo()
	d := richBenchmarkItemDetail(101)
	repo.setLibrary(LibraryView{ID: 1, Name: "Movies", Kind: LibraryKindMovie}, []ItemSummary{d.ItemSummary})
	repo.setDetail(d)
	svc := NewService(repo)
	access := UserAccess{UserID: 0, AllLibraries: true}
	if _, err := svc.GetDetailStatic(ctx, access, 101); err != nil {
		b.Fatalf("warm GetDetailStatic: %v", err)
	}

	b.Run("GetDetailStatic", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			got, err := svc.GetDetailStatic(ctx, access, 101)
			if err != nil || len(got.Versions) != 2 {
				b.Fatalf("GetDetailStatic: %v", err)
			}
		}
	})

	b.Run("GetDetailWithOverlay", func(b *testing.B) {
		userAccess := UserAccess{UserID: 42, AllLibraries: true}
		svc.ApplyPlaystate(42, 101, UserItemSummary{PositionMS: 120000, PlayCount: 1})
		b.ReportAllocs()
		for b.Loop() {
			got, err := svc.GetDetail(ctx, userAccess, 101)
			if err != nil || got.UserState.PositionMS != 120000 {
				b.Fatalf("GetDetail: %v", err)
			}
		}
	})
}

type fencedDetailRaceRepo struct {
	UnimplementedRepository
	mu        sync.RWMutex
	details   map[int64]*ItemDetail
	onGetOne  func(itemID int64)
	onGetMany func(itemIDs []int64)
}

func (r *fencedDetailRaceRepo) GetItemDetail(_ context.Context, itemID int64) (*ItemDetail, error) {
	r.mu.RLock()
	src, ok := r.details[itemID]
	var cp ItemDetail
	if ok {
		cp = *src
	}
	r.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	if r.onGetOne != nil {
		r.onGetOne(itemID)
	}
	return &cp, nil
}

func (r *fencedDetailRaceRepo) GetItemDetails(_ context.Context, itemIDs []int64) (map[int64]ItemDetail, error) {
	r.mu.RLock()
	out := make(map[int64]ItemDetail, len(itemIDs))
	for _, id := range itemIDs {
		if d, ok := r.details[id]; ok {
			out[id] = *d
		}
	}
	r.mu.RUnlock()
	if r.onGetMany != nil {
		r.onGetMany(itemIDs)
	}
	return out, nil
}

func TestDetailCacheEpochFencingPreventsStaleResurrection(t *testing.T) {
	ctx := context.Background()

	// 1. Direct detailCache GetWithEpoch / SetImmutableFenced contract.
	dc := newDetailCache(64)
	_, ep0, ok := dc.GetWithEpoch(101)
	if ok {
		t.Fatal("expected cold cache miss")
	}
	dc.InvalidateItem(101)
	stale := &ItemDetail{ItemSummary: ItemSummary{ID: 101, LibraryID: 1, Title: "Stale"}}
	if dc.SetImmutableFenced(stale, ep0) {
		t.Fatal("expected SetImmutableFenced to reject stale epoch")
	}
	if _, hit := dc.Get(101); hit || dc.Len() != 0 || dc.EstimatedBytes() != 0 {
		t.Fatalf("stale write polluted detailCache: len=%d bytes=%d", dc.Len(), dc.EstimatedBytes())
	}
	ep1 := dc.ShardEpoch(101)
	fresh := &ItemDetail{ItemSummary: ItemSummary{ID: 101, LibraryID: 1, Title: "Fresh"}}
	if !dc.SetImmutableFenced(fresh, ep1) {
		t.Fatal("expected SetImmutableFenced to store at current epoch")
	}
	if got, _, hit := dc.GetWithEpoch(101); !hit || got.Title != "Fresh" {
		t.Fatalf("GetWithEpoch(101) = (%+v, %v), want Fresh", got, hit)
	}

	// 2. Concurrent single-item read + InvalidateDetail + stale writeback race.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var firstCall atomic.Bool
	repo := &fencedDetailRaceRepo{
		details: map[int64]*ItemDetail{
			101: {ItemSummary: ItemSummary{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Old Unrated", ParentalRating: 0}},
		},
		onGetOne: func(itemID int64) {
			if itemID == 101 && firstCall.CompareAndSwap(false, true) {
				entered <- struct{}{}
				<-release
			}
		},
	}
	svc := NewService(repo)
	admin := UserAccess{UserID: 0, AllLibraries: true}
	maxRating13 := int16(13)
	kid := UserAccess{UserID: 0, AllLibraries: true, MaxParentalRating: &maxRating13}

	readerDone := make(chan error, 1)
	go func() {
		_, err := svc.GetDetailStatic(ctx, admin, 101)
		readerDone <- err
	}()

	<-entered
	// Mutate DB to restricted policy and invalidate while reader 1 is mid-flight.
	repo.mu.Lock()
	repo.details[101] = &ItemDetail{
		ItemSummary: ItemSummary{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Restricted", ParentalRating: 18, Tags: []string{"mature"}},
		Tags:        []string{"mature"},
	}
	repo.mu.Unlock()
	svc.InvalidateDetail(101)

	// Unblock stale reader 1; its writeback MUST be dropped by epoch fencing.
	close(release)
	if err := <-readerDone; err != nil {
		t.Fatalf("raced GetDetailStatic: %v", err)
	}
	if _, cached := svc.detailCache.Get(101); cached {
		t.Fatal("stale in-flight read resurrected invalidated item into detailCache")
	}

	// Next read must load the fresh restricted metadata and enforce policy.
	if _, err := svc.GetDetailStatic(ctx, kid, 101); !errors.Is(err, ErrForbidden) {
		t.Fatalf("kid GetDetailStatic after policy update = %v, want ErrForbidden", err)
	}
	gotAdmin, err := svc.GetDetailStatic(ctx, admin, 101)
	if err != nil || gotAdmin.Title != "Restricted" || gotAdmin.ParentalRating != 18 {
		t.Fatalf("admin GetDetailStatic = (%+v, %v), want Restricted/18", gotAdmin, err)
	}

	// 3. Concurrent batch GetDetails + InvalidateDetail + stale writeback race.
	// Pick a second ID guaranteed to map to a distinct cache shard from 101.
	otherID := int64(200)
	for detailShardIndex(otherID) == detailShardIndex(101) {
		otherID++
	}
	batchEntered := make(chan struct{}, 1)
	batchRelease := make(chan struct{})
	var firstBatch atomic.Bool
	batchRepo := &fencedDetailRaceRepo{
		details: map[int64]*ItemDetail{
			101:     {ItemSummary: ItemSummary{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Stale 101"}},
			otherID: {ItemSummary: ItemSummary{ID: otherID, LibraryID: 1, Kind: KindMovie, Title: "Stable Other"}},
		},
		onGetMany: func([]int64) {
			if firstBatch.CompareAndSwap(false, true) {
				batchEntered <- struct{}{}
				<-batchRelease
			}
		},
	}
	batchSvc := NewService(batchRepo)

	batchDone := make(chan error, 1)
	go func() {
		_, err := batchSvc.GetDetails(ctx, admin, []int64{101, otherID})
		batchDone <- err
	}()

	<-batchEntered
	batchRepo.mu.Lock()
	batchRepo.details[101] = &ItemDetail{ItemSummary: ItemSummary{ID: 101, LibraryID: 1, Kind: KindMovie, Title: "Fresh 101"}}
	batchRepo.mu.Unlock()
	batchSvc.InvalidateDetail(101)
	close(batchRelease)
	if err := <-batchDone; err != nil {
		t.Fatalf("raced GetDetails: %v", err)
	}

	if _, cached := batchSvc.detailCache.Get(101); cached {
		t.Fatal("stale batch read resurrected invalidated item 101 into detailCache")
	}
	if gotOther, cached := batchSvc.detailCache.Get(otherID); !cached || gotOther.Title != "Stable Other" {
		t.Fatalf("unaffected shard item %d should remain cached, got (%+v, %v)", otherID, gotOther, cached)
	}
	fresh101, err := batchSvc.GetDetailStatic(ctx, admin, 101)
	if err != nil || fresh101.Title != "Fresh 101" {
		t.Fatalf("reload item 101 after fenced batch = (%+v, %v), want Fresh 101", fresh101, err)
	}
}
