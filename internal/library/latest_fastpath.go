package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/database"
)

const (
	latestLibraryShapeCacheLimit = 256
	latestMoviesSnapshotCap      = 64
)

type latestMoviesSnapshot struct {
	catalogEpoch  int64
	complete      bool
	ids           []string
	metaRevisions []int64
	items         []Item
}

type latestLibraryShapeCache struct {
	cache       boundedCache[string, *latestMoviesSnapshot]
	observedCat atomic.Int64
}

func (c *latestLibraryShapeCache) get(libraryID string) (*latestMoviesSnapshot, bool) {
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

func (c *latestLibraryShapeCache) observeOrPromote(beforeObserved, catalogEpoch int64, cleanSnapshot bool, libraryID string, snap *latestMoviesSnapshot) {
	if catalogEpoch <= 0 {
		return
	}
	for {
		prev := c.observedCat.Load()
		if catalogEpoch <= prev {
			break
		}
		if c.observedCat.CompareAndSwap(prev, catalogEpoch) {
			break
		}
	}
	if cleanSnapshot && beforeObserved == catalogEpoch && snap != nil {
		snap.catalogEpoch = catalogEpoch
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

// latestMoviesProbeSQL probes library eligibility and fetches the top newest
// movies in one read-only statement (using LEFT JOIN LATERAL instead of
// UNION ALL + Sort so PostgreSQL streams directly from items_library_type_created_idx).
var latestMoviesProbeSQL = `WITH actor AS MATERIALIZED (
	SELECT is_administrator, is_disabled, policy FROM users WHERE id = $1
), flags AS MATERIALIZED (
	SELECT
		(NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1))
			AND NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1))
			AND EXISTS(SELECT 1 FROM items p WHERE p.id = $2 AND p.library_id = $2 AND p.type = 'CollectionFolder' AND p.is_folder AND ` + database.CatalogPathVisibleSQL("p") + `)
			AND NOT EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'Episode' LIMIT 1)
			AND NOT EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'Audio' LIMIT 1)
			AND NOT EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'Video' LIMIT 1)
			AND NOT EXISTS(SELECT 1 FROM items l WHERE l.library_id = $2 AND l.type = 'MusicVideo' LIMIT 1)) AS can_fast,
		` + runtimeCatalogEpochExprSQL + ` AS cat_epoch,
		(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot())) AS clean_snap
)
SELECT
	a.is_administrator, a.is_disabled, a.policy,
	f.can_fast, f.cat_epoch, f.clean_snap,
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
	WHERE f.can_fast
		AND NOT a.is_disabled
		AND i.library_id = $2
		AND i.type = 'Movie'
		AND NOT i.is_folder
		AND ` + database.CatalogPathVisibleSQL("i") + `
	ORDER BY i.created_at DESC, i.id ASC
	LIMIT $3
) p ON true`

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

func latestSingleMoviesFastPathEligible(query Query, preferences []LatestPreferences) bool {
	if query.ApplicationCredentialID != "" || query.ParentID == "" || query.ParentID == collectionLibraryID {
		return false
	}
	if len(preferences) == 1 && len(preferences[0].ExcludedLibraryIDs) > 0 {
		return false
	}
	if query.StartIndex != 0 || query.Limit <= 0 || query.Limit > latestMoviesSnapshotCap {
		return false
	}
	if !query.Projection.Browse || !query.Projection.EntitiesDisabled || !query.Projection.MarkersDisabled || !query.Projection.SubtitlesDisabled || query.Projection.MediaSummaryOnly {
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
	if len(query.IncludeItemTypes) > 0 {
		hasMovie := false
		for _, kind := range query.IncludeItemTypes {
			if kind == "Movie" {
				hasMovie = true
			}
		}
		if !hasMovie {
			return false
		}
	}
	return true
}

func (s *Store) tryQueryLatestSingleQuery(ctx context.Context, query Query, preferences []LatestPreferences) ([]LatestItem, bool, error) {
	if s == nil || s.pool == nil || !latestSingleMoviesFastPathEligible(query, preferences) {
		return nil, false, nil
	}

	// Fast path 1: catalog_epoch-verified cached movie list + live users/metadata-state/user_item_data check.
	if snap, ok := s.latestShapeCache.get(query.ParentID); ok && snap != nil && snap.catalogEpoch > 0 {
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
				if query.IsPlayed != nil {
					if *query.IsPlayed != ud.Played {
						continue
					}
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
			// User played more movies than cached in the top-64 window; fall through to full SQL.
			return nil, false, nil
		}
		s.latestShapeCache.delete(query.ParentID)
	}

	// Fast path 2 (cold/reprobe): single-statement probe fetching top 65 movies to
	// serve this request and populate latestShapeCache when clean.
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
		administrator, disabled, canFast, cleanSnap, hasItem bool
		policyRaw                                            []byte
		catEpoch, metaRev                                    int64
		access                                               libraryAccess
		allItems                                             []Item
		allMetaRevs                                          []int64
		allUDs                                               []UserData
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
			&canFast, &catEpoch, &cleanSnap, &hasItem,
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
			if !canFast || !access.hasUnrestrictedContentPolicy() {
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
		s.latestShapeCache.observeOrPromote(beforeObserved, catEpoch, cleanSnap, query.ParentID, &latestMoviesSnapshot{
			complete:      complete,
			ids:           snapIDs,
			metaRevisions: snapRevs,
			items:         snapItems,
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
