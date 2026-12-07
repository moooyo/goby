package library

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
)

const (
	musicCatalogSnapshotMaxItems = 200000
	musicCatalogSnapshotMaxBytes = 64 << 20
	musicCatalogItemBaseBytes    = 160
)

type musicCatalogItem struct {
	id            string
	libraryID     string
	parentID      string
	itemType      string
	isFolder      bool
	albumID       string
	playable      bool
	lowerSortName string
}

func musicCatalogItemEstimatedBytes(item musicCatalogItem) int64 {
	return int64(musicCatalogItemBaseBytes + len(item.id) + len(item.libraryID) + len(item.parentID) + len(item.itemType) + len(item.lowerSortName))
}

// musicCatalogSnapshot holds the catalog_epoch-validated music item graph for
// unrestricted ordinary catalog reads. Every underlying table (items,
// library_roots, media_operations, item_extra_resources, item_theme_resources,
// extra_reserved_paths, theme_reserved_paths) advances
// runtime_invalidation_epochs_catalog_epoch_seq via PostgreSQL triggers on any
// mutation, including direct SQL writes. Entity associations (item_entities,
// catalog_entities) and collections are never cached here and are always read
// live inside the caller's read snapshot.
type musicCatalogSnapshot struct {
	catalogEpoch       int64
	hasAlbumSubfolders bool
	totalPlayableAudio int
	approxBytes        int64
	// musicItems maps authorized ordinary Audio/MusicAlbum/MusicVideo item IDs
	// to their structural and playability metadata.
	musicItems map[string]musicCatalogItem
	// albumAllTracks maps each authorized MusicAlbum ID to all direct ordinary
	// Audio/MusicVideo child IDs (for SimilarArtists AlbumArtist inheritance).
	albumAllTracks map[string][]string
	// albumPlayableAudio maps each authorized MusicAlbum ID to direct playable
	// Audio track IDs (for InstantMix album & AlbumArtist scoring).
	albumPlayableAudio map[string][]string
	// sortedPlayableIDs holds all playable Audio track IDs ordered by
	// (lowerSortName ASC, id ASC) for O(1) zero-score InstantMix fallback paging.
	sortedPlayableIDs []string
}

func (s *musicCatalogSnapshot) estimatedBytes() int64 {
	if s == nil {
		return 0
	}
	if s.approxBytes > 0 {
		return s.approxBytes
	}
	var total int64
	for _, item := range s.musicItems {
		total += musicCatalogItemEstimatedBytes(item)
	}
	return total
}

type musicCatalogCache struct {
	mu       sync.RWMutex
	closed   bool
	snapshot *musicCatalogSnapshot
}

func (c *musicCatalogCache) get(epoch int64) *musicCatalogSnapshot {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	closed := c.closed
	snap := c.snapshot
	c.mu.RUnlock()
	if !closed && snap != nil && snap.catalogEpoch == epoch {
		return snap
	}
	return nil
}

func (c *musicCatalogCache) put(snap *musicCatalogSnapshot) {
	if c == nil || snap == nil {
		return
	}
	if len(snap.musicItems) > musicCatalogSnapshotMaxItems || snap.estimatedBytes() > musicCatalogSnapshotMaxBytes {
		return
	}
	c.mu.Lock()
	if !c.closed && (c.snapshot == nil || snap.catalogEpoch >= c.snapshot.catalogEpoch) {
		c.snapshot = snap
	}
	c.mu.Unlock()
}

func (c *musicCatalogCache) invalidateBefore(epoch int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.snapshot != nil && c.snapshot.catalogEpoch < epoch {
		c.snapshot = nil
	}
	c.mu.Unlock()
}

func (c *musicCatalogCache) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	c.snapshot = nil
	c.mu.Unlock()
}

func (s *Store) loadMusicCatalogSnapshot(ctx context.Context, tx pgx.Tx, access libraryAccess, epochBefore int64) (*musicCatalogSnapshot, bool, error) {
	if snap := s.musicCatalog.get(epochBefore); snap != nil {
		return snap, true, nil
	}
	if !access.all || !access.hasUnrestrictedContentPolicy() {
		return nil, false, nil
	}
	musicAccess := access.withoutCollections()
	var hasActiveOps, hasAlbumSubfolders, quietSnapshot bool
	var rootPairs []string
	var musicCount int
	if err := tx.QueryRow(ctx, `SELECT
		EXISTS(SELECT 1 FROM media_operations WHERE publication_phase IN ('prepared','catalog_committed') LIMIT 1),
		EXISTS(
			SELECT 1 FROM (SELECT DISTINCT parent_id, library_id FROM items WHERE is_folder AND parent_id IS NOT NULL) sp
			JOIN items alb ON alb.id = sp.parent_id AND alb.library_id = sp.library_id
			WHERE alb.type = 'MusicAlbum' AND alb.is_folder
		),
		COALESCE((SELECT array_agg(id || chr(31) || library_id) FROM library_roots), ARRAY[]::text[]),
		(SELECT count(*) FROM items WHERE type IN ('Audio', 'MusicAlbum', 'MusicVideo')),
		(NOT EXISTS (SELECT 1 FROM pg_snapshot_xip(pg_current_snapshot())))`).Scan(
		&hasActiveOps, &hasAlbumSubfolders, &rootPairs, &musicCount, &quietSnapshot); err != nil {
		return nil, false, fmt.Errorf("probe music catalog snapshot: %w", err)
	}
	if hasAlbumSubfolders || musicCount > musicCatalogSnapshotMaxItems {
		s.musicCatalog.invalidateBefore(epochBefore)
		return nil, false, nil
	}
	playableExpr := fastMusicMixPlayableParamSQL("i", "$1::text[]", hasActiveOps)
	rows, err := tx.Query(ctx, `SELECT i.id, i.library_id, COALESCE(i.parent_id, ''), i.type, i.is_folder,
		lower(i.sort_name), (`+playableExpr+`)
		FROM items i
		WHERE i.type IN ('Audio', 'MusicAlbum', 'MusicVideo') AND `+musicAccess.ordinarySQL("i"), rootPairs)
	if err != nil {
		return nil, false, fmt.Errorf("load music catalog snapshot: %w", err)
	}
	snap := &musicCatalogSnapshot{
		catalogEpoch:       epochBefore,
		hasAlbumSubfolders: false,
		musicItems:         make(map[string]musicCatalogItem, musicCount),
		albumAllTracks:     make(map[string][]string, musicCount/8+1),
		albumPlayableAudio: make(map[string][]string, musicCount/8+1),
	}
	for rows.Next() {
		var item musicCatalogItem
		if err := rows.Scan(&item.id, &item.libraryID, &item.parentID, &item.itemType, &item.isFolder, &item.lowerSortName, &item.playable); err != nil {
			rows.Close()
			return nil, false, fmt.Errorf("scan music catalog snapshot: %w", err)
		}
		snap.approxBytes += musicCatalogItemEstimatedBytes(item)
		if len(snap.musicItems) >= musicCatalogSnapshotMaxItems || snap.approxBytes > musicCatalogSnapshotMaxBytes {
			rows.Close()
			s.musicCatalog.invalidateBefore(epochBefore)
			return nil, false, nil
		}
		snap.musicItems[item.id] = item
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, false, fmt.Errorf("finish music catalog snapshot: %w", err)
	}
	rows.Close()

	// Resolve flat MusicAlbum parents and build album -> child indexes.
	playableIDs := make([]string, 0, musicCount)
	for id, item := range snap.musicItems {
		if item.itemType == "MusicAlbum" && item.isFolder {
			item.albumID = id
			snap.musicItems[id] = item
			continue
		}
		if item.parentID != "" && item.parentID != id {
			if parent, ok := snap.musicItems[item.parentID]; ok && parent.itemType == "MusicAlbum" && parent.isFolder && parent.libraryID == item.libraryID {
				item.albumID = parent.id
				snap.musicItems[id] = item
				if item.itemType == "Audio" || item.itemType == "MusicVideo" {
					snap.albumAllTracks[parent.id] = append(snap.albumAllTracks[parent.id], id)
				}
				if item.playable {
					snap.albumPlayableAudio[parent.id] = append(snap.albumPlayableAudio[parent.id], id)
				}
			}
		}
		if item.playable {
			playableIDs = append(playableIDs, id)
		}
	}
	sort.Slice(playableIDs, func(i, j int) bool {
		a, b := snap.musicItems[playableIDs[i]], snap.musicItems[playableIDs[j]]
		if a.lowerSortName != b.lowerSortName {
			return a.lowerSortName < b.lowerSortName
		}
		return a.id < b.id
	})
	snap.totalPlayableAudio = len(playableIDs)
	snap.sortedPlayableIDs = playableIDs

	// Only cache when no write transaction was in flight during our snapshot and
	// the catalog epoch did not advance while loading.
	if quietSnapshot {
		var epochAfter int64
		if err := tx.QueryRow(ctx, `SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq`).Scan(&epochAfter); err == nil && epochAfter == epochBefore {
			s.musicCatalog.put(snap)
		}
	}
	return snap, true, nil
}

func instantMixCanUseSnapshot(query InstantMixQuery, access libraryAccess) bool {
	if !access.all || !access.hasUnrestrictedContentPolicy() {
		return false
	}
	if query.Limit <= 0 || query.ExplicitSort || len(query.ExcludeArtistIds) != 0 {
		return false
	}
	q := query.Query
	return q.ParentID == "" && q.SearchTerm == "" &&
		q.NameStartsWith == "" && q.NameStartsWithOrGreater == "" && q.NameLessThan == "" &&
		q.IsFavorite == nil && q.IsFavoriteOrLikes == nil &&
		q.IsPlayed == nil && !q.Resumable &&
		len(q.Ids) == 0 && len(q.IncludeItemTypes) == 0 && len(q.ExcludeItemTypes) == 0 &&
		len(q.MediaTypes) == 0 && len(q.ListItemIds) == 0 && !hasEntityFilters(q) &&
		len(q.Years) == 0 && q.MinCommunityRating == nil &&
		q.MinPremiereDate == nil && q.MaxPremiereDate == nil &&
		q.MinDateCreated == nil && q.MaxDateCreated == nil &&
		len(q.ExcludeItemIds) == 0 && len(q.ExtendedVideoTypes) == 0 &&
		q.HasOverview == nil && q.HasSubtitles == nil &&
		q.IsHD == nil && q.Is4K == nil && q.GobyAggregateVideoFilters == nil &&
		q.ArtistStartsWithOrGreater == "" && q.AlbumArtistStartsWithOrGreater == "" &&
		q.IsMissing == nil && q.IsPlaceHolder == nil && q.IsVirtualUnaired == nil && q.IsUnaired == nil
}

func (s *Store) queryInstantMixFromSnapshot(ctx context.Context, tx pgx.Tx, snap *musicCatalogSnapshot, seed resolvedMusicMixSeed, query InstantMixQuery, musicAccess libraryAccess, cacheStmt bool) (ItemResult, error) {
	result := ItemResult{Items: []Item{}}
	if snap.totalPlayableAudio == 0 {
		return result, nil
	}

	// Step 1: Resolve seedTracks and seedItems using live entity/collection rows
	// combined with the validated music catalog snapshot.
	seedTrackSet := make(map[string]struct{}, 16)
	seedItems := make([]string, 0, 16)
	switch seed.kind {
	case "Song":
		if item, ok := snap.musicItems[seed.itemID]; ok && item.playable {
			seedTrackSet[seed.itemID] = struct{}{}
			seedItems = append(seedItems, seed.itemID)
		}
	case "Album":
		for _, id := range snap.albumPlayableAudio[seed.itemID] {
			seedTrackSet[id] = struct{}{}
			seedItems = append(seedItems, id)
		}
		if len(seedTrackSet) > 0 {
			seedItems = append(seedItems, seed.itemID)
		}
	case "Playlist":
		rows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT DISTINCT item_id FROM media_collection_entries WHERE collection_id=$1`, seed.itemID)
		if err != nil {
			return ItemResult{}, fmt.Errorf("read instant mix playlist entries: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return ItemResult{}, err
			}
			if item, ok := snap.musicItems[id]; ok && item.playable {
				seedTrackSet[id] = struct{}{}
				seedItems = append(seedItems, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return ItemResult{}, err
		}
		rows.Close()
	case "Artist":
		rows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT item_id, credit_group FROM item_entities
			WHERE entity_id=$1::bigint AND ((credit_group=1 AND credit_type='Artist') OR (credit_group=2 AND credit_type='AlbumArtist'))`, seed.entityID)
		if err != nil {
			return ItemResult{}, fmt.Errorf("read instant mix artist seed: %w", err)
		}
		candidateAlbumTracks := make([]string, 0, 32)
		for rows.Next() {
			var id string
			var group int
			if err := rows.Scan(&id, &group); err != nil {
				rows.Close()
				return ItemResult{}, err
			}
			item, ok := snap.musicItems[id]
			if !ok {
				continue
			}
			if item.playable {
				seedTrackSet[id] = struct{}{}
			} else if group == 2 && item.itemType == "MusicAlbum" && item.isFolder {
				candidateAlbumTracks = append(candidateAlbumTracks, snap.albumPlayableAudio[id]...)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return ItemResult{}, err
		}
		rows.Close()
		if len(candidateAlbumTracks) > 0 {
			overridden := make(map[string]struct{})
			ownRows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT DISTINCT a.item_id FROM item_entities a
				JOIN catalog_entities e ON e.id=a.entity_id
				WHERE a.item_id=ANY($1::text[]) AND a.credit_group=2 AND a.credit_type='AlbumArtist' AND e.kind='MusicArtist'`, candidateAlbumTracks)
			if err != nil {
				return ItemResult{}, fmt.Errorf("check instant mix track album artists: %w", err)
			}
			for ownRows.Next() {
				var id string
				if err := ownRows.Scan(&id); err != nil {
					ownRows.Close()
					return ItemResult{}, err
				}
				overridden[id] = struct{}{}
			}
			if err := ownRows.Err(); err != nil {
				ownRows.Close()
				return ItemResult{}, err
			}
			ownRows.Close()
			for _, id := range candidateAlbumTracks {
				if _, skip := overridden[id]; !skip {
					seedTrackSet[id] = struct{}{}
				}
			}
		}
		for id := range seedTrackSet {
			seedItems = append(seedItems, id)
		}
	case "Genre":
		rows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT item_id FROM item_entities
			WHERE entity_id=$1::bigint AND credit_group=0 AND credit_type=''`, seed.entityID)
		if err != nil {
			return ItemResult{}, fmt.Errorf("read instant mix genre seed: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return ItemResult{}, err
			}
			if item, ok := snap.musicItems[id]; ok && item.playable {
				seedTrackSet[id] = struct{}{}
				seedItems = append(seedItems, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return ItemResult{}, err
		}
		rows.Close()
	}

	if len(seedTrackSet) == 0 {
		return result, nil
	}
	result.TotalRecordCount = snap.totalPlayableAudio
	if query.StartIndex >= result.TotalRecordCount {
		return result, nil
	}

	// Step 2: Gather seedAlbums and effective AlbumArtist owner IDs for seedItems.
	seedAlbumSet := make(map[string]struct{}, 8)
	seedLookupSet := make(map[string]struct{}, len(seedItems)*2)
	for _, id := range seedItems {
		seedLookupSet[id] = struct{}{}
		item := snap.musicItems[id]
		if _, isSeedTrack := seedTrackSet[id]; isSeedTrack && item.albumID != "" {
			seedAlbumSet[item.albumID] = struct{}{}
		}
		if item.albumID != "" {
			seedLookupSet[item.albumID] = struct{}{}
		}
	}
	seedLookupIDs := make([]string, 0, len(seedLookupSet))
	for id := range seedLookupSet {
		seedLookupIDs = append(seedLookupIDs, id)
	}

	// Fetch all credits on seedItems + their parent albums in ONE cached query.
	creditRows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT a.item_id, a.entity_id, a.credit_group, e.kind
		FROM item_entities a JOIN catalog_entities e ON e.id=a.entity_id
		WHERE a.item_id=ANY($1::text[]) AND (
			(a.credit_group=0 AND a.credit_type='' AND e.kind IN ('Genre','Tag','Studio'))
			OR (a.credit_group=1 AND a.credit_type='Artist' AND e.kind='MusicArtist')
			OR (a.credit_group=2 AND a.credit_type='AlbumArtist' AND e.kind='MusicArtist')
		)`, seedLookupIDs)
	if err != nil {
		return ItemResult{}, fmt.Errorf("read instant mix seed entities: %w", err)
	}
	seedItemSet := make(map[string]struct{}, len(seedItems))
	for _, id := range seedItems {
		seedItemSet[id] = struct{}{}
	}
	itemOwnAA := make(map[string][]int64)
	albumAA := make(map[string][]int64)
	seedEntities := make(map[int64]string, 16)
	for creditRows.Next() {
		var itemID, kind string
		var entityID int64
		var group int
		if err := creditRows.Scan(&itemID, &entityID, &group, &kind); err != nil {
			creditRows.Close()
			return ItemResult{}, err
		}
		if group == 2 {
			if item, ok := snap.musicItems[itemID]; ok && item.itemType == "MusicAlbum" && item.isFolder {
				albumAA[itemID] = append(albumAA[itemID], entityID)
			} else {
				itemOwnAA[itemID] = append(itemOwnAA[itemID], entityID)
			}
			continue
		}
		if _, isSeed := seedItemSet[itemID]; isSeed {
			seedEntities[entityID] = kind
		}
	}
	if err := creditRows.Err(); err != nil {
		creditRows.Close()
		return ItemResult{}, err
	}
	creditRows.Close()

	for _, id := range seedItems {
		item := snap.musicItems[id]
		if item.itemType == "MusicAlbum" && item.isFolder {
			for _, eid := range albumAA[id] {
				seedEntities[eid] = "MusicArtist"
			}
		} else if own := itemOwnAA[id]; len(own) > 0 {
			for _, eid := range own {
				seedEntities[eid] = "MusicArtist"
			}
		} else if item.albumID != "" {
			for _, eid := range albumAA[item.albumID] {
				seedEntities[eid] = "MusicArtist"
			}
		}
	}

	// Step 3: Score positive-score playable Audio tracks in ONE cached query
	// against item_entities_entity_item_idx for only the ~5-15 seed entities.
	scores := make(map[string]int, 256)
	for id := range seedTrackSet {
		scores[id] += 16
	}
	for albID := range seedAlbumSet {
		for _, id := range snap.albumPlayableAudio[albID] {
			scores[id] += 8
		}
	}
	if len(seedEntities) > 0 {
		entityIDs := make([]int64, 0, len(seedEntities))
		for eid := range seedEntities {
			entityIDs = append(entityIDs, eid)
		}
		matchRows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT a.item_id, a.entity_id, a.credit_group
			FROM item_entities a
			WHERE a.entity_id=ANY($1::bigint[]) AND (
				(a.credit_group=0 AND a.credit_type='')
				OR (a.credit_group=1 AND a.credit_type='Artist')
				OR (a.credit_group=2 AND a.credit_type='AlbumArtist')
			)`, entityIDs)
		if err != nil {
			return ItemResult{}, fmt.Errorf("read instant mix matching credits: %w", err)
		}
		type itemEntityKey struct {
			itemID   string
			entityID int64
		}
		awarded := make(map[itemEntityKey]struct{}, 2048)
		type albumArtistMatch struct {
			albumID  string
			entityID int64
		}
		albumMatches := make([]albumArtistMatch, 0, 16)
		candidateAlbumTracks := make([]string, 0, 64)
		for matchRows.Next() {
			var itemID string
			var entityID int64
			var group int
			if err := matchRows.Scan(&itemID, &entityID, &group); err != nil {
				matchRows.Close()
				return ItemResult{}, err
			}
			kind := seedEntities[entityID]
			if group == 0 && kind == "MusicArtist" {
				continue
			}
			if (group == 1 || group == 2) && kind != "MusicArtist" {
				continue
			}
			item, ok := snap.musicItems[itemID]
			if !ok {
				continue
			}
			if item.playable {
				key := itemEntityKey{itemID: itemID, entityID: entityID}
				if _, seen := awarded[key]; !seen {
					awarded[key] = struct{}{}
					switch kind {
					case "MusicArtist":
						scores[itemID] += 4
					case "Genre":
						scores[itemID] += 2
					default:
						scores[itemID] += 1
					}
				}
			} else if group == 2 && item.itemType == "MusicAlbum" && item.isFolder {
				albumMatches = append(albumMatches, albumArtistMatch{albumID: itemID, entityID: entityID})
				candidateAlbumTracks = append(candidateAlbumTracks, snap.albumPlayableAudio[itemID]...)
			}
		}
		if err := matchRows.Err(); err != nil {
			matchRows.Close()
			return ItemResult{}, err
		}
		matchRows.Close()

		if len(albumMatches) > 0 && len(candidateAlbumTracks) > 0 {
			overridden := make(map[string]struct{})
			ownRows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT DISTINCT a.item_id FROM item_entities a
				JOIN catalog_entities e ON e.id=a.entity_id
				WHERE a.item_id=ANY($1::text[]) AND a.credit_group=2 AND a.credit_type='AlbumArtist' AND e.kind='MusicArtist'`, candidateAlbumTracks)
			if err != nil {
				return ItemResult{}, fmt.Errorf("check instant mix album artist overrides: %w", err)
			}
			for ownRows.Next() {
				var id string
				if err := ownRows.Scan(&id); err != nil {
					ownRows.Close()
					return ItemResult{}, err
				}
				overridden[id] = struct{}{}
			}
			if err := ownRows.Err(); err != nil {
				ownRows.Close()
				return ItemResult{}, err
			}
			ownRows.Close()
			for _, m := range albumMatches {
				for _, tid := range snap.albumPlayableAudio[m.albumID] {
					if _, skip := overridden[tid]; skip {
						continue
					}
					key := itemEntityKey{itemID: tid, entityID: m.entityID}
					if _, seen := awarded[key]; !seen {
						awarded[key] = struct{}{}
						scores[tid] += 4
					}
				}
			}
		}
	}

	// Step 4: Order positive-score tracks deterministically and fill any tail
	// from snap.sortedPlayableIDs (exact zero-score fallback).
	type scoredTrack struct {
		id            string
		score         int
		lowerSortName string
	}
	ranked := make([]scoredTrack, 0, len(scores))
	for id, sc := range scores {
		item := snap.musicItems[id]
		ranked = append(ranked, scoredTrack{id: id, score: sc, lowerSortName: item.lowerSortName})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if ranked[i].lowerSortName != ranked[j].lowerSortName {
			return ranked[i].lowerSortName < ranked[j].lowerSortName
		}
		return ranked[i].id < ranked[j].id
	})

	pageIDs := make([]string, 0, query.Limit)
	if query.StartIndex < len(ranked) {
		end := query.StartIndex + query.Limit
		if end > len(ranked) {
			end = len(ranked)
		}
		for _, entry := range ranked[query.StartIndex:end] {
			pageIDs = append(pageIDs, entry.id)
		}
	}
	if len(pageIDs) < query.Limit {
		zeroSkip := 0
		if query.StartIndex > len(ranked) {
			zeroSkip = query.StartIndex - len(ranked)
		}
		for _, id := range snap.sortedPlayableIDs {
			if _, hasScore := scores[id]; hasScore {
				continue
			}
			if zeroSkip > 0 {
				zeroSkip--
				continue
			}
			pageIDs = append(pageIDs, id)
			if len(pageIDs) == query.Limit {
				break
			}
		}
	}
	if len(pageIDs) == 0 {
		return result, nil
	}

	// Step 5: Hydrate ONLY the final page (e.g. 50 rows) by PK via a cached query.
	columns := musicAccess.scopeSQL(withFastMusicAlbumColumn(itemQueryColumns(query.Query)))
	rows, err := txQueryCached(ctx, tx, cacheStmt && musicAccess.hasShareablePolicySQL(),
		`WITH page AS MATERIALIZED (SELECT id, ord FROM unnest($1::text[]) WITH ORDINALITY AS t(id, ord))
		SELECT `+columns+` FROM page JOIN items i ON i.id=page.id ORDER BY page.ord`, pageIDs)
	if err != nil {
		return ItemResult{}, fmt.Errorf("hydrate instant mix page: %w", err)
	}
	for rows.Next() {
		item, err := s.scanItem(rows)
		if err != nil {
			rows.Close()
			return ItemResult{}, fmt.Errorf("scan instant mix page: %w", err)
		}
		item.CanPlay = true
		result.Items = append(result.Items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return ItemResult{}, fmt.Errorf("finish instant mix page: %w", err)
	}
	rows.Close()
	return result, nil
}

func (s *Store) querySimilarArtistsFromSnapshot(ctx context.Context, tx pgx.Tx, snap *musicCatalogSnapshot, seedID int64, query SimilarQuery, cacheStmt bool) (EntityResult, bool, error) {
	// Step 1: Authorize seed artist and gather all its authorized music items
	// via live item_entities lookup + catalog_epoch-validated musicItems graph.
	rows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT a.item_id, a.credit_group
		FROM item_entities a JOIN catalog_entities e ON e.id=a.entity_id
		WHERE a.entity_id=$1::bigint AND e.kind='MusicArtist'
			AND ((a.credit_group=1 AND a.credit_type='Artist') OR (a.credit_group=2 AND a.credit_type='AlbumArtist'))`, seedID)
	if err != nil {
		return EntityResult{}, false, fmt.Errorf("authorize similar artist seed: %w", err)
	}
	seedItemSet := make(map[string]struct{}, 64)
	candidateAlbumTracks := make([]string, 0, 64)
	for rows.Next() {
		var itemID string
		var group int
		if err := rows.Scan(&itemID, &group); err != nil {
			rows.Close()
			return EntityResult{}, false, err
		}
		item, ok := snap.musicItems[itemID]
		if !ok {
			continue
		}
		seedItemSet[itemID] = struct{}{}
		if group == 2 && item.itemType == "MusicAlbum" && item.isFolder {
			candidateAlbumTracks = append(candidateAlbumTracks, snap.albumAllTracks[itemID]...)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return EntityResult{}, false, err
	}
	rows.Close()
	if len(seedItemSet) == 0 {
		return EntityResult{}, false, ErrNotFound
	}
	if len(candidateAlbumTracks) > 0 {
		overridden := make(map[string]struct{})
		ownRows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT DISTINCT a.item_id FROM item_entities a
			JOIN catalog_entities e ON e.id=a.entity_id
			WHERE a.item_id=ANY($1::text[]) AND a.credit_group=2 AND a.credit_type='AlbumArtist' AND e.kind='MusicArtist'`, candidateAlbumTracks)
		if err != nil {
			return EntityResult{}, false, err
		}
		for ownRows.Next() {
			var id string
			if err := ownRows.Scan(&id); err != nil {
				ownRows.Close()
				return EntityResult{}, false, err
			}
			overridden[id] = struct{}{}
		}
		if err := ownRows.Err(); err != nil {
			ownRows.Close()
			return EntityResult{}, false, err
		}
		ownRows.Close()
		for _, id := range candidateAlbumTracks {
			if _, skip := overridden[id]; !skip {
				seedItemSet[id] = struct{}{}
			}
		}
	}

	// Step 2: Gather seed artist's distinct Genre/Tag/Studio feature IDs.
	seedIDs := make([]string, 0, len(seedItemSet))
	for id := range seedItemSet {
		seedIDs = append(seedIDs, id)
	}
	featRows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT DISTINCT a.entity_id
		FROM item_entities a JOIN catalog_entities e ON e.id=a.entity_id
		WHERE a.item_id=ANY($1::text[]) AND a.credit_group=0 AND a.credit_type='' AND e.kind IN ('Genre','Tag','Studio')`, seedIDs)
	if err != nil {
		return EntityResult{}, false, fmt.Errorf("read similar artist seed features: %w", err)
	}
	seedFeatures := make([]int64, 0, 16)
	for featRows.Next() {
		var fid int64
		if err := featRows.Scan(&fid); err != nil {
			featRows.Close()
			return EntityResult{}, false, err
		}
		seedFeatures = append(seedFeatures, fid)
	}
	if err := featRows.Err(); err != nil {
		featRows.Close()
		return EntityResult{}, false, err
	}
	featRows.Close()
	if len(seedFeatures) == 0 || query.Limit == 0 {
		return EntityResult{Items: []Entity{}}, true, nil
	}

	// Step 3: Fetch ONLY (item_id, feature_id) for seedFeatures AND live
	// Artist/AlbumArtist credits without scanning items in PostgreSQL.
	// Using a single pgx.Batch saves a full network round-trip.
	var batch pgx.Batch
	batch.Queue(`SELECT a.item_id, a.entity_id FROM item_entities a
		WHERE a.entity_id=ANY($1::bigint[]) AND a.credit_group=0 AND a.credit_type=''`, seedFeatures)
	batch.Queue(`SELECT ie.item_id, ie.entity_id, ie.credit_group
		FROM item_entities ie JOIN catalog_entities ce ON ce.id=ie.entity_id
		WHERE ce.kind='MusicArtist' AND ((ie.credit_group=1 AND ie.credit_type='Artist') OR (ie.credit_group=2 AND ie.credit_type='AlbumArtist'))`)
	batch.Queue(`SELECT id, name, kind, lower(name) FROM catalog_entities WHERE kind='MusicArtist'`)
	br := tx.SendBatch(ctx, &batch)

	// Result 1: matching (item_id -> []feature_id) filtered by validated musicItems.
	r1, err := br.Query()
	if err != nil {
		_ = br.Close()
		return EntityResult{}, false, fmt.Errorf("read similar artist feature items: %w", err)
	}
	itemFeatures := make(map[string][]int64, 2048)
	for r1.Next() {
		var itemID string
		var fid int64
		if err := r1.Scan(&itemID, &fid); err != nil {
			r1.Close()
			_ = br.Close()
			return EntityResult{}, false, err
		}
		if _, ok := snap.musicItems[itemID]; ok {
			itemFeatures[itemID] = append(itemFeatures[itemID], fid)
		}
	}
	if err := r1.Err(); err != nil {
		r1.Close()
		_ = br.Close()
		return EntityResult{}, false, err
	}
	r1.Close()

	// Result 2: live Artist/AlbumArtist credits across music items.
	r2, err := br.Query()
	if err != nil {
		_ = br.Close()
		return EntityResult{}, false, fmt.Errorf("read similar artist credits: %w", err)
	}
	type artistFeatureKey struct {
		artistID  int64
		featureID int64
	}
	seenPairs := make(map[artistFeatureKey]struct{}, 512)
	scores := make(map[int64]int, 128)
	trackHasOwnAA := make(map[string]struct{}, 16)
	albumArtists := make(map[string][]int64, 1024)
	for r2.Next() {
		var itemID string
		var artistID int64
		var group int
		if err := r2.Scan(&itemID, &artistID, &group); err != nil {
			r2.Close()
			_ = br.Close()
			return EntityResult{}, false, err
		}
		item, ok := snap.musicItems[itemID]
		if !ok {
			continue
		}
		if group == 2 {
			if item.itemType == "MusicAlbum" && item.isFolder {
				if artistID != seedID {
					albumArtists[itemID] = append(albumArtists[itemID], artistID)
				}
			} else {
				trackHasOwnAA[itemID] = struct{}{}
			}
		}
		if artistID == seedID {
			continue
		}
		if fids := itemFeatures[itemID]; len(fids) > 0 {
			for _, fid := range fids {
				key := artistFeatureKey{artistID: artistID, featureID: fid}
				if _, seen := seenPairs[key]; !seen {
					seenPairs[key] = struct{}{}
					scores[artistID]++
				}
			}
		}
	}
	if err := r2.Err(); err != nil {
		r2.Close()
		_ = br.Close()
		return EntityResult{}, false, err
	}
	r2.Close()

	// Result 3: MusicArtist catalog_entities metadata (~200 rows).
	r3, err := br.Query()
	if err != nil {
		_ = br.Close()
		return EntityResult{}, false, fmt.Errorf("read music artist entities: %w", err)
	}
	type artistMetaEntry struct {
		entity    Entity
		lowerName string
	}
	artistMeta := make(map[int64]artistMetaEntry, 256)
	for r3.Next() {
		var entry artistMetaEntry
		if err := r3.Scan(&entry.entity.ID, &entry.entity.Name, &entry.entity.Type, &entry.lowerName); err != nil {
			r3.Close()
			_ = br.Close()
			return EntityResult{}, false, err
		}
		artistMeta[entry.entity.ID] = entry
	}
	if err := r3.Err(); err != nil {
		r3.Close()
		_ = br.Close()
		return EntityResult{}, false, err
	}
	r3.Close()
	if err := br.Close(); err != nil {
		return EntityResult{}, false, err
	}

	// Propagate inherited AlbumArtist credits from MusicAlbums to matched child
	// tracks that do not carry their own track-level AlbumArtist credit.
	for itemID, fids := range itemFeatures {
		item := snap.musicItems[itemID]
		if item.albumID == "" || (item.itemType == "MusicAlbum" && item.isFolder) {
			continue
		}
		if _, hasOwn := trackHasOwnAA[itemID]; hasOwn {
			continue
		}
		aids := albumArtists[item.albumID]
		if len(aids) == 0 {
			continue
		}
		for _, aid := range aids {
			for _, fid := range fids {
				key := artistFeatureKey{artistID: aid, featureID: fid}
				if _, seen := seenPairs[key]; !seen {
					seenPairs[key] = struct{}{}
					scores[aid]++
				}
			}
		}
	}

	excluded := make(map[int64]struct{}, len(query.ExcludeArtistIds))
	for _, eid := range query.ExcludeArtistIds {
		excluded[eid] = struct{}{}
	}
	type scoredArtist struct {
		entity    Entity
		lowerName string
		score     int
	}
	ranked := make([]scoredArtist, 0, len(scores))
	for aid, sc := range scores {
		if sc < 1 {
			continue
		}
		if _, skip := excluded[aid]; skip {
			continue
		}
		meta, ok := artistMeta[aid]
		if !ok {
			continue
		}
		ranked = append(ranked, scoredArtist{
			entity:    meta.entity,
			lowerName: meta.lowerName,
			score:     sc,
		})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if query.ExplicitSort {
			if ranked[i].lowerName != ranked[j].lowerName {
				if query.SortOrder == "DESC" {
					return ranked[i].lowerName > ranked[j].lowerName
				}
				return ranked[i].lowerName < ranked[j].lowerName
			}
			if query.SortOrder == "DESC" {
				return ranked[i].entity.ID > ranked[j].entity.ID
			}
			return ranked[i].entity.ID < ranked[j].entity.ID
		}
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if ranked[i].lowerName != ranked[j].lowerName {
			return ranked[i].lowerName < ranked[j].lowerName
		}
		return ranked[i].entity.ID < ranked[j].entity.ID
	})

	result := EntityResult{Items: []Entity{}}
	if query.StartIndex < len(ranked) {
		end := query.StartIndex + query.Limit
		if end > len(ranked) {
			end = len(ranked)
		}
		result.Items = make([]Entity, 0, end-query.StartIndex)
		for _, entry := range ranked[query.StartIndex:end] {
			result.Items = append(result.Items, entry.entity)
		}
	}
	result.TotalRecordCount = len(result.Items)
	return result, true, nil
}

// Keep unused imports referenced if probe version changes.
var _ = strconv.Itoa(media.CurrentProbeVersion)
