// Package logicalbackup implements Goby's schema-independent logical export and
// import bundle engine. Bundles are portable tar+gzip archives (optionally
// wrapped in filippo.io/age encryption) containing newline-delimited JSON
// streams keyed by portable domain identities rather than database primary keys.
//
// This package is intentionally pure and self-contained: it operates only on
// domain DTOs and io.Reader/io.Writer streams, with zero filesystem, HTTP, or
// database dependencies.
package logicalbackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// FormatVersion identifies the on-wire logical backup schema version.
	FormatVersion = "goby.logical.v1"

	// Canonical archive member filenames.
	ManifestFilename        = "manifest.json"
	UsersStream             = "users.ndjson"
	WatchStateStream        = "watch_state.ndjson"
	MetadataOverridesStream = "metadata_overrides.ndjson"
	CollectionsStream       = "collections.ndjson"
	SettingsStream          = "settings.ndjson"

	// Safety ceilings protecting export and import against memory exhaustion
	// and decompression bombs.
	MaxManifestBytes    int64 = 1 << 20   // 1 MiB
	MaxRecordBytes      int64 = 1 << 20   // 1 MiB per NDJSON record line
	MaxRecordsPerStream int64 = 5_000_000 // 5M records per stream
	MaxBundleBytes      int64 = 512 << 20 // 512 MiB default decompressed bundle cap
	MaxAgeHeaderBytes   int   = 64 << 10  // 64 KiB cap before age header parsing
	MaxPassphraseBytes  int   = 1024

	// DefaultScryptWorkFactor matches Goby's age scrypt work factor for
	// passphrase-encrypted archives.
	DefaultScryptWorkFactor = 18
	MaxScryptWorkFactor     = 20
)

var (
	ErrInvalidInput             = errors.New("logicalbackup: invalid input")
	ErrInvalidBundle            = errors.New("logicalbackup: invalid bundle")
	ErrUnsupportedFormat        = errors.New("logicalbackup: unsupported format version")
	ErrSecretsRequireEncryption = errors.New("logicalbackup: exporting secrets or credentials requires age encryption")
	ErrDecryptionRequired       = errors.New("logicalbackup: bundle is encrypted and requires decryption credentials")
	ErrDecryptionFailed         = errors.New("logicalbackup: failed to decrypt bundle")
	ErrMissingManifest          = errors.New("logicalbackup: missing manifest.json")
	ErrDigestMismatch           = errors.New("logicalbackup: stream digest, size, or record count mismatch")
	ErrLimitExceeded            = errors.New("logicalbackup: size or record limit exceeded")
	ErrUnsafeTarEntry           = errors.New("logicalbackup: unsafe or unexpected tar entry")
	ErrDuplicateEntry           = errors.New("logicalbackup: duplicate tar entry")
)

var canonicalStreams = []string{
	UsersStream,
	WatchStateStream,
	MetadataOverridesStream,
	CollectionsStream,
	SettingsStream,
}

// CanonicalStreams returns a copy of the ordered list of NDJSON stream
// filenames present in every goby.logical.v1 bundle.
func CanonicalStreams() []string {
	out := make([]string, len(canonicalStreams))
	copy(out, canonicalStreams)
	return out
}

func isCanonicalStream(name string) bool {
	switch name {
	case UsersStream, WatchStateStream, MetadataOverridesStream, CollectionsStream, SettingsStream:
		return true
	default:
		return false
	}
}

// StreamSummary describes the observed record count, SHA-256 hex digest, and
// raw byte length of one NDJSON stream inside a logical backup bundle.
type StreamSummary struct {
	RecordCount int64  `json:"record_count"`
	SHA256      string `json:"sha256"`
	Bytes       int64  `json:"bytes"`
}

// Manifest describes a logical backup bundle and binds every NDJSON stream to
// its exact record count, byte length, and SHA-256 digest.
//
// During single-pass streaming export, manifest.json is written after the
// NDJSON streams; Inspect and Import verify every observed stream digest, byte
// length, and record count against manifest.json before accepting or committing
// any data.
type Manifest struct {
	FormatVersion       string                   `json:"format_version"`
	ServerID            string                   `json:"server_id"`
	ServerVersion       string                   `json:"server_version"`
	ExportedAt          time.Time                `json:"exported_at"`
	Encrypted           bool                     `json:"encrypted"`
	IncludesSecrets     bool                     `json:"includes_secrets"`
	IncludesCredentials bool                     `json:"includes_credentials,omitempty"`
	Streams             map[string]StreamSummary `json:"streams"`
}

// PortableMediaRef identifies a media item across servers and database schemas
// without coupling to database primary keys.
type PortableMediaRef struct {
	MediaType    string            `json:"media_type"`
	LibraryName  string            `json:"library_name"`
	RelativePath string            `json:"relative_path"`
	ProviderIDs  map[string]string `json:"provider_ids,omitempty"`
}

// UserRecord represents a portable user account. Ephemeral session tokens are
// never exported, and PasswordHash is stripped during export unless
// ExportOptions.IncludeCredentials is explicitly enabled with encryption.
type UserRecord struct {
	Username        string          `json:"username"`
	NormalizedName  string          `json:"normalized_name"`
	IsAdmin         bool            `json:"is_admin"`
	IsHidden        bool            `json:"is_hidden"`
	IsDisabled      bool            `json:"is_disabled"`
	PolicyJSON      json.RawMessage `json:"policy_json,omitempty"`
	PreferencesJSON json.RawMessage `json:"preferences_json,omitempty"`
	PasswordHash    string          `json:"password_hash,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
}

// WatchStateRecord captures per-user playback progress and watch state keyed by
// portable media identity.
type WatchStateRecord struct {
	Username              string            `json:"username"`
	MediaType             string            `json:"media_type"`
	LibraryName           string            `json:"library_name"`
	RelativePath          string            `json:"relative_path"`
	ProviderIDs           map[string]string `json:"provider_ids,omitempty"`
	Played                bool              `json:"played"`
	IsFavorite            bool              `json:"is_favorite"`
	PlaybackPositionTicks int64             `json:"playback_position_ticks"`
	PlayCount             int               `json:"play_count"`
	LastPlayedAt          time.Time         `json:"last_played_at,omitzero"`
}

// MediaRef returns the portable media reference component of a WatchStateRecord.
func (r WatchStateRecord) MediaRef() PortableMediaRef {
	return PortableMediaRef{
		MediaType:    r.MediaType,
		LibraryName:  r.LibraryName,
		RelativePath: r.RelativePath,
		ProviderIDs:  cloneStringMap(r.ProviderIDs),
	}
}

// MetadataOverrideRecord captures user-edited or locked metadata fields keyed
// by portable media identity.
type MetadataOverrideRecord struct {
	MediaType      string            `json:"media_type"`
	LibraryName    string            `json:"library_name"`
	RelativePath   string            `json:"relative_path"`
	ProviderIDs    map[string]string `json:"provider_ids,omitempty"`
	LockedFields   []string          `json:"locked_fields,omitempty"`
	Title          string            `json:"title,omitempty"`
	SortName       string            `json:"sort_name,omitempty"`
	OriginalTitle  string            `json:"original_title,omitempty"`
	Overview       string            `json:"overview,omitempty"`
	ProductionYear int               `json:"production_year,omitempty"`
	Genres         []string          `json:"genres,omitempty"`
	Tags           []string          `json:"tags,omitempty"`
	CustomJSON     json.RawMessage   `json:"custom_json,omitempty"`
}

// MediaRef returns the portable media reference component of a MetadataOverrideRecord.
func (r MetadataOverrideRecord) MediaRef() PortableMediaRef {
	return PortableMediaRef{
		MediaType:    r.MediaType,
		LibraryName:  r.LibraryName,
		RelativePath: r.RelativePath,
		ProviderIDs:  cloneStringMap(r.ProviderIDs),
	}
}

// CollectionRecord captures a curated media collection and its portable member
// references.
type CollectionRecord struct {
	Name     string             `json:"name"`
	SortName string             `json:"sort_name,omitempty"`
	Overview string             `json:"overview,omitempty"`
	Items    []PortableMediaRef `json:"items,omitempty"`
}

// SettingRecord captures an application configuration entry. Records with
// Secret == true are automatically skipped during export unless both
// ExportOptions.IncludeSecrets and age encryption are configured.
type SettingRecord struct {
	Namespace string          `json:"namespace"`
	Key       string          `json:"key"`
	ValueJSON json.RawMessage `json:"value_json,omitempty"`
	Secret    bool            `json:"secret,omitempty"`
}

// ConflictStrategy controls how Import handles records that already exist in
// the destination DataSink.
type ConflictStrategy string

const (
	// ConflictSkip preserves existing records and skips incoming conflicts.
	ConflictSkip ConflictStrategy = "skip"
	// ConflictOverwrite replaces existing records with incoming records.
	ConflictOverwrite ConflictStrategy = "overwrite"
	// ConflictMergeLatest merges incoming and existing records, keeping the
	// latest playback state via MergeWatchState for WatchStateRecord.
	ConflictMergeLatest ConflictStrategy = "merge_latest"
)

// ApplyAction reports the outcome of importing a single domain record into a
// DataSink.
type ApplyAction string

const (
	ActionImported ApplyAction = "imported"
	ActionUpdated  ApplyAction = "updated"
	ActionSkipped  ApplyAction = "skipped"
)

// CategoryReport records per-stream outcome counts for an Import operation.
type CategoryReport struct {
	Imported int64 `json:"imported"`
	Updated  int64 `json:"updated"`
	Skipped  int64 `json:"skipped"`
	DryRun   int64 `json:"dry_run"`
}

// ImportReport summarizes the verified manifest and per-category outcomes of an
// Import operation.
type ImportReport struct {
	Manifest          Manifest         `json:"manifest"`
	DryRun            bool             `json:"dry_run"`
	Strategy          ConflictStrategy `json:"strategy"`
	Users             CategoryReport   `json:"users"`
	WatchStates       CategoryReport   `json:"watch_states"`
	MetadataOverrides CategoryReport   `json:"metadata_overrides"`
	Collections       CategoryReport   `json:"collections"`
	Settings          CategoryReport   `json:"settings"`
}

// DataSource streams domain records out of application stores during Export.
// Implementations must invoke emit once per record and abort promptly when
// emit returns a non-nil error or ctx is cancelled.
type DataSource interface {
	StreamUsers(ctx context.Context, emit func(UserRecord) error) error
	StreamWatchStates(ctx context.Context, emit func(WatchStateRecord) error) error
	StreamMetadataOverrides(ctx context.Context, emit func(MetadataOverrideRecord) error) error
	StreamCollections(ctx context.Context, emit func(CollectionRecord) error) error
	StreamSettings(ctx context.Context, emit func(SettingRecord) error) error
}

// DataSink applies verified domain records into destination application stores
// during Phase 2 of Import (after full bundle verification has succeeded).
type DataSink interface {
	ImportUser(ctx context.Context, record UserRecord, strategy ConflictStrategy) (ApplyAction, error)
	ImportWatchState(ctx context.Context, record WatchStateRecord, strategy ConflictStrategy) (ApplyAction, error)
	ImportMetadataOverride(ctx context.Context, record MetadataOverrideRecord, strategy ConflictStrategy) (ApplyAction, error)
	ImportCollection(ctx context.Context, record CollectionRecord, strategy ConflictStrategy) (ApplyAction, error)
	ImportSetting(ctx context.Context, record SettingRecord, strategy ConflictStrategy) (ApplyAction, error)
}

// TransactionalSink is an optional interface that a DataSink may implement to
// apply all verified Phase 2 records atomically.
type TransactionalSink interface {
	BeginImport(ctx context.Context) error
	CommitImport(ctx context.Context) error
	RollbackImport(ctx context.Context) error
}

func validateUserRecord(r UserRecord) error {
	if strings.TrimSpace(r.Username) == "" {
		return fmt.Errorf("%w: user record missing username", ErrInvalidBundle)
	}
	return nil
}

func validatePortableMediaIdentity(relativePath string, providerIDs map[string]string) error {
	if strings.TrimSpace(relativePath) == "" && len(providerIDs) == 0 {
		return fmt.Errorf("%w: media identity requires relative_path or provider_ids", ErrInvalidBundle)
	}
	return nil
}

func validateWatchStateRecord(r WatchStateRecord) error {
	if strings.TrimSpace(r.Username) == "" {
		return fmt.Errorf("%w: watch state record missing username", ErrInvalidBundle)
	}
	if err := validatePortableMediaIdentity(r.RelativePath, r.ProviderIDs); err != nil {
		return err
	}
	if r.PlaybackPositionTicks < 0 {
		return fmt.Errorf("%w: watch state playback_position_ticks must be non-negative", ErrInvalidBundle)
	}
	if r.PlayCount < 0 {
		return fmt.Errorf("%w: watch state play_count must be non-negative", ErrInvalidBundle)
	}
	return nil
}

func validateMetadataOverrideRecord(r MetadataOverrideRecord) error {
	return validatePortableMediaIdentity(r.RelativePath, r.ProviderIDs)
}

func validateCollectionRecord(r CollectionRecord) error {
	if strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("%w: collection record missing name", ErrInvalidBundle)
	}
	for i, item := range r.Items {
		if err := validatePortableMediaIdentity(item.RelativePath, item.ProviderIDs); err != nil {
			return fmt.Errorf("%w: collection %q item[%d]: %v", ErrInvalidBundle, r.Name, i, err)
		}
	}
	return nil
}

func validateSettingRecord(r SettingRecord) error {
	if strings.TrimSpace(r.Namespace) == "" || strings.TrimSpace(r.Key) == "" {
		return fmt.Errorf("%w: setting record requires namespace and key", ErrInvalidBundle)
	}
	return nil
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
