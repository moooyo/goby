package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/catalogowner"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/systemevents"
)

// SortNameRebuilder is implemented by a catalog owner that rebuilds derived
// catalog sort keys within the same owner transaction when sorting rules change.
type SortNameRebuilder interface {
	RebuildGeneratedSortNames(catalogowner.OwnedTx) error
}

// OnlineMetadataFenceState captures the locked persisted metadata provider
// policy observed inside an active catalog owner transaction.
type OnlineMetadataFenceState struct {
	Enabled  bool
	Language string
	Country  string
}

// Store is one server's settings publisher. Its defaults never change during
// that server lifetime. Direct SQL edits are not a supported hot-reload path.
type Store struct {
	owner                         catalogowner.OwnedTransactions
	defaults                      Values
	hostName                      string
	runtimeDefaults               RuntimeValues
	authorizedDevices             map[string]bool
	availableDevices              map[string]bool
	legacyHardwareDefault         bool
	transcodingTempPathExclusions []string
	metadataDirExclusions         []string
	publicationMu                 sync.Mutex
	current                       atomic.Pointer[Snapshot]
}

// ReadStartupRuntimeOverrides reads persisted runtime overrides before catalog
// ownership is acquired so startup-only paths such as MetadataDir can be
// resolved prior to initializing the library store.
func ReadStartupRuntimeOverrides(ctx context.Context, pool *pgxpool.Pool) (RuntimeOverrides, error) {
	if pool == nil {
		return RuntimeOverrides{}, fmt.Errorf("%w: settings pool is required", ErrInvalidInput)
	}
	var raw []byte
	err := pool.QueryRow(ctx, `SELECT runtime_overrides FROM managed_settings WHERE id = 1`).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return RuntimeOverrides{}, fmt.Errorf("%w: managed settings singleton is missing", ErrStoredSettings)
	}
	if err != nil {
		return RuntimeOverrides{}, fmt.Errorf("read startup runtime overrides: %w", err)
	}
	return decodeStoredRuntime(raw)
}

// New loads the migration-created singleton after catalog ownership has been
// acquired. It never copies startup defaults into persisted overrides.
func New(ctx context.Context, pool *pgxpool.Pool, owner catalogowner.OwnedTransactions, defaults Values, hostName string, options ...RuntimeOptions) (*Store, error) {
	if pool == nil || owner == nil {
		return nil, fmt.Errorf("%w: settings pool and transaction owner are required", ErrInvalidInput)
	}
	if err := validateValues(defaults); err != nil {
		return nil, err
	}
	if err := validateName(ServerNameCustom, &hostName); err != nil {
		return nil, &ValidationError{Fields: map[string]string{"HostName": "supply a valid public host-name fallback"}}
	}
	runtimeDefaults, authorized, available, legacy, err := prepareRuntimeOptions(options)
	if err != nil {
		return nil, err
	}
	store := &Store{owner: owner, defaults: defaults, hostName: hostName, runtimeDefaults: runtimeDefaults,
		authorizedDevices: authorized, availableDevices: available, legacyHardwareDefault: legacy}
	if len(options) == 1 {
		store.transcodingTempPathExclusions = append([]string(nil), options[0].TranscodingTempPathExclusions...)
		store.metadataDirExclusions = append([]string(nil), options[0].MetadataDirExclusions...)
	}
	var initial Snapshot
	err = owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		record, err := readRecord(tx.QueryRow("SELECT " + recordColumns + " FROM managed_settings WHERE id = 1"))
		if err != nil {
			return err
		}
		initial, err = store.materialize(record)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("load managed settings: %w", err)
	}
	store.publish(initial)
	return store, nil
}

// Snapshot performs no I/O. Successful construction guarantees a snapshot;
// every returned override pointer is a private copy owned by the caller.
func (s *Store) Snapshot() Snapshot {
	return cloneSnapshot(*s.current.Load())
}

// ValueSnapshot reads one coherent published revision without cloning fields
// that ordinary runtime readers do not consume. All projected fields are values.
func (s *Store) ValueSnapshot() ValueSnapshot {
	snapshot := s.current.Load()
	return ValueSnapshot{Revision: snapshot.Revision, Effective: snapshot.Effective, Encoding: snapshot.Encoding,
		DesiredNetwork: snapshot.Runtime.DesiredNetwork, Hardware: snapshot.Runtime.Hardware, Execution: snapshot.Runtime.Execution,
		Transcoding: snapshot.Runtime.Transcoding, DesiredTranscodingTempPath: snapshot.Runtime.DesiredTranscodingTempPath,
		DesiredMetadataDir: snapshot.Runtime.DesiredMetadataDir, HostStatusEnabled: snapshot.Runtime.HostStatusEnabled,
		HostStatusMediaStorage: snapshot.Runtime.HostStatusMediaStorage,
		CodecConfigurations:    snapshot.Runtime.CodecConfigurations, CodecProfileLimits: snapshot.Runtime.CodecProfileLimits,
		SubtitleOptions: snapshot.Runtime.SubtitleOptions, EnableThrottling: snapshot.Runtime.EnableThrottling,
		GeneratedHLSWindows:            snapshot.Runtime.GeneratedHLSWindows,
		EnableVideoPlaybackTranscoding: snapshot.Runtime.EnableVideoPlaybackTranscoding,
		EnableAudioPlaybackTranscoding: snapshot.Runtime.EnableAudioPlaybackTranscoding,
		EnablePlaybackRemuxing:         snapshot.Runtime.EnablePlaybackRemuxing,
		ExtractionThreadCount:          snapshot.Runtime.ExtractionThreadCount}
}

// TaskMaxConcurrent observes the current admission limit without copying
// unrelated settings. Callers read it for each new child admission.
func (s *Store) TaskMaxConcurrent() int {
	return s.current.Load().Management.Tasks.MaxConcurrent
}

// InternetProvidersEnabled observes the current managed provider switch.
func (s *Store) InternetProvidersEnabled() bool {
	return s.current.Load().Management.Metadata.EnableInternetProviders
}

// MetadataValues captures one published revision's provider policy by value.
func (s *Store) MetadataValues() MetadataOptions {
	return s.current.Load().Management.Metadata
}

// LockOnlineMetadataState locks the managed_settings singleton FOR SHARE inside
// an active catalog owner transaction and returns the current online metadata flags.
func (s *Store) LockOnlineMetadataState(tx catalogowner.OwnedTx) (OnlineMetadataFenceState, error) {
	var state OnlineMetadataFenceState
	if err := tx.QueryRow(`SELECT COALESCE(management#>'{Metadata,EnableInternetProviders}'='true'::jsonb,false),
		COALESCE(management#>>'{Metadata,PreferredMetadataLanguage}',''),COALESCE(management#>>'{Metadata,MetadataCountryCode}','')
		FROM managed_settings WHERE id=1 FOR SHARE`).Scan(&state.Enabled, &state.Language, &state.Country); err != nil {
		return OnlineMetadataFenceState{}, err
	}
	return state, nil
}

// ManagementSnapshot captures the options used by one task execution. Its
// subtitle language slice is owned by the caller, as with a full Snapshot.
func (s *Store) ManagementSnapshot() Management {
	return cloneManagement(s.current.Load().Management)
}

// Get checks current administrator authority and returns the same published
// state consumed by runtime readers, not an independently read database view.
func (s *Store) Get(ctx context.Context, actor Actor) (Snapshot, error) {
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	var result Snapshot
	err := s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		if err := checkActor(tx, actor, true); err != nil {
			return err
		}
		result = s.Snapshot()
		return checkActor(tx, actor, false)
	})
	if err != nil {
		return Snapshot{}, err
	}
	return result, nil
}

// Update replaces the five native overrides with the selected name mode.
// Omitted NameMode keeps the schema-20 name contract, and omitted Encoding
// preserves its independent value. Explicit defaults remain explicit overrides.
func (s *Store) Update(ctx context.Context, actor Actor, request UpdateRequest) (Snapshot, error) {
	if err := validateRevision(request.Revision); err != nil {
		return Snapshot{}, err
	}
	overrides := cloneOverrides(request.Overrides)
	mode := inferredNameMode(overrides.ServerName)
	if request.NameMode != nil {
		mode = *request.NameMode
	}
	if err := validateName(mode, overrides.ServerName); err != nil {
		return Snapshot{}, err
	}
	if err := validateValues(effectiveValues(s.defaults, overrides, mode, s.hostName)); err != nil {
		return Snapshot{}, err
	}
	encoding := clonePointer(request.Encoding)
	if encoding != nil {
		if err := validateEncoding(*encoding); err != nil {
			return Snapshot{}, err
		}
	}
	var management *Management
	if request.Management != nil {
		copy := cloneManagement(*request.Management)
		if err := ValidateManagement(copy); err != nil {
			return Snapshot{}, err
		}
		management = &copy
	}
	var runtimeChange *RuntimeUpdate
	var sorting *Sorting
	if request.Sorting != nil {
		copy := cloneSorting(*request.Sorting)
		if err := ValidateStoredSorting(copy); err != nil {
			return Snapshot{}, err
		}
		sorting = &copy
	}
	if request.Runtime != nil {
		copy := cloneRuntimeUpdate(*request.Runtime)
		if err := ValidateRuntimeUpdate(copy); err != nil {
			return Snapshot{}, err
		}
		runtimeChange = &copy
	}
	return s.change(ctx, actor, &request.Revision, func(_ catalogowner.OwnedTx, previous settingsRecord) (settingsRecord, error) {
		previous.Overrides, previous.ServerNameMode = overrides, mode
		if management != nil {
			previous.Management = cloneManagement(*management)
		}
		if sorting != nil {
			previous.Sorting = cloneSorting(*sorting)
		}
		if encoding != nil {
			previous.Encoding = *encoding
		}
		if runtimeChange != nil {
			previous.Runtime = applyRuntimeUpdate(previous.Runtime, *runtimeChange)
		}
		return previous, nil
	})
}

// Reset restores only the named fields. ServerName returns to Deployment and
// the compatibility width returns to zero. Empty or ambiguous selections fail.
func (s *Store) Reset(ctx context.Context, actor Actor, request ResetRequest) (Snapshot, error) {
	if err := validateRevision(request.Revision); err != nil {
		return Snapshot{}, err
	}
	fields := append([]Field(nil), request.Fields...)
	if err := validateReset(fields); err != nil {
		return Snapshot{}, err
	}
	return s.change(ctx, actor, &request.Revision, func(_ catalogowner.OwnedTx, previous settingsRecord) (settingsRecord, error) {
		previous.Overrides = clearFields(previous.Overrides, fields)
		previous.Management = resetManagement(previous.Management, fields)
		previous.Runtime = clearRuntimeFields(previous.Runtime, fields)
		for _, field := range fields {
			if field == FieldSorting {
				previous.Sorting = DefaultSorting()
			}
			if field == FieldServerName {
				previous.ServerNameMode = ServerNameDeployment
			} else if field == FieldTranscodingMaxWidth {
				previous.Encoding = Encoding{}
			}
		}
		return previous, nil
	})
}

func (s *Store) change(ctx context.Context, actor Actor, revision *int64, replacement func(catalogowner.OwnedTx, settingsRecord) (settingsRecord, error)) (Snapshot, error) {
	return s.changeWithPolicy(ctx, actor, revision, replacement, nil)
}

func (s *Store) changeWithPolicy(ctx context.Context, actor Actor, revision *int64, replacement func(catalogowner.OwnedTx, settingsRecord) (settingsRecord, error), policy *configurationPolicyChange) (Snapshot, error) {
	// The lock extends beyond COMMIT through publication. An older committed
	// writer cannot resume later and overwrite a newer runtime snapshot.
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	if policy != nil {
		policy.store.writeMu.Lock()
		defer policy.store.writeMu.Unlock()
	}
	var committed Snapshot
	err := s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		if err := checkActor(tx, actor, true); err != nil {
			return err
		}
		previous, err := readRecord(tx.QueryRow("SELECT " + recordColumns + " FROM managed_settings WHERE id = 1 FOR UPDATE"))
		if err != nil {
			return err
		}
		if err := checkActor(tx, actor, false); err != nil {
			return err
		}
		if revision != nil && previous.Revision != *revision {
			return ErrRevisionConflict
		}
		current := s.current.Load()
		if current == nil || previous.Revision != current.Revision || !equalOverrides(previous.Overrides, current.Overrides) ||
			previous.ServerNameMode != current.ServerNameMode || previous.Encoding != current.Encoding || !equalManagement(previous.Management, current.Management) ||
			!equalSorting(previous.Sorting, current.Sorting) ||
			!equalRuntimeOverrides(previous.Runtime, current.Runtime.Overrides) {
			return fmt.Errorf("%w: persisted state differs from the published application state", ErrStoredSettings)
		}
		if policy != nil {
			if err := policy.lockCurrent(tx, actor); err != nil {
				return err
			}
		}
		next := previous
		next.Overrides = cloneOverrides(previous.Overrides)
		next.Management = cloneManagement(previous.Management)
		next.Sorting = cloneSorting(previous.Sorting)
		next.Runtime = cloneRuntimeOverrides(previous.Runtime)
		next, err = replacement(tx, next)
		if err != nil {
			return err
		}
		next.Overrides = cloneOverrides(next.Overrides)
		next.Runtime = cloneRuntimeOverrides(next.Runtime)
		if err := s.validateRecordValues(next, &previous.Runtime); err != nil {
			return err
		}
		if err := s.authorizeHardwareChange(previous.Runtime, next.Runtime); err != nil {
			return err
		}
		if equalOverrides(previous.Overrides, next.Overrides) && previous.ServerNameMode == next.ServerNameMode && previous.Encoding == next.Encoding && equalManagement(previous.Management, next.Management) && equalSorting(previous.Sorting, next.Sorting) && equalRuntimeOverrides(previous.Runtime, next.Runtime) {
			// A no-op still validates the caller's revision and live authority.
			committed, err = s.materialize(previous)
			if err != nil {
				return err
			}
		} else {
			if err := validateRevision(previous.Revision); err != nil {
				return err
			}
			managementJSON, err := json.Marshal(next.Management)
			if err != nil {
				return err
			}
			runtimeJSON, err := json.Marshal(next.Runtime)
			if err != nil {
				return err
			}
			changed, err := readRecord(tx.QueryRow(`UPDATE managed_settings SET
				revision = revision + 1, server_name = $2, max_bitrate = $3,
				max_width = $4, max_height = $5, max_audio_channels = $6,
				server_name_mode = $7, compatibility_max_width = $8, management = $9, runtime_overrides = $10, sort_remove_words=$11,
				updated_at = clock_timestamp() WHERE id = 1 AND revision = $1
				RETURNING `+recordColumns, previous.Revision, next.Overrides.ServerName, next.Overrides.MaxBitrate,
				next.Overrides.MaxWidth, next.Overrides.MaxHeight, next.Overrides.MaxAudioChannels,
				next.ServerNameMode, next.Encoding.TranscodingMaxWidth, managementJSON, runtimeJSON, next.Sorting.SortRemoveWords))
			if err != nil {
				return err
			}
			if !equalSorting(previous.Sorting, changed.Sorting) {
				rebuilder, ok := s.owner.(SortNameRebuilder)
				if !ok {
					return fmt.Errorf("%w: sort rebuild requires a catalog owner", ErrInvalidInput)
				}
				if err := rebuilder.RebuildGeneratedSortNames(tx); err != nil {
					return err
				}
			}
			committed, err = s.materialize(changed)
			if err != nil {
				return err
			}
			if err := recordSettingsActivity(tx, actor, previous, changed); err != nil {
				return err
			}
			if err := systemevents.Record(tx.Exec, systemevents.ConfigurationChanged); err != nil {
				return err
			}
		}
		if policy != nil {
			if err := policy.apply(tx, actor); err != nil {
				return err
			}
		}
		// This must remain the final database operation before owner COMMIT.
		return checkActor(tx, actor, false)
	})
	if err != nil {
		return Snapshot{}, err
	}
	// A cancelled HTTP caller cannot cancel this synchronous post-commit step.
	// A process crash here is recovered by New loading committed overrides.
	result := s.publish(committed)
	if policy != nil {
		// Publish managed values before policy revocation cancels any admitted
		// operation; observers then see both committed configuration values.
		policy.store.publish(policy.committed)
	}
	return result, nil
}

// publish is also monotonic independently of the writer mutex. It returns the
// actually published value and never shares its stored override pointers.
func (s *Store) publish(value Snapshot) Snapshot {
	copy := cloneSnapshot(value)
	for {
		previous := s.current.Load()
		if previous != nil && previous.Revision >= copy.Revision {
			return cloneSnapshot(*previous)
		}
		if s.current.CompareAndSwap(previous, &copy) {
			return cloneSnapshot(copy)
		}
	}
}

const recordColumns = "revision, server_name, max_bitrate, max_width, max_height, max_audio_channels, updated_at, server_name_mode, compatibility_max_width, management, runtime_overrides, sort_remove_words"

type settingsRecord struct {
	Revision       int64
	Overrides      Overrides
	UpdatedAt      time.Time
	ServerNameMode ServerNameMode
	Encoding       Encoding
	Management     Management
	Sorting        Sorting
	Runtime        RuntimeOverrides
}

type rowScanner interface{ Scan(...any) error }

func readRecord(row rowScanner) (settingsRecord, error) {
	var record settingsRecord
	var managementJSON, runtimeJSON []byte
	err := row.Scan(&record.Revision, &record.Overrides.ServerName, &record.Overrides.MaxBitrate,
		&record.Overrides.MaxWidth, &record.Overrides.MaxHeight, &record.Overrides.MaxAudioChannels, &record.UpdatedAt,
		&record.ServerNameMode, &record.Encoding.TranscodingMaxWidth, &managementJSON, &runtimeJSON, &record.Sorting.SortRemoveWords)
	if errors.Is(err, pgx.ErrNoRows) {
		return settingsRecord{}, fmt.Errorf("%w: managed settings singleton is missing", ErrStoredSettings)
	}
	if err != nil {
		return settingsRecord{}, fmt.Errorf("read managed settings: %w", err)
	}
	record.Management, err = decodeStoredManagement(managementJSON)
	if err != nil {
		return settingsRecord{}, err
	}
	record.Runtime, err = decodeStoredRuntime(runtimeJSON)
	if err != nil {
		return settingsRecord{}, err
	}
	record.UpdatedAt = record.UpdatedAt.UTC()
	return record, nil
}

func (s *Store) materialize(record settingsRecord) (Snapshot, error) {
	if record.Revision < 1 {
		return Snapshot{}, ErrStoredSettings
	}
	if err := s.validateRecordValues(record, nil); err != nil {
		// Invalid persisted state is an operational fault, not a bad current
		// HTTP request. Do not make it match ErrInvalidInput through wrapping.
		return Snapshot{}, fmt.Errorf("%w: %v", ErrStoredSettings, err)
	}
	return Snapshot{Revision: record.Revision, Defaults: s.defaults,
		Overrides: cloneOverrides(record.Overrides), Effective: effectiveValues(s.defaults, record.Overrides, record.ServerNameMode, s.hostName),
		ServerNameMode: record.ServerNameMode, HostName: s.hostName, Encoding: record.Encoding, Management: cloneManagement(record.Management), Sorting: cloneSorting(record.Sorting),
		Runtime: s.runtimeSnapshot(record.Runtime), UpdatedAt: record.UpdatedAt.UTC()}, nil
}

func (s *Store) validateRecordValues(record settingsRecord, previousRuntime *RuntimeOverrides) error {
	if err := ValidateStoredSorting(record.Sorting); err != nil {
		return err
	}
	if err := validateName(record.ServerNameMode, record.Overrides.ServerName); err != nil {
		return err
	}
	if err := validateEncoding(record.Encoding); err != nil {
		return err
	}
	if err := ValidateManagement(record.Management); err != nil {
		return err
	}
	if err := validateRuntimeOverrides(record.Runtime); err != nil {
		return err
	}
	if err := s.validateRuntimePaths(previousRuntime, record.Runtime); err != nil {
		return err
	}
	return validateValues(effectiveValues(s.defaults, record.Overrides, record.ServerNameMode, s.hostName))
}

// The adapter preserves the owner's protected query context and exposes no
// connection or transaction-control capability to the identity helper.
type authorizationTx struct{ tx catalogowner.OwnedTx }

func (adapter authorizationTx) QueryRow(_ context.Context, statement string, args ...any) pgx.Row {
	return adapter.tx.QueryRow(statement, args...)
}

var _ identity.AuthorizationTx = authorizationTx{}

func checkActor(tx catalogowner.OwnedTx, actor Actor, lock bool) error {
	return identity.CheckAdministrator(context.Background(), authorizationTx{tx: tx}, actor.Principal, actor.Audience, lock)
}
