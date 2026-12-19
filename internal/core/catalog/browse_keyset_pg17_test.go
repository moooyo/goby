package catalog

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/playstateoverlay"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestBrowseCursorCodecAndValidation(t *testing.T) {
	item := ItemSummary{
		ID:                 42,
		SortTitle:          "Dune Part Two",
		AddedAtUnix:        1700000000123,
		addedAtExact:       time.Date(2026, 12, 16, 10, 20, 30, 456789000, time.UTC),
		PremiereDate:       "2024-03-01",
		ReleaseYear:        2024,
		CommunityRating:    8.7,
		hasCommunityRating: true,
	}
	for _, sf := range []SortField{SortBySortTitle, SortByAddedAt, SortByPremiereDate, SortByCommunityRating} {
		tok := EncodeBrowseCursor(sf, item)
		key, id, ok := DecodeBrowseCursor(tok)
		if !ok || id != 42 {
			t.Fatalf("DecodeBrowseCursor(%s) = (%q, %d, %v)", sf, key, id, ok)
		}
		if !ValidateBrowseCursorKey(sf, key) {
			t.Fatalf("ValidateBrowseCursorKey(%s, %q) = false", sf, key)
		}
	}
	if _, _, ok := DecodeBrowseCursor("not-base64!!!"); ok {
		t.Fatal("expected invalid cursor to fail decode")
	}
	if ValidateBrowseCursorKey(SortByAddedAt, "not-a-time") {
		t.Fatal("expected invalid added_at cursor key to fail validation")
	}
	if ValidateBrowseCursorKey(SortByPremiereDate, "bad-date|2024") {
		t.Fatal("expected invalid premiere_date cursor key to fail validation")
	}
	if ValidateBrowseCursorKey(SortByCommunityRating, "not-a-float") {
		t.Fatal("expected invalid community_rating cursor key to fail validation")
	}
}

func TestBuildLongTailKeysetAndSkipTotalSQL(t *testing.T) {
	acc := UserAccess{UserID: 7, AllLibraries: true}
	sqlText, args, ok := buildLongTailQuery(acc, LongTailFilter{
		LibraryIDs:   []int64{1},
		SortBy:       SortBySortTitle,
		AfterSortKey: "dune",
		AfterID:      10,
		SkipTotal:    true,
		Limit:        25,
	})
	if !ok || len(args) == 0 {
		t.Fatalf("buildLongTailQuery failed: ok=%v args=%v", ok, args)
	}
	if !strings.Contains(sqlText, "SELECT -1::int AS total_count") {
		t.Fatalf("expected SkipTotal to skip COUNT(*):\n%s", sqlText)
	}
	if strings.Contains(sqlText, "OFFSET ") {
		t.Fatalf("expected keyset query to omit OFFSET:\n%s", sqlText)
	}
	if !strings.Contains(sqlText, `(lower(ci.sort_title) COLLATE "C", ci.id) > (`) {
		t.Fatalf("expected sort_title keyset tuple predicate:\n%s", sqlText)
	}
}

type staticOverlayReader struct {
	deltas map[int64]map[int64]playstateoverlay.Entry
}

func (r *staticOverlayReader) HasUserOverlay(userID int64) bool {
	return len(r.deltas[userID]) > 0
}

func (r *staticOverlayReader) LookupOverlay(userID, itemID int64) (playstateoverlay.Entry, bool) {
	e, ok := r.deltas[userID][itemID]
	return e, ok
}

func (r *staticOverlayReader) RecentUserDeltas(userID int64) map[int64]playstateoverlay.Entry {
	src := r.deltas[userID]
	if len(src) == 0 {
		return nil
	}
	cp := make(map[int64]playstateoverlay.Entry, len(src))
	for k, v := range src {
		cp[k] = v
	}
	return cp
}

func (r *staticOverlayReader) InvalidateUserOverlay(userID int64) { delete(r.deltas, userID) }
func (r *staticOverlayReader) InvalidateAllUserOverlays()         { clear(r.deltas) }
func (r *staticOverlayReader) OverlayStats() (int, int64)         { return len(r.deltas), 0 }

func TestHomeCacheStaysWarmAcrossSteadyHeartbeatsWhileServingLivePosition(t *testing.T) {
	ctx := context.Background()
	repo := newHomeCacheTestRepo()
	svc := NewService(repo)
	ov := &staticOverlayReader{
		deltas: map[int64]map[int64]playstateoverlay.Entry{
			1: {
				101: {
					State:        playstateoverlay.State{PositionMS: 15_000, LastPlayedUnix: 10_000},
					ProgressOnly: true,
				},
			},
		},
	}
	svc.SetPlaystateOverlay(ov)

	acc := UserAccess{UserID: 1, AllLibraries: true}
	h1, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home #1: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 1 {
		t.Fatalf("Home #1 calls = %d, want 1", repo.homeFallbackCalls.Load())
	}
	if len(h1.Resume) == 0 || h1.Resume[0].UserState.PositionMS != 15_000 {
		t.Fatalf("Home #1 Resume = %+v, want item 101 at 15000ms", h1.Resume)
	}

	// Simulate steady-state progress heartbeat updating overlay in-place WITHOUT bumping userPlaystateGen.
	ov.deltas[1][101] = playstateoverlay.Entry{
		State:        playstateoverlay.State{PositionMS: 90_000, LastPlayedUnix: 20_000},
		ProgressOnly: true,
	}

	h2, err := svc.Home(ctx, acc, 10)
	if err != nil {
		t.Fatalf("Home #2: %v", err)
	}
	if repo.homeFallbackCalls.Load() != 1 {
		t.Fatalf("expected homeCache HIT without DB reload (calls=1), got %d", repo.homeFallbackCalls.Load())
	}
	if len(h2.Resume) == 0 || h2.Resume[0].UserState.PositionMS != 90_000 {
		t.Fatalf("expected live overlaid PositionMS=90000 on Home cache hit, got %+v", h2.Resume)
	}

	// Same check for HomeResume section cache.
	r1, err := svc.HomeResume(ctx, acc, 10)
	if err != nil || len(r1) == 0 || r1[0].UserState.PositionMS != 90_000 {
		t.Fatalf("HomeResume #1 = %+v err=%v", r1, err)
	}
	ov.deltas[1][101] = playstateoverlay.Entry{
		State:        playstateoverlay.State{PositionMS: 135_000, LastPlayedUnix: 30_000},
		ProgressOnly: true,
	}
	r2, err := svc.HomeResume(ctx, acc, 10)
	if err != nil {
		t.Fatalf("HomeResume #2: %v", err)
	}
	if repo.homeResumeCalls.Load() != 1 {
		t.Fatalf("expected HomeResume cache HIT (calls=1), got %d", repo.homeResumeCalls.Load())
	}
	if len(r2) == 0 || r2[0].UserState.PositionMS != 135_000 {
		t.Fatalf("expected live PositionMS=135000 on HomeResume cache hit, got %+v", r2)
	}
}

func TestPG17KeysetPaginationVideoSummaryAndPrefixScan(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)

	var libID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('KeysetMovies', 'movie', '/media/ks') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}

	type seedRow struct {
		title     string
		sort      string
		year      *int16
		premiere  *string
		rating    *float32
		addedOff  time.Duration
		codec     string
		height    int32
		transfer  string
		dvProfile int16
	}
	y := func(v int16) *int16 { return &v }
	s := func(v string) *string { return &v }
	r := func(v float32) *float32 { return &v }
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	seeds := []seedRow{
		{title: "Alpha", sort: "alpha", year: y(2020), premiere: s("2020-05-01"), rating: r(8.5), addedOff: 100 * time.Microsecond, codec: "HEVC", height: 2160, transfer: "smpte2084"},
		{title: "Alpha Redux", sort: "alpha", year: y(2020), premiere: s("2020-05-01"), rating: r(8.5), addedOff: 250 * time.Microsecond, codec: "h264", height: 1080, transfer: "bt709"},
		{title: "Bravo", sort: "bravo", year: y(2021), premiere: nil, rating: r(7.2), addedOff: 250 * time.Microsecond, codec: "av1", height: 2160, transfer: "arib-std-b67"},
		{title: "Charlie", sort: "charlie", year: nil, premiere: nil, rating: nil, addedOff: 2 * time.Millisecond, codec: "h264", height: 720, transfer: "bt709"},
		{title: "Delta", sort: "delta", year: y(2019), premiere: s("2019-01-10"), rating: nil, addedOff: 3 * time.Millisecond, codec: "hevc", height: 1080, transfer: "bt709"},
		{title: "Echo", sort: "echo", year: y(2024), premiere: s("2024-06-15"), rating: r(9.1), addedOff: 4 * time.Millisecond, codec: "hevc", height: 2160, transfer: "smpte2084", dvProfile: 8},
		{title: "2001 Space", sort: "2001 space", year: y(1968), premiere: s("1968-04-02"), rating: r(8.3), addedOff: 5 * time.Millisecond, codec: "h264", height: 1080, transfer: "bt709"},
	}

	var allItemIDs []int64
	for i, row := range seeds {
		var itemID, assetID, verID int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year, premiere_date, community_rating, added_at)
			VALUES ($1, 'movie', $2, $3, $4, $5, $6::date, $7, $8)
			RETURNING id`,
			libID, "k:"+row.title, row.title, row.sort, row.year, row.premiere, row.rating, baseTime.Add(row.addedOff),
		).Scan(&itemID); err != nil {
			t.Fatalf("seed item %d: %v", i, err)
		}
		allItemIDs = append(allItemIDs, itemID)
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_assets (library_id, rel_path, file_size, mtime_ns, duration_ms, status)
			VALUES ($1, $2, 1000, 1, 6000000, 'active') RETURNING id`,
			libID, row.title+".mkv",
		).Scan(&assetID); err != nil {
			t.Fatalf("seed asset %d: %v", i, err)
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_versions (item_id, label, is_default) VALUES ($1, 'default', TRUE) RETURNING id`,
			itemID,
		).Scan(&verID); err != nil {
			t.Fatalf("seed version %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms) VALUES ($1, 0, $2, 0, 6000000)`,
			verID, assetID,
		); err != nil {
			t.Fatalf("seed segment %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE media_assets
			SET streams = jsonb_build_array(jsonb_build_object(
				'stream_index', 0, 'kind', 'video', 'codec', $2::text,
				'width', 1920, 'height', $3::integer, 'color_transfer', $4::text, 'dv_profile', $5::smallint
			))
			WHERE id = $1`,
			assetID, row.codec, row.height, row.transfer, row.dvProfile,
		); err != nil {
			t.Fatalf("seed stream %d: %v", i, err)
		}
	}

	if err := pg.RefreshAllMaterializedSummaries(ctx, pool); err != nil {
		t.Fatalf("RefreshAllMaterializedSummaries: %v", err)
	}

	// 1. Verify materialized video summary columns on catalog_items.
	var hdrCount, hlgCount, dvCount int
	if err := pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE has_hdr),
			COUNT(*) FILTER (WHERE has_hlg),
			COUNT(*) FILTER (WHERE has_dolby_vision)
		FROM catalog_items WHERE library_id = $1`, libID,
	).Scan(&hdrCount, &hlgCount, &dvCount); err != nil {
		t.Fatalf("count video ranges: %v", err)
	}
	if hdrCount != 3 || hlgCount != 1 || dvCount != 1 {
		t.Fatalf("video range counts = (hdr=%d, hlg=%d, dv=%d), want (3, 1, 1)", hdrCount, hlgCount, dvCount)
	}

	repo := NewPGRepository(pool)
	acc := UserAccess{UserID: 0, AllLibraries: true}

	// Verify VideoRange filters directly on catalog_items.
	if hdrItems, hdrTotal, err := repo.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{libID},
		VideoRange: VideoRangeHDR,
		Limit:      20,
	}); err != nil || hdrTotal != 3 || len(hdrItems) != 3 {
		t.Fatalf("QueryLongTail(VideoRangeHDR) = (len=%d total=%d err=%v), want 3", len(hdrItems), hdrTotal, err)
	}
	if hlgItems, hlgTotal, err := repo.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{libID},
		VideoRange: VideoRangeHLG,
		Limit:      20,
	}); err != nil || hlgTotal != 1 || len(hlgItems) != 1 || hlgItems[0].Title != "Bravo" {
		t.Fatalf("QueryLongTail(VideoRangeHLG) = (%+v, total=%d, err=%v), want [Bravo]", hlgItems, hlgTotal, err)
	}
	if dvItems, dvTotal, err := repo.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{libID},
		VideoRange: VideoRangeDV,
		Limit:      20,
	}); err != nil || dvTotal != 1 || len(dvItems) != 1 || dvItems[0].Title != "Echo" {
		t.Fatalf("QueryLongTail(VideoRangeDV) = (%+v, total=%d, err=%v), want [Echo]", dvItems, dvTotal, err)
	}

	// 2. Verify codec / MinHeight / MaxHeight filters directly on catalog_items.
	hevc4k, hevcTotal, err := repo.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{libID},
		Codec:      "HEVC",
		MinHeight:  2160,
		Limit:      20,
	})
	if err != nil || hevcTotal != 2 || len(hevc4k) != 2 {
		t.Fatalf("QueryLongTail(HEVC, >=2160) = (len=%d total=%d err=%v), want 2", len(hevc4k), hevcTotal, err)
	}
	sdOrHD, sdTotal, err := repo.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs: []int64{libID},
		MaxHeight:  1080,
		Limit:      20,
	})
	if err != nil || sdTotal != 4 || len(sdOrHD) != 4 {
		t.Fatalf("QueryLongTail(<=1080) = (len=%d total=%d err=%v), want 4", len(sdOrHD), sdTotal, err)
	}

	// 3. Verify prefix LIKE and '#' regex filters.
	prefixed, prefTotal, err := repo.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs:     []int64{libID},
		NameStartsWith: "al",
		Limit:          20,
	})
	if err != nil || prefTotal != 2 || len(prefixed) != 2 {
		t.Fatalf("QueryLongTail(prefix=al) = (len=%d total=%d err=%v), want 2", len(prefixed), prefTotal, err)
	}
	hashItems, hashTotal, err := repo.QueryLongTail(ctx, acc, LongTailFilter{
		LibraryIDs:     []int64{libID},
		NameStartsWith: "#",
		Limit:          20,
	})
	if err != nil || hashTotal != 1 || len(hashItems) != 1 || hashItems[0].Title != "2001 Space" {
		t.Fatalf("QueryLongTail(prefix=#) = (%+v, total=%d, err=%v)", hashItems, hashTotal, err)
	}

	// 4. Verify 100% parity between keyset cursor pagination (page size 2, SkipTotal=true)
	//    and full offset scan across ALL 4 sort fields in BOTH ASC and DESC!
	for _, sf := range []SortField{SortBySortTitle, SortByAddedAt, SortByPremiereDate, SortByCommunityRating} {
		for _, desc := range []bool{false, true} {
			expected, total, err := repo.QueryLongTail(ctx, acc, LongTailFilter{
				LibraryIDs: []int64{libID},
				SortBy:     sf,
				Desc:       desc,
				Offset:     0,
				Limit:      100,
			})
			if err != nil || total != len(allItemIDs) {
				t.Fatalf("offset baseline(%s, desc=%v): total=%d err=%v", sf, desc, total, err)
			}
			var wantIDs []int64
			for _, it := range expected {
				wantIDs = append(wantIDs, it.ID)
			}

			var gotIDs []int64
			var afterKey string
			var afterID int64
			for pageNum := 0; pageNum < 10; pageNum++ {
				page, pTotal, err := repo.QueryLongTail(ctx, acc, LongTailFilter{
					LibraryIDs:   []int64{libID},
					SortBy:       sf,
					Desc:         desc,
					AfterSortKey: afterKey,
					AfterID:      afterID,
					SkipTotal:    true,
					Limit:        2,
				})
				if err != nil {
					t.Fatalf("keyset(%s, desc=%v) page %d: %v", sf, desc, pageNum, err)
				}
				if pTotal != -1 {
					t.Fatalf("keyset(%s, desc=%v) SkipTotal returned total=%d, want -1", sf, desc, pTotal)
				}
				if len(page) == 0 {
					break
				}
				for _, it := range page {
					gotIDs = append(gotIDs, it.ID)
				}
				last := page[len(page)-1]
				afterKey = BrowseSortKey(sf, last)
				afterID = last.ID
			}
			if !slices.Equal(gotIDs, wantIDs) {
				t.Fatalf("keyset parity mismatch(%s, desc=%v):\n got: %v\nwant: %v", sf, desc, gotIDs, wantIDs)
			}
		}
	}
}
