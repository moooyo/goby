package adminapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/metacodec"
)

// --- Adapter: catalog.Service -> CatalogStatsProvider ---

type catalogMetricsAdapter struct {
	svc *catalog.Service
}

// NewCatalogMetricsProvider wraps a *catalog.Service as a CatalogStatsProvider
// for OpenMetrics rendering on GET /admin/v1/metrics.
func NewCatalogMetricsProvider(svc *catalog.Service) CatalogStatsProvider {
	return catalogMetricsAdapter{svc: svc}
}

func (a catalogMetricsAdapter) CatalogMetrics() CatalogMetricsSnapshot {
	if a.svc == nil {
		return CatalogMetricsSnapshot{}
	}
	st := a.svc.Stats()
	return CatalogMetricsSnapshot{
		LoadedShards:   st.LoadedShards,
		DegradedShards: st.DegradedShards,
		TotalItems:     st.TotalItems,
		MemoryBytes:    st.MemoryBytes,
		MaxMemoryBytes: st.MaxMemoryBytes,
		CachedUsers:    st.CachedUsers,
		PatchCount:     st.PatchCount,
		RebuildCount:   st.RebuildCount,
	}
}

// --- Adapter: metadata.Service -> MetadataAdmin ---

type metadataAdminAdapter struct {
	svc *metadata.Service
}

var _ MetadataAdmin = (*metadataAdminAdapter)(nil)

// NewMetadataAdmin wraps a *metadata.Service as a MetadataAdmin for /admin/v1
// canonical metadata management, codec import/export, and scraper operations.
func NewMetadataAdmin(svc *metadata.Service) MetadataAdmin {
	if svc == nil {
		return nil
	}
	return &metadataAdminAdapter{svc: svc}
}

func (a *metadataAdminAdapter) GetMetadata(ctx context.Context, itemID int64) (MetadataDocument, error) {
	stored, err := a.svc.Get(ctx, itemID)
	if err != nil {
		return MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) UpdateMetadata(
	ctx context.Context,
	itemID int64,
	doc metacodec.CanonicalMetadata,
	lockFields []string,
) (MetadataDocument, error) {
	stored, err := a.svc.UpdateManual(ctx, itemID, doc, lockFields)
	if err != nil {
		return MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) ImportMetadata(
	ctx context.Context,
	itemID int64,
	format string,
	r io.Reader,
) (MetadataDocument, error) {
	stored, err := a.svc.ImportReader(ctx, itemID, format, r)
	if err != nil {
		return MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) ExportMetadata(
	ctx context.Context,
	itemID int64,
	format string,
	w io.Writer,
) (string, error) {
	if err := a.svc.ExportItem(ctx, itemID, format, w); err != nil {
		return "", mapMetadataAdminError(err)
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "emby_nfo":
		return "application/xml; charset=utf-8", nil
	default:
		// Both "goby" and "plex" codecs encode JSON documents.
		return "application/json; charset=utf-8", nil
	}
}

func (a *metadataAdminAdapter) ListMetadataProviders(_ context.Context) []string {
	return a.svc.ProviderNames()
}

func (a *metadataAdminAdapter) SearchMetadata(
	ctx context.Context,
	provider string,
	req MetadataSearchRequest,
) ([]MetadataCandidate, error) {
	cands, err := a.svc.SearchProviders(ctx, provider, metadata.ProviderSearchRequest{
		Query:    req.Query,
		Kind:     req.Kind,
		Year:     req.Year,
		Language: req.Language,
	})
	if err != nil {
		return nil, mapMetadataAdminError(err)
	}
	out := make([]MetadataCandidate, len(cands))
	for i, c := range cands {
		out[i] = MetadataCandidate{
			Provider:      c.Provider,
			ExternalID:    c.ExternalID,
			Title:         c.Title,
			OriginalTitle: c.OriginalTitle,
			Year:          c.Year,
			Overview:      c.Overview,
			PosterURL:     c.PosterURL,
			Kind:          c.Kind,
			Confidence:    c.Confidence,
		}
	}
	return out, nil
}

func (a *metadataAdminAdapter) ScrapeMetadata(
	ctx context.Context,
	itemID int64,
	provider string,
	externalID string,
	unlockAll bool,
) (MetadataDocument, error) {
	doc, locks, err := a.svc.ReidentifyItem(ctx, itemID, provider, externalID, unlockAll)
	if err != nil {
		return MetadataDocument{}, mapMetadataAdminError(err)
	}
	if locks == nil {
		locks = []string{}
	}
	return MetadataDocument{
		ItemID:       itemID,
		Metadata:     doc,
		LockedFields: locks,
	}, nil
}

func (a *metadataAdminAdapter) UnlockMetadataFields(
	ctx context.Context,
	itemID int64,
	fields []string,
	unlockAll bool,
) (MetadataDocument, error) {
	var (
		stored metadata.StoredMetadata
		err    error
	)
	if unlockAll {
		stored, err = a.svc.UnlockAllFields(ctx, itemID)
	} else {
		stored, err = a.svc.UnlockFields(ctx, itemID, fields)
	}
	if err != nil {
		return MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) UploadItemArtwork(
	ctx context.Context,
	itemID int64,
	slot string,
	data []byte,
) (MetadataDocument, error) {
	stored, err := a.svc.UploadArtwork(ctx, itemID, slot, data)
	if err != nil {
		return MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) DeleteItemArtwork(
	ctx context.Context,
	itemID int64,
	slot string,
) (MetadataDocument, error) {
	stored, err := a.svc.DeleteArtwork(ctx, itemID, slot)
	if err != nil {
		return MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func toAdminMetadataDocument(stored metadata.StoredMetadata) MetadataDocument {
	locks := stored.LockedFields
	if locks == nil {
		locks = []string{}
	}
	return MetadataDocument{
		ItemID:       stored.ItemID,
		Metadata:     stored.Canonical,
		LockedFields: locks,
	}
}

func mapMetadataAdminError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, metadata.ErrNotFound) {
		return fmt.Errorf("%w: %v", ErrMetadataNotFound, err)
	}
	if errors.Is(err, metadata.ErrUnknownProvider) {
		return fmt.Errorf("%w: %v", ErrUnknownMetadataProvider, err)
	}
	if errors.Is(err, metadata.ErrInvalidArtworkSlot) {
		return fmt.Errorf("%w: %v", ErrInvalidArtworkSlot, err)
	}
	if errors.Is(err, metadata.ErrInvalidImage) {
		return fmt.Errorf("%w: %v", ErrInvalidArtworkImage, err)
	}
	if errors.Is(err, metadata.ErrArtworkTooLarge) {
		return fmt.Errorf("%w: %v", ErrArtworkTooLarge, err)
	}
	return err
}

// --- Adapter: catalog.Service -> IdentityGraphAdmin ---

type identityGraphAdminAdapter struct {
	svc *catalog.Service
}

var _ IdentityGraphAdmin = (*identityGraphAdminAdapter)(nil)

// NewIdentityGraphAdmin wraps a *catalog.Service as an IdentityGraphAdmin for
// transactional catalog item merge and version split endpoints.
func NewIdentityGraphAdmin(svc *catalog.Service) IdentityGraphAdmin {
	if svc == nil {
		return nil
	}
	return &identityGraphAdminAdapter{svc: svc}
}

func (a *identityGraphAdminAdapter) MergeItems(
	ctx context.Context,
	targetItemID int64,
	sourceItemIDs []int64,
) (MergeItemsResult, error) {
	res, err := a.svc.MergeItems(ctx, targetItemID, sourceItemIDs)
	if err != nil {
		return MergeItemsResult{}, mapIdentityGraphAdminError(err)
	}
	return MergeItemsResult{
		TargetItemID:     res.TargetItemID,
		MergedSourceIDs:  res.MergedSourceIDs,
		MovedVersions:    res.MovedVersions,
		MergedPlaystates: res.MergedPlaystates,
		LibraryID:        res.LibraryID,
	}, nil
}

func (a *identityGraphAdminAdapter) SplitVersion(
	ctx context.Context,
	sourceItemID int64,
	versionID int64,
	title string,
) (SplitVersionResult, error) {
	res, err := a.svc.SplitVersion(ctx, sourceItemID, versionID, title)
	if err != nil {
		return SplitVersionResult{}, mapIdentityGraphAdminError(err)
	}
	return SplitVersionResult{
		SourceItemID:     res.SourceItemID,
		NewItemID:        res.NewItemID,
		MovedVersionID:   res.MovedVersionID,
		CopiedPlaystates: res.CopiedPlaystates,
		LibraryID:        res.LibraryID,
	}, nil
}

func mapIdentityGraphAdminError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, catalog.ErrNotFound):
		return fmt.Errorf("%w: %v", ErrIdentityItemNotFound, err)
	case errors.Is(err, catalog.ErrInvalidMerge):
		return fmt.Errorf("%w: %v", ErrInvalidMergeRequest, err)
	case errors.Is(err, catalog.ErrCannotSplitSingleVersion):
		return fmt.Errorf("%w: %v", ErrCannotSplitVersion, err)
	default:
		return err
	}
}
