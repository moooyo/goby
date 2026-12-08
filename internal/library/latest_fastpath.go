package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/database"
)

const (
	latestLibraryShapeCacheLimit = 256
	latestMoviesSnapshotCap      = 64
	latestTVSeriesSnapshotCap    = 64
	latestTVEpisodeBudget        = 16384
)

type latestLibraryShapeKind uint8

const (
	latestShapeMovies latestLibraryShapeKind = iota + 1
	latestShapeTV
)

type latestLibrarySnapshot struct {
	kind         latestLibraryShapeKind
	catalogEpoch int64
	movies       *latestMoviesSnapshot
	tv           *latestTVSnapshot
}

type latestMoviesSnapshot struct {
	catalogEpoch  int64
	complete      bool
	ids           []string
	metaRevisions []int64
	items         []Item
}

type cachedTVEpisode struct {
	id        string
	createdAt time.Time
}

type cachedTVSeries struct {
	item     Item
	newestAt time.Time
	episodes []cachedTVEpisode // sorted by created_at DESC, id ASC
}

type latestTVSnapshot struct {
	catalogEpoch    int64
	complete        bool
	cutoffCreatedAt time.Time
	cutoffSeriesID  string
	seriesIDs       []string
	metaRevs        []int64
	sdoRevs         []int64
	series          []cachedTVSeries
}

type latestLibraryShapeCache struct {
	cache       boundedCache[string, *latestLibrarySnapshot]
	observedCat atomic.Int64
}

func (c *latestLibraryShapeCache) get(libraryID string) (*latestLibrarySnapshot, bool) {
	return c.cache.get(libraryID)
}

func (c *latestLibraryShapeCache) delete(libraryID string) {
	c.cache.delete(libraryID)
}

func (c *latestLibraryShapeCache) clear() {
	c.cache.clear()
	c.observedCat.Store(0)
}

func (c *latestLibraryShapeCache) observedCatalogEpoch() int64 {
	return c.observedCat.Load()
}

func (c *latestLibraryShapeCache) observeOrPromote(beforeObserved, catalogEpoch int64, cleanSnapshot bool, libraryID string, snap *latestLibrarySnapshot) {
	if catalogEpoch <= 0 {
		return
	}
	advanceAtomicMax(&c.observedCat, catalogEpoch)
	if cleanSnapshot && beforeObserved == catalogEpoch && snap != nil {
		snap.catalogEpoch = catalogEpoch
		if snap.movies != nil {
			snap.movies.catalogEpoch = catalogEpoch
		}
		if snap.tv != nil {
			snap.tv.catalogEpoch = catalogEpoch
		}
		c.cache.put(latestLibraryShapeCacheLimit, libraryID, snap)
	}
}

// latestMoviesWarmSQL verifies live user policy, catalog_epoch, and exact
// per-item item_metadata_state revisions on the cached movie IDs, and fetches
// live user_item_data for the user in one single statement without touching
// items or detoasting items.media.
const latestMoviesWarmSQL = `SELECT
	u.is_administrator,
	u.is_disabled,
	u.policy,
	(` + runtimeCatalogEpochExprSQL + ` = $2::bigint) AS cat_ok,
	NOT EXISTS(
		SELECT 1
		FROM unnest($3::text[], $4::bigint[]) AS want(item_id, rev)
		LEFT JOIN item_metadata_state ms ON ms.item_id = want.item_id
		WHERE COALESCE(ms.revision, 0) <> want.rev
		LIMIT 1
	) AS meta_clean,
	COALESCE((
		SELECT json_agg(row_to_json(ud))
		FROM (
			SELECT item_id, playback_position_ticks, play_count, is_favorite, played,
				CASE WHEN last_played_at IS NOT NULL THEN to_char(last_played_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') END AS last_played_at,
				rating, likes, hide_from_resume
			FROM user_item_data
			WHERE user_id = $1 AND item_id = ANY($3::text[])
		) ud
	), '[]'::json)
FROM users u
WHERE u.id = $1`

// latestTVWarmSQL verifies live user policy, catalog_epoch, and exact per-Series
// (item_metadata_state.revision, series_display_orders.revision) on the cached
// Series IDs, and loads live Series user_item_data plus played episode IDs in
// one single statement without touching items.
const latestTVWarmSQL = `SELECT
	u.is_administrator,
	u.is_disabled,
	u.policy,
	(` + runtimeCatalogEpochExprSQL + ` = $2::bigint) AS cat_ok,
	NOT EXISTS(
		SELECT 1
		FROM unnest($3::text[], $4::bigint[], $5::bigint[]) AS want(item_id, meta_rev, sdo_rev)
		LEFT JOIN item_metadata_state ms ON ms.item_id = want.item_id
		LEFT JOIN series_display_orders sdo ON sdo.series_id = want.item_id
		WHERE COALESCE(ms.revision, 0) <> want.meta_rev
		   OR COALESCE(sdo.revision, 0) <> want.sdo_rev
		LIMIT 1
	) AS meta_clean,
	COALESCE((
		SELECT json_agg(row_to_json(ud))
		FROM (
			SELECT item_id, is_favorite, rating, likes, hide_from_resume
			FROM user_item_data
			WHERE user_id = $1 AND item_id = ANY($3::text[])
		) ud
	), '[]'::json),
	COALESCE((
		SELECT array_agg(item_id)
		FROM user_item_data
		WHERE user_id = $1 AND played
	), '{}'::text[])
FROM users u
WHERE u.id = $1`

// latestMoviesProbeSQL probes library eligibility (pure Movies vs pure TV) and
// fetches the top newest movies in one read-only statement (using LEFT JOIN LATERAL
// so PostgreSQL streams directly from items_library_type_created_idx).
var latestMoviesProbeSQL = `WITH actor AS MATERIALIZED (
	SELECT is_administrator, is_disabled, policy FROM users WHERE id = $1
), shape AS MATERIALIZED (
	SELECT
		(NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1))
			AND NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1))
			AND EXISTS(SELECT 1 FROM items p WHERE p.id = $2 AND p.library_id = $2 AND p.type = 'CollectionFolder' AND p.is_folder AND ` + database.CatalogPathVisibleSQL("p") + `)) AS base_ok,
		EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'Movie' LIMIT 1) AS has_movie,
		EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'Episode' LIMIT 1) AS has_episode,
		(EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'Audio' LIMIT 1)
			OR EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'Video' LIMIT 1)
			OR EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'MusicVideo' LIMIT 1)) AS has_other,
		` + runtimeCatalogEpochExprSQL + ` AS cat_epoch,
		(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot())) AS clean_snap
), flags AS MATERIALIZED (
	SELECT
		(base_ok AND NOT has_episode AND NOT has_other) AS can_fast_movies,
		(base_ok AND has_episode AND NOT has_movie AND NOT has_other) AS can_fast_tv,
		cat_epoch,
		clean_snap
	FROM shape
)
SELECT
	a.is_administrator, a.is_disabled, a.policy,
	f.can_fast_movies, f.can_fast_tv, f.cat_epoch, f.clean_snap,
	p.id IS NOT NULL AS has_item,
	COALESCE(p.id, ''), COALESCE(p.library_id, ''), COALESCE(p.parent_id, ''), COALESCE(p.name, ''),
	COALESCE(p.sort_name, ''), COALESCE(p.type, ''), COALESCE(p.path, ''), COALESCE(p.overview, ''),
	COALESCE(p.is_folder, false), COALESCE(p.index_number, 0), COALESCE(p.parent_index_number, 0),
	COALESCE(p.created_at, 'epoch'::timestamptz),
	p.media, p.metadata, COALESCE(p.meta_rev, 0::bigint),
	COALESCE(p.ud_pos, 0), COALESCE(p.ud_plays, 0), COALESCE(p.ud_fav, false), COALESCE(p.ud_played, false),
	p.ud_last_played, p.ud_rating, p.ud_likes, COALESCE(p.ud_hide_resume, false)
FROM actor a
CROSS JOIN flags f
LEFT JOIN LATERAL (
	SELECT i.id, i.library_id, COALESCE(i.parent_id, '') AS parent_id, i.name, i.sort_name,
		i.type, i.path, i.overview, i.is_folder, i.index_number, i.parent_index_number, i.created_at,
		` + browseItemMediaColumn + ` AS media,
		COALESCE(ms.effective, i.local_metadata) AS metadata,
		COALESCE(ms.revision, 0::bigint) AS meta_rev,
		COALESCE(d.playback_position_ticks, 0) AS ud_pos,
		COALESCE(d.play_count, 0) AS ud_plays,
		COALESCE(d.is_favorite, false) AS ud_fav,
		COALESCE(d.played, false) AS ud_played,
		d.last_played_at AS ud_last_played,
		d.rating AS ud_rating,
		d.likes AS ud_likes,
		COALESCE(d.hide_from_resume, false) AS ud_hide_resume
	FROM items i
	LEFT JOIN user_item_data d ON d.user_id = $1 AND d.item_id = i.id
	LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
	WHERE f.can_fast_movies
		AND NOT a.is_disabled
		AND i.library_id = $2
		AND i.type = 'Movie'
		AND NOT i.is_folder
		AND ` + database.CatalogPathVisibleSQL("i") + `
	ORDER BY i.created_at DESC, i.id ASC
	LIMIT $3
) p ON true`

// latestTVProbeSQL probes pure-TV library eligibility (every visible Episode
// resolves via 1-hop or 2-hop visible parents to a top-level Series with zero
// orphan episodes, zero nested Series, and no other leaf media types) and loads
// the top newest Series plus their episode (id, created_at) lists in one query.
var latestTVProbeSQL = `WITH actor AS MATERIALIZED (
	SELECT is_administrator, is_disabled, policy FROM users WHERE id = $1
), flags AS MATERIALIZED (
	SELECT
		(NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1))
			AND NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1))
			AND EXISTS(SELECT 1 FROM items p WHERE p.id = $2 AND p.library_id = $2 AND p.type = 'CollectionFolder' AND p.is_folder AND ` + database.CatalogPathVisibleSQL("p") + `)
			AND NOT EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'Movie' LIMIT 1)
			AND NOT EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'Audio' LIMIT 1)
			AND NOT EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'Video' LIMIT 1)
			AND NOT EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'MusicVideo' LIMIT 1)
			AND NOT EXISTS(
				SELECT 1 FROM items s
				JOIN items p1 ON p1.id = s.parent_id AND p1.library_id = s.library_id
				LEFT JOIN items p2 ON p2.id = p1.parent_id AND p2.library_id = p1.library_id
				WHERE s.library_id = $2 AND s.type = 'Series'
				  AND (p1.type = 'Series' OR p2.type = 'Series')
				LIMIT 1
			)) AS base_ok,
		` + runtimeCatalogEpochExprSQL + ` AS cat_epoch,
		(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot())) AS clean_snap
), ep_resolved AS MATERIALIZED (
	SELECT
		e.id AS ep_id,
		e.created_at AS ep_created_at,
		CASE
			WHEN p1.id IS NOT NULL AND p1.type = 'Series' AND p1.is_folder AND ` + database.CatalogPathVisibleSQL("p1") + ` THEN p1.id
			WHEN p1.id IS NOT NULL AND p1.type <> 'Series' AND p1.is_folder AND ` + database.CatalogPathVisibleSQL("p1") + `
			     AND p2.id IS NOT NULL AND p2.type = 'Series' AND p2.is_folder AND ` + database.CatalogPathVisibleSQL("p2") + ` THEN p2.id
			ELSE NULL
		END AS series_id
	FROM items e
	LEFT JOIN items p1 ON p1.id = e.parent_id AND p1.library_id = e.library_id AND p1.id <> e.id
	LEFT JOIN items p2 ON p2.id = p1.parent_id AND p2.library_id = p1.library_id AND p2.id <> p1.id AND p2.id <> e.id
	WHERE (SELECT base_ok FROM flags)
	  AND NOT (SELECT is_disabled FROM actor)
	  AND e.library_id = $2
	  AND e.type = 'Episode'
	  AND NOT e.is_folder
	  AND ` + database.CatalogPathVisibleSQL("e") + `
), tv_valid AS MATERIALIZED (
	SELECT
		(SELECT base_ok FROM flags)
		AND NOT EXISTS(SELECT 1 FROM ep_resolved WHERE series_id IS NULL LIMIT 1) AS can_fast_tv
), top_series AS MATERIALIZED (
	SELECT
		series_id,
		max(ep_created_at) AS newest_at,
		json_agg(
			json_build_object(
				'id', ep_id,
				'created_at', to_char(ep_created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
			) ORDER BY ep_created_at DESC, ep_id ASC
		) AS episodes_json
	FROM ep_resolved
	WHERE (SELECT can_fast_tv FROM tv_valid)
	GROUP BY series_id
	ORDER BY max(ep_created_at) DESC, series_id ASC
	LIMIT $3
), caller_played AS MATERIALIZED (
	SELECT COALESCE((
		SELECT array_agg(item_id)
		FROM user_item_data
		WHERE user_id = $1 AND played
		  AND item_id IN (SELECT ep_id FROM ep_resolved WHERE series_id IN (SELECT series_id FROM top_series))
	), '{}'::text[]) AS played_ep_ids
)
SELECT
	a.is_administrator, a.is_disabled, a.policy,
	v.can_fast_tv, f.cat_epoch, f.clean_snap,
	cp.played_ep_ids,
	ts.series_id IS NOT NULL AS has_series,
	COALESCE(ts.newest_at, 'epoch'::timestamptz),
	COALESCE(ts.episodes_json, '[]'::json),
	COALESCE(i.id, ''), COALESCE(i.library_id, ''), COALESCE(i.parent_id, ''), COALESCE(i.name, ''),
	COALESCE(i.sort_name, ''), COALESCE(i.type, ''), COALESCE(i.path, ''), COALESCE(i.overview, ''),
	COALESCE(i.is_folder, false), COALESCE(i.index_number, 0), COALESCE(i.parent_index_number, 0),
	COALESCE(i.created_at, 'epoch'::timestamptz),
	CASE WHEN i.id IS NOT NULL THEN
		COALESCE(NULLIF(COALESCE(ms.effective, i.local_metadata), 'null'::jsonb), '{}'::jsonb)
		|| jsonb_build_object('DisplayOrder', COALESCE(sdo.display_order, 'Aired'))
	END AS metadata,
	COALESCE(ms.revision, 0::bigint) AS meta_rev,
	COALESCE(sdo.revision, 0::bigint) AS sdo_rev,
	COALESCE(d.is_favorite, false) AS ud_fav,
	d.rating AS ud_rating,
	d.likes AS ud_likes,
	COALESCE(d.hide_from_resume, false) AS ud_hide_resume
FROM actor a
CROSS JOIN flags f
CROSS JOIN tv_valid v
CROSS JOIN caller_played cp
LEFT JOIN top_series ts ON true
LEFT JOIN items i ON i.id = ts.series_id
LEFT JOIN item_metadata_state ms ON ms.item_id = ts.series_id
LEFT JOIN series_display_orders sdo ON sdo.series_id = ts.series_id
LEFT JOIN user_item_data d ON d.user_id = $1 AND d.item_id = ts.series_id
ORDER BY ts.newest_at DESC NULLS LAST, ts.series_id ASC NULLS LAST`

type fastLatestUserDataRow struct {
	ItemID                string   `json:"item_id"`
	PlaybackPositionTicks int64    `json:"playback_position_ticks"`
	PlayCount             int      `json:"play_count"`
	IsFavorite            bool     `json:"is_favorite"`
	Played                bool     `json:"played"`
	LastPlayedAt          *string  `json:"last_played_at"`
	Rating                *float64 `json:"rating"`
	Likes                 *bool    `json:"likes"`
	HideFromResume        bool     `json:"hide_from_resume"`
}

type fastTVEpisodeRow struct {
	ID        string `json:"id"`
	CreatedAt string `json:"created_at"`
}

func cloneLatestCachedItem(src Item, canPlay bool) Item {
	dst := src
	dst.CanPlay = canPlay
	if src.Media != nil {
		dst.Media = cloneMediaInfo(src.Media)
	}
	if src.Metadata != nil {
		metaCopy := *src.Metadata
		dst.Metadata = &metaCopy
	}
	dst.Subtitles = []Subtitle{}
	dst.BitmapSubtitles = []BitmapSubtitle{}
	dst.bitmapSubtitleFacts = []storedBitmapSubtitle{}
	dst.UserData = nil
	return dst
}

func latestQueryAllowsType(query Query, kind string) bool {
	return len(query.IncludeItemTypes) == 0 || slices.Contains(query.IncludeItemTypes, kind)
}

func latestSingleLibraryFastPathEligible(query Query, preferences []LatestPreferences) bool {
	if query.ApplicationCredentialID != "" || query.ParentID == "" || query.ParentID == collectionLibraryID {
		return false
	}
	if len(preferences) == 1 && len(preferences[0].ExcludedLibraryIDs) > 0 {
		return false
	}
	if query.StartIndex != 0 || query.Limit <= 0 || query.Limit > latestMoviesSnapshotCap {
		return false
	}
	if !query.Projection.Browse || !query.Projection.EntitiesDisabled || !query.Projection.MarkersDisabled || !query.Projection.SubtitlesDisabled {
		return false
	}
	if query.IsFolder != nil && *query.IsFolder {
		return false
	}
	if query.SearchTerm != "" || query.NameStartsWith != "" || query.NameStartsWithOrGreater != "" || query.NameLessThan != "" ||
		query.IsFavorite != nil || query.IsFavoriteOrLikes != nil || query.Likes != nil || query.Resumable ||
		len(query.Ids) != 0 || len(query.ExcludeItemTypes) != 0 || len(query.MediaTypes) != 0 ||
		len(query.ListItemIds) != 0 || hasEntityFilters(query) || len(query.Years) != 0 ||
		query.MinCommunityRating != nil || query.MinPremiereDate != nil || query.MaxPremiereDate != nil ||
		query.MinDateCreated != nil || query.MaxDateCreated != nil || len(query.ExcludeItemIds) != 0 ||
		len(query.ExtendedVideoTypes) != 0 || query.HasOverview != nil || query.HasSubtitles != nil ||
		query.IsHD != nil || query.Is4K != nil || query.GobyAggregateVideoFilters != nil ||
		query.ArtistStartsWithOrGreater != "" || query.AlbumArtistStartsWithOrGreater != "" ||
		query.IsMissing != nil || query.IsPlaceHolder != nil || query.IsVirtualUnaired != nil || query.IsUnaired != nil ||
		query.ParentIndexNumber != nil || query.IsSpecialSeason != nil || query.IsSpecialEpisode != nil {
		return false
	}
	return latestQueryAllowsType(query, "Movie") || latestQueryAllowsType(query, "Episode")
}

func evaluateLatestTVSnapshot(query Query, canPlay bool, snap *latestTVSnapshot, playedSet map[string]struct{}, seriesUD map[string]UserData) ([]LatestItem, bool) {
	type candidate struct {
		series        *cachedTVSeries
		newestMatchAt time.Time
		matchingCount int
		unplayedCount int
		totalCount    int
	}
	candidates := make([]candidate, 0, len(snap.series))
	for i := range snap.series {
		entry := &snap.series[i]
		total := len(entry.episodes)
		unplayed := 0
		matching := 0
		var newestMatch time.Time
		for _, ep := range entry.episodes {
			_, isPlayed := playedSet[ep.id]
			if !isPlayed {
				unplayed++
			}
			if query.IsPlayed != nil && *query.IsPlayed != isPlayed {
				continue
			}
			if matching == 0 {
				newestMatch = ep.createdAt
			}
			matching++
		}
		if matching == 0 {
			continue
		}
		candidates = append(candidates, candidate{
			series:        entry,
			newestMatchAt: newestMatch,
			matchingCount: matching,
			unplayedCount: unplayed,
			totalCount:    total,
		})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].newestMatchAt.Equal(candidates[j].newestMatchAt) {
			return candidates[i].newestMatchAt.After(candidates[j].newestMatchAt)
		}
		return candidates[i].series.item.ID < candidates[j].series.item.ID
	})
	if !snap.complete {
		if len(candidates) < query.Limit {
			return nil, false
		}
		boundary := candidates[query.Limit-1]
		beatsCutoff := boundary.newestMatchAt.After(snap.cutoffCreatedAt) ||
			(boundary.newestMatchAt.Equal(snap.cutoffCreatedAt) && boundary.series.item.ID < snap.cutoffSeriesID)
		if !beatsCutoff {
			return nil, false
		}
	}
	count := min(query.Limit, len(candidates))
	out := make([]LatestItem, 0, count)
	for i := range count {
		c := candidates[i]
		item := cloneLatestCachedItem(c.series.item, canPlay)
		if !query.Projection.UserDataDisabled && query.UserID != "" && supportsUserData(item.Type) {
			ud := seriesUD[item.ID]
			ud.ItemID = item.ID
			ud.PlaybackPositionTicks = 0
			ud.PlayCount = 0
			ud.LastPlayedDate = nil
			ud.Played = c.totalCount > 0 && c.unplayedCount == 0
			unplayedCopy := c.unplayedCount
			ud.UnplayedItemCount = &unplayedCopy
			item.UserData = &ud
		}
		out = append(out, LatestItem{Item: item, ChildCount: c.matchingCount})
	}
	return out, true
}

func (s *Store) tryQueryLatestSingleQuery(ctx context.Context, query Query, group bool, preferences []LatestPreferences) ([]LatestItem, bool, error) {
	if s == nil || s.pool == nil || !latestSingleLibraryFastPathEligible(query, preferences) {
		return nil, false, nil
	}

	// Fast path 1: catalog_epoch-verified cached library snapshot (Movies or grouped TV).
	if snap, ok := s.latestShapeCache.get(query.ParentID); ok && snap != nil && snap.catalogEpoch > 0 {
		switch snap.kind {
		case latestShapeMovies:
			if !latestQueryAllowsType(query, "Movie") {
				return nil, false, nil
			}
			if items, handled, err := s.tryQueryLatestMoviesWarm(ctx, query, snap.movies); handled || err != nil {
				return items, handled, err
			}
		case latestShapeTV:
			if !group || !latestQueryAllowsType(query, "Episode") {
				return nil, false, nil
			}
			if items, handled, err := s.tryQueryLatestTVWarm(ctx, query, snap.tv); handled || err != nil {
				return items, handled, err
			}
		}
	}

	// Cold/reprobe path: if the caller explicitly asked only for Episodes (not Movies),
	// probe TV directly without probing Movies first.
	if group && !latestQueryAllowsType(query, "Movie") && latestQueryAllowsType(query, "Episode") {
		return s.probeQueryLatestTV(ctx, query)
	}
	if !latestQueryAllowsType(query, "Movie") {
		return nil, false, nil
	}

	beforeObserved := s.latestShapeCache.observedCatalogEpoch()
	probeLimit := latestMoviesSnapshotCap + 1
	var rows pgx.Rows
	var err error
	if usePoolCachedStatement(s.pool) {
		rows, err = s.pool.Query(ctx, latestMoviesProbeSQL, pgx.QueryExecModeCacheStatement, query.UserID, query.ParentID, probeLimit)
	} else {
		rows, err = s.pool.Query(ctx, latestMoviesProbeSQL, query.UserID, query.ParentID, probeLimit)
	}
	if err != nil {
		return nil, true, fmt.Errorf("query latest library items: %w", err)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, true, fmt.Errorf("read latest library items: %w", err)
		}
		return nil, true, ErrForbidden
	}

	var (
		administrator, disabled, canFastMovies, canFastTV, cleanSnap, hasItem bool
		policyRaw                                                             []byte
		catEpoch, metaRev                                                     int64
		access                                                                libraryAccess
		allItems                                                              []Item
		allMetaRevs                                                           []int64
		allUDs                                                                []UserData
	)
	first := true
	for {
		var (
			item              Item
			mediaRaw, metaRaw []byte
			ud                UserData
		)
		if err := rows.Scan(
			&administrator, &disabled, &policyRaw,
			&canFastMovies, &canFastTV, &catEpoch, &cleanSnap, &hasItem,
			&item.ID, &item.LibraryID, &item.ParentID, &item.Name,
			&item.SortName, &item.Type, &item.Path, &item.Overview,
			&item.IsFolder, &item.IndexNumber, &item.ParentIndexNumber, &item.CreatedAt,
			&mediaRaw, &metaRaw, &metaRev,
			&ud.PlaybackPositionTicks, &ud.PlayCount, &ud.IsFavorite, &ud.Played,
			&ud.LastPlayedDate, &ud.Rating, &ud.Likes, &ud.HideFromResume,
		); err != nil {
			return nil, true, fmt.Errorf("scan latest library probe: %w", err)
		}
		if first {
			first = false
			if disabled {
				return nil, true, ErrForbidden
			}
			access, err = parseLibraryPolicy(policyRaw)
			if err != nil {
				return nil, true, err
			}
			access.userID, access.administrator = query.UserID, administrator
			if administrator {
				access.all = true
			}
			if !access.hasUnrestrictedContentPolicy() {
				return nil, false, nil
			}
			if !canFastMovies {
				if canFastTV && group && latestQueryAllowsType(query, "Episode") {
					rows.Close()
					return s.probeQueryLatestTV(ctx, query)
				}
				return nil, false, nil
			}
			if !access.all && !slices.Contains(access.folders, query.ParentID) {
				return nil, true, ErrNotFound
			}
		}
		if hasItem {
			if len(mediaRaw) != 0 && string(mediaRaw) != "null" {
				decoded, err := s.decodeMediaInfo(mediaRaw)
				if err != nil {
					return nil, true, fmt.Errorf("decode latest library item media: %w", err)
				}
				item.Media = decoded
			}
			if len(metaRaw) != 0 && string(metaRaw) != "null" {
				if err := json.Unmarshal(metaRaw, &item.Metadata); err != nil {
					return nil, true, fmt.Errorf("decode latest library item metadata: %w", err)
				}
			}
			item.CanPlay = access.canPlay
			item.Subtitles = []Subtitle{}
			item.BitmapSubtitles = []BitmapSubtitle{}
			item.bitmapSubtitleFacts = []storedBitmapSubtitle{}
			ud.ItemID = item.ID
			if ud.LastPlayedDate != nil {
				utc := ud.LastPlayedDate.UTC()
				ud.LastPlayedDate = &utc
			}
			allItems = append(allItems, item)
			allMetaRevs = append(allMetaRevs, metaRev)
			allUDs = append(allUDs, ud)
		}
		if !rows.Next() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, true, fmt.Errorf("read latest library probe: %w", err)
	}

	complete := len(allItems) <= latestMoviesSnapshotCap
	cacheCount := min(len(allItems), latestMoviesSnapshotCap)
	if catEpoch > 0 {
		snapItems := make([]Item, cacheCount)
		snapIDs := make([]string, cacheCount)
		snapRevs := make([]int64, cacheCount)
		for i := range cacheCount {
			snapItems[i] = cloneLatestCachedItem(allItems[i], false)
			snapIDs[i] = allItems[i].ID
			snapRevs[i] = allMetaRevs[i]
		}
		s.latestShapeCache.observeOrPromote(beforeObserved, catEpoch, cleanSnap, query.ParentID, &latestLibrarySnapshot{
			kind: latestShapeMovies,
			movies: &latestMoviesSnapshot{
				complete:      complete,
				ids:           snapIDs,
				metaRevisions: snapRevs,
				items:         snapItems,
			},
		})
	}

	out := make([]LatestItem, 0, min(query.Limit, len(allItems)))
	for i := range cacheCount {
		ud := allUDs[i]
		if query.IsPlayed != nil && *query.IsPlayed != ud.Played {
			continue
		}
		item := allItems[i]
		if !query.Projection.UserDataDisabled && query.UserID != "" && supportsUserData(item.Type) {
			udCopy := ud
			item.UserData = &udCopy
		}
		out = append(out, LatestItem{Item: item, ChildCount: 1})
		if len(out) >= query.Limit {
			break
		}
	}
	if len(out) < query.Limit && !complete {
		return nil, false, nil
	}
	return out, true, nil
}

func (s *Store) tryQueryLatestMoviesWarm(ctx context.Context, query Query, snap *latestMoviesSnapshot) ([]LatestItem, bool, error) {
	if snap == nil {
		return nil, false, nil
	}
	var (
		administrator, disabled, catOK, metaClean bool
		policyRaw, udRaw                          []byte
	)
	err := poolQueryRowCached(ctx, s.pool, latestMoviesWarmSQL, query.UserID, snap.catalogEpoch, snap.ids, snap.metaRevisions).
		Scan(&administrator, &disabled, &policyRaw, &catOK, &metaClean, &udRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, true, ErrForbidden
	}
	if err != nil {
		return nil, true, fmt.Errorf("query latest library items: %w", err)
	}
	if disabled {
		return nil, true, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return nil, true, err
	}
	access.userID, access.administrator = query.UserID, administrator
	if administrator {
		access.all = true
	}
	if !access.hasUnrestrictedContentPolicy() {
		return nil, false, nil
	}
	if !access.all && !slices.Contains(access.folders, query.ParentID) {
		return nil, true, ErrNotFound
	}
	if catOK && metaClean {
		var udByID map[string]UserData
		if len(udRaw) > 2 {
			var rows []fastLatestUserDataRow
			if err := json.Unmarshal(udRaw, &rows); err != nil {
				return nil, true, fmt.Errorf("decode latest user data: %w", err)
			}
			udByID = make(map[string]UserData, len(rows))
			for _, r := range rows {
				data := UserData{
					ItemID:                r.ItemID,
					PlaybackPositionTicks: r.PlaybackPositionTicks,
					PlayCount:             r.PlayCount,
					IsFavorite:            r.IsFavorite,
					Played:                r.Played,
					Rating:                r.Rating,
					Likes:                 r.Likes,
					HideFromResume:        r.HideFromResume,
				}
				if r.LastPlayedAt != nil && *r.LastPlayedAt != "" {
					if parsed, parseErr := time.Parse(time.RFC3339Nano, *r.LastPlayedAt); parseErr == nil {
						utc := parsed.UTC()
						data.LastPlayedDate = &utc
					}
				}
				udByID[r.ItemID] = data
			}
		}
		out := make([]LatestItem, 0, min(query.Limit, len(snap.items)))
		for _, cachedItem := range snap.items {
			ud, hasUD := udByID[cachedItem.ID]
			if query.IsPlayed != nil && *query.IsPlayed != ud.Played {
				continue
			}
			item := cloneLatestCachedItem(cachedItem, access.canPlay)
			if !query.Projection.UserDataDisabled && query.UserID != "" && supportsUserData(item.Type) {
				if !hasUD {
					ud = UserData{ItemID: item.ID}
				}
				udCopy := ud
				item.UserData = &udCopy
			}
			out = append(out, LatestItem{Item: item, ChildCount: 1})
			if len(out) >= query.Limit {
				break
			}
		}
		if len(out) >= query.Limit || snap.complete {
			return out, true, nil
		}
		return nil, false, nil
	}
	s.latestShapeCache.delete(query.ParentID)
	return nil, false, nil
}

func (s *Store) tryQueryLatestTVWarm(ctx context.Context, query Query, snap *latestTVSnapshot) ([]LatestItem, bool, error) {
	if snap == nil {
		return nil, false, nil
	}
	var (
		administrator, disabled, catOK, metaClean bool
		policyRaw, seriesUDRaw                    []byte
		playedEpisodeIDs                          []string
	)
	err := poolQueryRowCached(ctx, s.pool, latestTVWarmSQL,
		query.UserID, snap.catalogEpoch, snap.seriesIDs, snap.metaRevs, snap.sdoRevs).
		Scan(&administrator, &disabled, &policyRaw, &catOK, &metaClean, &seriesUDRaw, &playedEpisodeIDs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, true, ErrForbidden
	}
	if err != nil {
		return nil, true, fmt.Errorf("query latest tv library items: %w", err)
	}
	if disabled {
		return nil, true, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return nil, true, err
	}
	access.userID, access.administrator = query.UserID, administrator
	if administrator {
		access.all = true
	}
	if !access.hasUnrestrictedContentPolicy() {
		return nil, false, nil
	}
	if !access.all && !slices.Contains(access.folders, query.ParentID) {
		return nil, true, ErrNotFound
	}
	if catOK && metaClean {
		seriesUD := make(map[string]UserData)
		if len(seriesUDRaw) > 2 {
			var rows []fastLatestUserDataRow
			if err := json.Unmarshal(seriesUDRaw, &rows); err != nil {
				return nil, true, fmt.Errorf("decode latest tv user data: %w", err)
			}
			for _, r := range rows {
				seriesUD[r.ItemID] = UserData{
					ItemID:         r.ItemID,
					IsFavorite:     r.IsFavorite,
					Rating:         r.Rating,
					Likes:          r.Likes,
					HideFromResume: r.HideFromResume,
				}
			}
		}
		playedSet := make(map[string]struct{}, len(playedEpisodeIDs))
		for _, id := range playedEpisodeIDs {
			playedSet[id] = struct{}{}
		}
		if out, exact := evaluateLatestTVSnapshot(query, access.canPlay, snap, playedSet, seriesUD); exact {
			return out, true, nil
		}
		return nil, false, nil
	}
	s.latestShapeCache.delete(query.ParentID)
	return nil, false, nil
}

func (s *Store) probeQueryLatestTV(ctx context.Context, query Query) ([]LatestItem, bool, error) {
	beforeObserved := s.latestShapeCache.observedCatalogEpoch()
	probeLimit := latestTVSeriesSnapshotCap + 1
	var rows pgx.Rows
	var err error
	if usePoolCachedStatement(s.pool) {
		rows, err = s.pool.Query(ctx, latestTVProbeSQL, pgx.QueryExecModeCacheStatement, query.UserID, query.ParentID, probeLimit)
	} else {
		rows, err = s.pool.Query(ctx, latestTVProbeSQL, query.UserID, query.ParentID, probeLimit)
	}
	if err != nil {
		return nil, true, fmt.Errorf("query latest tv library items: %w", err)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, true, fmt.Errorf("read latest tv library items: %w", err)
		}
		return nil, true, ErrForbidden
	}

	var (
		administrator, disabled, canFastTV, cleanSnap, hasSeries bool
		policyRaw                                                []byte
		catEpoch, metaRev, sdoRev                                int64
		playedEpisodeIDs                                         []string
		access                                                   libraryAccess
		allSeries                                                []cachedTVSeries
		allMetaRevs, allSDORevs                                  []int64
		seriesUD                                                 = make(map[string]UserData)
	)
	first := true
	for {
		var (
			newestAt             time.Time
			episodesRaw, metaRaw []byte
			item                 Item
			udFav, udHideResume  bool
			udRating             *float64
			udLikes              *bool
		)
		if err := rows.Scan(
			&administrator, &disabled, &policyRaw,
			&canFastTV, &catEpoch, &cleanSnap, &playedEpisodeIDs,
			&hasSeries, &newestAt, &episodesRaw,
			&item.ID, &item.LibraryID, &item.ParentID, &item.Name,
			&item.SortName, &item.Type, &item.Path, &item.Overview,
			&item.IsFolder, &item.IndexNumber, &item.ParentIndexNumber, &item.CreatedAt,
			&metaRaw, &metaRev, &sdoRev,
			&udFav, &udRating, &udLikes, &udHideResume,
		); err != nil {
			return nil, true, fmt.Errorf("scan latest tv library probe: %w", err)
		}
		if first {
			first = false
			if disabled {
				return nil, true, ErrForbidden
			}
			access, err = parseLibraryPolicy(policyRaw)
			if err != nil {
				return nil, true, err
			}
			access.userID, access.administrator = query.UserID, administrator
			if administrator {
				access.all = true
			}
			if !canFastTV || !access.hasUnrestrictedContentPolicy() {
				return nil, false, nil
			}
			if !access.all && !slices.Contains(access.folders, query.ParentID) {
				return nil, true, ErrNotFound
			}
		}
		if hasSeries {
			if len(metaRaw) != 0 && string(metaRaw) != "null" {
				if err := json.Unmarshal(metaRaw, &item.Metadata); err != nil {
					return nil, true, fmt.Errorf("decode latest tv series metadata: %w", err)
				}
			}
			item.CanPlay = access.canPlay
			item.Subtitles = []Subtitle{}
			item.BitmapSubtitles = []BitmapSubtitle{}
			item.bitmapSubtitleFacts = []storedBitmapSubtitle{}
			var epRows []fastTVEpisodeRow
			if len(episodesRaw) > 2 {
				if err := json.Unmarshal(episodesRaw, &epRows); err != nil {
					return nil, true, fmt.Errorf("decode latest tv episodes: %w", err)
				}
			}
			episodes := make([]cachedTVEpisode, 0, len(epRows))
			for _, er := range epRows {
				parsed, parseErr := time.Parse(time.RFC3339Nano, er.CreatedAt)
				if parseErr != nil {
					return nil, false, nil
				}
				episodes = append(episodes, cachedTVEpisode{id: er.ID, createdAt: parsed.UTC()})
			}
			allSeries = append(allSeries, cachedTVSeries{
				item:     item,
				newestAt: newestAt.UTC(),
				episodes: episodes,
			})
			allMetaRevs = append(allMetaRevs, metaRev)
			allSDORevs = append(allSDORevs, sdoRev)
			seriesUD[item.ID] = UserData{
				ItemID:         item.ID,
				IsFavorite:     udFav,
				Rating:         udRating,
				Likes:          udLikes,
				HideFromResume: udHideResume,
			}
		}
		if !rows.Next() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, true, fmt.Errorf("read latest tv library probe: %w", err)
	}

	complete := len(allSeries) <= latestTVSeriesSnapshotCap
	cacheCount := min(len(allSeries), latestTVSeriesSnapshotCap)
	var cutoffAt time.Time
	var cutoffID string
	if !complete {
		cutoffAt = allSeries[latestTVSeriesSnapshotCap].newestAt
		cutoffID = allSeries[latestTVSeriesSnapshotCap].item.ID
	}

	// Enforce bounded total-episode budget per cached library snapshot.
	totalEps := 0
	for i := range cacheCount {
		if i > 0 && totalEps+len(allSeries[i].episodes) > latestTVEpisodeBudget {
			complete = false
			cutoffAt = allSeries[i].newestAt
			cutoffID = allSeries[i].item.ID
			cacheCount = i
			break
		}
		totalEps += len(allSeries[i].episodes)
	}
	if cacheCount > 0 && totalEps > latestTVEpisodeBudget {
		return nil, false, nil
	}

	snap := &latestTVSnapshot{
		complete:        complete,
		cutoffCreatedAt: cutoffAt,
		cutoffSeriesID:  cutoffID,
		seriesIDs:       make([]string, cacheCount),
		metaRevs:        make([]int64, cacheCount),
		sdoRevs:         make([]int64, cacheCount),
		series:          make([]cachedTVSeries, cacheCount),
	}
	for i := range cacheCount {
		src := allSeries[i]
		snap.seriesIDs[i] = src.item.ID
		snap.metaRevs[i] = allMetaRevs[i]
		snap.sdoRevs[i] = allSDORevs[i]
		snap.series[i] = cachedTVSeries{
			item:     cloneLatestCachedItem(src.item, false),
			newestAt: src.newestAt,
			episodes: src.episodes,
		}
	}
	if catEpoch > 0 {
		s.latestShapeCache.observeOrPromote(beforeObserved, catEpoch, cleanSnap, query.ParentID, &latestLibrarySnapshot{
			kind: latestShapeTV,
			tv:   snap,
		})
	}

	playedSet := make(map[string]struct{}, len(playedEpisodeIDs))
	for _, id := range playedEpisodeIDs {
		playedSet[id] = struct{}{}
	}
	if out, exact := evaluateLatestTVSnapshot(query, access.canPlay, snap, playedSet, seriesUD); exact {
		return out, true, nil
	}
	return nil, false, nil
}
