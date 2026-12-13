package metadata

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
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

type txDeltaUpdater interface {
	SetEventBus(b bus.Bus)
	PublishesCatalogDeltaInTx() bool
	UpdateWithDeltaReason(ctx context.Context, itemID int64, reason string, fn UpdateFunc) (StoredMetadata, error)
}

// NewService constructs a metadata Service wired to repo, blobs, and eventBus.
func NewService(repo Repository, blobs blob.Store, eventBus bus.Bus, opts ...Option) *Service {
	if txRepo, ok := repo.(txDeltaUpdater); ok {
		txRepo.SetEventBus(eventBus)
	}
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

func (s *Service) updateAndPublish(ctx context.Context, itemID int64, reason string, fn UpdateFunc) (StoredMetadata, error) {
	if txRepo, ok := s.repo.(txDeltaUpdater); ok && txRepo.PublishesCatalogDeltaInTx() {
		return txRepo.UpdateWithDeltaReason(ctx, itemID, reason, fn)
	}
	stored, err := s.repo.Update(ctx, itemID, fn)
	if err != nil {
		return StoredMetadata{}, err
	}
	s.publishDelta(ctx, stored, reason)
	return stored, nil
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

	return s.updateAndPublish(ctx, itemID, deltaReason, func(latest StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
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

	return s.updateAndPublish(ctx, itemID, "import", func(existing StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		merged := metacodec.ApplyWithLocks(existing.Canonical, incoming, existing.LockedFields)
		return merged, existing.LockedFields, nil
	})
}
