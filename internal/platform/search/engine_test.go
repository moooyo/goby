package search

import (
	"compress/gzip"
	"context"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func makeTestDoc(itemID int64, title string) Document {
	return Document{
		ItemID:    itemID,
		LibraryID: 1,
		Kind:      "movie",
		Title:     title,
	}
}

func openSearchQuery(q string) SearchQuery {
	return SearchQuery{
		Q:      q,
		Access: AccessFilter{AllLibraries: true},
		Limit:  20,
	}
}

func startTestClient(t *testing.T) *Client {
	t.Helper()
	c := NewClient(Config{})
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func TestTokenizerEdgePrefixesCJKAndFolding(t *testing.T) {
	matrix := extractEdgePrefixesFolded(foldText("The Matrix"))
	for _, want := range []string{"the mat", "matr", "matrix"} {
		if !slices.Contains(matrix, want) {
			t.Fatalf("extractEdgePrefixes('The Matrix') missing %q: %v", want, matrix)
		}
	}

	knight := extractEdgePrefixesFolded(foldText("The Dark Knight"))
	for _, want := range []string{"knigh", "dark"} {
		if !slices.Contains(knight, want) {
			t.Fatalf("extractEdgePrefixes('The Dark Knight') missing %q: %v", want, knight)
		}
	}

	if isCJKScript('é') || isCJKScript('ü') {
		t.Fatal("accented Latin must not be classified as CJK script")
	}
	for _, r := range []rune{'巨', 'の', '한'} {
		if !isCJKScript(r) {
			t.Fatalf("expected %q to be classified as CJK script", r)
		}
	}
	if bg := extractCJKBigramsFolded(foldText("Café Amélie")); len(bg) != 0 {
		t.Fatalf("expected no CJK bigrams for accented Latin, got %v", bg)
	}
	if bg := extractCJKBigramsFolded(foldText("进击的巨人")); !slices.Contains(bg, "巨人") {
		t.Fatalf("expected CJK bigram '巨人', got %v", bg)
	}
	if got := foldText("  The Dark Knight: 2008! \t\n"); got != "the dark knight 2008" {
		t.Fatalf("foldText ASCII = %q, want %q", got, "the dark knight 2008")
	}
	if got := foldText("ＡＮＩＭＥ ２０２６"); got != "anime 2026" {
		t.Fatalf("foldText fullwidth = %q, want %q", got, "anime 2026")
	}
	if got := foldText("Café Amélie"); got != "cafe amelie" {
		t.Fatalf("foldText accented = %q, want %q", got, "cafe amelie")
	}
}

func TestSearchWordLevelEdgePrefixesCJKAndAccentedLatin(t *testing.T) {
	ctx := t.Context()
	c := startTestClient(t)

	titan := makeTestDoc(13, "进击的巨人 最终季")
	titan.OriginalTitle = "進撃の巨人"
	spirited := makeTestDoc(14, "千与千寻")
	spirited.OriginalTitle = "千と千尋の神隠し"

	err := c.UpsertBatch(ctx, []Document{
		makeTestDoc(10, "The Matrix"),
		makeTestDoc(11, "The Dark Knight"),
		makeTestDoc(12, "Café Amélie"),
		titan,
		spirited,
	}, true)
	if err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	cases := []struct {
		q    string
		want []int64
	}{
		{"matr", []int64{10}},
		{"knigh", []int64{11}},
		{"café", []int64{12}},
		{"cafe", []int64{12}},
		{"巨人", []int64{13}},
		{"神隠", []int64{14}},
		{"   ", nil},
	}
	for _, tc := range cases {
		got, err := c.Search(ctx, openSearchQuery(tc.q))
		if err != nil {
			t.Fatalf("Search(%q): %v", tc.q, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("Search(%q) = %v, want %v", tc.q, got, tc.want)
		}
	}
}

func TestSearchMatchesEntityNamesGenresTagsAndRanksTitleAboveExtra(t *testing.T) {
	ctx := t.Context()
	c := startTestClient(t)

	directTitle := makeTestDoc(1, "Christopher Nolan Anthology")
	directTitle.Genres = []string{"documentary"}

	actorDoc := makeTestDoc(2, "Inception")
	actorDoc.Genres = []string{"sci-fi", "thriller"}
	actorDoc.Tags = []string{"imax"}
	actorDoc.EntityNames = []string{"Christopher Nolan", "Leonardo DiCaprio"}

	if err := c.UpsertBatch(ctx, []Document{directTitle, actorDoc}, true); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	got, err := c.Search(ctx, openSearchQuery("Christopher Nolan"))
	if err != nil || !slices.Equal(got, []int64{1, 2}) {
		t.Fatalf("Search('Christopher Nolan') = (%v, %v), want [1 2]", got, err)
	}
	for _, tc := range []struct {
		q    string
		want []int64
	}{
		{"DiCaprio", []int64{2}},
		{"thriller", []int64{2}},
		{"imax", []int64{2}},
	} {
		ids, err := c.Search(ctx, openSearchQuery(tc.q))
		if err != nil || !slices.Equal(ids, tc.want) {
			t.Fatalf("Search(%q) = (%v, %v), want %v", tc.q, ids, err, tc.want)
		}
	}
}

func TestSearchEnforcesRBACLibrariesParentalRatingBlockedTagsAndKinds(t *testing.T) {
	ctx := t.Context()
	c := startTestClient(t)

	lib1Kid := makeTestDoc(1, "Alpha Adventure")
	lib1Kid.LibraryID = 1
	lib1Kid.Kind = "movie"
	lib1Kid.ParentalRating = 7

	lib1Adult := makeTestDoc(2, "Alpha Adult")
	lib1Adult.LibraryID = 1
	lib1Adult.Kind = "movie"
	lib1Adult.ParentalRating = 18
	lib1Adult.Tags = []string{"NSFW"}

	lib1Series := makeTestDoc(3, "Alpha Chronicles")
	lib1Series.LibraryID = 1
	lib1Series.Kind = "series"
	lib1Series.ParentalRating = 12

	lib2Movie := makeTestDoc(4, "Alpha Foreign")
	lib2Movie.LibraryID = 2
	lib2Movie.Kind = "movie"
	lib2Movie.ParentalRating = 7

	if err := c.UpsertBatch(ctx, []Document{lib1Kid, lib1Adult, lib1Series, lib2Movie}, true); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	// Library restriction
	lib1Only := SearchQuery{
		Q:      "Alpha",
		Access: AccessFilter{AllowedLibraryIDs: []int64{1}},
		Limit:  10,
	}
	ids, err := c.Search(ctx, lib1Only)
	if err != nil || len(ids) != 3 || slices.Contains(ids, int64(4)) {
		t.Fatalf("lib1Only = (%v, %v), want 3 items excluding 4", ids, err)
	}

	// Empty AllowedLibraryIDs with AllLibraries=false -> 0 results
	ids, err = c.Search(ctx, SearchQuery{Q: "Alpha", Limit: 10})
	if err != nil || len(ids) != 0 {
		t.Fatalf("no libs = (%v, %v), want empty", ids, err)
	}

	// Max parental rating
	max12 := int16(12)
	parental := lib1Only
	parental.Access.MaxParentalRating = &max12
	ids, err = c.Search(ctx, parental)
	if err != nil || len(ids) != 2 || slices.Contains(ids, int64(2)) {
		t.Fatalf("parental = (%v, %v), want 2 items excluding 2", ids, err)
	}

	// Blocked tags (case-insensitive)
	blocked := lib1Only
	blocked.Access.BlockedTags = []string{"nsfw"}
	ids, err = c.Search(ctx, blocked)
	if err != nil || len(ids) != 2 || slices.Contains(ids, int64(2)) {
		t.Fatalf("blocked = (%v, %v), want 2 items excluding 2", ids, err)
	}

	// Kinds filter
	seriesOnly := lib1Only
	seriesOnly.Kinds = []string{"series"}
	ids, err = c.Search(ctx, seriesOnly)
	if err != nil || !slices.Equal(ids, []int64{3}) {
		t.Fatalf("seriesOnly = (%v, %v), want [3]", ids, err)
	}
}

func TestSearchTiesBreakDeterministicallyByItemID(t *testing.T) {
	ctx := t.Context()
	c := startTestClient(t)

	for _, id := range []int64{30, 10, 40, 20} {
		if err := c.UpsertBatch(ctx, []Document{makeTestDoc(id, "Identical")}, true); err != nil {
			t.Fatalf("UpsertBatch(%d): %v", id, err)
		}
	}
	ids, err := c.Search(ctx, openSearchQuery("identical"))
	if err != nil || !slices.Equal(ids, []int64{10, 20, 30, 40}) {
		t.Fatalf("Search('identical') = (%v, %v), want [10 20 30 40]", ids, err)
	}
}

func TestSearchMultiWordPrefixCJKEntityAndNFKCTagBlocking(t *testing.T) {
	ctx := t.Context()
	c := startTestClient(t)

	d1 := makeTestDoc(1, "The Dark Knight")
	d1.EntityNames = []string{"Christopher Nolan"}

	d2 := makeTestDoc(2, "千と千尋の神隠し")
	d2.EntityNames = []string{"宫崎骏"}
	d2.Tags = []string{"ＡＮＩＭＥ"}

	d3 := makeTestDoc(3, "宫崎物语")

	if err := c.UpsertBatch(ctx, []Document{d1, d2, d3}, true); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	// Multi-word type-ahead prefix ("dark knigh" -> "The Dark Knight").
	ids, err := c.Search(ctx, openSearchQuery("dark knigh"))
	if err != nil || !slices.Equal(ids, []int64{1}) {
		t.Fatalf("Search('dark knigh') = (%v, %v), want [1]", ids, err)
	}

	// Partial CJK query ("宫崎") matches title (3) above entity_names (2).
	ids, err = c.Search(ctx, openSearchQuery("宫崎"))
	if err != nil || !slices.Equal(ids, []int64{3, 2}) {
		t.Fatalf("Search('宫崎') = (%v, %v), want [3 2]", ids, err)
	}

	// Blocking halfwidth "anime" filters fullwidth "ＡＮＩＭＥ".
	ids, err = c.Search(ctx, SearchQuery{
		Q:      "宫崎",
		Access: AccessFilter{AllLibraries: true, BlockedTags: []string{"anime"}},
		Limit:  10,
	})
	if err != nil || !slices.Equal(ids, []int64{3}) {
		t.Fatalf("Search('宫崎', blocked='anime') = (%v, %v), want [3]", ids, err)
	}
}

func TestUpsertInsertDeleteLibraryResetAndWatermarkLifecycle(t *testing.T) {
	ctx := t.Context()
	c := startTestClient(t)

	st, err := c.Stats(ctx)
	if err != nil || st.DocCount != 0 || st.SchemaVersion != SchemaVersion {
		t.Fatalf("initial Stats = (%+v, %v)", st, err)
	}

	// Uncommitted writes stay invisible until Commit.
	lib2 := makeTestDoc(3, "Alpha Lib2")
	lib2.LibraryID = 2
	if err := c.InsertBatch(ctx, []Document{makeTestDoc(1, "Alpha One"), makeTestDoc(2, "Alpha Two"), lib2}, false); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}
	st, _ = c.Stats(ctx)
	if st.DocCount != 0 {
		t.Fatalf("uncommitted DocCount = %d, want 0", st.DocCount)
	}

	if err := c.SetWatermark(ctx, 1700000005000, true, true); err != nil {
		t.Fatalf("SetWatermark: %v", err)
	}
	st, _ = c.Stats(ctx)
	if st.DocCount != 3 || !st.Ready || st.LastIndexedAtMS != 1700000005000 || !c.Ready() {
		t.Fatalf("post-commit Stats = %+v ready=%v", st, c.Ready())
	}
	if wm, ready := c.PersistedWatermark(); wm != 1700000005000 || !ready {
		t.Fatalf("PersistedWatermark = (%d, %v)", wm, ready)
	}

	// Upsert replaces existing doc by item_id.
	if err := c.UpsertBatch(ctx, []Document{makeTestDoc(1, "Replacement Title")}, true); err != nil {
		t.Fatalf("UpsertBatch replace: %v", err)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Replacement")); !slices.Equal(ids, []int64{1}) {
		t.Fatalf("Search('Replacement') = %v, want [1]", ids)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Alpha")); slices.Contains(ids, int64(1)) {
		t.Fatalf("old title for item 1 still matched: %v", ids)
	}

	// DeleteItems & DeleteLibrary.
	if err := c.DeleteItems(ctx, []int64{2}, true); err != nil {
		t.Fatalf("DeleteItems: %v", err)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Alpha")); !slices.Equal(ids, []int64{3}) {
		t.Fatalf("Search('Alpha') after DeleteItems = %v, want [3]", ids)
	}

	if err := c.DeleteLibrary(ctx, 2, true); err != nil {
		t.Fatalf("DeleteLibrary: %v", err)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Alpha")); len(ids) != 0 {
		t.Fatalf("Search('Alpha') after DeleteLibrary = %v, want empty", ids)
	}
	st, _ = c.Stats(ctx)
	if st.DocCount != 1 {
		t.Fatalf("DocCount after DeleteLibrary = %d, want 1", st.DocCount)
	}

	// Reset wipes documents and watermark cleanly.
	if err := c.Reset(ctx); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	st, _ = c.Stats(ctx)
	if st.DocCount != 0 || st.Ready || st.LastIndexedAtMS != 0 || c.Ready() {
		t.Fatalf("post-Reset Stats = %+v ready=%v", st, c.Ready())
	}
}

func TestClientConcurrentSearchAndMutationRace(t *testing.T) {
	ctx := t.Context()
	c := startTestClient(t)

	seed := make([]Document, 200)
	for i := range seed {
		seed[i] = makeTestDoc(int64(i+1), fmt.Sprintf("Galaxy Odyssey Episode %d 星际穿越", i+1))
	}
	if err := c.InsertBatch(ctx, seed, true); err != nil {
		t.Fatalf("seed InsertBatch: %v", err)
	}

	var wg sync.WaitGroup
	// Concurrent readers
	for r := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			queries := []string{"galaxy", "星际", "odyssey", fmt.Sprintf("episode %d", id+1)}
			for iter := range 150 {
				q := openSearchQuery(queries[iter%len(queries)])
				ids, err := c.Search(ctx, q)
				if err != nil {
					t.Errorf("Search failed: %v", err)
					return
				}
				// Verify caller owns returned slice (no shared slice mutation race).
				if len(ids) > 0 {
					ids[0] = -1
				}
			}
		}(r)
	}
	// Concurrent writers
	for w := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 40 {
				itemID := int64(1000 + id*100 + iter)
				_ = c.UpsertBatch(ctx, []Document{
					makeTestDoc(itemID, fmt.Sprintf("Galaxy Live Update %d 星际", itemID)),
				}, iter%4 == 0)
				if iter%10 == 0 {
					_ = c.DeleteItems(ctx, []int64{itemID}, true)
				}
			}
		}(w)
	}
	wg.Wait()
}

func TestTombstoneUpsertDeleteAndLibraryDeleteCompaction(t *testing.T) {
	ctx := t.Context()
	c := startTestClient(t)

	const perLib = 400
	docs := make([]Document, 0, perLib*2)
	for i := range perLib {
		d1 := makeTestDoc(int64(i+1), fmt.Sprintf("The Shared Alpha Film %d", i+1))
		d1.LibraryID = 1
		d1.OriginalTitle = fmt.Sprintf("Original Shared %d 进击的巨人", i+1)
		d1.EntityNames = []string{"Shared Actor 宫崎骏"}
		docs = append(docs, d1)

		d2 := makeTestDoc(int64(perLib+i+1), fmt.Sprintf("The Shared Beta Show %d", i+1))
		d2.LibraryID = 2
		docs = append(docs, d2)
	}
	if err := c.InsertBatch(ctx, docs, true); err != nil {
		t.Fatalf("seed InsertBatch: %v", err)
	}

	// 1. Small incremental upserts leave tombstones deferred without leaking old titles.
	for i := int64(1); i <= 5; i++ {
		upd := makeTestDoc(i, fmt.Sprintf("Replaced%d Unique Title", i))
		upd.LibraryID = 1
		if err := c.UpsertBatch(ctx, []Document{upd}, true); err != nil {
			t.Fatalf("UpsertBatch(%d): %v", i, err)
		}
	}
	st, _ := c.Stats(ctx)
	if st.DocCount != uint64(perLib*2) {
		t.Fatalf("DocCount after 5 replacements = %d, want %d", st.DocCount, perLib*2)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Replaced3")); !slices.Equal(ids, []int64{3}) {
		t.Fatalf("Search new title = %v, want [3]", ids)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Alpha Film 3")); slices.Contains(ids, int64(3)) {
		t.Fatalf("tombstoned title leaked into search results: %v", ids)
	}

	// 2. Bulk UpsertBatch (>= compactBatchTombstones) triggers single-pass compaction and recycles slots.
	bulkUpd := make([]Document, 100)
	for i := range bulkUpd {
		d := makeTestDoc(int64(i+1), fmt.Sprintf("Gamma%d Compacted", i+1))
		d.LibraryID = 1
		bulkUpd[i] = d
	}
	if err := c.UpsertBatch(ctx, bulkUpd, true); err != nil {
		t.Fatalf("bulk UpsertBatch: %v", err)
	}
	c.indexMu.RLock()
	remainingTombstones := len(c.idx.tombstonedSlots)
	c.indexMu.RUnlock()
	if remainingTombstones != 0 {
		t.Fatalf("expected 0 tombstones after bulk UpsertBatch compaction, got %d", remainingTombstones)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Gamma50")); !slices.Equal(ids, []int64{50}) {
		t.Fatalf("Search after bulk compaction = %v, want [50]", ids)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Replaced3")); len(ids) != 0 {
		t.Fatalf("prior replaced title survived compaction: %v", ids)
	}

	// 3. DeleteLibrary(1) compacts all library 1 docs out while preserving library 2.
	if err := c.DeleteLibrary(ctx, 1, true); err != nil {
		t.Fatalf("DeleteLibrary(1): %v", err)
	}
	st, _ = c.Stats(ctx)
	if st.DocCount != uint64(perLib) {
		t.Fatalf("DocCount after DeleteLibrary(1) = %d, want %d", st.DocCount, perLib)
	}
	c.indexMu.RLock()
	remainingTombstones = len(c.idx.tombstonedSlots)
	c.indexMu.RUnlock()
	if remainingTombstones != 0 {
		t.Fatalf("expected 0 tombstones after DeleteLibrary(1), got %d", remainingTombstones)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Alpha")); len(ids) != 0 {
		t.Fatalf("deleted library 1 docs still matched: %v", ids)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("巨人")); len(ids) != 0 {
		t.Fatalf("deleted library 1 CJK docs still matched: %v", ids)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Beta Show 1")); len(ids) == 0 || ids[0] != perLib+1 {
		t.Fatalf("library 2 search after DeleteLibrary(1) = %v, want top hit %d", ids, perLib+1)
	}

	// 4. Deleting the last library resets posting maps completely in O(1).
	if err := c.DeleteLibrary(ctx, 2, true); err != nil {
		t.Fatalf("DeleteLibrary(2): %v", err)
	}
	st, _ = c.Stats(ctx)
	if st.DocCount != 0 {
		t.Fatalf("DocCount after deleting all libraries = %d, want 0", st.DocCount)
	}
	c.indexMu.RLock()
	postingsLeft := len(c.idx.titlePostings) + len(c.idx.titlePrefixPostings) + len(c.idx.titleCJKPostings)
	c.indexMu.RUnlock()
	if postingsLeft != 0 {
		t.Fatalf("expected 0 postings after deleting last library, got %d", postingsLeft)
	}
}

func TestInsertBatchStreamsDirectlyIntoStagingIndex(t *testing.T) {
	ctx := t.Context()
	c := startTestClient(t)

	// Stream multiple uncommitted InsertBatch pages into staging.
	for page := range 4 {
		batch := make([]Document, 25)
		for i := range batch {
			id := int64(page*25 + i + 1)
			d := makeTestDoc(id, fmt.Sprintf("Staged%03d Movie", id))
			if id > 75 {
				d.LibraryID = 2
			}
			batch[i] = d
		}
		if err := c.InsertBatch(ctx, batch, false); err != nil {
			t.Fatalf("InsertBatch page %d: %v", page, err)
		}
	}

	// Documents must be streamed straight into c.staging with zero buffered c.pending slices.
	c.writeMu.Lock()
	pendingLen := len(c.pending)
	hasStaging := c.staging != nil
	stagedCount := 0
	if c.staging != nil {
		stagedCount = c.staging.docCount
	}
	c.writeMu.Unlock()
	if pendingLen != 0 || !hasStaging || stagedCount != 100 {
		t.Fatalf("staging state: pending=%d hasStaging=%v stagedCount=%d, want (0, true, 100)", pendingLen, hasStaging, stagedCount)
	}
	if st, _ := c.Stats(ctx); st.DocCount != 0 {
		t.Fatalf("live DocCount before Commit = %d, want 0", st.DocCount)
	}

	// Interleave UpsertBatch, DeleteItems, and DeleteLibrary before Commit.
	if err := c.UpsertBatch(ctx, []Document{makeTestDoc(1, "Overridden Staged Title")}, false); err != nil {
		t.Fatalf("staged UpsertBatch: %v", err)
	}
	if err := c.DeleteItems(ctx, []int64{2}, false); err != nil {
		t.Fatalf("staged DeleteItems: %v", err)
	}
	if err := c.DeleteLibrary(ctx, 2, false); err != nil {
		t.Fatalf("staged DeleteLibrary: %v", err)
	}
	if err := c.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	c.writeMu.Lock()
	hasStagingAfter := c.staging != nil
	c.writeMu.Unlock()
	if hasStagingAfter {
		t.Fatal("expected c.staging to be cleared after Commit")
	}

	st, _ := c.Stats(ctx)
	if st.DocCount != 74 {
		t.Fatalf("DocCount after staged Commit = %d, want 74", st.DocCount)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Overridden Staged")); !slices.Equal(ids, []int64{1}) {
		t.Fatalf("Search overridden staged doc = %v, want [1]", ids)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Staged002")); len(ids) != 0 {
		t.Fatalf("deleted staged doc 2 still matched: %v", ids)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Staged080")); len(ids) != 0 {
		t.Fatalf("deleted staged library 2 doc 80 still matched: %v", ids)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Staged050")); !slices.Equal(ids, []int64{50}) {
		t.Fatalf("surviving staged doc 50 = %v, want [50]", ids)
	}
}

func TestOffLockCopyOnWriteCompactionConcurrentSearch(t *testing.T) {
	ctx := context.Background()
	c := NewClient(Config{})
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Close(ctx) }()

	// Seed 2 libraries with 200 docs each (shared and unique terms + CJK).
	var seed []Document
	for i := 1; i <= 200; i++ {
		d1 := makeTestDoc(int64(i), fmt.Sprintf("Alpha Chronicle %03d 星际", i))
		d1.LibraryID = 1
		seed = append(seed, d1)
		d2 := makeTestDoc(int64(1000+i), fmt.Sprintf("Alpha Survivor %03d 沙丘", i))
		d2.LibraryID = 2
		seed = append(seed, d2)
	}
	if err := c.InsertBatch(ctx, seed, true); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	stop := make(chan struct{})
	var readerWG sync.WaitGroup
	for r := range 4 {
		readerWG.Add(1)
		go func(id int) {
			defer readerWG.Done()
			queries := []string{"Alpha", "Survivor", "沙丘", "Chronicle"}
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := c.Search(ctx, openSearchQuery(queries[(i+id)%len(queries)])); err != nil {
					t.Errorf("concurrent Search failed: %v", err)
					return
				}
			}
		}(r)
	}

	// Trigger selective off-lock compaction (>= compactBatchTombstones deletes).
	delIDs := make([]int64, 0, compactBatchTombstones+8)
	for i := 1; i <= compactBatchTombstones+8; i++ {
		delIDs = append(delIDs, int64(i))
	}
	if err := c.DeleteItems(ctx, delIDs, true); err != nil {
		t.Fatalf("DeleteItems: %v", err)
	}

	// Trigger dirtyAll off-lock compaction via DeleteLibrary(1).
	if err := c.DeleteLibrary(ctx, 1, true); err != nil {
		t.Fatalf("DeleteLibrary: %v", err)
	}

	close(stop)
	readerWG.Wait()

	// Verify tombstones were cleared, docs densified, and only library 2 survives.
	c.indexMu.RLock()
	remainingTombstones := len(c.idx.tombstonedSlots)
	docsLen := len(c.idx.docs)
	docCount := c.idx.docCount
	c.indexMu.RUnlock()
	if remainingTombstones != 0 || docsLen != 200 || docCount != 200 {
		t.Fatalf("post-compaction state: tombstones=%d len(docs)=%d docCount=%d, want (0, 200, 200)",
			remainingTombstones, docsLen, docCount)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Chronicle")); len(ids) != 0 {
		t.Fatalf("deleted Chronicle docs still matched: %v", ids)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Survivor 050")); !slices.Equal(ids, []int64{1050}) {
		t.Fatalf("surviving doc search = %v, want [1050]", ids)
	}
}

func assertPostingListsStrictlySorted(t *testing.T, idx *memIndex, requireAllAlive bool) {
	t.Helper()
	checkFreq := func(name string, m map[string][]freqPosting) {
		for term, list := range m {
			for i, p := range list {
				if int(p.docID) >= len(idx.docs) {
					t.Fatalf("%s[%q][%d].docID=%d out of range len(docs)=%d", name, term, i, p.docID, len(idx.docs))
				}
				if i > 0 && list[i-1].docID >= p.docID {
					t.Fatalf("%s[%q] not strictly sorted at %d: %d >= %d", name, term, i, list[i-1].docID, p.docID)
				}
				if requireAllAlive && !idx.docs[p.docID].alive {
					t.Fatalf("%s[%q][%d].docID=%d points to dead slot after densification", name, term, i, p.docID)
				}
			}
		}
	}
	checkBasic := func(name string, m map[string][]uint32) {
		for term, list := range m {
			for i, docID := range list {
				if int(docID) >= len(idx.docs) {
					t.Fatalf("%s[%q][%d].docID=%d out of range len(docs)=%d", name, term, i, docID, len(idx.docs))
				}
				if i > 0 && list[i-1] >= docID {
					t.Fatalf("%s[%q] not strictly sorted at %d: %d >= %d", name, term, i, list[i-1], docID)
				}
				if requireAllAlive && !idx.docs[docID].alive {
					t.Fatalf("%s[%q][%d].docID=%d points to dead slot after densification", name, term, i, docID)
				}
			}
		}
	}
	checkFreq("title", idx.titlePostings)
	checkFreq("orig", idx.origTitlePostings)
	checkFreq("extra", idx.extraPostings)
	checkBasic("prefix", idx.titlePrefixPostings)
	checkBasic("titleCJK", idx.titleCJKPostings)
	checkBasic("extraCJK", idx.extraCJKPostings)
}

func TestMonotonicDocIDAllocationAndDensifyingCompaction(t *testing.T) {
	ctx := context.Background()
	c := NewClient(Config{})
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Close(ctx) }()

	// Seed 400 documents sharing common terms so posting lists are long.
	const total = 400
	seed := make([]Document, total)
	for i := range total {
		d := makeTestDoc(int64(i+1), fmt.Sprintf("Common Saga Chapter %04d 星辰", i+1))
		d.OriginalTitle = fmt.Sprintf("Saga Orig %04d", i+1)
		d.EntityNames = []string{"Shared Director", fmt.Sprintf("Actor %04d", i+1)}
		seed[i] = d
	}
	if err := c.InsertBatch(ctx, seed, true); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	// Small selective update/delete cycle (below densify threshold) must allocate
	// strictly monotonic docIDs (never reusing deleted low slots) and keep all
	// posting lists strictly sorted.
	if err := c.DeleteItems(ctx, []int64{1, 2, 3, 4, 5}, true); err != nil {
		t.Fatalf("DeleteItems: %v", err)
	}
	prevLen := uint32(len(c.idx.docs))
	if err := c.UpsertBatch(ctx, []Document{makeTestDoc(1, "Common Saga Rebooted 0001")}, true); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	c.indexMu.RLock()
	newDocID := c.idx.itemToDoc[1]
	assertPostingListsStrictlySorted(t, c.idx, false)
	c.indexMu.RUnlock()
	if newDocID < prevLen {
		t.Fatalf("expected strictly monotonic docID >= %d, got %d", prevLen, newDocID)
	}

	// Heavy upsert/delete churn across multiple rounds triggers off-lock COW
	// densifying compaction, reclaiming dead holes and remapping docIDs cleanly.
	for round := range 6 {
		batch := make([]Document, 80)
		for i := range batch {
			id := int64((round*37+i)%total + 1)
			d := makeTestDoc(id, fmt.Sprintf("Common Saga Round%d Item%04d 星辰", round, id))
			d.OriginalTitle = fmt.Sprintf("Saga Orig Round%d %04d", round, id)
			d.EntityNames = []string{"Shared Director"}
			batch[i] = d
		}
		if err := c.UpsertBatch(ctx, batch, true); err != nil {
			t.Fatalf("UpsertBatch round %d: %v", round, err)
		}
		c.indexMu.RLock()
		assertPostingListsStrictlySorted(t, c.idx, c.idx.deadSlots() == 0)
		c.indexMu.RUnlock()
	}

	// Delete 200 items (> 25% and >= compactMinTombstones when combined or via dirtyAll)
	// and verify densifying compaction shrinks len(docs) down to exact docCount.
	bulkDel := make([]int64, 0, 260)
	for i := 1; i <= 260; i++ {
		bulkDel = append(bulkDel, int64(i))
	}
	if err := c.DeleteItems(ctx, bulkDel, true); err != nil {
		t.Fatalf("bulk DeleteItems: %v", err)
	}

	c.indexMu.RLock()
	gotDocsLen := len(c.idx.docs)
	gotDocCount := c.idx.docCount
	gotTombstones := len(c.idx.tombstonedSlots)
	assertPostingListsStrictlySorted(t, c.idx, true)
	c.indexMu.RUnlock()

	wantSurvivors := total - 260
	if gotDocCount != wantSurvivors || gotDocsLen != wantSurvivors || gotTombstones != 0 {
		t.Fatalf("after densify: docCount=%d len(docs)=%d tombstones=%d, want (%d, %d, 0)",
			gotDocCount, gotDocsLen, gotTombstones, wantSurvivors, wantSurvivors)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("Common Saga")); len(ids) == 0 {
		t.Fatal("expected surviving docs to match Common Saga after densifying compaction")
	}
	if ids, _ := c.Search(ctx, openSearchQuery("0350")); !slices.Equal(ids, []int64{350}) {
		t.Fatalf("Search surviving doc 350 = %v, want [350]", ids)
	}
	if ids, _ := c.Search(ctx, openSearchQuery("0010")); len(ids) != 0 {
		t.Fatalf("Search deleted doc 10 = %v, want []", ids)
	}
}

func TestSnapshotSaveReloadWarmRestartAndCorruptFallback(t *testing.T) {
	ctx := t.Context()
	snapPath := filepath.Join(t.TempDir(), "nested", "search.snap")

	c1 := NewClient(Config{SnapshotPath: snapPath})
	if err := c1.Start(ctx); err != nil {
		t.Fatalf("c1.Start: %v", err)
	}

	d1 := Document{
		ItemID:         101,
		LibraryID:      1,
		Kind:           "movie",
		Title:          "Café Amélie",
		OriginalTitle:  "Le Fabuleux Destin",
		ParentalRating: 12,
		Genres:         []string{"Comedy", "Romance"},
		Tags:           []string{"ＡＮＩＭＥ", "Classic"},
		EntityNames:    []string{"Audrey Tautou"},
	}
	d2 := Document{
		ItemID:         102,
		LibraryID:      2,
		Kind:           "series",
		Title:          "进击的巨人 最终季",
		OriginalTitle:  "進撃の巨人",
		ParentalRating: 18,
		Genres:         []string{"Action"},
		Tags:           []string{"NSFW"},
		EntityNames:    []string{"宫崎骏"},
	}
	d3 := makeTestDoc(103, "Deleted Film")

	if err := c1.InsertBatch(ctx, []Document{d1, d2, d3}, false); err != nil {
		t.Fatalf("c1.InsertBatch: %v", err)
	}
	if err := c1.DeleteItems(ctx, []int64{103}, false); err != nil {
		t.Fatalf("c1.DeleteItems: %v", err)
	}
	const wm1 int64 = 1700000005000
	if err := c1.SetWatermark(ctx, wm1, true, true); err != nil {
		t.Fatalf("c1.SetWatermark: %v", err)
	}
	if _, err := os.Stat(snapPath); err != nil {
		t.Fatalf("expected snapshot at %s: %v", snapPath, err)
	}
	if _, err := os.Stat(snapPath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("unexpected lingering temp snapshot file: %v", err)
	}

	// Capture extraLen before restart to verify tags are never double-counted on reload.
	c1.indexMu.RLock()
	origExtraLen101 := c1.idx.docs[c1.idx.itemToDoc[101]].extraLen
	origExtraLen102 := c1.idx.docs[c1.idx.itemToDoc[102]].extraLen
	c1.indexMu.RUnlock()

	// Advance watermark without commit (simulating an idle 5-min sweep), then Close must flush it once.
	const wm2 int64 = 1700000305000
	if err := c1.SetWatermark(ctx, wm2, true, false); err != nil {
		t.Fatalf("c1.SetWatermark(commit=false): %v", err)
	}
	if err := c1.Close(ctx); err != nil {
		t.Fatalf("c1.Close: %v", err)
	}

	// Restart into a brand-new Client reading the persisted snapshot.
	c2 := NewClient(Config{SnapshotPath: snapPath})
	if err := c2.Start(ctx); err != nil {
		t.Fatalf("c2.Start: %v", err)
	}
	defer func() { _ = c2.Close(context.Background()) }()

	if !c2.Ready() {
		t.Fatal("c2 must be Ready immediately after warm snapshot Start")
	}
	if wm, ready := c2.PersistedWatermark(); wm != wm2 || !ready {
		t.Fatalf("c2.PersistedWatermark = (%d, %v), want (%d, true)", wm, ready, wm2)
	}
	st, err := c2.Stats(ctx)
	if err != nil || st.DocCount != 2 || st.LastIndexedAtMS != wm2 || !st.Ready {
		t.Fatalf("c2.Stats = (%+v, %v), want 2 docs watermark=%d ready=true", st, err, wm2)
	}

	c2.indexMu.RLock()
	reloadedExtraLen101 := c2.idx.docs[c2.idx.itemToDoc[101]].extraLen
	reloadedExtraLen102 := c2.idx.docs[c2.idx.itemToDoc[102]].extraLen
	c2.indexMu.RUnlock()
	if reloadedExtraLen101 != origExtraLen101 || reloadedExtraLen102 != origExtraLen102 {
		t.Fatalf("extraLen mismatch after reload: got (%d, %d), want (%d, %d)",
			reloadedExtraLen101, reloadedExtraLen102, origExtraLen101, origExtraLen102)
	}

	for _, tc := range []struct {
		q    string
		want []int64
	}{
		{"café", []int64{101}},
		{"fabuleux", []int64{101}},
		{"Tautou", []int64{101}},
		{"romance", []int64{101}},
		{"anime", []int64{101}},
		{"巨人", []int64{102}},
		{"宫崎", []int64{102}},
		{"Deleted Film", nil},
	} {
		got, err := c2.Search(ctx, openSearchQuery(tc.q))
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("reloaded Search(%q) = (%v, %v), want %v", tc.q, got, err, tc.want)
		}
	}

	// Verify RBAC BlockedTags and MaxParentalRating work identically after reload.
	got, err := c2.Search(ctx, SearchQuery{
		Q:      "cafe",
		Access: AccessFilter{AllLibraries: true, BlockedTags: []string{"anime"}},
		Limit:  10,
	})
	if err != nil || len(got) != 0 {
		t.Fatalf("blocked tag search after reload = (%v, %v), want empty", got, err)
	}
	max12 := int16(12)
	got, err = c2.Search(ctx, SearchQuery{
		Q:      "巨人",
		Access: AccessFilter{AllLibraries: true, MaxParentalRating: &max12},
		Limit:  10,
	})
	if err != nil || len(got) != 0 {
		t.Fatalf("parental rating search after reload = (%v, %v), want empty", got, err)
	}

	// Corrupt snapshot must fall back cleanly to cold empty index without failing Start.
	if err := os.WriteFile(snapPath, []byte("not-a-gzip-snapshot"), 0o644); err != nil {
		t.Fatalf("corrupt write: %v", err)
	}
	c3 := NewClient(Config{SnapshotPath: snapPath})
	if err := c3.Start(ctx); err != nil {
		t.Fatalf("c3.Start on corrupt snapshot must not fail, got: %v", err)
	}
	defer func() { _ = c3.Close(context.Background()) }()
	if c3.Ready() {
		t.Fatal("c3 must not be Ready after corrupt snapshot fallback")
	}
	if wm, ready := c3.PersistedWatermark(); wm != 0 || ready {
		t.Fatalf("c3.PersistedWatermark = (%d, %v), want (0, false)", wm, ready)
	}
	if st3, _ := c3.Stats(ctx); st3.DocCount != 0 {
		t.Fatalf("c3.Stats.DocCount = %d, want 0", st3.DocCount)
	}

	// Unsupported version snapshot must also fall back cleanly.
	f, err := os.Create(snapPath)
	if err != nil {
		t.Fatalf("create version-mismatch snapshot: %v", err)
	}
	gw := gzip.NewWriter(f)
	if err := gob.NewEncoder(gw).Encode(indexSnapshot{
		Version:       99,
		SchemaVersion: SchemaVersion,
		WatermarkMS:   wm2,
		Docs:          []Document{d1},
	}); err != nil {
		t.Fatalf("encode bad version: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close file: %v", err)
	}

	c4 := NewClient(Config{SnapshotPath: snapPath})
	if err := c4.Start(ctx); err != nil {
		t.Fatalf("c4.Start on unsupported version must not fail, got: %v", err)
	}
	defer func() { _ = c4.Close(context.Background()) }()
	if c4.Ready() {
		t.Fatal("c4 must not be Ready after version mismatch fallback")
	}
	if st4, _ := c4.Stats(ctx); st4.DocCount != 0 {
		t.Fatalf("c4.Stats.DocCount = %d, want 0", st4.DocCount)
	}
}

func TestDeferredMultiPageCompactionRunsOnceAtSweepEnd(t *testing.T) {
	ctx := t.Context()
	snapPath := filepath.Join(t.TempDir(), "sweep.snap")
	c := NewClient(Config{SnapshotPath: snapPath})
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	const total = 1600
	seed := make([]Document, total)
	for i := range total {
		seed[i] = makeTestDoc(int64(i+1), fmt.Sprintf("SweepSeed Common Term %04d", i+1))
	}
	if err := c.InsertBatch(ctx, seed, false); err != nil {
		t.Fatalf("seed InsertBatch: %v", err)
	}
	if err := c.SetWatermark(ctx, 1000, true, true); err != nil {
		t.Fatalf("seed SetWatermark: %v", err)
	}

	// Simulate 4 intermediate sweep pages of 350 upserts each (1400 tombstones > compactDirtyAllTombstones).
	for page := range 4 {
		batch := make([]Document, 350)
		for i := range batch {
			id := int64(page*350 + i + 1)
			batch[i] = makeTestDoc(id, fmt.Sprintf("SweepUpdated Page%d Item%04d", page, id))
		}
		if err := c.UpsertBatch(ctx, batch, false); err != nil {
			t.Fatalf("page %d UpsertBatch: %v", page, err)
		}
		wm := int64(2000 + page*1000)
		if err := c.SetWatermarkDeferred(ctx, wm, true, true); err != nil {
			t.Fatalf("page %d SetWatermarkDeferred: %v", page, err)
		}
		if got := c.compactionCount.Load(); got != 0 {
			t.Fatalf("page %d triggered compaction prematurely (%d)", page, got)
		}
		if gotWM, ready := c.PersistedWatermark(); gotWM != wm || !ready {
			t.Fatalf("page %d PersistedWatermark = (%d, %v), want (%d, true)", page, gotWM, ready, wm)
		}
		// New docs must already be visible to live readers during the sweep.
		checkID := int64(page*350 + 1)
		if ids, _ := c.Search(ctx, openSearchQuery(fmt.Sprintf("Item%04d", checkID))); !slices.Equal(ids, []int64{checkID}) {
			t.Fatalf("page %d live search for %d = %v, want [%d]", page, checkID, ids, checkID)
		}
	}

	// Final sweep commit with zero new pending ops must run dense compaction ONCE.
	if err := c.SetWatermark(ctx, 9000, true, true); err != nil {
		t.Fatalf("final SetWatermark: %v", err)
	}
	if c.compactionCount.Load() != 1 || c.denseCompactions.Load() != 1 {
		t.Fatalf("expected 1 dense compaction at sweep end, got compactions=%d dense=%d",
			c.compactionCount.Load(), c.denseCompactions.Load())
	}
	c.indexMu.RLock()
	gotDocsLen := len(c.idx.docs)
	gotDocCount := c.idx.docCount
	gotTombstones := len(c.idx.tombstonedSlots)
	assertPostingListsStrictlySorted(t, c.idx, true)
	c.indexMu.RUnlock()
	if gotDocCount != total || gotDocsLen != total || gotTombstones != 0 {
		t.Fatalf("post-sweep dense state: docCount=%d len(docs)=%d tombstones=%d, want (%d, %d, 0)",
			gotDocCount, gotDocsLen, gotTombstones, total, total)
	}

	// DeleteExistingItems returns 0 for already-absent IDs without mutating or queueing a commit.
	revBefore := c.revision.Load()
	n, err := c.DeleteExistingItems(ctx, []int64{999991, 999992}, true)
	if err != nil || n != 0 {
		t.Fatalf("DeleteExistingItems(absent) = (%d, %v), want (0, nil)", n, err)
	}
	if c.revision.Load() != revBefore {
		t.Fatalf("absent DeleteExistingItems unexpectedly advanced revision %d -> %d", revBefore, c.revision.Load())
	}
}

func BenchmarkUpsertChurnMonotonicDocID(b *testing.B) {
	ctx := b.Context()
	const total = 4000
	seed := make([]Document, total)
	for i := range total {
		seed[i] = makeTestDoc(int64(i+1), fmt.Sprintf("Common Shared Term Film %05d", i+1))
	}
	c := NewClient(Config{})
	if err := c.Start(ctx); err != nil {
		b.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	if err := c.InsertBatch(ctx, seed, true); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := range b.N {
		id := int64(i%total + 1)
		doc := makeTestDoc(id, fmt.Sprintf("Common Shared Term Film %05d Rev%d", id, i))
		if err := c.UpsertBatch(ctx, []Document{doc}, true); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeleteLibraryAndCompaction(b *testing.B) {
	ctx := b.Context()
	const docsPerLib = 2500
	seed := make([]Document, 0, docsPerLib*2)
	for i := range docsPerLib {
		d1 := makeTestDoc(int64(i+1), fmt.Sprintf("The Shared Chronicle Episode %d", i+1))
		d1.LibraryID = 1
		seed = append(seed, d1)
		d2 := makeTestDoc(int64(docsPerLib+i+1), fmt.Sprintf("The Shared Anthology Chapter %d", i+1))
		d2.LibraryID = 2
		seed = append(seed, d2)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		c := NewClient(Config{})
		_ = c.Start(ctx)
		_ = c.InsertBatch(ctx, seed, true)
		b.StartTimer()
		if err := c.DeleteLibrary(ctx, 1, true); err != nil {
			b.Fatalf("DeleteLibrary: %v", err)
		}
		b.StopTimer()
		_ = c.Close(ctx)
	}
}

func BenchmarkStreamingColdRebuild(b *testing.B) {
	ctx := b.Context()
	const (
		pages    = 5
		pageSize = 1000
	)
	batches := make([][]Document, pages)
	for p := range pages {
		batches[p] = make([]Document, pageSize)
		for i := range pageSize {
			id := int64(p*pageSize + i + 1)
			batches[p][i] = makeTestDoc(id, fmt.Sprintf("The Galactic Odyssey Episode %d 星际穿越", id))
		}
	}

	b.ReportAllocs()
	for b.Loop() {
		c := NewClient(Config{})
		_ = c.Start(ctx)
		for _, batch := range batches {
			if err := c.InsertBatch(ctx, batch, false); err != nil {
				b.Fatalf("InsertBatch: %v", err)
			}
		}
		if err := c.Commit(ctx); err != nil {
			b.Fatalf("Commit: %v", err)
		}
		_ = c.Close(ctx)
	}
}
