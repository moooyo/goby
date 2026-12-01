//go:build linux

package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/media"
)

func TestFastIngestZeroNFOImmediatelyVisibleToRestrictedUsers(t *testing.T) {
	prober := forceProbeVersionedFunc(versionedEpisodePairTestProbe)
	ctx, pool, store, root, admin := libraryIntegrationStore(t, prober)
	store.deferLocalMetadata = true

	moviesRoot := filepath.Join(root, "movies")
	noNFOMovie := libraryIntegrationFile(t, moviesRoot, "NoNFO/Clean.mp4", "video:clean-movie")
	withNFOMovie := libraryIntegrationFile(t, moviesRoot, "WithNFO/Rated.mp4", "video:rated-movie")
	libraryIntegrationFile(t, moviesRoot, "WithNFO/Rated.nfo", `<movie><title>Rated Movie</title><mpaa>R</mpaa></movie>`)

	tvRoot := filepath.Join(root, "tv")
	noNFOEpisode := libraryIntegrationFile(t, tvRoot, "CleanShow/Season 01/CleanShow.S01E01.mp4", "video:clean-ep")
	withNFOEpisode := libraryIntegrationFile(t, tvRoot, "RatedShow/Season 01/RatedShow.S01E01.mp4", "video:rated-ep")
	libraryIntegrationFile(t, tvRoot, "RatedShow/tvshow.nfo", `<tvshow><title>Rated Show</title><mpaa>TV-MA</mpaa></tvshow>`)

	moviesLib := libraryIntegrationCreate(t, ctx, store, "Fast Movies", "movies", moviesRoot)
	tvLib := libraryIntegrationCreate(t, ctx, store, "Fast TV", "tvshows", tvRoot)

	const restricted = "restricted-fast-viewer"
	libraryIntegrationUser(t, ctx, pool, restricted, false, true, nil)
	if _, err := pool.Exec(ctx, `UPDATE users SET policy=policy||'{"MaxParentalRating":5,"BlockedTags":["Restricted"]}'::jsonb WHERE id=$1`, restricted); err != nil {
		t.Fatal(err)
	}

	movieJob := libraryIntegrationScan(t, ctx, store, moviesLib.ID, "Completed")
	tvJob := libraryIntegrationScan(t, ctx, store, tvLib.ID, "Completed")
	if movieJob.Error != "" || tvJob.Error != "" {
		t.Fatalf("fast scans failed: movie=%+v tv=%+v", movieJob, tvJob)
	}

	// NFO-less items must NOT have import_nfo pending and must be immediately
	// visible to a parental-rating/tag-restricted user before any NFO task runs.
	cleanMovieItem := nfoCatalogItem(t, ctx, store, admin, moviesLib.ID, noNFOMovie)
	ratedMovieItem := nfoCatalogItem(t, ctx, store, admin, moviesLib.ID, withNFOMovie)
	cleanShowItem := nfoCatalogItem(t, ctx, store, admin, tvLib.ID, filepath.Join(tvRoot, "CleanShow"))
	cleanSeasonItem := nfoCatalogItem(t, ctx, store, admin, tvLib.ID, filepath.Join(tvRoot, "CleanShow", "Season 01"))
	cleanEpItem := nfoCatalogItem(t, ctx, store, admin, tvLib.ID, noNFOEpisode)
	ratedShowItem := nfoCatalogItem(t, ctx, store, admin, tvLib.ID, filepath.Join(tvRoot, "RatedShow"))
	ratedEpItem := nfoCatalogItem(t, ctx, store, admin, tvLib.ID, withNFOEpisode)

	assertFastIngestNFOPhases(t, ctx, pool, cleanMovieItem.ID, movieJob.ID, false, true)
	assertFastIngestNFOPhases(t, ctx, pool, ratedMovieItem.ID, movieJob.ID, true, true)
	assertFastIngestNFOPhases(t, ctx, pool, cleanShowItem.ID, tvJob.ID, false, true)
	assertFastIngestNFOPhases(t, ctx, pool, cleanSeasonItem.ID, tvJob.ID, false, true)
	assertFastIngestNFOPhases(t, ctx, pool, cleanEpItem.ID, tvJob.ID, false, true)
	assertFastIngestNFOPhases(t, ctx, pool, ratedShowItem.ID, tvJob.ID, true, true)
	assertFastIngestNFOPhases(t, ctx, pool, ratedEpItem.ID, tvJob.ID, false, true)

	for _, visibleID := range []string{cleanMovieItem.ID, cleanShowItem.ID, cleanSeasonItem.ID, cleanEpItem.ID} {
		if _, err := store.GetItem(ctx, restricted, visibleID); err != nil {
			t.Fatalf("NFO-less item %s was hidden from restricted user: %v", visibleID, err)
		}
	}
	for _, hiddenID := range []string{ratedMovieItem.ID, ratedShowItem.ID, ratedEpItem.ID} {
		if _, err := store.GetItem(ctx, restricted, hiddenID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("item %s with pending NFO bypassed restricted policy: %v", hiddenID, err)
		}
	}
}

func TestFastIngestColdNFOAbsenceRollsBackOnConcurrentCreation(t *testing.T) {
	for _, tc := range []struct {
		name, collectionType, mediaRel, targetRel, nfoRel, nfoBody, itemType string
		isFolder                                                             bool
	}{
		{"cold movie", "movies", "Film.mp4", "Film.mp4", "Film.nfo", `<movie><title>Late Film</title><mpaa>R</mpaa></movie>`, "Movie", false},
		{"cold series folder", "tvshows", "Show/Season 01/Show.S01E01.mp4", "Show", "Show/tvshow.nfo", `<tvshow><title>Late Show</title><mpaa>TV-MA</mpaa></tvshow>`, "Series", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := &fastIngestNFOTrace{}
			ctx, pool, store, approved, viewer := fastIngestNFOTracedStore(t, trace)
			root := filepath.Join(approved, "media")
			libraryIntegrationFile(t, root, tc.mediaRel, "video:cold-race")
			targetPath := filepath.Join(root, filepath.FromSlash(tc.targetRel))
			nfoPath := filepath.Join(root, filepath.FromSlash(tc.nfoRel))
			collection := createFastIngestNFOLibrary(t, ctx, pool, store, tc.collectionType, root, false)

			trace.mu.Lock()
			trace.owner = store.ownership.conn.Conn()
			trace.matches = func(data pgx.TraceQueryStartData) bool {
				if !strings.HasPrefix(data.SQL, "INSERT INTO items") {
					return false
				}
				if tc.isFolder {
					return len(data.Args) >= 9 && data.Args[6] == tc.itemType && data.Args[7] == targetPath
				}
				return len(data.Args) >= 8 && data.Args[6] == tc.itemType && data.Args[7] == targetPath
			}
			trace.mutate = func() error {
				return changeFastIngestNFOFixture(nfoPath, tc.nfoBody, false)
			}
			trace.mu.Unlock()

			job := libraryIntegrationScan(t, ctx, store, collection.ID, "Completed")
			trace.mu.Lock()
			injected, mutationErr, outcome := trace.injected, trace.err, trace.outcome
			trace.mu.Unlock()
			if !injected || mutationErr != nil || outcome != "ROLLBACK" {
				t.Fatalf("concurrent NFO creation did not roll back cold absence proof: injected=%t err=%v outcome=%q", injected, mutationErr, outcome)
			}
			if job.Added != 1 {
				t.Fatalf("retry after concurrent NFO creation did not publish item: %+v", job)
			}
			item := nfoCatalogItem(t, ctx, store, viewer, collection.ID, targetPath)
			assertFastIngestNFOPhases(t, ctx, pool, item.ID, job.ID, true, false)
		})
	}
}

type subtitleQueryCountTrace struct {
	subtitleQueries atomic.Int64
}

func (trace *subtitleQueryCountTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "item_subtitles") || strings.Contains(data.SQL, "item_bitmap_subtitles") {
		trace.subtitleQueries.Add(1)
	}
	return ctx
}

func (trace *subtitleQueryCountTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

func TestColdScanSkipsEmptySubtitleQueriesAndDetectsConcurrentSidecar(t *testing.T) {
	t.Run("no subtitles skips subtitle queries", func(t *testing.T) {
		trace := &subtitleQueryCountTrace{}
		prober := forceProbeVersionedFunc(versionedEpisodePairTestProbe)
		ctx, pool, previous, approved, _ := libraryIntegrationStore(t, prober)
		if err := previous.Close(ctx); err != nil {
			t.Fatal(err)
		}
		cfg := pool.Config()
		cfg.ConnConfig.Tracer = trace
		tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		libraryIntegrationPoolCleanup(t, tracedPool)
		store, err := New(tracedPool, prober, []string{approved}, WithDeferredLocalMetadata())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := store.Close(closeCtx); err != nil {
				t.Errorf("close traced store: %v", err)
			}
		})
		moviesRoot := filepath.Join(approved, "movies")
		for i := 1; i <= 5; i++ {
			libraryIntegrationFile(t, moviesRoot, fmt.Sprintf("M%d/M%d.mp4", i, i), fmt.Sprintf("video:%d", i))
		}
		lib := libraryIntegrationCreate(t, ctx, store, "No Subs", "movies", moviesRoot)
		trace.subtitleQueries.Store(0)
		job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
		if job.Error != "" || job.Added != 5 {
			t.Fatalf("clean cold scan failed: %+v", job)
		}
		if count := trace.subtitleQueries.Load(); count != 0 {
			t.Fatalf("cold scan without external subtitles issued %d subtitle SQL queries, want 0", count)
		}
	})

	t.Run("concurrent srt written during probe is still indexed", func(t *testing.T) {
		var once sync.Once
		var srtPath string
		prober := scanProberFunc(func(_ context.Context, file *os.File) (media.Info, error) {
			once.Do(func() {
				// Advance directory mtime/ctime after walk() already read entries.
				time.Sleep(5 * time.Millisecond)
				_ = os.WriteFile(srtPath, []byte("1\n00:00:00,000 --> 00:00:01,000\nHello\n"), 0600)
			})
			return scanProbeFixtureInfo(file)
		})
		ctx, pool, store, root, admin := libraryIntegrationStore(t, prober)
		moviesRoot := filepath.Join(root, "movies")
		moviePath := libraryIntegrationFile(t, moviesRoot, "Film/Film.mp4", "video:concurrent-srt")
		srtPath = filepath.Join(filepath.Dir(moviePath), "Film.en.srt")
		lib := libraryIntegrationCreate(t, ctx, store, "Concurrent SRT", "movies", moviesRoot)
		job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
		if job.Added != 1 {
			t.Fatalf("scan with concurrent srt failed: %+v", job)
		}
		item := nfoCatalogItem(t, ctx, store, admin, lib.ID, moviePath)
		var subCount int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM item_subtitles WHERE item_id=$1 AND active`, item.ID).Scan(&subCount); err != nil || subCount != 1 {
			t.Fatalf("concurrently added srt was missed: count=%d job=%+v err=%v", subCount, job, err)
		}
	})
}

func TestRenameCandidateStreamSkipsMoreThanEightClaimedHardlinks(t *testing.T) {
	ctx, pool, store, root, _ := libraryIntegrationStore(t, &libraryFixtureProber{})
	moviesRoot := filepath.Join(root, "movies")
	first := libraryIntegrationFile(t, moviesRoot, "Link00.mp4", "video:hardlink-rename")
	for i := 1; i < 10; i++ {
		if err := os.Link(first, filepath.Join(moviesRoot, fmt.Sprintf("Link%02d.mp4", i))); err != nil {
			t.Fatal(err)
		}
	}
	lib := libraryIntegrationCreate(t, ctx, store, "Hardlink Rename", "movies", moviesRoot)
	initial := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if initial.Error != "" || initial.Added != 10 {
		t.Fatalf("initial hardlink scan = %+v", initial)
	}
	rows, err := pool.Query(ctx, `SELECT id, relative_path FROM items WHERE library_id=$1 AND type='Movie' ORDER BY created_at, id`, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	type entry struct{ id, rel string }
	var items []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.rel); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		items = append(items, e)
	}
	rows.Close()
	if len(items) != 10 {
		t.Fatalf("got %d items, want 10", len(items))
	}
	// Rename the 10th item (index 9) while claiming the first 9 items, proving
	// in-memory claim filtering still reaches past the first 8 claimed rows.
	target := items[9]
	renamedPath := filepath.Join(moviesRoot, "RenamedTarget.mp4")
	if err := os.Rename(filepath.Join(moviesRoot, target.rel), renamedPath); err != nil {
		t.Fatal(err)
	}
	state := scanClaimLookupState(t, ctx, store, lib, moviesRoot)
	scanClaimLookupAuthorize(t, state)
	state.themes = &themeScan{claimed: make(map[string]string, 9)}
	for i := 0; i < 9; i++ {
		state.themes.claimed[items[i].id] = "ordinary:" + state.root.id + ":" + items[i].rel
	}
	info := scanClaimLookupInfo(t, renamedPath)
	found, err := state.findStoredFileForRole("RenamedTarget.mp4", info, scannedRoleOrdinary)
	if err != nil || found.id != target.id {
		t.Fatalf("rename lookup past 9 claimed hardlinks = %q (err=%v), want %q", found.id, err, target.id)
	}
}

func TestClassifyExtraAndThemeDirectoryZeroHitSkipsPrimaryIO(t *testing.T) {
	dir := t.TempDir()
	libraryIntegrationFile(t, dir, "Feature.mp4", "video:ordinary")
	libraryIntegrationFile(t, dir, "Feature.en.srt", "1\n00:00:00,000 --> 00:00:01,000\nHi\n")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Leave store, task, and opened nil: entering runPrimaryScanMetadata would
	// immediately fail with ErrUnavailable.
	for _, collectionType := range []string{"movies", "tvshows", "music"} {
		state := &scanState{
			library: Library{CollectionType: collectionType},
			extras:  &extraScan{markers: map[string]bool{}, groups: map[string]*extraDirectoryScan{}},
			themes:  &themeScan{markers: map[string]bool{}, directories: map[string]os.FileInfo{}, groups: map[string]*themeDirectoryScan{}},
		}
		got, err := state.classifyExtraDirectory("Feature", entries, info)
		if err != nil || len(got) != len(entries) {
			t.Fatalf("%s extra zero-hit fast path failed: len=%d err=%v", collectionType, len(got), err)
		}
		got, err = state.classifyThemeDirectory("Feature", got, info)
		if err != nil || len(got) != len(entries) {
			t.Fatalf("%s theme zero-hit fast path failed: len=%d err=%v", collectionType, len(got), err)
		}
		if state.themes.directories["Feature"] != info {
			t.Fatalf("%s theme zero-hit fast path did not record directory info", collectionType)
		}
	}
}

type freshInsertQueryTrace struct {
	mu          sync.Mutex
	skippedHits []string
}

func (trace *freshInsertQueryTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	sql := data.SQL
	trace.mu.Lock()
	defer trace.mu.Unlock()
	for _, needle := range []string{
		"catalog_metadata_automatic_values(",
		"sync_catalog_item_entities(",
		"SET music_source =",
		"FROM item_theme_resources WHERE active AND owner_item_id=",
		"item_theme_resources SET active = false",
	} {
		if strings.Contains(sql, needle) {
			trace.skippedHits = append(trace.skippedHits, needle)
		}
	}
	return ctx
}

func (trace *freshInsertQueryTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

func TestFreshInsertWriteTransactionFastPath(t *testing.T) {
	t.Run("fresh no-nfo movie skips empty queries and applies sort remove words", func(t *testing.T) {
		trace := &freshInsertQueryTrace{}
		prober := forceProbeVersionedFunc(versionedEpisodePairTestProbe)
		ctx, pool, previous, approved, admin := libraryIntegrationStore(t, prober)
		if err := previous.Close(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE managed_settings SET sort_remove_words = ARRAY['the'] WHERE id = 1`); err != nil {
			t.Fatal(err)
		}
		cfg := pool.Config()
		cfg.ConnConfig.Tracer = trace
		tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		libraryIntegrationPoolCleanup(t, tracedPool)
		store, err := New(tracedPool, prober, []string{approved}, WithDeferredLocalMetadata())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := store.Close(closeCtx); err != nil {
				t.Errorf("close traced store: %v", err)
			}
		})
		moviesRoot := filepath.Join(approved, "movies")
		moviePath := libraryIntegrationFile(t, moviesRoot, "The Matrix.mp4", "video:the-matrix")
		lib := libraryIntegrationCreate(t, ctx, store, "Fresh Fastpath", "movies", moviesRoot)
		trace.mu.Lock()
		trace.skippedHits = nil
		trace.mu.Unlock()
		job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
		if job.Error != "" || job.Added != 1 {
			t.Fatalf("fresh fastpath scan failed: %+v", job)
		}
		trace.mu.Lock()
		hits := append([]string(nil), trace.skippedHits...)
		trace.mu.Unlock()
		if len(hits) != 0 {
			t.Fatalf("fresh no-NFO insert executed redundant queries: %v", hits)
		}
		item := nfoCatalogItem(t, ctx, store, admin, lib.ID, moviePath)
		if item.Name != "The Matrix" || item.SortName != "matrix" {
			t.Fatalf("fresh fastpath sort_name mismatch: name=%q sort=%q", item.Name, item.SortName)
		}
		var autoSort string
		var explicit bool
		var effectiveNull bool
		if err := pool.QueryRow(ctx, `SELECT automatic->>'SortName', automatic_sort_name_explicit, effective IS NULL
			FROM item_metadata_state WHERE item_id = $1`, item.ID).Scan(&autoSort, &explicit, &effectiveNull); err != nil {
			t.Fatal(err)
		}
		if autoSort != "matrix" || explicit || !effectiveNull {
			t.Fatalf("unexpected item_metadata_state: autoSort=%q explicit=%t effectiveNull=%t", autoSort, explicit, effectiveNull)
		}
	})

	t.Run("fresh movie with inline nfo keeps full metadata and entity sync", func(t *testing.T) {
		prober := forceProbeVersionedFunc(versionedEpisodePairTestProbe)
		ctx, pool, store, root, admin := libraryIntegrationStore(t, prober)
		moviesRoot := filepath.Join(root, "movies")
		moviePath := libraryIntegrationFile(t, moviesRoot, "Arrival.mp4", "video:arrival")
		libraryIntegrationFile(t, moviesRoot, "Arrival.nfo", `<movie><title>Arrival</title><genre>Sci-Fi</genre></movie>`)
		lib := libraryIntegrationCreate(t, ctx, store, "Inline NFO", "movies", moviesRoot)
		job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
		if job.Error != "" || job.Added != 1 {
			t.Fatalf("inline NFO scan failed: %+v", job)
		}
		item := nfoCatalogItem(t, ctx, store, admin, lib.ID, moviePath)
		var genreCount int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM item_entities ie JOIN catalog_entities ce ON ce.id = ie.entity_id
			WHERE ie.item_id = $1 AND ce.kind = 'Genre' AND ce.name = 'Sci-Fi'`, item.ID).Scan(&genreCount); err != nil || genreCount != 1 {
			t.Fatalf("inline NFO entity sync missed genre: count=%d err=%v", genreCount, err)
		}
	})

	t.Run("fresh movie modified during probe still rolls back on final proof", func(t *testing.T) {
		var once sync.Once
		var moviePath string
		prober := scanProberFunc(func(_ context.Context, file *os.File) (media.Info, error) {
			once.Do(func() {
				_ = os.Rename(moviePath, moviePath+".replaced")
				_ = os.WriteFile(moviePath, []byte("video:changed-during-probe"), 0600)
			})
			return scanProbeFixtureInfo(file)
		})
		ctx, pool, store, root, _ := libraryIntegrationStore(t, prober)
		moviesRoot := filepath.Join(root, "movies")
		moviePath = libraryIntegrationFile(t, moviesRoot, "Race.mp4", "video:original")
		lib := libraryIntegrationCreate(t, ctx, store, "Fresh Race", "movies", moviesRoot)
		job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
		if job.Added != 0 || job.Error == "" {
			t.Fatalf("modified fresh movie was not rejected: %+v", job)
		}
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM items WHERE library_id = $1 AND type = 'Movie'`, lib.ID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("modified fresh movie committed row: count=%d err=%v", count, err)
		}
	})
}
