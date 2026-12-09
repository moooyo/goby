package metadatamodel

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return b
}

func TestFieldSchemaAndEditableFields(t *testing.T) {
	names := FieldNames()
	if len(names) != 23 {
		t.Fatalf("FieldNames() returned %d fields, want 23", len(names))
	}
	// Mutating returned slice must not affect package state.
	names[0] = "Mutated"
	if FieldNames()[0] != "Name" {
		t.Fatal("FieldNames() aliased internal slice")
	}
	if !KnownField("ProviderIds") || KnownField("ProviderIDs") || KnownField("Path") {
		t.Fatal("KnownField mismatch")
	}
	if InternalFieldName("ProviderIds") != "ProviderIDs" || InternalFieldName("Name") != "Name" {
		t.Fatal("InternalFieldName mismatch")
	}

	if got := EditableFields("Unknown"); got != nil {
		t.Fatalf("EditableFields(Unknown) = %v, want nil", got)
	}
	if got := EditableFields("Playlist"); got != nil {
		t.Fatalf("EditableFields(Playlist) = %v, want nil", got)
	}

	hasField := func(list []string, target string) bool {
		for _, f := range list {
			if f == target {
				return true
			}
		}
		return false
	}

	seriesFields := EditableFields("Series")
	if !hasField(seriesFields, "Status") || hasField(seriesFields, "Album") || hasField(seriesFields, "IndexNumber") || hasField(seriesFields, "AirsBeforeSeasonNumber") {
		t.Fatalf("unexpected Series editable fields: %v", seriesFields)
	}
	episodeFields := EditableFields("Episode")
	if !hasField(episodeFields, "IndexNumber") || !hasField(episodeFields, "AirsBeforeSeasonNumber") || hasField(episodeFields, "ParentIndexNumber") || hasField(episodeFields, "Status") {
		t.Fatalf("unexpected Episode editable fields: %v", episodeFields)
	}
	audioFields := EditableFields("Audio")
	for _, want := range []string{"Album", "Artists", "AlbumArtists", "IndexNumber", "ParentIndexNumber"} {
		if !hasField(audioFields, want) {
			t.Fatalf("Audio editable fields missing %q: %v", want, audioFields)
		}
	}
	movieFields := EditableFields("Movie")
	if hasField(movieFields, "IndexNumber") || hasField(movieFields, "Album") || hasField(movieFields, "Status") {
		t.Fatalf("unexpected Movie editable fields: %v", movieFields)
	}
}

func TestValidIdentifierAndSeriesStatus(t *testing.T) {
	if !ValidIdentifier("item-123") || !ValidIdentifier(strings.Repeat("a", MaxIdentifierBytes)) {
		t.Fatal("expected valid identifiers to pass")
	}
	for _, bad := range []string{"", " ", " item", "item ", "a\x00b", string([]byte{0xff}), strings.Repeat("a", MaxIdentifierBytes+1)} {
		if ValidIdentifier(bad) {
			t.Fatalf("expected invalid identifier %q to fail", bad)
		}
	}

	if got, ok := NormalizeSeriesStatus("  continuing "); !ok || got != "Continuing" {
		t.Fatalf("NormalizeSeriesStatus(continuing) = (%q, %v)", got, ok)
	}
	if got, ok := NormalizeSeriesStatus("ENDED"); !ok || got != "Ended" {
		t.Fatalf("NormalizeSeriesStatus(ENDED) = (%q, %v)", got, ok)
	}
	if _, ok := NormalizeSeriesStatus("Hiatus"); ok {
		t.Fatal("expected unsupported status to fail")
	}
}

func TestValuesMarshalJSONAndDecode(t *testing.T) {
	encoded, err := json.Marshal(Values{})
	if err != nil {
		t.Fatalf("marshal empty Values: %v", err)
	}
	obj, err := ParseJSONObject(encoded)
	if err != nil {
		t.Fatalf("parse marshaled Values: %v", err)
	}
	if len(obj) != 23 {
		t.Fatalf("expected 23 JSON fields, got %d", len(obj))
	}
	if string(obj["ProviderIds"]) != "{}" || string(obj["Genres"]) != "[]" || string(obj["People"]) != "[]" {
		t.Fatalf("empty collections not encoded properly: %s", encoded)
	}

	// Internal ProviderIDs wins over public ProviderIds when both exist.
	raw := []byte(`{"ProviderIDs":{"Tmdb":"100"},"ProviderIds":{"Tmdb":"200"},"PremiereDate":"2025-05-01T02:00:00+02:00","Status":"ended","AirsBeforeSeasonNumber":2}`)
	decoded, err := DecodeValues(raw)
	if err != nil {
		t.Fatalf("DecodeValues: %v", err)
	}
	if decoded.ProviderIDs["Tmdb"] != "100" {
		t.Fatalf("ProviderIDs = %v, want Tmdb=100", decoded.ProviderIDs)
	}
	if decoded.PremiereDate == nil || decoded.PremiereDate.Format(time.RFC3339) != "2025-05-01T00:00:00Z" {
		t.Fatalf("PremiereDate = %v", decoded.PremiereDate)
	}
	if decoded.Status == nil || *decoded.Status != "Ended" {
		t.Fatalf("Status = %v, want Ended", decoded.Status)
	}

	// Invalid status and negative placement must be rejected.
	if _, err := DecodeValues([]byte(`{"Status":"Unknown"}`)); err == nil {
		t.Fatal("expected invalid status error")
	}
	if _, err := DecodeValues([]byte(`{"AirsBeforeSeasonNumber":-1}`)); err == nil {
		t.Fatal("expected negative placement error")
	}
}

func TestNormalizeEditAndExistingEditReclassification(t *testing.T) {
	edit := Edit{
		Revision: "42",
		Overrides: map[string]json.RawMessage{
			"Name":            json.RawMessage(`"  My Title  "`),
			"SortName":        json.RawMessage(`"  my title  "`),
			"ProviderIds":     json.RawMessage(`{"imdb":"tt1234567","TMDB":"99","musicbrainzartist":"mb-1"}`),
			"Genres":          json.RawMessage(`[" Sci-Fi ","Sci-Fi","Drama"]`),
			"CommunityRating": json.RawMessage(`8.5`),
			"People":          json.RawMessage(`[{"Name":" Jane ","Type":"Director","SortOrder":0}]`),
		},
		LockedFields: []string{"Name", "Genres"},
	}
	normalized, err := NormalizeEdit(edit, EditableFields("Movie"))
	if err != nil {
		t.Fatalf("NormalizeEdit: %v", err)
	}
	if string(normalized.Overrides["Name"]) != `"My Title"` {
		t.Fatalf("Name = %s", normalized.Overrides["Name"])
	}
	var providers map[string]string
	if err := json.Unmarshal(normalized.Overrides["ProviderIds"], &providers); err != nil {
		t.Fatalf("unmarshal providers: %v", err)
	}
	if providers["Imdb"] != "tt1234567" || providers["Tmdb"] != "99" || providers["MusicBrainzArtist"] != "mb-1" {
		t.Fatalf("unexpected canonical providers: %v", providers)
	}

	// ValidationError unwraps to ErrInvalidInput.
	badEdit := Edit{Revision: "01", Overrides: nil, LockedFields: nil}
	_, err = NormalizeEdit(badEdit, EditableFields("Movie"))
	var ve *ValidationError
	if !errors.Is(err, ErrInvalidInput) || !errors.As(err, &ve) {
		t.Fatalf("expected ValidationError wrapping ErrInvalidInput, got %v", err)
	}
	if ve.Fields["Revision"] == "" || ve.Fields["Overrides"] == "" || ve.Fields["LockedFields"] == "" {
		t.Fatalf("missing expected field errors: %v", ve.Fields)
	}

	// Duplicate lock fields rejected.
	dupLock := Edit{Revision: "1", Overrides: map[string]json.RawMessage{}, LockedFields: []string{"Name", "Name"}}
	if _, err := NormalizeEdit(dupLock, EditableFields("Movie")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected duplicate lock rejection, got %v", err)
	}

	// Reclassification: an Audio item reclassified to Movie has inactive Album override and lock.
	prevOverrides := map[string]json.RawMessage{"Album": json.RawMessage(`"Old Album"`)}
	prevLocks := map[string]json.RawMessage{"Artists": json.RawMessage(`["Old Artist"]`)}
	// Keeping inactive Album unchanged and retaining existing lock succeeds.
	keepEdit := Edit{
		Revision:     "2",
		Overrides:    map[string]json.RawMessage{"Album": json.RawMessage(`"Old Album"`), "Name": json.RawMessage(`"Movie Name"`)},
		LockedFields: []string{"Artists"},
	}
	if _, err := NormalizeExistingEdit(keepEdit, "Movie", prevOverrides, prevLocks); err != nil {
		t.Fatalf("keeping inactive override/lock should succeed: %v", err)
	}
	// Modifying inactive Album fails.
	modifyInactive := Edit{
		Revision:     "2",
		Overrides:    map[string]json.RawMessage{"Album": json.RawMessage(`"New Album"`)},
		LockedFields: []string{},
	}
	if _, err := NormalizeExistingEdit(modifyInactive, "Movie", prevOverrides, prevLocks); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("modifying inactive override should fail, got %v", err)
	}
	// Adding a brand new lock on an inactive field fails.
	addInactiveLock := Edit{
		Revision:     "2",
		Overrides:    map[string]json.RawMessage{},
		LockedFields: []string{"Album"},
	}
	if _, err := NormalizeExistingEdit(addInactiveLock, "Movie", prevOverrides, prevLocks); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("adding lock on inactive field should fail, got %v", err)
	}

	activeOverrides := ActiveControls("Movie", prevOverrides)
	activeLocks := ActiveControls("Movie", prevLocks)
	inactive := InactiveFields(prevOverrides, prevLocks, activeOverrides, activeLocks)
	if !reflect.DeepEqual(inactive, []string{"Album", "Artists"}) {
		t.Fatalf("InactiveFields = %v, want [Album Artists]", inactive)
	}
	if got := SortedLockFields(map[string]json.RawMessage{"Tags": nil, "Name": nil}); !reflect.DeepEqual(got, []string{"Name", "Tags"}) {
		t.Fatalf("SortedLockFields = %v", got)
	}
}

func TestComposeValuesAndBuildProjection(t *testing.T) {
	automatic := []byte(`{"Kind":"movie","Name":"Auto","Overview":"Auto overview","ProductionYear":2020,"Future":{"BigInt":90071992547409931234}}`)
	locked := map[string]json.RawMessage{
		"Name":     json.RawMessage(`"  Locked Exact  "`),
		"Overview": json.RawMessage(`"Locked overview"`),
	}
	overrides := map[string]json.RawMessage{
		"Name":           json.RawMessage(`"Manual Title"`),
		"ProductionYear": json.RawMessage(`null`),
	}
	values, encoded, err := ComposeValues(automatic, overrides, locked)
	if err != nil {
		t.Fatalf("ComposeValues: %v", err)
	}
	if values.Name != "Manual Title" || values.Overview != "Locked overview" || values.ProductionYear != nil {
		t.Fatalf("precedence mismatch: %+v", values)
	}
	obj, err := ParseJSONObject(encoded)
	if err != nil {
		t.Fatalf("parse composed JSON: %v", err)
	}
	if !strings.Contains(string(obj["Future"]), "90071992547409931234") {
		t.Fatalf("unknown BigInt precision lost: %s", obj["Future"])
	}

	// BuildProjection only touches controlled fields.
	proj, err := BuildProjection(automatic, map[string]json.RawMessage{"Overview": json.RawMessage(`"Changed"`)}, nil, Values{Name: "Ignored", Overview: "Changed"})
	if err != nil {
		t.Fatalf("BuildProjection: %v", err)
	}
	projObj, _ := ParseJSONObject(proj)
	if string(projObj["Name"]) != `"Auto"` || string(projObj["Overview"]) != `"Changed"` {
		t.Fatalf("selective projection mismatch: %s", proj)
	}
	if emptyProj, err := BuildProjection(nil, nil, nil, Values{}); err != nil || emptyProj != nil {
		t.Fatalf("empty BuildProjection = (%s, %v), want (nil, nil)", emptyProj, err)
	}
}

func TestSanitizersDatesProvidersCreditsAndJSON(t *testing.T) {
	// Duplicate JSON keys rejected.
	if _, err := ParseJSONObject([]byte(`{"a":1,"a":2}`)); err == nil {
		t.Fatal("expected duplicate JSON key rejection")
	}
	if _, err := ParseJSONObject([]byte(`{"a":1}{"b":2}`)); err == nil {
		t.Fatal("expected trailing JSON rejection")
	}

	// Provider ID validation and Unicode lookalike rejection.
	if !ProviderKeyEqual("TMDB", "tmdb") {
		t.Fatal("expected ASCII case-insensitive match")
	}
	if ProviderKeyEqual("K", "k") { // Kelvin sign folds to 'k' in EqualFold!
		t.Fatal("Unicode lookalike must not match ASCII provider key")
	}
	if err := ValidateLocalProviderID("Vendor", "opaque value 123"); err != nil {
		t.Fatalf("ValidateLocalProviderID valid: %v", err)
	}
	if err := ValidateLocalProviderID("Vendor", "bad\nline"); err == nil {
		t.Fatal("expected control character rejection in local provider ID")
	}
	if _, err := ProviderValues([]byte(`{"imdb":"tt1","IMDb":"tt2"}`)); err == nil {
		t.Fatal("expected conflicting canonical provider key rejection")
	}

	// Strict date syntax and UTC year bounds.
	if d, err := DateValue([]byte(`"2025-04-05"`)); err != nil || d == nil || d.Format("2006-01-02") != "2025-04-05" {
		t.Fatalf("DateValue ISO date: (%v, %v)", d, err)
	}
	if d, err := DateValue([]byte(`null`)); err != nil || d != nil {
		t.Fatalf("DateValue null: (%v, %v)", d, err)
	}
	for _, bad := range []string{`"2025-02-29"`, `"9999-12-31T23:59:59-01:00"`, `"0001-01-01T00:00:00+01:00"`, `"2025-1-2"`} {
		if _, err := DateValue([]byte(bad)); err == nil {
			t.Fatalf("expected invalid date %s to fail", bad)
		}
	}

	// People validation rejects unknown keys and unsupported types.
	if _, err := PeopleValues([]byte(`[{"Name":"A","Type":"Actor","Extra":1}]`)); err == nil {
		t.Fatal("expected extra credit field rejection")
	}
	if _, err := PeopleValues([]byte(`[{"Name":"A","Type":"StuntDouble"}]`)); err == nil {
		t.Fatal("expected unsupported credit type rejection")
	}
	// Music credit control-char rejection.
	if _, err := NormalizeMusicCreditValues(json.RawMessage(`["Good","Bad\nName"]`)); err == nil {
		t.Fatal("expected control character rejection in music credits")
	}
}

func TestMusicAndOnlineSourceMerging(t *testing.T) {
	if got := ProbeMusicCredits([]string{"A", "B"}, "C"); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("ProbeMusicCredits plural = %v", got)
	}
	if got := ProbeMusicCredits(nil, "Solo"); !reflect.DeepEqual(got, []string{"Solo"}) {
		t.Fatalf("ProbeMusicCredits scalar = %v", got)
	}
	if got := ProbeMusicCredits(nil, "   "); len(got) != 0 {
		t.Fatalf("ProbeMusicCredits blank = %v", got)
	}

	musicRaw := []byte(`{"Version":1,"Name":"Track","Album":"Album","Artists":["A1"],"AlbumArtists":["AA1"],"Composers":["Comp1"],"Genres":["Jazz"],"ProductionYear":2024,"IndexNumber":3,"ProviderIDs":{"MusicBrainzRecording":"rec-1"}}`)
	music, extracted, err := DecodeAcceptedMusicSource(musicRaw)
	if err != nil || !extracted || music.Name != "Track" || len(music.Composers) != 1 {
		t.Fatalf("DecodeAcceptedMusicSource: (%+v, %v, %v)", music, extracted, err)
	}
	hash, err := AcceptedMusicMetadataHash(music, extracted)
	if err != nil || !ValidArtworkHash(hash) {
		t.Fatalf("AcceptedMusicMetadataHash = (%q, %v)", hash, err)
	}

	// Local NFO title and existing Genre win; absent fields and non-conflicting MusicBrainz IDs fill in.
	localRaw := []byte(`{"Name":"Local Title","Genres":["LocalGenre"],"ProviderIDs":{"Imdb":"tt1","musicbrainzrelease":"rel-1"}}`)
	merged, err := MergeAcceptedMusicSource(localRaw, musicRaw)
	if err != nil {
		t.Fatalf("MergeAcceptedMusicSource: %v", err)
	}
	obj, _ := ParseJSONObject(merged)
	if string(obj["Name"]) != `"Local Title"` {
		t.Fatalf("local Name lost: %s", obj["Name"])
	}
	if string(obj["Genres"]) != `["LocalGenre"]` {
		t.Fatalf("local Genres overwritten: %s", obj["Genres"])
	}
	ids := DecodeProviderIDMap(obj["ProviderIDs"])
	if ids["MusicBrainzRecording"] != "rec-1" || ids["MusicBrainzRelease"] != "rel-1" || ids["Imdb"] != "tt1" {
		t.Fatalf("merged ProviderIDs = %v", ids)
	}

	// Online merge preserves independent base IDs; pruning strips stale online IDs on local NFO change.
	prevBase := []byte(`{"ProviderIDs":{"Imdb":"tt1","Tmdb":"100"}}`)
	currBase := []byte(`{"ProviderIDs":{"Imdb":"tt1","Tmdb":"200"}}`)
	online := []byte(`{"Overview":"Online","ProviderIDs":{"Tmdb":"100","Tvdb":"55"}}`)

	pruned, didPrune, err := PruneSupersededOnlineProviderIDs(currBase, prevBase, online)
	if err != nil || !didPrune {
		t.Fatalf("PruneSupersededOnlineProviderIDs = (%s, %v, %v)", pruned, didPrune, err)
	}
	composed, err := ComposeAcceptedMetadataSource(currBase, nil, pruned)
	if err != nil {
		t.Fatalf("ComposeAcceptedMetadataSource: %v", err)
	}
	compObj, _ := ParseJSONObject(composed)
	compIDs := DecodeProviderIDMap(compObj["ProviderIDs"])
	if compIDs["Tmdb"] != "200" || compIDs["Tvdb"] != "55" || compIDs["Imdb"] != "tt1" {
		t.Fatalf("composed ProviderIDs = %v", compIDs)
	}
}

func TestDetachedMetadataValidationConflictAndManifest(t *testing.T) {
	limits := ArchiveSizeLimits{
		ArtworkMaxBytes:          10 << 20,
		BackgroundClipMaxBytes:   64 << 20,
		BackgroundManifestMax:    16 << 10,
		AudioWaveformMaxBytes:    8 << 20,
		AudioWaveformManifestMax: 64 << 10,
		SubtitleTimelineMaxBytes: 8 << 20,
		SubtitleTimelineManifest: 64 << 10,
		SubtitleMaxBytes:         4 << 20,
	}

	artHash := strings.Repeat("a", 64)
	genHex := strings.Repeat("b", 32)
	validPaths := []struct {
		rel    string
		bucket string
	}{
		{"artwork/aa/" + artHash, BucketArtwork},
		{"background-clips/ab/abcd1234/.owner.json", BucketBackgroundClips},
		{"background-clips/ab/abcd1234/gen-" + genHex + ".mp4", BucketBackgroundClips},
		{"audio-waveforms/cd/cdef5678/gen-" + genHex + ".gawf", BucketAudioWaveforms},
		{"subtitle-timelines/ef/ef012345/gen-" + genHex + ".gstl", BucketSubtitleTimelines},
		{"subtitles/12/1234_item/movie.en.srt", BucketSubtitles},
	}
	for _, tc := range validPaths {
		b, _, _, _, maxBytes, ok := ValidateArchiveRelPath(tc.rel, limits)
		if !ok || b != tc.bucket || maxBytes <= 0 {
			t.Fatalf("ValidateArchiveRelPath(%q) = (%q, max=%d, ok=%v), want bucket %q", tc.rel, b, maxBytes, ok, tc.bucket)
		}
	}

	invalidPaths := []string{
		"",
		"/artwork/aa/" + artHash,
		"artwork/bb/" + artHash, // shard mismatch
		"artwork/aa/not-a-hash",
		"../artwork/aa/" + artHash,
		"subtitles/12/1234/.hidden.srt",
		"subtitles/12/1234/sub/dir.srt",
		"background-clips/ab/abcd1234/gen-" + genHex + ".mkv",
		"unknown-bucket/ab/abcd/file",
	}
	for _, bad := range invalidPaths {
		if _, _, _, _, _, ok := ValidateArchiveRelPath(bad, limits); ok {
			t.Fatalf("expected invalid archive path %q to be rejected", bad)
		}
	}

	// Commit ordering: .owner.json (0) < payload (1) < manifest.json (2).
	entries := []BackupEntry{
		{Path: "background-clips/ab/abcd1234/manifest.json", Bucket: BucketBackgroundClips, Size: 10, SHA256: artHash},
		{Path: "background-clips/ab/abcd1234/gen-" + genHex + ".mp4", Bucket: BucketBackgroundClips, Size: 20, SHA256: artHash},
		{Path: "background-clips/ab/abcd1234/.owner.json", Bucket: BucketBackgroundClips, Size: 5, SHA256: artHash},
	}
	ordered := SortBackupEntriesForCommit(entries)
	if !strings.HasSuffix(ordered[0].Path, ".owner.json") || !strings.HasSuffix(ordered[2].Path, "manifest.json") {
		t.Fatalf("unexpected commit order: %+v", ordered)
	}

	// Conflict policy normalization & resolution.
	if p, ok := NormalizeRestoreConflictPolicy(""); !ok || p != RestoreSkipExisting {
		t.Fatalf("empty policy = (%q, %v)", p, ok)
	}
	if _, ok := NormalizeRestoreConflictPolicy("merge"); ok {
		t.Fatal("expected unknown conflict policy to fail")
	}
	if ResolveRestoreConflict(RestoreSkipExisting, false, false, false, false) != RestoreWrite {
		t.Fatal("missing destination should write")
	}
	if ResolveRestoreConflict(RestoreSkipExisting, true, true, false, true) != RestoreSkipIdentical {
		t.Fatal("identical regular destination should skip")
	}
	if ResolveRestoreConflict(RestoreSkipExisting, true, true, false, false) != RestoreSkipConflict {
		t.Fatal("differing destination under skip should conflict")
	}
	if ResolveRestoreConflict(RestoreOverwrite, true, true, false, false) != RestoreOverwriteConflict {
		t.Fatal("differing regular destination under overwrite should overwrite")
	}
	if ResolveRestoreConflict(RestoreOverwrite, true, false, true, false) != RestoreSkipConflict {
		t.Fatal("directory destination under overwrite must still conflict")
	}

	// Manifest decode & strict checks.
	manifest := BackupManifest{
		Format:     BackupFormatV1,
		CreatedAt:  time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC),
		TotalFiles: 1,
		TotalBytes: 42,
		Files: []BackupEntry{
			{Path: "artwork/aa/" + artHash, Bucket: BucketArtwork, Size: 42, SHA256: artHash},
		},
	}
	decoded, err := DecodeBackupManifest(mustRaw(t, manifest), limits)
	if err != nil || decoded.TotalFiles != 1 || decoded.TotalBytes != 42 {
		t.Fatalf("DecodeBackupManifest valid: (%+v, %v)", decoded, err)
	}

	// Artwork hash mismatch in manifest must fail with ErrDetachedArchiveInvalid.
	manifest.Files[0].SHA256 = strings.Repeat("c", 64)
	if _, err := DecodeBackupManifest(mustRaw(t, manifest), limits); !errors.Is(err, ErrDetachedArchiveInvalid) {
		t.Fatalf("expected ErrDetachedArchiveInvalid on artwork hash mismatch, got %v", err)
	}

	// SyncReport AddIssue truncation boundary.
	var report SyncReport
	for i := 0; i < MaxDetachedSyncIssues+5; i++ {
		report.AddIssue(BucketArtwork, "item", "reason")
	}
	if len(report.Issues) != MaxDetachedSyncIssues || !report.IssuesTruncated {
		t.Fatalf("SyncReport issues=%d truncated=%v", len(report.Issues), report.IssuesTruncated)
	}

	// RestoreReport bucket stats accounting.
	var rr RestoreReport
	rr.AddBucketStats(BucketArtwork, 100)
	rr.AddBucketStats(BucketSubtitles, 50)
	if rr.Artwork.Files != 1 || rr.Artwork.Bytes != 100 || rr.Subtitles.Files != 1 || rr.Subtitles.Bytes != 50 {
		t.Fatalf("unexpected RestoreReport stats: %+v", rr)
	}
}

func TestMetadataModelConcurrentSafety(t *testing.T) {
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				edit := Edit{
					Revision:     "1",
					Overrides:    map[string]json.RawMessage{"Name": json.RawMessage(`"Title"`), "ProviderIds": json.RawMessage(`{"tmdb":"42"}`)},
					LockedFields: []string{"Name"},
				}
				if _, err := NormalizeEdit(edit, EditableFields("Movie")); err != nil {
					t.Errorf("concurrent NormalizeEdit: %v", err)
					return
				}
				if _, _, err := ComposeValues([]byte(`{"Name":"Auto"}`), edit.Overrides, nil); err != nil {
					t.Errorf("concurrent ComposeValues: %v", err)
					return
				}
				if !bytes.Equal([]byte(InternalFieldName("ProviderIds")), []byte("ProviderIDs")) {
					t.Errorf("unexpected InternalFieldName")
					return
				}
			}
		}()
	}
	wg.Wait()
}
