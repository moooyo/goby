package nfoparse

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
)

func intPtr(v int) *int { return &v }

func encodeUTF16(text string, order binary.ByteOrder) []byte {
	var buf bytes.Buffer
	if order == binary.LittleEndian {
		buf.Write([]byte{0xff, 0xfe})
	} else {
		buf.Write([]byte{0xfe, 0xff})
	}
	for _, r := range text {
		for _, unit := range utf16.Encode([]rune{r}) {
			var b [2]byte
			order.PutUint16(b[:], unit)
			buf.Write(b[:])
		}
	}
	return buf.Bytes()
}

func TestParseAllSupportedRootsAndTypedModels(t *testing.T) {
	movieXML, err := xml.Marshal(MovieNFO{
		Title:         "  The Harbor  ",
		SortTitle:     "Harbor, The",
		OriginalTitle: "Le Port",
		Plot:          "A quiet coastal story.",
		MPAA:          "PG-13",
		Year:          "2022",
		Premiered:     "2022-05-14",
		Rating:        "8.5",
		IMDbID:        "tt1234567",
		TMDBID:        "99999",
		UniqueIDs: []UniqueIDNFO{
			{Type: "tmdb", Value: "4242"},
			{Type: "MusicBrainz", Value: "mb-1"},
			{Type: "default", Value: "ignored"},
		},
		Genres:    []string{"Drama", "Drama", "Mystery"},
		Tags:      []string{"noir", "coastal"},
		Studios:   []string{"North Bay"},
		Actors:    []ActorNFO{{Name: "Alice", Role: "Captain", Order: "0"}},
		Directors: []string{"Bob"},
		Writers:   []string{"Carol"},
		Credits:   []string{"Dave"},
	})
	if err != nil {
		t.Fatalf("marshal MovieNFO: %v", err)
	}
	doc, err := Parse(bytes.NewReader(movieXML))
	if err != nil {
		t.Fatalf("Parse movie: %v", err)
	}
	if doc.Kind != KindMovie || doc.Name != "The Harbor" || doc.SortName != "Harbor, The" || doc.OriginalTitle != "Le Port" {
		t.Fatalf("unexpected movie identity: %+v", doc)
	}
	if doc.ProductionYear == nil || *doc.ProductionYear != 2022 {
		t.Fatalf("ProductionYear = %v, want 2022", doc.ProductionYear)
	}
	if doc.CommunityRating == nil || *doc.CommunityRating != 8.5 {
		t.Fatalf("CommunityRating = %v, want 8.5", doc.CommunityRating)
	}
	if doc.PremiereDate == nil || !doc.PremiereDate.Equal(time.Date(2022, 5, 14, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("PremiereDate = %v", doc.PremiereDate)
	}
	if doc.ProviderIDs["Imdb"] != "tt1234567" || doc.ProviderIDs["Tmdb"] != "4242" || doc.ProviderIDs["MusicBrainz"] != "mb-1" {
		t.Fatalf("ProviderIDs = %+v", doc.ProviderIDs)
	}
	if !slices.Equal(doc.Genres, []string{"Drama", "Mystery"}) {
		t.Fatalf("Genres = %v", doc.Genres)
	}
	if len(doc.People) != 4 || doc.People[0].Type != "Actor" || doc.People[0].SortOrder == nil || *doc.People[0].SortOrder != 0 ||
		doc.People[1].Type != "Director" || doc.People[2].Type != "Writer" || doc.People[3].Type != "Writer" {
		t.Fatalf("People = %+v", doc.People)
	}

	tvXML, err := xml.Marshal(TVShowNFO{
		Title:     "Glass Harbor",
		Status:    "continuing",
		Year:      "2019",
		Aired:     "2019-09-01T12:30:00+02:00",
		EndDate:   "2023-03-01",
		TVDBID:    "5555",
		UniqueIDs: []UniqueIDNFO{{Type: "tmdb-tv", Value: "888"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	tvDoc, err := Parse(bytes.NewReader(tvXML))
	if err != nil {
		t.Fatalf("Parse tvshow: %v", err)
	}
	if tvDoc.Kind != KindTVShow || tvDoc.Status == nil || *tvDoc.Status != "Continuing" ||
		tvDoc.ProviderIDs["Tmdb"] != "888" || tvDoc.ProviderIDs["Tvdb"] != "5555" ||
		tvDoc.PremiereDate == nil || tvDoc.PremiereDate.Location() != time.UTC || tvDoc.PremiereDate.Hour() != 10 {
		t.Fatalf("unexpected tvshow: %+v", tvDoc)
	}

	seasonXML, _ := xml.Marshal(SeasonNFO{Title: "Season 2", Season: "2"})
	seasonDoc, err := Parse(bytes.NewReader(seasonXML))
	if err != nil || seasonDoc.Kind != KindSeason || seasonDoc.IndexNumber == nil || *seasonDoc.IndexNumber != 2 {
		t.Fatalf("Parse season: %+v, err=%v", seasonDoc, err)
	}

	epXML, _ := xml.Marshal(EpisodeNFO{
		Title:          "Special",
		Season:         "0",
		Episode:        "1",
		DisplaySeason:  "2",
		DisplayEpisode: "4",
	})
	epDoc, err := Parse(bytes.NewReader(epXML))
	if err != nil || epDoc.Kind != KindEpisode || *epDoc.ParentIndexNumber != 0 || *epDoc.IndexNumber != 1 ||
		*epDoc.AirsBeforeSeasonNumber != 2 || *epDoc.AirsBeforeEpisodeNumber != 4 {
		t.Fatalf("Parse episode: %+v, err=%v", epDoc, err)
	}

	albumXML, _ := xml.Marshal(AlbumNFO{Name: "Kind of Blue", Year: "1959"})
	albumDoc, err := Parse(bytes.NewReader(albumXML))
	if err != nil || albumDoc.Kind != KindAlbum || albumDoc.Name != "Kind of Blue" {
		t.Fatalf("Parse album: %+v, err=%v", albumDoc, err)
	}

	artistXML, _ := xml.Marshal(ArtistNFO{Name: "Miles Davis", Genres: []string{"Jazz"}})
	artistDoc, err := Parse(bytes.NewReader(artistXML))
	if err != nil || artistDoc.Kind != KindArtist || artistDoc.Name != "Miles Davis" {
		t.Fatalf("Parse artist: %+v, err=%v", artistDoc, err)
	}

	mvXML, _ := xml.Marshal(MusicVideoNFO{Title: "Live", Album: "Tour", Artists: []string{"Band A", "Band A", "Band B"}})
	mvDoc, err := ParseMusicVideo(bytes.NewReader(mvXML))
	if err != nil || mvDoc.Kind != KindMusicVideo || mvDoc.Album != "Tour" || !slices.Equal(mvDoc.Artists, []string{"Band A", "Band B"}) {
		t.Fatalf("ParseMusicVideo: %+v, err=%v", mvDoc, err)
	}
}

func TestParseUTF8BOMAndUTF16Encodings(t *testing.T) {
	xmlText := `<?xml version="1.0" encoding="UTF-16"?><movie><title>你好世界</title></movie>`
	for name, data := range map[string][]byte{
		"utf8-bom": append([]byte{0xef, 0xbb, 0xbf}, []byte(`<?xml version="1.0" encoding="UTF-8"?><movie><title>你好世界</title></movie>`)...),
		"utf16le":  encodeUTF16(xmlText, binary.LittleEndian),
		"utf16be":  encodeUTF16(xmlText, binary.BigEndian),
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := Parse(bytes.NewReader(data))
			if err != nil || doc.Name != "你好世界" {
				t.Fatalf("Parse %s = (%+v, %v)", name, doc, err)
			}
		})
	}

	// Mismatched declaration encoding must fail.
	badDecl := encodeUTF16(`<?xml version="1.0" encoding="UTF-8"?><movie><title>Bad</title></movie>`, binary.LittleEndian)
	if _, err := Parse(bytes.NewReader(badDecl)); err == nil {
		t.Fatal("expected UTF-16 input with UTF-8 declaration to fail")
	}
	// Truncated UTF-16 code unit and invalid UTF-8 must fail.
	if _, _, err := DecodeUTF8Bytes([]byte{0xff, 0xfe, 0x3c}); err == nil {
		t.Fatal("expected truncated UTF-16 to fail")
	}
	if _, _, err := DecodeUTF8Bytes([]byte{0xff, 0xfe, 0x00, 0xd8}); err == nil {
		t.Fatal("expected unpaired surrogate to fail")
	}
	if _, _, err := DecodeUTF8Bytes([]byte{0x80, 0x81}); err == nil {
		t.Fatal("expected invalid UTF-8 to fail")
	}
}

func TestParseSecurityAndValidationRejections(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"doctype", `<!DOCTYPE movie><movie><title>X</title></movie>`},
		{"namespaced root", `<m:movie xmlns:m="urn:x"><title>X</title></m:movie>`},
		{"unsupported root", `<musicvideo><title>X</title></musicvideo>`},
		{"duplicate attr", `<movie><uniqueid type="imdb" type="tmdb">1</uniqueid></movie>`},
		{"conflicting scalar", `<movie><title>A</title><title>B</title></movie>`},
		{"nested scalar", `<movie><title><b>A</b></title></movie>`},
		{"bad year", `<movie><year>0</year></movie>`},
		{"bad rating", `<movie><rating>10.1</rating></movie>`},
		{"signed rating", `<movie><rating>+5.0</rating></movie>`},
		{"bad status", `<tvshow><status>Hiatus</status></tvshow>`},
		{"bad date syntax", `<movie><premiered>2022-05-14T1:00:00Z</premiered></movie>`},
		{"bad date tz", `<movie><premiered>2022-05-14T10:00:00+25:00</premiered></movie>`},
		{"actor missing name", `<movie><actor><role>Lead</role></actor></movie>`},
		{"extra root", `<movie><title>A</title></movie><movie><title>B</title></movie>`},
		{"text outside root", `hello<movie><title>A</title></movie>`},
		{"oversized title", `<movie><title>` + strings.Repeat("a", MaxNameBytes+1) + `</title></movie>`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(strings.NewReader(tc.body)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
	if _, err := Parse(nil); err == nil {
		t.Fatal("expected nil reader to fail")
	}
	if _, err := Parse(bytes.NewReader(bytes.Repeat([]byte(" "), MaxNFOBytes+1))); err == nil {
		t.Fatal("expected oversized NFO to fail")
	}
}

func TestParseEpisodePairAndRejectionCases(t *testing.T) {
	pair := EpisodePair{Season: 1, First: 3, Last: 4}
	validPair := `<episodedetails><title>Part One</title><plot>First plot.</plot><season>1</season><episode>3</episode><mpaa>TV-14</mpaa><tag>arc</tag></episodedetails>
<episodedetails><title>Part Two</title><plot>Second plot.</plot><season>1</season><episode>4</episode><mpaa>TV-14</mpaa><tag>arc</tag></episodedetails>`

	doc, merged, err := ParseEpisode(strings.NewReader(validPair), pair)
	if err != nil || !merged {
		t.Fatalf("ParseEpisode pair = (%+v, merged=%v, err=%v)", doc, merged, err)
	}
	if doc.Name != "Part One,  Part Two" || doc.Overview != "First plot.\n\nSecond plot." {
		t.Fatalf("merged text = (%q, %q)", doc.Name, doc.Overview)
	}

	single := `<episodedetails><title>Solo</title><season>1</season><episode>3</episode></episodedetails>`
	doc, merged, err = ParseEpisode(strings.NewReader(single), pair)
	if err != nil || merged || doc.Name != "Solo" {
		t.Fatalf("ParseEpisode single = (%+v, merged=%v, err=%v)", doc, merged, err)
	}

	// Conflicting rating must fail.
	conflictRating := strings.Replace(validPair, "<mpaa>TV-14</mpaa>", "<mpaa>TV-MA</mpaa>", 1)
	if _, _, err := ParseEpisode(strings.NewReader(conflictRating), pair); err == nil {
		t.Fatal("expected conflicting rating to fail")
	}
	// Mismatched episode numbers must fail.
	wrongNums := strings.Replace(validPair, "<episode>4</episode>", "<episode>5</episode>", 1)
	if _, _, err := ParseEpisode(strings.NewReader(wrongNums), pair); err == nil {
		t.Fatal("expected mismatched episode number to fail")
	}
	// Invalid physical pair bounds must fail.
	if _, _, err := ParseEpisode(strings.NewReader(validPair), EpisodePair{Season: 1, First: 3, Last: 5}); err == nil {
		t.Fatal("expected non-adjacent pair to fail")
	}
}

func TestProviderKeyNormalizationAndLookalikeRejection(t *testing.T) {
	if !ProviderKeyEqual("TMDB", "tmdb") {
		t.Fatal("expected ASCII match")
	}
	// Kelvin sign U+212A folds to 'k' under Unicode EqualFold; verify non-ASCII is rejected.
	if ProviderKeyEqual("imdbK", "imdbk") {
		t.Fatal("expected Unicode lookalike to be rejected")
	}
	if got := NormalizeProviderKey("tmdb-tv"); got != "Tmdb" {
		t.Fatalf("NormalizeProviderKey(tmdb-tv) = %q", got)
	}
	if got := NormalizeProviderKey("musicbrainzreleasegroup"); got != "MusicBrainzReleaseGroup" {
		t.Fatalf("NormalizeProviderKey(musicbrainzreleasegroup) = %q", got)
	}
	if err := ValidateLocalProviderID("Imdb", "tt1234567"); err != nil {
		t.Fatalf("ValidateLocalProviderID valid: %v", err)
	}
	if err := ValidateLocalProviderID("bad\x00key", "1"); err == nil {
		t.Fatal("expected control char in provider key to fail")
	}
}

func TestIntegrityFailureAndSeasonRecovery(t *testing.T) {
	if got := IntegrityFailure(nil); got != "empty" {
		t.Fatalf("empty = %q", got)
	}
	if got := IntegrityFailure([]byte(`<movie><title>Broken</movie>`)); got != "malformed" {
		t.Fatalf("malformed XML = %q", got)
	}
	if got := IntegrityFailure([]byte(`<movie><title>Good</title></movie>`)); got != "" {
		t.Fatalf("valid XML = %q", got)
	}
	// Unsupported encoding declaration should not be classified as corruption.
	if got := IntegrityFailure([]byte("<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><movie><title>\xe9</title></movie>")); got != "" {
		t.Fatalf("unsupported encoding = %q, want empty", got)
	}

	if !SeasonMatchesRecovery([]byte(`<season><season>2</season><seasonnumber>2</seasonnumber></season>`), 2) {
		t.Fatal("expected matching season and seasonnumber")
	}
	if SeasonMatchesRecovery([]byte(`<season><season>2</season><seasonnumber>3</seasonnumber></season>`), 2) {
		t.Fatal("expected conflicting seasonnumber to fail recovery check")
	}
}

func TestProjectionNumberingJSONLayerAndRecoveryHelpers(t *testing.T) {
	doc := &Document{
		Kind:              KindEpisode,
		Name:              "Pilot",
		SortName:          "01 Pilot",
		Overview:          "Intro",
		IndexNumber:       intPtr(1),
		ParentIndexNumber: intPtr(2),
	}
	name, sortName, overview := DescribeFromDocument("Fallback", doc, nil)
	if name != "Pilot" || sortName != "01 pilot" || overview != "Intro" {
		t.Fatalf("DescribeFromDocument = (%q, %q, %q)", name, sortName, overview)
	}
	normEp, idx, parent, conflict := NormalizeEpisodeNumbering(doc, 9, 1, true)
	if !conflict || idx != 1 || parent != 1 || normEp.ParentIndexNumber != nil || doc.ParentIndexNumber == nil {
		t.Fatalf("NormalizeEpisodeNumbering = (%+v, idx=%d, parent=%d, conflict=%v)", normEp, idx, parent, conflict)
	}

	seasonDoc := &Document{Kind: KindSeason, IndexNumber: intPtr(3)}
	normSeason, sConflict := NormalizeSeasonNumbering(seasonDoc, "Season", 1)
	if !sConflict || normSeason.IndexNumber != nil || seasonDoc.IndexNumber == nil {
		t.Fatalf("NormalizeSeasonNumbering = (%+v, conflict=%v)", normSeason, sConflict)
	}

	if !HasDescriptiveContent(doc) {
		t.Fatal("expected descriptive content")
	}
	if HasDescriptiveContent(&Document{Kind: KindMovie}) {
		t.Fatal("empty document should not have descriptive content")
	}
	if !MatchesTargetNumbering(&Document{IndexNumber: intPtr(1), ParentIndexNumber: intPtr(2)}, 1, 2) {
		t.Fatal("expected matching target numbering")
	}
	if MatchesTargetNumbering(&Document{IndexNumber: intPtr(2)}, 1, 2) {
		t.Fatal("expected mismatched target numbering")
	}

	// JSON layer preservation & extension drop on changed credit.
	raw := []byte(`{"Kind":"movie","Name":"Old","People":[{"Name":"Alice","Type":"Actor","Future":{"Big":9007199254740993}}],"FutureTop":{"Big":9007199254740993}}`)
	decoded, pairRaw, clonedRaw, err := DecodeLocalLayer(raw)
	if err != nil || decoded == nil || pairRaw != nil || !bytes.Equal(clonedRaw, raw) {
		t.Fatalf("DecodeLocalLayer = (%+v, %s, %v)", decoded, pairRaw, err)
	}
	decoded.Name = "New"
	encoded, err := EncodeLocalLayer(decoded, clonedRaw, EpisodePairBindingField, json.RawMessage(`{"RootID":"r1"}`))
	if err != nil {
		t.Fatalf("EncodeLocalLayer: %v", err)
	}
	obj, err := SourceJSONObject(encoded)
	if err != nil {
		t.Fatalf("SourceJSONObject: %v", err)
	}
	if string(obj["Name"]) != `"New"` || string(obj["FutureTop"]) != `{"Big":9007199254740993}` || string(obj[EpisodePairBindingField]) != `{"RootID":"r1"}` {
		t.Fatalf("encoded object = %v", obj)
	}
	if !bytes.Contains(obj["People"], []byte(`"Future":{"Big":9007199254740993}`)) {
		t.Fatalf("unchanged People lost nested extension: %s", obj["People"])
	}

	decoded.People[0].Name = "Bob"
	encoded2, err := EncodeLocalLayer(decoded, clonedRaw, EpisodePairBindingField, nil)
	if err != nil {
		t.Fatalf("EncodeLocalLayer changed credit: %v", err)
	}
	if bytes.Contains(encoded2, []byte("FutureCredit")) || bytes.Contains(encoded2, []byte(`"Future":`)) || bytes.Contains(encoded2, []byte(EpisodePairBindingField)) {
		t.Fatalf("changed credit or cleared pair retained stale field: %s", encoded2)
	}

	// Recovery helpers.
	if !RecoveryBindingValid("dir", "root", "Show/tvshow.nfo", 1) || RecoveryBindingValid("", "root", "p", 1) {
		t.Fatal("RecoveryBindingValid mismatch")
	}
	if ver := FormatRecoveryVersion("id1", 4, 10, 20, []byte("abcd")); !strings.HasPrefix(ver, "id1:4:10:20:") {
		t.Fatalf("FormatRecoveryVersion = %q", ver)
	}
	if PrimaryRecoveryCandidate(false, "Movie", "dir/movie.nfo", []string{"dir/movie.nfo"}) {
		t.Fatal("movie.nfo fallback must not be a primary recovery candidate")
	}
	if !PrimaryRecoveryCandidate(false, "Movie", "dir/Film.nfo", []string{"dir/Film.nfo", "dir/movie.nfo"}) {
		t.Fatal("expected Film.nfo to be primary recovery candidate")
	}
	if !TrustedRecoveryDocument(&Document{IndexNumber: intPtr(1), ParentIndexNumber: intPtr(2)}, "Episode", true, false, false, true, 1, 2, 0, false, nil) {
		t.Fatal("expected trusted episode document")
	}
	if TrustedRecoveryDocument(&Document{IndexNumber: intPtr(1)}, "Episode", true, true, false, true, 1, 2, 0, false, nil) {
		t.Fatal("paired file without pair binding must not be trusted")
	}
	if !ReusableProjectionMatch(&Document{Kind: KindSeason}, &Document{Kind: KindSeason, IndexNumber: intPtr(9)}, "Season", 1, 0, false) {
		t.Fatal("expected normalized season projection to match")
	}
}

func TestSeriesAuditCorroborationAndConcurrency(t *testing.T) {
	const wrong = `<tvshow><title>Glass Harbor</title><originaltitle>玻璃港</originaltitle><year>2019</year><uniqueid type="TMDB-TV">00042</uniqueid></tvshow>`
	const peer = `<tvshow><title>玻璃港</title><year>2019</year><uniqueid type="tmdb">42</uniqueid></tvshow>`

	a, okA := ParseSeriesAuditClaim([]byte(wrong), "a", "dir-a", "file-a", "Frost Lanterns (2004)", nil)
	b, okB := ParseSeriesAuditClaim([]byte(peer), "b", "dir-b", "file-b", "玻璃港 (2019)", nil)
	if !okA || !okB {
		t.Fatalf("ParseSeriesAuditClaim failed: okA=%v okB=%v", okA, okB)
	}
	warnings := SeriesAuditWarnings([]SeriesAuditClaim{b, a})
	want := []SeriesAuditWarning{{ItemID: "a", Code: AuditCodeSharedDeclaration, CorroboratingItemID: "b"}}
	if !slices.Equal(warnings, want) {
		t.Fatalf("SeriesAuditWarnings = %+v, want %+v", warnings, want)
	}

	if got := AuditNumericID("00042"); got != "42" {
		t.Fatalf("AuditNumericID = %q", got)
	}
	if got := AuditNumericID("0"); got != "" {
		t.Fatalf("AuditNumericID(0) = %q", got)
	}

	// Race-detector parallel parsing check.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := Parse(strings.NewReader(wrong)); err != nil {
					t.Errorf("concurrent Parse: %v", err)
				}
				if DigestHex([]byte(peer)) == "" {
					t.Errorf("empty digest")
				}
			}
		}()
	}
	wg.Wait()
}
