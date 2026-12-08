package logicalbackup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
)

type memorySource struct {
	users             []UserRecord
	watchStates       []WatchStateRecord
	metadataOverrides []MetadataOverrideRecord
	collections       []CollectionRecord
	settings          []SettingRecord
	onUser            func(index int) error
}

func (s *memorySource) StreamUsers(ctx context.Context, emit func(UserRecord) error) error {
	for i, rec := range s.users {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.onUser != nil {
			if err := s.onUser(i); err != nil {
				return err
			}
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
	return nil
}

func (s *memorySource) StreamWatchStates(ctx context.Context, emit func(WatchStateRecord) error) error {
	for _, rec := range s.watchStates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
	return nil
}

func (s *memorySource) StreamMetadataOverrides(ctx context.Context, emit func(MetadataOverrideRecord) error) error {
	for _, rec := range s.metadataOverrides {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
	return nil
}

func (s *memorySource) StreamCollections(ctx context.Context, emit func(CollectionRecord) error) error {
	for _, rec := range s.collections {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
	return nil
}

func (s *memorySource) StreamSettings(ctx context.Context, emit func(SettingRecord) error) error {
	for _, rec := range s.settings {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
	return nil
}

type memorySink struct {
	mu                sync.Mutex
	calls             int
	users             map[string]UserRecord
	watchStates       map[string]WatchStateRecord
	metadataOverrides map[string]MetadataOverrideRecord
	collections       map[string]CollectionRecord
	settings          map[string]SettingRecord
	failOnSetting     string
	begun             int
	committed         int
	rolledBack        int
}

func newMemorySink() *memorySink {
	return &memorySink{
		users:             make(map[string]UserRecord),
		watchStates:       make(map[string]WatchStateRecord),
		metadataOverrides: make(map[string]MetadataOverrideRecord),
		collections:       make(map[string]CollectionRecord),
		settings:          make(map[string]SettingRecord),
	}
}

func (s *memorySink) BeginImport(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.begun++
	return nil
}

func (s *memorySink) CommitImport(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.committed++
	return nil
}

func (s *memorySink) RollbackImport(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rolledBack++
	return nil
}

func (s *memorySink) ImportUser(ctx context.Context, rec UserRecord, strategy ConflictStrategy) (ApplyAction, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if _, exists := s.users[rec.Username]; !exists {
		s.users[rec.Username] = rec
		return ActionImported, nil
	}
	if strategy == ConflictSkip {
		return ActionSkipped, nil
	}
	s.users[rec.Username] = rec
	return ActionUpdated, nil
}

func watchStateKey(rec WatchStateRecord) string {
	return rec.Username + "|" + rec.LibraryName + "|" + rec.RelativePath
}

func (s *memorySink) ImportWatchState(ctx context.Context, rec WatchStateRecord, strategy ConflictStrategy) (ApplyAction, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	key := watchStateKey(rec)
	existing, exists := s.watchStates[key]
	if !exists {
		s.watchStates[key] = rec
		return ActionImported, nil
	}
	switch strategy {
	case ConflictSkip:
		return ActionSkipped, nil
	case ConflictOverwrite:
		s.watchStates[key] = rec
		return ActionUpdated, nil
	case ConflictMergeLatest:
		merged := MergeWatchState(existing, rec)
		if reflect.DeepEqual(existing, merged) {
			return ActionSkipped, nil
		}
		s.watchStates[key] = merged
		return ActionUpdated, nil
	default:
		return "", ErrInvalidInput
	}
}

func overrideKey(rec MetadataOverrideRecord) string {
	return rec.LibraryName + "|" + rec.RelativePath
}

func (s *memorySink) ImportMetadataOverride(ctx context.Context, rec MetadataOverrideRecord, strategy ConflictStrategy) (ApplyAction, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	key := overrideKey(rec)
	if _, exists := s.metadataOverrides[key]; !exists {
		s.metadataOverrides[key] = rec
		return ActionImported, nil
	}
	if strategy == ConflictSkip {
		return ActionSkipped, nil
	}
	s.metadataOverrides[key] = rec
	return ActionUpdated, nil
}

func (s *memorySink) ImportCollection(ctx context.Context, rec CollectionRecord, strategy ConflictStrategy) (ApplyAction, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if _, exists := s.collections[rec.Name]; !exists {
		s.collections[rec.Name] = rec
		return ActionImported, nil
	}
	if strategy == ConflictSkip {
		return ActionSkipped, nil
	}
	s.collections[rec.Name] = rec
	return ActionUpdated, nil
}

func (s *memorySink) ImportSetting(ctx context.Context, rec SettingRecord, strategy ConflictStrategy) (ApplyAction, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	key := rec.Namespace + "." + rec.Key
	if s.failOnSetting != "" && key == s.failOnSetting {
		return "", errors.New("injected setting import failure")
	}
	if _, exists := s.settings[key]; !exists {
		s.settings[key] = rec
		return ActionImported, nil
	}
	if strategy == ConflictSkip {
		return ActionSkipped, nil
	}
	s.settings[key] = rec
	return ActionUpdated, nil
}

func sampleSource() *memorySource {
	t1 := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 15, 20, 30, 0, 0, time.UTC)
	return &memorySource{
		users: []UserRecord{
			{
				Username:        "alice",
				NormalizedName:  "alice",
				IsAdmin:         true,
				PolicyJSON:      json.RawMessage(`{"allow_transcode":true}`),
				PreferencesJSON: json.RawMessage(`{"subtitle_lang":"eng"}`),
				PasswordHash:    "$argon2id$v=19$m=65536,t=3,p=2$synthetic$hash",
				CreatedAt:       t1,
			},
			{
				Username:       "bob",
				NormalizedName: "bob",
				IsHidden:       true,
				IsDisabled:     false,
				CreatedAt:      t2,
			},
		},
		watchStates: []WatchStateRecord{
			{
				Username:              "alice",
				MediaType:             "Movie",
				LibraryName:           "Movies",
				RelativePath:          "Sci-Fi/Arrival (2016)/Arrival.mkv",
				ProviderIDs:           map[string]string{"imdb": "tt2543164", "tmdb": "329865"},
				Played:                true,
				IsFavorite:            true,
				PlaybackPositionTicks: 120000000,
				PlayCount:             2,
				LastPlayedAt:          t2,
			},
			{
				Username:              "bob",
				MediaType:             "Episode",
				LibraryName:           "TV",
				RelativePath:          "Andor/Season 01/S01E01.mkv",
				ProviderIDs:           map[string]string{"tvdb": "889911"},
				Played:                false,
				IsFavorite:            false,
				PlaybackPositionTicks: 45000000,
				PlayCount:             0,
				LastPlayedAt:          t1,
			},
		},
		metadataOverrides: []MetadataOverrideRecord{
			{
				MediaType:      "Movie",
				LibraryName:    "Movies",
				RelativePath:   "Sci-Fi/Arrival (2016)/Arrival.mkv",
				ProviderIDs:    map[string]string{"imdb": "tt2543164"},
				LockedFields:   []string{"Title", "Overview"},
				Title:          "Arrival (Director's Note)",
				SortName:       "arrival",
				OriginalTitle:  "Arrival",
				Overview:       "Custom locked overview.",
				ProductionYear: 2016,
				Genres:         []string{"Sci-Fi", "Drama"},
				Tags:           []string{"4k", "hdr"},
				CustomJSON:     json.RawMessage(`{"rating_source":"personal"}`),
			},
		},
		collections: []CollectionRecord{
			{
				Name:     "Sci-Fi Favorites",
				SortName: "sci-fi favorites",
				Overview: "Best science fiction films.",
				Items: []PortableMediaRef{
					{
						MediaType:    "Movie",
						LibraryName:  "Movies",
						RelativePath: "Sci-Fi/Arrival (2016)/Arrival.mkv",
						ProviderIDs:  map[string]string{"imdb": "tt2543164", "tmdb": "329865"},
					},
				},
			},
		},
		settings: []SettingRecord{
			{
				Namespace: "server",
				Key:       "display_name",
				ValueJSON: json.RawMessage(`"Home Goby"`),
				Secret:    false,
			},
			{
				Namespace: "providers",
				Key:       "tmdb_api_key",
				ValueJSON: json.RawMessage(`"synthetic-secret-value"`),
				Secret:    true,
			},
		},
	}
}

func fixedClock() func() time.Time {
	return func() time.Time {
		return time.Date(2026, 12, 9, 8, 15, 30, 500, time.FixedZone("UTC+8", 8*3600))
	}
}

func TestPlaintextRoundTripStripsSecretsAndCredentials(t *testing.T) {
	ctx := context.Background()
	src := sampleSource()

	var buf bytes.Buffer
	exported, err := Export(ctx, &buf, src, ExportOptions{
		ServerID:      "srv-001",
		ServerVersion: "0.2.0-dev",
		Now:           fixedClock(),
	})
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}

	if exported.FormatVersion != FormatVersion {
		t.Fatalf("FormatVersion = %q, want %q", exported.FormatVersion, FormatVersion)
	}
	if exported.Encrypted || exported.IncludesSecrets || exported.IncludesCredentials {
		t.Fatalf("expected plaintext non-secret manifest, got %+v", exported)
	}
	if !exported.ExportedAt.Equal(time.Date(2026, 12, 9, 0, 15, 30, 0, time.UTC)) {
		t.Fatalf("ExportedAt = %v, want UTC truncated timestamp", exported.ExportedAt)
	}
	if exported.Streams[SettingsStream].RecordCount != 1 {
		t.Fatalf("expected secret setting to be skipped; settings count = %d", exported.Streams[SettingsStream].RecordCount)
	}

	inspected, err := Inspect(ctx, bytes.NewReader(buf.Bytes()), ImportOptions{})
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if !reflect.DeepEqual(inspected, exported) {
		t.Fatalf("Inspect manifest mismatch:\ngot:  %+v\nwant: %+v", inspected, exported)
	}

	sink := newMemorySink()
	report, err := Import(ctx, bytes.NewReader(buf.Bytes()), sink, ImportOptions{
		Strategy: ConflictSkip,
	})
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	if report.DryRun || report.Strategy != ConflictSkip {
		t.Fatalf("unexpected report header: %+v", report)
	}
	if report.Users.Imported != 2 || report.WatchStates.Imported != 2 ||
		report.MetadataOverrides.Imported != 1 || report.Collections.Imported != 1 ||
		report.Settings.Imported != 1 {
		t.Fatalf("unexpected imported counts: %+v", report)
	}
	if sink.begun != 1 || sink.committed != 1 || sink.rolledBack != 0 {
		t.Fatalf("expected 1 transaction begin+commit, got begun=%d committed=%d rolledBack=%d", sink.begun, sink.committed, sink.rolledBack)
	}
	if sink.users["alice"].PasswordHash != "" {
		t.Fatalf("password hash must be stripped when IncludeCredentials is false")
	}
	if _, leaked := sink.settings["providers.tmdb_api_key"]; leaked {
		t.Fatalf("secret setting must not be exported in plaintext bundle")
	}
	if string(sink.settings["server.display_name"].ValueJSON) != `"Home Goby"` {
		t.Fatalf("public setting value = %s", string(sink.settings["server.display_name"].ValueJSON))
	}
	if !reflect.DeepEqual(sink.collections["Sci-Fi Favorites"], src.collections[0]) {
		t.Fatalf("collection mismatch:\ngot:  %+v\nwant: %+v", sink.collections["Sci-Fi Favorites"], src.collections[0])
	}
}

func TestAgePassphraseEncryptedRoundTripWithSecretsAndCredentials(t *testing.T) {
	ctx := context.Background()
	src := sampleSource()
	passphrase := "synthetic-logicalbackup-test-passphrase-9f21a"

	var buf bytes.Buffer
	exported, err := Export(ctx, &buf, src, ExportOptions{
		ServerID:           "srv-enc-01",
		ServerVersion:      "0.2.0-dev",
		IncludeSecrets:     true,
		IncludeCredentials: true,
		AgePassphrase:      passphrase,
		Now:                fixedClock(),
	})
	if err != nil {
		t.Fatalf("encrypted Export failed: %v", err)
	}
	if !exported.Encrypted || !exported.IncludesSecrets || !exported.IncludesCredentials {
		t.Fatalf("expected encrypted secret manifest, got %+v", exported)
	}
	if !bytes.HasPrefix(buf.Bytes(), []byte(ageHeaderIntro)) {
		t.Fatalf("expected age header prefix on encrypted bundle")
	}
	if exported.Streams[SettingsStream].RecordCount != 2 {
		t.Fatalf("expected both public and secret settings, got %d", exported.Streams[SettingsStream].RecordCount)
	}

	// Missing credentials must fail with ErrDecryptionRequired.
	if _, err := Inspect(ctx, bytes.NewReader(buf.Bytes()), ImportOptions{}); !errors.Is(err, ErrDecryptionRequired) {
		t.Fatalf("Inspect without passphrase = %v, want ErrDecryptionRequired", err)
	}

	// Wrong passphrase must fail with ErrDecryptionFailed and never touch sink.
	wrongSink := newMemorySink()
	if _, err := Import(ctx, bytes.NewReader(buf.Bytes()), wrongSink, ImportOptions{
		AgePassphrase: "wrong-passphrase-for-test",
	}); !errors.Is(err, ErrDecryptionFailed) {
		t.Fatalf("Import with wrong passphrase = %v, want ErrDecryptionFailed", err)
	}
	if wrongSink.calls != 0 {
		t.Fatalf("sink was invoked %d times despite decryption failure", wrongSink.calls)
	}

	// Correct passphrase succeeds for Inspect and Import.
	inspected, err := Inspect(ctx, bytes.NewReader(buf.Bytes()), ImportOptions{
		AgePassphrase: passphrase,
	})
	if err != nil {
		t.Fatalf("Inspect with passphrase failed: %v", err)
	}
	if !reflect.DeepEqual(inspected, exported) {
		t.Fatalf("encrypted manifest mismatch")
	}

	sink := newMemorySink()
	report, err := Import(ctx, bytes.NewReader(buf.Bytes()), sink, ImportOptions{
		AgePassphrase: passphrase,
	})
	if err != nil {
		t.Fatalf("encrypted Import failed: %v", err)
	}
	if report.Settings.Imported != 2 {
		t.Fatalf("expected 2 imported settings, got %d", report.Settings.Imported)
	}
	if sink.users["alice"].PasswordHash != src.users[0].PasswordHash {
		t.Fatalf("expected PasswordHash to round-trip when IncludeCredentials=true")
	}
	if !sink.settings["providers.tmdb_api_key"].Secret {
		t.Fatalf("expected secret setting to round-trip when IncludeSecrets=true")
	}
}

func TestAgeX25519RecipientsRoundTrip(t *testing.T) {
	ctx := context.Background()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generate x25519 identity: %v", err)
	}

	var buf bytes.Buffer
	exported, err := Export(ctx, &buf, sampleSource(), ExportOptions{
		ServerID:       "srv-x25519",
		ServerVersion:  "0.2.0-dev",
		IncludeSecrets: true,
		AgeRecipients:  []age.Recipient{id.Recipient()},
		Now:            fixedClock(),
	})
	if err != nil {
		t.Fatalf("x25519 Export failed: %v", err)
	}

	sink := newMemorySink()
	report, err := Import(ctx, bytes.NewReader(buf.Bytes()), sink, ImportOptions{
		AgeIdentities: []age.Identity{id},
	})
	if err != nil {
		t.Fatalf("x25519 Import failed: %v", err)
	}
	if !reflect.DeepEqual(report.Manifest, exported) {
		t.Fatalf("x25519 manifest mismatch")
	}
	if report.Settings.Imported != 2 {
		t.Fatalf("expected 2 settings imported, got %d", report.Settings.Imported)
	}
}

func TestEmptyDataSourceRoundTrip(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	exported, err := Export(ctx, &buf, &memorySource{}, ExportOptions{
		ServerID:      "srv-empty",
		ServerVersion: "0.2.0-dev",
		Now:           fixedClock(),
	})
	if err != nil {
		t.Fatalf("empty Export failed: %v", err)
	}
	emptyHash := sha256Hex(nil)
	for _, name := range CanonicalStreams() {
		s := exported.Streams[name]
		if s.RecordCount != 0 || s.Bytes != 0 || s.SHA256 != emptyHash {
			t.Fatalf("stream %s summary = %+v, want empty summary", name, s)
		}
	}

	inspected, err := Inspect(ctx, bytes.NewReader(buf.Bytes()), ImportOptions{})
	if err != nil {
		t.Fatalf("empty Inspect failed: %v", err)
	}
	if !reflect.DeepEqual(inspected, exported) {
		t.Fatalf("empty manifest mismatch")
	}
}

func TestSecretsRequireEncryptionGuard(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer

	if _, err := Export(ctx, &buf, sampleSource(), ExportOptions{
		IncludeSecrets: true,
		Now:            fixedClock(),
	}); !errors.Is(err, ErrSecretsRequireEncryption) {
		t.Fatalf("IncludeSecrets without encryption = %v, want ErrSecretsRequireEncryption", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected no bytes written on ErrSecretsRequireEncryption")
	}

	if _, err := Export(ctx, &buf, sampleSource(), ExportOptions{
		IncludeCredentials: true,
		Now:                fixedClock(),
	}); !errors.Is(err, ErrSecretsRequireEncryption) {
		t.Fatalf("IncludeCredentials without encryption = %v, want ErrSecretsRequireEncryption", err)
	}

	// Combining passphrase and recipients must fail with ErrInvalidInput.
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Export(ctx, &buf, sampleSource(), ExportOptions{
		AgePassphrase: "test-pass",
		AgeRecipients: []age.Recipient{id.Recipient()},
		Now:           fixedClock(),
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("combined passphrase+recipients = %v, want ErrInvalidInput", err)
	}
}

func TestTamperedNDJSONAndCiphertextRejectedWithoutCommit(t *testing.T) {
	ctx := context.Background()

	// Build a valid plaintext bundle.
	var validBuf bytes.Buffer
	if _, err := Export(ctx, &validBuf, sampleSource(), ExportOptions{
		ServerID:      "srv-tamper",
		ServerVersion: "0.2.0-dev",
		Now:           fixedClock(),
	}); err != nil {
		t.Fatalf("Export failed: %v", err)
	}

	entries := extractRawTarEntries(t, validBuf.Bytes())

	// Case 1: Flip a byte in users.ndjson keeping valid JSON ("alice" -> "alica")
	// without updating manifest.json -> must fail with ErrDigestMismatch.
	mutatedValidJSON := cloneEntries(entries)
	mutatedValidJSON[UsersStream] = bytes.Replace(mutatedValidJSON[UsersStream], []byte(`"alice"`), []byte(`"alica"`), 1)
	tampered1 := buildTarGzip(t, entryOrder(mutatedValidJSON))

	if _, err := Inspect(ctx, bytes.NewReader(tampered1), ImportOptions{}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Inspect tampered valid-JSON NDJSON = %v, want ErrDigestMismatch", err)
	}
	sink1 := newMemorySink()
	if _, err := Import(ctx, bytes.NewReader(tampered1), sink1, ImportOptions{}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Import tampered valid-JSON NDJSON = %v, want ErrDigestMismatch", err)
	}
	if sink1.calls != 0 || sink1.begun != 0 {
		t.Fatalf("tampered bundle must never invoke DataSink (calls=%d begun=%d)", sink1.calls, sink1.begun)
	}

	// Case 2: Flip a byte breaking JSON syntax in users.ndjson without updating
	// manifest.json -> must still report ErrDigestMismatch.
	mutatedBrokenJSON := cloneEntries(entries)
	mutatedBrokenJSON[UsersStream] = append([]byte{}, mutatedBrokenJSON[UsersStream]...)
	mutatedBrokenJSON[UsersStream][0] = 'X'
	tampered2 := buildTarGzip(t, entryOrder(mutatedBrokenJSON))

	if _, err := Inspect(ctx, bytes.NewReader(tampered2), ImportOptions{}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Inspect tampered broken-JSON NDJSON = %v, want ErrDigestMismatch", err)
	}

	// Case 3: Flip a byte inside an age-encrypted bundle ciphertext -> ErrDecryptionFailed.
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	var encBuf bytes.Buffer
	if _, err := Export(ctx, &encBuf, sampleSource(), ExportOptions{
		AgeRecipients: []age.Recipient{id.Recipient()},
		Now:           fixedClock(),
	}); err != nil {
		t.Fatalf("encrypted Export failed: %v", err)
	}
	encTampered := append([]byte{}, encBuf.Bytes()...)
	encTampered[len(encTampered)-1] ^= 0x55
	sink3 := newMemorySink()
	if _, err := Import(ctx, bytes.NewReader(encTampered), sink3, ImportOptions{
		AgeIdentities: []age.Identity{id},
	}); !errors.Is(err, ErrDecryptionFailed) {
		t.Fatalf("Import tampered ciphertext = %v, want ErrDecryptionFailed", err)
	}
	if sink3.calls != 0 {
		t.Fatalf("tampered encrypted bundle must never invoke DataSink")
	}

	// Case 4: Trailing bytes appended after plaintext gzip archive -> ErrInvalidBundle.
	trailing := append(append([]byte{}, validBuf.Bytes()...), []byte("trailing")...)
	if _, err := Inspect(ctx, bytes.NewReader(trailing), ImportOptions{}); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("Inspect trailing bytes after gzip = %v, want ErrInvalidBundle", err)
	}

	// Case 5: Trailing ciphertext appended after age-encrypted archive -> ErrDecryptionFailed.
	encTrailing := append(append([]byte{}, encBuf.Bytes()...), []byte("trailing")...)
	if _, err := Inspect(ctx, bytes.NewReader(encTrailing), ImportOptions{
		AgeIdentities: []age.Identity{id},
	}); !errors.Is(err, ErrDecryptionFailed) {
		t.Fatalf("Inspect trailing bytes after age = %v, want ErrDecryptionFailed", err)
	}
}

func TestCorruptTarSafetyAndLimits(t *testing.T) {
	ctx := context.Background()

	var validBuf bytes.Buffer
	if _, err := Export(ctx, &validBuf, sampleSource(), ExportOptions{
		ServerID:      "srv-safety",
		ServerVersion: "0.2.0-dev",
		Now:           fixedClock(),
	}); err != nil {
		t.Fatal(err)
	}
	base := extractRawTarEntries(t, validBuf.Bytes())

	t.Run("missing manifest", func(t *testing.T) {
		noManifest := cloneEntries(base)
		delete(noManifest, ManifestFilename)
		archive := buildTarGzip(t, []tarItem{
			{name: UsersStream, data: noManifest[UsersStream]},
			{name: WatchStateStream, data: noManifest[WatchStateStream]},
			{name: MetadataOverridesStream, data: noManifest[MetadataOverridesStream]},
			{name: CollectionsStream, data: noManifest[CollectionsStream]},
			{name: SettingsStream, data: noManifest[SettingsStream]},
		})
		if _, err := Inspect(ctx, bytes.NewReader(archive), ImportOptions{}); !errors.Is(err, ErrMissingManifest) {
			t.Fatalf("Inspect missing manifest = %v, want ErrMissingManifest", err)
		}
	})

	t.Run("path traversal header", func(t *testing.T) {
		for _, badName := range []string{"../evil", "/etc/passwd", "dir/users.ndjson", `..\evil`} {
			archive := buildTarGzip(t, []tarItem{
				{name: badName, data: []byte("boom\n")},
			})
			if _, err := Inspect(ctx, bytes.NewReader(archive), ImportOptions{}); !errors.Is(err, ErrUnsafeTarEntry) {
				t.Fatalf("Inspect(%q) = %v, want ErrUnsafeTarEntry", badName, err)
			}
		}
	})

	t.Run("symlink and directory entries rejected", func(t *testing.T) {
		symlinkArchive := buildTarGzip(t, []tarItem{
			{name: UsersStream, typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
		})
		if _, err := Inspect(ctx, bytes.NewReader(symlinkArchive), ImportOptions{}); !errors.Is(err, ErrUnsafeTarEntry) {
			t.Fatalf("Inspect symlink = %v, want ErrUnsafeTarEntry", err)
		}

		dirArchive := buildTarGzip(t, []tarItem{
			{name: UsersStream, typeflag: tar.TypeDir},
		})
		if _, err := Inspect(ctx, bytes.NewReader(dirArchive), ImportOptions{}); !errors.Is(err, ErrUnsafeTarEntry) {
			t.Fatalf("Inspect dir = %v, want ErrUnsafeTarEntry", err)
		}
	})

	t.Run("unexpected filename rejected", func(t *testing.T) {
		archive := buildTarGzip(t, []tarItem{
			{name: "extra.ndjson", data: []byte("{}\n")},
		})
		if _, err := Inspect(ctx, bytes.NewReader(archive), ImportOptions{}); !errors.Is(err, ErrUnsafeTarEntry) {
			t.Fatalf("Inspect unexpected file = %v, want ErrUnsafeTarEntry", err)
		}
	})

	t.Run("duplicate tar entry rejected", func(t *testing.T) {
		items := entryOrder(base)
		items = append([]tarItem{{name: UsersStream, data: base[UsersStream]}}, items...)
		archive := buildTarGzip(t, items)
		if _, err := Inspect(ctx, bytes.NewReader(archive), ImportOptions{}); !errors.Is(err, ErrDuplicateEntry) {
			t.Fatalf("Inspect duplicate entry = %v, want ErrDuplicateEntry", err)
		}
	})

	t.Run("oversized NDJSON record rejected", func(t *testing.T) {
		oversizedOverview := strings.Repeat("a", int(MaxRecordBytes)+64)
		oversizedLine, err := json.Marshal(CollectionRecord{
			Name:     "huge",
			Overview: oversizedOverview,
		})
		if err != nil {
			t.Fatal(err)
		}
		oversizedLine = append(oversizedLine, '\n')
		archive := buildTarGzip(t, []tarItem{
			{name: CollectionsStream, data: oversizedLine},
		})
		if _, err := Inspect(ctx, bytes.NewReader(archive), ImportOptions{}); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("Inspect oversized record = %v, want ErrLimitExceeded", err)
		}
	})

	t.Run("decompression bomb capped by MaxBundleBytes", func(t *testing.T) {
		// 2 MiB of repetitive valid NDJSON compresses to a few kilobytes in gzip
		// but must trip MaxBundleBytes = 64 KiB on decompression.
		var bigStream bytes.Buffer
		line := []byte(`{"username":"u","normalized_name":"u","is_admin":false,"is_hidden":false,"is_disabled":false,"created_at":"2026-12-09T00:00:00Z"}` + "\n")
		for bigStream.Len() < 2<<20 {
			bigStream.Write(line)
		}
		archive := buildTarGzip(t, []tarItem{
			{name: UsersStream, data: bigStream.Bytes()},
		})
		if _, err := Inspect(ctx, bytes.NewReader(archive), ImportOptions{
			MaxBundleBytes: 64 << 10,
		}); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("Inspect decompression bomb = %v, want ErrLimitExceeded", err)
		}
	})

	t.Run("plaintext bundle claiming secrets rejected", func(t *testing.T) {
		var m Manifest
		if err := json.Unmarshal(base[ManifestFilename], &m); err != nil {
			t.Fatal(err)
		}
		m.IncludesSecrets = true
		badManifest, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		items := cloneEntries(base)
		items[ManifestFilename] = badManifest
		archive := buildTarGzip(t, entryOrder(items))
		if _, err := Inspect(ctx, bytes.NewReader(archive), ImportOptions{}); !errors.Is(err, ErrSecretsRequireEncryption) {
			t.Fatalf("Inspect plaintext with includes_secrets=true = %v, want ErrSecretsRequireEncryption", err)
		}
	})

	t.Run("manifest-first bundle accepted", func(t *testing.T) {
		items := []tarItem{
			{name: ManifestFilename, data: base[ManifestFilename]},
			{name: UsersStream, data: base[UsersStream]},
			{name: WatchStateStream, data: base[WatchStateStream]},
			{name: MetadataOverridesStream, data: base[MetadataOverridesStream]},
			{name: CollectionsStream, data: base[CollectionsStream]},
			{name: SettingsStream, data: base[SettingsStream]},
		}
		archive := buildTarGzip(t, items)
		if _, err := Inspect(ctx, bytes.NewReader(archive), ImportOptions{}); err != nil {
			t.Fatalf("Inspect manifest-first archive failed: %v", err)
		}
	})

	t.Run("manifest record count mismatch rejected", func(t *testing.T) {
		var m Manifest
		if err := json.Unmarshal(base[ManifestFilename], &m); err != nil {
			t.Fatal(err)
		}
		s := m.Streams[UsersStream]
		s.RecordCount = 999
		m.Streams[UsersStream] = s
		badManifest, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		items := cloneEntries(base)
		items[ManifestFilename] = badManifest
		archive := buildTarGzip(t, entryOrder(items))
		if _, err := Inspect(ctx, bytes.NewReader(archive), ImportOptions{}); !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("Inspect record count mismatch = %v, want ErrDigestMismatch", err)
		}
	})

	t.Run("unsupported format version rejected", func(t *testing.T) {
		var m Manifest
		if err := json.Unmarshal(base[ManifestFilename], &m); err != nil {
			t.Fatal(err)
		}
		m.FormatVersion = "goby.logical.v99"
		badManifest, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		items := cloneEntries(base)
		items[ManifestFilename] = badManifest
		archive := buildTarGzip(t, entryOrder(items))
		if _, err := Inspect(ctx, bytes.NewReader(archive), ImportOptions{}); !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("Inspect unsupported version = %v, want ErrUnsupportedFormat", err)
		}
	})

	t.Run("oversized age header rejected before KDF", func(t *testing.T) {
		var huge bytes.Buffer
		huge.WriteString(ageHeaderIntro)
		huge.Write(bytes.Repeat([]byte("-> x "), (MaxAgeHeaderBytes/5)+100))
		huge.WriteString("\n")
		if _, err := Inspect(ctx, bytes.NewReader(huge.Bytes()), ImportOptions{
			AgePassphrase: "unused-before-header-limit",
		}); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("Inspect oversized age header = %v, want ErrLimitExceeded", err)
		}
	})

	t.Run("valid digest over invalid NDJSON rejected without commit", func(t *testing.T) {
		badUsers := []byte("{\"username\":\"\"}\n")
		var m Manifest
		if err := json.Unmarshal(base[ManifestFilename], &m); err != nil {
			t.Fatal(err)
		}
		m.Streams[UsersStream] = StreamSummary{
			RecordCount: 1,
			SHA256:      sha256Hex(badUsers),
			Bytes:       int64(len(badUsers)),
		}
		goodManifest, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		items := cloneEntries(base)
		items[UsersStream] = badUsers
		items[ManifestFilename] = goodManifest
		archive := buildTarGzip(t, entryOrder(items))
		sink := newMemorySink()
		if _, err := Import(ctx, bytes.NewReader(archive), sink, ImportOptions{}); !errors.Is(err, ErrInvalidBundle) {
			t.Fatalf("Import invalid NDJSON with matching digest = %v, want ErrInvalidBundle", err)
		}
		if sink.calls != 0 || sink.begun != 0 {
			t.Fatalf("invalid NDJSON must never invoke DataSink")
		}
	})
}

func TestDryRunAndConflictStrategies(t *testing.T) {
	ctx := context.Background()
	src := sampleSource()

	var buf bytes.Buffer
	if _, err := Export(ctx, &buf, src, ExportOptions{
		ServerID:      "srv-strategy",
		ServerVersion: "0.2.0-dev",
		Now:           fixedClock(),
	}); err != nil {
		t.Fatal(err)
	}

	// DryRun with nil sink succeeds and reports DryRun counts.
	dryReport, err := Import(ctx, bytes.NewReader(buf.Bytes()), nil, ImportOptions{
		DryRun:   true,
		Strategy: ConflictMergeLatest,
	})
	if err != nil {
		t.Fatalf("DryRun Import(nil sink) failed: %v", err)
	}
	if !dryReport.DryRun || dryReport.Users.DryRun != 2 || dryReport.WatchStates.DryRun != 2 ||
		dryReport.MetadataOverrides.DryRun != 1 || dryReport.Collections.DryRun != 1 ||
		dryReport.Settings.DryRun != 1 {
		t.Fatalf("unexpected DryRun report: %+v", dryReport)
	}

	// DryRun with non-nil sink must never mutate sink.
	sink := newMemorySink()
	if _, err := Import(ctx, bytes.NewReader(buf.Bytes()), sink, ImportOptions{DryRun: true}); err != nil {
		t.Fatalf("DryRun Import(non-nil sink) failed: %v", err)
	}
	if sink.calls != 0 || sink.begun != 0 {
		t.Fatalf("DryRun must not invoke sink (calls=%d begun=%d)", sink.calls, sink.begun)
	}

	// Initial import populates sink.
	firstReport, err := Import(ctx, bytes.NewReader(buf.Bytes()), sink, ImportOptions{Strategy: ConflictSkip})
	if err != nil {
		t.Fatalf("initial Import failed: %v", err)
	}
	if firstReport.Users.Imported != 2 || firstReport.WatchStates.Imported != 2 {
		t.Fatalf("unexpected initial import counts: %+v", firstReport)
	}

	// Re-import with ConflictSkip skips everything.
	skipReport, err := Import(ctx, bytes.NewReader(buf.Bytes()), sink, ImportOptions{Strategy: ConflictSkip})
	if err != nil {
		t.Fatalf("ConflictSkip Import failed: %v", err)
	}
	if skipReport.Users.Skipped != 2 || skipReport.WatchStates.Skipped != 2 ||
		skipReport.MetadataOverrides.Skipped != 1 || skipReport.Collections.Skipped != 1 ||
		skipReport.Settings.Skipped != 1 {
		t.Fatalf("unexpected ConflictSkip report: %+v", skipReport)
	}

	// Modify watch state on sink to have an older timestamp for alice and a newer
	// timestamp for bob, then import with ConflictMergeLatest.
	aliceKey := watchStateKey(src.watchStates[0])
	bobKey := watchStateKey(src.watchStates[1])

	olderAlice := sink.watchStates[aliceKey]
	olderAlice.LastPlayedAt = olderAlice.LastPlayedAt.Add(-48 * time.Hour)
	olderAlice.PlaybackPositionTicks = 5000
	olderAlice.PlayCount = 1
	sink.watchStates[aliceKey] = olderAlice

	newerBob := sink.watchStates[bobKey]
	newerBob.LastPlayedAt = newerBob.LastPlayedAt.Add(24 * time.Hour)
	newerBob.PlaybackPositionTicks = 99999999
	newerBob.Played = true
	newerBob.PlayCount = 3
	sink.watchStates[bobKey] = newerBob

	mergeReport, err := Import(ctx, bytes.NewReader(buf.Bytes()), sink, ImportOptions{Strategy: ConflictMergeLatest})
	if err != nil {
		t.Fatalf("ConflictMergeLatest Import failed: %v", err)
	}
	if mergeReport.WatchStates.Updated != 1 || mergeReport.WatchStates.Skipped != 1 {
		t.Fatalf("expected 1 watch state updated (alice) and 1 skipped (bob), got %+v", mergeReport.WatchStates)
	}
	if sink.watchStates[aliceKey].PlaybackPositionTicks != 120000000 || sink.watchStates[aliceKey].PlayCount != 2 {
		t.Fatalf("alice watch state did not merge newer incoming: %+v", sink.watchStates[aliceKey])
	}
	if sink.watchStates[bobKey].PlaybackPositionTicks != 99999999 || sink.watchStates[bobKey].PlayCount != 3 || !sink.watchStates[bobKey].Played {
		t.Fatalf("bob newer watch state was overwritten: %+v", sink.watchStates[bobKey])
	}

	// ConflictOverwrite replaces existing records across every category.
	overwriteReport, err := Import(ctx, bytes.NewReader(buf.Bytes()), sink, ImportOptions{Strategy: ConflictOverwrite})
	if err != nil {
		t.Fatalf("ConflictOverwrite Import failed: %v", err)
	}
	if overwriteReport.Users.Updated != 2 || overwriteReport.WatchStates.Updated != 2 ||
		overwriteReport.MetadataOverrides.Updated != 1 || overwriteReport.Collections.Updated != 1 ||
		overwriteReport.Settings.Updated != 1 {
		t.Fatalf("unexpected ConflictOverwrite report: %+v", overwriteReport)
	}
	if sink.watchStates[bobKey].PlaybackPositionTicks != 45000000 || sink.watchStates[bobKey].Played {
		t.Fatalf("ConflictOverwrite did not replace bob watch state: %+v", sink.watchStates[bobKey])
	}
}

func TestTransactionalRollbackOnSinkError(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	if _, err := Export(ctx, &buf, sampleSource(), ExportOptions{Now: fixedClock()}); err != nil {
		t.Fatal(err)
	}

	sink := newMemorySink()
	sink.failOnSetting = "server.display_name"
	if _, err := Import(ctx, bytes.NewReader(buf.Bytes()), sink, ImportOptions{}); err == nil {
		t.Fatalf("expected injected sink failure")
	}
	if sink.begun != 1 || sink.committed != 0 || sink.rolledBack != 1 {
		t.Fatalf("expected rollback on sink error, got begun=%d committed=%d rolledBack=%d", sink.begun, sink.committed, sink.rolledBack)
	}
}

func TestMergeWatchStateDeterministicSemantics(t *testing.T) {
	tEarly := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	tLate := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	t.Run("newer LastPlayedAt wins position while preserving monotonic played/favorite/count", func(t *testing.T) {
		existing := WatchStateRecord{
			Username:              "alice",
			MediaType:             "Movie",
			LibraryName:           "Movies",
			RelativePath:          "a.mkv",
			ProviderIDs:           map[string]string{"imdb": "tt1"},
			Played:                true,
			IsFavorite:            true,
			PlaybackPositionTicks: 100,
			PlayCount:             5,
			LastPlayedAt:          tEarly,
		}
		incoming := WatchStateRecord{
			Username:              "alice",
			MediaType:             "Movie",
			LibraryName:           "Movies",
			RelativePath:          "a.mkv",
			ProviderIDs:           map[string]string{"tmdb": "42"},
			Played:                false,
			IsFavorite:            false,
			PlaybackPositionTicks: 350,
			PlayCount:             2,
			LastPlayedAt:          tLate,
		}

		ab := MergeWatchState(existing, incoming)
		ba := MergeWatchState(incoming, existing)

		if !ab.LastPlayedAt.Equal(tLate) || ab.PlaybackPositionTicks != 350 {
			t.Fatalf("expected newer timestamp & position, got %+v", ab)
		}
		if !ab.Played || !ab.IsFavorite || ab.PlayCount != 5 {
			t.Fatalf("monotonic fields lost: %+v", ab)
		}
		if ab.ProviderIDs["imdb"] != "tt1" || ab.ProviderIDs["tmdb"] != "42" {
			t.Fatalf("provider IDs not merged: %+v", ab.ProviderIDs)
		}
		// Commutativity on playback state and merged provider IDs.
		if !reflect.DeepEqual(ab, ba) {
			t.Fatalf("MergeWatchState not commutative:\nab=%+v\nba=%+v", ab, ba)
		}
		// Idempotency.
		if !reflect.DeepEqual(MergeWatchState(ab, ab), ab) {
			t.Fatalf("MergeWatchState not idempotent")
		}
		// Original maps must not be mutated.
		if len(existing.ProviderIDs) != 1 || len(incoming.ProviderIDs) != 1 {
			t.Fatalf("input ProviderIDs maps were mutated")
		}
	})

	t.Run("equal timestamps break ties by PlayCount, Played, then PositionTicks", func(t *testing.T) {
		base := WatchStateRecord{
			Username:              "u",
			RelativePath:          "x.mkv",
			PlaybackPositionTicks: 200,
			PlayCount:             1,
			Played:                false,
			LastPlayedAt:          tEarly,
		}
		higherCount := base
		higherCount.PlayCount = 3
		higherCount.PlaybackPositionTicks = 50
		got := MergeWatchState(base, higherCount)
		if got.PlayCount != 3 || got.PlaybackPositionTicks != 50 {
			t.Fatalf("higher PlayCount tie-breaker failed: %+v", got)
		}

		playedWin := base
		playedWin.Played = true
		playedWin.PlaybackPositionTicks = 10
		got = MergeWatchState(base, playedWin)
		if !got.Played || got.PlaybackPositionTicks != 10 {
			t.Fatalf("Played tie-breaker failed: %+v", got)
		}

		higherPos := base
		higherPos.PlaybackPositionTicks = 900
		got = MergeWatchState(base, higherPos)
		if got.PlaybackPositionTicks != 900 {
			t.Fatalf("PositionTicks tie-breaker failed: %+v", got)
		}
	})

	t.Run("non-zero timestamp beats zero timestamp", func(t *testing.T) {
		zeroRec := WatchStateRecord{
			Username:              "u",
			RelativePath:          "z.mkv",
			PlaybackPositionTicks: 500,
		}
		realRec := WatchStateRecord{
			Username:              "u",
			RelativePath:          "z.mkv",
			PlaybackPositionTicks: 120,
			LastPlayedAt:          tEarly,
		}
		got := MergeWatchState(zeroRec, realRec)
		if !got.LastPlayedAt.Equal(tEarly) || got.PlaybackPositionTicks != 120 {
			t.Fatalf("non-zero timestamp did not beat zero: %+v", got)
		}
	})
}

func TestContextCancellationAndConcurrencyRace(t *testing.T) {
	// Pre-cancelled context.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	var discard bytes.Buffer
	if _, err := Export(canceled, &discard, sampleSource(), ExportOptions{Now: fixedClock()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Export(canceled) = %v, want context.Canceled", err)
	}
	if _, err := Inspect(canceled, bytes.NewReader(nil), ImportOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Inspect(canceled) = %v, want context.Canceled", err)
	}
	if _, err := Import(canceled, bytes.NewReader(nil), newMemorySink(), ImportOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Import(canceled) = %v, want context.Canceled", err)
	}

	// Mid-stream cancellation during Export.
	midCtx, midCancel := context.WithCancel(context.Background())
	src := sampleSource()
	src.onUser = func(index int) error {
		if index == 1 {
			midCancel()
		}
		return nil
	}
	if _, err := Export(midCtx, &discard, src, ExportOptions{Now: fixedClock()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-stream Export cancel = %v, want context.Canceled", err)
	}

	// Concurrent Export, Inspect, and Import under -race.
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	sharedSrc := sampleSource()

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			var b bytes.Buffer
			opts := ExportOptions{
				ServerID:      "srv-race",
				ServerVersion: "0.2.0-dev",
				Now:           fixedClock(),
			}
			impOpts := ImportOptions{Strategy: ConflictMergeLatest}
			if worker%2 == 0 {
				opts.IncludeSecrets = true
				opts.AgeRecipients = []age.Recipient{id.Recipient()}
				impOpts.AgeIdentities = []age.Identity{id}
			}
			if _, err := Export(context.Background(), &b, sharedSrc, opts); err != nil {
				errCh <- err
				return
			}
			if _, err := Inspect(context.Background(), bytes.NewReader(b.Bytes()), impOpts); err != nil {
				errCh <- err
				return
			}
			sink := newMemorySink()
			if _, err := Import(context.Background(), bytes.NewReader(b.Bytes()), sink, impOpts); err != nil {
				errCh <- err
				return
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent worker failed: %v", err)
	}
}

// --- test helpers ---

type tarItem struct {
	name     string
	typeflag byte
	linkname string
	data     []byte
}

func buildTarGzip(t *testing.T, items []tarItem) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, it := range items {
		tf := it.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		size := int64(len(it.data))
		if tf != tar.TypeReg {
			size = 0
		}
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tf,
			Name:     it.name,
			Linkname: it.linkname,
			Mode:     0600,
			Size:     size,
			ModTime:  time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatalf("write tar header %q: %v", it.name, err)
		}
		if size > 0 {
			if _, err := tw.Write(it.data); err != nil {
				t.Fatalf("write tar body %q: %v", it.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func extractRawTarEntries(t *testing.T, archive []byte) map[string][]byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("gzip open: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	out := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("tar read %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = data
	}
	return out
}

func cloneEntries(in map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(in))
	for k, v := range in {
		out[k] = append([]byte{}, v...)
	}
	return out
}

func entryOrder(m map[string][]byte) []tarItem {
	order := append(CanonicalStreams(), ManifestFilename)
	items := make([]tarItem, 0, len(order))
	for _, name := range order {
		if data, ok := m[name]; ok {
			items = append(items, tarItem{name: name, data: data})
		}
	}
	return items
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
