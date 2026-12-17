package metadata

import (
	"context"
	"errors"
	"slices"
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
	// under an exclusive PostgreSQL FOR UPDATE row lock so concurrent manual
	// edits and background imports/scrapes cannot clobber each other.
	Update(ctx context.Context, itemID int64, fn UpdateFunc) (StoredMetadata, error)
	// UpdateFromProvider also completes pending online scraping in the same transaction.
	UpdateFromProvider(ctx context.Context, itemID int64, fn UpdateFunc) (StoredMetadata, error)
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
