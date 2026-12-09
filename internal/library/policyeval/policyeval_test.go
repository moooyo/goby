package policyeval

import (
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func intPtr(v int) *int { return &v }

func TestParentalRatingRankingAndThresholdMatching(t *testing.T) {
	table := ParentalRatingTable()
	if len(table) != 22 {
		t.Fatalf("expected 22 canonical parental ratings, got %d", len(table))
	}
	// Mutating copy must not affect package state.
	table[0].Rank = 999
	if rank, ok := ParentalRatingRank("TV-Y"); !ok || rank != 1 {
		t.Fatalf("ParentalRatingRank(TV-Y) = (%d, %v), want (1, true)", rank, ok)
	}

	// Case-insensitive and whitespace-trimmed lookups.
	for _, tc := range []struct {
		input string
		rank  int
		ok    bool
	}{
		{"g", 1, true},
		{"  PG-13  ", 7, true},
		{"tv-ma", 9, true},
		{"NC-17", 10, true},
		{"xxx", 15, true},
		{"", 0, false},
		{"UNKNOWN-RATING", 0, false},
		{"NR", 0, false},
	} {
		rank, ok := ParentalRatingRank(tc.input)
		if rank != tc.rank || ok != tc.ok {
			t.Fatalf("ParentalRatingRank(%q) = (%d, %v), want (%d, %v)", tc.input, rank, ok, tc.rank, tc.ok)
		}
	}

	// MatchesParentalCeiling: nil ceiling allows everything; absent rating passes ceiling; unknown rating fails ceiling.
	if !MatchesParentalCeiling("UNKNOWN", nil) {
		t.Fatal("nil ceiling must allow any rating")
	}
	if !MatchesParentalCeiling("", intPtr(5)) || !MatchesParentalCeiling("  ", intPtr(0)) {
		t.Fatal("blank rating should pass parental ceiling (handled separately by BlockUnratedItems)")
	}
	if !MatchesParentalCeiling("PG", intPtr(5)) || MatchesParentalCeiling("PG-13", intPtr(5)) {
		t.Fatal("PG/PG-13 threshold mismatch at ceiling 5")
	}
	if MatchesParentalCeiling("CUSTOM-18", intPtr(15)) {
		t.Fatal("unknown rating must never silently bypass a configured ceiling")
	}

	// Verify ParentalRatingRankSQL includes every table entry consistently.
	sqlExpr := ParentalRatingRankSQL("r.val")
	for _, entry := range ParentalRatingTable() {
		want := "WHEN '" + entry.Label + "' THEN "
		if !strings.Contains(sqlExpr, want) {
			t.Fatalf("ParentalRatingRankSQL missing %q: %s", want, sqlExpr)
		}
	}
	if !strings.HasSuffix(sqlExpr, "ELSE NULL END") {
		t.Fatalf("ParentalRatingRankSQL must default unknown ratings to NULL: %s", sqlExpr)
	}
}

func TestUnratedMarkersCategoriesAndTags(t *testing.T) {
	for _, unrated := range []string{"", "   ", "ur", "NR", "Unrated", "not rated"} {
		if !IsUnratedMarker(unrated) {
			t.Fatalf("expected %q to be treated as unrated", unrated)
		}
	}
	for _, rated := range []string{"G", "PG", "R", "TV-14"} {
		if IsUnratedMarker(rated) {
			t.Fatalf("expected %q to be treated as rated", rated)
		}
	}

	categoryCases := []struct {
		itemType  string
		isTrailer bool
		want      string
	}{
		{"Movie", false, "Movie"},
		{"Series", false, "Series"},
		{"Season", false, "Series"},
		{"Episode", false, "Series"},
		{"Audio", false, "Music"},
		{"MusicAlbum", false, "Music"},
		{"MusicArtist", false, "Music"},
		{"MusicVideo", false, "Music"},
		{"Video", true, "Trailer"},
		{"Video", false, "Other"},
	}
	for _, tc := range categoryCases {
		if got := UnratedCategory(tc.itemType, tc.isTrailer); got != tc.want {
			t.Fatalf("UnratedCategory(%q, %v) = %q, want %q", tc.itemType, tc.isTrailer, got, tc.want)
		}
	}

	// Exclusive vs inclusive tag blocking modes.
	excl := ContentPolicy{BlockedTags: []string{"NSFW"}, IncludeTags: []string{"Family"}}
	if !reflect.DeepEqual(EffectiveDenyTags(excl), []string{"NSFW"}) {
		t.Fatalf("exclusive deny tags = %v", EffectiveDenyTags(excl))
	}
	if !reflect.DeepEqual(EffectiveAllowTags(excl), []string{"Family"}) {
		t.Fatalf("exclusive allow tags = %v", EffectiveAllowTags(excl))
	}

	incl := ContentPolicy{BlockedTags: []string{"Kids"}, IncludeTags: []string{"Family"}, IsTagBlockingModeInclusive: true}
	if len(EffectiveDenyTags(incl)) != 0 {
		t.Fatalf("inclusive mode must have empty deny tags, got %v", EffectiveDenyTags(incl))
	}
	if !reflect.DeepEqual(EffectiveAllowTags(incl), []string{"Family", "Kids"}) {
		t.Fatalf("inclusive allow tags = %v", EffectiveAllowTags(incl))
	}
}

func TestEvaluateItemContentSemantics(t *testing.T) {
	// Unrestricted policy allows everything including pending items.
	if !EvaluateItemContent(ContentPolicy{}, ItemFacts{Type: "Movie", HasPendingLocalMetadata: true}) {
		t.Fatal("unrestricted policy must allow all items")
	}

	// Excluded subfolder match by ID or path.
	exclPolicy := ContentPolicy{ExcludedSubFolders: []string{"folder-x", "/media/private"}}
	if EvaluateItemContent(exclPolicy, ItemFacts{Type: "Movie", AncestorIDs: []string{"m1", "folder-x"}}) {
		t.Fatal("excluded folder ID should deny item")
	}
	if EvaluateItemContent(exclPolicy, ItemFacts{Type: "Movie", AncestorPaths: []string{"/media/private/a.mkv", "/media/private"}}) {
		t.Fatal("excluded folder path should deny item")
	}
	if !EvaluateItemContent(exclPolicy, ItemFacts{Type: "Movie", AncestorIDs: []string{"m1", "folder-ok"}}) {
		t.Fatal("non-excluded item should be allowed")
	}

	// Blocked tags deny even organizational containers, matching SQL ancestorConditions.
	blockTagPolicy := ContentPolicy{BlockedTags: []string{"  Adults  "}}
	if EvaluateItemContent(blockTagPolicy, ItemFacts{Type: "Folder", AncestorTags: []string{"adults"}}) {
		t.Fatal("blocked tag must deny item case-insensitively")
	}

	// Pending local metadata denies when rating/tag rules apply, and for matching unrated category.
	if EvaluateItemContent(ContentPolicy{MaxParentalRating: intPtr(7)}, ItemFacts{Type: "Movie", NearestOfficialRating: "G", HasPendingLocalMetadata: true}) {
		t.Fatal("pending local metadata must be hidden under parental rating policy")
	}
	unratedMoviePolicy := ContentPolicy{BlockUnratedItems: []string{"Movie"}}
	if EvaluateItemContent(unratedMoviePolicy, ItemFacts{Type: "Movie", NearestOfficialRating: "PG", HasPendingLocalMetadata: true}) {
		t.Fatal("pending local metadata must be hidden for blocked unrated category")
	}
	if !EvaluateItemContent(unratedMoviePolicy, ItemFacts{Type: "Episode", NearestOfficialRating: "", HasPendingLocalMetadata: true}) {
		t.Fatal("unrelated unrated category must not hide pending Episode")
	}
	if EvaluateItemContent(unratedMoviePolicy, ItemFacts{Type: "Movie", NearestOfficialRating: "NR"}) {
		t.Fatal("NR movie must be blocked when BlockUnratedItems includes Movie")
	}

	// Organizational containers remain navigable under rating/include-tag rules.
	strictPolicy := ContentPolicy{MaxParentalRating: intPtr(5), IncludeTags: []string{"Kids"}}
	if !EvaluateItemContent(strictPolicy, ItemFacts{Type: "CollectionFolder"}) {
		t.Fatal("organizational folder must stay navigable")
	}

	// AllowTagOrRating: AND vs OR semantics.
	andPolicy := ContentPolicy{MaxParentalRating: intPtr(5), IncludeTags: []string{"Kids"}, AllowTagOrRating: false}
	orPolicy := ContentPolicy{MaxParentalRating: intPtr(5), IncludeTags: []string{"Kids"}, AllowTagOrRating: true}
	rWithKidsTag := ItemFacts{Type: "Movie", NearestOfficialRating: "R", AncestorTags: []string{"kids"}}
	gWithoutTag := ItemFacts{Type: "Movie", NearestOfficialRating: "G"}
	gWithKidsTag := ItemFacts{Type: "Movie", NearestOfficialRating: "G", AncestorTags: []string{"KIDS"}}

	if EvaluateItemContent(andPolicy, rWithKidsTag) || EvaluateItemContent(andPolicy, gWithoutTag) || !EvaluateItemContent(andPolicy, gWithKidsTag) {
		t.Fatal("AND rating+tag policy mismatch")
	}
	if !EvaluateItemContent(orPolicy, rWithKidsTag) || !EvaluateItemContent(orPolicy, gWithoutTag) {
		t.Fatal("OR rating+tag policy mismatch")
	}
	if EvaluateItemContent(orPolicy, ItemFacts{Type: "Movie", NearestOfficialRating: "R"}) {
		t.Fatal("OR rating+tag policy must deny when neither rating nor tag matches")
	}
}

func TestAllowedLibrariesAndCollectionAccess(t *testing.T) {
	if !ValidLibraryIdentifier("lib-1") || ValidLibraryIdentifier("") || ValidLibraryIdentifier(" lib") || ValidLibraryIdentifier("a\nb") {
		t.Fatal("ValidLibraryIdentifier mismatch")
	}

	if !HasLibraryAccess(true, nil, "any-lib") || !HasLibraryAccess(false, []string{"lib-1"}, "lib-1") || HasLibraryAccess(false, []string{"lib-1"}, "lib-2") {
		t.Fatal("HasLibraryAccess mismatch")
	}

	// Bounded by requestedIDs; unrequested enabled folders never leak into result.
	allowed := ResolveAllowedLibraries(false, []string{"lib-1", "lib-secret"}, []string{"lib-1", "lib-2", "lib-1"})
	if !reflect.DeepEqual(allowed, map[string]bool{"lib-1": true}) {
		t.Fatalf("ResolveAllowedLibraries restricted = %v", allowed)
	}
	allowedAll := ResolveAllowedLibraries(true, nil, []string{"lib-a", "lib-b"})
	if !reflect.DeepEqual(allowedAll, map[string]bool{"lib-a": true, "lib-b": true}) {
		t.Fatalf("ResolveAllowedLibraries all = %v", allowedAll)
	}

	if !CanAccessCollection(true, "", false, "owner", nil) {
		t.Fatal("admin should access any collection")
	}
	if !CanAccessCollection(false, "", true, "owner", nil) {
		t.Fatal("public collection should be accessible")
	}
	if !CanAccessCollection(false, "u1", false, "u1", nil) || !CanAccessCollection(false, "u2", false, "u1", []string{"u2"}) {
		t.Fatal("owner or shared user should access collection")
	}
	if CanAccessCollection(false, "u3", false, "u1", []string{"u2"}) || CanAccessCollection(false, "", false, "u1", []string{""}) {
		t.Fatal("unauthorized user must not access private collection")
	}
}

func TestItemPolicySQLParameterizationAndShareability(t *testing.T) {
	if got := SQLString(`a'b\c`); got != `E'a''b\\c'` {
		t.Fatalf("SQLString = %s", got)
	}
	if got := SQLArray([]string{"a'1", `b\2`}); got != `ARRAY[E'a''1',E'b\\2']::text[]` {
		t.Fatalf("SQLArray = %s", got)
	}

	scope := AccessScope{
		All:              false,
		Folders:          []string{"lib-a'\\1"},
		UserID:           "user-'\\1",
		AllowPlaylists:   true,
		AllowCollections: false,
		Policy: ContentPolicy{
			ExcludedSubFolders: []string{"sub-'\\1"},
			MaxParentalRating:  intPtr(7),
			BlockUnratedItems:  []string{"Movie"},
			BlockedTags:        []string{"deny-'\\tag"},
			IncludeTags:        []string{"allow-'\\tag"},
		},
	}

	params := &SQLParameters{Arguments: []any{"seed"}}
	sql1 := ItemPolicySQL(scope, "i", "00000000000000000000000000000030", "false", params)
	for _, secret := range []string{"lib-a", "user-", "sub-", "deny-", "allow-"} {
		if strings.Contains(sql1, secret) {
			t.Fatalf("parameterized ItemPolicySQL leaked %q:\n%s", secret, sql1)
		}
	}
	if len(params.Arguments) != 8 {
		t.Fatalf("expected 8 arguments (1 seed + 7 policy params), got %d", len(params.Arguments))
	}
	// Second call with same SQLParameters reuses placeholders.
	_ = ItemPolicySQL(scope, "policy_owner", "00000000000000000000000000000030", "false", params)
	if len(params.Arguments) != 8 {
		t.Fatalf("expected placeholder reuse, got %d arguments", len(params.Arguments))
	}

	// Shareability flags.
	adminAll := AccessScope{All: true, Administrator: true}
	userAll := AccessScope{All: true, Administrator: false}
	userNoColl := AccessScope{All: true, Administrator: false, NoCollections: true}
	if !HasShareablePolicySQL(adminAll) || HasShareablePolicySQL(userAll) || !HasShareablePolicySQL(userNoColl) {
		t.Fatal("HasShareablePolicySQL mismatch")
	}
	if !HasShareableParameterizedPolicySQL(userAll) || HasShareableParameterizedPolicySQL(scope) {
		t.Fatal("HasShareableParameterizedPolicySQL mismatch")
	}

	// RewriteScopeAliases rewrites all canonical aliases.
	stmt := "SELECT 1 WHERE ORD(child) AND ORD(parent) AND ORD(leaf)"
	rewritten := RewriteScopeAliases(stmt, func(a string) string { return "ORD(" + a + ")" }, func(a string) string { return "SCOPED(" + a + ")" })
	if rewritten != "SELECT 1 WHERE SCOPED(child) AND SCOPED(parent) AND SCOPED(leaf)" {
		t.Fatalf("RewriteScopeAliases = %s", rewritten)
	}
}

func TestSortOrderSQLAndSeriesDisplayOrder(t *testing.T) {
	if !ValidSeriesDisplayOrder("Aired") || !ValidSeriesDisplayOrder("Dvd") || !ValidSeriesDisplayOrder("Absolute") || ValidSeriesDisplayOrder("Production") {
		t.Fatal("ValidSeriesDisplayOrder mismatch")
	}
	if !SeriesDisplayOrderBrowseQuery("series-1", []string{"Episode"}, "IndexNumber,SortName") {
		t.Fatal("expected episode browse query to use display order")
	}
	if SeriesDisplayOrderBrowseQuery("", []string{"Episode"}, "IndexNumber") ||
		SeriesDisplayOrderBrowseQuery("series-1", []string{"Movie"}, "SortName") ||
		SeriesDisplayOrderBrowseQuery("series-1", []string{"Episode"}, "DateCreated") {
		t.Fatal("non-matching query must not trigger display order")
	}

	seq := SeriesDisplayOrderSequenceSQL("r", "s", "e", "n", "id", "DESC")
	if !strings.Contains(seq, "NULLIF(r,2147483647) DESC NULLS LAST") || !strings.HasSuffix(seq, "id DESC") {
		t.Fatalf("SeriesDisplayOrderSequenceSQL = %s", seq)
	}

	// SortName fast path uses C collation on sort_name and id.
	sortNameSQL := BuildItemOrderSQL(OrderSQLSpec{SortBy: "SortName", SortOrder: "ASC"})
	if sortNameSQL != `lower(i.sort_name) COLLATE "C" ASC, i.id COLLATE "C" ASC` {
		t.Fatalf("SortName fast-path SQL = %s", sortNameSQL)
	}
	// DateCreated fast path omits NULLS LAST.
	createdSQL := BuildItemOrderSQL(OrderSQLSpec{SortBy: "DateCreated", SortOrder: "DESC"})
	if createdSQL != "i.created_at DESC, i.id DESC" {
		t.Fatalf("DateCreated fast-path SQL = %s", createdSQL)
	}
	// Personal sort binds userParameter.
	personalSQL := BuildItemOrderSQL(OrderSQLSpec{
		SortBy:        "DatePlayed,PlayCount",
		SortOrder:     "DESC,ASC",
		UserParameter: 4,
	})
	if !strings.Contains(personalSQL, "user_id = $4::text") || !strings.Contains(personalSQL, "play_count") {
		t.Fatalf("personal sort SQL = %s", personalSQL)
	}
	// Display-order fallback wraps IndexNumber.
	displaySQL := BuildItemOrderSQL(OrderSQLSpec{
		SortBy:         "IndexNumber",
		SortOrder:      "ASC",
		DisplayRankSQL: "rank_expr",
	})
	if !strings.HasPrefix(displaySQL, "NULLIF(rank_expr,2147483647) ASC NULLS LAST") || !strings.Contains(displaySQL, "CASE WHEN rank_expr IS NULL THEN i.parent_index_number END") {
		t.Fatalf("display-order SQL = %s", displaySQL)
	}
}

func TestQueryClauseValidators(t *testing.T) {
	types, ok := NormalizeItemTypes([]string{" movie ", "MOVIE", "Episode"})
	if !ok || !reflect.DeepEqual(types, []string{"Movie", "Episode"}) {
		t.Fatalf("NormalizeItemTypes = (%v, %v)", types, ok)
	}
	if _, ok := NormalizeItemTypes([]string{"InvalidType"}); ok {
		t.Fatal("expected invalid item type rejection")
	}
	if media, ok := NormalizeMediaTypes([]string{"video", "Audio"}); !ok || !reflect.DeepEqual(media, []string{"Video", "Audio"}) {
		t.Fatalf("NormalizeMediaTypes = (%v, %v)", media, ok)
	}
	if ext, ok := NormalizeExtendedVideoTypes([]string{"hdr10", "dolbyvision"}); !ok || !reflect.DeepEqual(ext, []string{"Hdr10", "DolbyVision"}) {
		t.Fatalf("NormalizeExtendedVideoTypes = (%v, %v)", ext, ok)
	}
	if kind, ok := NormalizeEntityKind("genres"); !ok || kind != "Genre" {
		t.Fatalf("NormalizeEntityKind = (%q, %v)", kind, ok)
	}
	if _, ok := NormalizeEntityKind("actors"); ok {
		t.Fatal("expected invalid entity kind rejection")
	}

	if !IsCollectionOnlyItemTypes([]string{"Playlist", "BoxSet"}) || IsCollectionOnlyItemTypes([]string{"Playlist", "Movie"}) || IsCollectionOnlyItemTypes(nil) {
		t.Fatal("IsCollectionOnlyItemTypes mismatch")
	}
	if !ItemTypesExcludeCollections([]string{"Movie", "Series"}) || ItemTypesExcludeCollections([]string{"Movie", "BoxSet"}) || ItemTypesExcludeCollections(nil) {
		t.Fatal("ItemTypesExcludeCollections mismatch")
	}

	years, ok := ValidateYears([]int{2024, 2024, 1999})
	if !ok || !reflect.DeepEqual(years, []int{2024, 1999}) {
		t.Fatalf("ValidateYears = (%v, %v)", years, ok)
	}
	if _, ok := ValidateYears([]int{0}); ok {
		t.Fatal("expected year 0 rejection")
	}

	t1 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if !ValidateDateRange(&t1, &t2) || ValidateDateRange(&t2, &t1) {
		t.Fatal("ValidateDateRange ordering mismatch")
	}
	nan := math.NaN()
	goodRating := 7.5
	highRating := 10.5
	if !ValidateCommunityRating(nil) || !ValidateCommunityRating(&goodRating) || ValidateCommunityRating(&nan) || ValidateCommunityRating(&highRating) {
		t.Fatal("ValidateCommunityRating mismatch")
	}

	if !ValidatePositiveIDs([]int64{1, 2}, 4) || ValidatePositiveIDs([]int64{1, 0}, 4) || ValidatePositiveIDs([]int64{1, 2, 3}, 2) {
		t.Fatal("ValidatePositiveIDs mismatch")
	}
	if !ValidateCanonicalDecimalIDs([]string{"1", "42"}, 4) || ValidateCanonicalDecimalIDs([]string{"01"}, 4) || ValidateCanonicalDecimalIDs([]string{"-5"}, 4) {
		t.Fatal("ValidateCanonicalDecimalIDs mismatch")
	}
	if !ValidateQueryIdentifiers([]string{"id-1", "id-2"}, 4) || ValidateQueryIdentifiers([]string{" id-1"}, 4) {
		t.Fatal("ValidateQueryIdentifiers mismatch")
	}
	dedup, ok := DeduplicateItemIDs([]string{"a", "b", "a"}, 10)
	if !ok || !slices.Equal(dedup, []string{"a", "b"}) {
		t.Fatalf("DeduplicateItemIDs = (%v, %v)", dedup, ok)
	}
	if _, ok := DeduplicateItemIDs([]string{"a\x00b"}, 10); ok {
		t.Fatal("expected NUL ID rejection")
	}
}

func TestPolicyEvalConcurrentSafety(t *testing.T) {
	policy := ContentPolicy{
		ExcludedSubFolders: []string{"secret"},
		MaxParentalRating:  intPtr(7),
		BlockedTags:        []string{"blocked"},
		IncludeTags:        []string{"family"},
		AllowTagOrRating:   true,
		BlockUnratedItems:  []string{"Movie"},
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if !EvaluateItemContent(policy, ItemFacts{Type: "Movie", NearestOfficialRating: "PG-13"}) {
					t.Errorf("expected PG-13 movie to be allowed")
					return
				}
				params := &SQLParameters{}
				sql := ItemPolicySQL(AccessScope{All: true, UserID: "u1", Policy: policy}, "i", "coll", "false", params)
				if !strings.Contains(sql, "policy_rating") {
					t.Errorf("missing policy_rating CTE")
					return
				}
				if _, ok := NormalizeItemTypes([]string{"movie", "episode"}); !ok {
					t.Errorf("NormalizeItemTypes failed")
					return
				}
			}
		}()
	}
	wg.Wait()
}
