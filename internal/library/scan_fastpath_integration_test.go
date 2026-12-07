//go:build linux

package library

import (
	"context"
	"errors"
	"fmt"
	"image/color"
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

	assertFastIngestNFOPhases(t, ctx, pool, cleanMovieItem.ID, movieJob.ID, false, false)
	assertFastIngestNFOPhases(t, ctx, pool, ratedMovieItem.ID, movieJob.ID, true, false)
	assertFastIngestNFOPhases(t, ctx, pool, cleanShowItem.ID, tvJob.ID, false, false)
	assertFastIngestNFOPhases(t, ctx, pool, cleanSeasonItem.ID, tvJob.ID, false, false)
	assertFastIngestNFOPhases(t, ctx, pool, cleanEpItem.ID, tvJob.ID, false, false)
	assertFastIngestNFOPhases(t, ctx, pool, ratedShowItem.ID, tvJob.ID, true, false)
	assertFastIngestNFOPhases(t, ctx, pool, ratedEpItem.ID, tvJob.ID, false, false)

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
			scanAuxiliaryContext: scanAuxiliaryContext{
				extras: &extraScan{markers: map[string]bool{}, groups: map[string]*extraDirectoryScan{}},
				themes: &themeScan{markers: map[string]bool{}, directories: map[string]os.FileInfo{}, groups: map[string]*themeDirectoryScan{}},
			},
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

type musicFastIngestProber struct {
	mu          sync.Mutex
	extractions map[string]int
	picture     media.EmbeddedPicture
}

func (p *musicFastIngestProber) CacheVersion() int             { return media.CurrentProbeVersion }
func (p *musicFastIngestProber) MusicMetadataVersion() int     { return media.CurrentMusicMetadataVersion }
func (p *musicFastIngestProber) ProbeFileJoinedContract() bool { return true }

func (p *musicFastIngestProber) ProbeFile(ctx context.Context, file *os.File) (media.Info, error) {
	info, err := (mediaSourceTestProber{inner: &libraryFixtureProber{}}).ProbeFile(ctx, file)
	if err != nil {
		return info, err
	}
	base := filepath.Base(file.Name())
	info.EmbeddedMusic = &media.MusicMetadata{
		Version:      media.CurrentMusicMetadataVersion,
		Title:        strings.TrimSuffix(base, filepath.Ext(base)) + " Tag",
		Album:        "Tagged Album",
		Artist:       "Synth Artist",
		AlbumArtist:  "Synth Ensemble",
		Artists:      []string{"Synth Artist"},
		AlbumArtists: []string{"Synth Ensemble"},
		Genres:       []string{"Electronic"},
		TrackNumber:  1,
	}
	if base == "01 Covered.flac" {
		info.Streams = append(info.Streams, media.Stream{
			Index: p.picture.StreamIndex, Codec: "png", CodecType: "video",
			IsAttachedPicture: true, Width: p.picture.Width, Height: p.picture.Height,
		})
	}
	return info, nil
}

func (p *musicFastIngestProber) ExtractEmbeddedArtwork(_ context.Context, file *os.File, _ media.Info) (media.EmbeddedArtworkResult, error) {
	base := filepath.Base(file.Name())
	p.mu.Lock()
	if p.extractions == nil {
		p.extractions = make(map[string]int)
	}
	p.extractions[base]++
	p.mu.Unlock()
	if base == "01 Covered.flac" {
		return media.EmbeddedArtworkResult{Version: media.EmbeddedArtworkVersion, Pictures: []media.EmbeddedPicture{p.picture}}, nil
	}
	return media.EmbeddedArtworkResult{Version: media.EmbeddedArtworkVersion}, nil
}

func colorNRGBAForFastPath() color.NRGBA {
	return color.NRGBA{R: 180, G: 40, B: 20, A: 255}
}

func TestMusicLibraryFastIngestEliminatesRedundantArtworkAndRetainsMetadata(t *testing.T) {
	picture := embeddedArtworkTestPicture(t, 4, "Front", colorNRGBAForFastPath())
	prober := &musicFastIngestProber{picture: picture}
	ctx, pool, previous, approved, admin := libraryIntegrationStore(t, prober)
	if err := previous.Close(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := New(pool, prober, []string{approved}, WithDeferredLocalMetadata())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := store.Close(closeCtx); err != nil {
			t.Errorf("close music fast-ingest store: %v", err)
		}
	})

	musicRoot := filepath.Join(approved, "music")
	noArtTrack1 := libraryIntegrationFile(t, musicRoot, "ArtistA/NoArtAlbum/01 Track One.flac", "audio:t1")
	noArtTrack2 := libraryIntegrationFile(t, musicRoot, "ArtistA/NoArtAlbum/02 Track Two.flac", "audio:t2")
	coveredTrack := libraryIntegrationFile(t, musicRoot, "ArtistB/WithArtAlbum/01 Covered.flac", "audio:covered")
	if err := os.WriteFile(filepath.Join(filepath.Dir(coveredTrack), "cover.png"), picture.Data, 0600); err != nil {
		t.Fatal(err)
	}

	lib := libraryIntegrationCreate(t, ctx, store, "Fast Music", "music", musicRoot)
	job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if job.Error != "" || job.Added != 3 {
		t.Fatalf("music fast ingest scan failed: %+v", job)
	}

	// Tracks without attached picture streams must not invoke ExtractEmbeddedArtwork
	// (recording 'none' inline), and tracks with attached pictures defer extraction
	// to the background local artwork task during fast ingest.
	prober.mu.Lock()
	noArt1Extractions := prober.extractions["01 Track One.flac"]
	noArt2Extractions := prober.extractions["02 Track Two.flac"]
	coveredExtractions := prober.extractions["01 Covered.flac"]
	prober.mu.Unlock()
	if noArt1Extractions != 0 || noArt2Extractions != 0 || coveredExtractions != 0 {
		t.Fatalf("fast scan unexpectedly invoked synchronous ExtractEmbeddedArtwork: t1=%d t2=%d covered=%d",
			noArt1Extractions, noArt2Extractions, coveredExtractions)
	}

	track1 := nfoCatalogItem(t, ctx, store, admin, lib.ID, noArtTrack1)
	track2 := nfoCatalogItem(t, ctx, store, admin, lib.ID, noArtTrack2)
	covered := nfoCatalogItem(t, ctx, store, admin, lib.ID, coveredTrack)
	noArtAlbum := nfoCatalogItem(t, ctx, store, admin, lib.ID, filepath.Dir(noArtTrack1))
	withArtAlbum := nfoCatalogItem(t, ctx, store, admin, lib.ID, filepath.Dir(coveredTrack))

	if track1.Type != "Audio" || track1.ParentID != noArtAlbum.ID || track1.Name != "01 Track One Tag" {
		t.Fatalf("music track metadata or hierarchy lost: track=%+v album=%+v", track1, noArtAlbum)
	}
	if noArtAlbum.Type != "MusicAlbum" || noArtAlbum.Name != "Tagged Album" {
		t.Fatalf("music album metadata refresh did not run: album=%+v", noArtAlbum)
	}
	var artistCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM item_entities ie JOIN catalog_entities ce ON ce.id = ie.entity_id
		WHERE ie.item_id = $1 AND ce.kind = 'MusicArtist'`, track1.ID).Scan(&artistCount); err != nil || artistCount == 0 {
		t.Fatalf("music artist entity relations missing: count=%d err=%v", artistCount, err)
	}
	for _, id := range []string{track1.ID, track2.ID} {
		var status, failure string
		if err := pool.QueryRow(ctx, `SELECT status, failure_code FROM item_embedded_artwork WHERE item_id = $1`, id).Scan(&status, &failure); err != nil || status != "none" || failure != "" {
			t.Fatalf("inline absent embedded artwork row mismatch for %s: status=%q failure=%q err=%v", id, status, failure, err)
		}
		var queued int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM local_metadata_ingest WHERE item_id = $1`, id).Scan(&queued); err != nil || queued != 0 {
			t.Fatalf("image-less music track queued redundant local_metadata_ingest: count=%d err=%v", queued, err)
		}
	}
	var noArtAlbumQueued int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM local_metadata_ingest WHERE item_id = $1`, noArtAlbum.ID).Scan(&noArtAlbumQueued); err != nil || noArtAlbumQueued != 0 {
		t.Fatalf("image-less MusicAlbum queued redundant local_metadata_ingest: count=%d err=%v", noArtAlbumQueued, err)
	}

	// Covered track and album defer artwork to TaskLocalArtworkIngestKey.
	var coveredImportNFO, coveredImportImages bool
	if err := pool.QueryRow(ctx, `SELECT import_nfo, import_images FROM local_metadata_ingest WHERE item_id = $1`, covered.ID).Scan(&coveredImportNFO, &coveredImportImages); err != nil || coveredImportNFO || !coveredImportImages {
		t.Fatalf("covered track should defer images/embedded artwork: nfo=%t images=%t err=%v", coveredImportNFO, coveredImportImages, err)
	}
	var albumImportNFO, albumImportImages bool
	if err := pool.QueryRow(ctx, `SELECT import_nfo, import_images FROM local_metadata_ingest WHERE item_id = $1`, withArtAlbum.ID).Scan(&albumImportNFO, &albumImportImages); err != nil || albumImportNFO || !albumImportImages {
		t.Fatalf("album with cover.png should defer images only: nfo=%t images=%t err=%v", albumImportNFO, albumImportImages, err)
	}

	// Running the background local artwork task extracts embedded artwork and imports cover.png.
	artChild, artFence := metadataIngestTestWorker(t, ctx, pool, lib, TaskLocalArtworkIngestKey)
	if err := store.ImportLocalScanArtwork(ctx, artChild, lib.ID, artFence, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("background local artwork task failed: %v", err)
	}
	prober.mu.Lock()
	coveredExtractions = prober.extractions["01 Covered.flac"]
	prober.mu.Unlock()
	if coveredExtractions != 1 {
		t.Fatalf("background artwork task did not extract embedded artwork: count=%d", coveredExtractions)
	}
	var coveredStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM item_embedded_artwork WHERE item_id = $1`, covered.ID).Scan(&coveredStatus); err != nil || coveredStatus != "ready" {
		t.Fatalf("covered track embedded artwork not ready after background task: status=%q err=%v", coveredStatus, err)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM local_metadata_ingest`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("background artwork task left pending rows: %d err=%v", remaining, err)
	}
}

func TestAudioTimingAndEmbeddedArtworkAsyncIngest(t *testing.T) {
	picture := embeddedArtworkTestPicture(t, 4, "Front", colorNRGBAForFastPath())
	fullProber := &musicFastIngestProber{picture: picture}
	var basicAudioCalls atomic.Int64
	basicAudioProber := scanProberFunc(func(ctx context.Context, file *os.File) (media.Info, error) {
		basicAudioCalls.Add(1)
		info, err := fullProber.ProbeFile(ctx, file)
		if err == nil {
			info.Container = "flac"
			info.DurationTicks = 120 * media.TicksPerSecond
			info.AudioDurationExact = false
			info.AudioDurationReason = "deferred"
			info.Streams = append([]media.Stream{{
				Index: 0, CodecType: "audio", Codec: "flac", SampleRate: 44100, Channels: 2,
			}}, info.Streams[1:]...)
		}
		return info, err
	})

	ctx, pool, previous, approved, admin := libraryIntegrationStore(t, fullProber)
	if err := previous.Close(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := New(pool, fullProber, []string{approved},
		WithBasicAudioScanProbe(basicAudioProber),
		WithDeferredAudioTiming(),
		WithDeferredLocalMetadata(),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := store.Close(closeCtx); err != nil {
			t.Errorf("close async audio store: %v", err)
		}
	})

	musicRoot := filepath.Join(approved, "music")
	trackPath := libraryIntegrationFile(t, musicRoot, "Artist/Album/01 Covered.flac", "audio:async-timing-and-cover")
	lib := libraryIntegrationCreate(t, ctx, store, "Async Audio", "music", musicRoot)
	job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if job.Error != "" || job.Added != 1 {
		t.Fatalf("async audio fast scan failed: %+v", job)
	}
	if basicAudioCalls.Load() != 1 {
		t.Fatalf("basicAudioScanProbe calls = %d, want 1", basicAudioCalls.Load())
	}
	track := nfoCatalogItem(t, ctx, store, admin, lib.ID, trackPath)
	if track.Media == nil || track.Media.AudioDurationExact || track.Media.AudioDurationReason != "deferred" {
		t.Fatalf("fast scan did not defer audio timing: %+v", track.Media)
	}
	var timingQueued int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audio_timing_ingest WHERE item_id = $1 AND completed_at IS NULL`, track.ID).Scan(&timingQueued); err != nil || timingQueued != 1 {
		t.Fatalf("audio_timing_ingest row missing: count=%d err=%v", timingQueued, err)
	}

	// Complete deferred audio timing in the background task and verify both
	// items.media and local_metadata_ingest.source_key stay synchronized.
	timingChild, timingFence := metadataIngestTestWorker(t, ctx, pool, lib, TaskVideoSeekIngestKey)
	if err := store.buildIngestedAudioTiming(ctx, timingChild, lib.ID, timingFence, func(ProviderProgress) error { return nil },
		func(_ context.Context, _ *os.File, info media.Info) (media.Info, error) {
			info.AudioDurationExact = true
			info.AudioDurationReason = ""
			info.Streams[0].AudioTiming = &media.AudioTiming{
				Exact: true, StartTicks: 0, EndTicks: info.DurationTicks, SampleCount: 44100 * 120, PacketCount: 100,
			}
			return info, nil
		}); err != nil {
		t.Fatalf("background audio timing ingest failed: %v", err)
	}
	enriched := nfoCatalogItem(t, ctx, store, admin, lib.ID, trackPath)
	if enriched.Media == nil || !enriched.Media.AudioDurationExact || enriched.Media.AudioDurationReason != "" ||
		len(enriched.Media.Streams) == 0 || enriched.Media.Streams[0].AudioTiming == nil || !enriched.Media.Streams[0].AudioTiming.Exact {
		t.Fatalf("audio timing was not persisted to items.media: %+v", enriched.Media)
	}

	// Embedded artwork task must STILL succeed after audio timing updated items.media.
	artChild, artFence := metadataIngestTestWorker(t, ctx, pool, lib, TaskLocalArtworkIngestKey)
	if err := store.ImportLocalScanArtwork(ctx, artChild, lib.ID, artFence, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("embedded artwork task failed after audio timing enrichment: %v", err)
	}
	var artStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM item_embedded_artwork WHERE item_id = $1`, track.ID).Scan(&artStatus); err != nil || artStatus != "ready" {
		t.Fatalf("embedded artwork not ready after both background tasks: status=%q err=%v", artStatus, err)
	}
}

func TestMixedLibraryFastIngestUsesBasicVideoProbeAndPreservesAudio(t *testing.T) {
	var basicCalls, fullCalls atomic.Int64
	basicProber := scanProberFunc(func(ctx context.Context, file *os.File) (media.Info, error) {
		basicCalls.Add(1)
		info, err := (mediaSourceTestProber{inner: &libraryFixtureProber{}}).ProbeFile(ctx, file)
		if err == nil {
			info.Container = "mp4"
			info.FormatStartKnown = true
			info.DurationTicks = 60 * media.TicksPerSecond
			info.Streams = []media.Stream{{
				Index: 0, CodecType: "video", Codec: "h264", Profile: "High",
				Width: 1920, Height: 1080, PixelFormat: "yuv420p", BitDepth: 8,
				TimeBase: "1/90000", IsAVCKnown: true, IsAVC: true, IsDefault: true,
			}}
		}
		return info, err
	})
	fullProber := &musicFastIngestProber{picture: embeddedArtworkTestPicture(t, 4, "Front", colorNRGBAForFastPath())}
	wrappedFull := &countingMusicProber{inner: fullProber, calls: &fullCalls}

	ctx, pool, previous, approved, admin := libraryIntegrationStore(t, wrappedFull)
	if err := previous.Close(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := New(pool, wrappedFull, []string{approved},
		WithBasicVideoScanProbe(basicProber),
		WithDeferredLocalMetadata(),
		WithDeferredVideoSeek(),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := store.Close(closeCtx); err != nil {
			t.Errorf("close mixed fast-ingest store: %v", err)
		}
	})

	mixedRoot := filepath.Join(approved, "mixed")
	moviePath := libraryIntegrationFile(t, mixedRoot, "Films/Dune.mp4", "video:dune")
	epPath := libraryIntegrationFile(t, mixedRoot, "TV/Show/Season 01/Show.S01E01.mp4", "video:s01e01")
	audioPath := libraryIntegrationFile(t, mixedRoot, "Music/Album/01 Song.flac", "audio:song")

	lib := libraryIntegrationCreate(t, ctx, store, "Fast Mixed", "mixed", mixedRoot)
	job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if job.Error != "" || job.Added != 3 {
		t.Fatalf("mixed fast ingest scan failed: %+v", job)
	}
	if basicCalls.Load() != 2 || fullCalls.Load() != 1 {
		t.Fatalf("mixed fast ingest probe routing mismatch: basic=%d full=%d, want basic=2 full=1", basicCalls.Load(), fullCalls.Load())
	}

	movie := nfoCatalogItem(t, ctx, store, admin, lib.ID, moviePath)
	ep := nfoCatalogItem(t, ctx, store, admin, lib.ID, epPath)
	audio := nfoCatalogItem(t, ctx, store, admin, lib.ID, audioPath)
	album := nfoCatalogItem(t, ctx, store, admin, lib.ID, filepath.Dir(audioPath))
	if movie.Type != "Movie" || ep.Type != "Episode" || audio.Type != "Audio" || album.Type != "MusicAlbum" || audio.ParentID != album.ID {
		t.Fatalf("mixed library types/hierarchy mismatch: movie=%+v ep=%+v audio=%+v album=%+v", movie, ep, audio, album)
	}

	// Both mixed videos must enqueue deferred seek indexing and prove NFO absence inline.
	for _, vid := range []string{movie.ID, ep.ID} {
		var seekQueued int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM video_seek_ingest WHERE item_id = $1`, vid).Scan(&seekQueued); err != nil || seekQueued != 1 {
			t.Fatalf("mixed video %s did not enqueue video_seek_ingest: count=%d err=%v", vid, seekQueued, err)
		}
		var nfoPending int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM local_metadata_ingest WHERE item_id = $1 AND import_nfo`, vid).Scan(&nfoPending); err != nil || nfoPending != 0 {
			t.Fatalf("NFO-less mixed video %s left import_nfo pending: count=%d err=%v", vid, nfoPending, err)
		}
	}
}

type countingMusicProber struct {
	inner *musicFastIngestProber
	calls *atomic.Int64
}

func (p *countingMusicProber) CacheVersion() int             { return p.inner.CacheVersion() }
func (p *countingMusicProber) MusicMetadataVersion() int     { return p.inner.MusicMetadataVersion() }
func (p *countingMusicProber) ProbeFileJoinedContract() bool { return true }
func (p *countingMusicProber) ProbeFile(ctx context.Context, file *os.File) (media.Info, error) {
	p.calls.Add(1)
	return p.inner.ProbeFile(ctx, file)
}
func (p *countingMusicProber) ExtractEmbeddedArtwork(ctx context.Context, file *os.File, info media.Info) (media.EmbeddedArtworkResult, error) {
	return p.inner.ExtractEmbeddedArtwork(ctx, file, info)
}

type coldScanRedundancyTrace struct {
	mu          sync.Mutex
	skippedHits []string
}

func (trace *coldScanRedundancyTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	sql := data.SQL
	trace.mu.Lock()
	defer trace.mu.Unlock()
	for _, needle := range []string{
		"AND file_identity = $2 AND file_identity <> ''",
		"SELECT local_metadata,local_metadata_hash,local_metadata_path",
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

func (trace *coldScanRedundancyTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

func TestColdFolderFastPathAndEmptyLibraryRenameShortCircuit(t *testing.T) {
	trace := &coldScanRedundancyTrace{}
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
	movie1 := libraryIntegrationFile(t, moviesRoot, "The Arrival/The Arrival.mp4", "video:arrival")
	movie2 := libraryIntegrationFile(t, moviesRoot, "The Matrix/The Matrix.mp4", "video:matrix")
	lib := libraryIntegrationCreate(t, ctx, store, "Cold Folder Fastpath", "movies", moviesRoot)

	trace.mu.Lock()
	trace.skippedHits = nil
	trace.mu.Unlock()

	job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if job.Error != "" || job.Added != 2 {
		t.Fatalf("cold folder fastpath scan failed: %+v", job)
	}
	trace.mu.Lock()
	hits := append([]string(nil), trace.skippedHits...)
	trace.mu.Unlock()
	if len(hits) != 0 {
		t.Fatalf("cold scan of empty library executed redundant folder/rename queries: %v", hits)
	}
	folder1 := nfoCatalogItem(t, ctx, store, admin, lib.ID, filepath.Dir(movie1))
	item1 := nfoCatalogItem(t, ctx, store, admin, lib.ID, movie1)
	item2 := nfoCatalogItem(t, ctx, store, admin, lib.ID, movie2)
	if folder1.SortName != "arrival" || item1.SortName != "arrival" || item2.SortName != "matrix" {
		t.Fatalf("sort_remove_words not applied on fresh folder/movie fastpath: folder=%q m1=%q m2=%q",
			folder1.SortName, item1.SortName, item2.SortName)
	}
}

type scanBatchCommitTrace struct {
	scanJobUpdates atomic.Int64
	albumRefreshes atomic.Int64
}

func (trace *scanBatchCommitTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "UPDATE scan_jobs SET scanned = $2, added = $3, updated = $4") {
		trace.scanJobUpdates.Add(1)
	}
	if strings.Contains(data.SQL, "WHERE i.id = $1 AND i.library_id = $2 AND i.type = 'MusicAlbum' AND i.is_folder") {
		trace.albumRefreshes.Add(1)
	}
	return ctx
}

func (trace *scanBatchCommitTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

func TestMicroBatchFreshMediaCommitAndFailureIsolation(t *testing.T) {
	t.Run("simultaneously ready fresh movies commit in a single batch transaction", func(t *testing.T) {
		trace := &scanBatchCommitTrace{}
		var entered atomic.Int64
		allEntered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		prober := scanProberFunc(func(ctx context.Context, file *os.File) (media.Info, error) {
			if entered.Add(1) == 4 {
				close(allEntered)
			}
			select {
			case <-release:
			case <-ctx.Done():
				return media.Info{}, ctx.Err()
			}
			return scanProbeFixtureInfo(file)
		})
		ctx, pool, previous, approved, admin := libraryIntegrationStore(t, prober)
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
			releaseOnce.Do(func() { close(release) })
			closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := store.Close(closeCtx); err != nil {
				t.Errorf("close batch store: %v", err)
			}
		})

		moviesRoot := filepath.Join(approved, "movies")
		var paths []string
		for i := 1; i <= 4; i++ {
			paths = append(paths, libraryIntegrationFile(t, moviesRoot, fmt.Sprintf("Batch%d.mp4", i), fmt.Sprintf("video:batch-%d", i)))
		}
		lib := libraryIntegrationCreate(t, ctx, store, "MicroBatch", "movies", moviesRoot)
		job, err := store.StartScan(ctx, lib.ID)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-allEntered:
		case <-time.After(10 * time.Second):
			t.Fatal("all 4 probes did not enter concurrently")
		}
		trace.scanJobUpdates.Store(0)
		releaseOnce.Do(func() { close(release) })
		// Give all 4 probe goroutines a brief moment to complete before wait finishes.
		finished := libraryIntegrationWaitJob(t, ctx, store, job.ID, "Completed")
		if finished.Error != "" || finished.Added != 4 {
			t.Fatalf("micro-batch scan failed: %+v", finished)
		}
		for _, p := range paths {
			_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, p)
		}
		if updates := trace.scanJobUpdates.Load(); updates >= 4 {
			t.Fatalf("expected batched publication to issue fewer than 4 scan_jobs updates for 4 simultaneous probes, got %d", updates)
		}
	})

	t.Run("one modified file in batch isolates cleanly while healthy siblings commit", func(t *testing.T) {
		var entered atomic.Int64
		allEntered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		prober := scanProberFunc(func(ctx context.Context, file *os.File) (media.Info, error) {
			if entered.Add(1) == 4 {
				close(allEntered)
			}
			select {
			case <-release:
			case <-ctx.Done():
				return media.Info{}, ctx.Err()
			}
			return scanProbeFixtureInfo(file)
		})
		ctx, pool, store, root, admin := libraryIntegrationStore(t, prober)
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

		moviesRoot := filepath.Join(root, "movies")
		good1 := libraryIntegrationFile(t, moviesRoot, "Good1.mp4", "video:g1")
		good2 := libraryIntegrationFile(t, moviesRoot, "Good2.mp4", "video:g2")
		good3 := libraryIntegrationFile(t, moviesRoot, "Good3.mp4", "video:g3")
		bad := libraryIntegrationFile(t, moviesRoot, "Bad.mp4", "video:bad-original")
		lib := libraryIntegrationCreate(t, ctx, store, "Batch Isolation", "movies", moviesRoot)

		job, err := store.StartScan(ctx, lib.ID)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-allEntered:
		case <-time.After(10 * time.Second):
			t.Fatal("all 4 probes did not enter concurrently")
		}
		// Replace Bad.mp4 while all 4 probes are in flight.
		if err := os.Rename(bad, bad+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bad, []byte("video:bad-replaced"), 0600); err != nil {
			t.Fatal(err)
		}
		releaseOnce.Do(func() { close(release) })
		finished := libraryIntegrationWaitJob(t, ctx, store, job.ID, "Completed")
		if finished.Added != 3 || finished.Error == "" {
			t.Fatalf("expected 3 healthy siblings committed and 1 warning, got %+v", finished)
		}
		for _, p := range []string{good1, good2, good3} {
			_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, p)
		}
		var badCount int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM items WHERE library_id = $1 AND path = $2`, lib.ID, bad).Scan(&badCount); err != nil || badCount != 0 {
			t.Fatalf("modified batch member committed row: count=%d err=%v", badCount, err)
		}
	})
}

func TestBatchedMusicAlbumRefreshCommitsMultipleAlbums(t *testing.T) {
	prober := &musicFastIngestProber{picture: embeddedArtworkTestPicture(t, 4, "Front", colorNRGBAForFastPath())}
	ctx, pool, previous, approved, admin := libraryIntegrationStore(t, prober)
	if err := previous.Close(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := New(pool, prober, []string{approved}, WithDeferredLocalMetadata())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := store.Close(closeCtx); err != nil {
			t.Errorf("close album batch store: %v", err)
		}
	})

	musicRoot := filepath.Join(approved, "music")
	const albumCount = 20
	for i := 1; i <= albumCount; i++ {
		libraryIntegrationFile(t, musicRoot, fmt.Sprintf("Artist%02d/Album%02d/01 Track.flac", i, i), fmt.Sprintf("audio:a-%d", i))
	}
	lib := libraryIntegrationCreate(t, ctx, store, "Batched Albums", "music", musicRoot)
	job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if job.Error != "" || job.Added != albumCount {
		t.Fatalf("batched album music scan failed: %+v", job)
	}
	var refreshedCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM items WHERE library_id = $1 AND type = 'MusicAlbum' AND name = 'Tagged Album'`, lib.ID).Scan(&refreshedCount); err != nil || refreshedCount != albumCount {
		t.Fatalf("batched album refresh updated %d/%d albums (err=%v)", refreshedCount, albumCount, err)
	}
	// Verify all albums remain visible and readable via QueryItems.
	res, err := store.QueryItems(ctx, Query{UserID: admin, ParentID: lib.ID, Recursive: true, IncludeItemTypes: []string{"MusicAlbum"}, Limit: 100})
	if err != nil || len(res.Items) != albumCount {
		t.Fatalf("expected %d MusicAlbum items, got %d (err=%v)", albumCount, len(res.Items), err)
	}
}

type warmScanPrefetchTrace struct {
	mu                sync.Mutex
	folderInserts     int
	singleFileLookup  int
	metadataSync      int
	perParentPrefetch int
	rootPrefetch      int
	totalQueries      int
}

func (trace *warmScanPrefetchTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	sql := data.SQL
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.totalQueries++
	if strings.HasPrefix(sql, "INSERT INTO items") {
		trace.folderInserts++
	}
	if strings.Contains(sql, "WHERE root_id = $1 AND relative_path = $2") && strings.Contains(sql, "local_metadata_hash") {
		trace.singleFileLookup++
	}
	if strings.Contains(sql, "catalog_metadata_automatic_values(") {
		trace.metadataSync++
	}
	if sql == warmPrefetchFoldersSQL || sql == warmPrefetchFilesSQL {
		trace.perParentPrefetch++
	}
	if sql == warmPrefetchRootFoldersSQL || sql == warmPrefetchRootFilesSQL || sql == warmPrefetchImagesSQL || sql == warmPrefetchSubtitlesSQL {
		trace.rootPrefetch++
	}
	return ctx
}

func (trace *warmScanPrefetchTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

func TestWarmScanPrefetchSkipsUnchangedFolderTxAndStoredFileJSON(t *testing.T) {
	trace := &warmScanPrefetchTrace{}
	prober := forceProbeVersionedFunc(versionedEpisodePairTestProbe)
	ctx, pool, previous, approved, admin := libraryIntegrationStore(t, prober)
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
			t.Errorf("close warm prefetch store: %v", err)
		}
	})

	moviesRoot := filepath.Join(approved, "movies")
	var moviePaths []string
	for i := 1; i <= 10; i++ {
		moviePaths = append(moviePaths, libraryIntegrationFile(t, moviesRoot, fmt.Sprintf("Film%02d/Film%02d.mp4", i, i), fmt.Sprintf("video:warm-%d", i)))
	}
	lib := libraryIntegrationCreate(t, ctx, store, "Warm Prefetch", "movies", moviesRoot)
	// Cold scan first.
	first := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if first.Error != "" || first.Added != 10 {
		t.Fatalf("initial cold scan failed: %+v", first)
	}

	// Warm rescan with zero changes must skip folder INSERT/metadata sync, per-file stored lookup,
	// and per-directory prefetch queries (using root-level batch prefetch instead).
	trace.mu.Lock()
	trace.folderInserts, trace.singleFileLookup, trace.metadataSync = 0, 0, 0
	trace.perParentPrefetch, trace.rootPrefetch, trace.totalQueries = 0, 0, 0
	trace.mu.Unlock()

	warm := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if warm.Error != "" || warm.Scanned != 10 || warm.Added != 0 || warm.Updated != 0 {
		t.Fatalf("warm rescan failed: %+v", warm)
	}
	trace.mu.Lock()
	inserts, lookups, metaSyncs := trace.folderInserts, trace.singleFileLookup, trace.metadataSync
	perParent, rootPref := trace.perParentPrefetch, trace.rootPrefetch
	trace.mu.Unlock()
	if inserts != 0 || lookups != 0 || metaSyncs != 0 || perParent != 0 || rootPref != 2 {
		t.Fatalf("warm prefetch did not eliminate unchanged folder/file/per-dir overhead: inserts=%d lookups=%d metaSyncs=%d perParent=%d rootPref=%d",
			inserts, lookups, metaSyncs, perParent, rootPref)
	}

	// Modify 1 movie on disk and verify fallback updates ONLY that movie cleanly.
	time.Sleep(5 * time.Millisecond)
	if err := os.WriteFile(moviePaths[0], []byte("video:warm-1-modified-longer"), 0600); err != nil {
		t.Fatal(err)
	}
	edited := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if edited.Error != "" || edited.Scanned != 10 || edited.Added != 0 || edited.Updated != 1 {
		t.Fatalf("warm rescan after single file edit = %+v, want Updated=1", edited)
	}
	for _, p := range moviePaths {
		_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, p)
	}
}

func TestTVSeasonLookaheadReusesDirectoryListing(t *testing.T) {
	prober := forceProbeVersionedFunc(versionedEpisodePairTestProbe)
	ctx, _, store, root, admin := libraryIntegrationStore(t, prober)
	tvRoot := filepath.Join(root, "tv")
	for _, season := range []string{"Season 01", "Season 02"} {
		for ep := 1; ep <= 5; ep++ {
			libraryIntegrationFile(t, tvRoot, fmt.Sprintf("ShowNoNFO/%s/ShowNoNFO.S%sE%02d.mp4", season, season[len(season)-2:], ep),
				fmt.Sprintf("video:%s-%d", season, ep))
		}
	}
	lib := libraryIntegrationCreate(t, ctx, store, "TV Lookahead", "tvshows", tvRoot)
	job := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if job.Error != "" || job.Added != 10 {
		t.Fatalf("TV lookahead scan failed: %+v", job)
	}
	series := nfoCatalogItem(t, ctx, store, admin, lib.ID, filepath.Join(tvRoot, "ShowNoNFO"))
	s1 := nfoCatalogItem(t, ctx, store, admin, lib.ID, filepath.Join(tvRoot, "ShowNoNFO", "Season 01"))
	s2 := nfoCatalogItem(t, ctx, store, admin, lib.ID, filepath.Join(tvRoot, "ShowNoNFO", "Season 02"))
	if series.Type != "Series" || s1.Type != "Season" || s1.ParentID != series.ID || s2.Type != "Season" || s2.ParentID != series.ID {
		t.Fatalf("TV hierarchy corrupted by lookahead reuse: series=%+v s1=%+v s2=%+v", series, s1, s2)
	}
	// Repeat warm scan to verify lookahead + warm prefetch compose cleanly.
	warm := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if warm.Error != "" || warm.Scanned != 10 || warm.Added != 0 || warm.Updated != 0 {
		t.Fatalf("TV lookahead warm rescan failed: %+v", warm)
	}
}

type taggedMusicWarmProber struct {
	picture  media.EmbeddedPicture
	deferred bool
}

func (p *taggedMusicWarmProber) CacheVersion() int             { return media.CurrentProbeVersion }
func (p *taggedMusicWarmProber) MusicMetadataVersion() int     { return media.CurrentMusicMetadataVersion }
func (p *taggedMusicWarmProber) ProbeFileJoinedContract() bool { return true }

func (p *taggedMusicWarmProber) ProbeFile(_ context.Context, file *os.File) (media.Info, error) {
	stat, err := file.Stat()
	if err != nil {
		return media.Info{}, err
	}
	info := media.Info{
		ProbeVersion:        media.CurrentProbeVersion,
		FileChangeTimeNs:    media.FileChangeTime(stat),
		Container:           "flac",
		DurationTicks:       180 * media.TicksPerSecond,
		AudioDurationExact:  !p.deferred,
		AudioDurationReason: "",
		Size:                stat.Size(),
		Streams: []media.Stream{
			{Index: 0, Codec: "flac", CodecType: "audio", Channels: 2, SampleRate: 44100},
			{Index: p.picture.StreamIndex, Codec: "png", CodecType: "video", IsAttachedPicture: true, Width: p.picture.Width, Height: p.picture.Height},
		},
		EmbeddedMusic: &media.MusicMetadata{
			Version:      media.CurrentMusicMetadataVersion,
			Title:        "Embedded Tag Title",
			Album:        "Tagged Warm Album",
			Artist:       "Tagged Artist",
			AlbumArtist:  "Tagged Artist",
			Artists:      []string{"Tagged Artist"},
			AlbumArtists: []string{"Tagged Artist"},
			TrackNumber:  1,
			DiscNumber:   2,
		},
	}
	if p.deferred {
		info.AudioDurationReason = "deferred"
	}
	return info, nil
}

func (p *taggedMusicWarmProber) ExtractEmbeddedArtwork(_ context.Context, _ *os.File, _ media.Info) (media.EmbeddedArtworkResult, error) {
	return media.EmbeddedArtworkResult{Version: media.EmbeddedArtworkVersion, Pictures: []media.EmbeddedPicture{p.picture}}, nil
}

func TestMusicWarmScanTaggedTracksZeroFalseUpdates(t *testing.T) {
	pic := embeddedArtworkTestPicture(t, 1, "Front", colorNRGBAForFastPath())
	fullProber := &taggedMusicWarmProber{picture: pic, deferred: false}
	basicProber := &taggedMusicWarmProber{picture: pic, deferred: true}

	trace := &warmScanPrefetchTrace{}
	ctx, pool, previous, approved, admin := libraryIntegrationStore(t, fullProber)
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
	store, err := New(tracedPool, fullProber, []string{approved},
		WithDeferredLocalMetadata(),
		WithDeferredAudioTiming(),
		WithBasicAudioScanProbe(basicProber),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := store.Close(closeCtx); err != nil {
			t.Errorf("close tagged music warm store: %v", err)
		}
	})

	musicRoot := filepath.Join(approved, "music")
	var tracks []string
	// Filename track numbers (02..06) and titles intentionally differ from embedded
	// TrackNumber=1, DiscNumber=2, and Title="Embedded Tag Title".
	for i := 2; i <= 6; i++ {
		tracks = append(tracks, libraryIntegrationFile(t, musicRoot,
			fmt.Sprintf("Tagged Artist/Tagged Album/%02d Filename Track %d.flac", i, i),
			fmt.Sprintf("audio:tagged-%d", i)))
	}
	lib := libraryIntegrationCreate(t, ctx, store, "Tagged Music Warm", "music", musicRoot)
	cold := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if cold.Error != "" || cold.Added != len(tracks) {
		t.Fatalf("initial tagged music cold scan failed: %+v", cold)
	}
	for _, p := range tracks {
		item := nfoCatalogItem(t, ctx, store, admin, lib.ID, p)
		if item.Name != "Embedded Tag Title" || item.IndexNumber != 1 || item.ParentIndexNumber != 2 {
			t.Fatalf("tagged audio track metadata mismatch after cold scan: %+v", item)
		}
	}

	// Warm rescan while audio timing & embedded artwork are still deferred must report
	// zero false updates and zero per-file stored lookups.
	trace.mu.Lock()
	trace.folderInserts, trace.singleFileLookup, trace.metadataSync = 0, 0, 0
	trace.mu.Unlock()
	warmDeferred := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if warmDeferred.Error != "" || warmDeferred.Scanned != len(tracks) || warmDeferred.Added != 0 || warmDeferred.Updated != 0 {
		t.Fatalf("warm rescan with deferred timing/artwork reported false updates: %+v", warmDeferred)
	}
	trace.mu.Lock()
	lookups := trace.singleFileLookup
	trace.mu.Unlock()
	if lookups != 0 {
		t.Fatalf("warm rescan with tagged audio fell back to %d single-file lookups", lookups)
	}

	// Drain background audio timing and local artwork tasks, then re-verify steady-state warm scan.
	timingChild, timingFence := metadataIngestTestWorker(t, ctx, pool, lib, TaskVideoSeekIngestKey)
	if err := store.buildIngestedAudioTiming(ctx, timingChild, lib.ID, timingFence, func(ProviderProgress) error { return nil },
		func(_ context.Context, _ *os.File, info media.Info) (media.Info, error) {
			info.AudioDurationExact = true
			info.AudioDurationReason = ""
			info.Streams[0].AudioTiming = &media.AudioTiming{
				Exact: true, StartTicks: 0, EndTicks: info.DurationTicks, SampleCount: 44100 * 180, PacketCount: 100,
			}
			return info, nil
		}); err != nil {
		t.Fatalf("buildIngestedAudioTiming: %v", err)
	}
	artChild, artFence := metadataIngestTestWorker(t, ctx, pool, lib, TaskLocalArtworkIngestKey)
	if err := store.ImportLocalScanArtwork(ctx, artChild, lib.ID, artFence, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("ImportLocalScanArtwork: %v", err)
	}

	// Simulate an admin override of IndexNumber on track 0; warm scan must preserve it with Updated=0.
	firstItem := nfoCatalogItem(t, ctx, store, admin, lib.ID, tracks[0])
	if _, err := pool.Exec(ctx, `UPDATE items SET index_number = 99 WHERE id = $1`, firstItem.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE item_metadata_state SET overrides = '{"IndexNumber": 99}'::jsonb WHERE item_id = $1`, firstItem.ID); err != nil {
		t.Fatal(err)
	}

	trace.mu.Lock()
	trace.folderInserts, trace.singleFileLookup, trace.metadataSync = 0, 0, 0
	trace.mu.Unlock()
	warmSteady := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if warmSteady.Error != "" || warmSteady.Scanned != len(tracks) || warmSteady.Added != 0 || warmSteady.Updated != 0 {
		t.Fatalf("steady-state warm rescan of tagged music failed: %+v", warmSteady)
	}
	trace.mu.Lock()
	lookups = trace.singleFileLookup
	trace.mu.Unlock()
	if lookups != 0 {
		t.Fatalf("steady-state tagged music warm scan fell back to %d single-file lookups", lookups)
	}
	afterOverride := nfoCatalogItem(t, ctx, store, admin, lib.ID, tracks[0])
	if afterOverride.IndexNumber != 99 {
		t.Fatalf("admin IndexNumber override lost on warm scan: got %d, want 99", afterOverride.IndexNumber)
	}

	// Modify one track on disk and verify fallback updates only that track.
	time.Sleep(5 * time.Millisecond)
	if err := os.WriteFile(tracks[1], []byte("audio:tagged-modified-longer"), 0600); err != nil {
		t.Fatal(err)
	}
	edited := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if edited.Error != "" || edited.Scanned != len(tracks) || edited.Added != 0 || edited.Updated != 1 {
		t.Fatalf("warm rescan after single track edit = %+v, want Updated=1", edited)
	}
}

func TestWarmScanRootPrefetchWithSidecarsAndMutations(t *testing.T) {
	trace := &warmScanPrefetchTrace{}
	prober := forceProbeVersionedFunc(versionedEpisodePairTestProbe)
	ctx, pool, previous, approved, admin := libraryIntegrationStore(t, prober)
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
	store, err := New(tracedPool, prober, []string{approved}, WithDeferredLocalMetadata(), WithDeferredVideoSeek())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := store.Close(closeCtx); err != nil {
			t.Errorf("close warm root prefetch store: %v", err)
		}
	})

	posterBytes := embeddedArtworkTestPicture(t, 0, "Front", colorNRGBAForFastPath()).Data
	moviesRoot := filepath.Join(approved, "movies-sidecars")
	const movieCount = 20
	moviePaths := make([]string, 0, movieCount)
	nfoPaths := make([]string, 0, movieCount)
	srtPaths := make([]string, 0, movieCount)
	for i := 1; i <= movieCount; i++ {
		dir := fmt.Sprintf("SidecarFilm%02d", i)
		moviePaths = append(moviePaths, libraryIntegrationFile(t, moviesRoot, fmt.Sprintf("%s/%s.mp4", dir, dir), fmt.Sprintf("video:sidecar-%d", i)))
		nfoPaths = append(nfoPaths, libraryIntegrationFile(t, moviesRoot, fmt.Sprintf("%s/%s.nfo", dir, dir),
			fmt.Sprintf("<movie><title>Sidecar Film %02d</title><plot>Plot %02d</plot></movie>", i, i)))
		srtPaths = append(srtPaths, libraryIntegrationFile(t, moviesRoot, fmt.Sprintf("%s/%s.en.srt", dir, dir),
			fmt.Sprintf("1\n00:00:01,000 --> 00:00:02,000\nLine %02d\n", i)))
		posterPath := filepath.Join(moviesRoot, dir, "poster.png")
		if err := os.WriteFile(posterPath, posterBytes, 0600); err != nil {
			t.Fatal(err)
		}
	}

	lib := libraryIntegrationCreate(t, ctx, store, "Warm Root Prefetch Sidecars", "movies", moviesRoot)
	cold := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if cold.Error != "" || cold.Added != movieCount {
		t.Fatalf("cold scan failed: %+v", cold)
	}
	// Drain deferred local NFO and artwork ingestion to reach steady state.
	metaChild, metaFence := metadataIngestTestWorker(t, ctx, pool, lib, TaskLocalMetadataIngestKey)
	if err := store.ImportLocalScanMetadata(ctx, metaChild, lib.ID, metaFence, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("ImportLocalScanMetadata: %v", err)
	}
	artChild, artFence := metadataIngestTestWorker(t, ctx, pool, lib, TaskLocalArtworkIngestKey)
	if err := store.ImportLocalScanArtwork(ctx, artChild, lib.ID, artFence, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("ImportLocalScanArtwork: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_runs SET state='completed', finished_at=clock_timestamp() WHERE state='running'`); err != nil {
		t.Fatal(err)
	}

	// Steady-state warm rescan must prefetch the whole root in <= 4 queries (folders, files, images, subtitles),
	// with zero per-directory prefetch queries and zero folder/file/metadata fallbacks.
	trace.mu.Lock()
	trace.folderInserts, trace.singleFileLookup, trace.metadataSync = 0, 0, 0
	trace.perParentPrefetch, trace.rootPrefetch, trace.totalQueries = 0, 0, 0
	trace.mu.Unlock()

	warm := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if warm.Error != "" || warm.Scanned != movieCount || warm.Added != 0 || warm.Updated != 0 {
		t.Fatalf("steady-state warm rescan failed: %+v", warm)
	}
	trace.mu.Lock()
	inserts, lookups, metaSyncs := trace.folderInserts, trace.singleFileLookup, trace.metadataSync
	perParent, rootPref, totalQ := trace.perParentPrefetch, trace.rootPrefetch, trace.totalQueries
	trace.mu.Unlock()
	t.Logf("steady-state warm rescan (%d movies w/ NFO+poster+SRT): totalQueries=%d rootPrefetch=%d perParent=%d inserts=%d lookups=%d metaSync=%d",
		movieCount, totalQ, rootPref, perParent, inserts, lookups, metaSyncs)
	if inserts != 0 || lookups != 0 || metaSyncs != 0 || perParent != 0 || rootPref != 4 {
		t.Fatalf("warm root prefetch unexpected SQL counts: inserts=%d lookups=%d metaSyncs=%d perParent=%d rootPref=%d totalQ=%d",
			inserts, lookups, metaSyncs, perParent, rootPref, totalQ)
	}

	// Mutate: add 1 new movie folder, edit 1 NFO, and edit 1 subtitle.
	time.Sleep(5 * time.Millisecond)
	newMovie := libraryIntegrationFile(t, moviesRoot, "SidecarFilm21/SidecarFilm21.mp4", "video:sidecar-21")
	if err := os.WriteFile(nfoPaths[0], []byte("<movie><title>Sidecar Film 01 Edited</title><plot>Updated Plot</plot></movie>"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srtPaths[1], []byte("1\n00:00:01,000 --> 00:00:03,000\nEdited Subtitle Line 02\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mutated := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if mutated.Error != "" || mutated.Scanned != movieCount+1 || mutated.Added != 1 {
		t.Fatalf("warm rescan after mutations failed: %+v", mutated)
	}
	// Drain queued NFO update from movie 0.
	metaChild2, metaFence2 := metadataIngestTestWorker(t, ctx, pool, lib, TaskLocalMetadataIngestKey)
	if err := store.ImportLocalScanMetadata(ctx, metaChild2, lib.ID, metaFence2, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("ImportLocalScanMetadata after mutation: %v", err)
	}
	if got := nfoCatalogItem(t, ctx, store, admin, lib.ID, moviePaths[0]); got.Name != "Sidecar Film 01 Edited" {
		t.Fatalf("edited NFO title = %q, want %q", got.Name, "Sidecar Film 01 Edited")
	}
	_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, newMovie)
	subItem := nfoCatalogItem(t, ctx, store, admin, lib.ID, moviePaths[1])
	var subSize int64
	if err := pool.QueryRow(ctx, `SELECT file_size FROM item_subtitles WHERE item_id = $1 AND active`, subItem.ID).Scan(&subSize); err != nil {
		t.Fatalf("read updated subtitle size: %v", err)
	}
	if subSize != int64(len("1\n00:00:01,000 --> 00:00:03,000\nEdited Subtitle Line 02\n")) {
		t.Fatalf("edited subtitle file_size = %d, want updated size", subSize)
	}
}
