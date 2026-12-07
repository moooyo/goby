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

// EntityRef carries the numeric identifier used by genre, tag, and studio item
// projections. Orphaned entity records retain their IDs but are never browsable.
type EntityRef struct {
	ID   int64
	Name string
}

// PersonRef describes an item credit. A person's stable wire ID is decimal text,
// while role, type, and ordering belong to this item association.
type PersonRef struct {
	ID, Name, Role, Type string
	SortOrder            *int
}

type ItemEntities struct {
	Genres, Tags, Studios []EntityRef
	Artists, AlbumArtists []EntityRef
	People                []PersonRef
}

type Entity struct {
	ID         int64
	Name, Type string
	Count      int
	Images     []Image
	UserData   *UserData
}

type EntityResult struct {
	Items            []Entity
	TotalRecordCount int
}

// Music roles use a bounded key component; legacy free-form credit text alone
// must never be interpreted as a newly indexed music relationship.
const validEntityAssociationSQL = `(entity.kind <> 'MusicArtist' OR
	(association.credit_group = 1 AND association.credit_type = 'Artist') OR
	(association.credit_group = 2 AND association.credit_type = 'AlbumArtist'))`

// ListEntities returns unique entities with distinct authorized source counts by default.
// SearchTerm searches entity names; other item filters scope the source catalog.
func (s *Store) ListEntities(ctx context.Context, kind string, query Query) (EntityResult, error) {
	return s.listEntities(ctx, kind, query, nil, false)
}

// CountEntities applies the list's validation, authorization, and filters but
// returns an empty Items slice without reading a page or its attachments.
// ListEntities retains its default page size when Query.Limit is zero.
func (s *Store) CountEntities(ctx context.Context, kind string, query Query) (EntityResult, error) {
	return s.listEntities(ctx, kind, query, nil, true)
}

// QueryArtworkEntities retains the native administrator credential while
// selecting entity membership, images and preferences in one catalog snapshot.
func (s *Store) QueryArtworkEntities(ctx context.Context, actor identity.Principal, kind string, query Query) (EntityResult, error) {
	query.UserID, query.ApplicationCredentialID = actor.User.ID, ""
	return s.listEntities(ctx, kind, query, &actor, false)
}

func (s *Store) listEntities(ctx context.Context, kind string, query Query, actor *identity.Principal, countOnly bool) (EntityResult, error) {
	kind, err := normalizeEntityKind(kind)
	if err != nil {
		return EntityResult{}, err
	}
	searchTerm := query.SearchTerm
	favorite := query.IsFavorite
	favoriteOrLikes := query.IsFavoriteOrLikes
	query.IsFavorite = nil
	query.IsFavoriteOrLikes = nil
	if len(searchTerm) > 1024 || !utf8.ValidString(searchTerm) || strings.ContainsRune(searchTerm, '\x00') || (favorite != nil || favoriteOrLikes != nil) && query.UserID == "" {
		return EntityResult{}, ErrInvalidInput
	}
	query.SearchTerm = ""
	query.Recursive = true
	query, err = normalizeItemQuery(query)
	if err != nil {
		return EntityResult{}, err
	}
	if query.SortBy != "Name" && query.SortBy != "SortName" {
		return EntityResult{}, ErrInvalidInput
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
	parentLibraryID, err := readOrdinaryQueryParent(ctx, tx, query.ParentID, access)
	if err != nil {
		return EntityResult{}, err
	}
	prefix, itemFilter, args := itemQuerySQL(query, access, parentLibraryID)
	args = append(args, kind)
	entityConditions := []string{fmt.Sprintf("entity.kind = $%d", len(args))}
	if favorite != nil {
		if query.UserID == "" {
			return EntityResult{}, ErrInvalidInput
		}
		args = append(args, query.UserID)
		predicate := fmt.Sprintf(`EXISTS (SELECT 1 FROM entity_user_data entity_state WHERE entity_state.user_id=$%d AND entity_state.entity_id=entity.id AND entity_state.is_favorite)`, len(args))
		if !*favorite {
			predicate = "NOT " + predicate
		}
		entityConditions = append(entityConditions, predicate)
	}
	if favoriteOrLikes != nil {
		args = append(args, query.UserID)
		predicate := fmt.Sprintf(`EXISTS (SELECT 1 FROM entity_user_data entity_state WHERE entity_state.user_id=$%d
			AND entity_state.entity_id=entity.id AND (entity_state.is_favorite OR entity_state.likes IS TRUE))`, len(args))
		if !*favoriteOrLikes {
			predicate = "NOT " + predicate
		}
		entityConditions = append(entityConditions, predicate)
	}
	if searchTerm != "" {
		if grams := searchHintNGrams(searchTerm); len(grams) != 0 {
			args = append(args, grams)
			entityConditions = append(entityConditions, fmt.Sprintf("goby_search_grams(entity.name) @> $%d::text[]", len(args)))
		}
		args = append(args, "%"+escapeLikeLiteral(searchTerm)+"%")
		entityConditions = append(entityConditions, fmt.Sprintf("entity.name ILIKE $%d ESCAPE E'\\\\'", len(args)))
	}
	entityFilter := strings.Join(entityConditions, " AND ")
	if prefix == "" {
		prefix = "WITH "
	} else {
		prefix = strings.TrimSpace(prefix) + ", "
	}
	projection := query.Projection
	if countOnly {
		projection.EntitySourceCountsDisabled = true
	}
	if projection.EntitySourceCountsDisabled {
		// Semi-join lets PostgreSQL stop on the first matching visible item per
		// entity instead of materializing and grouping every (item, entity) pair.
		prefix += `eligible_entities AS (
			SELECT entity.id, entity.name, entity.kind, 0::bigint AS item_count
			FROM catalog_entities entity
			WHERE ` + entityFilter + ` AND EXISTS (
				SELECT 1 FROM item_entities association
				JOIN items i ON i.id = association.item_id
				WHERE association.entity_id = entity.id AND ` + validEntityAssociationSQL + ` AND ` + itemFilter + `
			)
		) `
	} else {
		prefix += `eligible_entities AS (
			SELECT entity.id, entity.name, entity.kind, ` + entitySourceCountSQL(projection) + ` AS item_count
			FROM items i JOIN item_entities association ON association.item_id = i.id
			JOIN catalog_entities entity ON entity.id = association.entity_id
			WHERE ` + itemFilter + ` AND ` + entityFilter + ` AND ` + validEntityAssociationSQL + ` GROUP BY entity.id, entity.name, entity.kind
		) `
	}
	cacheQuery := usePoolCachedStatement(s.pool) && access.hasShareablePolicySQL() && queryHasCacheableShape(query)
	result := EntityResult{Items: make([]Entity, 0)}
	if countOnly {
		if err := txQueryRowCached(ctx, tx, cacheQuery, prefix+"SELECT count(*) FROM eligible_entities", args...).Scan(&result.TotalRecordCount); err != nil {
			return EntityResult{}, fmt.Errorf("count visible catalog entities: %w", err)
		}
	} else {
		countArgLen := len(args)
		args = append(args, query.Limit, query.StartIndex)
		statement := prefix + `SELECT id, name, kind, item_count, count(*) OVER () AS total_count FROM eligible_entities
			ORDER BY lower(name) ` + query.SortOrder + ", id " + query.SortOrder + fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args))
		rows, err := txQueryCached(ctx, tx, cacheQuery, statement, args...)
		if err != nil {
			return EntityResult{}, fmt.Errorf("list visible catalog entities: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var entity Entity
			var totalCount int
			if err := rows.Scan(&entity.ID, &entity.Name, &entity.Type, &entity.Count, &totalCount); err != nil {
				return EntityResult{}, fmt.Errorf("read visible catalog entity: %w", err)
			}
			result.TotalRecordCount = totalCount
			result.Items = append(result.Items, entity)
		}
		if err := rows.Err(); err != nil {
			return EntityResult{}, fmt.Errorf("read visible catalog entities: %w", err)
		}
		rows.Close()
		if len(result.Items) == 0 && query.StartIndex > 0 {
			if err := txQueryRowCached(ctx, tx, cacheQuery, prefix+"SELECT count(*) FROM eligible_entities", args[:countArgLen]...).Scan(&result.TotalRecordCount); err != nil {
				return EntityResult{}, fmt.Errorf("count visible catalog entities: %w", err)
			}
		}
		if err := s.populateEntityProjections(ctx, tx, Subject{UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID}, access, result.Items, query.Projection); err != nil {
			return EntityResult{}, err
		}
	}
	if actor != nil {
		if err := authorizeMetadataActor(ctx, tx, *actor); err != nil {
			return EntityResult{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return EntityResult{}, fmt.Errorf("complete entity listing: %w", err)
	}
	return result, nil
}

// GetEntity resolves a kind and normalized name without exposing orphaned or
// unauthorized records. Case normalization is performed by PostgreSQL.
func (s *Store) GetEntity(ctx context.Context, userID, kind, name string) (Entity, error) {
	return s.GetEntityFor(ctx, Subject{UserID: userID}, kind, name)
}

// GetEntityFor resolves an associated entity within the subject's catalog scope.
func (s *Store) GetEntityFor(ctx context.Context, subject Subject, kind, name string, projections ...QueryProjection) (Entity, error) {
	kind, err := normalizeEntityKind(kind)
	if err != nil {
		return Entity{}, err
	}
	if strings.TrimSpace(name) == "" || !utf8.ValidString(name) || strings.ContainsRune(name, '\x00') {
		return Entity{}, ErrInvalidInput
	}
	projection := QueryProjection{}
	if len(projections) != 0 {
		projection = projections[0]
	}
	return s.getEntity(ctx, subject, projection, `entity.kind = $3 AND entity.normalized_hash = sha256(convert_to(lower(btrim($4::text)), 'UTF8'))
		AND entity.normalized_name = lower(btrim($4::text))`, kind, name)
}

func (s *Store) GetEntityByID(ctx context.Context, userID string, id int64) (Entity, error) {
	return s.GetEntityByIDFor(ctx, Subject{UserID: userID}, id)
}

// GetEntityByIDFor does not expose orphaned catalog entities.
func (s *Store) GetEntityByIDFor(ctx context.Context, subject Subject, id int64, projections ...QueryProjection) (Entity, error) {
	if id <= 0 {
		return Entity{}, ErrInvalidInput
	}
	projection := QueryProjection{}
	if len(projections) != 0 {
		projection = projections[0]
	}
	return s.getEntity(ctx, subject, projection, "entity.id = $3", id)
}

func (s *Store) getEntity(ctx context.Context, subject Subject, projection QueryProjection, condition string, values ...any) (Entity, error) {
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return Entity{}, err
	}
	defer rollback(tx)
	args := append([]any{access.all, access.folders}, values...)
	entity, err := scanEntity(tx.QueryRow(ctx, `SELECT entity.id, entity.name, entity.kind, `+entitySourceCountSQL(projection)+`
		FROM catalog_entities entity JOIN item_entities association ON association.entity_id = entity.id
		JOIN items i ON i.id = association.item_id
		WHERE ($1::boolean OR i.library_id = ANY($2::text[])) AND i.type <> 'CollectionFolder'
		AND `+access.ordinarySQL("i")+` AND `+validEntityAssociationSQL+` AND `+condition+` GROUP BY entity.id, entity.name, entity.kind`, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return Entity{}, ErrNotFound
	}
	if err != nil {
		return Entity{}, fmt.Errorf("get visible catalog entity: %w", err)
	}
	projected := []Entity{entity}
	if err := s.populateEntityProjections(ctx, tx, subject, access, projected, projection); err != nil {
		return Entity{}, err
	}
	entity = projected[0]
	if err := tx.Commit(ctx); err != nil {
		return Entity{}, fmt.Errorf("complete entity read: %w", err)
	}
	return entity, nil
}

func scanEntity(row rowScanner) (Entity, error) {
	var entity Entity
	err := row.Scan(&entity.ID, &entity.Name, &entity.Type, &entity.Count)
	return entity, err
}

func normalizeEntityKind(kind string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "genre", "genres":
		return "Genre", nil
	case "tag", "tags":
		return "Tag", nil
	case "studio", "studios":
		return "Studio", nil
	case "person", "persons":
		return "Person", nil
	default:
		return "", ErrInvalidInput
	}
}
