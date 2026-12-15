package catalog

import (
	"context"
	"fmt"
	"sync"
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

	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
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
	svc := NewService(NewIndex(DefaultIndexConfig()), repo)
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
