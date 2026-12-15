package catalog

import (
	"context"
	"fmt"
	"strings"
)

// QuerySeriesDrillDownFallback queries seasons of seriesID (when seasonID == 0) or
// episodes of seasonID (when seasonID > 0) directly from PostgreSQL 17, enforcing
// library grants, MaxParentalRating, BlockedTags, and user playstate hydration.
func (r *PGRepository) QuerySeriesDrillDownFallback(
	ctx context.Context,
	access UserAccess,
	seriesID, seasonID int64,
) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if seriesID <= 0 {
		return nil, ErrNotFound
	}

	series, err := r.loadItemSummaryRaw(ctx, access.UserID, seriesID)
	if err != nil {
		return nil, err
	}
	if series.Kind != KindSeries {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&series) {
		return nil, ErrForbidden
	}

	if seasonID == 0 {
		seasons, err := r.querySeriesChildren(ctx, access, series.LibraryID, seriesID, KindSeason, false)
		if err != nil {
			return nil, err
		}
		if len(seasons) > 0 {
			return seasons, nil
		}
		if access.HasItemFilters() {
			var hasAnySeasons bool
			if err := r.pool.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM catalog_items ci
					JOIN libraries l ON l.id = ci.library_id
					JOIN catalog_orderings co
						ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
					WHERE ci.library_id = $1
					  AND ci.deleted_at IS NULL
					  AND ci.kind = 'season'
					  AND (co.series_id = $2 OR co.parent_id = $2)
				)
			`, series.LibraryID, seriesID).Scan(&hasAnySeasons); err != nil {
				return nil, fmt.Errorf("catalog: check series seasons %d: %w", seriesID, err)
			}
			if hasAnySeasons {
				return nil, nil
			}
		}
		// Match SeriesDrillDown: flat series with no seasons fall back to direct episodes.
		return r.querySeriesChildren(ctx, access, series.LibraryID, seriesID, KindEpisode, false)
	}

	if seasonID < 0 {
		return nil, ErrNotFound
	}
	season, err := r.loadItemSummaryRaw(ctx, access.UserID, seasonID)
	if err != nil {
		return nil, err
	}
	if season.Kind != KindSeason || (season.SeriesID != seriesID && season.ParentID != seriesID) {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&season) {
		return nil, ErrForbidden
	}

	return r.querySeriesChildren(ctx, access, series.LibraryID, seasonID, KindEpisode, true)
}

// QueryAlbumDrillDownFallback returns ordered tracks belonging to albumID directly
// from PostgreSQL 17 with RBAC checks and user playstate hydration.
func (r *PGRepository) QueryAlbumDrillDownFallback(
	ctx context.Context,
	access UserAccess,
	albumID int64,
) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if albumID <= 0 {
		return nil, ErrNotFound
	}
	album, err := r.loadItemSummaryRaw(ctx, access.UserID, albumID)
	if err != nil {
		return nil, err
	}
	if album.Kind != KindAlbum {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&album) {
		return nil, ErrForbidden
	}
	return r.querySeriesChildren(ctx, access, album.LibraryID, albumID, KindTrack, true)
}

func (r *PGRepository) querySeriesChildren(
	ctx context.Context,
	access UserAccess,
	libraryID int64,
	parentOrSeriesID int64,
	childKind ItemKind,
	byParentOnly bool,
) ([]ItemSummary, error) {
	selectSQL, args := buildSeriesChildrenQuery(access, libraryID, parentOrSeriesID, childKind, byParentOnly)
	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: series drilldown fallback: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan series drilldown fallback item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func buildSeriesChildrenQuery(
	access UserAccess,
	libraryID int64,
	parentOrSeriesID int64,
	childKind ItemKind,
	byParentOnly bool,
) (string, []any) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	libArg := addArg(libraryID)
	kindArg := addArg(string(childKind))
	refArg := addArg(parentOrSeriesID)

	conds := []string{
		fmt.Sprintf("ci.library_id = %s", libArg),
		"ci.deleted_at IS NULL",
		fmt.Sprintf("ci.kind = %s", kindArg),
	}
	if byParentOnly {
		conds = append(conds, fmt.Sprintf("co.parent_id = %s", refArg))
	} else {
		conds = append(conds, fmt.Sprintf("(co.series_id = %s OR co.parent_id = %s)", refArg, refArg))
	}
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	pageMetaJoin := ""
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		pageMetaJoin = "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id"
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("cm.tags", p))
	}

	selectSQL := fmt.Sprintf(`
		WITH page AS (
			SELECT ci.id, ROW_NUMBER() OVER (ORDER BY co.group_num ASC, co.item_num ASC, ci.id ASC) AS rn
			FROM catalog_items ci
			JOIN libraries l ON l.id = ci.library_id
			JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
			%s
			WHERE %s
		),
		%s
		%s`,
		pageMetaJoin, strings.Join(conds, " AND "), pageDurationsCTE,
		buildPageItemWithUserTail(userArg, access.UserID > 0))
	return selectSQL, args
}

// QueryItemSummaryFallback loads a single compact ItemSummary directly from PostgreSQL 17
// with RBAC checks (library grant, MaxParentalRating, BlockedTags) and user playstate hydration.
func (r *PGRepository) QueryItemSummaryFallback(
	ctx context.Context,
	access UserAccess,
	itemID int64,
) (ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return ItemSummary{}, err
	}
	if itemID <= 0 {
		return ItemSummary{}, ErrNotFound
	}
	it, err := r.loadItemSummaryRaw(ctx, access.UserID, itemID)
	if err != nil {
		return ItemSummary{}, err
	}
	if !access.AllowsItem(&it) {
		return ItemSummary{}, ErrForbidden
	}
	return it, nil
}

func buildItemSummaryRawSQL(includeRollup bool) string {
	watchedExpr := `COALESCE(uis.watched, FALSE)`
	lastPlayedExpr := `uis.last_played_at`
	rollupCols := noRollupSelectColsSQL
	rollupJoin := ""
	if includeRollup {
		watchedExpr = rollupWatchedExprSQL
		lastPlayedExpr = `COALESCE(uis.last_played_at, ucs.last_played_at)`
		rollupCols = rollupSelectColsSQL
		rollupJoin = `
	LEFT JOIN container_item_counts cic ON cic.container_id = ci.id AND cic.scheme = l.default_ordering_scheme
	LEFT JOIN user_container_state ucs ON ucs.user_id = $2 AND ucs.container_id = ci.id AND ucs.scheme = l.default_ordering_scheme`
	}
	return fmt.Sprintf(`
	WITH item_durations AS (
		SELECT DISTINCT ON (vps.item_id)
			vps.item_id,
			vps.duration_ms
		FROM v_version_playable_summary vps
		WHERE vps.item_id = $1
		ORDER BY vps.item_id, vps.is_default DESC, vps.version_id ASC
	)
	SELECT `+itemSummarySelectCols+`,
		%s,
		COALESCE(uis.position_ms, 0),
		COALESCE(uis.play_count, 0),
		COALESCE(uis.favorite, FALSE),
		%s,
		%s
	FROM catalog_items ci
	JOIN libraries l ON l.id = ci.library_id
	LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
	LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
	LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = $2%s
	LEFT JOIN item_durations dur ON dur.item_id = ci.id
	WHERE ci.id = $1 AND ci.deleted_at IS NULL
`, watchedExpr, lastPlayedExpr, rollupCols, rollupJoin)
}
