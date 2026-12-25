package catalog

import (
	"context"
	"errors"

	"github.com/moooyo/goby/internal/core/catalog/identitygraph"
)

// Identity graph domain errors.
var (
	ErrInvalidMerge             = identitygraph.ErrInvalidMerge
	ErrCannotSplitSingleVersion = identitygraph.ErrCannotSplitSingleVersion
	ErrUnsupportedIdentityGraph = identitygraph.ErrUnsupportedIdentityGraph
)

// MergeResult summarizes a transactional lossless identity merge.
type MergeResult = identitygraph.MergeResult

// SplitResult summarizes a transactional lossless version split into a new catalog item.
type SplitResult = identitygraph.SplitResult

// IdentityGraphRepository persists transactional item merges, version splits,
// and normalized external-ID lookups.
type IdentityGraphRepository interface {
	MergeItems(ctx context.Context, targetItemID int64, sourceItemIDs []int64) (MergeResult, []int64, error)
	SplitVersion(ctx context.Context, sourceItemID int64, versionID int64, newTitle string) (SplitResult, error)
	FindItemsByExternalID(ctx context.Context, libraryID int64, provider, extID string) ([]int64, error)
}

var _ IdentityGraphRepository = (*PGRepository)(nil)

func mapIdentityGraphErr(err error) error {
	if errors.Is(err, identitygraph.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

// MergeItems transactionally merges sourceItemIDs into targetItemID, re-parenting
// media versions, losslessly combining user_item_state, re-pointing collection entries,
// unioning external IDs, refreshing container rollups in set-based SQL, and deleting
// obsolete source catalog_items.
func (r *PGRepository) MergeItems(ctx context.Context, targetItemID int64, sourceItemIDs []int64) (MergeResult, []int64, error) {
	if err := r.ensurePool(); err != nil {
		return MergeResult{}, nil, err
	}
	res, users, err := identitygraph.MergeItems(ctx, r.pool, targetItemID, sourceItemIDs)
	return res, users, mapIdentityGraphErr(err)
}

// SplitVersion detaches versionID from sourceItemID into a newly created catalog item
// in the same library and kind, copying catalog_orderings and user_item_state losslessly.
func (r *PGRepository) SplitVersion(ctx context.Context, sourceItemID int64, versionID int64, newTitle string) (SplitResult, error) {
	if err := r.ensurePool(); err != nil {
		return SplitResult{}, err
	}
	res, err := identitygraph.SplitVersion(ctx, r.pool, sourceItemID, versionID, newTitle)
	return res, mapIdentityGraphErr(err)
}

// FindItemsByExternalID queries catalog_item_external_ids for matching item IDs,
// optionally restricted to libraryID when libraryID > 0.
func (r *PGRepository) FindItemsByExternalID(ctx context.Context, libraryID int64, provider, extID string) ([]int64, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	return identitygraph.FindItemsByExternalID(ctx, r.pool, libraryID, provider, extID)
}

// MergeItems executes a transactional lossless merge, evicts affected item details
// and user playstate caches, and notifies local catalog listeners.
func (s *Service) MergeItems(ctx context.Context, targetItemID int64, sourceItemIDs []int64) (MergeResult, error) {
	igRepo, ok := s.repo.(IdentityGraphRepository)
	if !ok {
		return MergeResult{}, ErrUnsupportedIdentityGraph
	}
	res, affectedUsers, err := igRepo.MergeItems(ctx, targetItemID, sourceItemIDs)
	if err != nil {
		return MergeResult{}, err
	}

	s.InvalidateDetail(res.TargetItemID)
	for _, sid := range res.MergedSourceIDs {
		s.InvalidateDetail(sid)
	}
	for _, uid := range affectedUsers {
		s.InvalidateUser(uid)
	}
	if res.LibraryID > 0 {
		_ = s.RefreshLibrary(ctx, res.LibraryID)
	}
	s.notifyCatalogChanged(ctx, CatalogDelta{
		LibraryID:       res.LibraryID,
		ItemIDs:         []int64{res.TargetItemID},
		DeletedItemIDs:  res.MergedSourceIDs,
		AffectedUserIDs: affectedUsers,
	})
	return res, nil
}

// SplitVersion executes a transactional lossless version split, evicts affected
// caches, refreshes the library view, and notifies local catalog listeners.
func (s *Service) SplitVersion(ctx context.Context, sourceItemID int64, versionID int64, newTitle string) (SplitResult, error) {
	igRepo, ok := s.repo.(IdentityGraphRepository)
	if !ok {
		return SplitResult{}, ErrUnsupportedIdentityGraph
	}
	res, err := igRepo.SplitVersion(ctx, sourceItemID, versionID, newTitle)
	if err != nil {
		return SplitResult{}, err
	}

	s.InvalidateDetail(res.SourceItemID)
	s.InvalidateDetail(res.NewItemID)
	for _, uid := range res.AffectedUserIDs {
		if uid > 0 {
			s.InvalidateUser(uid)
		}
	}
	if res.LibraryID > 0 {
		_ = s.RefreshLibrary(ctx, res.LibraryID)
	}
	s.notifyCatalogChanged(ctx, CatalogDelta{
		LibraryID:       res.LibraryID,
		ItemIDs:         []int64{res.SourceItemID, res.NewItemID},
		AffectedUserIDs: res.AffectedUserIDs,
	})
	return res, nil
}

// FindItemsByExternalID looks up catalog item IDs matching (provider, extID).
func (s *Service) FindItemsByExternalID(ctx context.Context, libraryID int64, provider, extID string) ([]int64, error) {
	igRepo, ok := s.repo.(IdentityGraphRepository)
	if !ok {
		return nil, ErrUnsupportedIdentityGraph
	}
	return igRepo.FindItemsByExternalID(ctx, libraryID, provider, extID)
}
