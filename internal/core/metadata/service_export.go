package metadata

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

// ExportItem encodes itemID's canonical metadata to w using the named codec
// ("goby", "emby_nfo", "plex", or any registered custom codec).
func (s *Service) ExportItem(ctx context.Context, itemID int64, codecName string, w io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if itemID <= 0 {
		return ErrInvalidItemID
	}
	if w == nil {
		return errors.New("metadata: nil writer")
	}
	if err := s.ensureRepo(); err != nil {
		return err
	}

	codec, ok := s.registry.Get(codecName)
	if !ok {
		return fmt.Errorf("%w: %q", metacodec.ErrUnknownCodec, codecName)
	}

	stored, err := s.repo.Get(ctx, itemID)
	if err != nil {
		return err
	}
	return codec.Encode(w, stored.Canonical)
}

// ExportLibraryArchive writes a portable .tar.gz archive containing one encoded
// metadata document per item in libraryID plus a manifest.json index.
// Items are streamed page-by-page via cursor pagination (ListByLibraryPage) and
// manifest item records are spooled to a temporary file so RAM remains O(1)
// regardless of library size (100k+ items). Media source roots are never accessed.
func (s *Service) ExportLibraryArchive(
	ctx context.Context,
	libraryID int64,
	codecName string,
	w io.Writer,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil {
		return errors.New("metadata: nil writer")
	}
	if err := s.ensureRepo(); err != nil {
		return err
	}

	codec, ok := s.registry.Get(codecName)
	if !ok {
		return fmt.Errorf("%w: %q", metacodec.ErrUnknownCodec, codecName)
	}

	pageSize := s.exportPageSize
	if pageSize <= 0 {
		pageSize = DefaultExportPageSize
	}

	manifestTmp, err := os.CreateTemp("", "goby-meta-manifest-*.json")
	if err != nil {
		return fmt.Errorf("metadata: create manifest spool file: %w", err)
	}
	manifestTmpPath := manifestTmp.Name()
	defer func() {
		_ = manifestTmp.Close()
		_ = os.Remove(manifestTmpPath)
	}()
	manifestBuf := bufio.NewWriterSize(manifestTmp, 32<<10)

	ext := archiveExtensionForCodec(codec.Name())
	now := time.Now().UTC()

	gzw := gzip.NewWriter(w)
	tw := tar.NewWriter(gzw)
	closeArchive := func() {
		_ = tw.Close()
		_ = gzw.Close()
	}

	var (
		afterItemID int64
		itemCount   int
		spooledLen  int64
		itemBuf     bytes.Buffer
	)

	for {
		if err := ctx.Err(); err != nil {
			closeArchive()
			return err
		}

		page, err := s.repo.ListByLibraryPage(ctx, libraryID, afterItemID, pageSize)
		if err != nil {
			closeArchive()
			return err
		}
		if len(page) == 0 {
			break
		}

		for _, item := range page {
			if err := ctx.Err(); err != nil {
				closeArchive()
				return err
			}
			itemPath := fmt.Sprintf("items/%d%s", item.ItemID, ext)
			itemBuf.Reset()
			if err := codec.Encode(&itemBuf, item.Canonical); err != nil {
				closeArchive()
				return fmt.Errorf("metadata: encode item %d with %q: %w", item.ItemID, codec.Name(), err)
			}
			modTime := item.UpdatedAt
			if modTime.IsZero() {
				modTime = now
			}
			if err := writeTarEntry(tw, itemPath, modTime.UTC(), itemBuf.Bytes()); err != nil {
				closeArchive()
				return err
			}

			entryJSON, err := json.Marshal(ArchiveManifestItem{
				ItemID: item.ItemID,
				Path:   itemPath,
				Kind:   item.Canonical.Kind,
				Title:  item.Canonical.Title,
			})
			if err != nil {
				closeArchive()
				return fmt.Errorf("metadata: marshal manifest item %d: %w", item.ItemID, err)
			}
			if itemCount > 0 {
				if err := manifestBuf.WriteByte(','); err != nil {
					closeArchive()
					return fmt.Errorf("metadata: spool manifest separator: %w", err)
				}
				spooledLen++
			}
			if _, err := manifestBuf.Write(entryJSON); err != nil {
				closeArchive()
				return fmt.Errorf("metadata: spool manifest item %d: %w", item.ItemID, err)
			}
			spooledLen += int64(len(entryJSON))
			itemCount++
			if item.ItemID > afterItemID {
				afterItemID = item.ItemID
			}
		}

		if len(page) < pageSize {
			break
		}
	}

	if err := manifestBuf.Flush(); err != nil {
		closeArchive()
		return fmt.Errorf("metadata: flush manifest spool: %w", err)
	}
	if _, err := manifestTmp.Seek(0, io.SeekStart); err != nil {
		closeArchive()
		return fmt.Errorf("metadata: rewind manifest spool: %w", err)
	}

	headerObj := struct {
		Format     string    `json:"format"`
		LibraryID  int64     `json:"library_id"`
		Codec      string    `json:"codec"`
		ItemCount  int       `json:"item_count"`
		ExportedAt time.Time `json:"exported_at"`
	}{
		Format:     ArchiveFormatTag,
		LibraryID:  libraryID,
		Codec:      codec.Name(),
		ItemCount:  itemCount,
		ExportedAt: now,
	}
	hdrRaw, err := json.Marshal(headerObj)
	if err != nil {
		closeArchive()
		return fmt.Errorf("metadata: marshal archive manifest header: %w", err)
	}
	prefix := append(hdrRaw[:len(hdrRaw)-1], []byte(`,"items":[`)...)
	suffix := []byte("]}\n")
	manifestSize := int64(len(prefix)) + spooledLen + int64(len(suffix))

	if err := tw.WriteHeader(&tar.Header{
		Name:    "manifest.json",
		Mode:    0o644,
		Size:    manifestSize,
		ModTime: now,
	}); err != nil {
		closeArchive()
		return fmt.Errorf("metadata: write tar header %q: %w", "manifest.json", err)
	}
	if _, err := tw.Write(prefix); err != nil {
		closeArchive()
		return fmt.Errorf("metadata: write manifest prefix: %w", err)
	}
	if spooledLen > 0 {
		if _, err := io.CopyN(tw, manifestTmp, spooledLen); err != nil {
			closeArchive()
			return fmt.Errorf("metadata: stream manifest items: %w", err)
		}
	}
	if _, err := tw.Write(suffix); err != nil {
		closeArchive()
		return fmt.Errorf("metadata: write manifest suffix: %w", err)
	}

	if err := tw.Close(); err != nil {
		_ = gzw.Close()
		return fmt.Errorf("metadata: close tar archive: %w", err)
	}
	if err := gzw.Close(); err != nil {
		return fmt.Errorf("metadata: close gzip archive: %w", err)
	}
	return nil
}

// RunScraper invokes the named built-in scraper, validates all returned artwork
// bytes via magic-header checks, writes validated artwork into blob.Store
// (write-before-commit), merges metadata respecting locked_fields, persists the
// result, and publishes a catalog delta event.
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
	if s.bus == nil {
		return
	}
	_ = s.bus.Publish(ctx, bus.TopicCatalogDelta, CatalogDeltaEvent{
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

func archiveExtensionForCodec(codecName string) string {
	switch strings.ToLower(strings.TrimSpace(codecName)) {
	case "goby":
		return ".goby.json"
	case "emby_nfo":
		return ".nfo"
	case "plex":
		return ".plex.json"
	default:
		safe := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
				return r
			}
			return '_'
		}, strings.ToLower(strings.TrimSpace(codecName)))
		if safe == "" {
			safe = "meta"
		}
		return "." + safe + ".meta"
	}
}

func writeTarEntry(tw *tar.Writer, name string, modTime time.Time, payload []byte) error {
	hdr := &tar.Header{
		Name:    name,
		Mode:    0o644,
		Size:    int64(len(payload)),
		ModTime: modTime,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("metadata: write tar header %q: %w", name, err)
	}
	if _, err := tw.Write(payload); err != nil {
		return fmt.Errorf("metadata: write tar body %q: %w", name, err)
	}
	return nil
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
