package metadata

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

// RunScraper fetches remote metadata and artwork from scraperName and merges it
// into itemID while strictly respecting admin field locks.
func (s *Service) RunScraper(
	ctx context.Context,
	itemID int64,
	scraperName string,
	req ScrapeRequest,
) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}

	key := strings.ToLower(strings.TrimSpace(scraperName))
	s.mu.RLock()
	entry, ok := s.providers[key]
	s.mu.RUnlock()
	if !ok || entry.scraper == nil {
		return StoredMetadata{}, fmt.Errorf("%w: %q", ErrUnknownScraper, scraperName)
	}
	scraper := entry.scraper

	existing, err := s.loadOrEmpty(ctx, itemID)
	if err != nil {
		return StoredMetadata{}, err
	}

	if req.ItemID == 0 {
		req.ItemID = itemID
	}
	if req.Kind == "" {
		req.Kind = existing.Canonical.Kind
	}
	if req.Title == "" {
		req.Title = existing.Canonical.Title
	}
	if req.ReleaseYear == 0 {
		req.ReleaseYear = existing.Canonical.ReleaseYear
	}
	if len(req.ExternalIDs) == 0 && len(existing.Canonical.ExternalIDs) > 0 {
		req.ExternalIDs = maps.Clone(existing.Canonical.ExternalIDs)
	}

	// For episode and season scrapes, reuse the parent series' TMDB ID directly
	// from catalog_metadata.external_ids so scrapers skip redundant /search/tv calls.
	kindNorm := strings.ToLower(strings.TrimSpace(req.Kind))
	if (kindNorm == metacodec.KindEpisode || kindNorm == metacodec.KindSeason) &&
		lookupExternalID(req.ExternalIDs, "tmdb_series") == "" {
		if resolver, ok := s.repo.(ParentSeriesExternalIDResolver); ok {
			if parentIDs, parentErr := resolver.GetParentSeriesExternalIDs(ctx, itemID); parentErr == nil && len(parentIDs) > 0 {
				seriesTMDB := lookupExternalID(parentIDs, "tmdb", "tmdb_series")
				parentIMDb := lookupExternalID(parentIDs, "imdb")
				if seriesTMDB != "" || (parentIMDb != "" && lookupExternalID(req.ExternalIDs, "imdb") == "") {
					mergedIDs := maps.Clone(req.ExternalIDs)
					if mergedIDs == nil {
						mergedIDs = make(map[string]string, 2)
					}
					if seriesTMDB != "" {
						mergedIDs["tmdb_series"] = seriesTMDB
					}
					if parentIMDb != "" && lookupExternalID(mergedIDs, "imdb") == "" {
						mergedIDs["imdb"] = parentIMDb
					}
					req.ExternalIDs = mergedIDs
				}
			}
		}
	}

	incoming, rawArtwork, err := scraper.Fetch(ctx, req)
	if err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: scraper %q: %w", scraper.Name(), err)
	}

	return s.persistFetchedMetadata(
		ctx,
		itemID,
		fmt.Sprintf("scraper %q", scraper.Name()),
		existing,
		incoming,
		rawArtwork,
		false,
		false,
		"scrape",
	)
}

// DetectImageFormat validates magic bytes and returns "jpeg", "png", or "webp".
// Any other header returns ErrInvalidImage.
func DetectImageFormat(data []byte) (string, error) {
	if len(data) >= len(jpegMagic) && bytes.Equal(data[:len(jpegMagic)], jpegMagic) {
		return "jpeg", nil
	}
	if len(data) >= len(pngMagic) && bytes.Equal(data[:len(pngMagic)], pngMagic) {
		return "png", nil
	}
	if len(data) >= 12 && bytes.Equal(data[0:4], riffMagic) && bytes.Equal(data[8:12], webpMagic) {
		return "webp", nil
	}
	return "", fmt.Errorf("%w: expected JPEG, PNG, or WebP magic header", ErrInvalidImage)
}

func (s *Service) ensureRepo() error {
	if s == nil || s.repo == nil {
		return errors.New("metadata: nil repository")
	}
	return nil
}

func (s *Service) loadOrEmpty(ctx context.Context, itemID int64) (StoredMetadata, error) {
	existing, err := s.repo.Get(ctx, itemID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return StoredMetadata{ItemID: itemID}, nil
		}
		return StoredMetadata{}, err
	}
	return existing, nil
}

func (s *Service) publishDelta(ctx context.Context, stored StoredMetadata, reason string) {
	_ = bus.PublishCatalogWakeup(ctx, s.bus, CatalogDeltaEvent{
		LibraryID: stored.LibraryID,
		ItemID:    stored.ItemID,
		Reason:    reason,
	})
}

func sidecarFileExists(ctx context.Context, backend storage.Backend, relPath string) (bool, error) {
	entry, err := backend.Stat(ctx, relPath)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return !entry.IsDir, nil
}

func readBoundedSidecar(ctx context.Context, backend storage.Backend, relPath string, limit int64) ([]byte, error) {
	rc, err := backend.OpenRange(ctx, relPath, 0, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d byte limit", limit)
	}
	return data, nil
}

func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func isFieldLocked(lockedFields []string, field string) bool {
	target := normalizeFieldName(field)
	for _, f := range lockedFields {
		if normalizeFieldName(f) == target {
			return true
		}
	}
	return false
}

func editedFieldsFromPatch(patch metacodec.CanonicalMetadata) []string {
	var fields []string
	if patch.Kind != "" {
		fields = append(fields, "kind")
	}
	if patch.CanonicalKey != "" {
		fields = append(fields, "canonical_key")
	}
	if patch.Title != "" {
		fields = append(fields, "title")
	}
	if patch.SortTitle != "" {
		fields = append(fields, "sort_title")
	}
	if patch.OriginalTitle != "" {
		fields = append(fields, "original_title")
	}
	if patch.Overview != "" {
		fields = append(fields, "overview")
	}
	if patch.Tagline != "" {
		fields = append(fields, "tagline")
	}
	if patch.ReleaseYear != 0 {
		fields = append(fields, "release_year")
	}
	if patch.PremiereDate != "" {
		fields = append(fields, "premiere_date")
	}
	if patch.ParentalRating != "" {
		fields = append(fields, "parental_rating")
	}
	if patch.CommunityRating != 0 {
		fields = append(fields, "community_rating")
	}
	if len(patch.Orderings) > 0 {
		fields = append(fields, "orderings")
	}
	if len(patch.Genres) > 0 {
		fields = append(fields, "genres")
	}
	if len(patch.Tags) > 0 {
		fields = append(fields, "tags")
	}
	if len(patch.Studios) > 0 {
		fields = append(fields, "studios")
	}
	if len(patch.ExternalIDs) > 0 {
		fields = append(fields, "external_ids")
	}
	if len(patch.Ratings) > 0 {
		fields = append(fields, "ratings")
	}
	if len(patch.Entities) > 0 {
		fields = append(fields, "entities")
	}
	if len(patch.Artwork) > 0 {
		fields = append(fields, "artwork")
	}
	if len(patch.Extra) > 0 {
		fields = append(fields, "extra")
	}
	return fields
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
