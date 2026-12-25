package catalog

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/core/playstate"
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
	if target.deletedAt != nil {
		return MergeResult{}, nil, ErrNotFound
	}
	for _, id := range dedupSources {
		src := found[id]
		if src.deletedAt != nil {
			return MergeResult{}, nil, ErrNotFound
		}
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
	mergedPlaystateCount := len(affectedUserIDs)
	if err := upsertMergedUserPlaystatesTx(ctx, tx, targetItemID, affectedUserIDs, byUser); err != nil {
		return MergeResult{}, nil, err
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

	// 6. Union normalized external IDs onto target in one set-based statement
	// (respecting target locked_fields if external_ids/all/* is locked).
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
		SELECT DISTINCT ON (x.provider) $1, x.provider, x.ext_id
		FROM catalog_item_external_ids x
		WHERE x.item_id = ANY($2::bigint[])
		  AND NOT EXISTS (
			  SELECT 1
			  FROM catalog_items t
			  WHERE t.id = $1
			    AND t.locked_fields && ARRAY['external_ids', 'all', '*']::text[]
		  )
		ORDER BY x.provider ASC, x.item_id ASC
		ON CONFLICT (item_id, provider) DO NOTHING`,
		targetItemID, dedupSources,
	); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: union external_ids: %w", err)
	}

	// 7. Merge catalog metadata columns from sources into target (preserving target's
	// non-empty fields & locked_fields and unioning genres/tags/studios/artwork/ratings).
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
	// BEFORE deleting sources so user_container_state rollups stay exact after merge.
	affectedContainers, err := collectAffectedContainersTx(ctx, tx, allIDs)
	if err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: collect merge affected containers: %w", err)
	}
	if ItemKind(target.kind).IsContainer() {
		affectedContainers = append(affectedContainers, targetItemID)
		descendantUsers, err := collectContainerAffectedUsersTx(ctx, tx, allIDs, affectedContainers)
		if err != nil {
			return MergeResult{}, nil, fmt.Errorf("catalog: collect container merge affected users: %w", err)
		}
		affectedUserIDs = mergeSortedUniqueIDs(affectedUserIDs, descendantUsers)
	}

	// 9. Delete merged source catalog_items (cascades obsolete orderings and old playstates).
	if _, err := tx.Exec(ctx, `DELETE FROM catalog_items WHERE id = ANY($1::bigint[])`, dedupSources); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: delete merged source items: %w", err)
	}
	if err := pg.RefreshItemVideoSummariesTx(ctx, tx, []int64{targetItemID}); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: refresh target video summary on merge: %w", err)
	}

	// 10. Refresh Go-maintained sparse user_container_state rollups for all surviving
	// affected containers (both target and source seasons/series) across affected users.
	survivingContainers := make([]int64, 0, len(affectedContainers))
	for _, cid := range affectedContainers {
		if _, wasDeleted := seenSrc[cid]; !wasDeleted && cid > 0 {
			survivingContainers = append(survivingContainers, cid)
		}
	}
	if err := pg.RefreshContainerCountsTx(ctx, tx, survivingContainers); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: refresh catalog_container_counts on merge: %w", err)
	}
	if err := refreshUserContainerStateByContainerIDsTx(ctx, tx, affectedUserIDs, survivingContainers); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: refresh user_container_state on merge: %w", err)
	}

	// 11. Stamp search_updated_at.
	if err := pg.TouchSearchUpdatedAtTx(ctx, tx, upsertItemIDs); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: touch search_updated_at on merge: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return MergeResult{}, nil, fmt.Errorf("catalog: commit merge tx: %w", err)
	}

	return MergeResult{
		TargetItemID:     targetItemID,
		MergedSourceIDs:  dedupSources,
		MovedVersions:    len(toMove),
		MergedPlaystates: mergedPlaystateCount,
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
		  AND deleted_at IS NULL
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
			original_title, release_year, premiere_date, parental_rating, community_rating,
			overview, tagline, studio_names, genres, tags,
			ratings, artwork, extra, locked_fields, metadata_updated_at
		)
		SELECT
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			src.overview, src.tagline, src.studio_names, src.genres, src.tags,
			src.ratings, src.artwork, src.extra, src.locked_fields, now()
		FROM catalog_items src
		WHERE src.id = $11
		RETURNING id`,
		libraryID, kind, canonicalKey, title, strings.TrimSpace(sortTitle),
		originalTitle, releaseYear, premiereDate, parentalRating, communityRating,
		sourceItemID,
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

	// Copy item_entities and catalog_item_external_ids so split items are never blank.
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
	if err := pg.RefreshItemVideoSummariesTx(ctx, tx, []int64{sourceItemID, newItemID}); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: refresh video summaries on split: %w", err)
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

	if err := pg.RefreshContainerCountsForItemsTx(ctx, tx, []int64{sourceItemID, newItemID}); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: refresh catalog_container_counts on split: %w", err)
	}
	if err := refreshUserContainerStateTx(ctx, tx, affectedUserIDs, []int64{sourceItemID, newItemID}); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: refresh user_container_state on split: %w", err)
	}
	if err := pg.TouchSearchUpdatedAtTx(ctx, tx, []int64{sourceItemID, newItemID}); err != nil {
		return SplitResult{}, fmt.Errorf("catalog: touch search_updated_at on split: %w", err)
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

const mergeUserItemStateBatchSize = 1000

const mergeUserItemStateBatchSQL = `
	INSERT INTO user_item_state (
		user_id, item_id, watched, position_ms, play_count, favorite,
		last_played_at, position_updated_at, watched_updated_at, favorite_updated_at, updated_at
	)
	SELECT
		u.user_id, $1::bigint, u.watched, u.position_ms, u.play_count, u.favorite,
		u.last_played_at, u.position_updated_at, u.watched_updated_at, u.favorite_updated_at, now()
	FROM unnest(
		$2::bigint[], $3::boolean[], $4::bigint[], $5::integer[], $6::boolean[],
		$7::timestamptz[], $8::timestamptz[], $9::timestamptz[], $10::timestamptz[]
	) AS u(
		user_id, watched, position_ms, play_count, favorite,
		last_played_at, position_updated_at, watched_updated_at, favorite_updated_at
	)
	ORDER BY u.user_id ASC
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
		updated_at          = now()`

func upsertMergedUserPlaystatesTx(
	ctx context.Context,
	tx pgx.Tx,
	targetItemID int64,
	sortedUserIDs []int64,
	byUser map[int64][]rawUserState,
) error {
	for start := 0; start < len(sortedUserIDs); start += mergeUserItemStateBatchSize {
		chunk := sortedUserIDs[start:min(start+mergeUserItemStateBatchSize, len(sortedUserIDs))]
		n := len(chunk)
		userIDs := make([]int64, n)
		watched := make([]bool, n)
		posMS := make([]int64, n)
		playCounts := make([]int32, n)
		favorites := make([]bool, n)
		lastPlayed := make([]*time.Time, n)
		posUpdated := make([]*time.Time, n)
		watchedUpdated := make([]*time.Time, n)
		favUpdated := make([]*time.Time, n)
		for i, uid := range chunk {
			merged := mergeUserPlaystates(byUser[uid])
			userIDs[i] = uid
			watched[i] = merged.watched
			posMS[i] = merged.positionMS
			playCounts[i] = int32(merged.playCount)
			favorites[i] = merged.favorite
			lastPlayed[i] = merged.lastPlayedAt
			posUpdated[i] = merged.positionUpdatedAt
			watchedUpdated[i] = merged.watchedUpdatedAt
			favUpdated[i] = merged.favoriteUpdatedAt
		}
		if _, err := tx.Exec(ctx, mergeUserItemStateBatchSQL,
			targetItemID, userIDs, watched, posMS, playCounts, favorites,
			lastPlayed, posUpdated, watchedUpdated, favUpdated,
		); err != nil {
			return fmt.Errorf("catalog: merge user_item_state batch (size=%d): %w", n, err)
		}
	}
	return nil
}

const collectContainerAffectedUsersSQL = `
	SELECT DISTINCT user_id
	FROM (
		SELECT ucs.user_id
		FROM user_container_state ucs
		WHERE ucs.container_id = ANY($1::bigint[])
		UNION
		SELECT uis.user_id
		FROM catalog_orderings co
		JOIN user_item_state uis ON uis.item_id = co.item_id
		WHERE co.parent_id = ANY($2::bigint[]) OR co.series_id = ANY($2::bigint[])
	) u
	ORDER BY user_id ASC`

func collectContainerAffectedUsersTx(ctx context.Context, tx pgx.Tx, mergedContainerIDs, affectedContainers []int64) ([]int64, error) {
	allContainers := mergeSortedUniqueIDs(mergedContainerIDs, affectedContainers)
	if len(allContainers) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, collectContainerAffectedUsersSQL, allContainers, allContainers)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		if uid > 0 {
			ids = append(ids, uid)
		}
	}
	return ids, rows.Err()
}

func mergeSortedUniqueIDs(a, b []int64) []int64 {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(a)+len(b))
	out := make([]int64, 0, len(a)+len(b))
	for _, id := range a {
		if id > 0 {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
	}
	for _, id := range b {
		if id > 0 {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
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
// and user playstate caches, and notifies local catalog listeners.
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
	for _, sid := range res.MergedSourceIDs {
		s.InvalidateDetail(sid)
	}
	for _, uid := range affectedUsers {
		s.InvalidateUser(uid)
	}
	if res.LibraryID > 0 {
		_ = s.RefreshLibrary(ctx, res.LibraryID)
	}
	s.notifyCatalogChanged(ctx, CatalogDelta{
		LibraryID:       res.LibraryID,
		ItemIDs:         []int64{res.TargetItemID},
		DeletedItemIDs:  res.MergedSourceIDs,
		AffectedUserIDs: affectedUsers,
	})
	return res, nil
}

// SplitVersion executes a transactional lossless version split, evicts affected
// caches, refreshes the library view, and notifies local catalog listeners.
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
			s.InvalidateUser(uid)
		}
	}
	if res.LibraryID > 0 {
		_ = s.RefreshLibrary(ctx, res.LibraryID)
	}
	s.notifyCatalogChanged(ctx, CatalogDelta{
		LibraryID:       res.LibraryID,
		ItemIDs:         []int64{res.SourceItemID, res.NewItemID},
		AffectedUserIDs: res.AffectedUserIDs,
	})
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
