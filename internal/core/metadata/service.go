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
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	// maxArtworkBytes bounds single artwork image ingestion to 32 MiB.
	maxArtworkBytes = 32 << 20

	// defaultProviderSearchTimeout bounds each individual provider search during
	// single-provider queries and parallel multi-provider fan-out.
	defaultProviderSearchTimeout = 10 * time.Second

	// maxConcurrentProviderSearches bounds parallel outbound provider searches.
	maxConcurrentProviderSearches = 8

	// ArchiveFormatTag identifies Goby portable metadata export archives.
	ArchiveFormatTag = "goby.export.v1"
)

var (
	jpegMagic = []byte{0xFF, 0xD8, 0xFF}
	pngMagic  = []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	riffMagic = []byte{'R', 'I', 'F', 'F'}
	webpMagic = []byte{'W', 'E', 'B', 'P'}
)

// CatalogDeltaEvent is published on bus.TopicCatalogDelta whenever metadata
// mutations change a catalog item so CQRS shards refresh incrementally.
type CatalogDeltaEvent struct {
	LibraryID int64  `json:"library_id,omitempty"`
	ItemID    int64  `json:"item_id"`
	Reason    string `json:"reason"`
}

// ScrapeRequest provides identity hints to a built-in metadata scraper.
type ScrapeRequest struct {
	ItemID        int64             `json:"item_id,omitempty"`
	Kind          string            `json:"kind,omitempty"`
	Title         string            `json:"title,omitempty"`
	ReleaseYear   int               `json:"release_year,omitempty"`
	ExternalIDs   map[string]string `json:"external_ids,omitempty"`
	Language      string            `json:"language,omitempty"`
	SeasonNumber  int               `json:"season_number,omitempty"`
	EpisodeNumber int               `json:"episode_number,omitempty"`
}

// Scraper fetches canonical metadata and optional raw artwork bytes (keyed by
// artwork slot such as "poster", "backdrop", "logo") from a built-in metadata
// source such as TMDB or MusicBrainz.
type Scraper interface {
	Name() string
	Fetch(ctx context.Context, req ScrapeRequest) (metacodec.CanonicalMetadata, map[string][]byte, error)
}

// ArchiveManifest describes the contents of a portable .tar.gz export created
// by ExportLibraryArchive.
type ArchiveManifest struct {
	Format     string                `json:"format"`
	LibraryID  int64                 `json:"library_id"`
	Codec      string                `json:"codec"`
	ItemCount  int                   `json:"item_count"`
	ExportedAt time.Time             `json:"exported_at"`
	Items      []ArchiveManifestItem `json:"items"`
}

// ArchiveManifestItem indexes a single exported metadata entry inside a
// library archive.
type ArchiveManifestItem struct {
	ItemID int64  `json:"item_id"`
	Path   string `json:"path"`
	Kind   string `json:"kind,omitempty"`
	Title  string `json:"title,omitempty"`
}

// Option customizes a Service during construction.
type Option func(*Service)

// WithRegistry overrides the codec registry used by Service. When omitted,
// metacodec.DefaultRegistry() ("goby", "emby_nfo", "plex") is installed.
func WithRegistry(reg *metacodec.Registry) Option {
	return func(s *Service) {
		if reg != nil {
			s.registry = reg
		}
	}
}

// WithScraper registers a built-in scraper during Service construction.
func WithScraper(sc Scraper) Option {
	return func(s *Service) {
		if sc != nil {
			_ = s.RegisterScraper(sc)
		}
	}
}

// WithProvider registers a metadata provider during Service construction.
func WithProvider(p MetadataProvider) Option {
	return func(s *Service) {
		if p != nil {
			_ = s.RegisterProvider(p)
		}
	}
}

// WithExportPageSize overrides the cursor page size used by ExportLibraryArchive.
// Defaults to DefaultExportPageSize (250) when <= 0.
func WithExportPageSize(pageSize int) Option {
	return func(s *Service) {
		if pageSize > 0 {
			s.exportPageSize = pageSize
		}
	}
}

// WithProviderSearchTimeout overrides the per-provider context timeout applied
// during SearchProviders (bounded by the caller's context deadline).
// Defaults to defaultProviderSearchTimeout (10s) when <= 0.
func WithProviderSearchTimeout(timeout time.Duration) Option {
	return func(s *Service) {
		if timeout > 0 {
			s.providerSearchTimeout = timeout
		}
	}
}

type providerEntry struct {
	provider MetadataProvider
	scraper  Scraper
}

// Service orchestrates canonical metadata ingestion, read-only sidecar
// discovery, admin edits with field locks, unified metadata providers/scrapers,
// and portable metadata exports without ever mutating read-only media roots.
type Service struct {
	repo                  Repository
	blobs                 blob.Store
	bus                   bus.Bus
	registry              *metacodec.Registry
	exportPageSize        int
	providerSearchTimeout time.Duration

	mu        sync.RWMutex
	providers map[string]providerEntry
}

// NewService constructs a metadata Service wired to repo, blobs, and eventBus.
func NewService(repo Repository, blobs blob.Store, eventBus bus.Bus, opts ...Option) *Service {
	s := &Service{
		repo:                  repo,
		blobs:                 blobs,
		bus:                   eventBus,
		registry:              metacodec.DefaultRegistry(),
		exportPageSize:        DefaultExportPageSize,
		providerSearchTimeout: defaultProviderSearchTimeout,
		providers:             make(map[string]providerEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Service) searchTimeout() time.Duration {
	if s.providerSearchTimeout > 0 {
		return s.providerSearchTimeout
	}
	return defaultProviderSearchTimeout
}

// Registry returns the metacodec.Registry backing this service so callers may
// inspect or register additional stateless codecs.
func (s *Service) Registry() *metacodec.Registry {
	return s.registry
}

// RegisterScraper installs or replaces a built-in scraper by normalized
// lowercase name and automatically bridges it into the unified MetadataProvider
// pipeline for search and re-identification.
func (s *Service) RegisterScraper(sc Scraper) error {
	if sc == nil {
		return errors.New("metadata: nil scraper")
	}
	name, err := normalizeProviderName(sc.Name())
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.providers == nil {
		s.providers = make(map[string]providerEntry)
	}
	s.providers[name] = providerEntry{
		provider: bridgeScraperToProvider(sc),
		scraper:  sc,
	}
	s.mu.Unlock()
	return nil
}

// ScraperNames returns all registered built-in scraper names in sorted order.
func (s *Service) ScraperNames() []string {
	s.mu.RLock()
	names := make([]string, 0, len(s.providers))
	for k, entry := range s.providers {
		if entry.scraper != nil {
			names = append(names, k)
		}
	}
	s.mu.RUnlock()
	slices.Sort(names)
	return names
}

// RegisterProvider installs or replaces a metadata provider by normalized
// lowercase name in the unified provider registry.
func (s *Service) RegisterProvider(p MetadataProvider) error {
	if p == nil {
		return errors.New("metadata: nil provider")
	}
	name, err := normalizeProviderName(p.Name())
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.providers == nil {
		s.providers = make(map[string]providerEntry)
	}
	entry := s.providers[name]
	entry.provider = p
	if entry.scraper == nil {
		if adapter, ok := p.(*TMDBProviderAdapter); ok && adapter.scraper != nil {
			entry.scraper = adapter.scraper
		}
	}
	s.providers[name] = entry
	s.mu.Unlock()
	return nil
}

// ProviderNames returns all registered metadata provider names in sorted order.
func (s *Service) ProviderNames() []string {
	s.mu.RLock()
	names := make([]string, 0, len(s.providers))
	for k, entry := range s.providers {
		if entry.provider != nil {
			names = append(names, k)
		}
	}
	s.mu.RUnlock()
	slices.Sort(names)
	return names
}

// SearchProviders queries a specific provider (when providerName is non-empty)
// or fans out concurrently across all registered searchable providers,
// collecting results in deterministic sorted provider order.
func (s *Service) SearchProviders(
	ctx context.Context,
	providerName string,
	req ProviderSearchRequest,
) ([]ProviderCandidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout := s.searchTimeout()
	target := strings.ToLower(strings.TrimSpace(providerName))
	if target != "" {
		s.mu.RLock()
		entry, ok := s.providers[target]
		s.mu.RUnlock()
		if !ok || entry.provider == nil {
			return nil, fmt.Errorf("%w: %q", ErrUnknownProvider, providerName)
		}
		pCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cands, err := entry.provider.Search(pCtx, req)
		if err != nil {
			return nil, err
		}
		return normalizeCandidateProviders(cands, target), nil
	}

	s.mu.RLock()
	names := make([]string, 0, len(s.providers))
	for k, entry := range s.providers {
		if entry.provider != nil && isSearchableProvider(entry.provider) {
			names = append(names, k)
		}
	}
	slices.Sort(names)
	providers := make([]MetadataProvider, 0, len(names))
	for _, n := range names {
		providers = append(providers, s.providers[n].provider)
	}
	s.mu.RUnlock()

	if len(providers) == 0 {
		return []ProviderCandidate{}, nil
	}

	type providerSearchResult struct {
		cands []ProviderCandidate
		err   error
	}
	results := make([]providerSearchResult, len(providers))

	if len(providers) == 1 {
		pCtx, cancel := context.WithTimeout(ctx, timeout)
		cands, err := providers[0].Search(pCtx, req)
		cancel()
		if err != nil {
			results[0].err = err
		} else {
			results[0].cands = normalizeCandidateProviders(cands, names[0])
		}
	} else {
		sem := make(chan struct{}, min(len(providers), maxConcurrentProviderSearches))
		var wg sync.WaitGroup
		for i, p := range providers {
			wg.Add(1)
			go func(idx int, name string, prov MetadataProvider) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					results[idx] = providerSearchResult{err: ctx.Err()}
					return
				}
				pCtx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				cands, err := prov.Search(pCtx, req)
				if err != nil {
					results[idx] = providerSearchResult{err: err}
					return
				}
				results[idx] = providerSearchResult{
					cands: normalizeCandidateProviders(cands, name),
				}
			}(i, names[i], p)
		}
		wg.Wait()
	}

	var (
		all       []ProviderCandidate
		firstErr  error
		succeeded int
	)
	for _, res := range results {
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			continue
		}
		succeeded++
		all = append(all, res.cands...)
	}
	if succeeded == 0 && firstErr != nil {
		return nil, firstErr
	}
	if all == nil {
		return []ProviderCandidate{}, nil
	}
	slices.SortStableFunc(all, func(a, b ProviderCandidate) int {
		switch {
		case a.Confidence > b.Confidence:
			return -1
		case a.Confidence < b.Confidence:
			return 1
		default:
			return 0
		}
	})
	return all, nil
}

// ReidentifyItem fetches canonical metadata for externalID from providerName,
// optionally clears all locked_fields when unlockAll is true, records the
// provider's external ID, merges metadata respecting locked_fields, persists
// the result, and publishes a catalog delta event.
func (s *Service) ReidentifyItem(
	ctx context.Context,
	itemID int64,
	providerName string,
	externalID string,
	unlockAll bool,
) (metacodec.CanonicalMetadata, []string, error) {
	if err := ctx.Err(); err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	if itemID <= 0 {
		return metacodec.CanonicalMetadata{}, nil, ErrInvalidItemID
	}
	if err := s.ensureRepo(); err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	providerKey := strings.ToLower(strings.TrimSpace(providerName))
	s.mu.RLock()
	entry, ok := s.providers[providerKey]
	s.mu.RUnlock()
	if !ok || entry.provider == nil {
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: %q", ErrUnknownProvider, providerName)
	}
	provider := entry.provider

	extID := strings.TrimSpace(externalID)
	if extID == "" {
		return metacodec.CanonicalMetadata{}, nil, errors.New("metadata: external_id is required")
	}

	existing, err := s.repo.Get(ctx, itemID)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	artworkLocked := !unlockAll && isFieldLocked(existing.LockedFields, "artwork")
	metaReq := ProviderMetadataRequest{
		ExternalID: extID,
		Kind:       existing.Canonical.Kind,
		Title:      existing.Canonical.Title,
		Year:       existing.Canonical.ReleaseYear,
	}

	var (
		incoming   metacodec.CanonicalMetadata
		rawArtwork map[string][]byte
	)
	if !artworkLocked {
		if artProvider, ok := provider.(ArtworkMetadataProvider); ok {
			incoming, rawArtwork, err = artProvider.FetchWithArtwork(ctx, metaReq)
		} else {
			incoming, err = provider.Fetch(ctx, metaReq)
		}
	} else {
		incoming, err = provider.Fetch(ctx, metaReq)
	}
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("metadata: provider %q: %w", provider.Name(), err)
	}

	if incoming.ExternalIDs == nil {
		incoming.ExternalIDs = make(map[string]string, 1)
	}
	if strings.TrimSpace(incoming.ExternalIDs[providerKey]) == "" {
		incoming.ExternalIDs[providerKey] = extID
	}

	stored, err := s.persistFetchedMetadata(
		ctx,
		itemID,
		fmt.Sprintf("provider %q", provider.Name()),
		existing,
		incoming,
		rawArtwork,
		unlockAll,
		true,
		"reidentify",
	)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	return stored.Canonical, stored.LockedFields, nil
}

func (s *Service) persistFetchedMetadata(
	ctx context.Context,
	itemID int64,
	sourceLabel string,
	existing StoredMetadata,
	incoming metacodec.CanonicalMetadata,
	rawArtwork map[string][]byte,
	unlockAll bool,
	requireExists bool,
	deltaReason string,
) (StoredMetadata, error) {
	// Trust boundary: external providers and scrapers must never overwrite
	// internal catalog identity keys or inject arbitrary internal BlobStore keys.
	incoming.CanonicalKey = ""
	incoming.Artwork = nil

	// Validate every artwork payload before committing any blob so malformed or
	// spoofed artwork fails atomically without leaving orphaned blobs.
	slots := sortedMapKeys(rawArtwork)
	for _, slot := range slots {
		data := rawArtwork[slot]
		if int64(len(data)) > maxArtworkBytes {
			return StoredMetadata{}, fmt.Errorf("metadata: %s artwork %q exceeds %d bytes", sourceLabel, slot, maxArtworkBytes)
		}
		if _, err := DetectImageFormat(data); err != nil {
			return StoredMetadata{}, fmt.Errorf("metadata: %s artwork %q: %w", sourceLabel, slot, err)
		}
	}

	artworkLocked := !unlockAll && isFieldLocked(existing.LockedFields, "artwork")
	if len(slots) > 0 && !artworkLocked {
		if s.blobs == nil {
			return StoredMetadata{}, errors.New("metadata: nil blob store")
		}
		incoming.Artwork = make(map[string]string, len(slots))
		for _, slot := range slots {
			normSlot := strings.ToLower(strings.TrimSpace(slot))
			if normSlot == "" {
				continue
			}
			blobKey, _, err := s.blobs.Put(ctx, bytes.NewReader(rawArtwork[slot]))
			if err != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: store %s artwork %q: %w", sourceLabel, normSlot, err)
			}
			incoming.Artwork[normSlot] = blobKey
		}
	}

	prepared, err := prepareCanonicalDoc(incoming)
	if err != nil {
		return StoredMetadata{}, err
	}

	stored, err := s.repo.Update(ctx, itemID, func(latest StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
		if requireExists && !exists {
			return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		locks := latest.LockedFields
		if unlockAll {
			locks = nil
		}
		merged := metacodec.ApplyWithLocks(latest.Canonical, prepared, locks)
		return merged, locks, nil
	})
	if err != nil {
		return StoredMetadata{}, err
	}

	s.publishDelta(ctx, stored, deltaReason)
	return stored, nil
}

func normalizeCandidateProviders(cands []ProviderCandidate, defaultProvider string) []ProviderCandidate {
	if len(cands) == 0 {
		return []ProviderCandidate{}
	}
	out := make([]ProviderCandidate, len(cands))
	for i, c := range cands {
		if strings.TrimSpace(c.Provider) == "" {
			c.Provider = defaultProvider
		}
		out[i] = c
	}
	return out
}

// Get retrieves the stored canonical metadata and lock state for itemID.
func (s *Service) Get(ctx context.Context, itemID int64) (StoredMetadata, error) {
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}
	return s.repo.Get(ctx, itemID)
}

// ImportReader decodes an external or native metadata stream via codecName,
// merges it onto existing canonical metadata respecting locked_fields, persists
// the result, and publishes a catalog delta event.
func (s *Service) ImportReader(
	ctx context.Context,
	itemID int64,
	codecName string,
	r io.Reader,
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

	codec, ok := s.registry.Get(codecName)
	if !ok {
		return StoredMetadata{}, fmt.Errorf("%w: %q", metacodec.ErrUnknownCodec, codecName)
	}

	incoming, err := codec.Decode(r)
	if err != nil {
		return StoredMetadata{}, err
	}

	stored, err := s.repo.Update(ctx, itemID, func(existing StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		merged := metacodec.ApplyWithLocks(existing.Canonical, incoming, existing.LockedFields)
		return merged, existing.LockedFields, nil
	})
	if err != nil {
		return StoredMetadata{}, err
	}

	s.publishDelta(ctx, stored, "import")
	return stored, nil
}

type sidecarMetadataCandidate struct {
	relPath   string
	codecName string
}

type sidecarArtworkSlot struct {
	slot       string
	candidates []string
}

// SidecarHints carries pre-discovered sidecar relative paths from a scanner
// directory walk so ImportSidecarWithHints opens only known-existing files
// without issuing speculative backend.Stat calls.
type SidecarHints struct {
	// Known indicates the caller already walked the directory and enumerated all
	// matching sidecars (so empty slices mean no sidecars exist).
	Known         bool
	MetadataPaths []string
	PosterPaths   []string
	BackdropPaths []string
}

func (h SidecarHints) hasHints() bool {
	return h.Known || len(h.MetadataPaths) > 0 || len(h.PosterPaths) > 0 || len(h.BackdropPaths) > 0
}

func sidecarCodecForPath(relPath string) string {
	lower := strings.ToLower(strings.TrimSpace(relPath))
	if strings.HasSuffix(lower, ".goby.json") {
		return "goby"
	}
	return "emby_nfo"
}

// ImportSidecar discovers adjacent metadata (.goby.json preferred over .nfo)
// and artwork (poster/backdrop) files strictly read-only from backend.
// Artwork bytes are validated via magic-header inspection and committed to
// blob.Store before persisting their SHA-256 blob keys into Repository.
func (s *Service) ImportSidecar(
	ctx context.Context,
	itemID int64,
	backend storage.Backend,
	mediaRelPath string,
) (StoredMetadata, error) {
	return s.ImportSidecarWithHints(ctx, itemID, backend, mediaRelPath, SidecarHints{})
}

// ImportSidecarWithHints imports adjacent metadata and artwork sidecars using
// pre-discovered SidecarHints when available (issuing zero speculative
// backend.Stat calls), falling back to candidate probing when hints are empty
// and Known is false.
func (s *Service) ImportSidecarWithHints(
	ctx context.Context,
	itemID int64,
	backend storage.Backend,
	mediaRelPath string,
	hints SidecarHints,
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
	if backend == nil {
		return StoredMetadata{}, errors.New("metadata: nil storage backend")
	}

	cleanPath, err := storage.CleanRelPath(mediaRelPath)
	if err != nil {
		return StoredMetadata{}, err
	}

	useHints := hints.hasHints()
	if useHints && len(hints.MetadataPaths) == 0 && len(hints.PosterPaths) == 0 && len(hints.BackdropPaths) == 0 {
		return StoredMetadata{}, fmt.Errorf("%w: no sidecars adjacent to %q", ErrNotFound, cleanPath)
	}

	existing, err := s.loadOrEmpty(ctx, itemID)
	if err != nil {
		return StoredMetadata{}, err
	}

	var (
		incoming      metacodec.CanonicalMetadata
		foundMetadata bool
		rawArtwork    = make(map[string][]byte)
	)

	if useHints {
		for _, metaPath := range hints.MetadataPaths {
			codecName := sidecarCodecForPath(metaPath)
			codec, ok := s.registry.Get(codecName)
			if !ok {
				return StoredMetadata{}, fmt.Errorf("%w: %q", metacodec.ErrUnknownCodec, codecName)
			}
			rc, openErr := backend.OpenRange(ctx, metaPath, 0, 0)
			if openErr != nil {
				if errors.Is(openErr, storage.ErrNotFound) {
					continue
				}
				return StoredMetadata{}, fmt.Errorf("metadata: open sidecar %q: %w", metaPath, openErr)
			}
			decoded, decErr := codec.Decode(rc)
			_ = rc.Close()
			if decErr != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: decode sidecar %q: %w", metaPath, decErr)
			}
			incoming = decoded
			foundMetadata = true
			break
		}

		hintedArtwork := []sidecarArtworkSlot{
			{slot: "poster", candidates: hints.PosterPaths},
			{slot: "backdrop", candidates: hints.BackdropPaths},
		}
		for _, slotDef := range hintedArtwork {
			for _, candPath := range slotDef.candidates {
				raw, readErr := readBoundedSidecar(ctx, backend, candPath, maxArtworkBytes)
				if readErr != nil {
					if errors.Is(readErr, storage.ErrNotFound) {
						continue
					}
					return StoredMetadata{}, fmt.Errorf("metadata: read artwork %q: %w", candPath, readErr)
				}
				if _, err := DetectImageFormat(raw); err != nil {
					return StoredMetadata{}, fmt.Errorf("metadata: artwork %q: %w", candPath, err)
				}
				rawArtwork[slotDef.slot] = raw
				break
			}
		}
	} else {
		dir := path.Dir(cleanPath)
		if dir == "." {
			dir = ""
		}
		ext := path.Ext(cleanPath)
		stem := strings.TrimSuffix(cleanPath, ext)

		metaCandidates := []sidecarMetadataCandidate{
			{relPath: stem + ".goby.json", codecName: "goby"},
			{relPath: joinRel(dir, "metadata.goby.json"), codecName: "goby"},
			{relPath: stem + ".nfo", codecName: "emby_nfo"},
			{relPath: joinRel(dir, "movie.nfo"), codecName: "emby_nfo"},
			{relPath: joinRel(dir, "tvshow.nfo"), codecName: "emby_nfo"},
			{relPath: joinRel(dir, "season.nfo"), codecName: "emby_nfo"},
		}

		for _, cand := range metaCandidates {
			exists, err := sidecarFileExists(ctx, backend, cand.relPath)
			if err != nil {
				return StoredMetadata{}, err
			}
			if !exists {
				continue
			}
			codec, ok := s.registry.Get(cand.codecName)
			if !ok {
				return StoredMetadata{}, fmt.Errorf("%w: %q", metacodec.ErrUnknownCodec, cand.codecName)
			}
			rc, err := backend.OpenRange(ctx, cand.relPath, 0, 0)
			if err != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: open sidecar %q: %w", cand.relPath, err)
			}
			decoded, decErr := codec.Decode(rc)
			_ = rc.Close()
			if decErr != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: decode sidecar %q: %w", cand.relPath, decErr)
			}
			incoming = decoded
			foundMetadata = true
			break
		}

		artworkSlots := []sidecarArtworkSlot{
			{
				slot: "poster",
				candidates: []string{
					stem + "-poster.jpg",
					stem + "-poster.jpeg",
					stem + "-poster.png",
					stem + "-poster.webp",
					joinRel(dir, "poster.jpg"),
					joinRel(dir, "poster.jpeg"),
					joinRel(dir, "poster.png"),
					joinRel(dir, "poster.webp"),
					joinRel(dir, "folder.jpg"),
					joinRel(dir, "folder.png"),
				},
			},
			{
				slot: "backdrop",
				candidates: []string{
					stem + "-backdrop.jpg",
					stem + "-backdrop.jpeg",
					stem + "-backdrop.png",
					stem + "-backdrop.webp",
					stem + "-fanart.jpg",
					stem + "-fanart.png",
					joinRel(dir, "backdrop.jpg"),
					joinRel(dir, "backdrop.jpeg"),
					joinRel(dir, "backdrop.png"),
					joinRel(dir, "backdrop.webp"),
					joinRel(dir, "fanart.jpg"),
					joinRel(dir, "fanart.png"),
				},
			},
		}

		// Read and validate all discovered sidecar artwork before committing any
		// blobs or repository state.
		for _, slotDef := range artworkSlots {
			for _, candPath := range slotDef.candidates {
				exists, err := sidecarFileExists(ctx, backend, candPath)
				if err != nil {
					return StoredMetadata{}, err
				}
				if !exists {
					continue
				}
				raw, err := readBoundedSidecar(ctx, backend, candPath, maxArtworkBytes)
				if err != nil {
					return StoredMetadata{}, fmt.Errorf("metadata: read artwork %q: %w", candPath, err)
				}
				if _, err := DetectImageFormat(raw); err != nil {
					return StoredMetadata{}, fmt.Errorf("metadata: artwork %q: %w", candPath, err)
				}
				rawArtwork[slotDef.slot] = raw
				break
			}
		}
	}

	if !foundMetadata && len(rawArtwork) == 0 {
		return StoredMetadata{}, fmt.Errorf("%w: no sidecars adjacent to %q", ErrNotFound, cleanPath)
	}

	// Write-before-commit: store validated artwork into blob.Store before entering
	// the transactional metadata update so disk/network I/O never holds DB locks.
	if len(rawArtwork) > 0 && !isFieldLocked(existing.LockedFields, "artwork") {
		if s.blobs == nil {
			return StoredMetadata{}, errors.New("metadata: nil blob store")
		}
		if incoming.Artwork == nil {
			incoming.Artwork = make(map[string]string, len(rawArtwork))
		}
		for _, slot := range sortedMapKeys(rawArtwork) {
			key, _, err := s.blobs.Put(ctx, bytes.NewReader(rawArtwork[slot]))
			if err != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: store artwork %q: %w", slot, err)
			}
			incoming.Artwork[slot] = key
		}
	}

	stored, err := s.repo.Update(ctx, itemID, func(latest StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		merged := metacodec.ApplyWithLocks(latest.Canonical, incoming, latest.LockedFields)
		return merged, latest.LockedFields, nil
	})
	if err != nil {
		return StoredMetadata{}, err
	}

	s.publishDelta(ctx, stored, "sidecar")
	return stored, nil
}

// UpdateManual applies an administrator's manual metadata edit and appends
// locked fields so subsequent imports or scrapes cannot overwrite them.
// When lockFields is non-empty, those field names are added to locked_fields;
// when lockFields is empty, all non-zero fields set in patch are automatically
// locked.
func (s *Service) UpdateManual(
	ctx context.Context,
	itemID int64,
	patch metacodec.CanonicalMetadata,
	lockFields []string,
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

	toLock := lockFields
	if len(toLock) == 0 {
		toLock = editedFieldsFromPatch(patch)
	}

	stored, err := s.repo.Update(ctx, itemID, func(existing StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		// Admin edits intentionally override existing locks.
		merged := metacodec.ApplyWithLocks(existing.Canonical, patch, nil)

		combinedLocks := make([]string, 0, len(existing.LockedFields)+len(toLock))
		combinedLocks = append(combinedLocks, existing.LockedFields...)
		combinedLocks = append(combinedLocks, toLock...)
		return merged, combinedLocks, nil
	})
	if err != nil {
		return StoredMetadata{}, err
	}

	s.publishDelta(ctx, stored, "manual_update")
	return stored, nil
}

// UnlockFields removes the specified fields from itemID's locked_fields list
// so future imports and scrapes may update them again.
func (s *Service) UnlockFields(ctx context.Context, itemID int64, fields []string) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}

	remove := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		if norm := normalizeFieldName(f); norm != "" {
			remove[norm] = struct{}{}
		}
	}

	stored, err := s.repo.Update(ctx, itemID, func(existing StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
		if !exists {
			return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		remaining := make([]string, 0, len(existing.LockedFields))
		for _, f := range existing.LockedFields {
			if _, drop := remove[normalizeFieldName(f)]; !drop {
				remaining = append(remaining, f)
			}
		}
		return existing.Canonical, remaining, nil
	})
	if err != nil {
		return StoredMetadata{}, err
	}

	s.publishDelta(ctx, stored, "unlock")
	return stored, nil
}

// UnlockAllFields clears all locked_fields for itemID so future imports,
// scrapes, and re-identifications may update every field.
func (s *Service) UnlockAllFields(ctx context.Context, itemID int64) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}

	stored, err := s.repo.Update(ctx, itemID, func(existing StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
		if !exists {
			return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return existing.Canonical, nil, nil
	})
	if err != nil {
		return StoredMetadata{}, err
	}

	s.publishDelta(ctx, stored, "unlock")
	return stored, nil
}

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
