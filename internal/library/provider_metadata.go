package library

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/activity"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/metadata"
	"github.com/moooyo/goby/internal/providers"
)

type ProviderSource struct {
	Provider   string    `json:"Provider"`
	ProviderID string    `json:"ProviderId"`
	SourceURL  string    `json:"SourceUrl"`
	Language   string    `json:"Language"`
	FetchedAt  time.Time `json:"FetchedAt"`
	Fields     []string  `json:"Fields"`
}

func mergeOnlineSource(base, online []byte) ([]byte, error) {
	values, err := metadataSourceObject(base)
	if err != nil {
		return nil, err
	}
	source, err := metadataSourceObject(online)
	if err != nil {
		return nil, err
	}
	for key, value := range source {
		if key == "ProviderIDs" {
			baseIDs := decodeProviderIDMap(values["ProviderIDs"])
			onlineIDs := decodeProviderIDMap(value)
			if len(baseIDs) > 0 || len(onlineIDs) > 0 {
				merged := make(map[string]string, len(baseIDs)+len(onlineIDs))
				for k, v := range baseIDs {
					merged[k] = v
				}
				for k, v := range onlineIDs {
					merged[k] = v
				}
				encoded, err := json.Marshal(merged)
				if err != nil {
					return nil, err
				}
				values[key] = encoded
			}
			continue
		}
		values[key] = value
	}
	return json.Marshal(values)
}

func decodeProviderIDMap(raw json.RawMessage) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var ids map[string]string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil
	}
	return ids
}

// pruneSupersededOnlineProviderIDs strips any ProviderIDs entry from online
// that conflicts with an explicit local NFO/source ProviderIDs change between
// previousBase and currentBase, so newly imported local IDs are not clobbered
// by stale online metadata while preserving manual Identify when local IDs did
// not change.
func pruneSupersededOnlineProviderIDs(currentBase, previousBase, online []byte) ([]byte, bool, error) {
	onlineValues, err := metadataSourceObject(online)
	if err != nil {
		return nil, false, err
	}
	onlineIDs := decodeProviderIDMap(onlineValues["ProviderIDs"])
	if len(onlineIDs) == 0 {
		return online, false, nil
	}
	currentValues, err := metadataSourceObject(currentBase)
	if err != nil {
		return nil, false, err
	}
	currentIDs := decodeProviderIDMap(currentValues["ProviderIDs"])
	if len(currentIDs) == 0 {
		return online, false, nil
	}
	prevValues, err := metadataSourceObject(previousBase)
	if err != nil {
		return nil, false, err
	}
	prevIDs := decodeProviderIDMap(prevValues["ProviderIDs"])
	pruned := false
	for k, localVal := range currentIDs {
		if localVal == "" || localVal == prevIDs[k] {
			continue
		}
		if onlineVal, exists := onlineIDs[k]; exists && onlineVal != localVal {
			delete(onlineIDs, k)
			pruned = true
		}
	}
	if !pruned {
		return online, false, nil
	}
	if len(onlineIDs) == 0 {
		delete(onlineValues, "ProviderIDs")
	} else {
		encoded, err := json.Marshal(onlineIDs)
		if err != nil {
			return nil, false, err
		}
		onlineValues["ProviderIDs"] = encoded
	}
	updated, err := json.Marshal(onlineValues)
	if err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

func normalizeOnlineMetadata(result providers.Metadata) ([]byte, error) {
	if (result.Provider != "tmdb" && result.Provider != "musicbrainz") || !metadataIdentifier(result.ID) || len(result.SourceURL) > 2048 || len(result.Language) > 32 || len(result.Fields) > 32 {
		return nil, ErrInvalidInput
	}
	values := make(map[string]json.RawMessage, len(result.Fields))
	for key, value := range result.Fields {
		if key == "ParentIndexNumber" {
			continue
		}
		var canonical []byte
		var err error
		canonical, err = normalizeMetadataValue(key, value)
		if err != nil {
			return nil, fmt.Errorf("%w: unsupported provider metadata", ErrInvalidInput)
		}
		values[metadataInternalField(key)] = canonical
	}
	if len(values) == 0 {
		return nil, ErrInvalidInput
	}
	data, err := json.Marshal(values)
	if err != nil || len(data) > metadataEditMaxBytes {
		return nil, ErrInvalidInput
	}
	return data, nil
}

func (s *Store) ProviderSources(ctx context.Context, actor identity.Principal, itemID string) ([]ProviderSource, error) {
	tx, err := s.beginMetadataRead(ctx, actor)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	if _, err := readProviderMetadataTarget(ctx, tx, itemID, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT provider, provider_id, source_url, language, fetched_at,
		ARRAY(SELECT jsonb_object_keys(sources.fields)) FROM item_provider_sources sources
		WHERE item_id = $1 ORDER BY provider`, itemID)
	if err != nil {
		return nil, fmt.Errorf("read online provider sources: %w", err)
	}
	result := make([]ProviderSource, 0)
	for rows.Next() {
		var source ProviderSource
		if err := rows.Scan(&source.Provider, &source.ProviderID, &source.SourceURL, &source.Language, &source.FetchedAt, &source.Fields); err != nil {
			rows.Close()
			return nil, err
		}
		for index, key := range source.Fields {
			if key == "ProviderIDs" {
				source.Fields[index] = "ProviderIds"
			}
		}
		sort.Strings(source.Fields)
		result = append(result, source)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return result, nil
}

// ApplyOnlineMetadata updates automatic facts; administrator overrides and
// captured locks are composed last using the same rules as local scanning.
func (s *Store) ApplyOnlineMetadata(ctx context.Context, actor identity.Principal, itemID, revision string, result providers.Metadata) (ItemMetadataDetail, error) {
	if !validMetadataActor(actor) {
		return ItemMetadataDetail{}, ErrForbidden
	}
	return s.applyOnlineMetadata(ctx, &actor, itemID, revision, result)
}

func (s *Store) applyOnlineMetadata(ctx context.Context, actor *identity.Principal, itemID, revision string, result providers.Metadata) (ItemMetadataDetail, error) {
	return s.applyOnlineMetadataFenced(ctx, actor, itemID, revision, result, nil)
}

func (s *Store) applyOnlineMetadataFenced(ctx context.Context, actor *identity.Principal, itemID, revision string, result providers.Metadata, fence AnalysisFence) (ItemMetadataDetail, error) {
	if !metadataIdentifier(itemID) {
		return ItemMetadataDetail{}, ErrInvalidInput
	}
	online, err := normalizeOnlineMetadata(result)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	var detail ItemMetadataDetail
	err = s.WithOwnedTx(ctx, func(view OwnedTx) error {
		if fence != nil {
			if err := fence(view); err != nil {
				return err
			}
		}
		owned := view.(*ownedCallbackTx)
		tx := owned.catalog
		if actor != nil {
			if err := lockMetadataActor(owned.ctx, tx, *actor); err != nil {
				return err
			}
		}
		record, err := readMetadataRecord(owned.ctx, tx, itemID, true)
		if err != nil {
			return err
		}
		if result.Type != record.itemType || (actor != nil && revision == "") || (revision != "" && revision != strconv.FormatInt(record.revision, 10)) {
			return ErrRevisionConflict
		}
		detail, err = writeOnlineMetadata(owned.ctx, tx, record, actor, result, online)
		if err != nil {
			return err
		}
		if fence != nil {
			if err := fence(view); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	return detail, nil
}

// writeOnlineMetadata composes normalized provider facts against the locked
// record. The caller owns authorization, revision checks and the commit.
func writeOnlineMetadata(ctx context.Context, tx pgx.Tx, record metadataRecord, actor *identity.Principal, result providers.Metadata, online []byte) (ItemMetadataDetail, error) {
	itemID := record.itemID
	var base, local, music []byte
	if err := tx.QueryRow(ctx, `SELECT CASE WHEN ms.online_type=i.type THEN COALESCE(ms.online_base, ms.automatic) ELSE ms.automatic END, i.local_metadata, ms.music_source FROM item_metadata_state ms JOIN items i ON i.id = ms.item_id WHERE i.id=$1`, itemID).Scan(&base, &local, &music); err != nil {
		return ItemMetadataDetail{}, err
	}
	// Keep online_source restricted to provider-supplied fields; independent
	// identifiers from base are preserved by key-by-key ProviderIDs merging in
	// mergeOnlineSource instead of copying stale base IDs into online_source.
	onlineValues, err := metadataSourceObject(online)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	if record.itemType != "Episode" {
		delete(onlineValues, "IndexNumber")
	}
	online, err = json.Marshal(onlineValues)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	mergedLocal, err := mergeAcceptedMusicSource(local, music)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	record.localSource, err = mergeOnlineSource(mergedLocal, online)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	automatic, err := mergeOnlineSource(base, online)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	automatic, err = applyAutomaticSorting(ctx, tx, itemID, automatic, record.localSource, false, nil)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	overrides, err := metadataSourceObject(record.overrides)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	locks, err := metadataSourceObject(record.locked)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	overrides, locks = activeMetadataControls(record.itemType, overrides), activeMetadataControls(record.itemType, locks)
	effective, _, err := composeMetadataValues(automatic, overrides, locks)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	projection, err := buildMetadataProjection(record.localSource, overrides, locks, effective)
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	before, err := readAuxiliaryCatalogSnapshot(ctx, tx, []string{itemID})
	if err != nil {
		return ItemMetadataDetail{}, err
	}
	var beforeAlbum scanCatalogSnapshot
	if record.itemType == "MusicAlbum" && record.isFolder {
		beforeAlbum, err = readScanCatalogItem(ctx, tx, itemID)
		if err != nil {
			return ItemMetadataDetail{}, err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM item_provider_sources WHERE item_id=$1 AND provider<>$2`, itemID, result.Provider); err != nil {
		return ItemMetadataDetail{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO item_provider_sources(item_id,provider,provider_id,source_url,language,fields) VALUES($1,$2,$3,$4,$5,$6)
		ON CONFLICT(item_id,provider) DO UPDATE SET provider_id=excluded.provider_id,source_url=excluded.source_url,language=excluded.language,fields=excluded.fields,fetched_at=clock_timestamp()`, itemID, result.Provider, result.ID, result.SourceURL, result.Language, online); err != nil {
		return ItemMetadataDetail{}, err
	}
	if err := tx.QueryRow(ctx, `UPDATE item_metadata_state SET online_base=$2,online_source=$3,automatic=$4,effective=$5,online_type=$6,revision=revision+1,updated_at=clock_timestamp() WHERE item_id=$1 RETURNING revision`, itemID, base, online, automatic, projection, record.itemType).Scan(&record.revision); err != nil {
		return ItemMetadataDetail{}, err
	}
	if err := applyEffectiveMetadata(ctx, tx, itemID, effective, projection); err != nil {
		return ItemMetadataDetail{}, err
	}
	record.automatic, record.name = automatic, effective.Name
	change := CatalogChange{Kind: CatalogUpdated, ItemID: itemID, LibraryID: record.libraryID, ParentID: record.parentID, IsFolder: record.isFolder}
	if item, exists := before.items[itemID]; exists && !item.ordinary {
		change.ParentID = ""
	}
	if err := recordCatalogChanges(tx, change); err != nil {
		return ItemMetadataDetail{}, err
	}
	if err := before.record(ctx, tx, nil); err != nil {
		return ItemMetadataDetail{}, err
	}
	if beforeAlbum.present {
		afterAlbum, err := readScanCatalogItem(ctx, tx, itemID)
		if err != nil {
			return ItemMetadataDetail{}, err
		}
		if err := recordMusicAlbumReferenceChanges(ctx, tx, record.libraryID, itemID, beforeAlbum, afterAlbum); err != nil {
			return ItemMetadataDetail{}, err
		}
	}
	if actor != nil {
		administrator := &catalogAdministrator{actor: *actor, audience: identity.AdministratorNative}
		event := administrator.event(activity.ActionMetadataUpdated, activity.Resource{Kind: activity.ResourceItem, ID: itemID})
		event.Revision = record.revision
		for key := range onlineValues {
			if key == "ProviderIDs" {
				key = "ProviderIds"
			}
			if field, ok := metadataActivityField(key); ok {
				event.ChangedFields = append(event.ChangedFields, field)
			}
		}
		sort.Slice(event.ChangedFields, func(i, j int) bool { return event.ChangedFields[i] < event.ChangedFields[j] })
		if err := activity.RecordOwned(catalogActivityTx{tx: tx}, event); err != nil {
			return ItemMetadataDetail{}, err
		}
		if err := administrator.check(ctx, tx, false); err != nil {
			return ItemMetadataDetail{}, err
		}
	}
	return metadataDetail(record)
}

func providerQuery(detail ItemMetadataDetail) providers.Query {
	query := providers.Query{Type: detail.Type, Name: detail.Effective.Name, ProviderIDs: detail.Effective.ProviderIDs}
	if detail.Effective.ProductionYear != nil {
		query.Year = *detail.Effective.ProductionYear
	}
	if detail.Effective.IndexNumber != nil {
		if detail.Type == "Season" {
			query.Season = *detail.Effective.IndexNumber
		} else {
			query.Episode = *detail.Effective.IndexNumber
		}
	}
	if detail.Effective.ParentIndexNumber != nil {
		query.Season = *detail.Effective.ParentIndexNumber
	}
	return query
}

// OnlineQuery exposes only the facts required for a remote search.
func OnlineQuery(detail ItemMetadataDetail) providers.Query { return providerQuery(detail) }

func resolveProviderQuery(ctx context.Context, tx pgx.Tx, detail ItemMetadataDetail) (providers.Query, error) {
	query := providerQuery(detail)
	if detail.Type != "Season" && detail.Type != "Episode" {
		return query, nil
	}
	var name string
	var effective []byte
	err := tx.QueryRow(ctx, `SELECT series.name,ms.effective FROM items i
		JOIN items parent ON parent.id=i.parent_id AND parent.library_id=i.library_id
		JOIN items series ON series.id=CASE WHEN i.type='Season' THEN parent.id ELSE parent.parent_id END AND series.library_id=i.library_id AND series.type='Series'
		JOIN item_metadata_state ms ON ms.item_id=series.id WHERE i.id=$1`, detail.ItemID).Scan(&name, &effective)
	if err == pgx.ErrNoRows {
		return query, nil
	}
	if err != nil {
		return providers.Query{}, err
	}
	query.Name = name
	var values MetadataValues
	if effective != nil {
		decoded, err := decodeMetadataValues(effective)
		if err != nil {
			return providers.Query{}, err
		}
		values = decoded
	}
	query.Year = 0
	if values.ProductionYear != nil {
		query.Year = *values.ProductionYear
	}
	if providerIDFor(detail.Effective, "tmdb") == "" {
		if seriesID := providerIDFor(values, "tmdb"); seriesID != "" {
			ids := make(map[string]string, len(query.ProviderIDs)+1)
			for key, value := range query.ProviderIDs {
				ids[key] = value
			}
			ids["Tmdb"] = seriesID + ":" + strconv.Itoa(query.Season)
			if detail.Type == "Episode" {
				ids["Tmdb"] += ":" + strconv.Itoa(query.Episode)
			}
			query.ProviderIDs = ids
		}
	}
	return query, nil
}

func (s *Store) OnlineMetadataQuery(ctx context.Context, actor identity.Principal, itemID string) (providers.Query, error) {
	tx, err := s.beginMetadataRead(ctx, actor)
	if err != nil {
		return providers.Query{}, err
	}
	defer rollback(tx)
	record, err := readMetadataRecord(ctx, tx, itemID, false)
	if err != nil {
		return providers.Query{}, err
	}
	detail, err := metadataDetail(record)
	if err != nil {
		return providers.Query{}, err
	}
	query, err := resolveProviderQuery(ctx, tx, detail)
	if err != nil {
		return providers.Query{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return providers.Query{}, err
	}
	return query, nil
}

func onlineProviderForType(itemType string) string {
	switch itemType {
	case "Movie", "Video", "Series", "Season", "Episode":
		return "tmdb"
	case "MusicAlbum", "MusicArtist", "Audio":
		return "musicbrainz"
	}
	return ""
}

func providerIDFor(values MetadataValues, provider string) string {
	for key, value := range values.ProviderIDs {
		if metadata.ProviderKeyEqual(key, provider) {
			return value
		}
	}
	return ""
}
