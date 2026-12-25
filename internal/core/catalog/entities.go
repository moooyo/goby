package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// EntitySummary describes a normalized entity (person, genre, studio, network, tag).
type EntitySummary struct {
	ID           int64  `json:"id"`
	Kind         string `json:"kind"`
	Name         string `json:"name"`
	ImageBlobKey string `json:"image_blob_key,omitempty"`
	ItemCount    int    `json:"item_count"`
}

// EntityRepository is an optional Repository extension for entity portraits and browse.
type EntityRepository interface {
	GetEntity(ctx context.Context, access UserAccess, entityID int64) (EntitySummary, error)
	ListEntities(ctx context.Context, access UserAccess, kind string, limit, offset int) ([]EntitySummary, int, error)
}

// FilteredEntityRepository extends EntityRepository with SQL-pushed substring and
// prefix filtering on entities (using entities_kind_norm_name_c_idx for prefix scans).
type FilteredEntityRepository interface {
	ListEntitiesFiltered(ctx context.Context, access UserAccess, kind, searchTerm, nameStartsWith string, limit, offset int) ([]EntitySummary, int, error)
}

var (
	_ EntityRepository         = (*PGRepository)(nil)
	_ FilteredEntityRepository = (*PGRepository)(nil)
)

func buildEntityVisibilityConds(access UserAccess, arg func(any) string) ([]string, bool) {
	conds := []string{
		"ci.deleted_at IS NULL",
		"EXISTS (SELECT 1 FROM libraries l WHERE l.id = ci.library_id AND l.deleted_at IS NULL)",
	}
	if !access.AllLibraries {
		if len(access.AllowedLibraries) == 0 {
			return nil, false
		}
		libIDs := slices.Collect(maps.Keys(access.AllowedLibraries))
		slices.Sort(libIDs)
		conds = append(conds, "ci.library_id = ANY("+arg(libIDs)+"::bigint[])")
	}
	if access.MaxParentalRating != nil {
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", arg(*access.MaxParentalRating)))
	}
	if bt := normalizeBlockedTagsLower(access.BlockedTags); len(bt) > 0 {
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", arg(bt)))
	}
	return conds, true
}

func buildGetEntitySQL(access UserAccess, entityID int64) (string, []any, bool) {
	if entityID <= 0 {
		return "", nil, false
	}
	args := []any{entityID}
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	visConds, ok := buildEntityVisibilityConds(access, arg)
	if !ok {
		return "", nil, false
	}
	q := fmt.Sprintf(`
		SELECT e.id, e.kind, e.name, COALESCE(e.image_blob_key, '')
		FROM entities e
		WHERE e.id = $1
		  AND EXISTS (
			SELECT 1
			FROM item_entities ie
			JOIN catalog_items ci ON ci.id = ie.item_id
			WHERE ie.entity_id = e.id AND %s
		  )`, strings.Join(visConds, " AND "))
	return q, args, true
}

// GetEntity resolves a single entity by ID, returning ErrNotFound unless linked
// via item_entities to at least one active catalog_items row visible under access.
func (r *PGRepository) GetEntity(ctx context.Context, access UserAccess, entityID int64) (e EntitySummary, err error) {
	if err = r.ensurePool(); err != nil {
		return e, err
	}
	q, args, ok := buildGetEntitySQL(access, entityID)
	if !ok {
		return e, ErrNotFound
	}
	if err = r.pool.QueryRow(ctx, q, args...).Scan(&e.ID, &e.Kind, &e.Name, &e.ImageBlobKey); errors.Is(err, pgx.ErrNoRows) {
		return e, ErrNotFound
	}
	return e, err
}

func buildListEntitiesFilteredSQL(access UserAccess, kind, searchTerm, nameStartsWith string, limit, offset int) (string, []any, bool) {
	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	conds, ok := buildEntityVisibilityConds(access, arg)
	if !ok {
		return "", nil, false
	}
	if nk := strings.ToLower(strings.TrimSpace(kind)); nk != "" {
		conds = append(conds, "e.kind = "+arg(nk))
	}
	if sw := strings.ToLower(strings.TrimSpace(nameStartsWith)); sw != "" {
		_, prefixCond := buildPrefixRangeCond("e.norm_name", sw, arg)
		conds = append(conds, prefixCond)
	}
	if st := strings.ToLower(strings.TrimSpace(searchTerm)); st != "" {
		stArg := arg(st)
		conds = append(conds, fmt.Sprintf("(strpos(e.norm_name, %s) > 0 OR strpos(lower(e.name), %s) > 0)", stArg, stArg))
	}
	q := fmt.Sprintf(`WITH m AS (
		SELECT e.id, e.kind, e.name, e.norm_name, COALESCE(e.image_blob_key,'') img, COUNT(DISTINCT ie.item_id)::int cnt
		FROM entities e
		JOIN item_entities ie ON ie.entity_id = e.id
		JOIN catalog_items ci ON ci.id = ie.item_id
		WHERE %s
		GROUP BY e.id, e.kind, e.name, e.norm_name, e.image_blob_key
	), c AS (
		SELECT COUNT(*)::int tot FROM m
	), p AS (
		SELECT id, kind, name, norm_name, img, cnt
		FROM m
		ORDER BY norm_name COLLATE "C", id
		LIMIT COALESCE(NULLIF(%s,0),100) OFFSET %s
	)
	SELECT c.tot, COALESCE(p.id,0), COALESCE(p.kind,''), COALESCE(p.name,''), COALESCE(p.img,''), COALESCE(p.cnt,0)
	FROM c LEFT JOIN p ON TRUE
	ORDER BY p.norm_name COLLATE "C" ASC NULLS LAST, p.id ASC NULLS LAST`,
		strings.Join(conds, " AND "), arg(max(limit, 0)), arg(max(offset, 0)),
	)
	return q, args, true
}

// ListEntities returns paginated entities of kind linked to items visible under access.
func (r *PGRepository) ListEntities(ctx context.Context, access UserAccess, kind string, limit, offset int) ([]EntitySummary, int, error) {
	return r.ListEntitiesFiltered(ctx, access, kind, "", "", limit, offset)
}

// ListEntitiesFiltered returns paginated entities of kind visible under access,
// pushing nameStartsWith (COLLATE "C" prefix range on entities_kind_norm_name_c_idx)
// and searchTerm (case-insensitive substring match) directly into PostgreSQL.
func (r *PGRepository) ListEntitiesFiltered(ctx context.Context, access UserAccess, kind, searchTerm, nameStartsWith string, limit, offset int) (out []EntitySummary, total int, err error) {
	if err = r.ensurePool(); err != nil {
		return nil, 0, err
	}
	q, args, ok := buildListEntitiesFilteredSQL(access, kind, searchTerm, nameStartsWith, limit, offset)
	if !ok {
		return nil, 0, nil
	}
	queryArgs := make([]any, 0, len(args)+1)
	queryArgs = append(queryArgs, pgx.QueryExecModeExec)
	queryArgs = append(queryArgs, args...)
	rows, err := r.pool.Query(ctx, q, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var e EntitySummary
		if err = rows.Scan(&total, &e.ID, &e.Kind, &e.Name, &e.ImageBlobKey, &e.ItemCount); err != nil {
			return nil, 0, err
		}
		if e.ID > 0 {
			out = append(out, e)
		}
	}
	return out, total, rows.Err()
}

// GetEntity resolves a single entity by ID visible under access via optional EntityRepository.
func (s *Service) GetEntity(ctx context.Context, access UserAccess, entityID int64) (EntitySummary, error) {
	if er, ok := s.repo.(EntityRepository); ok && entityID > 0 {
		return er.GetEntity(ctx, access, entityID)
	}
	return EntitySummary{}, ErrNotFound
}

// ListEntities returns paginated entities of kind visible under access.
func (s *Service) ListEntities(ctx context.Context, access UserAccess, kind string, limit, offset int) ([]EntitySummary, int, error) {
	if er, ok := s.repo.(EntityRepository); ok {
		return er.ListEntities(ctx, access, strings.ToLower(strings.TrimSpace(kind)), limit, max(offset, 0))
	}
	return nil, 0, nil
}

// ListEntitiesFiltered returns paginated entities of kind visible under access,
// filtered by optional searchTerm (substring) and nameStartsWith (prefix).
func (s *Service) ListEntitiesFiltered(ctx context.Context, access UserAccess, kind, searchTerm, nameStartsWith string, limit, offset int) ([]EntitySummary, int, error) {
	nk := strings.ToLower(strings.TrimSpace(kind))
	st := strings.ToLower(strings.TrimSpace(searchTerm))
	sw := strings.ToLower(strings.TrimSpace(nameStartsWith))
	off := max(offset, 0)
	if fer, ok := s.repo.(FilteredEntityRepository); ok {
		return fer.ListEntitiesFiltered(ctx, access, nk, st, sw, limit, off)
	}
	er, ok := s.repo.(EntityRepository)
	if !ok {
		return nil, 0, nil
	}
	if st == "" && sw == "" {
		return er.ListEntities(ctx, access, nk, limit, off)
	}
	all, _, err := er.ListEntities(ctx, access, nk, 10000, 0)
	if err != nil {
		return nil, 0, err
	}
	filtered := make([]EntitySummary, 0, len(all))
	for _, e := range all {
		lower := strings.ToLower(strings.TrimSpace(e.Name))
		if sw != "" && !strings.HasPrefix(lower, sw) {
			continue
		}
		if st != "" && !strings.Contains(lower, st) {
			continue
		}
		filtered = append(filtered, e)
	}
	total := len(filtered)
	if off >= total {
		return nil, total, nil
	}
	end := total
	if limit > 0 && off+limit < end {
		end = off + limit
	}
	return filtered[off:end], total, nil
}

// AlbumDrillDown returns ordered playable tracks belonging to albumID with RBAC and live UserState.
func (s *Service) AlbumDrillDown(ctx context.Context, access UserAccess, albumID int64) ([]ItemSummary, error) {
	if albumID <= 0 || s.repo == nil {
		return nil, ErrNotFound
	}
	items, err := s.repo.QueryAlbumDrillDown(ctx, access, albumID)
	if err != nil {
		return nil, err
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, nil
}
