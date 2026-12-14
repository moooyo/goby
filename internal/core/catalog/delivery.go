package catalog

import "context"

// This projection is scoped to one item, not a viewer. Never cache an
// authorization decision, a client source preference or a playback ticket.
type deliveryProjection struct {
	policy ItemSummary
	assets []DeliveryAsset
}

type deliveryRepository interface {
	loadDelivery(context.Context, int64) (*deliveryProjection, error)
}

type deliveryFlightKey struct {
	itemID int64
	epoch  uint64
}

type deliverySnapshot struct {
	detail *ItemDetail
	route  *deliveryProjection
}

func (s *Service) deliveryFor(ctx context.Context, itemID int64) (deliverySnapshot, error) {
	full, route, epoch := s.detailCache.lookup(itemID)
	if full != nil || route != nil {
		return deliverySnapshot{full, route}, nil
	}
	repo, ok := s.repo.(deliveryRepository)
	if !ok {
		detail, err := s.loadDetailSingleflight(ctx, itemID)
		return deliverySnapshot{detail: detail}, err
	}
	// A call starting after invalidation may not join an earlier policy read.
	return s.deliveryFlight.Do(ctx, deliveryFlightKey{itemID, epoch}, func(loadCtx context.Context) (deliverySnapshot, error) {
		full, route, _ := s.detailCache.lookup(itemID)
		if full != nil || route != nil {
			return deliverySnapshot{full, route}, nil
		}
		loaded, err := repo.loadDelivery(loadCtx, itemID)
		if err != nil {
			return deliverySnapshot{}, err
		}
		s.detailCache.publishDelivery(itemID, loaded, epoch)
		return deliverySnapshot{route: loaded}, nil
	})
}

// Keep GetItemDetails ordering: default version first, explicit parts before
// duplicate ownership links, earliest occurrence per (version, asset), then
// part and asset ID. Missing assets are not silently replaced by another
// version; physical availability is checked by the selected asset resolver.
const deliveryQuery = `
	SELECT ci.library_id, COALESCE(ci.parental_rating,0), COALESCE(cm.tags,'{}'::text[]),
		COALESCE(a.id,0), COALESCE(a.rel_path,''), COALESCE(a.container,''), COALESCE(a.is_default,false)
	FROM catalog_items ci
	JOIN libraries l ON l.id=ci.library_id AND l.deleted_at IS NULL
	LEFT JOIN catalog_metadata cm ON cm.item_id=ci.id
	LEFT JOIN LATERAL (
		SELECT mv.id AS version_id, mv.is_default, src.part_index, asset.id, asset.rel_path, asset.container
		FROM media_versions mv
		CROSS JOIN LATERAL (
			SELECT DISTINCT ON (asset_id) asset_id, part_index
			FROM (
				SELECT asset_id, part_index, 0 AS priority FROM playable_segments WHERE version_id=mv.id
				UNION ALL
				SELECT id, part_index, 1 FROM media_assets WHERE version_id=mv.id
			) refs ORDER BY asset_id, priority, part_index
		) src
		CROSS JOIN LATERAL (
			SELECT id,rel_path,container FROM media_assets WHERE id=src.asset_id OFFSET 0
		) asset
		WHERE mv.item_id=ci.id OFFSET 0
	) a ON true
	WHERE ci.id=$1 AND ci.deleted_at IS NULL
	ORDER BY a.is_default DESC, a.version_id, a.part_index, a.id`

func (r *PGRepository) loadDelivery(ctx context.Context, itemID int64) (*deliveryProjection, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	rows, err := r.pool.Query(ctx, deliveryQuery, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var p deliveryProjection
	for rows.Next() {
		var a DeliveryAsset
		if err := rows.Scan(&p.policy.LibraryID, &p.policy.ParentalRating, &p.policy.Tags, &a.ID, &a.RelPath, &a.Container, &a.IsDefault); err != nil {
			return nil, err
		}
		if a.ID > 0 {
			p.assets = append(p.assets, a)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if p.policy.LibraryID == 0 {
		return nil, ErrNotFound
	}
	p.policy.ID = itemID
	return &p, nil
}
