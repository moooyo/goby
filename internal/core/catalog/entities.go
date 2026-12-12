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
	GetEntity(ctx context.Context, entityID int64) (EntitySummary, error)
	ListEntities(ctx context.Context, access UserAccess, kind string, limit, offset int) ([]EntitySummary, int, error)
}

var _ EntityRepository = (*PGRepository)(nil)

// GetEntity resolves a single entity by ID.
func (r *PGRepository) GetEntity(ctx context.Context, entityID int64) (e EntitySummary, err error) {
	if err = r.ensurePool(); err != nil {
		return e, err
	}
	if err = r.pool.QueryRow(ctx, `SELECT id, kind, name, COALESCE(image_blob_key,'') FROM entities WHERE id = $1`, entityID).Scan(&e.ID, &e.Kind, &e.Name, &e.ImageBlobKey); errors.Is(err, pgx.ErrNoRows) {
		return e, ErrNotFound
	}
	return e, err
}

// ListEntities returns paginated entities of kind linked to items visible under access.
func (r *PGRepository) ListEntities(ctx context.Context, access UserAccess, kind string, limit, offset int) (out []EntitySummary, total int, err error) {
	if err = r.ensurePool(); err != nil {
		return nil, 0, err
	}
	conds, args, metaJoin := []string{"ci.deleted_at IS NULL"}, []any{}, ""
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	if nk := strings.ToLower(strings.TrimSpace(kind)); nk != "" {
		conds = append(conds, "e.kind = "+arg(nk))
	}
	if !access.AllLibraries {
		conds = append(conds, "ci.library_id = ANY("+arg(slices.Collect(maps.Keys(access.AllowedLibraries)))+"::bigint[])")
	}
	if access.MaxParentalRating != nil {
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", arg(*access.MaxParentalRating)))
	}
	if bt := normalizeBlockedTagsLower(access.BlockedTags); len(bt) > 0 {
		metaJoin, conds = "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id", append(conds, blockedTagsNotMatchSQL("cm.tags", arg(bt)))
	}
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`WITH m AS (SELECT e.id, e.kind, e.name, COALESCE(e.image_blob_key,'') img, COUNT(DISTINCT ie.item_id)::int cnt FROM entities e JOIN item_entities ie ON ie.entity_id = e.id JOIN catalog_items ci ON ci.id = ie.item_id %s WHERE %s GROUP BY e.id, e.kind, e.name, e.image_blob_key), c AS (SELECT COUNT(*)::int tot FROM m), p AS (SELECT id, kind, name, img, cnt FROM m ORDER BY lower(name), id LIMIT COALESCE(NULLIF(%s,0),100) OFFSET %s) SELECT c.tot, COALESCE(p.id,0), COALESCE(p.kind,''), COALESCE(p.name,''), COALESCE(p.img,''), COALESCE(p.cnt,0) FROM c LEFT JOIN p ON TRUE ORDER BY lower(p.name) ASC NULLS LAST, p.id ASC NULLS LAST`, metaJoin, strings.Join(conds, " AND "), arg(max(limit, 0)), arg(max(offset, 0))), args...)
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

// GetEntity resolves a single entity by ID via optional EntityRepository.
func (s *Service) GetEntity(ctx context.Context, entityID int64) (EntitySummary, error) {
	if er, ok := s.repo.(EntityRepository); ok && entityID > 0 {
		return er.GetEntity(ctx, entityID)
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

// AlbumDrillDown returns ordered playable tracks belonging to albumID with RBAC and live UserState.
func (s *Service) AlbumDrillDown(ctx context.Context, access UserAccess, albumID int64) (out []ItemSummary, err error) {
	if albumID <= 0 {
		return nil, ErrNotFound
	}
	if s.pgDirect {
		if fbRepo, ok := s.repo.(AlbumDrillDownFallbackRepository); ok {
			items, err := fbRepo.QueryAlbumDrillDownFallback(ctx, access, albumID)
			if err != nil {
				return nil, err
			}
			s.overlayWriteThroughList(access.UserID, items)
			return items, nil
		}
		return nil, ErrNotFound
	}
	sh, album, ok := s.index.findItemSnapshot(albumID)
	if !ok || album.Kind != KindAlbum {
		if !s.index.allAccessibleShardsHealthy(access) {
			if fbRepo, ok := s.repo.(AlbumDrillDownFallbackRepository); ok {
				items, err := fbRepo.QueryAlbumDrillDownFallback(ctx, access, albumID)
				if err != nil {
					return nil, err
				}
				s.overlayWriteThroughList(access.UserID, items)
				return items, nil
			}
		}
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&album) {
		return nil, ErrForbidden
	}
	states, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}
	for _, tr := range sh.tracksForAlbum(albumID) {
		if access.AllowsItem(&tr) {
			tr.UserState = hydrateMemItemState(sh, &tr, states, access)
			out = append(out, tr)
		}
	}
	return out, nil
}
