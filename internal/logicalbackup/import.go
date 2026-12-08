package logicalbackup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"filippo.io/age"
)

const (
	ageHeaderIntro = "age-encryption.org/v1\n"
	tarBlockBytes  = 512
)

// ImportOptions configures Inspect and Import operations.
type ImportOptions struct {
	DryRun         bool
	Strategy       ConflictStrategy
	AgePassphrase  string
	AgeIdentities  []age.Identity
	MaxBundleBytes int64
}

// Inspect validates a logical backup bundle end-to-end (optional age
// decryption, gzip integrity, tar entry safety, NDJSON schema/limits, and exact
// SHA-256, byte length, and record count matching against manifest.json) while
// discarding record payloads in O(1) record memory.
//
// Inspect never returns an unverified or partial Manifest.
func Inspect(ctx context.Context, r io.Reader, opts ImportOptions) (Manifest, error) {
	if _, err := normalizeImportOptions(ctx, r, nil, opts, true); err != nil {
		return Manifest{}, err
	}
	staged, err := verifyAndStage(ctx, r, opts, false)
	if err != nil {
		return Manifest{}, err
	}
	return staged.manifest, nil
}

// Import performs a two-phase verified import of a logical backup bundle:
//
//   - Phase 1 decrypts (if encrypted), decompresses, enforces tar and size/line
//     limits, validates every NDJSON record, verifies exact tar/gzip/age EOF,
//     and checks every stream's observed SHA-256 digest, byte length, and
//     record count against manifest.json.
//   - Phase 2 applies verified records to sink in dependency order (users,
//     settings, metadata overrides, collections, watch states). If Phase 1
//     fails for any reason (tampering, digest mismatch, truncation, unsafe tar
//     entry, wrong passphrase, limit exceeded), sink is never invoked.
//
// When opts.DryRun is true, Phase 1 still runs full cryptographic and schema
// verification, sink is never mutated (and may be nil), and per-category DryRun
// counts are returned in ImportReport.
func Import(ctx context.Context, r io.Reader, sink DataSink, opts ImportOptions) (ImportReport, error) {
	strategy, err := normalizeImportOptions(ctx, r, sink, opts, false)
	if err != nil {
		return ImportReport{}, err
	}

	staged, err := verifyAndStage(ctx, r, opts, !opts.DryRun)
	if err != nil {
		return ImportReport{}, err
	}

	report := ImportReport{
		Manifest: staged.manifest,
		DryRun:   opts.DryRun,
		Strategy: strategy,
	}

	if opts.DryRun {
		report.Users.DryRun = staged.manifest.Streams[UsersStream].RecordCount
		report.WatchStates.DryRun = staged.manifest.Streams[WatchStateStream].RecordCount
		report.MetadataOverrides.DryRun = staged.manifest.Streams[MetadataOverridesStream].RecordCount
		report.Collections.DryRun = staged.manifest.Streams[CollectionsStream].RecordCount
		report.Settings.DryRun = staged.manifest.Streams[SettingsStream].RecordCount
		return report, nil
	}

	txSink, isTx := sink.(TransactionalSink)
	if isTx {
		if err := txSink.BeginImport(ctx); err != nil {
			return ImportReport{}, err
		}
	}

	rollback := func(cause error) (ImportReport, error) {
		if isTx {
			_ = txSink.RollbackImport(context.WithoutCancel(ctx))
		}
		return ImportReport{}, cause
	}

	for _, rec := range staged.users {
		if err := ctx.Err(); err != nil {
			return rollback(err)
		}
		action, err := sink.ImportUser(ctx, rec, strategy)
		if err != nil {
			return rollback(err)
		}
		if err := recordAction(&report.Users, action); err != nil {
			return rollback(err)
		}
	}

	for _, rec := range staged.settings {
		if err := ctx.Err(); err != nil {
			return rollback(err)
		}
		action, err := sink.ImportSetting(ctx, rec, strategy)
		if err != nil {
			return rollback(err)
		}
		if err := recordAction(&report.Settings, action); err != nil {
			return rollback(err)
		}
	}

	for _, rec := range staged.metadataOverrides {
		if err := ctx.Err(); err != nil {
			return rollback(err)
		}
		action, err := sink.ImportMetadataOverride(ctx, rec, strategy)
		if err != nil {
			return rollback(err)
		}
		if err := recordAction(&report.MetadataOverrides, action); err != nil {
			return rollback(err)
		}
	}

	for _, rec := range staged.collections {
		if err := ctx.Err(); err != nil {
			return rollback(err)
		}
		action, err := sink.ImportCollection(ctx, rec, strategy)
		if err != nil {
			return rollback(err)
		}
		if err := recordAction(&report.Collections, action); err != nil {
			return rollback(err)
		}
	}

	for _, rec := range staged.watchStates {
		if err := ctx.Err(); err != nil {
			return rollback(err)
		}
		action, err := sink.ImportWatchState(ctx, rec, strategy)
		if err != nil {
			return rollback(err)
		}
		if err := recordAction(&report.WatchStates, action); err != nil {
			return rollback(err)
		}
	}

	if err := ctx.Err(); err != nil {
		return rollback(err)
	}
	if isTx {
		if err := txSink.CommitImport(ctx); err != nil {
			return rollback(err)
		}
	}
	return report, nil
}

// MergeWatchState deterministically merges two WatchStateRecord values under
// ConflictMergeLatest semantics without mutating either input.
//
// Playback position and LastPlayedAt follow whichever record has the strictly
// newer LastPlayedAt. Played, IsFavorite, and PlayCount merge monotonically so
// watch progress is never lost. Equal timestamps (including both zero) break
// ties deterministically by higher PlayCount, then Played == true, then higher
// PlaybackPositionTicks.
func MergeWatchState(existing, incoming WatchStateRecord) WatchStateRecord {
	merged := existing
	if merged.Username == "" {
		merged.Username = incoming.Username
	}
	if merged.MediaType == "" {
		merged.MediaType = incoming.MediaType
	}
	if merged.LibraryName == "" {
		merged.LibraryName = incoming.LibraryName
	}
	if merged.RelativePath == "" {
		merged.RelativePath = incoming.RelativePath
	}
	merged.ProviderIDs = mergeProviderIDs(existing.ProviderIDs, incoming.ProviderIDs)

	merged.Played = existing.Played || incoming.Played
	merged.IsFavorite = existing.IsFavorite || incoming.IsFavorite
	if incoming.PlayCount > existing.PlayCount {
		merged.PlayCount = incoming.PlayCount
	} else {
		merged.PlayCount = existing.PlayCount
	}

	switch {
	case incoming.LastPlayedAt.After(existing.LastPlayedAt):
		merged.LastPlayedAt = incoming.LastPlayedAt.UTC()
		merged.PlaybackPositionTicks = incoming.PlaybackPositionTicks
	case existing.LastPlayedAt.After(incoming.LastPlayedAt):
		merged.LastPlayedAt = existing.LastPlayedAt.UTC()
		merged.PlaybackPositionTicks = existing.PlaybackPositionTicks
	default:
		if !existing.LastPlayedAt.IsZero() {
			merged.LastPlayedAt = existing.LastPlayedAt.UTC()
		} else if !incoming.LastPlayedAt.IsZero() {
			merged.LastPlayedAt = incoming.LastPlayedAt.UTC()
		} else {
			merged.LastPlayedAt = time.Time{}
		}
		switch {
		case incoming.PlayCount > existing.PlayCount:
			merged.PlaybackPositionTicks = incoming.PlaybackPositionTicks
		case existing.PlayCount > incoming.PlayCount:
			merged.PlaybackPositionTicks = existing.PlaybackPositionTicks
		case incoming.Played != existing.Played:
			if incoming.Played {
				merged.PlaybackPositionTicks = incoming.PlaybackPositionTicks
			} else {
				merged.PlaybackPositionTicks = existing.PlaybackPositionTicks
			}
		case incoming.PlaybackPositionTicks > existing.PlaybackPositionTicks:
			merged.PlaybackPositionTicks = incoming.PlaybackPositionTicks
		default:
			merged.PlaybackPositionTicks = existing.PlaybackPositionTicks
		}
	}

	return merged
}

func mergeProviderIDs(existing, incoming map[string]string) map[string]string {
	if len(existing) == 0 && len(incoming) == 0 {
		return nil
	}
	out := make(map[string]string, len(existing)+len(incoming))
	for k, v := range incoming {
		out[k] = v
	}
	for k, v := range existing {
		out[k] = v
	}
	return out
}

func recordAction(cat *CategoryReport, action ApplyAction) error {
	switch action {
	case ActionImported:
		cat.Imported++
	case ActionUpdated:
		cat.Updated++
	case ActionSkipped:
		cat.Skipped++
	default:
		return fmt.Errorf("%w: unknown apply action %q", ErrInvalidInput, action)
	}
	return nil
}

func normalizeImportOptions(ctx context.Context, r io.Reader, sink DataSink, opts ImportOptions, inspectOnly bool) (ConflictStrategy, error) {
	if ctx == nil || r == nil {
		return "", ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if opts.MaxBundleBytes < 0 {
		return "", fmt.Errorf("%w: negative max bundle bytes", ErrInvalidInput)
	}
	if opts.AgePassphrase != "" {
		if len(opts.AgePassphrase) > MaxPassphraseBytes || !utf8.ValidString(opts.AgePassphrase) {
			return "", fmt.Errorf("%w: invalid age passphrase", ErrInvalidInput)
		}
	}
	for _, id := range opts.AgeIdentities {
		if id == nil {
			return "", fmt.Errorf("%w: nil age identity", ErrInvalidInput)
		}
	}

	strategy := opts.Strategy
	if strategy == "" {
		strategy = ConflictSkip
	}
	switch strategy {
	case ConflictSkip, ConflictOverwrite, ConflictMergeLatest:
	default:
		return "", fmt.Errorf("%w: unsupported conflict strategy %q", ErrInvalidInput, strategy)
	}

	if !inspectOnly && !opts.DryRun && sink == nil {
		return "", fmt.Errorf("%w: nil DataSink for non-dry-run import", ErrInvalidInput)
	}
	return strategy, nil
}

type stagedBundle struct {
	manifest          Manifest
	users             []UserRecord
	watchStates       []WatchStateRecord
	metadataOverrides []MetadataOverrideRecord
	collections       []CollectionRecord
	settings          []SettingRecord
}

func verifyAndStage(ctx context.Context, r io.Reader, opts ImportOptions, collectRecords bool) (*stagedBundle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	maxBundle := opts.MaxBundleBytes
	if maxBundle == 0 {
		maxBundle = MaxBundleBytes
	}

	// Allow modest framing overhead (age header + gzip/tar headers) on the outer
	// raw stream while strictly bounding the decompressed tar stream at maxBundle.
	rawCap := maxBundle + (64 << 10)
	if rawCap < maxBundle {
		rawCap = maxBundle
	}
	rawBudget := &budgetReader{
		source:    &contextReader{ctx: ctx, source: r},
		remaining: rawCap,
	}

	// Peek the outer framing magic to distinguish age-encrypted vs plaintext gzip.
	var prefixBuf [len(ageHeaderIntro)]byte
	n, readErr := io.ReadFull(rawBudget, prefixBuf[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, classifyReadErr(ctx, readErr, nil)
	}
	prefix := prefixBuf[:n]

	var (
		wasEncrypted  bool
		compressedSrc io.Reader
		authTracker   *authTrackingReader
	)

	switch {
	case bytes.Equal(prefix, []byte(ageHeaderIntro)):
		wasEncrypted = true
		if opts.AgePassphrase == "" && len(opts.AgeIdentities) == 0 {
			return nil, ErrDecryptionRequired
		}
		header, err := readAgeHeaderRest(rawBudget, prefix, MaxAgeHeaderBytes)
		if err != nil {
			return nil, classifyReadErr(ctx, err, nil)
		}
		identities := make([]age.Identity, 0, len(opts.AgeIdentities)+1)
		identities = append(identities, opts.AgeIdentities...)
		if opts.AgePassphrase != "" {
			scryptID, err := age.NewScryptIdentity(opts.AgePassphrase)
			if err != nil {
				return nil, fmt.Errorf("%w: configure scrypt identity: %v", ErrInvalidInput, err)
			}
			scryptID.SetMaxWorkFactor(MaxScryptWorkFactor)
			identities = append(identities, scryptID)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		decrypted, err := age.Decrypt(io.MultiReader(bytes.NewReader(header), rawBudget), identities...)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if errors.Is(err, ErrLimitExceeded) {
				return nil, ErrLimitExceeded
			}
			return nil, ErrDecryptionFailed
		}
		authTracker = &authTrackingReader{ctx: ctx, src: decrypted}
		compressedSrc = authTracker

	case len(prefix) >= 2 && prefix[0] == 0x1f && prefix[1] == 0x8b:
		wasEncrypted = false
		compressedSrc = io.MultiReader(bytes.NewReader(prefix), rawBudget)

	default:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("%w: unrecognized archive header", ErrInvalidBundle)
	}

	// Wrap compressedSrc in a caller-owned bufio.Reader (which implements
	// io.ByteReader) so compress/gzip uses it directly instead of allocating a
	// private read-ahead buffer that could silently swallow trailing bytes.
	compressedBuf := bufio.NewReaderSize(compressedSrc, 32<<10)
	gz, err := gzip.NewReader(compressedBuf)
	if err != nil {
		return nil, classifyReadErr(ctx, err, authTracker)
	}
	gz.Multistream(false)

	tarSource := &budgetReader{
		source:    &contextReader{ctx: ctx, source: gz},
		remaining: maxBundle,
	}
	tr := tar.NewReader(tarSource)

	var (
		staged           = &stagedBundle{}
		seen             = make(map[string]bool, len(canonicalStreams)+1)
		observed         = make(map[string]StreamSummary, len(canonicalStreams))
		manifest         *Manifest
		firstParseErr    error
		sawSecretSetting bool
		sawPasswordHash  bool
	)

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, classifyReadErr(ctx, err, authTracker)
		}

		if err := validateTarHeader(hdr); err != nil {
			return nil, err
		}
		if seen[hdr.Name] {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateEntry, hdr.Name)
		}
		seen[hdr.Name] = true

		if hdr.Name == ManifestFilename {
			if hdr.Size > MaxManifestBytes {
				return nil, fmt.Errorf("%w: manifest exceeds %d bytes", ErrLimitExceeded, MaxManifestBytes)
			}
			data, err := io.ReadAll(io.LimitReader(tr, MaxManifestBytes+1))
			if err != nil {
				return nil, classifyReadErr(ctx, err, authTracker)
			}
			if int64(len(data)) > MaxManifestBytes {
				return nil, fmt.Errorf("%w: manifest exceeds %d bytes", ErrLimitExceeded, MaxManifestBytes)
			}
			if int64(len(data)) != hdr.Size {
				return nil, fmt.Errorf("%w: truncated manifest", ErrInvalidBundle)
			}
			var decoded Manifest
			if err := decodeStrictJSON(data, &decoded); err != nil {
				return nil, fmt.Errorf("%w: decode manifest: %v", ErrInvalidBundle, err)
			}
			manifest = &decoded
			continue
		}

		if hdr.Size > maxBundle {
			return nil, fmt.Errorf("%w: stream %s exceeds bundle limit", ErrLimitExceeded, hdr.Name)
		}

		summary, streamFlags, parseErr, err := readAndVerifyStream(ctx, tr, hdr, staged, collectRecords, authTracker)
		if err != nil {
			return nil, err
		}
		if parseErr != nil && firstParseErr == nil {
			firstParseErr = parseErr
		}
		if streamFlags.sawSecretSetting {
			sawSecretSetting = true
		}
		if streamFlags.sawPasswordHash {
			sawPasswordHash = true
		}
		observed[hdr.Name] = summary
	}

	// Drain remaining tar end-of-archive zero padding (at most two 512-byte
	// zero blocks) and reject any non-zero trailing payload inside gzip.
	if err := drainTarEOFZeroes(tarSource); err != nil {
		return nil, classifyReadErr(ctx, err, authTracker)
	}

	// Verify gzip CRC32 and ISIZE trailer.
	if err := gz.Close(); err != nil {
		return nil, classifyReadErr(ctx, err, authTracker)
	}

	// Verify exact EOF on the underlying compressed/decrypted stream. For age
	// streams this also forces final authenticated STREAM EOF verification.
	if err := requireExactEOF(compressedBuf); err != nil {
		return nil, classifyReadErr(ctx, err, authTracker)
	}
	if wasEncrypted {
		if err := requireExactEOF(rawBudget); err != nil {
			return nil, classifyReadErr(ctx, err, authTracker)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if manifest == nil {
		return nil, ErrMissingManifest
	}
	if err := validateManifestAndDigests(*manifest, observed, wasEncrypted, sawSecretSetting, sawPasswordHash); err != nil {
		return nil, err
	}
	if firstParseErr != nil {
		return nil, firstParseErr
	}

	staged.manifest = *manifest
	return staged, nil
}

type streamInspectFlags struct {
	sawSecretSetting bool
	sawPasswordHash  bool
}

func readAndVerifyStream(
	ctx context.Context,
	tr io.Reader,
	hdr *tar.Header,
	staged *stagedBundle,
	collectRecords bool,
	authTracker *authTrackingReader,
) (StreamSummary, streamInspectFlags, error, error) {
	hasher := sha256.New()
	cr := &countingReader{src: io.TeeReader(tr, hasher)}
	br := bufio.NewReaderSize(cr, 32<<10)

	var (
		records       int64
		flags         streamInspectFlags
		firstParseErr error
	)

	for {
		if err := ctx.Err(); err != nil {
			return StreamSummary{}, flags, nil, err
		}
		line, err := readNDJSONLine(br, MaxRecordBytes)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return StreamSummary{}, flags, nil, classifyReadErr(ctx, err, authTracker)
		}
		if records >= MaxRecordsPerStream {
			return StreamSummary{}, flags, nil, fmt.Errorf("%w: stream %s exceeds %d records", ErrLimitExceeded, hdr.Name, MaxRecordsPerStream)
		}
		records++

		if firstParseErr != nil {
			// A syntax/schema error already occurred in this stream; keep
			// reading lines within bounds so we compute the full stream SHA-256
			// and accurately surface ErrDigestMismatch if the stream was tampered.
			continue
		}

		if err := decodeStreamRecord(hdr.Name, line, staged, collectRecords, &flags); err != nil {
			firstParseErr = err
		}
	}

	if cr.n != hdr.Size {
		return StreamSummary{}, flags, nil, fmt.Errorf("%w: stream %s size mismatch", ErrInvalidBundle, hdr.Name)
	}

	return StreamSummary{
		RecordCount: records,
		SHA256:      hex.EncodeToString(hasher.Sum(nil)),
		Bytes:       cr.n,
	}, flags, firstParseErr, nil
}

func decodeStreamRecord(
	streamName string,
	line []byte,
	staged *stagedBundle,
	collectRecords bool,
	flags *streamInspectFlags,
) error {
	switch streamName {
	case UsersStream:
		var rec UserRecord
		if err := decodeStrictJSON(line, &rec); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrInvalidBundle, streamName, err)
		}
		if err := validateUserRecord(rec); err != nil {
			return err
		}
		if rec.PasswordHash != "" {
			flags.sawPasswordHash = true
		}
		if !rec.CreatedAt.IsZero() {
			rec.CreatedAt = rec.CreatedAt.UTC()
		}
		if collectRecords {
			staged.users = append(staged.users, rec)
		}
	case WatchStateStream:
		var rec WatchStateRecord
		if err := decodeStrictJSON(line, &rec); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrInvalidBundle, streamName, err)
		}
		if err := validateWatchStateRecord(rec); err != nil {
			return err
		}
		if !rec.LastPlayedAt.IsZero() {
			rec.LastPlayedAt = rec.LastPlayedAt.UTC()
		}
		if collectRecords {
			staged.watchStates = append(staged.watchStates, rec)
		}
	case MetadataOverridesStream:
		var rec MetadataOverrideRecord
		if err := decodeStrictJSON(line, &rec); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrInvalidBundle, streamName, err)
		}
		if err := validateMetadataOverrideRecord(rec); err != nil {
			return err
		}
		if collectRecords {
			staged.metadataOverrides = append(staged.metadataOverrides, rec)
		}
	case CollectionsStream:
		var rec CollectionRecord
		if err := decodeStrictJSON(line, &rec); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrInvalidBundle, streamName, err)
		}
		if err := validateCollectionRecord(rec); err != nil {
			return err
		}
		if collectRecords {
			staged.collections = append(staged.collections, rec)
		}
	case SettingsStream:
		var rec SettingRecord
		if err := decodeStrictJSON(line, &rec); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrInvalidBundle, streamName, err)
		}
		if err := validateSettingRecord(rec); err != nil {
			return err
		}
		if rec.Secret {
			flags.sawSecretSetting = true
		}
		if collectRecords {
			staged.settings = append(staged.settings, rec)
		}
	default:
		return fmt.Errorf("%w: unexpected stream %q", ErrUnsafeTarEntry, streamName)
	}
	return nil
}

func validateTarHeader(hdr *tar.Header) error {
	name := hdr.Name
	if name == "" ||
		strings.Contains(name, "..") ||
		strings.HasPrefix(name, "/") ||
		strings.HasPrefix(name, "\\") ||
		strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("%w: unsafe member name %q", ErrUnsafeTarEntry, name)
	}
	if hdr.Typeflag != tar.TypeReg || hdr.Linkname != "" {
		return fmt.Errorf("%w: disallowed member type %q for %q", ErrUnsafeTarEntry, hdr.Typeflag, name)
	}
	if name != ManifestFilename && !isCanonicalStream(name) {
		return fmt.Errorf("%w: unexpected archive member %q", ErrUnsafeTarEntry, name)
	}
	if hdr.Size < 0 {
		return fmt.Errorf("%w: negative tar size for %q", ErrInvalidBundle, name)
	}
	return nil
}

func validateManifestAndDigests(
	m Manifest,
	observed map[string]StreamSummary,
	wasEncrypted bool,
	sawSecretSetting bool,
	sawPasswordHash bool,
) error {
	if m.FormatVersion != FormatVersion {
		return fmt.Errorf("%w: %q", ErrUnsupportedFormat, m.FormatVersion)
	}
	_, offset := m.ExportedAt.Zone()
	if m.ExportedAt.IsZero() || m.ExportedAt.Year() < 1970 || m.ExportedAt.Year() > 9999 || offset != 0 {
		return fmt.Errorf("%w: exported_at must be a valid UTC timestamp", ErrInvalidBundle)
	}
	if m.Encrypted != wasEncrypted {
		return fmt.Errorf("%w: manifest encrypted=%v does not match transport encrypted=%v", ErrInvalidBundle, m.Encrypted, wasEncrypted)
	}
	if !wasEncrypted && (m.IncludesSecrets || m.IncludesCredentials) {
		return ErrSecretsRequireEncryption
	}
	if len(m.Streams) != len(canonicalStreams) {
		return fmt.Errorf("%w: manifest must declare exactly %d canonical streams", ErrInvalidBundle, len(canonicalStreams))
	}
	for name := range m.Streams {
		if !isCanonicalStream(name) {
			return fmt.Errorf("%w: manifest contains unexpected stream %q", ErrInvalidBundle, name)
		}
	}
	for _, name := range canonicalStreams {
		expected, ok := m.Streams[name]
		if !ok {
			return fmt.Errorf("%w: manifest missing stream %s", ErrInvalidBundle, name)
		}
		actual, ok := observed[name]
		if !ok {
			return fmt.Errorf("%w: archive missing stream %s", ErrInvalidBundle, name)
		}
		if !isValidSHA256Hex(expected.SHA256) ||
			expected.SHA256 != actual.SHA256 ||
			expected.RecordCount != actual.RecordCount ||
			expected.Bytes != actual.Bytes {
			return fmt.Errorf(
				"%w: stream %s (manifest sha256=%s count=%d bytes=%d; observed sha256=%s count=%d bytes=%d)",
				ErrDigestMismatch, name,
				expected.SHA256, expected.RecordCount, expected.Bytes,
				actual.SHA256, actual.RecordCount, actual.Bytes,
			)
		}
	}
	if !m.IncludesSecrets && sawSecretSetting {
		return fmt.Errorf("%w: secret setting present when includes_secrets is false", ErrSecretsRequireEncryption)
	}
	if !m.IncludesCredentials && sawPasswordHash {
		return fmt.Errorf("%w: user password_hash present when includes_credentials is false", ErrSecretsRequireEncryption)
	}
	return nil
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON token")
	}
	return nil
}

// readNDJSONLine reads one line from br bounded strictly at maxBytes (excluding
// the trailing newline). Returns io.EOF only when zero bytes remain.
func readNDJSONLine(br *bufio.Reader, maxBytes int64) ([]byte, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			if int64(len(line))+int64(len(frag)) > maxBytes+1 {
				return nil, fmt.Errorf("%w: NDJSON record exceeds %d bytes", ErrLimitExceeded, maxBytes)
			}
			line = append(line, frag...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(line) == 0 {
				return nil, io.EOF
			}
			break
		}
		if err != nil {
			return nil, err
		}
		break
	}
	line = bytes.TrimSuffix(line, []byte{'\n'})
	line = bytes.TrimSuffix(line, []byte{'\r'})
	if int64(len(line)) > maxBytes {
		return nil, fmt.Errorf("%w: NDJSON record exceeds %d bytes", ErrLimitExceeded, maxBytes)
	}
	return line, nil
}

func readAgeHeaderRest(src io.Reader, intro []byte, maxHeaderBytes int) ([]byte, error) {
	header := make([]byte, len(intro), 256)
	copy(header, intro)
	lineStart := len(header)
	var next [1]byte
	for len(header) < maxHeaderBytes {
		_, err := io.ReadFull(src, next[:])
		if err != nil {
			return nil, err
		}
		header = append(header, next[0])
		if next[0] != '\n' {
			continue
		}
		line := header[lineStart:]
		if bytes.HasPrefix(line, []byte("--- ")) {
			return header, nil
		}
		lineStart = len(header)
	}
	return nil, fmt.Errorf("%w: age header exceeds %d bytes", ErrLimitExceeded, maxHeaderBytes)
}

func drainTarEOFZeroes(src io.Reader) error {
	var buf [2*tarBlockBytes + 1]byte
	n, err := io.ReadFull(src, buf[:])
	if err == nil {
		return fmt.Errorf("%w: unexpected trailing data after tar end blocks", ErrInvalidBundle)
	}
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	for i := 0; i < n; i++ {
		if buf[i] != 0 {
			return fmt.Errorf("%w: non-zero trailing byte after tar end blocks", ErrInvalidBundle)
		}
	}
	return nil
}

func requireExactEOF(src io.Reader) error {
	var extra [1]byte
	n, err := src.Read(extra[:])
	if n > 0 {
		return fmt.Errorf("%w: unexpected trailing data after archive end", ErrInvalidBundle)
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		// One more read in case underlying reader returned (0, nil).
		n, err = io.ReadFull(src, extra[:])
		if n > 0 || err == nil {
			return fmt.Errorf("%w: unexpected trailing data after archive end", ErrInvalidBundle)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
	return err
}

func classifyReadErr(ctx context.Context, err error, auth *authTrackingReader) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, ErrLimitExceeded) {
		return err
	}
	if errors.Is(err, ErrUnsafeTarEntry) ||
		errors.Is(err, ErrDuplicateEntry) ||
		errors.Is(err, ErrMissingManifest) ||
		errors.Is(err, ErrDigestMismatch) ||
		errors.Is(err, ErrUnsupportedFormat) ||
		errors.Is(err, ErrSecretsRequireEncryption) ||
		errors.Is(err, ErrDecryptionRequired) ||
		errors.Is(err, ErrDecryptionFailed) ||
		errors.Is(err, ErrInvalidBundle) {
		return err
	}
	if auth != nil && auth.failed {
		return ErrDecryptionFailed
	}
	return fmt.Errorf("%w: %v", ErrInvalidBundle, err)
}

type authTrackingReader struct {
	ctx    context.Context
	src    io.Reader
	failed bool
}

func (r *authTrackingReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.src.Read(p)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return n, ctxErr
	}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, ErrLimitExceeded) {
		r.failed = true
	}
	return n, err
}

type countingReader struct {
	src io.Reader
	n   int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	r.n += int64(n)
	return n, err
}

type contextReader struct {
	ctx        context.Context
	source     io.Reader
	noProgress int
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.source.Read(p)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return n, ctxErr
	}
	if n == 0 && err == nil && len(p) > 0 {
		r.noProgress++
		if r.noProgress >= 100 {
			return 0, io.ErrNoProgress
		}
	} else {
		r.noProgress = 0
	}
	return n, err
}

// budgetReader enforces a strict byte cap while distinguishing exact EOF at the
// boundary from input that exceeds the limit.
type budgetReader struct {
	source    io.Reader
	remaining int64
	err       error
}

func (r *budgetReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.err != nil {
		return 0, r.err
	}
	if r.remaining == 0 {
		var lookahead [1]byte
		n, err := r.source.Read(lookahead[:])
		if n != 0 {
			r.err = ErrLimitExceeded
			return 0, r.err
		}
		if err != nil && !errors.Is(err, io.EOF) {
			r.err = err
		}
		return 0, err
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.source.Read(p)
	r.remaining -= int64(n)
	return n, err
}
