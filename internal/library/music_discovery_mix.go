package library

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
)

// MusicMixSeed keeps catalog item identities separate from numeric entities.
// Item is the compatibility dispatch route: an existing item reserves its ID,
// even when hidden; only absent items may resolve to a music artist or genre.
type MusicMixSeed struct {
	Kind string
	ID   string
	Name string
}

type InstantMixQuery struct {
	Query
	ExcludeArtistIds []int64
	ExplicitSort     bool
}

type resolvedMusicMixSeed struct {
	kind, itemID string
	entityID     int64
}

func normalizeMusicMixSeed(seed MusicMixSeed) (MusicMixSeed, error) {
	if seed.Kind == "GenreName" {
		if seed.ID != "" || len(seed.Name) > 1024 || strings.TrimSpace(seed.Name) == "" || !utf8.ValidString(seed.Name) || strings.IndexFunc(seed.Name, unicode.IsControl) >= 0 {
			return MusicMixSeed{}, ErrInvalidInput
		}
		return seed, nil
	}
	if seed.Name != "" || seed.ID == "" || len(seed.ID) > 256 || strings.TrimSpace(seed.ID) != seed.ID || !utf8.ValidString(seed.ID) || strings.IndexFunc(seed.ID, unicode.IsControl) >= 0 {
		return MusicMixSeed{}, ErrInvalidInput
	}
	switch seed.Kind {
	case "Item", "Song", "Album", "Playlist":
	case "Artist", "Genre":
		id, err := strconv.ParseInt(seed.ID, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != seed.ID {
			return MusicMixSeed{}, ErrInvalidInput
		}
	default:
		return MusicMixSeed{}, ErrInvalidInput
	}
	return seed, nil
}

// QueryInstantMix creates a stateless queue from the current authorized music
// catalog. Metadata weights, deterministic ties and unrelated fallback are a
// Goby policy, not a reconstruction of another server's private algorithm.
// It never creates playback sessions or changes played/favorite history.
func (s *Store) QueryInstantMix(ctx context.Context, seed MusicMixSeed, query InstantMixQuery) (ItemResult, error) {
	seed, err := normalizeMusicMixSeed(seed)
	if err != nil || len(query.ExcludeArtistIds) > 1024 {
		return ItemResult{}, ErrInvalidInput
	}
	for _, id := range query.ExcludeArtistIds {
		if id <= 0 {
			return ItemResult{}, ErrInvalidInput
		}
	}
	limit := query.Limit
	if query.ParentID == "" {
		query.Recursive = true
	}
	query.Query, err = normalizeItemQuery(query.Query)
	if err != nil {
		return ItemResult{}, err
	}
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
		return ItemResult{}, err
	}
	defer rollback(tx)
	cacheStmt := usePoolCachedStatement(s.pool)
	resolved, err := resolveMusicMixSeed(ctx, tx, access, subject, seed, cacheStmt)
	if err != nil {
		return ItemResult{}, err
	}
	if !access.canPlay {
		return ItemResult{}, ErrForbidden
	}
	parent, err := readOrdinaryQueryParent(ctx, tx, query.ParentID, access)
	if err != nil {
		return ItemResult{}, err
	}
	musicAccess := access
	if len(query.ListItemIds) == 0 {
		musicAccess = access.withoutCollections()
	}
	cacheQuery := cacheStmt && musicAccess.hasShareableParameterizedPolicySQL() && queryHasCacheableShape(query.Query) && len(query.ExcludeArtistIds) == 0
	result := ItemResult{Items: []Item{}}
	if query.Limit == 0 {
		prefix, args := instantMixRelationSQL(resolved, query, musicAccess, parent)
		if err := txQueryRowCached(ctx, tx, cacheQuery, prefix+"SELECT count(*) FROM mix_candidates", args...).Scan(&result.TotalRecordCount); err != nil {
			return ItemResult{}, fmt.Errorf("count instant mix: %w", err)
		}
	} else {
		fastDone := false
		if hasEpoch && instantMixCanUseSnapshot(query, access) {
			snap, ok, snapErr := s.loadMusicCatalogSnapshot(ctx, tx, access, catalogEpoch)
			if snapErr != nil {
				return ItemResult{}, snapErr
			}
			if ok {
				result, err = s.queryInstantMixFromSnapshot(ctx, tx, snap, resolved, query, musicAccess, cacheStmt)
				if err != nil {
					return ItemResult{}, err
				}
				fastDone = true
			}
		}
		if !fastDone && !query.ExplicitSort && len(query.ExcludeArtistIds) == 0 && len(query.ListItemIds) == 0 {
			var hasActiveOps bool
			var rootPairs []string
			if err := txQueryRowCached(ctx, tx, cacheStmt, `SELECT
				EXISTS(SELECT 1 FROM media_operations WHERE publication_phase IN ('prepared','catalog_committed') LIMIT 1),
				COALESCE((SELECT array_agg(id || chr(31) || library_id) FROM library_roots), ARRAY[]::text[])`).Scan(&hasActiveOps, &rootPairs); err != nil {
				return ItemResult{}, fmt.Errorf("read instant mix catalog flags: %w", err)
			}
			fastSQL, fastArgs := instantMixFastPageSQL(resolved, query, musicAccess, parent, hasActiveOps, rootPairs)
			rows, err := txQueryCached(ctx, tx, cacheQuery, fastSQL, fastArgs...)
			if err != nil {
				return ItemResult{}, fmt.Errorf("query instant mix fast: %w", err)
			}
			for rows.Next() {
				var totalCount int
				item, err := scanItem(rows, &totalCount)
				if err != nil {
					rows.Close()
					return ItemResult{}, fmt.Errorf("read instant mix: %w", err)
				}
				result.TotalRecordCount = totalCount
				item.CanPlay = true
				result.Items = append(result.Items, item)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return ItemResult{}, fmt.Errorf("finish instant mix rows: %w", err)
			}
			if len(result.Items) == query.Limit || (len(result.Items) > 0 && query.StartIndex+len(result.Items) >= result.TotalRecordCount) {
				fastDone = true
			} else {
				result.Items = result.Items[:0]
				result.TotalRecordCount = 0
			}
		}
		if !fastDone {
			prefix, args := instantMixRelationSQL(resolved, query, musicAccess, parent)
			countArgLen := len(args)
			order := "ranked.score DESC, lower(i.sort_name), i.id"
			if query.ExplicitSort {
				userParameter := 0
				if itemSortUsesUserData(query.SortBy) {
					args = append(args, query.UserID)
					userParameter = len(args)
				}
				order = musicAccess.scopeSQL(itemOrderSQL(query.Query, userParameter))
			}
			args = append(args, query.Limit, query.StartIndex)
			prefixPage := prefix + `, mix_page AS MATERIALIZED (
				SELECT i.id, count(*) OVER () AS total_count, row_number() OVER (ORDER BY ` + order + `) AS ordinal
				FROM mix_scores ranked JOIN items i ON i.id=ranked.id
				ORDER BY ordinal` + fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args)) + ") "
			rows, err := txQueryCached(ctx, tx, cacheQuery, prefixPage+`SELECT `+musicAccess.scopeSQL(withFastMusicAlbumColumn(itemQueryColumns(query.Query)))+`, page.total_count FROM mix_page page JOIN items i ON i.id=page.id ORDER BY page.ordinal`, args...)
			if err != nil {
				return ItemResult{}, fmt.Errorf("query instant mix: %w", err)
			}
			for rows.Next() {
				var totalCount int
				item, err := scanItem(rows, &totalCount)
				if err != nil {
					rows.Close()
					return ItemResult{}, fmt.Errorf("read instant mix: %w", err)
				}
				result.TotalRecordCount = totalCount
				item.CanPlay = true
				result.Items = append(result.Items, item)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return ItemResult{}, fmt.Errorf("finish instant mix rows: %w", err)
			}
			if len(result.Items) == 0 && query.StartIndex > 0 {
				if err := txQueryRowCached(ctx, tx, cacheQuery, prefix+"SELECT count(*) FROM mix_candidates", args[:countArgLen]...).Scan(&result.TotalRecordCount); err != nil {
					return ItemResult{}, fmt.Errorf("count instant mix: %w", err)
				}
			}
		}
	}
	if !query.Projection.UserDataDisabled {
		if err := attachUserDataCached(ctx, tx, cacheStmt, query.UserID, result.Items, access); err != nil {
			return ItemResult{}, err
		}
	}
	if err := attachCatalogSubtitles(ctx, tx, cacheStmt, result.Items); err != nil {
		return ItemResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ItemResult{}, fmt.Errorf("complete instant mix: %w", err)
	}
	return result, nil
}

func resolveMusicMixSeed(ctx context.Context, tx pgx.Tx, access libraryAccess, subject Subject, seed MusicMixSeed, cacheStmt bool) (resolvedMusicMixSeed, error) {
	if seed.Kind == "Artist" || seed.Kind == "Genre" || seed.Kind == "GenreName" {
		return resolveMusicMixEntity(ctx, tx, access, subject, seed, cacheStmt)
	}
	var args []any
	var policyParams *policySQLParameters
	if access.hasShareableParameterizedPolicySQL() && !access.administrator && !access.noCollections {
		policyParams = &policySQLParameters{}
	}
	ordinary := access.ordinarySQLWithParameters("i", policyParams)
	if policyParams != nil {
		args = append(args, policyParams.arguments...)
	}
	args = append(args, seed.ID)
	idParam := fmt.Sprintf("$%d", len(args))
	var kind string
	var folder, visible bool
	err := txQueryRowCached(ctx, tx, cacheStmt && access.hasShareableParameterizedPolicySQL(), `SELECT i.type,i.is_folder,`+ordinary+` FROM items i WHERE i.id=`+idParam, args...).Scan(&kind, &folder, &visible)
	if errors.Is(err, pgx.ErrNoRows) {
		if seed.Kind == "Item" {
			id, parseErr := strconv.ParseInt(seed.ID, 10, 64)
			if parseErr == nil && id > 0 && strconv.FormatInt(id, 10) == seed.ID {
				return resolveMusicMixEntity(ctx, tx, access, subject, MusicMixSeed{Kind: "Entity", ID: seed.ID}, cacheStmt)
			}
		}
		return resolvedMusicMixSeed{}, ErrNotFound
	}
	if err != nil {
		return resolvedMusicMixSeed{}, fmt.Errorf("authorize instant mix item: %w", err)
	}
	if !visible {
		return resolvedMusicMixSeed{}, ErrNotFound
	}
	resolved := resolvedMusicMixSeed{itemID: seed.ID}
	switch {
	case kind == "Audio" && !folder && (seed.Kind == "Item" || seed.Kind == "Song"):
		resolved.kind = "Song"
	case kind == "MusicAlbum" && folder && (seed.Kind == "Item" || seed.Kind == "Album"):
		resolved.kind = "Album"
	case kind == PlaylistKind && (seed.Kind == "Item" || seed.Kind == "Playlist"):
		if _, err := readCollection(ctx, tx, access, seed.ID, PlaylistKind, false); err != nil {
			return resolvedMusicMixSeed{}, err
		}
		resolved.kind = "Playlist"
	default:
		return resolvedMusicMixSeed{}, ErrNotFound
	}
	return resolved, nil
}

func resolveMusicMixEntity(ctx context.Context, tx pgx.Tx, access libraryAccess, subject Subject, seed MusicMixSeed, cacheStmt bool) (resolvedMusicMixSeed, error) {
	family, kind := "allartists", "Artist"
	if seed.Kind == "Genre" || seed.Kind == "GenreName" {
		family, kind = "genres", "Genre"
	} else if seed.Kind == "Entity" {
		var storedKind string
		err := tx.QueryRow(ctx, `SELECT kind FROM catalog_entities WHERE id=$1::bigint`, seed.ID).Scan(&storedKind)
		if errors.Is(err, pgx.ErrNoRows) {
			return resolvedMusicMixSeed{}, ErrNotFound
		}
		if err != nil {
			return resolvedMusicMixSeed{}, fmt.Errorf("resolve instant mix entity kind: %w", err)
		}
		switch storedKind {
		case "MusicArtist":
		case "Genre":
			family, kind = "genres", "Genre"
		default:
			return resolvedMusicMixSeed{}, ErrNotFound
		}
	}
	musicAccess := access.withoutCollections()
	query := Query{
		UserID: subject.UserID, ApplicationCredentialID: subject.ApplicationCredentialID, Recursive: true,
		Projection: QueryProjection{EntitySourceCountsDisabled: true},
	}
	prefix, args, err := musicEntityQuerySQL(query, musicAccess, "", family)
	if err != nil {
		return resolvedMusicMixSeed{}, err
	}
	predicate := "id=$%d::bigint"
	value := seed.ID
	if seed.Kind == "GenreName" {
		predicate, value = "lower(btrim(name))=lower(btrim($%d::text))", seed.Name
	}
	args = append(args, value)
	var id int64
	err = txQueryRowCached(ctx, tx, cacheStmt && musicAccess.hasShareablePolicySQL(), prefix+"SELECT id FROM eligible_entities WHERE "+fmt.Sprintf(predicate, len(args)), args...).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return resolvedMusicMixSeed{}, ErrNotFound
	}
	if err != nil {
		return resolvedMusicMixSeed{}, fmt.Errorf("authorize instant mix entity: %w", err)
	}
	return resolvedMusicMixSeed{kind: kind, entityID: id}, nil
}

func fastMusicMixPlayableSQL(alias, flagsAlias, rootsAlias string) string {
	return alias + `.type='Audio' AND NOT ` + alias + `.is_folder` +
		` AND ` + alias + `.media->>'ProbeVersion'=` + policySQLString(strconv.Itoa(media.CurrentProbeVersion)) +
		` AND (` + alias + `.media->'FileChangeTimeNs')>'0'::jsonb AND (` + alias + `.media->'FileChangeTimeNs')<'false'::jsonb` +
		` AND (` + alias + `.media->'DurationTicks')>'0'::jsonb AND (` + alias + `.media->'DurationTicks')<'false'::jsonb` +
		` AND ` + alias + `.file_identity<>'' AND ` + alias + `.file_size>0 AND ` + alias + `.modified_at IS NOT NULL` +
		` AND ` + alias + `.modified_at>'0001-01-01 00:00:00+00'::timestamptz AND ` + alias + `.path<>'' AND ` + alias + `.relative_path<>''` +
		` AND (` + alias + `.root_id || chr(31) || ` + alias + `.library_id) = ANY(` + rootsAlias + `.pairs)` +
		` AND (` + alias + `.media->>'Size'=` + alias + `.file_size::text OR COALESCE(jsonb_typeof(` + alias + `.media->'Size'),'')<>'number' OR (` + alias + `.media->'Size')<='0'::jsonb OR (` + alias + `.media->'Size')=to_jsonb(` + alias + `.file_size))` +
		` AND ` + alias + `.media->'Streams' @> '[{"CodecType":"audio"}]'::jsonb` +
		` AND (NOT ` + flagsAlias + `.has_active_ops OR NOT EXISTS(SELECT 1 FROM media_operations publication WHERE publication.source_item_id=` + alias + `.id AND publication.publication_phase IN ('prepared','catalog_committed')))`
}

func fastMusicMixPlayableParamSQL(alias, rootPairsExpr string, hasActiveOps bool) string {
	sql := alias + `.type='Audio' AND NOT ` + alias + `.is_folder` +
		` AND ` + alias + `.media->>'ProbeVersion'=` + policySQLString(strconv.Itoa(media.CurrentProbeVersion)) +
		` AND (` + alias + `.media->'FileChangeTimeNs')>'0'::jsonb AND (` + alias + `.media->'FileChangeTimeNs')<'false'::jsonb` +
		` AND (` + alias + `.media->'DurationTicks')>'0'::jsonb AND (` + alias + `.media->'DurationTicks')<'false'::jsonb` +
		` AND ` + alias + `.file_identity<>'' AND ` + alias + `.file_size>0 AND ` + alias + `.modified_at IS NOT NULL` +
		` AND ` + alias + `.modified_at>'0001-01-01 00:00:00+00'::timestamptz AND ` + alias + `.path<>'' AND ` + alias + `.relative_path<>''` +
		` AND (` + alias + `.root_id || chr(31) || ` + alias + `.library_id) = ANY(` + rootPairsExpr + `)` +
		` AND (` + alias + `.media->>'Size'=` + alias + `.file_size::text OR COALESCE(jsonb_typeof(` + alias + `.media->'Size'),'')<>'number' OR (` + alias + `.media->'Size')<='0'::jsonb OR (` + alias + `.media->'Size')=to_jsonb(` + alias + `.file_size))` +
		` AND ` + alias + `.media->'Streams' @> '[{"CodecType":"audio"}]'::jsonb`
	if hasActiveOps {
		sql += ` AND NOT EXISTS(SELECT 1 FROM media_operations publication WHERE publication.source_item_id=` + alias + `.id AND publication.publication_phase IN ('prepared','catalog_committed'))`
	}
	return sql
}

// instantMixFastPageSQL performs ONE scan of playable audio candidates (shared
// by both TotalRecordCount and top-K ranking) while scoring only positive-score
// tracks (seed tracks, tracks in seed albums, and tracks sharing a seed entity).
// Callers fall back to instantMixRelationSQL whenever nested album subfolders
// exist on a relevant album or the requested page spills into zero-score rows.
func instantMixFastPageSQL(seed resolvedMusicMixSeed, query InstantMixQuery, access libraryAccess, parent string, hasActiveOps bool, rootPairs []string) (string, []any) {
	prefix, filter, args := itemQuerySQL(query.Query, access, parent)
	if prefix == "" {
		prefix = "WITH "
	} else {
		prefix = strings.TrimSpace(prefix) + ", "
	}
	var seedParam int
	if seed.kind == "Artist" || seed.kind == "Genre" {
		args = append(args, seed.entityID)
		seedParam = len(args)
	} else {
		args = append(args, seed.itemID)
		seedParam = len(args)
	}
	args = append(args, rootPairs, query.Limit, query.StartIndex)
	itemParam, entityParam := seedParam, seedParam
	rootsParam, limitParam, offsetParam := len(args)-2, len(args)-1, len(args)
	rootsExpr := fmt.Sprintf("$%d::text[]", rootsParam)
	playable := fastMusicMixPlayableParamSQL("i", rootsExpr, hasActiveOps)
	ordinaryI := access.ordinarySQL("i")
	ordinaryP := access.ordinarySQL("p")
	prefix += `mix_seed_tracks AS MATERIALIZED (`
	switch seed.kind {
	case "Song":
		prefix += fmt.Sprintf(`
		SELECT i.id, p.id AS album_id
		FROM items i
		LEFT JOIN items p ON p.id=i.parent_id AND p.library_id=i.library_id AND p.id<>i.id
			AND p.type='MusicAlbum' AND p.is_folder AND `+ordinaryP+`
		WHERE i.id=$%d::text AND (p.id IS NOT NULL OR i.parent_id IS NULL OR NOT EXISTS(
			SELECT 1 FROM items fp WHERE fp.id=i.parent_id AND fp.library_id=i.library_id AND fp.type NOT IN ('CollectionFolder') AND fp.is_folder
		)) AND `+ordinaryI+` AND `+playable, itemParam)
	case "Album":
		prefix += fmt.Sprintf(`
		SELECT i.id, p.id AS album_id
		FROM items p
		JOIN items i ON i.parent_id=p.id AND i.library_id=p.library_id AND i.id<>p.id
		WHERE p.id=$%d::text AND p.type='MusicAlbum' AND p.is_folder AND `+ordinaryP+`
			AND NOT EXISTS(SELECT 1 FROM items sub WHERE sub.parent_id=p.id AND sub.library_id=p.library_id AND sub.is_folder)
			AND `+ordinaryI+` AND `+playable, itemParam)
	case "Playlist":
		prefix += fmt.Sprintf(`
		SELECT DISTINCT i.id, p.id AS album_id
		FROM media_collection_entries membership
		JOIN items i ON i.id=membership.item_id
		LEFT JOIN items p ON p.id=i.parent_id AND p.library_id=i.library_id AND p.id<>i.id
			AND p.type='MusicAlbum' AND p.is_folder AND `+ordinaryP+`
		WHERE membership.collection_id=$%d::text AND `+ordinaryI+` AND `+playable+`
			AND (p.id IS NOT NULL OR i.parent_id IS NULL OR NOT EXISTS(
				SELECT 1 FROM items fp WHERE fp.id=i.parent_id AND fp.library_id=i.library_id AND fp.type NOT IN ('CollectionFolder') AND fp.is_folder
			))`, itemParam)
	case "Artist":
		prefix += fmt.Sprintf(`
		SELECT DISTINCT i.id, p.id AS album_id
		FROM (
			SELECT a.item_id
			FROM item_entities a
			WHERE a.entity_id=$%d::bigint AND ((a.credit_group=1 AND a.credit_type='Artist') OR (a.credit_group=2 AND a.credit_type='AlbumArtist'))
			UNION
			SELECT child.id AS item_id
			FROM item_entities a
			JOIN items alb ON alb.id=a.item_id AND alb.type='MusicAlbum' AND alb.is_folder AND `+access.ordinarySQL("alb")+`
			JOIN items child ON child.parent_id=alb.id AND child.library_id=alb.library_id AND child.id<>alb.id AND child.type='Audio' AND NOT child.is_folder
			WHERE a.entity_id=$%d::bigint AND a.credit_group=2 AND a.credit_type='AlbumArtist'
				AND NOT EXISTS(SELECT 1 FROM items sub WHERE sub.parent_id=alb.id AND sub.library_id=alb.library_id AND sub.is_folder)
				AND NOT EXISTS(
					SELECT 1 FROM item_entities own_aa JOIN catalog_entities own_e ON own_e.id=own_aa.entity_id
					WHERE own_aa.item_id=child.id AND own_e.kind='MusicArtist' AND own_aa.credit_group=2 AND own_aa.credit_type='AlbumArtist')
		) matched
		JOIN items i ON i.id=matched.item_id
		LEFT JOIN items p ON p.id=i.parent_id AND p.library_id=i.library_id AND p.id<>i.id
			AND p.type='MusicAlbum' AND p.is_folder AND `+ordinaryP+`
		WHERE `+ordinaryI+` AND `+playable+`
			AND NOT EXISTS(
				SELECT 1 FROM item_entities a
				JOIN items alb ON alb.id=a.item_id AND alb.type='MusicAlbum' AND alb.is_folder
				WHERE a.entity_id=$%d::bigint AND a.credit_group=2 AND a.credit_type='AlbumArtist'
					AND EXISTS(SELECT 1 FROM items sub WHERE sub.parent_id=alb.id AND sub.library_id=alb.library_id AND sub.is_folder)
			)`, entityParam, entityParam, entityParam)
	case "Genre":
		prefix += fmt.Sprintf(`
		SELECT DISTINCT i.id, p.id AS album_id
		FROM item_entities a
		JOIN items i ON i.id=a.item_id
		LEFT JOIN items p ON p.id=i.parent_id AND p.library_id=i.library_id AND p.id<>i.id
			AND p.type='MusicAlbum' AND p.is_folder AND `+ordinaryP+`
		WHERE a.entity_id=$%d::bigint AND a.credit_group=0 AND a.credit_type=''
			AND `+ordinaryI+` AND `+playable, entityParam)
	}
	prefix += `
	), mix_seed_albums AS MATERIALIZED (
		SELECT DISTINCT album_id FROM mix_seed_tracks WHERE album_id IS NOT NULL
	), mix_seed_items AS MATERIALIZED (
		SELECT id, album_id, false AS is_album FROM mix_seed_tracks`
	if seed.kind == "Album" {
		prefix += fmt.Sprintf(` UNION SELECT $%d::text, $%d::text, true`, itemParam, itemParam)
	}
	prefix += `
	), mix_seed_entities AS MATERIALIZED (
		SELECT entity.id AS entity_id, entity.kind
		FROM mix_seed_items seed
		JOIN item_entities association ON association.item_id=seed.id
		JOIN catalog_entities entity ON entity.id=association.entity_id
		WHERE ` + similarOrdinaryCreditSQL + ` OR ` + similarArtistCreditSQL + `
		UNION
		SELECT entity.id AS entity_id, entity.kind
		FROM mix_seed_items seed
		JOIN item_entities association ON association.item_id = CASE
			WHEN seed.is_album THEN seed.id
			WHEN EXISTS(SELECT 1 FROM item_entities own_aa JOIN catalog_entities own_e ON own_e.id=own_aa.entity_id
				WHERE own_aa.item_id=seed.id AND own_e.kind='MusicArtist' AND own_aa.credit_group=2 AND own_aa.credit_type='AlbumArtist') THEN seed.id
			ELSE seed.album_id
		END
		JOIN catalog_entities entity ON entity.id=association.entity_id
		WHERE ` + similarAlbumArtistCreditSQL + `
	), mix_artist_albums AS MATERIALIZED (
		SELECT DISTINCT alb.id AS album_id, alb.library_id, seed.entity_id
		FROM mix_seed_entities seed
		JOIN item_entities association ON association.entity_id=seed.entity_id
			AND association.credit_group=2 AND association.credit_type='AlbumArtist'
		JOIN items alb ON alb.id=association.item_id AND alb.type='MusicAlbum' AND alb.is_folder AND ` + access.ordinarySQL("alb") + `
		WHERE seed.kind='MusicArtist'
	), mix_has_subfolders AS MATERIALIZED (
		SELECT EXISTS(
			SELECT 1 FROM (
				SELECT album_id FROM mix_seed_albums
				UNION
				SELECT album_id FROM mix_artist_albums
			) a
			JOIN items sub ON sub.parent_id=a.album_id AND sub.is_folder
			LIMIT 1
		) AS has_sub
	), mix_playable AS MATERIALIZED (
		SELECT i.id, i.sort_name
		FROM items i
		CROSS JOIN mix_has_subfolders msf
		WHERE NOT msf.has_sub AND EXISTS(SELECT 1 FROM mix_seed_tracks) AND ` + playable + ` AND ` + filter + `
	), mix_matching_credits AS (
		SELECT association.item_id, seed.entity_id, seed.kind
		FROM mix_seed_entities seed
		JOIN item_entities association ON association.entity_id=seed.entity_id
		WHERE (association.credit_group=0 AND seed.kind IN ('Genre','Tag','Studio') AND association.credit_type='')
			OR (seed.kind='MusicArtist' AND association.credit_group=1 AND association.credit_type='Artist')
			OR (seed.kind='MusicArtist' AND association.credit_group=2 AND association.credit_type='AlbumArtist')
		UNION
		SELECT child.id AS item_id, ma.entity_id, 'MusicArtist'::text AS kind
		FROM mix_artist_albums ma
		JOIN items child ON child.parent_id=ma.album_id AND child.library_id=ma.library_id AND child.id<>ma.album_id AND child.type='Audio' AND NOT child.is_folder
		WHERE NOT EXISTS(
			SELECT 1 FROM item_entities own_aa JOIN catalog_entities own_e ON own_e.id=own_aa.entity_id
			WHERE own_aa.item_id=child.id AND own_e.kind='MusicArtist' AND own_aa.credit_group=2 AND own_aa.credit_type='AlbumArtist')
	), mix_positive_raw AS (
		SELECT item_id, sum(points) AS score
		FROM (
			SELECT id AS item_id, 16 AS points FROM mix_seed_tracks
			UNION ALL
			SELECT i.id AS item_id, 8 AS points
			FROM mix_seed_albums sa
			JOIN items alb ON alb.id=sa.album_id
			JOIN items i ON i.parent_id=alb.id AND i.library_id=alb.library_id AND i.id<>alb.id AND i.type='Audio' AND NOT i.is_folder
			UNION ALL
			SELECT credit.item_id, CASE credit.kind WHEN 'MusicArtist' THEN 4 WHEN 'Genre' THEN 2 ELSE 1 END AS points
			FROM mix_matching_credits credit
		) scored
		GROUP BY item_id
	), mix_page AS MATERIALIZED (
		SELECT ordered_page.id, row_number() OVER () AS ordinal
		FROM (
			SELECT p.id
			FROM mix_positive_raw ranked
			JOIN mix_playable p ON p.id=ranked.item_id
			ORDER BY ranked.score DESC, lower(p.sort_name), p.id
			` + fmt.Sprintf("LIMIT $%d OFFSET $%d", limitParam, offsetParam) + `
		) ordered_page
	), mix_total AS MATERIALIZED (
		SELECT count(*) AS total_count FROM mix_playable
	) SELECT ` + access.scopeSQL(withFastMusicAlbumColumn(itemQueryColumns(query.Query))) + `, total.total_count
	FROM mix_page page
	CROSS JOIN mix_total total
	JOIN items i ON i.id=page.id
	ORDER BY page.ordinal`
	return prefix, args
}

func musicMixPlayableSQL(alias string) string {
	return alias + `.type='Audio' AND NOT ` + alias + `.is_folder AND ` + alias + `.media->>'ProbeVersion'=` + policySQLString(strconv.Itoa(media.CurrentProbeVersion)) +
		` AND ` + navigationNumberSQL(alias+".media", "FileChangeTimeNs") + `>0 AND ` + navigationNumberSQL(alias+".media", "DurationTicks") + `>0
		AND ` + alias + `.file_identity<>'' AND ` + alias + `.file_size>0 AND ` + alias + `.modified_at IS NOT NULL
		AND ` + alias + `.modified_at>'0001-01-01 00:00:00+00'::timestamptz AND ` + alias + `.path<>'' AND ` + alias + `.relative_path<>''
		AND EXISTS(SELECT 1 FROM library_roots mix_root WHERE mix_root.id=` + alias + `.root_id AND mix_root.library_id=` + alias + `.library_id)
		AND (COALESCE(` + navigationNumberSQL(alias+".media", "Size") + `,0)<=0 OR ` + navigationNumberSQL(alias+".media", "Size") + `=` + alias + `.file_size)
		AND EXISTS(SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(` + alias + `.media->'Streams')='array' THEN ` + alias + `.media->'Streams' ELSE '[]'::jsonb END) stream WHERE stream->>'CodecType'='audio')
		AND NOT EXISTS(SELECT 1 FROM media_operations publication WHERE publication.source_item_id=` + alias + `.id AND publication.publication_phase IN ('prepared','catalog_committed'))`
}

func instantMixRelationSQL(seed resolvedMusicMixSeed, query InstantMixQuery, access libraryAccess, parent string) (string, []any) {
	prefix, filter, args := itemQuerySQL(query.Query, access, parent)
	if prefix == "" {
		prefix = "WITH "
	} else {
		prefix = strings.TrimSpace(prefix) + ", "
	}
	args = append(args, seed.itemID, seed.entityID)
	itemParameter, entityParameter := len(args)-1, len(args)
	prefix += fmt.Sprintf(`mix_input AS (SELECT $%d::text AS item_id,$%d::bigint AS entity_id), mix_flags AS MATERIALIZED (
		SELECT
			EXISTS(SELECT 1 FROM media_operations publication WHERE publication.publication_phase IN ('prepared','catalog_committed') LIMIT 1) AS has_active_ops,
			EXISTS(SELECT 1 FROM item_entities oa JOIN items ai ON ai.id=oa.item_id WHERE ai.type IN ('Audio','MusicVideo') AND oa.credit_group=2 AND oa.credit_type='AlbumArtist' LIMIT 1) AS has_track_album_artists
	), mix_roots AS MATERIALIZED (
		SELECT COALESCE(array_agg(id || chr(31) || library_id), ARRAY[]::text[]) AS pairs FROM library_roots
	), `, itemParameter, entityParameter)
	playableSQL := fastMusicMixPlayableSQL("i", "mf", "mr")
	artistOwnerFromAlbum := strings.ReplaceAll(effectiveMusicAlbumArtistItemSQL, physicalMusicAlbumIDSQL, "i.album_id")
	// For Song/Album/Playlist seeds without artist exclusions, compute the seed's
	// own entities first and only fetch candidate credits matching those seed
	// entities instead of materializing all credits across the entire music catalog.
	if (seed.kind == "Song" || seed.kind == "Album" || seed.kind == "Playlist") && len(query.ExcludeArtistIds) == 0 {
		scopeTypes := "i.type IN ('Audio','MusicAlbum','MusicVideo')"
		if seed.kind == "Song" || seed.kind == "Playlist" {
			scopeTypes = "i.type='Audio' AND NOT i.is_folder"
		}
		prefix += `mix_scope_albums AS MATERIALIZED (
			SELECT i.id,i.type,
			CASE WHEN i.type='MusicAlbum' AND i.is_folder THEN i.id
				WHEN p.id IS NOT NULL THEN p.id
				WHEN i.type IN ('Audio','MusicVideo') THEN (` + access.scopeSQL(itemAlbumAncestorsSQL) + `
					SELECT id FROM album_ancestors WHERE type='MusicAlbum' AND is_folder ORDER BY depth LIMIT 1)
			END AS album_id,
			(` + playableSQL + `) AS playable,
			mf.has_track_album_artists
			FROM items i
			CROSS JOIN mix_flags mf
			CROSS JOIN mix_roots mr
			LEFT JOIN items p ON p.id=i.parent_id AND p.library_id=i.library_id AND p.id<>i.id
				AND p.type='MusicAlbum' AND p.is_folder AND ` + access.ordinarySQL("p") + `
			WHERE ` + scopeTypes + ` AND ` + access.ordinarySQL("i") + `
		), mix_scope AS MATERIALIZED (
			SELECT i.id,i.type,i.album_id,
				CASE WHEN i.type='MusicAlbum' THEN i.id
					WHEN NOT i.has_track_album_artists THEN i.album_id
					ELSE ` + artistOwnerFromAlbum + `
				END AS album_artist_item_id,
				i.playable
			FROM mix_scope_albums i
		), mix_seed_tracks AS MATERIALIZED (
			SELECT scope.id FROM mix_scope scope WHERE scope.playable AND `
		switch seed.kind {
		case "Song":
			prefix += fmt.Sprintf("scope.id=$%d::text", itemParameter)
		case "Album":
			prefix += fmt.Sprintf("scope.album_id=$%d::text", itemParameter)
		case "Playlist":
			prefix += fmt.Sprintf(`EXISTS(SELECT 1 FROM media_collection_entries membership WHERE membership.collection_id=$%d::text AND membership.item_id=scope.id)`, itemParameter)
		}
		prefix += `
		), mix_seed_items AS MATERIALIZED (
			SELECT id FROM mix_seed_tracks`
		if seed.kind == "Album" {
			prefix += fmt.Sprintf(" UNION SELECT $%d::text", itemParameter)
		}
		prefix += `
		), mix_seed_entities AS MATERIALIZED (
			SELECT DISTINCT entity.id AS entity_id,entity.kind
			FROM mix_seed_items seed
			JOIN item_entities association ON association.item_id=seed.id
			JOIN catalog_entities entity ON entity.id=association.entity_id
			WHERE ` + similarOrdinaryCreditSQL + ` OR ` + similarArtistCreditSQL + `
			UNION
			SELECT DISTINCT entity.id AS entity_id,entity.kind
			FROM mix_seed_items seed
			JOIN mix_scope scope ON scope.id=seed.id
			JOIN item_entities association ON association.item_id=scope.album_artist_item_id
			JOIN catalog_entities entity ON entity.id=association.entity_id
			WHERE ` + similarAlbumArtistCreditSQL + `
		), mix_seed_albums AS MATERIALIZED (
			SELECT DISTINCT scope.album_id FROM mix_scope scope JOIN mix_seed_tracks seed ON seed.id=scope.id WHERE scope.album_id IS NOT NULL
		), mix_candidates AS MATERIALIZED (
			SELECT i.id FROM items i JOIN mix_scope scope ON scope.id=i.id WHERE scope.playable AND ` + filter + ` AND EXISTS(SELECT 1 FROM mix_seed_tracks)
		), mix_matching_credits AS (
			SELECT DISTINCT scope.id AS item_id,seed.entity_id,seed.kind
			FROM mix_seed_entities seed
			JOIN item_entities association ON association.entity_id=seed.entity_id
			JOIN mix_scope scope ON scope.id=association.item_id
			WHERE (association.credit_group=0 AND seed.kind IN ('Genre','Tag','Studio') AND association.credit_type='')
				OR (seed.kind='MusicArtist' AND association.credit_group=1 AND association.credit_type='Artist')
			UNION
			SELECT DISTINCT scope.id AS item_id,seed.entity_id,seed.kind
			FROM mix_seed_entities seed
			JOIN item_entities association ON association.entity_id=seed.entity_id
			JOIN mix_scope scope ON scope.album_artist_item_id=association.item_id
			WHERE seed.kind='MusicArtist' AND association.credit_group=2 AND association.credit_type='AlbumArtist'
		), mix_credit_scores AS (
			SELECT credit.item_id,sum(CASE credit.kind WHEN 'MusicArtist' THEN 4 WHEN 'Genre' THEN 2 ELSE 1 END) AS score
			FROM mix_matching_credits credit
			GROUP BY credit.item_id
		), mix_scores AS (
			SELECT candidate.id,
			CASE WHEN EXISTS(SELECT 1 FROM mix_seed_tracks seed WHERE seed.id=candidate.id) THEN 16 ELSE 0 END
			+ CASE WHEN EXISTS(SELECT 1 FROM mix_seed_albums album WHERE album.album_id=scope.album_id) THEN 8 ELSE 0 END
			+ COALESCE(credit.score,0) AS score
			FROM mix_candidates candidate JOIN mix_scope scope ON scope.id=candidate.id
			LEFT JOIN mix_credit_scores credit ON credit.item_id=candidate.id
		) `
		return prefix, args
	}
	prefix += `mix_scope_albums AS MATERIALIZED (
		SELECT i.id,i.type,
		CASE WHEN i.type='MusicAlbum' AND i.is_folder THEN i.id
			WHEN p.id IS NOT NULL THEN p.id
			WHEN i.type IN ('Audio','MusicVideo') THEN (` + access.scopeSQL(itemAlbumAncestorsSQL) + `
				SELECT id FROM album_ancestors WHERE type='MusicAlbum' AND is_folder ORDER BY depth LIMIT 1)
		END AS album_id,
		(` + playableSQL + `) AS playable,
		mf.has_track_album_artists
		FROM items i
		CROSS JOIN mix_flags mf
		CROSS JOIN mix_roots mr
		LEFT JOIN items p ON p.id=i.parent_id AND p.library_id=i.library_id AND p.id<>i.id
			AND p.type='MusicAlbum' AND p.is_folder AND ` + access.ordinarySQL("p") + `
		WHERE i.type IN ('Audio','MusicAlbum','MusicVideo') AND ` + access.ordinarySQL("i") + `
	), mix_scope AS MATERIALIZED (
		SELECT i.id,i.type,i.album_id,
			CASE WHEN i.type='MusicAlbum' THEN i.id
				WHEN NOT i.has_track_album_artists THEN i.album_id
				ELSE ` + artistOwnerFromAlbum + `
			END AS album_artist_item_id,
			i.playable
		FROM mix_scope_albums i
	), mix_credits AS MATERIALIZED (
		SELECT DISTINCT scope.id AS item_id,entity.id AS entity_id,entity.kind FROM mix_scope scope
		JOIN item_entities association ON association.item_id=scope.id JOIN catalog_entities entity ON entity.id=association.entity_id
		WHERE ` + similarOrdinaryCreditSQL + ` OR ` + similarArtistCreditSQL + `
		UNION SELECT scope.id,entity.id,entity.kind FROM mix_scope scope
		JOIN item_entities association ON association.item_id=scope.album_artist_item_id JOIN catalog_entities entity ON entity.id=association.entity_id
		WHERE ` + similarAlbumArtistCreditSQL + `
	), mix_seed_tracks AS MATERIALIZED (
		SELECT scope.id FROM mix_scope scope WHERE scope.playable AND `
	switch seed.kind {
	case "Song":
		prefix += fmt.Sprintf("scope.id=$%d::text", itemParameter)
	case "Album":
		prefix += fmt.Sprintf("scope.album_id=$%d::text", itemParameter)
	case "Playlist":
		prefix += fmt.Sprintf(`EXISTS(SELECT 1 FROM media_collection_entries membership WHERE membership.collection_id=$%d::text AND membership.item_id=scope.id)`, itemParameter)
	case "Artist", "Genre":
		prefix += fmt.Sprintf(`EXISTS(SELECT 1 FROM mix_credits credit WHERE credit.item_id=scope.id AND credit.entity_id=$%d::bigint)`, entityParameter)
	}
	prefix += `
	), mix_seed_items AS (
		SELECT id FROM mix_seed_tracks`
	if seed.kind == "Album" {
		prefix += fmt.Sprintf(" UNION SELECT $%d::text", itemParameter)
	}
	prefix += `
	), mix_seed_entities AS MATERIALIZED (
		SELECT DISTINCT credit.entity_id,credit.kind FROM mix_credits credit JOIN mix_seed_items seed ON seed.id=credit.item_id
	), mix_seed_albums AS MATERIALIZED (
		SELECT DISTINCT scope.album_id FROM mix_scope scope JOIN mix_seed_tracks seed ON seed.id=scope.id WHERE scope.album_id IS NOT NULL
	), mix_candidates AS MATERIALIZED (
		SELECT i.id FROM items i JOIN mix_scope scope ON scope.id=i.id WHERE scope.playable AND ` + filter + ` AND EXISTS(SELECT 1 FROM mix_seed_tracks)`
	if len(query.ExcludeArtistIds) != 0 {
		args = append(args, query.ExcludeArtistIds)
		prefix += fmt.Sprintf(` AND NOT EXISTS(SELECT 1 FROM mix_credits credit WHERE credit.item_id=i.id AND credit.kind='MusicArtist' AND credit.entity_id=ANY($%d::bigint[]))`, len(args))
	}
	prefix += `
	), mix_credit_scores AS (
		SELECT credit.item_id,sum(CASE credit.kind WHEN 'MusicArtist' THEN 4 WHEN 'Genre' THEN 2 ELSE 1 END) AS score
		FROM mix_credits credit JOIN mix_seed_entities seed ON seed.entity_id=credit.entity_id AND seed.kind=credit.kind
		GROUP BY credit.item_id
	), mix_scores AS (
		SELECT candidate.id,
		CASE WHEN EXISTS(SELECT 1 FROM mix_seed_tracks seed WHERE seed.id=candidate.id) THEN 16 ELSE 0 END
		+ CASE WHEN EXISTS(SELECT 1 FROM mix_seed_albums album WHERE album.album_id=scope.album_id) THEN 8 ELSE 0 END
		+ COALESCE(credit.score,0) AS score
		FROM mix_candidates candidate JOIN mix_scope scope ON scope.id=candidate.id
		LEFT JOIN mix_credit_scores credit ON credit.item_id=candidate.id
	) `
	return prefix, args
}
