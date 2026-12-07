package library

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// QuerySimilarArtists uses Goby's local metadata model: an artist's profile is
// the distinct Genre, Tag, and Studio entities on authorized music credited to
// its own Artist or effective AlbumArtist role. Each shared feature scores once;
// at least one shared feature is required. This does not infer provider or
// popularity relationships, and an empty profile has no unrelated fallback.
func (s *Store) QuerySimilarArtists(ctx context.Context, seedID string, query SimilarQuery) (EntityResult, error) {
	seed, err := strconv.ParseInt(seedID, 10, 64)
	if err != nil || seed <= 0 || strconv.FormatInt(seed, 10) != seedID || len(query.ExcludeArtistIds) > 1024 {
		return EntityResult{}, ErrInvalidInput
	}
	for _, id := range query.ExcludeArtistIds {
		if id <= 0 {
			return EntityResult{}, ErrInvalidInput
		}
	}
	limit := query.Limit
	query.Query, err = normalizeMusicEntityQuery(query.Query)
	if err != nil {
		return EntityResult{}, err
	}
	// Similar preserves an explicit zero limit instead of the list default.
	query.Limit = limit
	subject := Subject{UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID}
	var catalogEpoch int64
	var hasEpoch bool
	if s != nil && s.pool != nil {
		if _, epoch, epochErr := s.readRuntimeEpochsLinearizable(ctx); epochErr == nil {
			catalogEpoch, hasEpoch = epoch, true
		}
	}
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return EntityResult{}, err
	}
	defer rollback(tx)
	cacheStmt := usePoolCachedStatement(s.pool)
	directEntities := query.Projection.EntitySourceCountsDisabled && !hasSimilarArtistCandidateFilters(query.Query)
	if hasEpoch && directEntities && access.all && access.hasUnrestrictedContentPolicy() {
		snap, ok, snapErr := s.loadMusicCatalogSnapshot(ctx, tx, access, catalogEpoch)
		if snapErr != nil {
			return EntityResult{}, snapErr
		}
		if ok {
			result, handled, err := s.querySimilarArtistsFromSnapshot(ctx, tx, snap, seed, query, cacheStmt)
			if err != nil {
				return EntityResult{}, err
			}
			if handled {
				if err := populateEntityProjections(ctx, tx, subject, access, result.Items, query.Projection); err != nil {
					return EntityResult{}, err
				}
				if err := tx.Commit(ctx); err != nil {
					return EntityResult{}, fmt.Errorf("complete similar artist query: %w", err)
				}
				return result, nil
			}
		}
	}
	musicAccess := access
	if len(query.ListItemIds) == 0 {
		musicAccess = access.withoutCollections()
	}
	cacheQuery := cacheStmt && musicAccess.hasShareablePolicySQL() && queryHasCacheableShape(query.Query) && len(query.ExcludeArtistIds) == 0
	// Candidate filters must never narrow seed authorization. This baseline
	// membership also excludes orphan entities and stray nonmusic credits.
	seedPrefix, seedArgs, err := musicEntityQuerySQL(Query{
		UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID,
		Projection: QueryProjection{EntitySourceCountsDisabled: true},
	}, musicAccess, "", "allartists")
	if err != nil {
		return EntityResult{}, err
	}
	seedArgs = append(seedArgs, seed)
	var visible, hasAlbumSubfolders bool
	if err := txQueryRowCached(ctx, tx, cacheQuery, seedPrefix+fmt.Sprintf(
		`SELECT EXISTS (SELECT 1 FROM eligible_entities WHERE id = $%d::bigint),
			EXISTS (
				SELECT 1 FROM (SELECT DISTINCT parent_id, library_id FROM items WHERE is_folder AND parent_id IS NOT NULL) sp
				JOIN items alb ON alb.id = sp.parent_id AND alb.library_id = sp.library_id
				WHERE alb.type = 'MusicAlbum' AND alb.is_folder
			)`, len(seedArgs)), seedArgs...).Scan(&visible, &hasAlbumSubfolders); err != nil {
		return EntityResult{}, fmt.Errorf("authorize similar artist seed: %w", err)
	}
	if !visible {
		return EntityResult{}, ErrNotFound
	}
	parent, err := readOrdinaryQueryParent(ctx, tx, query.ParentID, access)
	if err != nil {
		return EntityResult{}, err
	}
	prefix, args, err := similarArtistRelationSQL(seed, query, musicAccess, parent, directEntities, hasAlbumSubfolders)
	if err != nil {
		return EntityResult{}, err
	}
	order := "ranked.score DESC, lower(entity.name), entity.id"
	if query.ExplicitSort {
		order = "lower(entity.name) " + query.SortOrder + ", entity.id " + query.SortOrder
	}
	filter := "ranked.score >= 1"
	if len(query.ExcludeArtistIds) != 0 {
		args = append(args, query.ExcludeArtistIds)
		filter += fmt.Sprintf(" AND NOT (entity.id = ANY($%d::bigint[]))", len(args))
	}
	args = append(args, query.Limit, query.StartIndex)
	entitySource := `SELECT entity.id, entity.name, entity.kind, entity.item_count
		FROM eligible_entities entity JOIN similar_artist_scores ranked ON ranked.id = entity.id`
	if directEntities {
		entitySource = `SELECT entity.id, entity.name, entity.kind, 0::bigint AS item_count
			FROM similar_artist_scores ranked JOIN catalog_entities entity ON entity.id = ranked.id`
	}
	rows, err := txQueryCached(ctx, tx, cacheQuery, prefix+entitySource+`
		WHERE `+filter+` ORDER BY `+order+fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args)), args...)
	if err != nil {
		return EntityResult{}, fmt.Errorf("query similar artists: %w", err)
	}
	result := EntityResult{Items: []Entity{}}
	for rows.Next() {
		entity, err := scanEntity(rows)
		if err != nil {
			rows.Close()
			return EntityResult{}, fmt.Errorf("scan similar artist: %w", err)
		}
		result.Items = append(result.Items, entity)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return EntityResult{}, fmt.Errorf("read similar artists: %w", err)
	}
	if err := populateEntityProjections(ctx, tx, subject, access, result.Items, query.Projection); err != nil {
		return EntityResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return EntityResult{}, fmt.Errorf("complete similar artist query: %w", err)
	}
	result.TotalRecordCount = len(result.Items)
	return result, nil
}

func hasSimilarArtistCandidateFilters(query Query) bool {
	return query.ParentID != "" || query.SearchTerm != "" ||
		query.NameStartsWith != "" || query.NameStartsWithOrGreater != "" || query.NameLessThan != "" ||
		query.IsFavorite != nil || query.IsFavoriteOrLikes != nil ||
		query.IsPlayed != nil || query.Resumable ||
		len(query.Ids) != 0 || len(query.IncludeItemTypes) != 0 || len(query.ExcludeItemTypes) != 0 ||
		len(query.MediaTypes) != 0 || len(query.ListItemIds) != 0 || hasEntityFilters(query) ||
		len(query.Years) != 0 || query.MinCommunityRating != nil ||
		query.MinPremiereDate != nil || query.MaxPremiereDate != nil ||
		query.MinDateCreated != nil || query.MaxDateCreated != nil ||
		len(query.ExcludeItemIds) != 0 || len(query.ExtendedVideoTypes) != 0 ||
		query.HasOverview != nil || query.HasSubtitles != nil ||
		query.IsHD != nil || query.Is4K != nil || query.GobyAggregateVideoFilters != nil ||
		query.ArtistStartsWithOrGreater != "" || query.AlbumArtistStartsWithOrGreater != "" ||
		query.IsMissing != nil || query.IsPlaceHolder != nil || query.IsVirtualUnaired != nil || query.IsUnaired != nil
}

func similarArtistRelationSQL(seedID int64, query SimilarQuery, access libraryAccess, parentLibraryID string, directEntities, hasAlbumSubfolders bool) (string, []any, error) {
	var prefix string
	var args []any
	var err error
	if directEntities {
		if !access.all {
			args = []any{access.all, access.folders}
		}
		prefix = "WITH "
	} else {
		prefix, args, err = musicEntityQuerySQL(query.Query, access, parentLibraryID, "allartists")
		if err != nil {
			return "", nil, err
		}
		prefix = strings.TrimSpace(prefix) + ", "
	}
	args = append(args, seedID)
	seedParameter := len(args)
	libraryFilter := ""
	if !access.all {
		libraryFilter = "AND ($1::boolean OR i.library_id = ANY($2::text[])) "
	}
	// Profiles use all authorized music, independently of the filters that
	// select candidate entities. Resolve ONLY the seed artist's own features
	// first (~50 items -> ~5-8 features), then hash-join matching feature items
	// with a single scan of items and item_entities. Omit recursive nested-album
	// ancestor branches completely whenever no MusicAlbum contains child folders.
	seedParam := "$" + strconv.Itoa(seedParameter) + "::bigint"
	seedItemsSQL := `
		SELECT i.id
		FROM item_entities a
		JOIN items i ON i.id = a.item_id
		WHERE a.entity_id = ` + seedParam + `
			AND ((a.credit_group = 1 AND a.credit_type = 'Artist') OR (a.credit_group = 2 AND a.credit_type = 'AlbumArtist'))
			AND i.type IN ('Audio', 'MusicAlbum', 'MusicVideo') ` + libraryFilter + `AND ` + access.ordinarySQL("i") + `
		UNION
		SELECT i.id
		FROM item_entities a
		JOIN items alb ON alb.id = a.item_id AND alb.type = 'MusicAlbum' AND alb.is_folder AND ` + access.ordinarySQL("alb") + `
		JOIN items i ON i.parent_id = alb.id AND i.library_id = alb.library_id AND i.id <> alb.id
		WHERE a.entity_id = ` + seedParam + ` AND a.credit_group = 2 AND a.credit_type = 'AlbumArtist'
			AND i.type IN ('Audio', 'MusicVideo') ` + libraryFilter + `AND ` + access.ordinarySQL("i") + `
			AND NOT EXISTS (
				SELECT 1 FROM item_entities own_aa JOIN catalog_entities own_e ON own_e.id = own_aa.entity_id
				WHERE own_aa.item_id = i.id AND own_e.kind = 'MusicArtist' AND own_aa.credit_group = 2 AND own_aa.credit_type = 'AlbumArtist')`
	if hasAlbumSubfolders {
		seedItemsSQL += `
		UNION
		SELECT i.id
		FROM item_entities a
		JOIN items alb ON alb.id = a.item_id AND alb.type = 'MusicAlbum' AND alb.is_folder AND ` + access.ordinarySQL("alb") + `
		JOIN items i ON i.library_id = alb.library_id AND i.type IN ('Audio', 'MusicVideo') ` + libraryFilter + `AND ` + access.ordinarySQL("i") + `
		WHERE a.entity_id = ` + seedParam + ` AND a.credit_group = 2 AND a.credit_type = 'AlbumArtist'
			AND EXISTS (SELECT 1 FROM items sub WHERE sub.parent_id = alb.id AND sub.library_id = alb.library_id AND sub.is_folder LIMIT 1)
			AND ` + access.scopeSQL(effectiveMusicAlbumArtistItemSQL) + ` = alb.id`
	}
	inheritedAlbumsSQL := `
		SELECT DISTINCT fi.parent_id AS album_id, fi.feature_id
		FROM similar_feat_items fi
		CROSS JOIN similar_own_aa oa
		JOIN similar_music_albums ma ON ma.album_id = fi.parent_id AND ma.library_id = fi.library_id
		WHERE NOT (fi.type = 'MusicAlbum' AND fi.is_folder)
			AND fi.parent_id <> fi.id
			AND NOT (fi.id = ANY(oa.ids))`
	if hasAlbumSubfolders {
		inheritedAlbumsSQL += `
		UNION
		SELECT DISTINCT album_id, feature_id
		FROM (
			SELECT (` + access.scopeSQL(physicalMusicAlbumIDSQL) + `) AS album_id, fi.feature_id
			FROM similar_feat_items fi
			CROSS JOIN similar_own_aa oa
			JOIN items i ON i.id = fi.id
			LEFT JOIN similar_music_albums ma ON ma.album_id = fi.parent_id AND ma.library_id = fi.library_id
			WHERE NOT (fi.type = 'MusicAlbum' AND fi.is_folder)
				AND fi.parent_id IS NOT NULL AND fi.parent_id <> fi.id
				AND ma.album_id IS NULL
				AND NOT (fi.id = ANY(oa.ids))
		) nested
		WHERE album_id IS NOT NULL`
	}
	prefix += `similar_seed_items AS MATERIALIZED (` + seedItemsSQL + `
	), similar_seed_features AS MATERIALIZED (
		SELECT DISTINCT entity.id AS feature_id
		FROM similar_seed_items seed_item
		JOIN item_entities association ON association.item_id = seed_item.id
		JOIN catalog_entities entity ON entity.id = association.entity_id
		WHERE ` + similarOrdinaryCreditSQL + `
	), similar_feat_items AS MATERIALIZED (
		SELECT i.id, i.parent_id, i.library_id, i.type, i.is_folder, sf.feature_id
		FROM (
			SELECT association.item_id, sf_ent.feature_id
			FROM similar_seed_features sf_ent
			JOIN item_entities association ON association.entity_id = sf_ent.feature_id
			WHERE association.credit_group = 0 AND association.credit_type = ''
		) sf
		JOIN (
			SELECT i.id, i.parent_id, i.library_id, i.type, i.is_folder
			FROM items i
			WHERE i.type IN ('Audio', 'MusicAlbum', 'MusicVideo')
			` + libraryFilter + `AND ` + access.ordinarySQL("i") + `
			OFFSET 0
		) i ON i.id = sf.item_id
	), similar_direct_matches AS MATERIALIZED (
		SELECT fi.id AS item_id, ie.entity_id AS artist_id, ie.credit_group, fi.feature_id
		FROM similar_feat_items fi
		JOIN item_entities ie ON ie.item_id = fi.id
		WHERE (ie.credit_group = 1 AND ie.credit_type = 'Artist')
			OR (ie.credit_group = 2 AND ie.credit_type = 'AlbumArtist')
	), similar_own_aa AS MATERIALIZED (
		SELECT COALESCE(array_agg(DISTINCT dm.item_id), ARRAY[]::text[]) AS ids
		FROM similar_direct_matches dm
		JOIN catalog_entities ce ON ce.id = dm.artist_id AND ce.kind = 'MusicArtist'
		WHERE dm.credit_group = 2
	), similar_music_albums AS MATERIALIZED (
		SELECT p.id AS album_id, p.library_id
		FROM items p
		WHERE p.type = 'MusicAlbum' AND p.is_folder AND ` + access.ordinarySQL("p") + `
	), similar_inherited_album_features AS (` + inheritedAlbumsSQL + `
	), similar_candidate_features AS (
		SELECT dm.artist_id, dm.feature_id
		FROM similar_direct_matches dm
		JOIN catalog_entities ce ON ce.id = dm.artist_id AND ce.kind = 'MusicArtist'
		WHERE dm.artist_id <> ` + seedParam + `
		UNION
		SELECT association.entity_id AS artist_id, af.feature_id
		FROM similar_inherited_album_features af
		JOIN item_entities association ON association.item_id = af.album_id
		JOIN catalog_entities entity ON entity.id = association.entity_id
		WHERE ` + similarAlbumArtistCreditSQL + ` AND association.entity_id <> ` + seedParam + `
	), similar_artist_scores AS (
		SELECT artist_id AS id, count(*) AS score
		FROM similar_candidate_features
		GROUP BY artist_id
	) `
	return prefix, args, nil
}
