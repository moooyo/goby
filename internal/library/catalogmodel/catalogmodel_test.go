package catalogmodel

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/moooyo/goby/internal/media"
)

func TestMediaInfoDecodeCacheHitMissCloneAndClear(t *testing.T) {
	original := media.Info{
		ProbeVersion:     media.CurrentProbeVersion,
		FileChangeTimeNs: 123456789,
		Container:        "matroska,webm",
		DurationTicks:    3600 * media.TicksPerSecond,
		Bitrate:          8_000_000,
		Size:             1_000_000_000,
		Streams: []media.Stream{
			{
				Index:     0,
				Codec:     "hevc",
				CodecType: "video",
				Width:     3840,
				Height:    2160,
				DolbyVision: &media.DolbyVisionMetadata{
					Profile:    8,
					Level:      6,
					RPUPresent: true,
					BLPresent:  true,
				},
			},
			{
				Index:       1,
				Codec:       "aac",
				CodecType:   "audio",
				Channels:    6,
				AudioTiming: &media.AudioTiming{Exact: true, SampleCount: 48000},
			},
		},
		Chapters: []media.Chapter{{StartTicks: 0, EndTicks: 1000, Title: "Intro"}},
		EmbeddedMusic: &media.MusicMetadata{
			Version:      1,
			Artists:      []string{"Artist A"},
			AlbumArtists: []string{"Album Artist A"},
			Composers:    []string{"Composer A"},
			Genres:       []string{"Rock"},
			ProviderIDs:  map[string]string{"mb": "123"},
		},
		VideoSeekIndexes: []media.VideoSeekIndex{
			{
				Version: media.VideoSeekIndexVersion,
				Entries: []media.VideoSeekPoint{
					{PTS: 0, Audio: []media.VideoCopySeekAudio{{StreamIndex: 1, PTS: 0}}},
				},
			},
		},
	}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}

	var cache MediaInfoDecodeCache

	// Empty and null payloads return (nil, nil) without changing counters.
	if got, err := cache.Decode(nil); err != nil || got != nil {
		t.Fatalf("nil payload = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := cache.Decode([]byte("null")); err != nil || got != nil {
		t.Fatalf("null payload = (%v, %v), want (nil, nil)", got, err)
	}
	if stats := cache.Stats(); stats != (MediaInfoCacheStats{}) {
		t.Fatalf("empty/null payloads altered stats: %+v", stats)
	}

	// First decode is a miss.
	first, err := cache.Decode(raw)
	if err != nil || first == nil {
		t.Fatalf("first Decode = (%v, %v)", first, err)
	}
	if cache.Hits() != 0 || cache.Misses() != 1 || cache.Len() != 1 {
		t.Fatalf("after first decode: hits=%d misses=%d len=%d", cache.Hits(), cache.Misses(), cache.Len())
	}

	// Mutate every nested pointer, slice, and map in first.
	first.Container = "mutated"
	first.Streams[0].Codec = "mutated"
	first.Streams[0].DolbyVision.Profile = 99
	first.Streams[1].AudioTiming.SampleCount = 1
	first.Chapters[0].Title = "Mutated"
	first.EmbeddedMusic.Artists[0] = "Mutated"
	first.EmbeddedMusic.AlbumArtists[0] = "Mutated"
	first.EmbeddedMusic.Composers[0] = "Mutated"
	first.EmbeddedMusic.Genres[0] = "Mutated"
	first.EmbeddedMusic.ProviderIDs["mb"] = "999"
	first.VideoSeekIndexes[0].Entries[0].PTS = 999
	first.VideoSeekIndexes[0].Entries[0].Audio[0].PTS = 999

	// Second decode is a hit and must be isolated from caller mutations.
	second, err := cache.Decode(raw)
	if err != nil || second == nil {
		t.Fatalf("second Decode = (%v, %v)", second, err)
	}
	if cache.Hits() != 1 || cache.Misses() != 1 || cache.Len() != 1 {
		t.Fatalf("after second decode: hits=%d misses=%d len=%d", cache.Hits(), cache.Misses(), cache.Len())
	}
	if !reflect.DeepEqual(*second, original) {
		t.Fatalf("cached value mutated: got %+v, want %+v", *second, original)
	}

	// Invalid JSON fails cleanly, records a miss, and does not insert.
	if got, err := cache.Decode([]byte(`{"Container":`)); err == nil || got != nil {
		t.Fatalf("invalid JSON = (%v, %v), want error", got, err)
	}
	if cache.Misses() != 2 || cache.Len() != 1 {
		t.Fatalf("invalid JSON altered cache size: misses=%d len=%d", cache.Misses(), cache.Len())
	}

	// Clear resets occupancy and increments Invalidations while retaining Hits/Misses.
	cache.Clear()
	if stats := cache.Stats(); stats != (MediaInfoCacheStats{Entries: 0, Hits: 1, Misses: 2, Invalidations: 1}) {
		t.Fatalf("after clear stats = %+v", stats)
	}
	// Clearing an already-empty cache does not double-count invalidations.
	cache.Clear()
	if cache.Invalidations() != 1 {
		t.Fatalf("empty Clear incremented invalidations to %d", cache.Invalidations())
	}
}

func TestMediaInfoDecodeCacheNilReceiverAndOversizedBypass(t *testing.T) {
	raw := []byte(`{"ProbeVersion":1,"Container":"mp4","Size":42}`)

	var nilCache *MediaInfoDecodeCache
	info, err := nilCache.Decode(raw)
	if err != nil || info == nil || info.Size != 42 {
		t.Fatalf("nil receiver Decode = (%+v, %v)", info, err)
	}
	if nilCache.Len() != 0 || nilCache.Hits() != 0 || nilCache.Misses() != 0 || nilCache.Invalidations() != 0 {
		t.Fatalf("nil receiver returned non-zero metrics")
	}
	nilCache.Clear()
	if stats := nilCache.Stats(); stats != (MediaInfoCacheStats{}) {
		t.Fatalf("nil receiver Stats = %+v", stats)
	}

	// Oversized payloads bypass cache storage but still decode accurately and count as misses.
	tiny := NewMediaInfoDecodeCache(4, 16)
	got, err := tiny.Decode(raw)
	if err != nil || got == nil || got.Size != 42 {
		t.Fatalf("oversized Decode = (%+v, %v)", got, err)
	}
	if tiny.Len() != 0 || tiny.Misses() != 1 || tiny.Hits() != 0 {
		t.Fatalf("oversized payload unexpectedly cached: stats=%+v", tiny.Stats())
	}
}

func TestMediaInfoDecodeCacheClockEvictionPreservesHotEntries(t *testing.T) {
	cache := NewMediaInfoDecodeCache(4, 1024)
	payload := func(i int) []byte {
		return []byte(fmt.Sprintf(`{"ProbeVersion":1,"Container":"mp4","Size":%d}`, i))
	}

	// Fill all 4 slots.
	for i := 1; i <= 4; i++ {
		if _, err := cache.Decode(payload(i)); err != nil {
			t.Fatal(err)
		}
	}
	if cache.Len() != 4 {
		t.Fatalf("Len = %d, want 4", cache.Len())
	}

	// Touch entry 1 so Clock gives it a second chance over cold entry 2.
	if _, err := cache.Decode(payload(1)); err != nil {
		t.Fatal(err)
	}
	hitsBefore := cache.Hits()

	// Insert entry 5; entry 2 (unvisited) should be evicted while hot entry 1 survives.
	if _, err := cache.Decode(payload(5)); err != nil {
		t.Fatal(err)
	}
	if cache.Len() != 4 {
		t.Fatalf("Len after eviction = %d, want 4", cache.Len())
	}

	// Entry 1 should still be a hit.
	if _, err := cache.Decode(payload(1)); err != nil {
		t.Fatal(err)
	}
	if cache.Hits() != hitsBefore+1 {
		t.Fatalf("hot entry 1 was evicted: hits=%d want %d", cache.Hits(), hitsBefore+1)
	}

	// Bounded capacity under heavy churn.
	for i := 10; i < 200; i++ {
		if _, err := cache.Decode(payload(i)); err != nil {
			t.Fatal(err)
		}
	}
	if cache.Len() != 4 {
		t.Fatalf("Len after churn = %d, want 4", cache.Len())
	}
}

func TestMediaInfoDecodeCacheConcurrentSafety(t *testing.T) {
	cache := NewMediaInfoDecodeCache(32, 4096)
	payloads := make([][]byte, 64)
	for i := range payloads {
		payloads[i] = []byte(fmt.Sprintf(`{"ProbeVersion":1,"Container":"mkv","Size":%d,"Streams":[{"Index":0,"Codec":"hevc"}]}`, i+1))
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 250; i++ {
				idx := (worker*7 + i) % len(payloads)
				info, err := cache.Decode(payloads[idx])
				if err != nil || info == nil || info.Size != int64(idx+1) {
					t.Errorf("concurrent Decode mismatch: idx=%d info=%+v err=%v", idx, info, err)
					return
				}
				// Mutate returned clone to verify isolation under concurrency.
				info.Container = "mutated"
				info.Streams[0].Codec = "mutated"
				if i%75 == 0 {
					_ = cache.Stats()
				}
				if worker == 0 && i == 125 {
					cache.Clear()
				}
			}
		}(g)
	}
	wg.Wait()

	stats := cache.Stats()
	if stats.Entries > 32 {
		t.Fatalf("cache exceeded limit 32: %+v", stats)
	}
	if stats.Hits+stats.Misses != 16*250 {
		t.Fatalf("hits+misses = %d, want %d (stats=%+v)", stats.Hits+stats.Misses, 16*250, stats)
	}
}

func TestSearchGrams(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{name: "empty", input: "", want: nil},
		{name: "single ASCII rune", input: "a", want: nil},
		{name: "single CJK rune", input: "影", want: nil},
		{name: "ASCII mixed case", input: "AbCd", want: []string{"ab", "bc", "cd"}},
		{name: "ASCII deduplication", input: "AAAAa", want: []string{"aa"}},
		{name: "CJK bigrams", input: "电影世界", want: []string{"电影", "影世", "世界"}},
		{name: "CJK deduplication", input: "哈哈哈哈", want: []string{"哈哈"}},
		{name: "punctuation and spaces", input: "A-B_C% D", want: []string{"a-", "-b", "b_", "_c", "c%", "% ", " d"}},
		{name: "Latin accented", input: "ÄÖÜ", want: []string{"äö", "öü"}},
		{name: "Turkish dotted I falls back to nil", input: "İstanbul", want: nil},
		{name: "Turkish dotless i falls back to nil", input: "ışık", want: nil},
		{name: "German eszett falls back to nil", input: "Straße", want: nil},
		{name: "long s falls back to nil", input: "ſame", want: nil},
		{name: "Kelvin sign falls back to nil", input: "Kelvin", want: nil},
		{name: "invalid UTF-8 falls back to nil", input: "ab\xffcd", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SearchGrams(tc.input)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SearchGrams(%q) = %#v, want %#v", tc.input, got, tc.want)
			}
		})
	}

	// Verify 32-bigram cap.
	longInput := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJ"
	grams := SearchGrams(longInput)
	if len(grams) != MaxSearchGrams {
		t.Fatalf("len(SearchGrams(long)) = %d, want %d", len(grams), MaxSearchGrams)
	}
}

func TestSearchTermNormalizationAndLikeEscaping(t *testing.T) {
	if got, ok := NormalizeSearchTerm(" \t电影 \n"); !ok || got != "电影" {
		t.Fatalf("NormalizeSearchTerm = (%q, %v), want (%q, true)", got, ok, "电影")
	}
	if _, ok := NormalizeSearchTerm("bad\x00term"); ok {
		t.Fatal("NUL search term should be rejected")
	}
	if _, ok := NormalizeSearchTerm("bad\xffterm"); ok {
		t.Fatal("invalid UTF-8 search term should be rejected")
	}
	if _, ok := NormalizeSearchTerm(strings.Repeat("a", MaxSearchTermBytes+1)); ok {
		t.Fatal("overlong search term should be rejected")
	}
	if got, ok := NormalizeSearchTerm(strings.Repeat("a", MaxSearchTermBytes)); !ok || len(got) != MaxSearchTermBytes {
		t.Fatalf("boundary length term rejected: ok=%v len=%d", ok, len(got))
	}

	if got := EscapeLikeLiteral("plain text"); got != "plain text" {
		t.Fatalf("EscapeLikeLiteral(plain) = %q", got)
	}
	if got := EscapeLikeLiteral(`100%_a\b`); got != `100\%\_a\\b` {
		t.Fatalf("EscapeLikeLiteral(special) = %q", got)
	}
	if got := LikeContainsPattern(`a%b`); got != `%a\%b%` {
		t.Fatalf("LikeContainsPattern = %q", got)
	}
	if got := LikePrefixPattern(`a_b`); got != `a\_b%` {
		t.Fatalf("LikePrefixPattern = %q", got)
	}
}

func TestSortFoldMatchesUnicodeToLowerAndASCIIFastPath(t *testing.T) {
	// ASCII fast path: lowercase, mixed case, symbols, empty.
	for _, s := range []string{"", "already lower 123!", "Mixed Case ASCII 99", "Z-A_0"} {
		if got, want := SortFold(s), strings.ToLower(s); got != want {
			t.Fatalf("SortFold(%q) = %q, want %q", s, got, want)
		}
	}

	// Exhaustive Unicode parity across all CaseRanges matching PostgreSQL goby_sort_fold.
	var source strings.Builder
	for _, entry := range unicode.CaseRanges {
		for r := rune(entry.Lo); r <= rune(entry.Hi); r++ {
			if unicode.ToLower(r) != r {
				source.WriteRune(r)
			}
		}
	}
	allUpper := source.String()
	if got, want := SortFold(allUpper), strings.ToLower(allUpper); got != want {
		t.Fatalf("SortFold Unicode CaseRanges mismatch")
	}
}

func TestGeneratedSortNameMatchesSQLContract(t *testing.T) {
	for _, tc := range []struct {
		name  string
		words []string
		want  string
	}{
		{"Ä Σ THE", nil, "ä σ the"},
		{"Ä Amber", []string{"ä"}, "amber"},
		{"Σ Amber", []string{"σ"}, "amber"},
		{"THE" + string(rune(0x00A0)) + "Amber", []string{"the"}, "amber"},
		{"Theatre", []string{"the"}, "theatre"},
		{"The", []string{"the"}, "the"},
		{"The   ", []string{"the"}, "the   "},
		{"The The Amber", []string{"the"}, "the amber"},
		{"  The Amber  ", nil, "  the amber  "},
		{"  The Amber  ", []string{"the"}, "amber"},
		{"[x] Amber", []string{"[x]"}, "amber"},
		{"An Episode", []string{"the", "a", "an"}, "episode"},
		{"Empty word ignored", []string{"", "empty"}, "word ignored"},
	} {
		if got := GeneratedSortName(tc.name, tc.words...); got != tc.want {
			t.Fatalf("GeneratedSortName(%q, %v) = %q, want %q", tc.name, tc.words, got, tc.want)
		}
	}

	for _, tc := range []struct {
		name  string
		words []string
		want  string
	}{
		{"The Trailer", nil, "The Trailer"},
		{"the trailer", nil, "the trailer"},
		{"THE Ä Trailer", []string{"the"}, "Ä Trailer"},
		{"Ä Amber", []string{"ä"}, "Amber"},
		{"The Trailer", []string{"unmatched"}, "The Trailer"},
	} {
		if got := GeneratedSortNamePreservingCase(tc.name, tc.words...); got != tc.want {
			t.Fatalf("GeneratedSortNamePreservingCase(%q, %v) = %q, want %q", tc.name, tc.words, got, tc.want)
		}
	}
}

func TestNormalizeSortSpec(t *testing.T) {
	by, order, ok := NormalizeSortSpec("", "")
	if !ok || by != "SortName" || order != "ASC" {
		t.Fatalf("default NormalizeSortSpec = (%q, %q, %v)", by, order, ok)
	}

	by, order, ok = NormalizeSortSpec(" datecreated , name ", " descending , ascending ")
	if !ok || by != "DateCreated,Name" || order != "DESC,ASC" {
		t.Fatalf("multi NormalizeSortSpec = (%q, %q, %v)", by, order, ok)
	}
	if SortUsesUserData(by) {
		t.Fatalf("SortUsesUserData(%q) = true, want false", by)
	}
	if !SortUsesUserData("DatePlayed,SortName") || !SortUsesUserData("PlayCount") {
		t.Fatal("SortUsesUserData failed to detect DatePlayed/PlayCount")
	}

	// Reject unknown, duplicate, too many fields, mismatched direction count, or invalid direction.
	for _, bad := range []struct{ by, order string }{
		{"UnknownField", "ASC"},
		{"Name,name", "ASC"},
		{"SortName,Name,DateCreated,IndexNumber,ProductionYear,PremiereDate,DatePlayed,PlayCount,Runtime", "ASC"},
		{"Name,DateCreated", "ASC,DESC,ASC"},
		{"Name", "SIDEWAYS"},
	} {
		if _, _, ok := NormalizeSortSpec(bad.by, bad.order); ok {
			t.Fatalf("NormalizeSortSpec(%q, %q) unexpectedly succeeded", bad.by, bad.order)
		}
	}
}
