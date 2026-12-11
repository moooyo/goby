package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/textfold"
)

const (
	extraParentalRatingLabelKey = "_parental_rating_label"

	// DefaultExportPageSize bounds per-page hydration during streaming cursor-paginated
	// metadata exports so RAM stays O(1) regardless of library size.
	DefaultExportPageSize = 250
)

var (
	// ErrNotFound is returned when a catalog item or sidecar metadata cannot be found.
	ErrNotFound = errors.New("metadata: not found")

	// ErrInvalidItemID is returned when a non-positive catalog item ID is supplied.
	ErrInvalidItemID = errors.New("metadata: invalid item id")

	// ErrInvalidImage is returned when artwork bytes fail magic-header validation.
	ErrInvalidImage = errors.New("metadata: invalid image header")

	// ErrUnknownScraper is returned when a requested built-in scraper is not registered.
	ErrUnknownScraper = errors.New("metadata: unknown scraper")
)

// StoredMetadata holds the canonical goby.meta.v1 metadata document alongside
// admin field locks and persistence metadata for one catalog item.
type StoredMetadata struct {
	ItemID       int64                       `json:"item_id"`
	LibraryID    int64                       `json:"library_id,omitempty"`
	Canonical    metacodec.CanonicalMetadata `json:"canonical"`
	LockedFields []string                    `json:"locked_fields,omitempty"`
	UpdatedAt    time.Time                   `json:"updated_at"`
}

// Clone returns a deep copy of StoredMetadata so callers cannot race with
// repository internals.
func (m StoredMetadata) Clone() StoredMetadata {
	return StoredMetadata{
		ItemID:       m.ItemID,
		LibraryID:    m.LibraryID,
		Canonical:    m.Canonical.Clone(),
		LockedFields: slices.Clone(m.LockedFields),
		UpdatedAt:    m.UpdatedAt,
	}
}

// UpdateFunc atomically transforms the currently locked StoredMetadata into the
// canonical document and locked_fields to persist. When no metadata record
// exists yet (exists == false), existing contains only ItemID and LibraryID.
type UpdateFunc func(existing StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error)

// Repository persists canonical metadata documents, locked_fields, normalized
// core columns on catalog_items, and related entity associations.
type Repository interface {
	Get(ctx context.Context, itemID int64) (StoredMetadata, error)
	Save(ctx context.Context, itemID int64, doc metacodec.CanonicalMetadata, lockedFields []string) (StoredMetadata, error)
	// Update atomically reads, transforms via fn, and persists metadata for itemID
	// under an exclusive per-item lock (or PostgreSQL FOR UPDATE row lock) so
	// concurrent manual edits and background imports/scrapes cannot clobber each other.
	Update(ctx context.Context, itemID int64, fn UpdateFunc) (StoredMetadata, error)
	ListByLibrary(ctx context.Context, libraryID int64) ([]StoredMetadata, error)
	// ListByLibraryPage returns up to limit stored metadata records in libraryID
	// with ItemID strictly greater than afterItemID, ordered by ItemID ASC,
	// hydrating entities and orderings strictly for that single page.
	ListByLibraryPage(ctx context.Context, libraryID, afterItemID int64, limit int) ([]StoredMetadata, error)
}

// ParentSeriesExternalIDResolver is an optional Repository extension that
// resolves external_ids from an episode or season's parent series item so
// scrapers can reuse the parent series ID directly without redundant searches.
type ParentSeriesExternalIDResolver interface {
	GetParentSeriesExternalIDs(ctx context.Context, itemID int64) (map[string]string, error)
}

// MemoryRepository is a thread-safe in-memory Repository implementation for
// unit tests and single-process verification without PostgreSQL.
type MemoryRepository struct {
	mu          sync.RWMutex
	items       map[int64]StoredMetadata
	itemLibrary map[int64]int64
	itemSeries  map[int64]int64
	now         func() time.Time
}

var (
	_ Repository                     = (*MemoryRepository)(nil)
	_ ParentSeriesExternalIDResolver = (*MemoryRepository)(nil)
)

// NewMemoryRepository creates an empty thread-safe MemoryRepository.
func NewMemoryRepository() *MemoryRepository {
	return &MemoryRepository{
		items:       make(map[int64]StoredMetadata),
		itemLibrary: make(map[int64]int64),
		itemSeries:  make(map[int64]int64),
		now:         time.Now,
	}
}

// SetClock overrides the clock used to timestamp UpdatedAt values. Passing nil
// restores time.Now.
func (r *MemoryRepository) SetClock(now func() time.Time) {
	r.mu.Lock()
	if now == nil {
		r.now = time.Now
	} else {
		r.now = now
	}
	r.mu.Unlock()
}

// SetItemLibrary associates itemID with libraryID so ListByLibrary and
// CatalogDeltaEvent notifications reflect library membership.
func (r *MemoryRepository) SetItemLibrary(itemID, libraryID int64) {
	if itemID <= 0 {
		return
	}
	r.mu.Lock()
	r.itemLibrary[itemID] = libraryID
	if existing, ok := r.items[itemID]; ok {
		existing.LibraryID = libraryID
		r.items[itemID] = existing
	}
	r.mu.Unlock()
}

// SetItemSeries associates an episode or season itemID with its parent seriesID
// so GetParentSeriesExternalIDs can reuse series-level external IDs during scrapes.
func (r *MemoryRepository) SetItemSeries(itemID, seriesID int64) {
	if itemID <= 0 || seriesID <= 0 {
		return
	}
	r.mu.Lock()
	if r.itemSeries == nil {
		r.itemSeries = make(map[int64]int64)
	}
	r.itemSeries[itemID] = seriesID
	r.mu.Unlock()
}

// GetParentSeriesExternalIDs returns a clone of the parent series' external_ids
// for itemID when an association exists.
func (r *MemoryRepository) GetParentSeriesExternalIDs(ctx context.Context, itemID int64) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if itemID <= 0 {
		return nil, ErrInvalidItemID
	}
	r.mu.RLock()
	seriesID := r.itemSeries[itemID]
	var ext map[string]string
	if seriesID > 0 {
		if rec, ok := r.items[seriesID]; ok && len(rec.Canonical.ExternalIDs) > 0 {
			ext = maps.Clone(rec.Canonical.ExternalIDs)
		}
	}
	r.mu.RUnlock()
	return ext, nil
}

// Get retrieves the stored canonical metadata for itemID.
func (r *MemoryRepository) Get(ctx context.Context, itemID int64) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}

	r.mu.RLock()
	rec, ok := r.items[itemID]
	r.mu.RUnlock()
	if !ok {
		return StoredMetadata{}, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
	}
	return rec.Clone(), nil
}

// Save validates and stores doc and lockedFields for itemID.
func (r *MemoryRepository) Save(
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

	prepared, err := prepareCanonicalDoc(doc)
	if err != nil {
		return StoredMetadata{}, err
	}
	locks := normalizeLockedFields(lockedFields)

	r.mu.Lock()
	ts := r.now().UTC()
	libID := r.itemLibrary[itemID]
	rec := StoredMetadata{
		ItemID:       itemID,
		LibraryID:    libID,
		Canonical:    prepared,
		LockedFields: locks,
		UpdatedAt:    ts,
	}
	r.items[itemID] = rec
	r.mu.Unlock()

	return rec.Clone(), nil
}

// Update atomically reads, transforms via fn, and stores metadata for itemID
// under the repository's write lock so concurrent updates never race.
func (r *MemoryRepository) Update(ctx context.Context, itemID int64, fn UpdateFunc) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if fn == nil {
		return StoredMetadata{}, errors.New("metadata: nil update function")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	rec, exists := r.items[itemID]
	var existing StoredMetadata
	if exists {
		existing = rec.Clone()
	} else {
		existing = StoredMetadata{
			ItemID:    itemID,
			LibraryID: r.itemLibrary[itemID],
		}
	}

	doc, lockedFields, err := fn(existing, exists)
	if err != nil {
		return StoredMetadata{}, err
	}

	prepared, err := prepareCanonicalDoc(doc)
	if err != nil {
		return StoredMetadata{}, err
	}
	locks := normalizeLockedFields(lockedFields)

	ts := r.now().UTC()
	libID := r.itemLibrary[itemID]
	if libID == 0 {
		libID = existing.LibraryID
	}
	updated := StoredMetadata{
		ItemID:       itemID,
		LibraryID:    libID,
		Canonical:    prepared,
		LockedFields: locks,
		UpdatedAt:    ts,
	}
	r.items[itemID] = updated
	return updated.Clone(), nil
}

// ListByLibrary returns all stored metadata records belonging to libraryID in
// deterministic ascending ItemID order.
func (r *MemoryRepository) ListByLibrary(ctx context.Context, libraryID int64) ([]StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	r.mu.RLock()
	out := make([]StoredMetadata, 0)
	for id, rec := range r.items {
		libID := rec.LibraryID
		if libID == 0 {
			libID = r.itemLibrary[id]
		}
		if libID == libraryID {
			cp := rec.Clone()
			cp.LibraryID = libID
			out = append(out, cp)
		}
	}
	r.mu.RUnlock()

	slices.SortFunc(out, func(a, b StoredMetadata) int {
		switch {
		case a.ItemID < b.ItemID:
			return -1
		case a.ItemID > b.ItemID:
			return 1
		default:
			return 0
		}
	})
	return out, nil
}

// ListByLibraryPage returns up to limit stored metadata records belonging to
// libraryID with ItemID > afterItemID, ordered by ItemID ASC.
func (r *MemoryRepository) ListByLibraryPage(
	ctx context.Context,
	libraryID, afterItemID int64,
	limit int,
) ([]StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = DefaultExportPageSize
	}

	r.mu.RLock()
	matchedIDs := make([]int64, 0)
	for id, rec := range r.items {
		if id <= afterItemID {
			continue
		}
		libID := rec.LibraryID
		if libID == 0 {
			libID = r.itemLibrary[id]
		}
		if libID == libraryID {
			matchedIDs = append(matchedIDs, id)
		}
	}
	slices.Sort(matchedIDs)
	if len(matchedIDs) > limit {
		matchedIDs = matchedIDs[:limit]
	}
	out := make([]StoredMetadata, 0, len(matchedIDs))
	for _, id := range matchedIDs {
		cp := r.items[id].Clone()
		cp.LibraryID = libraryID
		out = append(out, cp)
	}
	r.mu.RUnlock()
	return out, nil
}

// PGRepository implements Repository against Goby's RFC v1.2 PostgreSQL 17
// schema (catalog_items, catalog_metadata, entities, item_entities, and
// catalog_orderings).
type PGRepository struct {
	pool *pgxpool.Pool
}

var (
	_ Repository                     = (*PGRepository)(nil)
	_ ParentSeriesExternalIDResolver = (*PGRepository)(nil)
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

	var searchParts []string
	if s := strings.TrimSpace(prepared.Title); s != "" {
		searchParts = append(searchParts, s)
	}
	if s := strings.TrimSpace(prepared.OriginalTitle); s != "" {
		searchParts = append(searchParts, s)
	}
	if prepared.ReleaseYear > 0 {
		searchParts = append(searchParts, strconv.Itoa(prepared.ReleaseYear))
	}
	if len(prepared.Tags) > 0 {
		searchParts = append(searchParts, strings.Join(prepared.Tags, " "))
	}
	if len(prepared.Genres) > 0 {
		searchParts = append(searchParts, strings.Join(prepared.Genres, " "))
	}
	searchText := textfold.NormalizeSearchText(strings.Join(searchParts, " "))

	var libraryID int64
	var itemUpdatedAt time.Time
	err = tx.QueryRow(ctx, `
		UPDATE catalog_items
		SET
			kind             = CASE WHEN $2 <> '' THEN $2 ELSE kind END,
			canonical_key    = CASE WHEN $3 <> '' THEN $3 ELSE canonical_key END,
			title            = CASE WHEN $4 <> '' THEN $4 ELSE title END,
			sort_title       = CASE
				WHEN $5 <> '' THEN $5
				WHEN $4 <> '' AND sort_title = '' THEN $4
				ELSE sort_title
			END,
			original_title   = $6,
			release_year     = $7,
			premiere_date    = $8,
			parental_rating  = $9,
			community_rating = $10,
			search_text      = CASE WHEN $11 <> '' THEN $11 ELSE search_text END,
			updated_at       = now()
		WHERE id = $1
		RETURNING library_id, updated_at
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
		searchText,
	).Scan(&libraryID, &itemUpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return StoredMetadata{}, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return StoredMetadata{}, fmt.Errorf("metadata: update catalog_items %d: %w", itemID, err)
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
	genres := nonNilStringSlice(prepared.Genres)
	tags := nonNilStringSlice(prepared.Tags)
	locksArr := nonNilStringSlice(locks)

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

	if err := syncItemEntitiesTx(ctx, tx, itemID, prepared.Entities); err != nil {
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

type pgQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func (r *PGRepository) loadEntities(ctx context.Context, itemIDs []int64) (map[int64][]metacodec.EntityRef, error) {
	return loadEntitiesFrom(ctx, r.pool, itemIDs)
}

func loadEntitiesFrom(ctx context.Context, q pgQuerier, itemIDs []int64) (map[int64][]metacodec.EntityRef, error) {
	rows, err := q.Query(ctx, `
		SELECT
			ie.item_id,
			e.kind,
			e.name,
			ie.role,
			ie.character_name,
			ie.sort_order
		FROM item_entities ie
		JOIN entities e ON e.id = ie.entity_id
		WHERE ie.item_id = ANY($1)
		ORDER BY ie.item_id ASC, ie.sort_order ASC, e.id ASC
	`, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("metadata: load item_entities: %w", err)
	}
	defer rows.Close()

	res := make(map[int64][]metacodec.EntityRef, len(itemIDs))
	for rows.Next() {
		var (
			itemID int64
			ref    metacodec.EntityRef
		)
		if err := rows.Scan(&itemID, &ref.Kind, &ref.Name, &ref.Role, &ref.Character, &ref.SortOrder); err != nil {
			return nil, fmt.Errorf("metadata: scan item_entity: %w", err)
		}
		res[itemID] = append(res[itemID], ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate item_entities: %w", err)
	}
	return res, nil
}

func (r *PGRepository) loadOrderings(ctx context.Context, itemIDs []int64) (map[int64][]metacodec.Ordering, error) {
	return loadOrderingsFrom(ctx, r.pool, itemIDs)
}

func loadOrderingsFrom(ctx context.Context, q pgQuerier, itemIDs []int64) (map[int64][]metacodec.Ordering, error) {
	rows, err := q.Query(ctx, `
		SELECT item_id, scheme, group_num, item_num
		FROM catalog_orderings
		WHERE item_id = ANY($1)
		ORDER BY item_id ASC, scheme ASC
	`, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("metadata: load catalog_orderings: %w", err)
	}
	defer rows.Close()

	res := make(map[int64][]metacodec.Ordering, len(itemIDs))
	for rows.Next() {
		var (
			itemID int64
			ord    metacodec.Ordering
		)
		if err := rows.Scan(&itemID, &ord.Scheme, &ord.GroupNum, &ord.ItemNum); err != nil {
			return nil, fmt.Errorf("metadata: scan catalog_ordering: %w", err)
		}
		res[itemID] = append(res[itemID], ord)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: iterate catalog_orderings: %w", err)
	}
	return res, nil
}

type preparedEntity struct {
	kind      string
	name      string
	normName  string
	role      string
	character string
	sortOrder int
}

type entityLookupKey struct {
	kind     string
	normName string
}

// prepareEntitiesForSync normalizes, deduplicates, and deterministically sorts
// entities by (kind, norm_name, role, sort_order) so concurrent metadata_import
// transactions always acquire row locks on the shared entities table in identical
// global order, eliminating PostgreSQL deadlocks.
func prepareEntitiesForSync(entities []metacodec.EntityRef) []preparedEntity {
	if len(entities) == 0 {
		return nil
	}
	type dedupKey struct {
		kind      string
		normName  string
		role      string
		sortOrder int
	}
	seen := make(map[dedupKey]struct{}, len(entities))
	out := make([]preparedEntity, 0, len(entities))
	for _, e := range entities {
		name := strings.TrimSpace(e.Name)
		if name == "" || !metacodec.ValidEntityKind(e.Kind) {
			continue
		}
		normName := strings.ToLower(name)
		role := strings.TrimSpace(e.Role)
		character := strings.TrimSpace(e.Character)
		dk := dedupKey{
			kind:      e.Kind,
			normName:  normName,
			role:      role,
			sortOrder: e.SortOrder,
		}
		if _, dup := seen[dk]; dup {
			continue
		}
		seen[dk] = struct{}{}
		out = append(out, preparedEntity{
			kind:      e.Kind,
			name:      name,
			normName:  normName,
			role:      role,
			character: character,
			sortOrder: e.SortOrder,
		})
	}
	slices.SortFunc(out, func(a, b preparedEntity) int {
		if a.kind != b.kind {
			return strings.Compare(a.kind, b.kind)
		}
		if a.normName != b.normName {
			return strings.Compare(a.normName, b.normName)
		}
		if a.role != b.role {
			return strings.Compare(a.role, b.role)
		}
		switch {
		case a.sortOrder < b.sortOrder:
			return -1
		case a.sortOrder > b.sortOrder:
			return 1
		default:
			return 0
		}
	})
	return out
}

func syncItemEntitiesTx(ctx context.Context, tx pgx.Tx, itemID int64, entities []metacodec.EntityRef) error {
	if _, err := tx.Exec(ctx, `DELETE FROM item_entities WHERE item_id = $1`, itemID); err != nil {
		return fmt.Errorf("metadata: clear item_entities %d: %w", itemID, err)
	}
	sorted := prepareEntitiesForSync(entities)
	if len(sorted) == 0 {
		return nil
	}

	entityIDs := make(map[entityLookupKey]int64, len(sorted))
	for _, e := range sorted {
		lk := entityLookupKey{kind: e.kind, normName: e.normName}
		entityID, exists := entityIDs[lk]
		if !exists {
			if err := tx.QueryRow(ctx, `
				INSERT INTO entities (kind, name, norm_name)
				VALUES ($1, $2, $3)
				ON CONFLICT (kind, norm_name) DO UPDATE SET name = EXCLUDED.name
				RETURNING id
			`, e.kind, e.name, e.normName).Scan(&entityID); err != nil {
				return fmt.Errorf("metadata: upsert entity (%s, %q): %w", e.kind, e.name, err)
			}
			entityIDs[lk] = entityID
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO item_entities (item_id, entity_id, role, character_name, sort_order)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (item_id, entity_id, role, sort_order) DO UPDATE
			SET character_name = EXCLUDED.character_name
		`, itemID, entityID, e.role, e.character, e.sortOrder); err != nil {
			return fmt.Errorf("metadata: insert item_entity %d->%d: %w", itemID, entityID, err)
		}
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanStoredMetadataRow(row rowScanner) (StoredMetadata, error) {
	var (
		stored          StoredMetadata
		formatVersion   int
		releaseYear     *int16
		premiereDate    *time.Time
		parentalRating  *int16
		communityRating *float32
		itemUpdatedAt   time.Time
		metaUpdatedAt   *time.Time
		studios         []string
		genres          []string
		tags            []string
		extRaw          []byte
		ratingsRaw      []byte
		artworkRaw      []byte
		extraRaw        []byte
		lockedFields    []string
	)

	err := row.Scan(
		&stored.ItemID,
		&stored.LibraryID,
		&stored.Canonical.Kind,
		&stored.Canonical.CanonicalKey,
		&stored.Canonical.Title,
		&stored.Canonical.SortTitle,
		&stored.Canonical.OriginalTitle,
		&releaseYear,
		&premiereDate,
		&parentalRating,
		&communityRating,
		&itemUpdatedAt,
		&formatVersion,
		&stored.Canonical.Overview,
		&stored.Canonical.Tagline,
		&studios,
		&genres,
		&tags,
		&extRaw,
		&ratingsRaw,
		&artworkRaw,
		&extraRaw,
		&lockedFields,
		&metaUpdatedAt,
	)
	if err != nil {
		return StoredMetadata{}, err
	}

	stored.Canonical.Format = metacodec.FormatTag
	if formatVersion <= 0 {
		formatVersion = metacodec.FormatVersion
	}
	stored.Canonical.Version = formatVersion

	if releaseYear != nil {
		stored.Canonical.ReleaseYear = int(*releaseYear)
	}
	if premiereDate != nil {
		stored.Canonical.PremiereDate = premiereDate.UTC().Format("2006-01-02")
	}
	if communityRating != nil {
		stored.Canonical.CommunityRating = float64(*communityRating)
	}
	if len(studios) > 0 {
		stored.Canonical.Studios = studios
	}
	if len(genres) > 0 {
		stored.Canonical.Genres = genres
	}
	if len(tags) > 0 {
		stored.Canonical.Tags = tags
	}
	if len(extRaw) > 0 {
		var m map[string]string
		if err := json.Unmarshal(extRaw, &m); err != nil {
			return StoredMetadata{}, fmt.Errorf("unmarshal external_ids: %w", err)
		}
		if len(m) > 0 {
			stored.Canonical.ExternalIDs = m
		}
	}
	if len(ratingsRaw) > 0 {
		var m map[string]float64
		if err := json.Unmarshal(ratingsRaw, &m); err != nil {
			return StoredMetadata{}, fmt.Errorf("unmarshal ratings: %w", err)
		}
		if len(m) > 0 {
			stored.Canonical.Ratings = m
		}
	}
	if len(artworkRaw) > 0 {
		var m map[string]string
		if err := json.Unmarshal(artworkRaw, &m); err != nil {
			return StoredMetadata{}, fmt.Errorf("unmarshal artwork: %w", err)
		}
		if len(m) > 0 {
			stored.Canonical.Artwork = m
		}
	}
	if len(extraRaw) > 0 {
		var m map[string]any
		if err := json.Unmarshal(extraRaw, &m); err != nil {
			return StoredMetadata{}, fmt.Errorf("unmarshal extra: %w", err)
		}
		if label, ok := m[extraParentalRatingLabelKey].(string); ok {
			stored.Canonical.ParentalRating = label
			delete(m, extraParentalRatingLabelKey)
		}
		if len(m) > 0 {
			stored.Canonical.Extra = m
		}
	}
	if stored.Canonical.ParentalRating == "" && parentalRating != nil {
		stored.Canonical.ParentalRating = strconv.Itoa(int(*parentalRating))
	}

	stored.LockedFields = normalizeLockedFields(lockedFields)
	if metaUpdatedAt != nil {
		stored.UpdatedAt = metaUpdatedAt.UTC()
	} else {
		stored.UpdatedAt = itemUpdatedAt.UTC()
	}
	return stored, nil
}

func prepareCanonicalDoc(doc metacodec.CanonicalMetadata) (metacodec.CanonicalMetadata, error) {
	out := doc.Clone()
	if out.Format == "" {
		out.Format = metacodec.FormatTag
	}
	if out.Version == 0 {
		out.Version = metacodec.FormatVersion
	}
	if err := out.Validate(); err != nil {
		return metacodec.CanonicalMetadata{}, err
	}
	return out, nil
}

func normalizeFieldName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	switch s {
	case "canonicalkey":
		return "canonical_key"
	case "sorttitle":
		return "sort_title"
	case "originaltitle":
		return "original_title"
	case "releaseyear", "year":
		return "release_year"
	case "premieredate", "premiered":
		return "premiere_date"
	case "parentalrating", "mpaa":
		return "parental_rating"
	case "communityrating":
		return "community_rating"
	case "externalids":
		return "external_ids"
	default:
		return s
	}
}

func normalizeLockedFields(fields []string) []string {
	if len(fields) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		norm := normalizeFieldName(f)
		if norm == "" {
			continue
		}
		if _, exists := seen[norm]; exists {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func nonNilStringSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func marshalJSONObject(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if string(raw) == "null" {
		return []byte("{}"), nil
	}
	return raw, nil
}

func parsePremiereDate(raw string) *time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			u := t.UTC()
			return &u
		}
	}
	return nil
}

func parseParentalRatingScore(raw string) *int16 {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return nil
	}
	for _, prefix := range []string{"RATED ", "USA-", "US-", "US:"} {
		s = strings.TrimPrefix(s, prefix)
	}
	s = strings.TrimSpace(s)

	numCandidate := strings.TrimSuffix(s, "+")
	if n, err := strconv.Atoi(numCandidate); err == nil && n >= 0 && n <= 100 {
		v := int16(n)
		return &v
	}

	var score int16
	switch s {
	case "G", "TV-G", "TV-Y", "ALL", "U", "APPROVED", "PASSED":
		score = 0
	case "TV-Y7", "TV-Y7-FV":
		score = 7
	case "PG", "TV-PG":
		score = 10
	case "PG-13", "PG13":
		score = 13
	case "TV-14":
		score = 14
	case "R":
		score = 17
	case "NC-17", "NC17", "TV-MA", "X", "XXX":
		score = 18
	default:
		return nil
	}
	return &score
}
