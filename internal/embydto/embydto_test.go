package embydto

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseCredentialsAndAuthorizationHeader(t *testing.T) {
	// MediaBrowser & Emby scheme headers, quoted and unquoted attributes.
	req := httptest.NewRequest(http.MethodGet, "/emby/Items?api_key=tok-1&X-Emby-Client-Version=1.2.3", nil)
	req.Header.Set("Authorization", `MediaBrowser Client="WebApp", Device="Browser", DeviceId="dev-1", Token="tok-1"`)
	creds, err := ParseCredentials(req)
	if err != nil {
		t.Fatalf("ParseCredentials: %v", err)
	}
	if creds.Token != "tok-1" || creds.Client.Name != "WebApp" || creds.Client.Device != "Browser" ||
		creds.Client.DeviceID != "dev-1" || creds.Client.Version != "1.2.3" {
		t.Fatalf("unexpected credentials: %+v", creds)
	}

	// Emby scheme with unquoted attributes and X-MediaBrowser-Token header.
	req2 := httptest.NewRequest(http.MethodGet, "/emby/Items", nil)
	req2.Header.Set("X-Emby-Authorization", `Emby Client=AppleTV, DeviceId=tv-9, Version=4.9`)
	req2.Header.Set("X-MediaBrowser-Token", "tok-2")
	creds2, err := ParseCredentials(req2)
	if err != nil {
		t.Fatalf("ParseCredentials Emby scheme: %v", err)
	}
	if creds2.Token != "tok-2" || creds2.Client.Name != "AppleTV" || creds2.Client.DeviceID != "tv-9" || creds2.Client.Version != "4.9" {
		t.Fatalf("unexpected credentials2: %+v", creds2)
	}

	// Conflicting tokens rejected.
	reqConflict := httptest.NewRequest(http.MethodGet, "/emby/Items?api_key=tok-b", nil)
	reqConflict.Header.Set("X-Emby-Token", "tok-a")
	if _, err := ParseCredentials(reqConflict); err == nil {
		t.Fatal("expected error for conflicting tokens")
	}

	// Conflicting client attributes rejected.
	reqAttrConflict := httptest.NewRequest(http.MethodGet, "/emby/Items?X-Emby-Device-Id=other", nil)
	reqAttrConflict.Header.Set("Authorization", `MediaBrowser DeviceId="dev-1"`)
	if _, err := ParseCredentials(reqAttrConflict); err == nil {
		t.Fatal("expected error for conflicting device IDs")
	}

	// Unsupported scheme and malformed headers rejected.
	for _, bad := range []string{
		`Bearer secret`,
		`MediaBrowser Client`,
		`MediaBrowser Client="unterminated`,
		`MediaBrowser Client="a" Device="b"`,
		`MediaBrowser Client="a", Client="b"`,
	} {
		if _, err := ParseAuthorizationHeader(bad); err == nil {
			t.Fatalf("ParseAuthorizationHeader(%q) succeeded, want error", bad)
		}
	}

	// NUL byte in query credential rejected.
	reqNul := httptest.NewRequest(http.MethodGet, "/emby/Items?api_key=a%00b", nil)
	if _, err := ParseCredentials(reqNul); err == nil {
		t.Fatal("expected error for NUL byte in api_key")
	}
}

func TestBusinessQueryAndLanguageHints(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/emby/Users/Query?api_key=t1&X-Emby-Client=Web&X-Emby-Language=zh-CN&Limit=50&IsHidden=false", nil)
	values, err := BusinessQuery(req, 256)
	if err != nil {
		t.Fatalf("BusinessQuery: %v", err)
	}
	if values.Get("Limit") != "50" || values.Get("IsHidden") != "false" {
		t.Fatalf("business parameters lost: %v", values)
	}
	for _, stripped := range []string{"api_key", "X-Emby-Client", "X-Emby-Language"} {
		if _, exists := values[stripped]; exists {
			t.Fatalf("transport param %q was not stripped", stripped)
		}
	}

	// Duplicate case-variant X-Emby-Language rejected.
	badLang := httptest.NewRequest(http.MethodGet, "/emby/Users/Query?X-Emby-Language=en&x-emby-language=en", nil)
	if _, err := BusinessQuery(badLang, 256); err == nil {
		t.Fatal("expected error for duplicate X-Emby-Language")
	}

	// Oversized device field rejected.
	longDev := httptest.NewRequest(http.MethodGet, "/emby/Users/Query?X-Emby-Device-Id="+strings.Repeat("x", 33), nil)
	if _, err := BusinessQuery(longDev, 32); err == nil {
		t.Fatal("expected error for oversized device ID")
	}

	if ValidLanguageHint(" en-US ") || ValidLanguageHint("en\nUS") || ValidLanguageHint(strings.Repeat("a", 257)) {
		t.Fatal("invalid language hints should fail")
	}
	if !ValidLanguageHint("en-US") || !ValidLanguageHint("") {
		t.Fatal("valid language hints should pass")
	}
}

func TestQueryValuesEntitiesPaginationSortAndFilters(t *testing.T) {
	gotCSV := QueryValues([]string{"Overview, Genres ", " ,Studios", ""})
	if !reflect.DeepEqual(gotCSV, []string{"Overview", "Genres", "Studios"}) {
		t.Fatalf("QueryValues = %v", gotCSV)
	}
	if !HasField(gotCSV, "genres") || HasField(gotCSV, "Missing") {
		t.Fatal("HasField mismatch")
	}

	gotNames := EntityNameValues([]string{"Sci-Fi|Action", " Drama | "})
	if !reflect.DeepEqual(gotNames, []string{"Sci-Fi", "Action", "Drama"}) {
		t.Fatalf("EntityNameValues = %v", gotNames)
	}

	ids, ok := EntityIDValues([]string{"1|2, 3", "42"})
	if !ok || !reflect.DeepEqual(ids, []int64{1, 2, 3, 42}) {
		t.Fatalf("EntityIDValues = (%v, %v)", ids, ok)
	}
	for _, bad := range [][]string{{"0"}, {"-5"}, {"1,abc"}, {"1|"}} {
		if _, ok := EntityIDValues(bad); ok {
			t.Fatalf("EntityIDValues(%v) succeeded, want false", bad)
		}
	}

	// Pagination
	start, limit, ok := ParsePagination(url.Values{"StartIndex": {"20"}, "Limit": {"5000"}}, 100, 1000)
	if !ok || start != 20 || limit != 1000 {
		t.Fatalf("ParsePagination = (%d, %d, %v), want (20, 1000, true)", start, limit, ok)
	}
	if _, _, ok := ParsePagination(url.Values{"StartIndex": {"-1"}}, 100, 1000); ok {
		t.Fatal("negative StartIndex should fail")
	}
	if _, _, ok := ParsePagination(url.Values{"Limit": {"abc"}}, 100, 1000); ok {
		t.Fatal("non-numeric Limit should fail")
	}

	// SortOrder
	if desc, ok := ParseSortOrder("Descending"); !ok || !desc {
		t.Fatalf("ParseSortOrder(Descending) = (%v, %v)", desc, ok)
	}
	if desc, ok := ParseSortOrder("ascending"); !ok || desc {
		t.Fatalf("ParseSortOrder(ascending) = (%v, %v)", desc, ok)
	}
	if _, ok := ParseSortOrder("DESC"); ok {
		t.Fatal("strict ParseSortOrder should reject DESC")
	}
	if desc, ok := ParseSortOrderFlexible("DESC"); !ok || !desc {
		t.Fatalf("ParseSortOrderFlexible(DESC) = (%v, %v)", desc, ok)
	}
	if desc, ok := ParseSortOrderFlexible(""); !ok || desc {
		t.Fatalf("ParseSortOrderFlexible(empty) = (%v, %v)", desc, ok)
	}

	// Filters
	filters, err := ParseFilters([]string{"IsPlayed,IsFavorite", "IsResumable,Likes,IsFolder"}, UserDataFilters{})
	if err != nil {
		t.Fatalf("ParseFilters valid: %v", err)
	}
	if filters.IsPlayed == nil || !*filters.IsPlayed ||
		filters.IsFavorite == nil || !*filters.IsFavorite ||
		filters.Likes == nil || !*filters.Likes ||
		filters.IsFolder == nil || !*filters.IsFolder ||
		!filters.Resumable {
		t.Fatalf("unexpected parsed filters: %+v", filters)
	}
	if _, err := ParseFilters([]string{"IsPlayed,"}, UserDataFilters{}); !errors.Is(err, ErrEmptyFilter) {
		t.Fatalf("empty filter err = %v, want ErrEmptyFilter", err)
	}
	if _, err := ParseFilters([]string{"UnknownFilter"}, UserDataFilters{}); !errors.Is(err, ErrUnsupportedFilter) {
		t.Fatalf("unsupported filter err = %v, want ErrUnsupportedFilter", err)
	}
	if _, err := ParseFilters([]string{"IsPlayed,IsUnplayed"}, UserDataFilters{}); !errors.Is(err, ErrConflictingFilter) {
		t.Fatalf("conflicting filter err = %v, want ErrConflictingFilter", err)
	}
}

func TestParseNavigationFiltersAndUserQuery(t *testing.T) {
	raw := "excludeitemtypes=BoxSet,Folder&years=2024,2025&minpremieredate=2020-01-01T00:00:00Z&maxpremieredate=2026-12-31T23:59:59Z&mincommunityrating=7.5&ishd=true&extendedvideotypes=HDR10,DolbyVision&namestartswith=A"
	nav, err := ParseNavigationFilters(raw)
	if err != nil {
		t.Fatalf("ParseNavigationFilters: %v", err)
	}
	if !nav.HasAny() {
		t.Fatal("expected HasAny() == true")
	}
	if !reflect.DeepEqual(nav.ExcludeItemTypes, []string{"BoxSet", "Folder"}) ||
		!reflect.DeepEqual(nav.Years, []int{2024, 2025}) ||
		!reflect.DeepEqual(nav.ExtendedVideoTypes, []string{"HDR10", "DolbyVision"}) ||
		nav.MinCommunityRating == nil || *nav.MinCommunityRating != 7.5 ||
		nav.IsHD == nil || !*nav.IsHD || nav.NameStartsWith != "A" {
		t.Fatalf("unexpected nav filters: %+v", nav)
	}

	emptyNav, err := ParseNavigationFilters("Limit=10")
	if err != nil || emptyNav.HasAny() {
		t.Fatalf("expected empty nav filters, got (%+v, %v)", emptyNav, err)
	}

	for _, bad := range []string{
		"Years=2020&years=2021",
		"Years=0",
		"Years=10000",
		"ExtendedVideoTypes=InvalidHDR",
		"MinPremiereDate=2026-01-01T00:00:00Z&MaxPremiereDate=2025-01-01T00:00:00Z",
		"MinCommunityRating=10.5",
		"MinCommunityRating=NaN",
		"IsHD=notabool",
		"ExcludeItemTypes=Movie,",
	} {
		if _, err := ParseNavigationFilters(bad); err == nil {
			t.Fatalf("ParseNavigationFilters(%q) succeeded, want error", bad)
		}
	}

	uq, err := ParseUserQueryValues(url.Values{
		"isHidden":                {"true"},
		"StartIndex":              {"5"},
		"Limit":                   {"500"},
		"SortOrder":               {"Descending"},
		"NameStartsWithOrGreater": {"M"},
	}, 100, 200)
	if err != nil {
		t.Fatalf("ParseUserQueryValues: %v", err)
	}
	if uq.IsHidden == nil || !*uq.IsHidden || uq.StartIndex != 5 || uq.Limit != 200 || !uq.Descending || uq.NameStartsWithOrGreater != "M" {
		t.Fatalf("unexpected user query: %+v", uq)
	}
	if _, err := ParseUserQueryValues(url.Values{"Unknown": {"1"}}, 100, 200); err == nil {
		t.Fatal("unknown user query key should fail")
	}
}

func TestItemProjectionNormalizationAndSwitches(t *testing.T) {
	normalized, changed, ok := NormalizeItemProjectionQuery("fields=Overview&fields=Path&enableimages=false&imagetypelimit=4&SortBy=SortName")
	if !ok || !changed {
		t.Fatalf("NormalizeItemProjectionQuery = (%q, %v, %v)", normalized, changed, ok)
	}
	parsed, err := url.ParseQuery(normalized)
	if err != nil {
		t.Fatalf("ParseQuery(normalized): %v", err)
	}
	if parsed.Get("Fields") != "Overview,Path" || parsed.Get("EnableImages") != "false" || parsed.Get("ImageTypeLimit") != "4" || parsed.Get("SortBy") != "SortName" {
		t.Fatalf("unexpected normalized values: %v", parsed)
	}

	// Conflicting case aliases rejected.
	if _, _, ok := NormalizeItemProjectionQuery("Fields=Overview&fields=Path"); ok {
		t.Fatal("conflicting Fields case aliases should fail")
	}
	// Invalid field characters rejected.
	if _, _, ok := NormalizeItemProjectionQuery("Fields=Bad-Field"); ok {
		t.Fatal("invalid projection field name should fail")
	}

	req := httptest.NewRequest(http.MethodGet, "/emby/Items?Fields=Overview,PrimaryImageAspectRatio&ExcludeFields=Overview,Chapters&EnableImages=false&EnableUserData=false&api_key=tok", nil)
	p := ParseItemPresentation(req)
	if p.DeliveryToken != "tok" || p.EnableImages || p.EnableUserData {
		t.Fatalf("unexpected presentation: %+v", p)
	}
	item := map[string]any{
		"Id":                "item-1",
		"Name":              "Movie",
		"Overview":          "Summary",
		"ImageTags":         map[string]string{"Primary": "t1"},
		"BackdropImageTags": []string{"b1"},
		"UserData":          map[string]any{"Played": true},
		"MediaSources": []map[string]any{
			{"Id": "s1", "Chapters": []any{}, "Path": "/m.mkv"},
		},
	}
	p.ApplySwitches(item)
	if item["Id"] != "item-1" || item["Name"] != "Movie" {
		t.Fatal("core identity fields must never be removed")
	}
	for _, removed := range []string{"Overview", "ImageTags", "BackdropImageTags", "UserData"} {
		if _, exists := item[removed]; exists {
			t.Fatalf("field %q should have been removed", removed)
		}
	}
	sources := item["MediaSources"].([]map[string]any)
	if _, exists := sources[0]["Chapters"]; exists {
		t.Fatal("excluded nested Chapters should have been removed")
	}
	if sources[0]["Path"] != "/m.mkv" {
		t.Fatal("non-excluded nested Path should be retained")
	}
}

func TestUserDataImageTagsUserConfigAndTicksDTOs(t *testing.T) {
	playedAt := time.Date(2026, 12, 9, 10, 30, 0, 0, time.FixedZone("UTC+8", 8*3600))
	unplayed := 3
	rating := 8.5
	likes := true
	ud := BuildUserDataDTO(UserData{
		ItemID:                "item-1",
		PlaybackPositionTicks: 120 * TicksPerSecond,
		PlayCount:             2,
		IsFavorite:            true,
		Played:                true,
		LastPlayedDate:        &playedAt,
		UnplayedItemCount:     &unplayed,
		Rating:                &rating,
		Likes:                 &likes,
		HideFromResume:        true,
	}, true)
	if ud["ItemId"] != "item-1" || ud["PlaybackPositionTicks"] != int64(120*TicksPerSecond) ||
		ud["PlayCount"] != 2 || ud["IsFavorite"] != true || ud["Played"] != true ||
		ud["UnplayedItemCount"] != 3 || ud["Rating"] != 8.5 || ud["Likes"] != true || ud["HideFromResume"] != true {
		t.Fatalf("unexpected UserDataDTO: %+v", ud)
	}
	if gotTime := ud["LastPlayedDate"].(time.Time); gotTime.Location() != time.UTC || !gotTime.Equal(playedAt) {
		t.Fatalf("LastPlayedDate should be UTC: %v", gotTime)
	}

	// ImageTags + AspectRatio
	tags, backdrops, ratio := BuildImageTags([]ImageInfo{
		{ImageType: "Primary", Tag: "p1", Width: 1920, Height: 1080},
		{ImageType: "Primary", Tag: "p2", Width: 100, Height: 100},
		{ImageType: "Backdrop", Tag: "b1"},
		{ImageType: "Backdrop", Tag: "b2"},
		{ImageType: "Logo", Tag: "l1"},
	}, 1, map[string]bool{"primary": true, "backdrop": true})
	if tags["Primary"] != "p1" || len(tags) != 1 || !reflect.DeepEqual(backdrops, []string{"b1"}) {
		t.Fatalf("BuildImageTags = (%v, %v)", tags, backdrops)
	}
	if ratio == nil || *ratio != float64(1920)/float64(1080) {
		t.Fatalf("unexpected primary aspect ratio: %v", ratio)
	}

	// UserConfiguration projection
	cfg := ProjectUserConfiguration(json.RawMessage(`{"IntroSkipMode":"AutoSkip","OrderedViews":["v1","v2"],"ResumeRewindSeconds":15,"SubtitleMode":"Always","HidePlayedInLatest":false}`))
	if cfg.IntroSkipMode != "AutoSkip" || !reflect.DeepEqual(cfg.OrderedViews, []string{"v1", "v2"}) ||
		cfg.ResumeRewindSeconds != 15 || cfg.SubtitleMode != "Always" || cfg.HidePlayedInLatest {
		t.Fatalf("unexpected projected UserConfiguration: %+v", cfg)
	}
	// Unpaired UTF-16 surrogate falls back cleanly to defaults.
	badCfg := ProjectUserConfiguration(json.RawMessage(`{"OrderedViews":["\ud800"]}`))
	if !reflect.DeepEqual(badCfg, DefaultUserConfiguration()) {
		t.Fatalf("malformed surrogate should fall back to default: %+v", badCfg)
	}

	// Ticks & ISO8601 helpers
	if DurationToTicks(1500*time.Millisecond) != 15_000_000 {
		t.Fatal("DurationToTicks mismatch")
	}
	if TicksToDuration(15_000_000) != 1500*time.Millisecond {
		t.Fatal("TicksToDuration mismatch")
	}
	if got := FormatTicksSeconds(15_000_000); got != "1.5" {
		t.Fatalf("FormatTicksSeconds(15000000) = %q, want 1.5", got)
	}
	if got := FormatTicksSeconds(20_000_000); got != "2" {
		t.Fatalf("FormatTicksSeconds(20000000) = %q, want 2", got)
	}
	if got := FormatISO8601UTC(playedAt); got != "2026-12-09T02:30:00Z" {
		t.Fatalf("FormatISO8601UTC = %q", got)
	}
	parsedDate, err := ParseISO8601Date("2026-12-09T02:30:00Z")
	if err != nil || !parsedDate.Equal(playedAt) {
		t.Fatalf("ParseISO8601Date = (%v, %v)", parsedDate, err)
	}
	if _, err := ParseISO8601Date("0000-01-01T00:00:00Z"); !errors.Is(err, ErrInvalidDate) {
		t.Fatalf("year 0 should fail with ErrInvalidDate, got %v", err)
	}
}
