package metadata

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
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
