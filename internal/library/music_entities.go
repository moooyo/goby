package library

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
)

// musicEntityQuerySQL produces the same authorized entity set for navigation
// counts, lists and detail reads. Favorite filters belong to entity user state;
// all other item filters constrain the associated music source catalog.
func musicEntityQuerySQL(query Query, access libraryAccess, parentLibraryID, family string) (string, []any, error) {
	kind, credit, owner := "MusicArtist", "association.credit_group=1 AND association.credit_type='Artist'", "i.id"
	switch family {
	case "artists":
	case "allartists":
		credit = "((association.credit_group=1 AND association.credit_type='Artist') OR (association.credit_group=2 AND association.credit_type='AlbumArtist'))"
	case "albumartists":
		credit, owner = "association.credit_group=2 AND association.credit_type='AlbumArtist'", effectiveMusicAlbumArtistItemSQL
	case "genres":
		kind, credit = "Genre", "association.credit_group=0"
	default:
		return "", nil, ErrInvalidInput
	}
	search, favorite, favoriteOrLikes := query.SearchTerm, query.IsFavorite, query.IsFavoriteOrLikes
	starts, from, before := query.NameStartsWith, query.NameStartsWithOrGreater, query.NameLessThan
	if len(search) > 1024 || !utf8.ValidString(search) || strings.ContainsRune(search, '\x00') || (favorite != nil || favoriteOrLikes != nil) && query.UserID == "" {
		return "", nil, ErrInvalidInput
	}
	query.SearchTerm, query.IsFavorite, query.Recursive = "", nil, true
	query.IsFavoriteOrLikes = nil
	query.NameStartsWith, query.NameStartsWithOrGreater, query.NameLessThan = "", "", ""
	prefix, itemFilter, args := itemQuerySQL(query, access, parentLibraryID)
	itemFilter += " AND i.type IN ('Audio','MusicAlbum','MusicVideo')"
	args = append(args, kind)
	entityConditions := []string{fmt.Sprintf("entity.kind=$%d", len(args))}
	if search != "" {
		if grams := searchHintNGrams(search); len(grams) != 0 {
			args = append(args, grams)
			entityConditions = append(entityConditions, fmt.Sprintf("goby_search_grams(entity.name) @> $%d::text[]", len(args)))
		}
		args = append(args, "%"+escapeLikeLiteral(search)+"%")
		entityConditions = append(entityConditions, fmt.Sprintf("entity.name ILIKE $%d ESCAPE E'\\\\'", len(args)))
	}
	if starts != "" {
		args = append(args, escapeLikeLiteral(starts)+"%")
		entityConditions = append(entityConditions, fmt.Sprintf("entity.name ILIKE $%d ESCAPE E'\\\\'", len(args)))
	}
	for _, bound := range []struct{ value, operator string }{{from, ">="}, {before, "<"}} {
		if bound.value != "" {
			args = append(args, bound.value)
			entityConditions = append(entityConditions, fmt.Sprintf("lower(entity.name) %s lower($%d::text)", bound.operator, len(args)))
		}
	}
	if favorite != nil {
		args = append(args, query.UserID)
		condition := fmt.Sprintf(`EXISTS (SELECT 1 FROM entity_user_data music_state
			WHERE music_state.user_id=$%d AND music_state.entity_id=entity.id AND music_state.is_favorite)`, len(args))
		if !*favorite {
			condition = "NOT " + condition
		}
		entityConditions = append(entityConditions, condition)
	}
	if favoriteOrLikes != nil {
		args = append(args, query.UserID)
		condition := fmt.Sprintf(`EXISTS(SELECT 1 FROM entity_user_data music_state
			WHERE music_state.user_id=$%d AND music_state.entity_id=entity.id AND (music_state.is_favorite OR music_state.likes IS TRUE))`, len(args))
		if !*favoriteOrLikes {
			condition = "NOT " + condition
		}
		entityConditions = append(entityConditions, condition)
	}
	entityFilter := strings.Join(entityConditions, " AND ")
	if prefix == "" {
		prefix = "WITH "
	} else {
		prefix = strings.TrimSpace(prefix) + ", "
	}
	if query.Projection.EntitySourceCountsDisabled {
		if family == "albumartists" {
			// Semi-join for AlbumArtists: check direct AlbumArtist credit on a
			// matching item first (hitting immediately on MusicAlbum rows), then
			// check inherited AlbumArtist from a visible MusicAlbum folder via
			// direct parent_id lookup before falling back to recursive ancestors
			// only when the album contains child folders.
			prefix += `eligible_entities AS (
				SELECT entity.id,entity.name,entity.kind,0::bigint AS item_count
				FROM catalog_entities entity
				WHERE ` + entityFilter + ` AND (
					EXISTS (
						SELECT 1 FROM item_entities association
						JOIN items i ON i.id=association.item_id
						WHERE association.entity_id=entity.id AND ` + credit + ` AND ` + itemFilter + `
					) OR EXISTS (
						SELECT 1 FROM item_entities association
						JOIN items alb ON alb.id=association.item_id
						WHERE association.entity_id=entity.id AND ` + credit + `
							AND alb.type='MusicAlbum' AND alb.is_folder AND ` + access.ordinarySQL("alb") + `
							AND (
								EXISTS (
									SELECT 1 FROM items i
									WHERE i.parent_id=alb.id AND i.library_id=alb.library_id
										AND i.type IN ('Audio','MusicVideo') AND ` + itemFilter + `
										AND NOT EXISTS (SELECT 1 FROM item_entities own_aa
											JOIN catalog_entities own_e ON own_e.id=own_aa.entity_id
											WHERE own_aa.item_id=i.id AND own_e.kind='MusicArtist'
												AND own_aa.credit_group=2 AND own_aa.credit_type='AlbumArtist')
								) OR (
									EXISTS (SELECT 1 FROM items sub WHERE sub.parent_id=alb.id AND sub.is_folder)
									AND EXISTS (
										SELECT 1 FROM items i
										WHERE i.library_id=alb.library_id AND i.type IN ('Audio','MusicVideo')
											AND ` + itemFilter + `
											AND NOT EXISTS (SELECT 1 FROM item_entities own_aa
												JOIN catalog_entities own_e ON own_e.id=own_aa.entity_id
												WHERE own_aa.item_id=i.id AND own_e.kind='MusicArtist'
													AND own_aa.credit_group=2 AND own_aa.credit_type='AlbumArtist')
											AND ` + access.scopeSQL(physicalMusicAlbumIDSQL) + `=alb.id
									)
								)
							)
					)
				)
			) `
		} else {
			prefix += `eligible_entities AS (
				SELECT entity.id,entity.name,entity.kind,0::bigint AS item_count
				FROM catalog_entities entity
				WHERE ` + entityFilter + ` AND EXISTS (
					SELECT 1 FROM item_entities association
					JOIN items i ON i.id=association.item_id
					WHERE association.entity_id=entity.id AND ` + credit + ` AND ` + itemFilter + `
				)
			) `
		}
	} else {
		prefix += `eligible_entities AS (
			SELECT entity.id,entity.name,entity.kind,` + entitySourceCountSQL(query.Projection) + ` AS item_count
			FROM items i JOIN item_entities association ON association.item_id=` + access.scopeSQL(owner) + `
			JOIN catalog_entities entity ON entity.id=association.entity_id
			WHERE ` + itemFilter + ` AND ` + credit + ` AND ` + entityFilter + ` GROUP BY entity.id,entity.name,entity.kind
		) `
	}
	return prefix, args, nil
}

func normalizeMusicEntityQuery(query Query) (Query, error) {
	query.Recursive = true
	query, err := normalizeItemQuery(query)
	if err != nil {
		return Query{}, err
	}
	if query.SortBy != "Name" && query.SortBy != "SortName" {
		return Query{}, ErrInvalidInput
	}
	return query, nil
}

func (s *Store) ListMusicEntities(ctx context.Context, family string, query Query) (EntityResult, error) {
	return s.listMusicEntities(ctx, family, query, nil, false)
}

// CountMusicEntities retains the list's validation, source membership, and
// authorization while omitting the result page and all entity attachments.
// A zero Query.Limit continues to use the default page size in ListMusicEntities.
func (s *Store) CountMusicEntities(ctx context.Context, family string, query Query) (EntityResult, error) {
	return s.listMusicEntities(ctx, family, query, nil, true)
}

// QueryMusicMetadataEntities revalidates the native administrator in the same
// snapshot as source membership, counts, images and independent entity state.
func (s *Store) QueryMusicMetadataEntities(ctx context.Context, actor identity.Principal, family string, query Query) (EntityResult, error) {
	query.UserID, query.ApplicationCredentialID = actor.User.ID, ""
	return s.listMusicEntities(ctx, family, query, &actor, false)
}

func (s *Store) listMusicEntities(ctx context.Context, family string, query Query, actor *identity.Principal, countOnly bool) (EntityResult, error) {
	query, err := normalizeMusicEntityQuery(query)
	if err != nil {
		return EntityResult{}, err
	}
	var tx pgx.Tx
	var access libraryAccess
	if actor == nil {
		tx, access, err = s.beginSubjectRead(ctx, Subject{UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID})
	} else {
		tx, err = s.beginMetadataRead(ctx, *actor)
		access = libraryAccess{all: true, administrator: true, userID: actor.User.ID}
	}
	if err != nil {
		return EntityResult{}, err
	}
	defer rollback(tx)
	parent, err := readOrdinaryQueryParent(ctx, tx, query.ParentID, access)
	if err != nil {
		return EntityResult{}, err
	}
	population := query
	if countOnly {
		population.Projection.EntitySourceCountsDisabled = true
	}
	prefix, args, err := musicEntityQuerySQL(population, access, parent, family)
	if err != nil {
		return EntityResult{}, err
	}
	cacheQuery := usePoolCachedStatement(s.pool) && access.hasShareablePolicySQL() && queryHasCacheableShape(query)
	result := EntityResult{Items: []Entity{}}
	if countOnly {
		if err := txQueryRowCached(ctx, tx, cacheQuery, prefix+"SELECT count(*) FROM eligible_entities", args...).Scan(&result.TotalRecordCount); err != nil {
			return EntityResult{}, fmt.Errorf("count music entities: %w", err)
		}
	} else {
		countArgLen := len(args)
		args = append(args, query.Limit, query.StartIndex)
		rows, err := txQueryCached(ctx, tx, cacheQuery, prefix+`SELECT id,name,kind,item_count,count(*) OVER () AS total_count FROM eligible_entities
			ORDER BY lower(name) `+query.SortOrder+`,id `+query.SortOrder+fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args)), args...)
		if err != nil {
			return EntityResult{}, fmt.Errorf("list music entities: %w", err)
		}
		for rows.Next() {
			var entity Entity
			var totalCount int
			if err := rows.Scan(&entity.ID, &entity.Name, &entity.Type, &entity.Count, &totalCount); err != nil {
				rows.Close()
				return EntityResult{}, fmt.Errorf("read music entity: %w", err)
			}
			result.TotalRecordCount = totalCount
			result.Items = append(result.Items, entity)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return EntityResult{}, fmt.Errorf("finish music entities: %w", err)
		}
		if len(result.Items) == 0 && query.StartIndex > 0 {
			if err := txQueryRowCached(ctx, tx, cacheQuery, prefix+"SELECT count(*) FROM eligible_entities", args[:countArgLen]...).Scan(&result.TotalRecordCount); err != nil {
				return EntityResult{}, fmt.Errorf("count music entities: %w", err)
			}
		}
		subject := Subject{UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID, Actor: actor}
		if err := populateEntityProjections(ctx, tx, subject, access, result.Items, query.Projection); err != nil {
			return EntityResult{}, err
		}
	}
	if actor != nil {
		if err := authorizeMetadataActor(ctx, tx, *actor); err != nil {
			return EntityResult{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return EntityResult{}, fmt.Errorf("complete music entity read: %w", err)
	}
	return result, nil
}

func (s *Store) GetMusicEntityFor(ctx context.Context, subject Subject, family, name string, projections ...QueryProjection) (Entity, error) {
	if strings.TrimSpace(name) == "" || len(name) > 1024 || !utf8.ValidString(name) || strings.ContainsRune(name, '\x00') {
		return Entity{}, ErrInvalidInput
	}
	projection := QueryProjection{}
	if len(projections) != 0 {
		projection = projections[0]
	}
	query, err := normalizeMusicEntityQuery(Query{UserID: subject.UserID, ApplicationCredentialID: subject.ApplicationCredentialID, Projection: projection})
	if err != nil {
		return Entity{}, err
	}
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return Entity{}, err
	}
	defer rollback(tx)
	// The standard artist name-detail route also resolves an artist whose only
	// surviving credit is AlbumArtist. It still requires a visible music item.
	if family == "artists" {
		family = "allartists"
	}
	prefix, args, err := musicEntityQuerySQL(query, access, "", family)
	if err != nil {
		return Entity{}, err
	}
	args = append(args, name)
	entity, err := scanEntity(tx.QueryRow(ctx, prefix+`SELECT id,name,kind,item_count FROM eligible_entities
		WHERE lower(btrim(name))=lower(btrim($`+fmt.Sprint(len(args))+`::text))`, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return Entity{}, ErrNotFound
	}
	if err != nil {
		return Entity{}, fmt.Errorf("read music entity by name: %w", err)
	}
	entities := []Entity{entity}
	if err := populateEntityProjections(ctx, tx, subject, access, entities, projection); err != nil {
		return Entity{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Entity{}, fmt.Errorf("complete music entity detail: %w", err)
	}
	return entities[0], nil
}
