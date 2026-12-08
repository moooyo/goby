package catalogindex

import (
	"fmt"
	"sync"
	"testing"
)

var (
	bench50kOnce   sync.Once
	bench50kEngine *Engine
	benchSeriesIDs []string
)

func getBench50kEngine() *Engine {
	bench50kOnce.Do(func() {
		const (
			numMovies  = 10000
			numSeries  = 1000
			numSeasons = 3
			epsPerSn   = 12 // 1000 series + 3000 seasons + 36000 episodes + 10000 movies = 50,000 items
		)
		items := make([]ItemRecord, 0, numMovies+numSeries*(1+numSeasons+numSeasons*epsPerSn))
		englishWords := []string{
			"Shadow", "Chronicles", "Horizon", "Empire", "Voyage",
			"Phantom", "Legacy", "Protocol", "Nebula", "Frontier",
			"Catalyst", "Genesis", "Echoes", "Reckoning", "Odyssey",
		}
		cjkTitles := []string{
			"流浪地球", "千与千寻", "三体宇宙", "长安三万里", "龙猫物语",
			"幽灵公主", "大话西游", "卧虎藏龙", "霸王别姬", "无间道",
		}
		genres := [][]string{
			{"Sci-Fi", "Action"},
			{"Drama"},
			{"Animation", "Adventure"},
			{"Thriller", "Mystery"},
			{"Comedy"},
		}

		// 10,000 Movies across lib-movies.
		for i := 0; i < numMovies; i++ {
			name := fmt.Sprintf("%s %s %05d", englishWords[i%len(englishWords)], englishWords[(i*7)%len(englishWords)], i)
			orig := ""
			if i%5 == 0 {
				name = fmt.Sprintf("%s 第%d部", cjkTitles[i%len(cjkTitles)], i)
				orig = fmt.Sprintf("Origin %s %05d", englishWords[i%len(englishWords)], i)
			}
			if i == 4242 {
				name = "The Matrix Reloaded Special"
				orig = "黑客帝国2"
			}
			items = append(items, ItemRecord{
				ID:            fmt.Sprintf("mov-%05d", i),
				LibraryID:     "lib-movies",
				Type:          "Movie",
				Name:          name,
				OriginalTitle: orig,
				CreatedAtUnix: int64(1700000000 + i*10),
				PremiereYear:  1990 + (i % 35),
				Genres:        genres[i%len(genres)],
				Playable:      true,
			})
		}

		// 1,000 Series * (1 Series + 3 Seasons + 36 Episodes) = 40,000 items in lib-tv.
		benchSeriesIDs = make([]string, 0, numSeries)
		for s := 0; s < numSeries; s++ {
			sid := fmt.Sprintf("ser-%04d", s)
			benchSeriesIDs = append(benchSeriesIDs, sid)
			sname := fmt.Sprintf("%s Series %04d", englishWords[s%len(englishWords)], s)
			if s%4 == 0 {
				sname = fmt.Sprintf("%s 剧集 %04d", cjkTitles[s%len(cjkTitles)], s)
			}
			items = append(items, ItemRecord{
				ID:            sid,
				LibraryID:     "lib-tv",
				Type:          "Series",
				Name:          sname,
				CreatedAtUnix: int64(1690000000 + s*100),
				Genres:        genres[s%len(genres)],
				IsFolder:      true,
			})
			for sn := 1; sn <= numSeasons; sn++ {
				snID := fmt.Sprintf("%s-s%02d", sid, sn)
				items = append(items, ItemRecord{
					ID:            snID,
					LibraryID:     "lib-tv",
					ParentID:      sid,
					SeriesID:      sid,
					Type:          "Season",
					Name:          fmt.Sprintf("Season %d", sn),
					SeasonNumber:  sn,
					CreatedAtUnix: int64(1695000000 + s*100 + sn),
					IsFolder:      true,
				})
				for ep := 1; ep <= epsPerSn; ep++ {
					epID := fmt.Sprintf("%s-s%02de%02d", sid, sn, ep)
					items = append(items, ItemRecord{
						ID:            epID,
						LibraryID:     "lib-tv",
						ParentID:      snID,
						SeriesID:      sid,
						SeasonID:      snID,
						Type:          "Episode",
						Name:          fmt.Sprintf("%s S%02dE%02d", sname, sn, ep),
						SeasonNumber:  sn,
						EpisodeNumber: ep,
						CreatedAtUnix: int64(1700000000 + s*50 + sn*10 + ep),
						Playable:      true,
					})
				}
			}
		}

		eng := NewEngine()
		eng.Rebuild(items, 1)

		// Seed a realistic active user with 400 played movies, 25 watched series, and 8 in-progress items.
		states := make([]UserItemState, 0, 1000)
		for i := 0; i < 400; i++ {
			states = append(states, UserItemState{
				ItemID:         fmt.Sprintf("mov-%05d", i*20),
				Played:         true,
				LastPlayedUnix: int64(1710000000 + i),
			})
		}
		for s := 0; s < 25; s++ {
			sid := fmt.Sprintf("ser-%04d", s*30)
			for ep := 1; ep <= 6; ep++ {
				states = append(states, UserItemState{
					ItemID:         fmt.Sprintf("%s-s01e%02d", sid, ep),
					Played:         true,
					LastPlayedUnix: int64(1715000000 + s*100 + ep),
				})
			}
		}
		for i := 0; i < 8; i++ {
			states = append(states, UserItemState{
				ItemID:                fmt.Sprintf("mov-%05d", 9000+i),
				Played:                false,
				PlaybackPositionTicks: int64(1200_000_000 + i*1000),
				LastPlayedUnix:        int64(1720000000 + i*60),
			})
		}
		eng.SeedUser("bench-user", states)
		// Warm projection once outside benchmark timer.
		_ = eng.NextUp(NextUpQuery{UserID: "bench-user", Limit: 20})

		bench50kEngine = eng
	})
	return bench50kEngine
}

func BenchmarkSearch50k(b *testing.B) {
	eng := getBench50kEngine()

	b.Run("EnglishTrigram", func(b *testing.B) {
		q := SearchQuery{UserID: "bench-user", Query: "Matrix Reloaded", Limit: 20}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := eng.Search(q)
			if res.TotalCount == 0 {
				b.Fatal("expected match")
			}
		}
	})

	b.Run("CJKBigram", func(b *testing.B) {
		q := SearchQuery{UserID: "bench-user", Query: "黑客帝国", Limit: 20}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := eng.Search(q)
			if res.TotalCount == 0 {
				b.Fatal("expected CJK match")
			}
		}
	})

	b.Run("MultiTokenFiltered", func(b *testing.B) {
		q := SearchQuery{
			UserID:            "bench-user",
			Query:             "Chronicles 001",
			AllowedLibraryIDs: []string{"lib-movies"},
			IncludeTypes:      []string{"Movie"},
			PlayedFilter:      boolPtr(false),
			Limit:             20,
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = eng.Search(q)
		}
	})
}

func BenchmarkLatest50k(b *testing.B) {
	eng := getBench50kEngine()

	b.Run("GroupedExcludePlayed", func(b *testing.B) {
		q := LatestQuery{
			UserID:        "bench-user",
			ExcludePlayed: true,
			GroupBySeries: true,
			Limit:         24,
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := eng.Latest(q)
			if len(res) != 24 {
				b.Fatalf("len = %d, want 24", len(res))
			}
		}
	})

	b.Run("MoviesLibrary", func(b *testing.B) {
		q := LatestQuery{
			UserID:        "bench-user",
			LibraryID:     "lib-movies",
			ExcludePlayed: true,
			Limit:         24,
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := eng.Latest(q)
			if len(res) != 24 {
				b.Fatalf("len = %d, want 24", len(res))
			}
		}
	})
}

func BenchmarkNextUp50k(b *testing.B) {
	eng := getBench50kEngine()
	q := NextUpQuery{UserID: "bench-user", Limit: 20}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := eng.NextUp(q)
		if len(res) != 20 {
			b.Fatalf("len = %d, want 20", len(res))
		}
	}
}

func BenchmarkUnplayedCounts50k(b *testing.B) {
	eng := getBench50kEngine()

	b.Run("Batch20Series", func(b *testing.B) {
		cids := benchSeriesIDs[:20]
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := eng.UnplayedCounts("bench-user", cids)
			if len(res) != 20 {
				b.Fatalf("len = %d, want 20", len(res))
			}
		}
	})

	b.Run("FullLibrary40k", func(b *testing.B) {
		cids := []string{"lib-tv", "lib-movies"}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := eng.UnplayedCounts("bench-user", cids)
			if res["lib-tv"] <= 0 || res["lib-movies"] <= 0 {
				b.Fatalf("unexpected counts: %+v", res)
			}
		}
	})
}

func BenchmarkResume50k(b *testing.B) {
	eng := getBench50kEngine()
	q := ResumeQuery{UserID: "bench-user", Limit: 20}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := eng.Resume(q)
		if len(res) != 8 {
			b.Fatalf("len = %d, want 8", len(res))
		}
	}
}
