package settings

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/moooyo/goby/internal/catalogowner"
	"github.com/moooyo/goby/internal/identity"
)

// GetConfiguration distinguishes an authenticated viewer from an invalid
// credential. Viewers receive no settings or initialization information; the
// HTTP adapter may project the observed empty total-configuration object.
func (s *Store) GetConfiguration(ctx context.Context, actor Actor) (Configuration, error) {
	return s.getConfiguration(ctx, actor, nil)
}

// GetConfigurationWithPolicy observes both committed publishers while holding
// their writer locks in the same order used by a combined configuration write.
func (s *Store) GetConfigurationWithPolicy(ctx context.Context, actor Actor, policy *ServerPolicyStore) (Configuration, error) {
	if policy == nil {
		return Configuration{}, ErrUnavailable
	}
	return s.getConfiguration(ctx, actor, policy)
}

func (s *Store) getConfiguration(ctx context.Context, actor Actor, policy *ServerPolicyStore) (Configuration, error) {
	if actor.Audience != identity.AdministratorEmby {
		return Configuration{}, identity.ErrUnauthorized
	}
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	if policy != nil {
		policy.writeMu.Lock()
		defer policy.writeMu.Unlock()
	}
	var result Configuration
	err := s.owner.WithOwnedTx(ctx, func(tx catalogowner.OwnedTx) error {
		err := checkActor(tx, actor, true)
		if errors.Is(err, identity.ErrClientSessionForbidden) {
			// The first query established a valid viewer. Recheck its lifetime
			// before returning an empty view; never turn Unauthorized into it.
			final := checkActor(tx, actor, false)
			if final != nil && !errors.Is(final, identity.ErrClientSessionForbidden) {
				return final
			}
			return nil
		}
		if err != nil {
			return err
		}
		initialized, err := readInitialized(tx)
		if err != nil {
			return err
		}
		result = Configuration{Snapshot: s.Snapshot(), StartupWizardCompleted: initialized, CanManage: true}
		if policy != nil {
			copy := policy.Snapshot()
			result.ServerPolicy = &copy
		}
		return checkActor(tx, actor, false)
	})
	if err != nil {
		return Configuration{}, err
	}
	return result, nil
}

// ApplyConfiguration has no client revision. It applies only the selected
// section to the latest locked record, preserving unrelated native fields.
// Native Update retains its separate revision-CAS and replacement contract.
func (s *Store) ApplyConfiguration(ctx context.Context, actor Actor, mutation ConfigurationMutation) (Snapshot, error) {
	return s.applyConfiguration(ctx, actor, mutation, nil)
}

// ApplyConfigurationWithPolicy applies supported server-policy fields and
// managed settings in one owned transaction. It carries no client revision;
// the native stores retain their independent revision-CAS contracts.
func (s *Store) ApplyConfigurationWithPolicy(ctx context.Context, actor Actor, mutation ConfigurationMutation, policy *ServerPolicyStore, clientAddress string) (Snapshot, error) {
	if policy == nil {
		return Snapshot{}, ErrUnavailable
	}
	return s.applyConfiguration(ctx, actor, mutation, &configurationPolicyChange{store: policy, clientAddress: clientAddress})
}

func (s *Store) applyConfiguration(ctx context.Context, actor Actor, mutation ConfigurationMutation, policy *configurationPolicyChange) (Snapshot, error) {
	if actor.Audience != identity.AdministratorEmby {
		return Snapshot{}, identity.ErrUnauthorized
	}
	mutation.ServerName = clonePointer(mutation.ServerName)
	mutation.PreferredMetadataLanguage = clonePointer(mutation.PreferredMetadataLanguage)
	mutation.MetadataCountryCode = clonePointer(mutation.MetadataCountryCode)
	mutation.StartupWizardCompleted = clonePointer(mutation.StartupWizardCompleted)
	mutation.EnableInternetProviders = clonePointer(mutation.EnableInternetProviders)
	mutation.EnableRemoteAccess = clonePointer(mutation.EnableRemoteAccess)
	mutation.UICulture = clonePointer(mutation.UICulture)
	mutation.EnableSoftwareToneMapping = clonePointer(mutation.EnableSoftwareToneMapping)
	mutation.EnableHardwareToneMapping = clonePointer(mutation.EnableHardwareToneMapping)
	mutation.EnableHevcEncoding = clonePointer(mutation.EnableHevcEncoding)
	mutation.EnableHardwareEncoding = clonePointer(mutation.EnableHardwareEncoding)
	mutation.DownMixAudioBoost = clonePointer(mutation.DownMixAudioBoost)
	mutation.EnableSubtitleExtraction = clonePointer(mutation.EnableSubtitleExtraction)
	mutation.EnableOnTheFlyAttachmentExtraction = clonePointer(mutation.EnableOnTheFlyAttachmentExtraction)
	mutation.TranscodingTempPath = clonePointer(mutation.TranscodingTempPath)
	mutation.H264Preset = clonePointer(mutation.H264Preset)
	mutation.CodecConfigurations = clonePointer(mutation.CodecConfigurations)
	mutation.AllowAssToText = clonePointer(mutation.AllowAssToText)
	mutation.EnableThrottling = clonePointer(mutation.EnableThrottling)
	mutation.ExtractionThreadCount = clonePointer(mutation.ExtractionThreadCount)
	mutation.Tasks = clonePointer(mutation.Tasks)
	if mutation.LocalNetworkSubnets != nil {
		copy := slices.Clone(*mutation.LocalNetworkSubnets)
		mutation.LocalNetworkSubnets = &copy
	}
	if mutation.SortRemoveWords != nil {
		copy := cloneSorting(Sorting{SortRemoveWords: *mutation.SortRemoveWords}).SortRemoveWords
		mutation.SortRemoveWords = &copy
	}
	if mutation.Subtitles != nil {
		copy := cloneManagement(Management{Subtitles: *mutation.Subtitles}).Subtitles
		mutation.Subtitles = &copy
	}
	if err := validateConfigurationMutation(mutation); err != nil {
		return Snapshot{}, err
	}
	if policy == nil && hasConfigurationPolicy(mutation) {
		return Snapshot{}, ErrUnavailable
	}
	if policy != nil {
		policy.mutation = mutation
	}
	return s.changeWithPolicy(ctx, actor, nil, func(tx catalogowner.OwnedTx, previous settingsRecord) (settingsRecord, error) {
		if mutation.StartupWizardCompleted != nil {
			actual, err := readInitialized(tx)
			if err != nil {
				return settingsRecord{}, err
			}
			if actual != *mutation.StartupWizardCompleted {
				return settingsRecord{}, &ValidationError{Fields: map[string]string{
					"IsStartupWizardCompleted": "initialization state is read-only and must match the server",
				}}
			}
		}
		if mutation.Section == ConfigurationFull {
			previous.Sorting = DefaultSorting()
			defaults := DefaultManagement()
			previous.Management.Metadata.PreferredMetadataLanguage = defaults.Metadata.PreferredMetadataLanguage
			previous.Management.Metadata.MetadataCountryCode = defaults.Metadata.MetadataCountryCode
			previous.Management.Metadata.EnableInternetProviders = defaults.Metadata.EnableInternetProviders
		}
		if mutation.PreferredMetadataLanguage != nil {
			previous.Management.Metadata.PreferredMetadataLanguage = *mutation.PreferredMetadataLanguage
		}
		if mutation.MetadataCountryCode != nil {
			previous.Management.Metadata.MetadataCountryCode = *mutation.MetadataCountryCode
		}
		if mutation.EnableInternetProviders != nil {
			previous.Management.Metadata.EnableInternetProviders = *mutation.EnableInternetProviders
		}
		if mutation.SortRemoveWords != nil {
			previous.Sorting = Sorting{SortRemoveWords: append([]string{}, (*mutation.SortRemoveWords)...)}
		}
		switch mutation.Section {
		case ConfigurationFull:
			previous.Overrides.ServerName = clonePointer(mutation.ServerName)
			previous.ServerNameMode = configurationNameMode(mutation.ServerName)
		case ConfigurationPartial:
			if mutation.ServerNamePresent {
				previous.Overrides.ServerName = clonePointer(mutation.ServerName)
				previous.ServerNameMode = configurationNameMode(mutation.ServerName)
			}
		case ConfigurationEncoding:
			// Absence in a complete named encoding object resets only this
			// compatibility ceiling. Native MaxWidth is never changed here.
			previous.Encoding.TranscodingMaxWidth = mutation.TranscodingMaxWidth
		case ConfigurationSubtitles:
			if mutation.Subtitles != nil {
				previous.Management.Subtitles = *mutation.Subtitles
			}
		case ConfigurationTasks:
			previous.Management.Tasks = *mutation.Tasks
		}
		previous.Runtime = s.applyRuntimeConfiguration(previous.Runtime, mutation)
		return previous, nil
	}, policy)
}

func configurationNameMode(value *string) ServerNameMode {
	if value == nil {
		return ServerNameUnset
	}
	if *value == "" {
		return ServerNameEmpty
	}
	return ServerNameCustom
}

func validateConfigurationMutation(value ConfigurationMutation) error {
	invalid := func(message string) error {
		return &ValidationError{Fields: map[string]string{"Configuration": message}}
	}
	if err := validateRuntimeConfiguration(value); err != nil {
		return err
	}
	if err := validateConfigurationPolicy(value); err != nil {
		return err
	}
	if value.SortRemoveWords != nil {
		if value.Section != ConfigurationFull && value.Section != ConfigurationPartial {
			return invalid("sorting belongs to server configuration")
		}
		if err := ValidateStoredSorting(Sorting{SortRemoveWords: *value.SortRemoveWords}); err != nil {
			return err
		}
	}
	if value.Section == ConfigurationSubtitles || value.Section == ConfigurationTasks {
		if value.ServerNamePresent || value.ServerName != nil || value.StartupWizardCompleted != nil ||
			value.TranscodingMaxWidthPresent || value.TranscodingMaxWidth != 0 || value.PreferredMetadataLanguage != nil ||
			value.MetadataCountryCode != nil || value.EnableInternetProviders != nil {
			return invalid("named management configuration cannot include another section")
		}
		management := DefaultManagement()
		if value.Section == ConfigurationSubtitles {
			if value.Subtitles == nil && value.AllowAssToText == nil || value.Tasks != nil {
				return invalid("supply subtitle configuration")
			}
			if value.Subtitles != nil {
				management.Subtitles = *value.Subtitles
			}
		} else {
			if value.Tasks == nil || value.Subtitles != nil {
				return invalid("supply task configuration")
			}
			management.Tasks = *value.Tasks
		}
		return ValidateManagement(management)
	}
	if value.Subtitles != nil || value.Tasks != nil {
		return invalid("management configuration requires its named section")
	}
	if value.PreferredMetadataLanguage != nil && !managementLanguage.MatchString(*value.PreferredMetadataLanguage) {
		return invalid("use a supported metadata language code")
	}
	if value.MetadataCountryCode != nil && !managementCountry.MatchString(*value.MetadataCountryCode) {
		return invalid("use an uppercase two-letter metadata country code")
	}
	if !value.ServerNamePresent && value.ServerName != nil {
		return invalid("a name value requires its explicit presence marker")
	}
	if !value.TranscodingMaxWidthPresent && value.TranscodingMaxWidth != 0 {
		return invalid("an encoding width value requires its explicit presence marker")
	}
	switch value.Section {
	case ConfigurationFull, ConfigurationPartial:
		if value.TranscodingMaxWidthPresent || value.TranscodingMaxWidth != 0 {
			return invalid("server configuration cannot include named encoding settings")
		}
		if value.ServerNamePresent {
			return validateName(configurationNameMode(value.ServerName), value.ServerName)
		}
	case ConfigurationEncoding:
		if value.ServerNamePresent || value.ServerName != nil || value.StartupWizardCompleted != nil || value.PreferredMetadataLanguage != nil || value.MetadataCountryCode != nil || value.EnableInternetProviders != nil {
			return invalid("named encoding configuration cannot include server settings")
		}
		return validateEncoding(Encoding{TranscodingMaxWidth: value.TranscodingMaxWidth})
	default:
		return invalid("use a supported configuration section")
	}
	return nil
}

// Keep the same persisted predicate as identity.Store.Initialized: a surviving
// account also closes setup even if no setup_completed setting exists.
func readInitialized(tx catalogowner.OwnedTx) (bool, error) {
	var initialized bool
	err := tx.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM server_settings WHERE key = 'setup_completed' AND value = 'true')
		OR EXISTS (SELECT 1 FROM users)`).Scan(&initialized)
	if err != nil {
		return false, fmt.Errorf("read configuration initialization state: %w", err)
	}
	return initialized, nil
}
