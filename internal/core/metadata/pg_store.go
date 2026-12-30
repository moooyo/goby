package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/pg"
)

const storedMetadataSelectSQL = `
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
			ci.overview,
			ci.tagline,
			ci.studio_names,
			ci.genres,
			ci.tags,
			ci.ratings,
			ci.artwork,
			ci.extra,
			ci.locked_fields,
			ci.metadata_updated_at
		FROM catalog_items ci`

// PGRepository implements Repository against Goby's normalized PostgreSQL 17
// schema (catalog_items, catalog_item_external_ids, entities, item_entities, and catalog_orderings).
type PGRepository struct {
	pool *pgxpool.Pool
}

// ImportPrecheckReader is an optional Repository extension that reads only
// locked_fields and artwork bindings for sidecar import prechecks in a single
// catalog_items lookup instead of hydrating full metadata relations.
type ImportPrecheckReader interface {
	GetImportPrecheck(ctx context.Context, itemID int64) (lockedFields []string, artwork map[string]string, err error)
}

// SidecarImportPrecheckReader extends ImportPrecheckReader with persisted
// per-slot sidecar artwork file stamps so unchanged poster/backdrop files skip
// cold-storage reads even after a server restart.
type SidecarImportPrecheckReader interface {
	GetSidecarImportPrecheck(ctx context.Context, itemID int64) (lockedFields []string, artwork map[string]string, artworkStamps map[string]PersistedSidecarArtworkStamp, err error)
}

// ScrapePrecheck holds the minimal item and parent-series metadata needed by
// Service.RunScraper before calling an online provider, loaded in a single
// PostgreSQL query without hydrating entities or full overview/extra payloads.
type ScrapePrecheck struct {
	Kind              string
	Title             string
	ReleaseYear       int
	LockedFields      []string
	Artwork           map[string]string
	ExternalIDs       map[string]string
	ParentExternalIDs map[string]string
}

// ScrapePrecheckReader is an optional Repository extension for single-query
// online scraper prechecks.
type ScrapePrecheckReader interface {
	GetScrapePrecheck(ctx context.Context, itemID int64) (ScrapePrecheck, error)
}

// ParentSeriesTMDBBackfiller is an optional Repository extension that records
// a resolved TMDB series ID onto an episode or season's parent series item so
// subsequent child scrapes skip redundant /search/tv calls.
type ParentSeriesTMDBBackfiller interface {
	BackfillParentSeriesTMDBID(ctx context.Context, childItemID int64, tmdbSeriesID string) error
}

var (
	_ Repository                     = (*PGRepository)(nil)
	_ ParentSeriesExternalIDResolver = (*PGRepository)(nil)
	_ ImportPrecheckReader           = (*PGRepository)(nil)
	_ SidecarImportPrecheckReader    = (*PGRepository)(nil)
	_ ScrapePrecheckReader           = (*PGRepository)(nil)
	_ ParentSeriesTMDBBackfiller     = (*PGRepository)(nil)
)

// NewPGRepository creates a PostgreSQL-backed metadata Repository.
func NewPGRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool}
}

func (r *PGRepository) ensurePool() error {
	if r == nil || r.pool == nil {
		return errors.New("metadata: nil pg pool")
	}
	return nil
}

// Get hydrates canonical metadata, field locks, external IDs, orderings, and entities for itemID.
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

	batch := &pgx.Batch{}
	batch.Queue(storedMetadataSelectSQL+` WHERE ci.id = $1`, itemID)
	queueMetadataRelationsBatch(batch, []int64{itemID})

	br := r.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	stored, err := scanStoredMetadataRow(br.QueryRow())
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StoredMetadata{}, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return StoredMetadata{}, fmt.Errorf("metadata: get item %d: %w", itemID, err)
	}

	out := []StoredMetadata{stored}
	if err := readMetadataRelationsBatch(br, out); err != nil {
		return StoredMetadata{}, err
	}
	return out[0], nil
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

	stored, peerIDs, err := saveTx(ctx, tx, itemID, doc, lockedFields, nil, false)
	if err != nil {
		return StoredMetadata{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: commit tx: %w", err)
	}
	r.touchPeerSearchUpdatedAt(ctx, peerIDs)
	return stored, nil
}

// Update locks the catalog_items row FOR UPDATE, hydrates the latest canonical
// metadata and locked_fields inside the same transaction, executes fn, and
// commits the updated state atomically.
func (r *PGRepository) Update(ctx context.Context, itemID int64, fn UpdateFunc) (StoredMetadata, error) {
	return r.update(ctx, itemID, fn, false)
}

// UpdateFromProvider persists fetched metadata and completes pending online scraping atomically.
func (r *PGRepository) UpdateFromProvider(ctx context.Context, itemID int64, fn UpdateFunc) (StoredMetadata, error) {
	return r.update(ctx, itemID, fn, true)
}

func (r *PGRepository) update(ctx context.Context, itemID int64, fn UpdateFunc, completeScrape bool) (StoredMetadata, error) {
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

	existing, err := scanStoredMetadataRow(tx.QueryRow(ctx, storedMetadataSelectSQL+` WHERE ci.id = $1 FOR UPDATE OF ci`, itemID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StoredMetadata{}, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return StoredMetadata{}, fmt.Errorf("metadata: lock item %d: %w", itemID, err)
	}

	hydrated := []StoredMetadata{existing}
	if err := hydrateMetadataRelations(ctx, tx, hydrated, []int64{itemID}); err != nil {
		return StoredMetadata{}, err
	}
	existing = hydrated[0]

	// Snapshot committed relations before fn runs so in-place mutations to
	// existing.Canonical inside fn cannot mask real relation changes.
	prev := existingRelationsSnapshot{
		extIDs:      normalizeExternalIDs(existing.Canonical.ExternalIDs),
		extRawCount: len(existing.Canonical.ExternalIDs),
		entities:    prepareEntitiesForSync(existing.Canonical.Entities),
		entRawCount: len(existing.Canonical.Entities),
	}

	doc, lockedFields, err := fn(existing, true)
	if err != nil {
		return StoredMetadata{}, err
	}

	stored, peerIDs, err := saveTx(ctx, tx, itemID, doc, lockedFields, &prev, completeScrape)
	if err != nil {
		return StoredMetadata{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: commit update tx: %w", err)
	}
	r.touchPeerSearchUpdatedAt(ctx, peerIDs)
	return stored, nil
}

// touchPeerSearchUpdatedAt updates search_updated_at for peer items referencing
// genuinely renamed entities strictly outside the item-locked metadata
// transaction, locking rows in deterministic ascending ID order in bounded chunks.
func (r *PGRepository) touchPeerSearchUpdatedAt(ctx context.Context, peerIDs []int64) {
	if r == nil || r.pool == nil || len(peerIDs) == 0 {
		return
	}
	const chunkSize = 4096
	for start := 0; start < len(peerIDs); start += chunkSize {
		chunk := peerIDs[start:min(start+chunkSize, len(peerIDs))]
		_, _ = r.pool.Exec(ctx, `
			WITH locked AS MATERIALIZED (
				SELECT id
				FROM catalog_items
				WHERE id = ANY($1::bigint[])
				ORDER BY id ASC
				FOR UPDATE
			)
			UPDATE catalog_items ci
			SET search_updated_at = now()
			FROM locked
			WHERE ci.id = locked.id`, chunk)
	}
}

type existingRelationsSnapshot struct {
	extIDs      map[string]string
	extRawCount int
	entities    []preparedEntity
	entRawCount int
}

func loadExistingRelationsSnapshotTx(ctx context.Context, tx pgx.Tx, itemID int64) (existingRelationsSnapshot, error) {
	batch := &pgx.Batch{}
	batch.Queue(`
		SELECT provider, ext_id
		FROM catalog_item_external_ids
		WHERE item_id = $1
	`, itemID)
	batch.Queue(`
		SELECT e.kind, e.name, ie.role, ie.character_name, ie.sort_order
		FROM item_entities ie
		JOIN entities e ON e.id = ie.entity_id
		WHERE ie.item_id = $1
	`, itemID)

	br := tx.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	extRows, err := br.Query()
	if err != nil {
		return existingRelationsSnapshot{}, fmt.Errorf("metadata: load existing external_ids %d: %w", itemID, err)
	}
	var (
		extRawCount int
		rawExt      map[string]string
	)
	for extRows.Next() {
		var provider, extID string
		if err := extRows.Scan(&provider, &extID); err != nil {
			extRows.Close()
			return existingRelationsSnapshot{}, fmt.Errorf("metadata: scan existing external_id %d: %w", itemID, err)
		}
		extRawCount++
		if rawExt == nil {
			rawExt = make(map[string]string, 4)
		}
		rawExt[provider] = extID
	}
	extRows.Close()
	if err := extRows.Err(); err != nil {
		return existingRelationsSnapshot{}, fmt.Errorf("metadata: iterate existing external_ids %d: %w", itemID, err)
	}

	entRows, err := br.Query()
	if err != nil {
		return existingRelationsSnapshot{}, fmt.Errorf("metadata: load existing item_entities %d: %w", itemID, err)
	}
	var rawEnt []metacodec.EntityRef
	for entRows.Next() {
		var ref metacodec.EntityRef
		if err := entRows.Scan(&ref.Kind, &ref.Name, &ref.Role, &ref.Character, &ref.SortOrder); err != nil {
			entRows.Close()
			return existingRelationsSnapshot{}, fmt.Errorf("metadata: scan existing item_entity %d: %w", itemID, err)
		}
		rawEnt = append(rawEnt, ref)
	}
	entRows.Close()
	if err := entRows.Err(); err != nil {
		return existingRelationsSnapshot{}, fmt.Errorf("metadata: iterate existing item_entities %d: %w", itemID, err)
	}

	return existingRelationsSnapshot{
		extIDs:      normalizeExternalIDs(rawExt),
		extRawCount: extRawCount,
		entities:    prepareEntitiesForSync(rawEnt),
		entRawCount: len(rawEnt),
	}, nil
}

const saveCatalogItemMetadataSQL = `
	UPDATE catalog_items ci
	SET
		kind                          = CASE WHEN $2 <> '' THEN $2 ELSE ci.kind END,
		canonical_key                 = CASE WHEN $3 <> '' THEN $3 ELSE ci.canonical_key END,
		title                         = CASE WHEN $4 <> '' THEN $4 ELSE ci.title END,
		sort_title                    = CASE
			WHEN $5 <> '' THEN $5
			WHEN $4 <> '' AND ci.sort_title = '' THEN btrim($4)
			ELSE ci.sort_title
		END,
		original_title                = $6,
		release_year                  = $7,
		premiere_date                 = $8,
		parental_rating               = $9,
		community_rating              = $10,
		overview                      = $11,
		tagline                       = $12,
		studio_names                  = $13,
		genres                        = $14,
		tags                          = $15,
		ratings                       = $16::jsonb,
		artwork                       = $17::jsonb,
		extra                         = (CASE
			WHEN $21::text IS NOT NULL THEN ($18::jsonb || jsonb_build_object('_sidecar_artwork_stamps', $21::jsonb))
			WHEN ci.extra ? '_sidecar_artwork_stamps' THEN ($18::jsonb || jsonb_build_object('_sidecar_artwork_stamps', ci.extra->'_sidecar_artwork_stamps'))
			ELSE $18::jsonb
		END) || CASE
			WHEN ci.extra ? '_auto_artwork_slots' THEN jsonb_build_object('_auto_artwork_slots', ci.extra->'_auto_artwork_slots')
			ELSE '{}'::jsonb
		END,
		locked_fields                 = $19,
		metadata_scrape_pending       = CASE WHEN $20 THEN FALSE ELSE ci.metadata_scrape_pending END,
		metadata_scrape_attempts      = CASE WHEN $20 THEN 0 ELSE ci.metadata_scrape_attempts END,
		metadata_scrape_next_retry_at = CASE WHEN $20 THEN NULL ELSE ci.metadata_scrape_next_retry_at END,
		metadata_updated_at           = now(),
		search_updated_at             = now(),
		updated_at                    = now()
	WHERE ci.id = $1
	RETURNING ci.library_id, ci.updated_at, ci.metadata_updated_at`

const upsertCatalogOrderingsMetadataSQL = `
	INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
	SELECT $1, u.scheme, $2, $3, u.group_num, u.item_num
	FROM unnest($4::text[], $5::integer[], $6::integer[]) AS u(scheme, group_num, item_num)
	ON CONFLICT (item_id, scheme) DO UPDATE SET
		parent_id = COALESCE(EXCLUDED.parent_id, catalog_orderings.parent_id),
		series_id = COALESCE(EXCLUDED.series_id, catalog_orderings.series_id),
		group_num = EXCLUDED.group_num,
		item_num  = EXCLUDED.item_num
	WHERE catalog_orderings.parent_id IS DISTINCT FROM COALESCE(EXCLUDED.parent_id, catalog_orderings.parent_id)
	   OR catalog_orderings.series_id IS DISTINCT FROM COALESCE(EXCLUDED.series_id, catalog_orderings.series_id)
	   OR catalog_orderings.group_num IS DISTINCT FROM EXCLUDED.group_num
	   OR catalog_orderings.item_num  IS DISTINCT FROM EXCLUDED.item_num`

func saveTx(
	ctx context.Context,
	tx pgx.Tx,
	itemID int64,
	doc metacodec.CanonicalMetadata,
	lockedFields []string,
	prev *existingRelationsSnapshot,
	completeScrape bool,
) (StoredMetadata, []int64, error) {
	prepared, err := prepareCanonicalDoc(doc)
	if err != nil {
		return StoredMetadata{}, nil, err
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

	ratingsJSON, err := marshalJSONObject(prepared.Ratings)
	if err != nil {
		return StoredMetadata{}, nil, fmt.Errorf("metadata: marshal ratings: %w", err)
	}
	artworkJSON, err := marshalJSONObject(prepared.Artwork)
	if err != nil {
		return StoredMetadata{}, nil, fmt.Errorf("metadata: marshal artwork: %w", err)
	}

	extraMap := make(map[string]any, len(prepared.Extra)+1)
	for k, v := range prepared.Extra {
		if k == extraSidecarArtworkStampsKey || k == extraAutoArtworkSlotsKey {
			continue
		}
		extraMap[k] = v
	}
	if prepared.ParentalRating != "" {
		extraMap[extraParentalRatingLabelKey] = prepared.ParentalRating
	} else {
		delete(extraMap, extraParentalRatingLabelKey)
	}
	extraJSON, err := marshalJSONObject(extraMap)
	if err != nil {
		return StoredMetadata{}, nil, fmt.Errorf("metadata: marshal extra: %w", err)
	}

	var sidecarArtStampsArg *string
	if stamps := sidecarArtworkStampsFromContext(ctx); len(stamps) > 0 {
		rawStamps, mErr := json.Marshal(stamps)
		if mErr != nil {
			return StoredMetadata{}, nil, fmt.Errorf("metadata: marshal sidecar artwork stamps: %w", mErr)
		}
		s := string(rawStamps)
		sidecarArtStampsArg = &s
	}

	studios, genres, tags := projectTaxonomyColumns(&prepared)
	locksArr := nonNilStringSlice(locks)
	prepared.SortTitle = strings.TrimSpace(prepared.SortTitle)

	var (
		libraryID     int64
		itemUpdatedAt time.Time
		metaUpdatedAt time.Time
	)
	err = tx.QueryRow(ctx, saveCatalogItemMetadataSQL,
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
		prepared.Overview,
		prepared.Tagline,
		studios,
		genres,
		tags,
		// Simple protocol encodes []byte as bytea, not JSON text.
		string(ratingsJSON),
		string(artworkJSON),
		string(extraJSON),
		locksArr,
		completeScrape,
		sidecarArtStampsArg,
	).Scan(&libraryID, &itemUpdatedAt, &metaUpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StoredMetadata{}, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return StoredMetadata{}, nil, fmt.Errorf("metadata: update catalog_items %d: %w", itemID, err)
	}

	var snap existingRelationsSnapshot
	if prev != nil {
		snap = *prev
	} else {
		snap, err = loadExistingRelationsSnapshotTx(ctx, tx, itemID)
		if err != nil {
			return StoredMetadata{}, nil, err
		}
	}

	nextExt := normalizeExternalIDs(prepared.ExternalIDs)
	if snap.extRawCount != len(nextExt) || !maps.Equal(snap.extIDs, nextExt) {
		if err := syncItemExternalIDsTx(ctx, tx, itemID, nextExt, snap.extRawCount > 0); err != nil {
			return StoredMetadata{}, nil, err
		}
	}

	var peerIDs []int64
	nextEnt := prepareEntitiesForSync(prepared.Entities)
	if snap.entRawCount != len(nextEnt) || !slices.Equal(snap.entities, nextEnt) {
		peerIDs, err = syncItemEntitiesTx(ctx, tx, itemID, prepared.Entities, !completeScrape)
		if err != nil {
			return StoredMetadata{}, nil, err
		}
	}

	if len(prepared.Orderings) > 0 {
		byScheme := make(map[string]metacodec.Ordering, len(prepared.Orderings))
		for _, o := range prepared.Orderings {
			if !metacodec.ValidOrderingScheme(o.Scheme) {
				continue
			}
			byScheme[o.Scheme] = o
		}
		if len(byScheme) > 0 {
			schemes := make([]string, 0, len(byScheme))
			for s := range byScheme {
				schemes = append(schemes, s)
			}
			slices.Sort(schemes)
			groupNums := make([]int, len(schemes))
			itemNums := make([]int, len(schemes))
			for i, s := range schemes {
				groupNums[i] = byScheme[s].GroupNum
				itemNums[i] = byScheme[s].ItemNum
			}

			var existingParentID, existingSeriesID *int64
			_ = tx.QueryRow(ctx, `
				SELECT parent_id, series_id
				FROM catalog_orderings
				WHERE item_id = $1 AND (parent_id IS NOT NULL OR series_id IS NOT NULL)
				ORDER BY CASE scheme WHEN 'aired' THEN 0 ELSE 1 END, scheme ASC
				LIMIT 1
			`, itemID).Scan(&existingParentID, &existingSeriesID)

			tag, err := tx.Exec(ctx, upsertCatalogOrderingsMetadataSQL, itemID, existingParentID, existingSeriesID, schemes, groupNums, itemNums)
			if err != nil {
				return StoredMetadata{}, nil, fmt.Errorf("metadata: upsert catalog_orderings %d: %w", itemID, err)
			}
			if tag.RowsAffected() > 0 {
				if err := pg.RefreshContainerCountsForItemsTx(ctx, tx, []int64{itemID}); err != nil {
					return StoredMetadata{}, nil, fmt.Errorf("metadata: refresh container counts %d: %w", itemID, err)
				}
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
	}, peerIDs, nil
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

	rows, err := r.pool.Query(ctx, storedMetadataSelectSQL+` WHERE ci.library_id = $1 AND ci.deleted_at IS NULL ORDER BY ci.id ASC`, libraryID)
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
	if err := hydrateMetadataRelations(ctx, r.pool, out, itemIDs); err != nil {
		return nil, err
	}
	return out, nil
}

// ListByLibraryPage returns a single cursor-paginated page (ordered by item_id ASC)
// of canonical metadata for libraryID where item_id > afterItemID, batching
// external IDs, item_entities, and catalog_orderings hydration strictly to that page.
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

	rows, err := r.pool.Query(ctx, storedMetadataSelectSQL+`
		WHERE ci.library_id = $1
		  AND ci.deleted_at IS NULL
		  AND ci.id > $2
		ORDER BY ci.id ASC
		LIMIT $3`, libraryID, afterItemID, limit)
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
	if err := hydrateMetadataRelations(ctx, r.pool, out, itemIDs); err != nil {
		return nil, err
	}
	return out, nil
}

// GetParentSeriesExternalIDs loads external_ids from the parent series of itemID
// via catalog_orderings.series_id -> catalog_item_external_ids.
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

	rows, err := r.pool.Query(ctx, `
		WITH parent_series AS (
			SELECT co.series_id
			FROM catalog_orderings co
			WHERE co.item_id = $1 AND co.series_id IS NOT NULL
			ORDER BY CASE co.scheme WHEN 'aired' THEN 0 ELSE 1 END, co.scheme ASC
			LIMIT 1
		)
		SELECT e.provider, e.ext_id
		FROM parent_series ps
		JOIN catalog_item_external_ids e ON e.item_id = ps.series_id
		ORDER BY e.provider ASC
	`, itemID)
	if err != nil {
		return nil, fmt.Errorf("metadata: load parent series external_ids for item %d: %w", itemID, err)
	}
	defer rows.Close()

	var out map[string]string
	for rows.Next() {
		var provider, extID string
		if err := rows.Scan(&provider, &extID); err != nil {
			return nil, fmt.Errorf("metadata: scan parent series external_id: %w", err)
		}
		if provider != "" && extID != "" {
			if out == nil {
				out = make(map[string]string, 4)
			}
			out[provider] = extID
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate parent series external_ids for item %d: %w", itemID, err)
	}
	return out, nil
}

// GetImportPrecheck loads locked_fields and artwork bindings for itemID in a
// single catalog_items PK lookup without hydrating external_ids, entities, or orderings.
func (r *PGRepository) GetImportPrecheck(ctx context.Context, itemID int64) ([]string, map[string]string, error) {
	locked, artwork, _, err := r.GetSidecarImportPrecheck(ctx, itemID)
	return locked, artwork, err
}

// GetSidecarImportPrecheck loads locked_fields, artwork bindings, and persisted
// sidecar artwork file stamps for itemID in a single catalog_items PK lookup.
func (r *PGRepository) GetSidecarImportPrecheck(ctx context.Context, itemID int64) ([]string, map[string]string, map[string]PersistedSidecarArtworkStamp, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if itemID <= 0 {
		return nil, nil, nil, ErrInvalidItemID
	}
	if err := r.ensurePool(); err != nil {
		return nil, nil, nil, err
	}

	var (
		lockedFields []string
		artworkRaw   []byte
		stampsRaw    []byte
	)
	err := r.pool.QueryRow(
		ctx,
		`SELECT locked_fields, artwork, extra->'_sidecar_artwork_stamps' FROM catalog_items WHERE id = $1`,
		itemID,
	).Scan(&lockedFields, &artworkRaw, &stampsRaw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return nil, nil, nil, fmt.Errorf("metadata: precheck item %d: %w", itemID, err)
	}

	var artwork map[string]string
	if len(artworkRaw) > 0 {
		var m map[string]string
		if err := json.Unmarshal(artworkRaw, &m); err != nil {
			return nil, nil, nil, fmt.Errorf("metadata: unmarshal precheck artwork %d: %w", itemID, err)
		}
		if len(m) > 0 {
			artwork = m
		}
	}
	var artStamps map[string]PersistedSidecarArtworkStamp
	if len(stampsRaw) > 0 {
		var m map[string]PersistedSidecarArtworkStamp
		if err := json.Unmarshal(stampsRaw, &m); err == nil && len(m) > 0 {
			artStamps = m
		}
	}
	return normalizeLockedFields(lockedFields), artwork, artStamps, nil
}

// GetScrapePrecheck loads only the item core fields, field locks, artwork map,
// item external IDs, and (for seasons/episodes) parent series external IDs in a
// single PostgreSQL query, avoiding full entity/overview hydration before TMDB calls.
func (r *PGRepository) GetScrapePrecheck(ctx context.Context, itemID int64) (ScrapePrecheck, error) {
	if err := ctx.Err(); err != nil {
		return ScrapePrecheck{}, err
	}
	if itemID <= 0 {
		return ScrapePrecheck{}, ErrInvalidItemID
	}
	if err := r.ensurePool(); err != nil {
		return ScrapePrecheck{}, err
	}

	var (
		out          ScrapePrecheck
		releaseYear  int16
		lockedFields []string
		artworkRaw   []byte
		extIDsRaw    []byte
		parentIDsRaw []byte
	)
	err := r.pool.QueryRow(ctx, `
		SELECT
			ci.kind,
			ci.title,
			COALESCE(ci.release_year, 0),
			ci.locked_fields,
			ci.artwork,
			COALESCE((
				SELECT jsonb_object_agg(e.provider, e.ext_id)
				FROM catalog_item_external_ids e
				WHERE e.item_id = ci.id
			), '{}'::jsonb),
			COALESCE((
				SELECT jsonb_object_agg(pe.provider, pe.ext_id)
				FROM catalog_item_external_ids pe
				WHERE pe.item_id = (
					SELECT co.series_id
					FROM catalog_orderings co
					WHERE co.item_id = ci.id AND co.series_id IS NOT NULL
					ORDER BY CASE co.scheme WHEN 'aired' THEN 0 ELSE 1 END, co.scheme ASC
					LIMIT 1
				)
			), '{}'::jsonb)
		FROM catalog_items ci
		WHERE ci.id = $1`,
		itemID,
	).Scan(&out.Kind, &out.Title, &releaseYear, &lockedFields, &artworkRaw, &extIDsRaw, &parentIDsRaw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ScrapePrecheck{}, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return ScrapePrecheck{}, fmt.Errorf("metadata: scrape precheck item %d: %w", itemID, err)
	}

	out.ReleaseYear = int(releaseYear)
	out.LockedFields = normalizeLockedFields(lockedFields)
	if len(artworkRaw) > 0 {
		var m map[string]string
		if err := json.Unmarshal(artworkRaw, &m); err != nil {
			return ScrapePrecheck{}, fmt.Errorf("metadata: unmarshal scrape precheck artwork %d: %w", itemID, err)
		}
		if len(m) > 0 {
			out.Artwork = m
		}
	}
	if len(extIDsRaw) > 0 {
		var m map[string]string
		if err := json.Unmarshal(extIDsRaw, &m); err != nil {
			return ScrapePrecheck{}, fmt.Errorf("metadata: unmarshal scrape precheck external_ids %d: %w", itemID, err)
		}
		if len(m) > 0 {
			out.ExternalIDs = m
		}
	}
	if len(parentIDsRaw) > 0 {
		var m map[string]string
		if err := json.Unmarshal(parentIDsRaw, &m); err != nil {
			return ScrapePrecheck{}, fmt.Errorf("metadata: unmarshal scrape precheck parent external_ids %d: %w", itemID, err)
		}
		if len(m) > 0 {
			out.ParentExternalIDs = m
		}
	}
	return out, nil
}

// BackfillParentSeriesTMDBID persists tmdbSeriesID as provider='tmdb' on the
// parent series of childItemID when the parent series does not yet have one.
func (r *PGRepository) BackfillParentSeriesTMDBID(ctx context.Context, childItemID int64, tmdbSeriesID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tmdbSeriesID = strings.TrimSpace(tmdbSeriesID)
	if childItemID <= 0 || tmdbSeriesID == "" {
		return nil
	}
	if err := r.ensurePool(); err != nil {
		return err
	}

	_, err := r.pool.Exec(ctx, `
		INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
		SELECT co.series_id, 'tmdb', $2
		FROM catalog_orderings co
		JOIN catalog_items ps ON ps.id = co.series_id AND ps.deleted_at IS NULL
		WHERE co.item_id = $1
		  AND co.series_id IS NOT NULL
		ORDER BY CASE co.scheme WHEN 'aired' THEN 0 ELSE 1 END, co.scheme ASC
		LIMIT 1
		ON CONFLICT (item_id, provider) DO NOTHING
	`, childItemID, tmdbSeriesID)
	if err != nil {
		return fmt.Errorf("metadata: backfill parent series tmdb id for item %d: %w", childItemID, err)
	}
	return nil
}

// NeedsGeneratedArtwork reports whether itemID has at least one unlocked empty
// (or, when allowReplaceAuto is true, previously auto-generated) poster/backdrop slot.
func (r *PGRepository) NeedsGeneratedArtwork(ctx context.Context, itemID int64, allowReplaceAuto bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if itemID <= 0 {
		return false, ErrInvalidItemID
	}
	if err := r.ensurePool(); err != nil {
		return false, err
	}
	var (
		lockedFields []string
		artworkRaw   []byte
		autoSlotsRaw []byte
	)
	err := r.pool.QueryRow(ctx,
		`SELECT locked_fields, artwork, extra->'_auto_artwork_slots'
		 FROM catalog_items
		 WHERE id = $1 AND deleted_at IS NULL`,
		itemID,
	).Scan(&lockedFields, &artworkRaw, &autoSlotsRaw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("metadata: precheck generated artwork %d: %w", itemID, err)
	}
	if isFieldLocked(normalizeLockedFields(lockedFields), "artwork") {
		return false, nil
	}
	var artwork, autoSlots map[string]string
	if len(artworkRaw) > 0 {
		_ = json.Unmarshal(artworkRaw, &artwork)
	}
	if len(autoSlotsRaw) > 0 {
		_ = json.Unmarshal(autoSlotsRaw, &autoSlots)
	}
	for _, slot := range []string{"poster", "backdrop"} {
		cur := artwork[slot]
		if cur == "" {
			return true, nil
		}
		if allowReplaceAuto && autoSlots[slot] != "" && cur == autoSlots[slot] {
			return true, nil
		}
	}
	return false, nil
}

// BindGeneratedArtwork atomically binds blobKey onto unlocked empty (or, when
// allowReplaceAuto is true, previously auto-generated) poster and backdrop slots
// on itemID without adding "artwork" to locked_fields.
func (r *PGRepository) BindGeneratedArtwork(ctx context.Context, itemID int64, blobKey string, allowReplaceAuto bool) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if itemID <= 0 {
		return 0, false, ErrInvalidItemID
	}
	if err := r.ensurePool(); err != nil {
		return 0, false, err
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("metadata: begin generated artwork tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		libraryID    int64
		lockedFields []string
		artworkRaw   []byte
		autoSlotsRaw []byte
	)
	err = tx.QueryRow(ctx,
		`SELECT library_id, locked_fields, artwork, extra->'_auto_artwork_slots'
		 FROM catalog_items
		 WHERE id = $1 AND deleted_at IS NULL
		 FOR UPDATE`,
		itemID,
	).Scan(&libraryID, &lockedFields, &artworkRaw, &autoSlotsRaw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("metadata: lock item %d for generated artwork: %w", itemID, err)
	}
	if isFieldLocked(normalizeLockedFields(lockedFields), "artwork") {
		return libraryID, false, nil
	}

	artwork := make(map[string]string, 2)
	if len(artworkRaw) > 0 {
		_ = json.Unmarshal(artworkRaw, &artwork)
	}
	autoSlots := make(map[string]string, 2)
	if len(autoSlotsRaw) > 0 {
		_ = json.Unmarshal(autoSlotsRaw, &autoSlots)
	}

	changed := false
	for _, slot := range []string{"poster", "backdrop"} {
		cur := artwork[slot]
		isPrevAuto := autoSlots[slot] != "" && cur == autoSlots[slot]
		if cur == "" || (allowReplaceAuto && isPrevAuto) {
			if cur != blobKey {
				artwork[slot] = blobKey
				autoSlots[slot] = blobKey
				changed = true
			}
		} else if !isPrevAuto {
			delete(autoSlots, slot)
		}
	}
	if !changed {
		return libraryID, false, nil
	}

	artworkJSON, err := marshalJSONObject(artwork)
	if err != nil {
		return 0, false, err
	}
	autoSlotsJSON, err := marshalJSONObject(autoSlots)
	if err != nil {
		return 0, false, err
	}

	if _, err := tx.Exec(ctx,
		`UPDATE catalog_items
		 SET artwork    = $2::jsonb,
		     extra      = jsonb_set(COALESCE(extra, '{}'::jsonb), '{_auto_artwork_slots}', $3::jsonb, true),
		     updated_at = now()
		 WHERE id = $1 AND deleted_at IS NULL`,
		itemID, string(artworkJSON), string(autoSlotsJSON),
	); err != nil {
		return 0, false, fmt.Errorf("metadata: update generated artwork %d: %w", itemID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, fmt.Errorf("metadata: commit generated artwork %d: %w", itemID, err)
	}
	return libraryID, true, nil
}

func normalizeExternalIDs(externalIDs map[string]string) map[string]string {
	if len(externalIDs) == 0 {
		return nil
	}
	var norm map[string]string
	for k, v := range externalIDs {
		provider := strings.ToLower(strings.TrimSpace(k))
		extID := strings.TrimSpace(v)
		if provider == "" || extID == "" {
			continue
		}
		if norm == nil {
			norm = make(map[string]string, len(externalIDs))
		}
		norm[provider] = extID
	}
	return norm
}

func syncItemExternalIDsTx(ctx context.Context, tx pgx.Tx, itemID int64, norm map[string]string, clearExisting bool) error {
	if clearExisting {
		if _, err := tx.Exec(ctx, `DELETE FROM catalog_item_external_ids WHERE item_id = $1`, itemID); err != nil {
			return fmt.Errorf("metadata: clear catalog_item_external_ids %d: %w", itemID, err)
		}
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
