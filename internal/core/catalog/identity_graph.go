package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
)

// Identity graph domain errors.
var (
	ErrInvalidMerge             = errors.New("catalog: invalid merge request")
	ErrCannotSplitSingleVersion = errors.New("catalog: cannot split item with fewer than two versions")
	ErrUnsupportedIdentityGraph = errors.New("catalog: identity graph repository unavailable")
)

// MergeResult summarizes a transactional lossless identity merge.
type MergeResult struct {
	TargetItemID     int64   `json:"target_item_id"`
	MergedSourceIDs  []int64 `json:"merged_source_ids"`
	MovedVersions    int     `json:"moved_versions"`
	MergedPlaystates int     `json:"merged_playstates"`
	LibraryID        int64   `json:"library_id"`
}

// SplitResult summarizes a transactional lossless version split into a new catalog item.
type SplitResult struct {
	SourceItemID     int64   `json:"source_item_id"`
	NewItemID        int64   `json:"new_item_id"`
	MovedVersionID   int64   `json:"moved_version_id"`
	CopiedPlaystates int     `json:"copied_playstates"`
	LibraryID        int64   `json:"library_id"`
	AffectedUserIDs  []int64 `json:"affected_user_ids,omitempty"`
}

// IdentityGraphRepository persists transactional item merges, version splits,
// and normalized external-ID lookups.
type IdentityGraphRepository interface {
	MergeItems(ctx context.Context, targetItemID int64, sourceItemIDs []int64) (MergeResult, []int64, error)
	SplitVersion(ctx context.Context, sourceItemID int64, versionID int64, newTitle string) (SplitResult, error)
	FindItemsByExternalID(ctx context.Context, libraryID int64, provider, extID string) ([]int64, error)
}

var _ IdentityGraphRepository = (*PGRepository)(nil)

// MergeItems transactionally merges sourceItemIDs into targetItemID, re-parenting
// media versions, losslessly combining user_item_state, re-pointing collection entries,
// unioning external IDs, and deleting obsolete source catalog_items.
func (r *PGRepository) MergeItems(ctx context.Context, targetItemID int64, sourceItemIDs []int64) (MergeResult, []int64, error) {
	if err := r.ensurePool(); err != nil {
		return MergeResult{}, nil, err
	}
	if targetItemID <= 0 || len(sourceItemIDs) == 0 {
		return MergeResult{}, nil, ErrInvalidMerge
	}

	seenSrc := make(map[int64]struct{}, len(sourceItemIDs))
	dedupSources := make([]int64, 0, len(sourceItemIDs))
	for _, id := range sourceItemIDs {
		if id <= 0 || id == targetItemID {
			return MergeResult{}, nil, ErrInvalidMerge
		}
		if _, dup := seenSrc[id]; dup {
			continue
		}
		seenSrc[id] = struct{}{}
		dedupSources = append(dedupSources, id)
	}
	if len(dedupSources) == 0 {
		return MergeResult{}, nil, ErrInvalidMerge
	}
	sort.Slice(dedupSources, func(i, j int) bool { return dedupSources[i] < dedupSources[j] })

	allIDs := make([]int64, 0, len(dedupSources)+1)
	allIDs = append(allIDs, targetItemID)
	allIDs = append(allIDs, dedupSources...)
	sort.Slice(allIDs, func(i, j int) bool { return allIDs[i] < allIDs[j] })

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: begin merge tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1. Lock all involved catalog_items in ascending id order to prevent deadlocks.
	type lockedItem struct {
		id        int64
		libraryID int64
		kind      string
		deletedAt *time.Time
	}
	rows, err := tx.Query(ctx, `
		SELECT id, library_id, kind, deleted_at
		FROM catalog_items
		WHERE id = ANY($1::bigint[])
		ORDER BY id ASC
		FOR UPDATE`, allIDs)
	if err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: lock merge items: %w", err)
	}
	found := make(map[int64]lockedItem, len(allIDs))
	for rows.Next() {
		var it lockedItem
		if err := rows.Scan(&it.id, &it.libraryID, &it.kind, &it.deletedAt); err != nil {
			rows.Close()
			return MergeResult{}, nil, err
		}
		found[it.id] = it
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return MergeResult{}, nil, err
	}
	if len(found) != len(allIDs) {
		return MergeResult{}, nil, ErrNotFound
	}
	target := found[targetItemID]
	for _, id := range dedupSources {
		src := found[id]
		if src.libraryID != target.libraryID || src.kind != target.kind {
			return MergeResult{}, nil, ErrInvalidMerge
		}
	}

	// 2. Re-parent media_versions from sources onto target, resolving (item_id, label) collisions.
	usedLabels := make(map[string]struct{})
	var targetHasDefault bool
	tvRows, err := tx.Query(ctx, `
		SELECT label, is_default
		FROM media_versions
		WHERE item_id = $1
		FOR UPDATE`, targetItemID)
	if err != nil {
		return MergeResult{}, nil, err
	}
	for tvRows.Next() {
		var lbl string
		var isDef bool
		if err := tvRows.Scan(&lbl, &isDef); err != nil {
			tvRows.Close()
			return MergeResult{}, nil, err
		}
		usedLabels[lbl] = struct{}{}
		if isDef {
			targetHasDefault = true
		}
	}
	tvRows.Close()
	if err := tvRows.Err(); err != nil {
		return MergeResult{}, nil, err
	}

	type srcVersion struct {
		id    int64
		label string
	}
	svRows, err := tx.Query(ctx, `
		SELECT id, label
		FROM media_versions
		WHERE item_id = ANY($1::bigint[])
		ORDER BY id ASC
		FOR UPDATE`, dedupSources)
	if err != nil {
		return MergeResult{}, nil, err
	}
	var toMove []srcVersion
	for svRows.Next() {
		var sv srcVersion
		if err := svRows.Scan(&sv.id, &sv.label); err != nil {
			svRows.Close()
			return MergeResult{}, nil, err
		}
		toMove = append(toMove, sv)
	}
	svRows.Close()
	if err := svRows.Err(); err != nil {
		return MergeResult{}, nil, err
	}

	for i, sv := range toMove {
		newLabel := sv.label
		if _, exists := usedLabels[newLabel]; exists {
			for n := 2; ; n++ {
				cand := fmt.Sprintf("%s (%d)", sv.label, n)
				if _, dup := usedLabels[cand]; !dup {
					newLabel = cand
					break
				}
			}
		}
		usedLabels[newLabel] = struct{}{}
		makeDefault := !targetHasDefault && i == 0
		if makeDefault {
			targetHasDefault = true
		}
		if _, err := tx.Exec(ctx, `
			UPDATE media_versions
			SET item_id = $1, label = $2, is_default = $3
			WHERE id = $4`,
			targetItemID, newLabel, makeDefault, sv.id,
		); err != nil {
			return MergeResult{}, nil, fmt.Errorf("catalog: re-parent version %d: %w", sv.id, err)
		}
	}

	// 3. Losslessly merge user_item_state across target + sources per user_id.
	uRows, err := tx.Query(ctx, `
		SELECT user_id, watched, position_ms, play_count, favorite, last_played_at,
		       position_updated_at, watched_updated_at, favorite_updated_at
		FROM user_item_state
		WHERE item_id = ANY($1::bigint[])
		ORDER BY user_id ASC, item_id ASC
		FOR UPDATE`, allIDs)
	if err != nil {
		return MergeResult{}, nil, err
	}
	byUser := make(map[int64][]rawUserState)
	var affectedUserIDs []int64
	for uRows.Next() {
		var st rawUserState
		if err := uRows.Scan(
			&st.userID, &st.watched, &st.positionMS, &st.playCount, &st.favorite, &st.lastPlayedAt,
			&st.positionUpdatedAt, &st.watchedUpdatedAt, &st.favoriteUpdatedAt,
		); err != nil {
			uRows.Close()
			return MergeResult{}, nil, err
		}
		if _, exists := byUser[st.userID]; !exists {
			affectedUserIDs = append(affectedUserIDs, st.userID)
		}
		byUser[st.userID] = append(byUser[st.userID], st)
	}
	uRows.Close()
	if err := uRows.Err(); err != nil {
		return MergeResult{}, nil, err
	}

	sort.Slice(affectedUserIDs, func(i, j int) bool { return affectedUserIDs[i] < affectedUserIDs[j] })
	for _, uid := range affectedUserIDs {
		merged := mergeUserPlaystates(byUser[uid])
		if _, err := tx.Exec(ctx, `
			INSERT INTO user_item_state (
				user_id, item_id, watched, position_ms, play_count, favorite,
				last_played_at, position_updated_at, watched_updated_at, favorite_updated_at, updated_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now())
			ON CONFLICT (user_id, item_id) DO UPDATE SET
				watched             = EXCLUDED.watched,
				position_ms         = EXCLUDED.position_ms,
				play_count          = EXCLUDED.play_count,
				favorite            = EXCLUDED.favorite,
				last_played_at      = EXCLUDED.last_played_at,
				position_updated_at = COALESCE(
					GREATEST(user_item_state.position_updated_at, EXCLUDED.position_updated_at),
					EXCLUDED.position_updated_at,
					user_item_state.position_updated_at
				),
				watched_updated_at  = COALESCE(
					GREATEST(user_item_state.watched_updated_at, EXCLUDED.watched_updated_at),
					EXCLUDED.watched_updated_at,
					user_item_state.watched_updated_at
				),
				favorite_updated_at = COALESCE(
					GREATEST(user_item_state.favorite_updated_at, EXCLUDED.favorite_updated_at),
					EXCLUDED.favorite_updated_at,
					user_item_state.favorite_updated_at
				),
				updated_at          = now()`,
			uid, targetItemID, merged.watched, merged.positionMS, merged.playCount, merged.favorite,
			merged.lastPlayedAt, merged.positionUpdatedAt, merged.watchedUpdatedAt, merged.favoriteUpdatedAt,
		); err != nil {
			return MergeResult{}, nil, fmt.Errorf("catalog: merge user_item_state user %d: %w", uid, err)
		}
	}

	// 4. Re-parent catalog_orderings before deleting sources so merging Series/Seasons
	// never orphans child Seasons/Episodes via ON DELETE SET NULL.
	upsertItemIDs := []int64{targetItemID}
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
		SELECT DISTINCT ON (scheme) $1, scheme, parent_id, series_id, group_num, item_num
		FROM catalog_orderings
		WHERE item_id = ANY($2::bigint[])
		  AND (parent_id IS NULL OR (parent_id <> $1 AND NOT (parent_id = ANY($2::bigint[]))))
		  AND (series_id IS NULL OR (series_id <> $1 AND NOT (series_id = ANY($2::bigint[]))))
		ORDER BY scheme ASC, item_id ASC
		ON CONFLICT (item_id, scheme) DO NOTHING`,
		targetItemID, dedupSources,
	); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: copy target orderings: %w", err)
	}
	pRows, err := tx.Query(ctx, `
		UPDATE catalog_orderings
		SET parent_id = $1
		WHERE parent_id = ANY($2::bigint[])
		  AND item_id <> $1
		  AND NOT (item_id = ANY($2::bigint[]))
		RETURNING item_id`,
		targetItemID, dedupSources,
	)
	if err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: reparent orderings parent_id: %w", err)
	}
	for pRows.Next() {
		var cid int64
		if err := pRows.Scan(&cid); err != nil {
			pRows.Close()
			return MergeResult{}, nil, fmt.Errorf("catalog: scan reparented parent_id item: %w", err)
		}
		upsertItemIDs = append(upsertItemIDs, cid)
	}
	pRows.Close()
	if err := pRows.Err(); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: iterate reparented parent_id items: %w", err)
	}
	sRows, err := tx.Query(ctx, `
		UPDATE catalog_orderings
		SET series_id = $1
		WHERE series_id = ANY($2::bigint[])
		  AND item_id <> $1
		  AND NOT (item_id = ANY($2::bigint[]))
		RETURNING item_id`,
		targetItemID, dedupSources,
	)
	if err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: reparent orderings series_id: %w", err)
	}
	for sRows.Next() {
		var cid int64
		if err := sRows.Scan(&cid); err != nil {
			sRows.Close()
			return MergeResult{}, nil, fmt.Errorf("catalog: scan reparented series_id item: %w", err)
		}
		upsertItemIDs = append(upsertItemIDs, cid)
	}
	sRows.Close()
	if err := sRows.Err(); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: iterate reparented series_id items: %w", err)
	}

	// 5. Re-point collection_entries from sources to target without duplicating target in a collection.
	if _, err := tx.Exec(ctx, `
		INSERT INTO collection_entries (collection_id, item_id, position, added_at)
		SELECT DISTINCT ON (ce.collection_id) ce.collection_id, $1, ce.position, ce.added_at
		FROM collection_entries ce
		WHERE ce.item_id = ANY($2::bigint[])
		  AND NOT EXISTS (
			  SELECT 1 FROM collection_entries ex
			  WHERE ex.collection_id = ce.collection_id
			    AND ex.item_id = $1
		  )
		ORDER BY ce.collection_id ASC, ce.position ASC
		ON CONFLICT (collection_id, item_id, position) DO NOTHING`,
		targetItemID, dedupSources,
	); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: repoint collection_entries: %w", err)
	}

	// 6. Union normalized external IDs onto target.
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
		SELECT DISTINCT ON (provider) $1, provider, ext_id
		FROM catalog_item_external_ids
		WHERE item_id = ANY($2::bigint[])
		ORDER BY provider ASC, item_id ASC
		ON CONFLICT (item_id, provider) DO NOTHING`,
		targetItemID, dedupSources,
	); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: union external_ids: %w", err)
	}

	// 7. Merge catalog_metadata from sources into target (preserving target's non-empty
	// fields & locked_fields, unioning genres/tags/studios, and syncing external_ids JSONB).
	if err := mergeCatalogMetadataTx(ctx, tx, targetItemID, allIDs); err != nil {
		return MergeResult{}, nil, err
	}

	// 8. Merge item_entities from sources onto target before deleting sources.
	if _, err := tx.Exec(ctx, `
		INSERT INTO item_entities (item_id, entity_id, role, character_name, sort_order)
		SELECT DISTINCT ON (ie.entity_id, ie.role)
			$1, ie.entity_id, ie.role, ie.character_name, ie.sort_order
		FROM item_entities ie
		WHERE ie.item_id = ANY($2::bigint[])
		  AND NOT EXISTS (
			  SELECT 1 FROM item_entities ex
			  WHERE ex.item_id = $1
			    AND ex.entity_id = ie.entity_id
			    AND ex.role = ie.role
		  )
		ORDER BY ie.entity_id ASC, ie.role ASC, ie.sort_order ASC, ie.item_id ASC
		ON CONFLICT (item_id, entity_id, role, sort_order) DO NOTHING`,
		targetItemID, dedupSources,
	); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: merge item_entities: %w", err)
	}

	// 8.5. Collect all parent/series containers affected by target and sources
	// BEFORE deleting sources so container_item_counts stays exact after merge.
	affectedContainers, err := collectAffectedContainersTx(ctx, tx, allIDs)
	if err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: collect merge affected containers: %w", err)
	}
	if ItemKind(target.kind).IsContainer() {
		affectedContainers = append(affectedContainers, targetItemID)
	}

	// 9. Delete merged source catalog_items (cascades obsolete metadata, orderings, and old playstates).
	if _, err := tx.Exec(ctx, `DELETE FROM catalog_items WHERE id = ANY($1::bigint[])`, dedupSources); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: delete merged source items: %w", err)
	}

	// 9.5. Refresh container_item_counts for all surviving affected containers.
	survivingContainers := make([]int64, 0, len(affectedContainers))
	for _, cid := range affectedContainers {
		if _, wasDeleted := seenSrc[cid]; !wasDeleted && cid > 0 {
			survivingContainers = append(survivingContainers, cid)
		}
	}
	if err := refreshContainerItemCountsTx(ctx, tx, survivingContainers); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: refresh container_item_counts on merge: %w", err)
	}

	// 10. Refresh Go-maintained sparse user_container_state rollups for all surviving
	// affected containers (both target and source seasons/series) across affected users.
	if err := refreshUserContainerStateByContainerIDsTx(ctx, tx, affectedUserIDs, survivingContainers); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: refresh user_container_state on merge: %w", err)
	}

	// 11. Apply deferred library_item_counts decrements, coalesced search_outbox
	// mutations (1 upsert row + 1 delete row), and transactional PGBus notification.
	countDeltas := make(map[pg.LibraryCountKey]int, 1)
	for _, id := range dedupSources {
		if src := found[id]; src.deletedAt == nil {
			countDeltas[pg.LibraryCountKey{LibraryID: src.libraryID, Kind: src.kind}]--
		}
	}
	if err := pg.ApplyLibraryItemCountDeltasTx(ctx, tx, countDeltas); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: apply library_item_counts on merge: %w", err)
	}
	if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxUpsert, target.libraryID, upsertItemIDs); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: record search outbox upsert on merge: %w", err)
	}
	if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxDelete, target.libraryID, dedupSources); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: record search outbox delete on merge: %w", err)
	}
	if txBus := r.getTxEventBus(); txBus != nil {
		involved := make([]int64, 0, len(dedupSources)+1)
		involved = append(involved, targetItemID)
		involved = append(involved, dedupSources...)
		if _, err := pg.PublishOrDeferCatalogDeltaTx(ctx, tx, txBus, map[string]any{
			"library_id":        target.libraryID,
			"item_ids":          involved,
			"affected_user_ids": affectedUserIDs,
		}); err != nil {
			return MergeResult{}, nil, fmt.Errorf("catalog: publish merge delta tx: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: commit merge tx: %w", err)
	}

	return MergeResult{
		TargetItemID:     targetItemID,
		MergedSourceIDs:  dedupSources,
		MovedVersions:    len(toMove),
		MergedPlaystates: len(affectedUserIDs),
		LibraryID:        target.libraryID,
	}, affectedUserIDs, nil
}

// SplitVersion detaches versionID from sourceItemID into a newly created catalog item
// in the same library and kind, copying catalog_orderings and user_item_state losslessly.
func (r *PGRepository) SplitVersion(ctx context.Context, sourceItemID int64, versionID int64, newTitle string) (SplitResult, error) {
	if err := r.ensurePool(); err != nil {
		return SplitResult{}, err
	}
	if sourceItemID <= 0 || versionID <= 0 {
		return SplitResult{}, ErrNotFound
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return SplitResult{}, fmt.Errorf("catalog: begin split tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		libraryID       int64
		kind            string
		sourceTitle     string
		originalTitle   string
		releaseYear     *int16
		premiereDate    *time.Time
		parentalRating  *int16
		communityRating *float32
	)
	err = tx.QueryRow(ctx, `
		SELECT library_id, kind, title, original_title, release_year, premiere_date, parental_rating, community_rating
		FROM catalog_items
		WHERE id = $1
		FOR UPDATE`, sourceItemID,
	).Scan(&libraryID, &kind, &sourceTitle, &originalTitle, &releaseYear, &premiereDate, &parentalRating, &communityRating)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SplitResult{}, ErrNotFound
		}
		return SplitResult{}, fmt.Errorf("catalog: lock split source %d: %w", sourceItemID, err)
	}

	type verRow struct {
		id        int64
		label     string
		isDefault bool
	}
	vRows, err := tx.Query(ctx, `
		SELECT id, label, is_default
		FROM media_versions
		WHERE item_id = $1
		ORDER BY is_default DESC, id ASC
		FOR UPDATE`, sourceItemID)
	if err != nil {
		return SplitResult{}, err
	}
	var versions []verRow
	var targetVer *verRow
	for vRows.Next() {
		var vr verRow
		if err := vRows.Scan(&vr.id, &vr.label, &vr.isDefault); err != nil {
			vRows.Close()
			return SplitResult{}, err
		}
		versions = append(versions, vr)
		if vr.id == versionID {
			vCopy := vr
			targetVer = &vCopy
		}
	}
	vRows.Close()
	if err := vRows.Err(); err != nil {
		return SplitResult{}, err
	}
	if targetVer == nil {
		return SplitResult{}, ErrNotFound
	}
	if len(versions) < 2 {
		return SplitResult{}, ErrCannotSplitSingleVersion
	}

	title := strings.TrimSpace(newTitle)
	if title == "" {
		title = fmt.Sprintf("%s (%s)", sourceTitle, targetVer.label)
	}
	sortTitle := makeIdentitySortTitle(title)
	canonicalKey := fmt.Sprintf("split:%d:%d", sourceItemID, versionID)

	var newItemID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO catalog_items (
			library_id, kind, canonical_key, title, sort_title,
			original_title, release_year, premiere_date, parental_rating, community_rating
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id`,
		libraryID, kind, canonicalKey, title, sortTitle,
		originalTitle, releaseYear, premiereDate, parentalRating, communityRating,
	).Scan(&newItemID); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: insert split item: %w", err)
	}

	// Copy catalog_orderings (if any) onto the new item.
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
		SELECT $1, scheme, parent_id, series_id, group_num, item_num
		FROM catalog_orderings
		WHERE item_id = $2
		ON CONFLICT (item_id, scheme) DO NOTHING`,
		newItemID, sourceItemID,
	); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: copy split orderings: %w", err)
	}

	// Copy catalog_metadata, item_entities, and catalog_item_external_ids so split items are never blank.
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_metadata (
			item_id, format_version, overview, tagline, studio_names, genres, tags,
			external_ids, ratings, artwork, extra, locked_fields, updated_at
		)
		SELECT
			$1, format_version, overview, tagline, studio_names, genres, tags,
			external_ids, ratings, artwork, extra, locked_fields, now()
		FROM catalog_metadata
		WHERE item_id = $2
		ON CONFLICT (item_id) DO NOTHING`,
		newItemID, sourceItemID,
	); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: copy split metadata: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO item_entities (item_id, entity_id, role, character_name, sort_order)
		SELECT $1, entity_id, role, character_name, sort_order
		FROM item_entities
		WHERE item_id = $2
		ON CONFLICT (item_id, entity_id, role, sort_order) DO NOTHING`,
		newItemID, sourceItemID,
	); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: copy split entities: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
		SELECT $1, provider, ext_id
		FROM catalog_item_external_ids
		WHERE item_id = $2
		ON CONFLICT (item_id, provider) DO NOTHING`,
		newItemID, sourceItemID,
	); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: copy split external_ids: %w", err)
	}

	// Move versionID onto newItemID as its default version.
	if _, err := tx.Exec(ctx, `
		UPDATE media_versions
		SET item_id = $1, is_default = TRUE
		WHERE id = $2`,
		newItemID, versionID,
	); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: move split version %d: %w", versionID, err)
	}

	// Ensure sourceItemID retains a default version.
	var hasRemainingDefault bool
	var fallbackDefaultID int64
	for _, vr := range versions {
		if vr.id == versionID {
			continue
		}
		if fallbackDefaultID == 0 || vr.id < fallbackDefaultID {
			fallbackDefaultID = vr.id
		}
		if vr.isDefault {
			hasRemainingDefault = true
		}
	}
	if !hasRemainingDefault && fallbackDefaultID > 0 {
		if _, err := tx.Exec(ctx, `UPDATE media_versions SET is_default = TRUE WHERE id = $1`, fallbackDefaultID); err != nil {
			return SplitResult{}, fmt.Errorf("catalog: restore source default version: %w", err)
		}
	}

	// Losslessly copy user_item_state onto the new item and collect exact affected user IDs.
	uRows, err := tx.Query(ctx, `
		INSERT INTO user_item_state (
			user_id, item_id, watched, position_ms, play_count, favorite,
			last_played_at, position_updated_at, watched_updated_at, favorite_updated_at, updated_at
		)
		SELECT user_id, $1, watched, position_ms, play_count, favorite,
		       last_played_at, position_updated_at, watched_updated_at, favorite_updated_at, now()
		FROM user_item_state
		WHERE item_id = $2
		ON CONFLICT (user_id, item_id) DO NOTHING
		RETURNING user_id`,
		newItemID, sourceItemID,
	)
	if err != nil {
		return SplitResult{}, fmt.Errorf("catalog: copy split playstates: %w", err)
	}
	var affectedUserIDs []int64
	for uRows.Next() {
		var uid int64
		if err := uRows.Scan(&uid); err != nil {
			uRows.Close()
			return SplitResult{}, fmt.Errorf("catalog: scan split affected user: %w", err)
		}
		affectedUserIDs = append(affectedUserIDs, uid)
	}
	uRows.Close()
	if err := uRows.Err(); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: iterate split affected users: %w", err)
	}
	sort.Slice(affectedUserIDs, func(i, j int) bool { return affectedUserIDs[i] < affectedUserIDs[j] })

	splitContainers, err := collectAffectedContainersTx(ctx, tx, []int64{sourceItemID, newItemID})
	if err != nil {
		return SplitResult{}, fmt.Errorf("catalog: collect split affected containers: %w", err)
	}
	if err := refreshContainerItemCountsTx(ctx, tx, splitContainers); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: refresh container_item_counts on split: %w", err)
	}

	if err := refreshUserContainerStateTx(ctx, tx, affectedUserIDs, []int64{sourceItemID, newItemID}); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: refresh user_container_state on split: %w", err)
	}

	if err := pg.ApplyLibraryItemCountDeltasTx(ctx, tx, map[pg.LibraryCountKey]int{
		{LibraryID: libraryID, Kind: kind}: 1,
	}); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: apply library_item_counts on split: %w", err)
	}
	if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxUpsert, libraryID, []int64{sourceItemID, newItemID}); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: record search outbox on split: %w", err)
	}
	if txBus := r.getTxEventBus(); txBus != nil {
		if _, err := pg.PublishOrDeferCatalogDeltaTx(ctx, tx, txBus, map[string]any{
			"library_id":        libraryID,
			"item_ids":          []int64{sourceItemID, newItemID},
			"affected_user_ids": affectedUserIDs,
		}); err != nil {
			return SplitResult{}, fmt.Errorf("catalog: publish split delta tx: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: commit split tx: %w", err)
	}

	return SplitResult{
		SourceItemID:     sourceItemID,
		NewItemID:        newItemID,
		MovedVersionID:   versionID,
		CopiedPlaystates: len(affectedUserIDs),
		LibraryID:        libraryID,
		AffectedUserIDs:  affectedUserIDs,
	}, nil
}

func collectAffectedContainersTx(ctx context.Context, tx pgx.Tx, itemIDs []int64) ([]int64, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT container_id
		FROM (
			SELECT parent_id AS container_id
			FROM catalog_orderings
			WHERE item_id = ANY($1::bigint[]) AND parent_id IS NOT NULL
			UNION
			SELECT series_id AS container_id
			FROM catalog_orderings
			WHERE item_id = ANY($1::bigint[]) AND series_id IS NOT NULL
		) c
		ORDER BY container_id ASC`, itemIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var cid int64
		if err := rows.Scan(&cid); err != nil {
			return nil, err
		}
		if cid > 0 {
			ids = append(ids, cid)
		}
	}
	return ids, rows.Err()
}

func refreshContainerItemCountsTx(ctx context.Context, tx pgx.Tx, rawContainerIDs []int64) error {
	if len(rawContainerIDs) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(rawContainerIDs))
	ids := make([]int64, 0, len(rawContainerIDs))
	for _, id := range rawContainerIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	if _, err := tx.Exec(ctx, `
		WITH ordered AS MATERIALIZED (
			SELECT cid
			FROM unnest($1::bigint[]) AS cid
			ORDER BY cid ASC
		)
		SELECT pg_advisory_xact_lock(
			hashtextextended('goby_container_counts:' || cid::text, 0)
		)
		FROM ordered`,
		ids,
	); err != nil {
		return err
	}

	_, err := tx.Exec(ctx, `
		WITH target_ids AS (
			SELECT DISTINCT cid FROM unnest($1::bigint[]) AS cid
		),
		edges AS (
			SELECT co.parent_id AS container_id, co.scheme, co.item_id
			FROM catalog_orderings co
			JOIN target_ids t ON t.cid = co.parent_id
			JOIN catalog_items ci ON ci.id = co.item_id
			WHERE ci.deleted_at IS NULL
			  AND ci.kind IN ('movie', 'episode', 'track', 'other')
			UNION
			SELECT co.series_id AS container_id, co.scheme, co.item_id
			FROM catalog_orderings co
			JOIN target_ids t ON t.cid = co.series_id
			JOIN catalog_items ci ON ci.id = co.item_id
			WHERE ci.deleted_at IS NULL
			  AND ci.kind IN ('movie', 'episode', 'track', 'other')
		),
		agg AS (
			SELECT
				e.container_id,
				e.scheme,
				COUNT(e.item_id)::integer AS total_count,
				COALESCE(MAX(COALESCE(ci.parental_rating, 0)), 0)::smallint AS max_parental_rating
			FROM edges e
			JOIN catalog_items ci ON ci.id = e.item_id
			GROUP BY e.container_id, e.scheme
			ORDER BY e.container_id ASC, e.scheme ASC
		),
		prune_empty AS (
			DELETE FROM container_item_counts cic
			WHERE cic.container_id = ANY($1::bigint[])
			  AND NOT EXISTS (
				  SELECT 1
				  FROM agg a
				  WHERE a.container_id = cic.container_id
				    AND a.scheme = cic.scheme
			  )
		)
		INSERT INTO container_item_counts (container_id, scheme, total_count, max_parental_rating, updated_at)
		SELECT container_id, scheme, total_count, max_parental_rating, now()
		FROM agg
		ON CONFLICT (container_id, scheme) DO UPDATE SET
			total_count         = EXCLUDED.total_count,
			max_parental_rating = EXCLUDED.max_parental_rating,
			updated_at          = now()`,
		ids,
	)
	return err
}

func refreshUserContainerStateTx(ctx context.Context, tx pgx.Tx, userIDs, itemIDs []int64) error {
	if len(userIDs) == 0 || len(itemIDs) == 0 {
		return nil
	}
	for _, uid := range userIDs {
		if err := playstate.RefreshUserContainerStateTx(ctx, tx, uid, itemIDs); err != nil {
			return err
		}
	}
	return nil
}

func refreshUserContainerStateByContainerIDsTx(ctx context.Context, tx pgx.Tx, userIDs, containerIDs []int64) error {
	if len(userIDs) == 0 || len(containerIDs) == 0 {
		return nil
	}
	for _, uid := range userIDs {
		if err := playstate.RefreshUserContainerStateByContainerIDsTx(ctx, tx, uid, containerIDs); err != nil {
			return err
		}
	}
	return nil
}

// FindItemsByExternalID queries catalog_item_external_ids for matching item IDs,
// optionally restricted to libraryID when libraryID > 0.
func (r *PGRepository) FindItemsByExternalID(ctx context.Context, libraryID int64, provider, extID string) ([]int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	p := strings.ToLower(strings.TrimSpace(provider))
	e := strings.TrimSpace(extID)
	if p == "" || e == "" {
		return nil, nil
	}

	var (
		rows pgx.Rows
		err  error
	)
	if libraryID > 0 {
		rows, err = r.pool.Query(ctx, `
			SELECT x.item_id
			FROM catalog_item_external_ids x
			JOIN catalog_items ci ON ci.id = x.item_id
			WHERE x.provider = $1 AND x.ext_id = $2 AND ci.library_id = $3 AND ci.deleted_at IS NULL
			ORDER BY x.item_id ASC`, p, e, libraryID)
	} else {
		rows, err = r.pool.Query(ctx, `
			SELECT x.item_id
			FROM catalog_item_external_ids x
			JOIN catalog_items ci ON ci.id = x.item_id
			WHERE x.provider = $1 AND x.ext_id = $2 AND ci.deleted_at IS NULL
			ORDER BY x.item_id ASC`, p, e)
	}
	if err != nil {
		return nil, fmt.Errorf("catalog: find external id %s=%s: %w", p, e, err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// MergeItems executes a transactional lossless merge, evicts affected item details
// and user playstate caches, refreshes the library CQRS shard, and publishes TopicCatalogDelta.
func (s *Service) MergeItems(ctx context.Context, targetItemID int64, sourceItemIDs []int64) (MergeResult, error) {
	igRepo, ok := s.repo.(IdentityGraphRepository)
	if !ok {
		return MergeResult{}, ErrUnsupportedIdentityGraph
	}
	res, affectedUsers, err := igRepo.MergeItems(ctx, targetItemID, sourceItemIDs)
	if err != nil {
		return MergeResult{}, err
	}

	s.InvalidateDetail(res.TargetItemID)
	involved := make([]int64, 0, len(res.MergedSourceIDs)+1)
	involved = append(involved, res.TargetItemID)
	for _, sid := range res.MergedSourceIDs {
		s.InvalidateDetail(sid)
		involved = append(involved, sid)
	}
	for _, uid := range affectedUsers {
		s.index.InvalidateUser(uid)
	}
	if res.LibraryID > 0 {
		_ = s.RefreshLibrary(ctx, res.LibraryID)
	}
	if s.eventBus != nil {
		if txRepo, ok := s.repo.(txCatalogDeltaRepo); !ok || !txRepo.PublishesCatalogDeltaInTx() {
			_ = s.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
				"library_id":        res.LibraryID,
				"item_ids":          involved,
				"affected_user_ids": affectedUsers,
			})
		}
	}
	return res, nil
}

// SplitVersion executes a transactional lossless version split, evicts affected
// caches, refreshes the library CQRS shard, and publishes TopicCatalogDelta.
func (s *Service) SplitVersion(ctx context.Context, sourceItemID int64, versionID int64, newTitle string) (SplitResult, error) {
	igRepo, ok := s.repo.(IdentityGraphRepository)
	if !ok {
		return SplitResult{}, ErrUnsupportedIdentityGraph
	}
	res, err := igRepo.SplitVersion(ctx, sourceItemID, versionID, newTitle)
	if err != nil {
		return SplitResult{}, err
	}

	s.InvalidateDetail(res.SourceItemID)
	s.InvalidateDetail(res.NewItemID)
	for _, uid := range res.AffectedUserIDs {
		if uid > 0 {
			s.index.InvalidateUser(uid)
		}
	}
	if res.LibraryID > 0 {
		_ = s.RefreshLibrary(ctx, res.LibraryID)
	}
	if s.eventBus != nil {
		if txRepo, ok := s.repo.(txCatalogDeltaRepo); !ok || !txRepo.PublishesCatalogDeltaInTx() {
			_ = s.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
				"library_id":        res.LibraryID,
				"item_ids":          []int64{res.SourceItemID, res.NewItemID},
				"affected_user_ids": res.AffectedUserIDs,
			})
		}
	}
	return res, nil
}

// FindItemsByExternalID looks up catalog item IDs matching (provider, extID).
func (s *Service) FindItemsByExternalID(ctx context.Context, libraryID int64, provider, extID string) ([]int64, error) {
	igRepo, ok := s.repo.(IdentityGraphRepository)
	if !ok {
		return nil, ErrUnsupportedIdentityGraph
	}
	return igRepo.FindItemsByExternalID(ctx, libraryID, provider, extID)
}

type rawUserState struct {
	userID            int64
	watched           bool
	positionMS        int64
	playCount         int32
	favorite          bool
	lastPlayedAt      *time.Time
	positionUpdatedAt *time.Time
	watchedUpdatedAt  *time.Time
	favoriteUpdatedAt *time.Time
}

func maxTimePtr(a, b *time.Time) *time.Time {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case b.After(*a):
		return b
	default:
		return a
	}
}

func coalesceTimePtr(primary, fallback *time.Time) *time.Time {
	if primary != nil {
		return primary
	}
	return fallback
}

func mergeUserPlaystates(states []rawUserState) rawUserState {
	if len(states) == 0 {
		return rawUserState{}
	}
	var watched, favorite bool
	var playCount int32
	var posUpdatedAt, watUpdatedAt, favUpdatedAt *time.Time
	latest := states[0]
	for i, st := range states {
		watched = watched || st.watched
		favorite = favorite || st.favorite
		playCount += st.playCount
		posUpdatedAt = maxTimePtr(posUpdatedAt, coalesceTimePtr(st.positionUpdatedAt, st.lastPlayedAt))
		watUpdatedAt = maxTimePtr(watUpdatedAt, st.watchedUpdatedAt)
		favUpdatedAt = maxTimePtr(favUpdatedAt, st.favoriteUpdatedAt)
		if i > 0 && isNewerPlaystate(st.lastPlayedAt, st.positionMS, latest.lastPlayedAt, latest.positionMS) {
			latest = st
		}
	}
	posMS := latest.positionMS
	if watched {
		posMS = 0
	}
	return rawUserState{
		userID:            states[0].userID,
		watched:           watched,
		positionMS:        posMS,
		playCount:         playCount,
		favorite:          favorite,
		lastPlayedAt:      latest.lastPlayedAt,
		positionUpdatedAt: posUpdatedAt,
		watchedUpdatedAt:  watUpdatedAt,
		favoriteUpdatedAt: favUpdatedAt,
	}
}

type rawCatalogMetadata struct {
	itemID        int64
	formatVersion int
	overview      string
	tagline       string
	studioNames   []string
	genres        []string
	tags          []string
	externalIDs   map[string]string
	ratings       map[string]any
	artwork       map[string]any
	extra         map[string]any
	lockedFields  []string
}

func mergeCatalogMetadataTx(ctx context.Context, tx pgx.Tx, targetItemID int64, allIDs []int64) error {
	rows, err := tx.Query(ctx, `
		SELECT
			item_id, format_version, overview, tagline, studio_names, genres, tags,
			external_ids, ratings, artwork, extra, locked_fields
		FROM catalog_metadata
		WHERE item_id = ANY($1::bigint[])
		ORDER BY item_id ASC
		FOR UPDATE`, allIDs)
	if err != nil {
		return fmt.Errorf("catalog: load merge metadata: %w", err)
	}
	var targetMeta *rawCatalogMetadata
	var sourceMetas []rawCatalogMetadata
	for rows.Next() {
		var (
			m                                       rawCatalogMetadata
			extRaw, ratingsRaw, artworkRaw, extJSON []byte
		)
		if err := rows.Scan(
			&m.itemID, &m.formatVersion, &m.overview, &m.tagline, &m.studioNames, &m.genres, &m.tags,
			&extRaw, &ratingsRaw, &artworkRaw, &extJSON, &m.lockedFields,
		); err != nil {
			rows.Close()
			return fmt.Errorf("catalog: scan merge metadata: %w", err)
		}
		if len(extRaw) > 0 {
			_ = json.Unmarshal(extRaw, &m.externalIDs)
		}
		if len(ratingsRaw) > 0 {
			_ = json.Unmarshal(ratingsRaw, &m.ratings)
		}
		if len(artworkRaw) > 0 {
			_ = json.Unmarshal(artworkRaw, &m.artwork)
		}
		if len(extJSON) > 0 {
			_ = json.Unmarshal(extJSON, &m.extra)
		}
		if m.itemID == targetItemID {
			cp := m
			targetMeta = &cp
		} else {
			sourceMetas = append(sourceMetas, m)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("catalog: iterate merge metadata: %w", err)
	}

	extRows, err := tx.Query(ctx, `
		SELECT provider, ext_id
		FROM catalog_item_external_ids
		WHERE item_id = $1
		ORDER BY provider ASC`, targetItemID)
	if err != nil {
		return fmt.Errorf("catalog: load unioned external_ids: %w", err)
	}
	unionedExt := make(map[string]string)
	for extRows.Next() {
		var p, v string
		if err := extRows.Scan(&p, &v); err != nil {
			extRows.Close()
			return err
		}
		if p != "" && v != "" {
			unionedExt[p] = v
		}
	}
	extRows.Close()
	if err := extRows.Err(); err != nil {
		return err
	}

	if targetMeta == nil && len(sourceMetas) == 0 && len(unionedExt) == 0 {
		return nil
	}

	merged := mergeCatalogMetadata(targetMeta, sourceMetas, unionedExt)

	// Backfill any JSONB external IDs from merged sources into catalog_item_external_ids.
	for provider, extID := range merged.externalIDs {
		p := strings.ToLower(strings.TrimSpace(provider))
		v := strings.TrimSpace(extID)
		if p == "" || v == "" {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
			VALUES ($1, $2, $3)
			ON CONFLICT (item_id, provider) DO NOTHING`,
			targetItemID, p, v,
		); err != nil {
			return fmt.Errorf("catalog: backfill external_id %s: %w", p, err)
		}
	}

	extBytes := marshalJSONObject(merged.externalIDs)
	ratingsBytes := marshalJSONObject(merged.ratings)
	artworkBytes := marshalJSONObject(merged.artwork)
	extraBytes := marshalJSONObject(merged.extra)

	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_metadata (
			item_id, format_version, overview, tagline, studio_names, genres, tags,
			external_ids, ratings, artwork, extra, locked_fields, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8::jsonb, $9::jsonb, $10::jsonb, $11::jsonb, $12, now()
		)
		ON CONFLICT (item_id) DO UPDATE SET
			format_version = EXCLUDED.format_version,
			overview       = EXCLUDED.overview,
			tagline        = EXCLUDED.tagline,
			studio_names   = EXCLUDED.studio_names,
			genres         = EXCLUDED.genres,
			tags           = EXCLUDED.tags,
			external_ids   = EXCLUDED.external_ids,
			ratings        = EXCLUDED.ratings,
			artwork        = EXCLUDED.artwork,
			extra          = EXCLUDED.extra,
			locked_fields  = EXCLUDED.locked_fields,
			updated_at     = now()`,
		targetItemID, merged.formatVersion, merged.overview, merged.tagline,
		nonNilStrings(merged.studioNames), pg.NormalizeLowerTags(merged.genres), pg.NormalizeLowerTags(merged.tags),
		string(extBytes), string(ratingsBytes), string(artworkBytes), string(extraBytes),
		nonNilStrings(merged.lockedFields),
	); err != nil {
		return fmt.Errorf("catalog: upsert merged metadata: %w", err)
	}
	return nil
}

func mergeCatalogMetadata(target *rawCatalogMetadata, sources []rawCatalogMetadata, unionedExt map[string]string) rawCatalogMetadata {
	out := rawCatalogMetadata{
		formatVersion: 1,
		externalIDs:   make(map[string]string),
		ratings:       make(map[string]any),
		artwork:       make(map[string]any),
		extra:         make(map[string]any),
	}
	locked := make(map[string]struct{})
	if target != nil {
		if target.formatVersion > 0 {
			out.formatVersion = target.formatVersion
		}
		out.overview = target.overview
		out.tagline = target.tagline
		out.studioNames = append([]string(nil), target.studioNames...)
		out.genres = append([]string(nil), target.genres...)
		out.tags = normalizeBlockedTagsLower(target.tags)
		out.lockedFields = append([]string(nil), target.lockedFields...)
		for _, f := range target.lockedFields {
			locked[strings.ToLower(strings.TrimSpace(f))] = struct{}{}
		}
		maps.Copy(out.externalIDs, target.externalIDs)
		maps.Copy(out.ratings, target.ratings)
		maps.Copy(out.artwork, target.artwork)
		maps.Copy(out.extra, target.extra)
	}
	isLocked := func(names ...string) bool {
		if _, all := locked["all"]; all {
			return true
		}
		if _, star := locked["*"]; star {
			return true
		}
		for _, n := range names {
			if _, ok := locked[n]; ok {
				return true
			}
		}
		return false
	}

	for _, src := range sources {
		if target == nil && src.formatVersion > out.formatVersion {
			out.formatVersion = src.formatVersion
		}
		if out.overview == "" && src.overview != "" && !isLocked("overview") {
			out.overview = src.overview
		}
		if out.tagline == "" && src.tagline != "" && !isLocked("tagline") {
			out.tagline = src.tagline
		}
		if !isLocked("genres") {
			out.genres = unionStringsCI(out.genres, src.genres, false)
		}
		if !isLocked("tags") {
			out.tags = unionStringsCI(out.tags, src.tags, true)
		}
		if !isLocked("studios", "studio_names") {
			out.studioNames = unionStringsCI(out.studioNames, src.studioNames, false)
		}
		if !isLocked("artwork") {
			for k, v := range src.artwork {
				if existing, ok := out.artwork[k]; !ok || existing == nil || existing == "" {
					if v != nil && v != "" {
						out.artwork[k] = v
					}
				}
			}
		}
		if !isLocked("ratings") {
			for k, v := range src.ratings {
				if _, ok := out.ratings[k]; !ok {
					out.ratings[k] = v
				}
			}
		}
		if !isLocked("extra") {
			for k, v := range src.extra {
				if _, ok := out.extra[k]; !ok {
					out.extra[k] = v
				}
			}
		}
		if !isLocked("external_ids") {
			for k, v := range src.externalIDs {
				if v == "" {
					continue
				}
				if existing := strings.TrimSpace(out.externalIDs[k]); existing == "" {
					out.externalIDs[k] = v
				}
			}
		}
	}

	// Ensure all unioned rows from catalog_item_external_ids are visible in external_ids JSONB.
	for k, v := range unionedExt {
		if k == "" || v == "" {
			continue
		}
		if existing := strings.TrimSpace(out.externalIDs[k]); existing == "" {
			out.externalIDs[k] = v
		}
	}
	return out
}

func unionStringsCI(base, add []string, forceLower bool) []string {
	seen := make(map[string]struct{}, len(base)+len(add))
	out := make([]string, 0, len(base)+len(add))
	appendList := func(list []string) {
		for _, raw := range list {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			key := strings.ToLower(s)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			if forceLower {
				out = append(out, key)
			} else {
				out = append(out, s)
			}
		}
	}
	appendList(base)
	appendList(add)
	return out
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func marshalJSONObject(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return []byte("{}")
	}
	return b
}

func isNewerPlaystate(candTime *time.Time, candPos int64, bestTime *time.Time, bestPos int64) bool {
	switch {
	case candTime != nil && bestTime == nil:
		return true
	case candTime == nil && bestTime != nil:
		return false
	case candTime != nil && bestTime != nil:
		if candTime.After(*bestTime) {
			return true
		}
		if candTime.Before(*bestTime) {
			return false
		}
	}
	return candPos > bestPos
}

func makeIdentitySortTitle(title string) string {
	trimmed := strings.TrimSpace(title)
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"the ", "an ", "a "} {
		if strings.HasPrefix(lower, prefix) && len(trimmed) > len(prefix) {
			return strings.TrimSpace(trimmed[len(prefix):])
		}
	}
	return trimmed
}
