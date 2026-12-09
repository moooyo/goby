package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/logicalbackup"
)

const logicalBackupCollectionsLibraryID = "00000000000000000000000000000030"

const (
	logicalSettingNSManaged        = "managed_settings"
	logicalSettingNSServerPolicy   = "server_policy"
	logicalSettingNSServerSettings = "server_settings"
	logicalSettingNSProviderConfig = "provider_configuration"
)

type logicalBackupQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// pgLogicalBackupStore adapts a PostgreSQL connection pool to the schema-independent
// logicalbackup DataSource, DataSink, and TransactionalSink interfaces.
//
// Each HTTP export or import creates its own pgLogicalBackupStore instance so
// active import transaction state is strictly request-scoped.
type pgLogicalBackupStore struct {
	pool *pgxpool.Pool
	tx   pgx.Tx
}

var (
	_ logicalbackup.DataSource        = (*pgLogicalBackupStore)(nil)
	_ logicalbackup.DataSink          = (*pgLogicalBackupStore)(nil)
	_ logicalbackup.TransactionalSink = (*pgLogicalBackupStore)(nil)
)

func newPGLogicalBackupStore(pool *pgxpool.Pool) *pgLogicalBackupStore {
	if pool == nil {
		return nil
	}
	return &pgLogicalBackupStore{pool: pool}
}

func (s *pgLogicalBackupStore) querier() (logicalBackupQuerier, error) {
	if s == nil {
		return nil, errors.New("logical backup store is not configured")
	}
	if s.tx != nil {
		return s.tx, nil
	}
	if s.pool != nil {
		return s.pool, nil
	}
	return nil, errors.New("logical backup database pool is not configured")
}

// BeginImport starts the single PostgreSQL transaction used to apply Phase 2
// verified logical backup records atomically.
func (s *pgLogicalBackupStore) BeginImport(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return errors.New("logical backup database pool is not configured")
	}
	if s.tx != nil {
		return errors.New("logical backup import transaction already active")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin logical backup import transaction: %w", err)
	}
	s.tx = tx
	return nil
}

// CommitImport commits the active Phase 2 logical backup transaction.
func (s *pgLogicalBackupStore) CommitImport(ctx context.Context) error {
	if s == nil || s.tx == nil {
		return errors.New("no active logical backup import transaction")
	}
	tx := s.tx
	s.tx = nil
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit logical backup import transaction: %w", err)
	}
	return nil
}

// RollbackImport aborts the active Phase 2 logical backup transaction.
func (s *pgLogicalBackupStore) RollbackImport(ctx context.Context) error {
	if s == nil || s.tx == nil {
		return nil
	}
	tx := s.tx
	s.tx = nil
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return fmt.Errorf("rollback logical backup import transaction: %w", err)
	}
	return nil
}

// StreamUsers exports portable user accounts from PostgreSQL without session
// tokens or database primary keys. PasswordHash is passed through so the
// logicalbackup engine strips it unless IncludeCredentials + encryption are set.
func (s *pgLogicalBackupStore) StreamUsers(ctx context.Context, emit func(logicalbackup.UserRecord) error) error {
	q, err := s.querier()
	if err != nil {
		return err
	}
	rows, err := q.Query(ctx, `
		SELECT name, normalized_name, is_administrator, is_disabled,
		       policy, configuration, password_hash, created_at
		FROM users
		ORDER BY normalized_name, id`)
	if err != nil {
		return fmt.Errorf("query users for logical export: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			name           string
			normalizedName string
			isAdmin        bool
			isDisabled     bool
			policyRaw      []byte
			configRaw      []byte
			passwordHash   string
			createdAt      time.Time
		)
		if err := rows.Scan(
			&name, &normalizedName, &isAdmin, &isDisabled,
			&policyRaw, &configRaw, &passwordHash, &createdAt,
		); err != nil {
			return fmt.Errorf("scan user for logical export: %w", err)
		}
		rec := logicalbackup.UserRecord{
			Username:        name,
			NormalizedName:  normalizedName,
			IsAdmin:         isAdmin,
			IsHidden:        extractPolicyIsHidden(policyRaw),
			IsDisabled:      isDisabled,
			PolicyJSON:      cloneJSONRaw(policyRaw),
			PreferencesJSON: cloneJSONRaw(configRaw),
			PasswordHash:    passwordHash,
			CreatedAt:       createdAt.UTC(),
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
	return rows.Err()
}

// StreamWatchStates exports per-user playback progress keyed by portable media
// identity (username, media type, library name, relative path, provider IDs).
func (s *pgLogicalBackupStore) StreamWatchStates(ctx context.Context, emit func(logicalbackup.WatchStateRecord) error) error {
	q, err := s.querier()
	if err != nil {
		return err
	}
	rows, err := q.Query(ctx, `
		SELECT u.name,
		       i.type,
		       l.name,
		       i.relative_path,
		       COALESCE(ms.effective->'ProviderIds', i.local_metadata->'ProviderIds', '{}'::jsonb),
		       COALESCE(ps.provider_ids, '{}'::jsonb),
		       uid.played,
		       uid.is_favorite,
		       uid.playback_position_ticks,
		       uid.play_count,
		       uid.last_played_at
		FROM user_item_data uid
		JOIN users u ON u.id = uid.user_id
		JOIN items i ON i.id = uid.item_id
		JOIN libraries l ON l.id = i.library_id
		LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
		LEFT JOIN LATERAL (
			SELECT jsonb_object_agg(ips.provider, ips.provider_id) AS provider_ids
			FROM item_provider_sources ips
			WHERE ips.item_id = i.id
		) ps ON true
		ORDER BY u.normalized_name, l.name, i.relative_path, i.id`)
	if err != nil {
		return fmt.Errorf("query watch states for logical export: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			username        string
			mediaType       string
			libraryName     string
			relativePath    string
			metaProviderRaw []byte
			srcProviderRaw  []byte
			played          bool
			isFavorite      bool
			positionTicks   int64
			playCount       int
			lastPlayedAt    *time.Time
		)
		if err := rows.Scan(
			&username, &mediaType, &libraryName, &relativePath,
			&metaProviderRaw, &srcProviderRaw,
			&played, &isFavorite, &positionTicks, &playCount, &lastPlayedAt,
		); err != nil {
			return fmt.Errorf("scan watch state for logical export: %w", err)
		}
		providerIDs := mergeProviderIDMaps(parseProviderIDMap(metaProviderRaw), parseProviderIDMap(srcProviderRaw))
		if strings.TrimSpace(relativePath) == "" && len(providerIDs) == 0 {
			continue
		}
		var playedTime time.Time
		if lastPlayedAt != nil {
			playedTime = lastPlayedAt.UTC()
		}
		rec := logicalbackup.WatchStateRecord{
			Username:              username,
			MediaType:             mediaType,
			LibraryName:           libraryName,
			RelativePath:          relativePath,
			ProviderIDs:           providerIDs,
			Played:                played,
			IsFavorite:            isFavorite,
			PlaybackPositionTicks: positionTicks,
			PlayCount:             playCount,
			LastPlayedAt:          playedTime,
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
	return rows.Err()
}

// StreamMetadataOverrides exports user-edited and locked metadata fields from
// item_metadata_state keyed by portable media identity.
func (s *pgLogicalBackupStore) StreamMetadataOverrides(ctx context.Context, emit func(logicalbackup.MetadataOverrideRecord) error) error {
	q, err := s.querier()
	if err != nil {
		return err
	}
	rows, err := q.Query(ctx, `
		SELECT i.type,
		       l.name,
		       i.relative_path,
		       COALESCE(ms.effective->'ProviderIds', i.local_metadata->'ProviderIds', '{}'::jsonb),
		       COALESCE(ps.provider_ids, '{}'::jsonb),
		       ms.overrides,
		       ms.locked_values
		FROM item_metadata_state ms
		JOIN items i ON i.id = ms.item_id
		JOIN libraries l ON l.id = i.library_id
		LEFT JOIN LATERAL (
			SELECT jsonb_object_agg(ips.provider, ips.provider_id) AS provider_ids
			FROM item_provider_sources ips
			WHERE ips.item_id = i.id
		) ps ON true
		WHERE ms.overrides <> '{}'::jsonb OR ms.locked_values <> '{}'::jsonb
		ORDER BY l.name, i.relative_path, i.id`)
	if err != nil {
		return fmt.Errorf("query metadata overrides for logical export: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			mediaType       string
			libraryName     string
			relativePath    string
			metaProviderRaw []byte
			srcProviderRaw  []byte
			overridesRaw    []byte
			lockedRaw       []byte
		)
		if err := rows.Scan(
			&mediaType, &libraryName, &relativePath,
			&metaProviderRaw, &srcProviderRaw,
			&overridesRaw, &lockedRaw,
		); err != nil {
			return fmt.Errorf("scan metadata override for logical export: %w", err)
		}
		providerIDs := mergeProviderIDMaps(parseProviderIDMap(metaProviderRaw), parseProviderIDMap(srcProviderRaw))
		if strings.TrimSpace(relativePath) == "" && len(providerIDs) == 0 {
			continue
		}
		rec, err := buildMetadataOverrideRecord(mediaType, libraryName, relativePath, providerIDs, overridesRaw, lockedRaw)
		if err != nil {
			return err
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
	return rows.Err()
}

// StreamCollections exports curated media collections and their ordered
// portable member references.
func (s *pgLogicalBackupStore) StreamCollections(ctx context.Context, emit func(logicalbackup.CollectionRecord) error) error {
	q, err := s.querier()
	if err != nil {
		return err
	}

	type collectionHeader struct {
		itemID   string
		name     string
		sortName string
		overview string
	}
	var headers []collectionHeader

	rows, err := q.Query(ctx, `
		SELECT mc.item_id, ci.name, ci.sort_name, ci.overview
		FROM media_collections mc
		JOIN items ci ON ci.id = mc.item_id
		ORDER BY ci.sort_name, ci.name, mc.item_id`)
	if err != nil {
		return fmt.Errorf("query collections for logical export: %w", err)
	}
	for rows.Next() {
		var h collectionHeader
		if err := rows.Scan(&h.itemID, &h.name, &h.sortName, &h.overview); err != nil {
			rows.Close()
			return fmt.Errorf("scan collection for logical export: %w", err)
		}
		headers = append(headers, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if len(headers) == 0 {
		return nil
	}

	membersByCollection := make(map[string][]logicalbackup.PortableMediaRef, len(headers))
	entryRows, err := q.Query(ctx, `
		SELECT mce.collection_id,
		       mi.type,
		       ml.name,
		       mi.relative_path,
		       COALESCE(ms.effective->'ProviderIds', mi.local_metadata->'ProviderIds', '{}'::jsonb),
		       COALESCE(ps.provider_ids, '{}'::jsonb)
		FROM media_collection_entries mce
		JOIN items mi ON mi.id = mce.item_id
		JOIN libraries ml ON ml.id = mi.library_id
		LEFT JOIN item_metadata_state ms ON ms.item_id = mi.id
		LEFT JOIN LATERAL (
			SELECT jsonb_object_agg(ips.provider, ips.provider_id) AS provider_ids
			FROM item_provider_sources ips
			WHERE ips.item_id = mi.id
		) ps ON true
		ORDER BY mce.collection_id, mce."position", mce.id`)
	if err != nil {
		return fmt.Errorf("query collection entries for logical export: %w", err)
	}
	for entryRows.Next() {
		var (
			collectionID    string
			mediaType       string
			libraryName     string
			relativePath    string
			metaProviderRaw []byte
			srcProviderRaw  []byte
		)
		if err := entryRows.Scan(
			&collectionID, &mediaType, &libraryName, &relativePath,
			&metaProviderRaw, &srcProviderRaw,
		); err != nil {
			entryRows.Close()
			return fmt.Errorf("scan collection entry for logical export: %w", err)
		}
		providerIDs := mergeProviderIDMaps(parseProviderIDMap(metaProviderRaw), parseProviderIDMap(srcProviderRaw))
		if strings.TrimSpace(relativePath) == "" && len(providerIDs) == 0 {
			continue
		}
		membersByCollection[collectionID] = append(membersByCollection[collectionID], logicalbackup.PortableMediaRef{
			MediaType:    mediaType,
			LibraryName:  libraryName,
			RelativePath: relativePath,
			ProviderIDs:  providerIDs,
		})
	}
	if err := entryRows.Err(); err != nil {
		entryRows.Close()
		return err
	}
	entryRows.Close()

	for _, h := range headers {
		if strings.TrimSpace(h.name) == "" {
			continue
		}
		rec := logicalbackup.CollectionRecord{
			Name:     h.name,
			SortName: h.sortName,
			Overview: h.overview,
			Items:    membersByCollection[h.itemID],
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
	return nil
}

type managedServerIdentitySetting struct {
	Mode string  `json:"mode"`
	Name *string `json:"name"`
}

// StreamSettings exports managed_settings, server_policy_settings,
// server_settings, and encrypted provider_configuration entries. Secret or
// credential keys are tagged Secret: true so logicalbackup.Export enforces age
// encryption automatically.
func (s *pgLogicalBackupStore) StreamSettings(ctx context.Context, emit func(logicalbackup.SettingRecord) error) error {
	q, err := s.querier()
	if err != nil {
		return err
	}

	if err := s.streamManagedSettings(ctx, q, emit); err != nil {
		return err
	}
	if err := s.streamServerPolicySettings(ctx, q, emit); err != nil {
		return err
	}
	if err := s.streamServerSettings(ctx, q, emit); err != nil {
		return err
	}
	if err := s.streamProviderConfiguration(ctx, q, emit); err != nil {
		return err
	}
	return nil
}

func (s *pgLogicalBackupStore) streamManagedSettings(ctx context.Context, q logicalBackupQuerier, emit func(logicalbackup.SettingRecord) error) error {
	var (
		serverName            *string
		serverNameMode        string
		maxBitrate            *int64
		maxWidth              *int
		maxHeight             *int
		maxAudioChannels      *int
		compatibilityMaxWidth int
		managementRaw         []byte
		runtimeOverridesRaw   []byte
		sortRemoveWords       []string
	)
	err := q.QueryRow(ctx, `
		SELECT server_name, server_name_mode, max_bitrate, max_width, max_height,
		       max_audio_channels, compatibility_max_width, management,
		       runtime_overrides, sort_remove_words
		FROM managed_settings
		WHERE id = 1`).Scan(
		&serverName, &serverNameMode, &maxBitrate, &maxWidth, &maxHeight,
		&maxAudioChannels, &compatibilityMaxWidth, &managementRaw,
		&runtimeOverridesRaw, &sortRemoveWords,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("query managed_settings for logical export: %w", err)
	}

	entries := []struct {
		key   string
		value any
	}{
		{"server_identity", managedServerIdentitySetting{Mode: serverNameMode, Name: serverName}},
		{"max_bitrate", maxBitrate},
		{"max_width", maxWidth},
		{"max_height", maxHeight},
		{"max_audio_channels", maxAudioChannels},
		{"compatibility_max_width", compatibilityMaxWidth},
		{"management", cloneJSONRaw(managementRaw)},
		{"runtime_overrides", cloneJSONRaw(runtimeOverridesRaw)},
		{"sort_remove_words", sortRemoveWords},
	}
	for _, entry := range entries {
		encoded, err := json.Marshal(entry.value)
		if err != nil {
			return fmt.Errorf("marshal managed_settings.%s: %w", entry.key, err)
		}
		if err := emit(logicalbackup.SettingRecord{
			Namespace: logicalSettingNSManaged,
			Key:       entry.key,
			ValueJSON: encoded,
			Secret:    isSecretSettingKey(entry.key),
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *pgLogicalBackupStore) streamServerPolicySettings(ctx context.Context, q logicalBackupQuerier, emit func(logicalbackup.SettingRecord) error) error {
	var (
		enableRemoteAccess  bool
		localNetworkSubnets []string
		uiCulture           string
	)
	err := q.QueryRow(ctx, `
		SELECT enable_remote_access, local_network_subnets, ui_culture
		FROM server_policy_settings
		WHERE id = 1`).Scan(&enableRemoteAccess, &localNetworkSubnets, &uiCulture)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("query server_policy_settings for logical export: %w", err)
	}

	entries := []struct {
		key   string
		value any
	}{
		{"enable_remote_access", enableRemoteAccess},
		{"local_network_subnets", localNetworkSubnets},
		{"ui_culture", uiCulture},
	}
	for _, entry := range entries {
		encoded, err := json.Marshal(entry.value)
		if err != nil {
			return fmt.Errorf("marshal server_policy.%s: %w", entry.key, err)
		}
		if err := emit(logicalbackup.SettingRecord{
			Namespace: logicalSettingNSServerPolicy,
			Key:       entry.key,
			ValueJSON: encoded,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *pgLogicalBackupStore) streamServerSettings(ctx context.Context, q logicalBackupQuerier, emit func(logicalbackup.SettingRecord) error) error {
	rows, err := q.Query(ctx, `SELECT key, value FROM server_settings ORDER BY key`)
	if err != nil {
		return fmt.Errorf("query server_settings for logical export: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return fmt.Errorf("scan server_settings for logical export: %w", err)
		}
		if strings.TrimSpace(key) == "" {
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("marshal server_settings.%s: %w", key, err)
		}
		if err := emit(logicalbackup.SettingRecord{
			Namespace: logicalSettingNSServerSettings,
			Key:       key,
			ValueJSON: encoded,
			Secret:    isSecretSettingKey(key),
		}); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *pgLogicalBackupStore) streamProviderConfiguration(ctx context.Context, q logicalBackupQuerier, emit func(logicalbackup.SettingRecord) error) error {
	var ciphertext []byte
	err := q.QueryRow(ctx, `SELECT configuration_ciphertext FROM provider_configuration WHERE id = 1`).Scan(&ciphertext)
	if errors.Is(err, pgx.ErrNoRows) || len(ciphertext) == 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("query provider_configuration for logical export: %w", err)
	}
	encoded, err := json.Marshal(base64.StdEncoding.EncodeToString(ciphertext))
	if err != nil {
		return fmt.Errorf("marshal provider_configuration: %w", err)
	}
	return emit(logicalbackup.SettingRecord{
		Namespace: logicalSettingNSProviderConfig,
		Key:       "configuration_ciphertext",
		ValueJSON: encoded,
		Secret:    true,
	})
}

// ImportUser applies a portable UserRecord into PostgreSQL under strategy.
func (s *pgLogicalBackupStore) ImportUser(ctx context.Context, rec logicalbackup.UserRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	q, err := s.querier()
	if err != nil {
		return "", err
	}

	username := strings.TrimSpace(rec.Username)
	norm := strings.ToLower(strings.TrimSpace(rec.NormalizedName))
	if norm == "" {
		norm = strings.ToLower(username)
	}

	policyJSON := ensurePolicyIsHidden(rec.PolicyJSON, rec.IsHidden)
	configJSON := normalizeJSONObject(rec.PreferencesJSON)

	var existingID, existingHash string
	var existingHasPassword bool
	err = q.QueryRow(ctx, `
		SELECT id, password_hash, has_password
		FROM users
		WHERE normalized_name = $1`, norm).Scan(&existingID, &existingHash, &existingHasPassword)

	if errors.Is(err, pgx.ErrNoRows) {
		id, idErr := randomLogicalHexID()
		if idErr != nil {
			return "", idErr
		}
		passwordHash := rec.PasswordHash
		hasPassword := passwordHash != ""
		createdAt := rec.CreatedAt.UTC()
		if createdAt.IsZero() {
			createdAt = time.Now().UTC()
		}
		if _, err := q.Exec(ctx, `
			INSERT INTO users (
				id, name, normalized_name, password_hash, has_password,
				is_administrator, is_disabled, policy, configuration, created_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9::jsonb, $10)`,
			id, username, norm, passwordHash, hasPassword,
			rec.IsAdmin, rec.IsDisabled, policyJSON, configJSON, createdAt,
		); err != nil {
			return "", fmt.Errorf("insert user %q: %w", username, err)
		}
		return logicalbackup.ActionImported, nil
	}
	if err != nil {
		return "", fmt.Errorf("lookup user %q: %w", username, err)
	}

	if strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}

	passwordHash := existingHash
	hasPassword := existingHasPassword
	if rec.PasswordHash != "" {
		passwordHash = rec.PasswordHash
		hasPassword = true
	}

	if _, err := q.Exec(ctx, `
		UPDATE users
		SET name = $2,
		    password_hash = $3,
		    has_password = $4,
		    is_administrator = $5,
		    is_disabled = $6,
		    policy = $7::jsonb,
		    configuration = $8::jsonb,
		    management_revision = management_revision + 1,
		    configuration_revision = configuration_revision + 1,
		    updated_at = clock_timestamp()
		WHERE id = $1`,
		existingID, username, passwordHash, hasPassword,
		rec.IsAdmin, rec.IsDisabled, policyJSON, configJSON,
	); err != nil {
		return "", fmt.Errorf("update user %q: %w", username, err)
	}
	return logicalbackup.ActionUpdated, nil
}

// ImportWatchState resolves a portable WatchStateRecord to a local user and
// media item and applies conflict resolution (including MergeWatchState).
func (s *pgLogicalBackupStore) ImportWatchState(ctx context.Context, rec logicalbackup.WatchStateRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	q, err := s.querier()
	if err != nil {
		return "", err
	}

	normUser := strings.ToLower(strings.TrimSpace(rec.Username))
	var userID string
	err = q.QueryRow(ctx, `SELECT id FROM users WHERE normalized_name = $1`, normUser).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return logicalbackup.ActionSkipped, nil
	}
	if err != nil {
		return "", fmt.Errorf("lookup watch state user %q: %w", rec.Username, err)
	}

	itemID, found, err := resolvePortableMediaRef(ctx, q, rec.MediaRef())
	if err != nil {
		return "", err
	}
	if !found {
		return logicalbackup.ActionSkipped, nil
	}

	var (
		existingPlayed    bool
		existingFavorite  bool
		existingTicks     int64
		existingPlayCount int
		existingLastAt    *time.Time
	)
	err = q.QueryRow(ctx, `
		SELECT played, is_favorite, playback_position_ticks, play_count, last_played_at
		FROM user_item_data
		WHERE user_id = $1 AND item_id = $2`, userID, itemID).Scan(
		&existingPlayed, &existingFavorite, &existingTicks, &existingPlayCount, &existingLastAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := q.Exec(ctx, `
			INSERT INTO user_item_data (
				user_id, item_id, playback_position_ticks, play_count,
				is_favorite, played, last_played_at, updated_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, clock_timestamp())`,
			userID, itemID, rec.PlaybackPositionTicks, rec.PlayCount,
			rec.IsFavorite, rec.Played, nullableUTCTime(rec.LastPlayedAt),
		); err != nil {
			return "", fmt.Errorf("insert watch state: %w", err)
		}
		return logicalbackup.ActionImported, nil
	}
	if err != nil {
		return "", fmt.Errorf("lookup watch state: %w", err)
	}

	if strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}

	target := rec
	if strategy == logicalbackup.ConflictMergeLatest {
		var existingTime time.Time
		if existingLastAt != nil {
			existingTime = existingLastAt.UTC()
		}
		existing := logicalbackup.WatchStateRecord{
			Username:              rec.Username,
			MediaType:             rec.MediaType,
			LibraryName:           rec.LibraryName,
			RelativePath:          rec.RelativePath,
			ProviderIDs:           rec.ProviderIDs,
			Played:                existingPlayed,
			IsFavorite:            existingFavorite,
			PlaybackPositionTicks: existingTicks,
			PlayCount:             existingPlayCount,
			LastPlayedAt:          existingTime,
		}
		target = logicalbackup.MergeWatchState(existing, rec)
		if target.Played == existing.Played &&
			target.IsFavorite == existing.IsFavorite &&
			target.PlaybackPositionTicks == existing.PlaybackPositionTicks &&
			target.PlayCount == existing.PlayCount &&
			target.LastPlayedAt.Equal(existing.LastPlayedAt) {
			return logicalbackup.ActionSkipped, nil
		}
	}

	if _, err := q.Exec(ctx, `
		UPDATE user_item_data
		SET playback_position_ticks = $3,
		    play_count = $4,
		    is_favorite = $5,
		    played = $6,
		    last_played_at = $7,
		    updated_at = clock_timestamp()
		WHERE user_id = $1 AND item_id = $2`,
		userID, itemID, target.PlaybackPositionTicks, target.PlayCount,
		target.IsFavorite, target.Played, nullableUTCTime(target.LastPlayedAt),
	); err != nil {
		return "", fmt.Errorf("update watch state: %w", err)
	}
	return logicalbackup.ActionUpdated, nil
}

// ImportMetadataOverride resolves a portable MetadataOverrideRecord to a local
// item and applies its overrides and locked fields into item_metadata_state.
func (s *pgLogicalBackupStore) ImportMetadataOverride(ctx context.Context, rec logicalbackup.MetadataOverrideRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	q, err := s.querier()
	if err != nil {
		return "", err
	}

	itemID, found, err := resolvePortableMediaRef(ctx, q, rec.MediaRef())
	if err != nil {
		return "", err
	}
	if !found {
		return logicalbackup.ActionSkipped, nil
	}

	incomingOverrides, incomingLocked, err := buildMetadataOverridePatch(rec)
	if err != nil {
		return "", err
	}

	var existingOverridesRaw, existingLockedRaw []byte
	err = q.QueryRow(ctx, `
		SELECT overrides, locked_values
		FROM item_metadata_state
		WHERE item_id = $1`, itemID).Scan(&existingOverridesRaw, &existingLockedRaw)

	if errors.Is(err, pgx.ErrNoRows) {
		overridesBytes, err := json.Marshal(incomingOverrides)
		if err != nil {
			return "", err
		}
		lockedBytes, err := json.Marshal(incomingLocked)
		if err != nil {
			return "", err
		}
		if _, err := q.Exec(ctx, `
			INSERT INTO item_metadata_state (
				item_id, automatic, source_key, overrides, locked_values,
				effective, revision, last_edited_at, updated_at
			)
			VALUES ($1, '{}'::jsonb, '{}'::jsonb, $2::jsonb, $3::jsonb, $2::jsonb, 1, clock_timestamp(), clock_timestamp())`,
			itemID, overridesBytes, lockedBytes,
		); err != nil {
			return "", fmt.Errorf("insert metadata override: %w", err)
		}
		return logicalbackup.ActionImported, nil
	}
	if err != nil {
		return "", fmt.Errorf("lookup metadata override: %w", err)
	}

	existingOverrides := parseJSONRawMap(existingOverridesRaw)
	existingLocked := parseJSONRawMap(existingLockedRaw)

	if strategy == logicalbackup.ConflictSkip && (len(existingOverrides) > 0 || len(existingLocked) > 0) {
		return logicalbackup.ActionSkipped, nil
	}

	finalOverrides := incomingOverrides
	finalLocked := incomingLocked
	if strategy == logicalbackup.ConflictMergeLatest {
		finalOverrides = mergeJSONRawMaps(existingOverrides, incomingOverrides)
		finalLocked = mergeJSONRawMaps(existingLocked, incomingLocked)
	}

	overridesBytes, err := json.Marshal(finalOverrides)
	if err != nil {
		return "", err
	}
	lockedBytes, err := json.Marshal(finalLocked)
	if err != nil {
		return "", err
	}
	if _, err := q.Exec(ctx, `
		UPDATE item_metadata_state
		SET overrides = $2::jsonb,
		    locked_values = $3::jsonb,
		    effective = COALESCE(effective, automatic) || $2::jsonb,
		    revision = revision + 1,
		    last_edited_at = clock_timestamp(),
		    updated_at = clock_timestamp()
		WHERE item_id = $1`,
		itemID, overridesBytes, lockedBytes,
	); err != nil {
		return "", fmt.Errorf("update metadata override: %w", err)
	}
	return logicalbackup.ActionUpdated, nil
}

// ImportCollection imports a curated collection and resolves its portable
// member references to local catalog item IDs.
func (s *pgLogicalBackupStore) ImportCollection(ctx context.Context, rec logicalbackup.CollectionRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	q, err := s.querier()
	if err != nil {
		return "", err
	}

	name := strings.TrimSpace(rec.Name)
	sortName := strings.TrimSpace(rec.SortName)
	if sortName == "" {
		sortName = strings.ToLower(name)
	}

	memberIDs := make([]string, 0, len(rec.Items))
	seenMembers := make(map[string]bool, len(rec.Items))
	for _, ref := range rec.Items {
		itemID, found, err := resolvePortableMediaRef(ctx, q, ref)
		if err != nil {
			return "", err
		}
		if !found || seenMembers[itemID] {
			continue
		}
		seenMembers[itemID] = true
		memberIDs = append(memberIDs, itemID)
	}

	var existingID string
	err = q.QueryRow(ctx, `
		SELECT mc.item_id
		FROM media_collections mc
		JOIN items ci ON ci.id = mc.item_id
		WHERE lower(ci.name) = lower($1)
		ORDER BY mc.item_id
		LIMIT 1`, name).Scan(&existingID)

	if errors.Is(err, pgx.ErrNoRows) {
		var ownerID string
		ownerErr := q.QueryRow(ctx, `
			SELECT id FROM users
			ORDER BY is_administrator DESC, created_at ASC, id ASC
			LIMIT 1`).Scan(&ownerID)
		if errors.Is(ownerErr, pgx.ErrNoRows) {
			return logicalbackup.ActionSkipped, nil
		}
		if ownerErr != nil {
			return "", fmt.Errorf("lookup collection owner: %w", ownerErr)
		}

		if _, err := q.Exec(ctx, `
			INSERT INTO libraries (id, name, collection_type)
			VALUES ($1, 'Collections', 'mixed')
			ON CONFLICT (id) DO NOTHING`, logicalBackupCollectionsLibraryID); err != nil {
			return "", fmt.Errorf("ensure collections library: %w", err)
		}

		collectionID, idErr := randomLogicalHexID()
		if idErr != nil {
			return "", idErr
		}
		if _, err := q.Exec(ctx, `
			INSERT INTO items (id, library_id, name, sort_name, overview, type, is_folder)
			VALUES ($1, $2, $3, $4, $5, 'BoxSet', true)`,
			collectionID, logicalBackupCollectionsLibraryID, name, sortName, rec.Overview,
		); err != nil {
			return "", fmt.Errorf("insert collection item %q: %w", name, err)
		}
		if _, err := q.Exec(ctx, `
			INSERT INTO media_collections (item_id, owner_id, kind, media_type, is_public, is_locked)
			VALUES ($1, $2, 'BoxSet', '', true, false)`,
			collectionID, ownerID,
		); err != nil {
			return "", fmt.Errorf("insert collection %q: %w", name, err)
		}
		for pos, memberID := range memberIDs {
			if memberID == collectionID {
				continue
			}
			if _, err := q.Exec(ctx, `
				INSERT INTO media_collection_entries (collection_id, item_id, "position")
				VALUES ($1, $2, $3)`, collectionID, memberID, pos); err != nil {
				return "", fmt.Errorf("insert collection member for %q: %w", name, err)
			}
		}
		return logicalbackup.ActionImported, nil
	}
	if err != nil {
		return "", fmt.Errorf("lookup collection %q: %w", name, err)
	}

	if strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}

	if _, err := q.Exec(ctx, `
		UPDATE items
		SET sort_name = $2, overview = $3, updated_at = clock_timestamp()
		WHERE id = $1`, existingID, sortName, rec.Overview); err != nil {
		return "", fmt.Errorf("update collection item %q: %w", name, err)
	}

	switch strategy {
	case logicalbackup.ConflictOverwrite:
		if _, err := q.Exec(ctx, `DELETE FROM media_collection_entries WHERE collection_id = $1`, existingID); err != nil {
			return "", fmt.Errorf("clear collection entries for %q: %w", name, err)
		}
		pos := 0
		for _, memberID := range memberIDs {
			if memberID == existingID {
				continue
			}
			if _, err := q.Exec(ctx, `
				INSERT INTO media_collection_entries (collection_id, item_id, "position")
				VALUES ($1, $2, $3)`, existingID, memberID, pos); err != nil {
				return "", fmt.Errorf("insert collection member for %q: %w", name, err)
			}
			pos++
		}
	default: // ConflictMergeLatest
		existingMembers := make(map[string]bool)
		var nextPos int
		mRows, err := q.Query(ctx, `
			SELECT item_id, "position"
			FROM media_collection_entries
			WHERE collection_id = $1
			ORDER BY "position", id`, existingID)
		if err != nil {
			return "", fmt.Errorf("query existing collection entries for %q: %w", name, err)
		}
		for mRows.Next() {
			var mid string
			var pos int
			if err := mRows.Scan(&mid, &pos); err != nil {
				mRows.Close()
				return "", err
			}
			existingMembers[mid] = true
			if pos >= nextPos {
				nextPos = pos + 1
			}
		}
		if err := mRows.Err(); err != nil {
			mRows.Close()
			return "", err
		}
		mRows.Close()

		for _, memberID := range memberIDs {
			if memberID == existingID || existingMembers[memberID] {
				continue
			}
			if _, err := q.Exec(ctx, `
				INSERT INTO media_collection_entries (collection_id, item_id, "position")
				VALUES ($1, $2, $3)`, existingID, memberID, nextPos); err != nil {
				return "", fmt.Errorf("append collection member for %q: %w", name, err)
			}
			existingMembers[memberID] = true
			nextPos++
		}
	}

	if _, err := q.Exec(ctx, `UPDATE media_collections SET updated_at = clock_timestamp() WHERE item_id = $1`, existingID); err != nil {
		return "", fmt.Errorf("touch collection %q: %w", name, err)
	}
	return logicalbackup.ActionUpdated, nil
}

// ImportSetting applies a portable SettingRecord into managed_settings,
// server_policy_settings, server_settings, or provider_configuration.
func (s *pgLogicalBackupStore) ImportSetting(ctx context.Context, rec logicalbackup.SettingRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	q, err := s.querier()
	if err != nil {
		return "", err
	}

	switch rec.Namespace {
	case logicalSettingNSServerSettings:
		return importServerSetting(ctx, q, rec, strategy)
	case logicalSettingNSManaged:
		return importManagedSetting(ctx, q, rec, strategy)
	case logicalSettingNSServerPolicy:
		return importServerPolicySetting(ctx, q, rec, strategy)
	case logicalSettingNSProviderConfig:
		return importProviderConfigSetting(ctx, q, rec, strategy)
	default:
		return logicalbackup.ActionSkipped, nil
	}
}

func importServerSetting(ctx context.Context, q logicalBackupQuerier, rec logicalbackup.SettingRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	var val string
	if len(rec.ValueJSON) > 0 {
		if err := json.Unmarshal(rec.ValueJSON, &val); err != nil {
			val = string(bytes.TrimSpace(rec.ValueJSON))
		}
	}
	var existing string
	err := q.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = $1`, rec.Key).Scan(&existing)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := q.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, $2)`, rec.Key, val); err != nil {
			return "", fmt.Errorf("insert server_settings.%s: %w", rec.Key, err)
		}
		return logicalbackup.ActionImported, nil
	}
	if err != nil {
		return "", fmt.Errorf("lookup server_settings.%s: %w", rec.Key, err)
	}
	if strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}
	if _, err := q.Exec(ctx, `
		UPDATE server_settings
		SET value = $2, updated_at = clock_timestamp()
		WHERE key = $1`, rec.Key, val); err != nil {
		return "", fmt.Errorf("update server_settings.%s: %w", rec.Key, err)
	}
	return logicalbackup.ActionUpdated, nil
}

func importManagedSetting(ctx context.Context, q logicalBackupQuerier, rec logicalbackup.SettingRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	var existed bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM managed_settings WHERE id = 1)`).Scan(&existed); err != nil {
		return "", fmt.Errorf("check managed_settings existence: %w", err)
	}
	if existed && strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}
	if !existed {
		if _, err := q.Exec(ctx, `INSERT INTO managed_settings (id) VALUES (1) ON CONFLICT (id) DO NOTHING`); err != nil {
			return "", fmt.Errorf("initialize managed_settings row: %w", err)
		}
	}

	switch rec.Key {
	case "server_identity":
		var id managedServerIdentitySetting
		if err := json.Unmarshal(rec.ValueJSON, &id); err != nil {
			return "", fmt.Errorf("decode managed_settings.server_identity: %w", err)
		}
		if _, err := q.Exec(ctx, `
			UPDATE managed_settings
			SET server_name_mode = $1, server_name = $2, revision = revision + 1, updated_at = clock_timestamp()
			WHERE id = 1`, id.Mode, id.Name); err != nil {
			return "", fmt.Errorf("update managed_settings.server_identity: %w", err)
		}
	case "max_bitrate":
		var v *int64
		if err := json.Unmarshal(rec.ValueJSON, &v); err != nil {
			return "", fmt.Errorf("decode managed_settings.max_bitrate: %w", err)
		}
		if _, err := q.Exec(ctx, `UPDATE managed_settings SET max_bitrate = $1, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, v); err != nil {
			return "", fmt.Errorf("update managed_settings.max_bitrate: %w", err)
		}
	case "max_width":
		var v *int
		if err := json.Unmarshal(rec.ValueJSON, &v); err != nil {
			return "", fmt.Errorf("decode managed_settings.max_width: %w", err)
		}
		if _, err := q.Exec(ctx, `UPDATE managed_settings SET max_width = $1, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, v); err != nil {
			return "", fmt.Errorf("update managed_settings.max_width: %w", err)
		}
	case "max_height":
		var v *int
		if err := json.Unmarshal(rec.ValueJSON, &v); err != nil {
			return "", fmt.Errorf("decode managed_settings.max_height: %w", err)
		}
		if _, err := q.Exec(ctx, `UPDATE managed_settings SET max_height = $1, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, v); err != nil {
			return "", fmt.Errorf("update managed_settings.max_height: %w", err)
		}
	case "max_audio_channels":
		var v *int
		if err := json.Unmarshal(rec.ValueJSON, &v); err != nil {
			return "", fmt.Errorf("decode managed_settings.max_audio_channels: %w", err)
		}
		if _, err := q.Exec(ctx, `UPDATE managed_settings SET max_audio_channels = $1, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, v); err != nil {
			return "", fmt.Errorf("update managed_settings.max_audio_channels: %w", err)
		}
	case "compatibility_max_width":
		var v int
		if err := json.Unmarshal(rec.ValueJSON, &v); err != nil {
			return "", fmt.Errorf("decode managed_settings.compatibility_max_width: %w", err)
		}
		if _, err := q.Exec(ctx, `UPDATE managed_settings SET compatibility_max_width = $1, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, v); err != nil {
			return "", fmt.Errorf("update managed_settings.compatibility_max_width: %w", err)
		}
	case "management":
		raw := normalizeJSONObject(rec.ValueJSON)
		if _, err := q.Exec(ctx, `UPDATE managed_settings SET management = $1::jsonb, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, raw); err != nil {
			return "", fmt.Errorf("update managed_settings.management: %w", err)
		}
	case "runtime_overrides":
		raw := normalizeJSONObject(rec.ValueJSON)
		if _, err := q.Exec(ctx, `UPDATE managed_settings SET runtime_overrides = $1::jsonb, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, raw); err != nil {
			return "", fmt.Errorf("update managed_settings.runtime_overrides: %w", err)
		}
	case "sort_remove_words":
		var words []string
		if err := json.Unmarshal(rec.ValueJSON, &words); err != nil {
			return "", fmt.Errorf("decode managed_settings.sort_remove_words: %w", err)
		}
		if words == nil {
			words = []string{}
		}
		if _, err := q.Exec(ctx, `UPDATE managed_settings SET sort_remove_words = $1, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, words); err != nil {
			return "", fmt.Errorf("update managed_settings.sort_remove_words: %w", err)
		}
	default:
		return logicalbackup.ActionSkipped, nil
	}

	if !existed {
		return logicalbackup.ActionImported, nil
	}
	return logicalbackup.ActionUpdated, nil
}

func importServerPolicySetting(ctx context.Context, q logicalBackupQuerier, rec logicalbackup.SettingRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	var existed bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM server_policy_settings WHERE id = 1)`).Scan(&existed); err != nil {
		return "", fmt.Errorf("check server_policy_settings existence: %w", err)
	}
	if existed && strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}
	if !existed {
		if _, err := q.Exec(ctx, `INSERT INTO server_policy_settings (id) VALUES (1) ON CONFLICT (id) DO NOTHING`); err != nil {
			return "", fmt.Errorf("initialize server_policy_settings row: %w", err)
		}
	}

	switch rec.Key {
	case "enable_remote_access":
		var v bool
		if err := json.Unmarshal(rec.ValueJSON, &v); err != nil {
			return "", fmt.Errorf("decode server_policy.enable_remote_access: %w", err)
		}
		if _, err := q.Exec(ctx, `UPDATE server_policy_settings SET enable_remote_access = $1, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, v); err != nil {
			return "", fmt.Errorf("update server_policy.enable_remote_access: %w", err)
		}
	case "local_network_subnets":
		var subnets []string
		if err := json.Unmarshal(rec.ValueJSON, &subnets); err != nil {
			return "", fmt.Errorf("decode server_policy.local_network_subnets: %w", err)
		}
		if subnets == nil {
			subnets = []string{}
		}
		if _, err := q.Exec(ctx, `UPDATE server_policy_settings SET local_network_subnets = $1, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, subnets); err != nil {
			return "", fmt.Errorf("update server_policy.local_network_subnets: %w", err)
		}
	case "ui_culture":
		var culture string
		if err := json.Unmarshal(rec.ValueJSON, &culture); err != nil {
			return "", fmt.Errorf("decode server_policy.ui_culture: %w", err)
		}
		if _, err := q.Exec(ctx, `UPDATE server_policy_settings SET ui_culture = $1, revision = revision + 1, updated_at = clock_timestamp() WHERE id = 1`, culture); err != nil {
			return "", fmt.Errorf("update server_policy.ui_culture: %w", err)
		}
	default:
		return logicalbackup.ActionSkipped, nil
	}

	if !existed {
		return logicalbackup.ActionImported, nil
	}
	return logicalbackup.ActionUpdated, nil
}

func importProviderConfigSetting(ctx context.Context, q logicalBackupQuerier, rec logicalbackup.SettingRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	if rec.Key != "configuration_ciphertext" {
		return logicalbackup.ActionSkipped, nil
	}
	var encoded string
	if err := json.Unmarshal(rec.ValueJSON, &encoded); err != nil {
		return "", fmt.Errorf("decode provider_configuration: %w", err)
	}
	ciphertext, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("decode provider_configuration base64: %w", err)
	}

	var existed bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM provider_configuration WHERE id = 1)`).Scan(&existed); err != nil {
		return "", fmt.Errorf("check provider_configuration existence: %w", err)
	}
	if existed && strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}
	if !existed {
		if _, err := q.Exec(ctx, `
			INSERT INTO provider_configuration (id, configuration_ciphertext)
			VALUES (1, $1)`, ciphertext); err != nil {
			return "", fmt.Errorf("insert provider_configuration: %w", err)
		}
		return logicalbackup.ActionImported, nil
	}
	if _, err := q.Exec(ctx, `
		UPDATE provider_configuration
		SET configuration_ciphertext = $1, revision = revision + 1, updated_at = clock_timestamp()
		WHERE id = 1`, ciphertext); err != nil {
		return "", fmt.Errorf("update provider_configuration: %w", err)
	}
	return logicalbackup.ActionUpdated, nil
}

func resolvePortableMediaRef(ctx context.Context, q logicalBackupQuerier, ref logicalbackup.PortableMediaRef) (string, bool, error) {
	relPath := strings.TrimSpace(ref.RelativePath)
	libName := strings.TrimSpace(ref.LibraryName)
	mediaType := strings.TrimSpace(ref.MediaType)

	if relPath != "" && libName != "" {
		var itemID string
		err := q.QueryRow(ctx, `
			SELECT i.id
			FROM items i
			JOIN libraries l ON l.id = i.library_id
			WHERE l.name = $1 AND i.relative_path = $2
			  AND ($3 = '' OR i.type = $3)
			ORDER BY i.id
			LIMIT 1`, libName, relPath, mediaType).Scan(&itemID)
		if err == nil {
			return itemID, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", false, fmt.Errorf("resolve item by library and path: %w", err)
		}
	} else if relPath != "" {
		var itemID string
		err := q.QueryRow(ctx, `
			SELECT i.id
			FROM items i
			WHERE i.relative_path = $1
			  AND ($2 = '' OR i.type = $2)
			ORDER BY i.id
			LIMIT 1`, relPath, mediaType).Scan(&itemID)
		if err == nil {
			return itemID, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", false, fmt.Errorf("resolve item by relative path: %w", err)
		}
	}

	if len(ref.ProviderIDs) > 0 {
		keys := make([]string, 0, len(ref.ProviderIDs))
		for k := range ref.ProviderIDs {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, provider := range keys {
			providerID := strings.TrimSpace(ref.ProviderIDs[provider])
			if provider == "" || providerID == "" {
				continue
			}
			var itemID string
			err := q.QueryRow(ctx, `
				SELECT ips.item_id
				FROM item_provider_sources ips
				JOIN items i ON i.id = ips.item_id
				WHERE lower(ips.provider) = lower($1) AND ips.provider_id = $2
				  AND ($3 = '' OR i.type = $3)
				ORDER BY ips.item_id
				LIMIT 1`, provider, providerID, mediaType).Scan(&itemID)
			if err == nil {
				return itemID, true, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return "", false, fmt.Errorf("resolve item by provider source: %w", err)
			}

			err = q.QueryRow(ctx, `
				SELECT i.id
				FROM items i
				LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
				WHERE COALESCE(ms.effective->'ProviderIds', i.local_metadata->'ProviderIds', '{}'::jsonb) ->> $1 = $2
				  AND ($3 = '' OR i.type = $3)
				ORDER BY i.id
				LIMIT 1`, provider, providerID, mediaType).Scan(&itemID)
			if err == nil {
				return itemID, true, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return "", false, fmt.Errorf("resolve item by metadata provider id: %w", err)
			}
		}
	}

	return "", false, nil
}

type metadataOverrideCustomPayload struct {
	Overrides    map[string]json.RawMessage `json:"overrides,omitempty"`
	LockedValues map[string]json.RawMessage `json:"locked_values,omitempty"`
}

func buildMetadataOverrideRecord(
	mediaType, libraryName, relativePath string,
	providerIDs map[string]string,
	overridesRaw, lockedRaw []byte,
) (logicalbackup.MetadataOverrideRecord, error) {
	overrides := parseJSONRawMap(overridesRaw)
	locked := parseJSONRawMap(lockedRaw)

	rec := logicalbackup.MetadataOverrideRecord{
		MediaType:    mediaType,
		LibraryName:  libraryName,
		RelativePath: relativePath,
		ProviderIDs:  providerIDs,
	}

	if len(locked) > 0 {
		rec.LockedFields = make([]string, 0, len(locked))
		for k := range locked {
			rec.LockedFields = append(rec.LockedFields, k)
		}
		sort.Strings(rec.LockedFields)
	}

	extraOverrides := make(map[string]json.RawMessage)
	for k, v := range overrides {
		switch k {
		case "Name":
			var s string
			if json.Unmarshal(v, &s) == nil {
				rec.Title = s
				continue
			}
		case "SortName":
			var s string
			if json.Unmarshal(v, &s) == nil {
				rec.SortName = s
				continue
			}
		case "OriginalTitle":
			var s string
			if json.Unmarshal(v, &s) == nil {
				rec.OriginalTitle = s
				continue
			}
		case "Overview":
			var s string
			if json.Unmarshal(v, &s) == nil {
				rec.Overview = s
				continue
			}
		case "ProductionYear":
			var y int
			if json.Unmarshal(v, &y) == nil {
				rec.ProductionYear = y
				continue
			}
		case "Genres":
			var list []string
			if json.Unmarshal(v, &list) == nil {
				rec.Genres = list
				continue
			}
		case "Tags":
			var list []string
			if json.Unmarshal(v, &list) == nil {
				rec.Tags = list
				continue
			}
		}
		extraOverrides[k] = v
	}

	if len(extraOverrides) > 0 || len(locked) > 0 {
		custom, err := json.Marshal(metadataOverrideCustomPayload{
			Overrides:    extraOverrides,
			LockedValues: locked,
		})
		if err != nil {
			return logicalbackup.MetadataOverrideRecord{}, fmt.Errorf("marshal metadata custom payload: %w", err)
		}
		rec.CustomJSON = custom
	}

	return rec, nil
}

func buildMetadataOverridePatch(rec logicalbackup.MetadataOverrideRecord) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
	overrides := make(map[string]json.RawMessage)
	locked := make(map[string]json.RawMessage)

	if len(rec.CustomJSON) > 0 {
		var custom metadataOverrideCustomPayload
		if err := json.Unmarshal(rec.CustomJSON, &custom); err == nil {
			for k, v := range custom.Overrides {
				overrides[k] = v
			}
			for k, v := range custom.LockedValues {
				locked[k] = v
			}
		}
	}

	setField := func(key string, val any) error {
		b, err := json.Marshal(val)
		if err != nil {
			return err
		}
		overrides[key] = b
		return nil
	}

	if rec.Title != "" {
		if err := setField("Name", rec.Title); err != nil {
			return nil, nil, err
		}
	}
	if rec.SortName != "" {
		if err := setField("SortName", rec.SortName); err != nil {
			return nil, nil, err
		}
	}
	if rec.OriginalTitle != "" {
		if err := setField("OriginalTitle", rec.OriginalTitle); err != nil {
			return nil, nil, err
		}
	}
	if rec.Overview != "" {
		if err := setField("Overview", rec.Overview); err != nil {
			return nil, nil, err
		}
	}
	if rec.ProductionYear != 0 {
		if err := setField("ProductionYear", rec.ProductionYear); err != nil {
			return nil, nil, err
		}
	}
	if len(rec.Genres) > 0 {
		if err := setField("Genres", rec.Genres); err != nil {
			return nil, nil, err
		}
	}
	if len(rec.Tags) > 0 {
		if err := setField("Tags", rec.Tags); err != nil {
			return nil, nil, err
		}
	}

	for _, field := range rec.LockedFields {
		if field == "" {
			continue
		}
		if _, exists := locked[field]; !exists {
			if ov, ok := overrides[field]; ok {
				locked[field] = ov
			} else {
				locked[field] = json.RawMessage("null")
			}
		}
	}

	return overrides, locked, nil
}

func isSecretSettingKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" {
		return false
	}
	for _, token := range []string{
		"secret",
		"token",
		"password",
		"passwd",
		"credential",
		"api_key",
		"apikey",
		"private_key",
		"signing_key",
		"ciphertext",
		"passphrase",
		"hmac",
		"jwt",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func extractPolicyIsHidden(policyRaw []byte) bool {
	if len(bytes.TrimSpace(policyRaw)) == 0 {
		return false
	}
	var parsed struct {
		IsHidden bool `json:"IsHidden"`
	}
	if err := json.Unmarshal(policyRaw, &parsed); err != nil {
		return false
	}
	return parsed.IsHidden
}

func ensurePolicyIsHidden(policyRaw json.RawMessage, isHidden bool) []byte {
	m := parseJSONRawMap(policyRaw)
	if isHidden {
		m["IsHidden"] = json.RawMessage("true")
	} else if _, exists := m["IsHidden"]; exists {
		m["IsHidden"] = json.RawMessage("false")
	}
	encoded, err := json.Marshal(m)
	if err != nil {
		return []byte("{}")
	}
	return encoded
}

func normalizeJSONObject(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return []byte("{}")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return []byte("{}")
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return []byte("{}")
	}
	return encoded
}

func parseJSONRawMap(raw []byte) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage)
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return out
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return out
	}
	for k, v := range parsed {
		out[k] = cloneJSONRaw(v)
	}
	return out
}

func mergeJSONRawMaps(existing, incoming map[string]json.RawMessage) map[string]json.RawMessage {
	merged := make(map[string]json.RawMessage, len(existing)+len(incoming))
	for k, v := range existing {
		merged[k] = cloneJSONRaw(v)
	}
	for k, v := range incoming {
		merged[k] = cloneJSONRaw(v)
	}
	return merged
}

func parseProviderIDMap(raw []byte) map[string]string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var parsed map[string]string
	if err := json.Unmarshal(trimmed, &parsed); err != nil || len(parsed) == 0 {
		return nil
	}
	out := make(map[string]string, len(parsed))
	for k, v := range parsed {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func mergeProviderIDMaps(primary, secondary map[string]string) map[string]string {
	if len(primary) == 0 && len(secondary) == 0 {
		return nil
	}
	out := make(map[string]string, len(primary)+len(secondary))
	for k, v := range secondary {
		if k != "" && v != "" {
			out[k] = v
		}
	}
	for k, v := range primary {
		if k != "" && v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneJSONRaw(raw []byte) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	out := make([]byte, len(trimmed))
	copy(out, trimmed)
	return out
}

func nullableUTCTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

func randomLogicalHexID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate logical backup entity id: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}
