package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
)

// PGRepository implements Repository against Goby's RFC v1.2 PostgreSQL 17
// schema (catalog_items, catalog_metadata, entities, item_entities, and
// catalog_orderings).
type PGRepository struct {
	pool *pgxpool.Pool

	eventBusMu sync.RWMutex
	eventBus   bus.Bus
}

var (
	_ Repository                     = (*PGRepository)(nil)
	_ ParentSeriesExternalIDResolver = (*PGRepository)(nil)
)

// NewPGRepository creates a PostgreSQL-backed metadata Repository.
func NewPGRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool}
}

// SetEventBus attaches a cluster event bus to PGRepository. When b implements
// pg.TxEventPublisher (*bus.PGBus), metadata updates publish TopicCatalogDelta
// atomically inside the same PostgreSQL transaction.
func (r *PGRepository) SetEventBus(b bus.Bus) {
	if r == nil {
		return
	}
	r.eventBusMu.Lock()
	r.eventBus = b
	r.eventBusMu.Unlock()
}

// PublishesCatalogDeltaInTx reports whether PGRepository publishes
// TopicCatalogDelta atomically inside PostgreSQL transactions.
func (r *PGRepository) PublishesCatalogDeltaInTx() bool {
	return r.getTxEventBus() != nil
}

func (r *PGRepository) getTxEventBus() bus.Bus {
	if r == nil {
		return nil
	}
	r.eventBusMu.RLock()
	b := r.eventBus
	r.eventBusMu.RUnlock()
	if b == nil {
		return nil
	}
	if _, ok := b.(pg.TxEventPublisher); ok {
		return b
	}
	return nil
}

func (r *PGRepository) ensurePool() error {
	if r == nil || r.pool == nil {
		return errors.New("metadata: nil pg pool")
	}
	return nil
}

// Get hydrates canonical metadata, field locks, orderings, and entities for itemID.
func (r *PGRepository) Get(ctx context.Context, itemID int64) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if err := r.ensurePool(); err != nil {
		return StoredMetadata{}, err
	}

	const q = `
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			COALESCE(ci.canonical_key, ''),
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.updated_at,
			COALESCE(cm.format_version, 1),
			COALESCE(cm.overview, ''),
			COALESCE(cm.tagline, ''),
			COALESCE(cm.studio_names, '{}'),
			COALESCE(cm.genres, '{}'),
			COALESCE(cm.tags, '{}'),
			COALESCE(cm.external_ids, '{}'::jsonb),
			COALESCE(cm.ratings, '{}'::jsonb),
			COALESCE(cm.artwork, '{}'::jsonb),
			COALESCE(cm.extra, '{}'::jsonb),
			COALESCE(cm.locked_fields, '{}'),
			cm.updated_at
		FROM catalog_items ci
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		WHERE ci.id = $1
	`

	stored, err := scanStoredMetadataRow(r.pool.QueryRow(ctx, q, itemID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StoredMetadata{}, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return StoredMetadata{}, fmt.Errorf("metadata: get item %d: %w", itemID, err)
	}

	entities, err := r.loadEntities(ctx, []int64{itemID})
	if err != nil {
		return StoredMetadata{}, err
	}
	if list := entities[itemID]; len(list) > 0 {
		stored.Canonical.Entities = list
	}

	orderings, err := r.loadOrderings(ctx, []int64{itemID})
	if err != nil {
		return StoredMetadata{}, err
	}
	if list := orderings[itemID]; len(list) > 0 {
		stored.Canonical.Orderings = list
	}

	return stored, nil
}

// Save atomically persists canonical metadata and locked_fields into
// catalog_metadata, syncs indexed columns on catalog_items, and reconciles
// entities / item_entities in one PostgreSQL transaction.
func (r *PGRepository) Save(
	ctx context.Context,
	itemID int64,
	doc metacodec.CanonicalMetadata,
	lockedFields []string,
) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if err := r.ensurePool(); err != nil {
		return StoredMetadata{}, err
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, err := saveTx(ctx, tx, itemID, doc, lockedFields)
	if err != nil {
		return StoredMetadata{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: commit tx: %w", err)
	}
	return stored, nil
}

// Update locks the catalog_items row FOR UPDATE, hydrates the latest canonical
// metadata and locked_fields inside the same transaction, executes fn, and
// commits the updated state atomically.
func (r *PGRepository) Update(
	ctx context.Context,
	itemID int64,
	fn UpdateFunc,
) (StoredMetadata, error) {
	return r.updateWithDeltaReason(ctx, itemID, "", fn)
}

// UpdateWithDeltaReason executes Update and, when PGRepository is wired with a
// transactional bus (*bus.PGBus), publishes CatalogDeltaEvent inside the same
// PostgreSQL transaction before commit.
func (r *PGRepository) UpdateWithDeltaReason(
	ctx context.Context,
	itemID int64,
	reason string,
	fn UpdateFunc,
) (StoredMetadata, error) {
	return r.updateWithDeltaReason(ctx, itemID, reason, fn)
}

func (r *PGRepository) updateWithDeltaReason(
	ctx context.Context,
	itemID int64,
	reason string,
	fn UpdateFunc,
) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if fn == nil {
		return StoredMetadata{}, errors.New("metadata: nil update function")
	}
	if err := r.ensurePool(); err != nil {
		return StoredMetadata{}, err
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: begin update tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	const lockQ = `
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			COALESCE(ci.canonical_key, ''),
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.updated_at,
			COALESCE(cm.format_version, 1),
			COALESCE(cm.overview, ''),
			COALESCE(cm.tagline, ''),
			COALESCE(cm.studio_names, '{}'),
			COALESCE(cm.genres, '{}'),
			COALESCE(cm.tags, '{}'),
			COALESCE(cm.external_ids, '{}'::jsonb),
			COALESCE(cm.ratings, '{}'::jsonb),
			COALESCE(cm.artwork, '{}'::jsonb),
			COALESCE(cm.extra, '{}'::jsonb),
			COALESCE(cm.locked_fields, '{}'),
			cm.updated_at
		FROM catalog_items ci
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		WHERE ci.id = $1
		FOR UPDATE OF ci
	`

	existing, err := scanStoredMetadataRow(tx.QueryRow(ctx, lockQ, itemID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StoredMetadata{}, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return StoredMetadata{}, fmt.Errorf("metadata: lock item %d: %w", itemID, err)
	}

	entities, err := loadEntitiesFrom(ctx, tx, []int64{itemID})
	if err != nil {
		return StoredMetadata{}, err
	}
	if list := entities[itemID]; len(list) > 0 {
		existing.Canonical.Entities = list
	}

	orderings, err := loadOrderingsFrom(ctx, tx, []int64{itemID})
	if err != nil {
		return StoredMetadata{}, err
	}
	if list := orderings[itemID]; len(list) > 0 {
		existing.Canonical.Orderings = list
	}

	doc, lockedFields, err := fn(existing, true)
	if err != nil {
		return StoredMetadata{}, err
	}

	stored, err := saveTx(ctx, tx, itemID, doc, lockedFields)
	if err != nil {
		return StoredMetadata{}, err
	}
	if reason != "" {
		if txBus := r.getTxEventBus(); txBus != nil {
			if _, err := pg.PublishOrDeferCatalogDeltaTx(ctx, tx, txBus, CatalogDeltaEvent{
				LibraryID: stored.LibraryID,
				ItemID:    stored.ItemID,
				Reason:    reason,
			}); err != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: publish delta tx: %w", err)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: commit update tx: %w", err)
	}
	return stored, nil
}

func saveTx(
	ctx context.Context,
	tx pgx.Tx,
	itemID int64,
	doc metacodec.CanonicalMetadata,
	lockedFields []string,
) (StoredMetadata, error) {
	prepared, err := prepareCanonicalDoc(doc)
	if err != nil {
		return StoredMetadata{}, err
	}
	locks := normalizeLockedFields(lockedFields)

	var releaseYear *int16
	if prepared.ReleaseYear > 0 && prepared.ReleaseYear <= 32767 {
		v := int16(prepared.ReleaseYear)
		releaseYear = &v
	}
	premiereDate := parsePremiereDate(prepared.PremiereDate)
	parentalScore := parseParentalRatingScore(prepared.ParentalRating)
	var communityRating *float32
	if prepared.CommunityRating != 0 {
		v := float32(prepared.CommunityRating)
		communityRating = &v
	}

	var (
		libraryID     int64
		newKind       string
		oldKind       string
		deletedAt     *time.Time
		itemUpdatedAt time.Time
	)
	err = tx.QueryRow(ctx, `
		WITH old AS (
			SELECT id, kind, deleted_at
			FROM catalog_items
			WHERE id = $1
			FOR UPDATE
		)
		UPDATE catalog_items ci
		SET
			kind             = CASE WHEN $2 <> '' THEN $2 ELSE ci.kind END,
			canonical_key    = CASE WHEN $3 <> '' THEN $3 ELSE ci.canonical_key END,
			title            = CASE WHEN $4 <> '' THEN $4 ELSE ci.title END,
			sort_title       = CASE
				WHEN $5 <> '' THEN $5
				WHEN $4 <> '' AND ci.sort_title = '' THEN $4
				ELSE ci.sort_title
			END,
			original_title   = $6,
			release_year     = $7,
			premiere_date    = $8,
			parental_rating  = $9,
			community_rating = $10,
			updated_at       = now()
		FROM old
		WHERE ci.id = old.id
		RETURNING ci.library_id, ci.kind, old.kind, old.deleted_at, ci.updated_at
	`,
		itemID,
		prepared.Kind,
		prepared.CanonicalKey,
		prepared.Title,
		prepared.SortTitle,
		prepared.OriginalTitle,
		releaseYear,
		premiereDate,
		parentalScore,
		communityRating,
	).Scan(&libraryID, &newKind, &oldKind, &deletedAt, &itemUpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StoredMetadata{}, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return StoredMetadata{}, fmt.Errorf("metadata: update catalog_items %d: %w", itemID, err)
	}

	if deletedAt == nil && oldKind != newKind {
		if err := pg.ApplyLibraryItemCountDeltasTx(ctx, tx, map[pg.LibraryCountKey]int{
			{LibraryID: libraryID, Kind: oldKind}: -1,
			{LibraryID: libraryID, Kind: newKind}: 1,
		}); err != nil {
			return StoredMetadata{}, fmt.Errorf("metadata: update library_item_counts on kind change %d: %w", itemID, err)
		}
	}

	extJSON, err := marshalJSONObject(prepared.ExternalIDs)
	if err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: marshal external_ids: %w", err)
	}
	ratingsJSON, err := marshalJSONObject(prepared.Ratings)
	if err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: marshal ratings: %w", err)
	}
	artworkJSON, err := marshalJSONObject(prepared.Artwork)
	if err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: marshal artwork: %w", err)
	}

	extraMap := make(map[string]any, len(prepared.Extra)+1)
	for k, v := range prepared.Extra {
		extraMap[k] = v
	}
	if prepared.ParentalRating != "" {
		extraMap[extraParentalRatingLabelKey] = prepared.ParentalRating
	} else {
		delete(extraMap, extraParentalRatingLabelKey)
	}
	extraJSON, err := marshalJSONObject(extraMap)
	if err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: marshal extra: %w", err)
	}

	studios := nonNilStringSlice(prepared.Studios)
	genres := pg.NormalizeLowerTags(prepared.Genres)
	tags := pg.NormalizeLowerTags(prepared.Tags)
	locksArr := nonNilStringSlice(locks)
	if len(genres) > 0 {
		prepared.Genres = genres
	} else {
		prepared.Genres = nil
	}
	if len(tags) > 0 {
		prepared.Tags = tags
	} else {
		prepared.Tags = nil
	}

	var metaUpdatedAt time.Time
	err = tx.QueryRow(ctx, `
		INSERT INTO catalog_metadata (
			item_id, format_version, overview, tagline,
			studio_names, genres, tags,
			external_ids, ratings, artwork, extra,
			locked_fields, updated_at
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7,
			$8::jsonb, $9::jsonb, $10::jsonb, $11::jsonb,
			$12, now()
		)
		ON CONFLICT (item_id) DO UPDATE SET
			format_version = EXCLUDED.format_version,
			overview       = EXCLUDED.overview,
			tagline        = EXCLUDED.tagline,
			studio_names   = EXCLUDED.studio_names,
			genres         = EXCLUDED.genres,
			tags           = EXCLUDED.tags,
			external_ids   = EXCLUDED.external_ids,
			ratings        = EXCLUDED.ratings,
			artwork        = EXCLUDED.artwork,
			extra          = EXCLUDED.extra,
			locked_fields  = EXCLUDED.locked_fields,
			updated_at     = now()
		RETURNING updated_at
	`,
		itemID,
		prepared.Version,
		prepared.Overview,
		prepared.Tagline,
		studios,
		genres,
		tags,
		extJSON,
		ratingsJSON,
		artworkJSON,
		extraJSON,
		locksArr,
	).Scan(&metaUpdatedAt)
	if err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: upsert catalog_metadata %d: %w", itemID, err)
	}

	if err := syncItemExternalIDsTx(ctx, tx, itemID, prepared.ExternalIDs); err != nil {
		return StoredMetadata{}, err
	}

	renamedItemIDs, err := syncItemEntitiesTx(ctx, tx, itemID, prepared.Entities)
	if err != nil {
		return StoredMetadata{}, err
	}

	if len(prepared.Orderings) > 0 {
		var existingParentID, existingSeriesID *int64
		_ = tx.QueryRow(ctx, `
			SELECT parent_id, series_id
			FROM catalog_orderings
			WHERE item_id = $1 AND (parent_id IS NOT NULL OR series_id IS NOT NULL)
			ORDER BY CASE scheme WHEN 'aired' THEN 0 ELSE 1 END, scheme ASC
			LIMIT 1
		`, itemID).Scan(&existingParentID, &existingSeriesID)

		for _, o := range prepared.Orderings {
			if !metacodec.ValidOrderingScheme(o.Scheme) {
				continue
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
				VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (item_id, scheme) DO UPDATE SET
					parent_id = COALESCE(EXCLUDED.parent_id, catalog_orderings.parent_id),
					series_id = COALESCE(EXCLUDED.series_id, catalog_orderings.series_id),
					group_num = EXCLUDED.group_num,
					item_num  = EXCLUDED.item_num
			`, itemID, o.Scheme, existingParentID, existingSeriesID, o.GroupNum, o.ItemNum); err != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: upsert catalog_orderings %d (%s): %w", itemID, o.Scheme, err)
			}
		}
	}

	if deletedAt == nil {
		outboxItemIDs := make([]int64, 0, 1+len(renamedItemIDs))
		outboxItemIDs = append(outboxItemIDs, itemID)
		outboxItemIDs = append(outboxItemIDs, renamedItemIDs...)
		if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxUpsert, libraryID, outboxItemIDs); err != nil {
			return StoredMetadata{}, fmt.Errorf("metadata: record search outbox %d: %w", itemID, err)
		}
	} else {
		if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxDelete, libraryID, []int64{itemID}); err != nil {
			return StoredMetadata{}, fmt.Errorf("metadata: record search outbox delete %d: %w", itemID, err)
		}
		if len(renamedItemIDs) > 0 {
			if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxUpsert, 0, renamedItemIDs); err != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: record search outbox renamed entities %d: %w", itemID, err)
			}
		}
	}

	updatedAt := metaUpdatedAt
	if updatedAt.IsZero() {
		updatedAt = itemUpdatedAt
	}

	return StoredMetadata{
		ItemID:       itemID,
		LibraryID:    libraryID,
		Canonical:    prepared,
		LockedFields: locks,
		UpdatedAt:    updatedAt.UTC(),
	}, nil
}

// ListByLibrary returns canonical metadata for every item in libraryID ordered
// deterministically by item ID.
func (r *PGRepository) ListByLibrary(ctx context.Context, libraryID int64) ([]StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.ensurePool(); err != nil {
		return nil, err
	}

	const q = `
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			COALESCE(ci.canonical_key, ''),
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.updated_at,
			COALESCE(cm.format_version, 1),
			COALESCE(cm.overview, ''),
			COALESCE(cm.tagline, ''),
			COALESCE(cm.studio_names, '{}'),
			COALESCE(cm.genres, '{}'),
			COALESCE(cm.tags, '{}'),
			COALESCE(cm.external_ids, '{}'::jsonb),
			COALESCE(cm.ratings, '{}'::jsonb),
			COALESCE(cm.artwork, '{}'::jsonb),
			COALESCE(cm.extra, '{}'::jsonb),
			COALESCE(cm.locked_fields, '{}'),
			cm.updated_at
		FROM catalog_items ci
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		WHERE ci.library_id = $1
		ORDER BY ci.id ASC
	`

	rows, err := r.pool.Query(ctx, q, libraryID)
	if err != nil {
		return nil, fmt.Errorf("metadata: list library %d: %w", libraryID, err)
	}
	defer rows.Close()

	var (
		out     []StoredMetadata
		itemIDs []int64
	)
	for rows.Next() {
		rec, err := scanStoredMetadataRow(rows)
		if err != nil {
			return nil, fmt.Errorf("metadata: scan library %d row: %w", libraryID, err)
		}
		out = append(out, rec)
		itemIDs = append(itemIDs, rec.ItemID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate library %d: %w", libraryID, err)
	}
	if len(out) == 0 {
		return out, nil
	}

	entitiesByItem, err := r.loadEntities(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	orderingsByItem, err := r.loadOrderings(ctx, itemIDs)
	if err != nil {
		return nil, err
	}

	for i := range out {
		id := out[i].ItemID
		if list := entitiesByItem[id]; len(list) > 0 {
			out[i].Canonical.Entities = list
		}
		if list := orderingsByItem[id]; len(list) > 0 {
			out[i].Canonical.Orderings = list
		}
	}
	return out, nil
}

// ListByLibraryPage returns a single cursor-paginated page (ordered by item_id ASC)
// of canonical metadata for libraryID where item_id > afterItemID, batching
// item_entities and catalog_orderings hydration strictly to that page.
func (r *PGRepository) ListByLibraryPage(
	ctx context.Context,
	libraryID, afterItemID int64,
	limit int,
) ([]StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = DefaultExportPageSize
	}

	const q = `
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			COALESCE(ci.canonical_key, ''),
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.updated_at,
			COALESCE(cm.format_version, 1),
			COALESCE(cm.overview, ''),
			COALESCE(cm.tagline, ''),
			COALESCE(cm.studio_names, '{}'),
			COALESCE(cm.genres, '{}'),
			COALESCE(cm.tags, '{}'),
			COALESCE(cm.external_ids, '{}'::jsonb),
			COALESCE(cm.ratings, '{}'::jsonb),
			COALESCE(cm.artwork, '{}'::jsonb),
			COALESCE(cm.extra, '{}'::jsonb),
			COALESCE(cm.locked_fields, '{}'),
			cm.updated_at
		FROM catalog_items ci
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		WHERE ci.library_id = $1
		  AND ci.id > $2
		ORDER BY ci.id ASC
		LIMIT $3
	`

	rows, err := r.pool.Query(ctx, q, libraryID, afterItemID, limit)
	if err != nil {
		return nil, fmt.Errorf("metadata: list library %d page after %d: %w", libraryID, afterItemID, err)
	}
	defer rows.Close()

	out := make([]StoredMetadata, 0, min(limit, DefaultExportPageSize))
	itemIDs := make([]int64, 0, min(limit, DefaultExportPageSize))
	for rows.Next() {
		rec, err := scanStoredMetadataRow(rows)
		if err != nil {
			return nil, fmt.Errorf("metadata: scan library %d page row: %w", libraryID, err)
		}
		out = append(out, rec)
		itemIDs = append(itemIDs, rec.ItemID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate library %d page: %w", libraryID, err)
	}
	if len(out) == 0 {
		return out, nil
	}

	entitiesByItem, err := r.loadEntities(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	orderingsByItem, err := r.loadOrderings(ctx, itemIDs)
	if err != nil {
		return nil, err
	}

	for i := range out {
		id := out[i].ItemID
		if list := entitiesByItem[id]; len(list) > 0 {
			out[i].Canonical.Entities = list
		}
		if list := orderingsByItem[id]; len(list) > 0 {
			out[i].Canonical.Orderings = list
		}
	}
	return out, nil
}

// GetParentSeriesExternalIDs loads external_ids from the parent series of itemID
// via catalog_orderings.series_id -> catalog_metadata.external_ids.
func (r *PGRepository) GetParentSeriesExternalIDs(ctx context.Context, itemID int64) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if itemID <= 0 {
		return nil, ErrInvalidItemID
	}
	if err := r.ensurePool(); err != nil {
		return nil, err
	}

	var extRaw []byte
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(cm.external_ids, '{}'::jsonb)
		FROM catalog_orderings co
		JOIN catalog_metadata cm ON cm.item_id = co.series_id
		WHERE co.item_id = $1 AND co.series_id IS NOT NULL
		ORDER BY CASE co.scheme WHEN 'aired' THEN 0 ELSE 1 END, co.scheme ASC
		LIMIT 1
	`, itemID).Scan(&extRaw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("metadata: load parent series external_ids for item %d: %w", itemID, err)
	}
	if len(extRaw) == 0 {
		return nil, nil
	}
	var out map[string]string
	if err := json.Unmarshal(extRaw, &out); err != nil {
		return nil, fmt.Errorf("metadata: unmarshal parent series external_ids: %w", err)
	}
	return out, nil
}

func syncItemExternalIDsTx(ctx context.Context, tx pgx.Tx, itemID int64, externalIDs map[string]string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM catalog_item_external_ids WHERE item_id = $1`, itemID); err != nil {
		return fmt.Errorf("metadata: clear catalog_item_external_ids %d: %w", itemID, err)
	}
	if len(externalIDs) == 0 {
		return nil
	}
	norm := make(map[string]string, len(externalIDs))
	for k, v := range externalIDs {
		provider := strings.ToLower(strings.TrimSpace(k))
		extID := strings.TrimSpace(v)
		if provider == "" || extID == "" {
			continue
		}
		norm[provider] = extID
	}
	if len(norm) == 0 {
		return nil
	}
	providers := make([]string, 0, len(norm))
	for p := range norm {
		providers = append(providers, p)
	}
	slices.Sort(providers)
	extIDs := make([]string, len(providers))
	for i, p := range providers {
		extIDs[i] = norm[p]
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
		SELECT $1, p, e
		FROM unnest($2::text[], $3::text[]) AS u(p, e)
		ON CONFLICT (item_id, provider) DO UPDATE SET
			ext_id = EXCLUDED.ext_id
	`, itemID, providers, extIDs); err != nil {
		return fmt.Errorf("metadata: sync catalog_item_external_ids %d: %w", itemID, err)
	}
	return nil
}
