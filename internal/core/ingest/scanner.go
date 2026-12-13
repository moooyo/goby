package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultScanWorkers   = 8
	defaultScanBatchSize = 512

	maxTargetedDeltaItemIDs = 32

	prioritySeriesMetadataImport int16 = 70
	prioritySeasonMetadataImport int16 = 75
	priorityMetadataImport       int16 = 80
	prioritySubtitleExtract      int16 = 120
	priorityBuildMediaIndex      int16 = 130
)

// ExistingAsset captures the persisted file metadata needed for O(1) skip
// comparison and move/rename relocation during incremental library rescans.
type ExistingAsset struct {
	ItemID        int64
	AssetID       int64
	RelPath       string
	FileSize      int64
	MtimeNS       int64
	MediaRevision int32
	Fingerprint   string
	Status        string
	SidecarDigest string
}

// ScannedAsset holds a newly discovered or modified media file along with its
// parsed canonical identity, probed technical facts, and matched local sidecars.
type ScannedAsset struct {
	RelPath          string
	FileSize         int64
	MtimeNS          int64
	Fingerprint      string
	Parsed           ParsedMedia
	Facts            probe.AssetFacts
	SidecarSubtitles []string
	SidecarMetadata  []string
	SidecarPosters   []string
	SidecarBackdrops []string
	SidecarDigest    string
	MediaRevision    int32
}

// IngestBatch carries a bounded batch of probed assets (and optional missing paths)
// to be committed in a single concurrent MVCC transaction.
type IngestBatch struct {
	Assets       []ScannedAsset
	MissingPaths []string
}

// UpsertedRecord reports the persisted database identifiers for an upserted asset.
type UpsertedRecord struct {
	ItemID        int64
	SeriesID      int64
	SeasonID      int64
	VersionID     int64
	AssetID       int64
	RelPath       string
	MediaRevision int32
	CanonicalKey  string
	EpisodeNumber int
}

// Repository defines the persistence boundary for fast read-only media ingest.
type Repository interface {
	LoadExistingAssets(ctx context.Context, libraryID int64) (map[string]ExistingAsset, error)
	UpsertBatch(ctx context.Context, libraryID int64, batch IngestBatch) ([]UpsertedRecord, error)
	MarkMissing(ctx context.Context, libraryID int64, relPaths []string) (int, error)
}

// RelocateRequest describes an in-place path and mtime update for an existing
// media asset whose partial content fingerprint matched a moved or renamed file.
type RelocateRequest struct {
	AssetID    int64
	NewRelPath string
	MtimeNS    int64
}

// RelocationRepository is an optional Repository extension that preserves
// media_assets primary keys (and attached subtitles, fonts, markers, and
// segment cache entries) when files are moved or renamed.
type RelocationRepository interface {
	RelocateAssets(ctx context.Context, libraryID int64, moves []RelocateRequest) ([]UpsertedRecord, error)
}

// SidecarDigestUpdate carries the new deterministic sidecar digest for an
// unchanged media asset whose sidecars were newly discovered or modified.
type SidecarDigestUpdate struct {
	AssetID       int64
	SidecarDigest string
}

// SidecarDigestRepository is an optional Repository extension that persists
// updated sidecar digests on media_assets so subsequent rescans with unchanged
// sidecars enqueue zero duplicate jobs.
type SidecarDigestRepository interface {
	UpdateSidecarDigests(ctx context.Context, libraryID int64, updates []SidecarDigestUpdate) error
}

// Prober extracts authoritative technical container, stream, and chapter facts
// for a media file via the resident Rust libavformat engine.
type Prober interface {
	Probe(ctx context.Context, backend storage.Backend, relPath string) (probe.AssetFacts, error)
}

// ScanStats summarizes one library scan pass.
type ScanStats struct {
	LibraryID        int64
	FilesVisited     int
	UnchangedSkipped int
	Probed           int
	PendingProbe     int
	Upserted         int
	Relocated        int
	MarkedMissing    int
	Errors           int
	JobsEnqueued     int
	ItemIDs          []int64
	Duration         time.Duration
}

// CatalogDeltaEvent is published on bus.TopicCatalogDelta when a scan modifies
// a library's catalog items or assets so CQRS shards refresh incrementally.
type CatalogDeltaEvent struct {
	LibraryID     int64   `json:"library_id"`
	Upserted      int     `json:"upserted"`
	Relocated     int     `json:"relocated,omitempty"`
	MarkedMissing int     `json:"marked_missing"`
	ItemIDs       []int64 `json:"item_ids,omitempty"`
}

// MetadataImportPayload is the job payload enqueued for jobs.KindMetadataImport.
type MetadataImportPayload struct {
	LibraryID         int64             `json:"library_id"`
	ItemID            int64             `json:"item_id,omitempty"`
	CanonicalKey      string            `json:"canonical_key"`
	Kind              string            `json:"kind"`
	RelPath           string            `json:"rel_path"`
	SidecarMetadata   []string          `json:"sidecar_metadata,omitempty"`
	SidecarPosters    []string          `json:"sidecar_posters,omitempty"`
	SidecarBackdrops  []string          `json:"sidecar_backdrops,omitempty"`
	SidecarHintsKnown bool              `json:"sidecar_hints_known,omitempty"`
	ExternalIDs       map[string]string `json:"external_ids,omitempty"`
	SeriesTitle       string            `json:"series_title,omitempty"`
	ReleaseYear       int               `json:"release_year,omitempty"`
	SeasonNumber      int               `json:"season_number,omitempty"`
	EpisodeNumber     int               `json:"episode_number,omitempty"`
}

// SubtitleExtractPayload is the job payload enqueued for jobs.KindSubtitleExtract.
type SubtitleExtractPayload struct {
	LibraryID             int64    `json:"library_id"`
	ItemID                int64    `json:"item_id,omitempty"`
	AssetID               int64    `json:"asset_id,omitempty"`
	RelPath               string   `json:"rel_path"`
	MediaRevision         int32    `json:"media_revision"`
	EmbeddedStreamIndices []int    `json:"embedded_stream_indices,omitempty"`
	SidecarSubtitles      []string `json:"sidecar_subtitles,omitempty"`
}

// BuildMediaIndexPayload is the job payload enqueued for jobs.KindBuildMediaIndex.
type BuildMediaIndexPayload struct {
	LibraryID     int64  `json:"library_id"`
	AssetID       int64  `json:"asset_id"`
	RelPath       string `json:"rel_path"`
	MediaRevision int32  `json:"media_revision"`
}

// ScannerConfig tunes worker concurrency, transaction batch size, and Walk pagination.
type ScannerConfig struct {
	Workers      int
	BatchSize    int
	WalkPageSize int
	// SyncProbe forces inline Prober execution during Phase 1 scan instead of
	// deferring container probing to Phase 2 background jobs + on-demand playback.
	SyncProbe bool
}

// LibraryTarget describes one library root to scan read-only.
type LibraryTarget struct {
	LibraryID int64
	Kind      string
	Prefix    string // Optional sub-prefix; missing detection runs only on full walks (Prefix == "").
	Backend   storage.Backend
}

// Scanner executes Phase 1 fast read-only library scans: paginated walk, O(1)
// unchanged skip, fast partial fingerprinting, batched MVCC upserts with
// probe_source='pending', non-destructive missing marking, async Phase 2
// probe/index/metadata job enqueueing, and catalog delta publication.
type Scanner struct {
	repo     Repository
	queue    jobs.Queue
	eventBus bus.Bus
	prober   Prober
	cfg      ScannerConfig
}

// NewScanner constructs a Scanner with normalized defaults (Workers=8, BatchSize=512).
func NewScanner(
	repo Repository,
	queue jobs.Queue,
	eventBus bus.Bus,
	prober Prober,
	cfg ScannerConfig,
) *Scanner {
	if cfg.Workers <= 0 {
		cfg.Workers = defaultScanWorkers
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultScanBatchSize
	}
	if cfg.WalkPageSize <= 0 {
		cfg.WalkPageSize = storage.DefaultWalkPageSize
	}
	return &Scanner{
		repo:     repo,
		queue:    queue,
		eventBus: eventBus,
		prober:   prober,
		cfg:      cfg,
	}
}

// ScanLibraries scans multiple libraries concurrently, taking advantage of
// PostgreSQL 17 MVCC transactions with zero global single-writer lock.
func (s *Scanner) ScanLibraries(ctx context.Context, targets []LibraryTarget) ([]ScanStats, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	results := make([]ScanStats, len(targets))
	errs := make([]error, len(targets))

	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func(idx int, tgt LibraryTarget) {
			defer wg.Done()
			st, err := s.ScanLibrary(ctx, tgt)
			results[idx] = st
			errs[idx] = err
		}(i, target)
	}
	wg.Wait()

	return results, errors.Join(errs...)
}

type probeTask struct {
	entry            storage.FileEntry
	relPath          string
	nextRevision     int32
	fingerprint      string
	sidecarSubtitles []string
	sidecarMetadata  []string
	sidecarPosters   []string
	sidecarBackdrops []string
	sidecarDigest    string
}

type probeResult struct {
	asset        ScannedAsset
	probed       bool
	pendingProbe bool
	err          error
}

type fpSizeKey struct {
	fingerprint string
	fileSize    int64
}

type sidecarFile struct {
	relPath string
	size    int64
	mtimeNS int64
}

type unchangedMediaFile struct {
	relPath  string
	existing ExistingAsset
}

type sidecarIndex struct {
	dirSubtitles map[string][]sidecarFile
	dirMetadata  map[string][]sidecarFile
	dirArtwork   map[string][]sidecarFile
}

func newSidecarIndex() *sidecarIndex {
	return &sidecarIndex{
		dirSubtitles: make(map[string][]sidecarFile),
		dirMetadata:  make(map[string][]sidecarFile),
		dirArtwork:   make(map[string][]sidecarFile),
	}
}

func (idx *sidecarIndex) matchSubtitles(mediaRelPath string) (paths []string, maxMtime int64, digest string) {
	dir := path.Dir(mediaRelPath)
	subs := idx.dirSubtitles[dir]
	if len(subs) == 0 {
		return nil, 0, ""
	}
	var matched []sidecarFile
	for _, sub := range subs {
		if _, ok := ParseSubtitleSidecar(mediaRelPath, sub.relPath); ok {
			paths = append(paths, sub.relPath)
			matched = append(matched, sub)
			if sub.mtimeNS > maxMtime {
				maxMtime = sub.mtimeNS
			}
		}
	}
	return paths, maxMtime, hashSidecarFiles(matched)
}

type rankedSidecar struct {
	relPath string
	rank    int
	size    int64
	mtimeNS int64
}

func metadataSidecarRank(mediaRelPath, metaRelPath string) (int, bool) {
	if !matchesMetadataSidecar(mediaRelPath, metaRelPath) {
		return 0, false
	}
	mediaPath := normalizeRelPath(mediaRelPath)
	metaPath := normalizeRelPath(metaRelPath)
	mediaDir := path.Dir(mediaPath)
	metaDir := path.Dir(metaPath)
	metaBase := strings.ToLower(path.Base(metaPath))

	if mediaDir != metaDir {
		if metaBase == "series.goby.json" {
			return 50, true
		}
		return 55, true // parent tvshow.nfo
	}

	mediaBase := path.Base(mediaPath)
	mediaStem := strings.ToLower(strings.TrimSuffix(mediaBase, path.Ext(mediaBase)))

	if strings.HasSuffix(metaBase, ".goby.json") {
		metaStem := strings.TrimSuffix(metaBase, ".goby.json")
		if metaStem == mediaStem {
			return 1, true
		}
		if metaBase == "metadata.goby.json" {
			return 2, true
		}
		return 3, true
	}

	metaStem := strings.TrimSuffix(metaBase, path.Ext(metaBase))
	if metaStem == mediaStem {
		return 10, true
	}
	switch metaBase {
	case "movie.nfo":
		return 20, true
	case "season.nfo":
		return 25, true
	case "tvshow.nfo":
		return 30, true
	default:
		return 35, true
	}
}

func artworkExtRank(relPath string) int {
	switch strings.ToLower(path.Ext(relPath)) {
	case ".jpg":
		return 0
	case ".jpeg":
		return 1
	case ".png":
		return 2
	case ".webp":
		return 3
	default:
		return 4
	}
}

func classifyItemArtwork(mediaRelPath, artRelPath string) (slot string, rank int, ok bool) {
	mediaPath := normalizeRelPath(mediaRelPath)
	artPath := normalizeRelPath(artRelPath)
	if path.Dir(mediaPath) != path.Dir(artPath) {
		return "", 0, false
	}
	mediaBase := path.Base(mediaPath)
	mediaStem := strings.ToLower(strings.TrimSuffix(mediaBase, path.Ext(mediaBase)))

	artBase := strings.ToLower(path.Base(artPath))
	artStem := strings.TrimSuffix(artBase, path.Ext(artBase))
	extRank := artworkExtRank(artPath)

	switch {
	case artStem == mediaStem+"-poster":
		return "poster", 10 + extRank, true
	case artStem == "poster":
		return "poster", 20 + extRank, true
	case artStem == "folder":
		return "poster", 30 + extRank, true
	case artStem == mediaStem+"-backdrop":
		return "backdrop", 10 + extRank, true
	case artStem == mediaStem+"-fanart":
		return "backdrop", 15 + extRank, true
	case artStem == "backdrop":
		return "backdrop", 20 + extRank, true
	case artStem == "fanart":
		return "backdrop", 30 + extRank, true
	default:
		return "", 0, false
	}
}

func sortRankedPaths(items []rankedSidecar) ([]string, int64) {
	if len(items) == 0 {
		return nil, 0
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].rank != items[j].rank {
			return items[i].rank < items[j].rank
		}
		return items[i].relPath < items[j].relPath
	})
	out := make([]string, len(items))
	var maxMtime int64
	for i, it := range items {
		out[i] = it.relPath
		if it.mtimeNS > maxMtime {
			maxMtime = it.mtimeNS
		}
	}
	return out, maxMtime
}

func (idx *sidecarIndex) matchMediaSidecars(mediaRelPath string) (meta, posters, backdrops []string, maxMtime int64, digest string) {
	dir := path.Dir(mediaRelPath)

	var rankedMeta []rankedSidecar
	for _, m := range idx.dirMetadata[dir] {
		if rank, ok := metadataSidecarRank(mediaRelPath, m.relPath); ok {
			rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: rank, size: m.size, mtimeNS: m.mtimeNS})
		}
	}
	// Check immediate parent directory for tvshow.nfo / series.goby.json.
	if dir != "." && dir != "" {
		parentDir := path.Dir(dir)
		for _, m := range idx.dirMetadata[parentDir] {
			if rank, ok := metadataSidecarRank(mediaRelPath, m.relPath); ok {
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: rank, size: m.size, mtimeNS: m.mtimeNS})
			}
		}
	}

	var rankedPosters, rankedBackdrops []rankedSidecar
	for _, a := range idx.dirArtwork[dir] {
		slot, rank, ok := classifyItemArtwork(mediaRelPath, a.relPath)
		if !ok {
			continue
		}
		if slot == "poster" {
			rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.relPath, rank: rank, size: a.size, mtimeNS: a.mtimeNS})
		} else if slot == "backdrop" {
			rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.relPath, rank: rank, size: a.size, mtimeNS: a.mtimeNS})
		}
	}

	var mMtime, pMtime, bMtime int64
	meta, mMtime = sortRankedPaths(rankedMeta)
	posters, pMtime = sortRankedPaths(rankedPosters)
	backdrops, bMtime = sortRankedPaths(rankedBackdrops)
	maxMtime = max(mMtime, max(pMtime, bMtime))

	all := make([]sidecarFile, 0, len(rankedMeta)+len(rankedPosters)+len(rankedBackdrops))
	for _, r := range rankedMeta {
		all = append(all, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	for _, r := range rankedPosters {
		all = append(all, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	for _, r := range rankedBackdrops {
		all = append(all, sidecarFile{relPath: r.relPath, size: r.size, mtimeNS: r.mtimeNS})
	}
	return meta, posters, backdrops, maxMtime, hashSidecarFiles(all)
}

func hashSidecarFiles(files []sidecarFile) string {
	if len(files) == 0 {
		return ""
	}
	sorted := make([]sidecarFile, len(files))
	copy(sorted, files)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].relPath != sorted[j].relPath {
			return sorted[i].relPath < sorted[j].relPath
		}
		if sorted[i].size != sorted[j].size {
			return sorted[i].size < sorted[j].size
		}
		return sorted[i].mtimeNS < sorted[j].mtimeNS
	})
	h := sha256.New()
	var numBuf [16]byte
	for _, f := range sorted {
		_, _ = h.Write([]byte(f.relPath))
		_, _ = h.Write([]byte{0})
		binary.BigEndian.PutUint64(numBuf[0:8], uint64(f.size))
		binary.BigEndian.PutUint64(numBuf[8:16], uint64(f.mtimeNS))
		_, _ = h.Write(numBuf[:])
		_, _ = h.Write([]byte{0})
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func formatCombinedSidecarDigest(metaDigest, subDigest string) string {
	if metaDigest == "" && subDigest == "" {
		return ""
	}
	return "m:" + metaDigest + "|s:" + subDigest
}

func parseCombinedSidecarDigest(combined string) (metaDigest, subDigest string, hasDigest bool) {
	if combined == "" {
		return "", "", false
	}
	if !strings.HasPrefix(combined, "m:") {
		return combined, combined, true
	}
	rest := strings.TrimPrefix(combined, "m:")
	mPart, sPart, ok := strings.Cut(rest, "|s:")
	if !ok {
		return combined, combined, true
	}
	return mPart, sPart, true
}

func episodeParentDirs(episodeRelPath string) (seriesDir string, seasonDir string, hasSeasonDir bool) {
	clean := normalizeRelPath(episodeRelPath)
	dir := path.Dir(clean)
	if dir == "." || dir == "" {
		return ".", "", false
	}
	dirs := strings.Split(dir, "/")
	if _, ok := seasonFromDirs(dirs); ok {
		parent := path.Dir(dir)
		return parent, dir, true
	}
	return dir, "", false
}

func (idx *sidecarIndex) matchSeriesSidecars(episodeRelPath string) (meta, posters, backdrops []string) {
	seriesDir, _, _ := episodeParentDirs(episodeRelPath)

	var rankedMeta []rankedSidecar
	for _, m := range idx.dirMetadata[seriesDir] {
		base := strings.ToLower(path.Base(m.relPath))
		switch base {
		case "series.goby.json":
			rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 1, mtimeNS: m.mtimeNS})
		case "metadata.goby.json":
			rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 2, mtimeNS: m.mtimeNS})
		case "tvshow.nfo":
			rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 10, mtimeNS: m.mtimeNS})
		}
	}

	var rankedPosters, rankedBackdrops []rankedSidecar
	for _, a := range idx.dirArtwork[seriesDir] {
		base := strings.ToLower(path.Base(a.relPath))
		stem := strings.TrimSuffix(base, path.Ext(base))
		extRank := artworkExtRank(a.relPath)
		switch stem {
		case "poster":
			rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.relPath, rank: 10 + extRank, mtimeNS: a.mtimeNS})
		case "folder":
			rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.relPath, rank: 20 + extRank, mtimeNS: a.mtimeNS})
		case "backdrop":
			rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.relPath, rank: 10 + extRank, mtimeNS: a.mtimeNS})
		case "fanart":
			rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.relPath, rank: 20 + extRank, mtimeNS: a.mtimeNS})
		}
	}

	meta, _ = sortRankedPaths(rankedMeta)
	posters, _ = sortRankedPaths(rankedPosters)
	backdrops, _ = sortRankedPaths(rankedBackdrops)
	return meta, posters, backdrops
}

func (idx *sidecarIndex) matchSeasonSidecars(episodeRelPath string, seasonNum int) (meta, posters, backdrops []string) {
	seriesDir, seasonDir, hasSeasonDir := episodeParentDirs(episodeRelPath)

	var rankedMeta, rankedPosters, rankedBackdrops []rankedSidecar
	if hasSeasonDir {
		for _, m := range idx.dirMetadata[seasonDir] {
			base := strings.ToLower(path.Base(m.relPath))
			switch base {
			case "season.goby.json":
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 1, mtimeNS: m.mtimeNS})
			case "metadata.goby.json":
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 2, mtimeNS: m.mtimeNS})
			case "season.nfo":
				rankedMeta = append(rankedMeta, rankedSidecar{relPath: m.relPath, rank: 10, mtimeNS: m.mtimeNS})
			}
		}
		for _, a := range idx.dirArtwork[seasonDir] {
			base := strings.ToLower(path.Base(a.relPath))
			stem := strings.TrimSuffix(base, path.Ext(base))
			extRank := artworkExtRank(a.relPath)
			switch stem {
			case "poster":
				rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.relPath, rank: 10 + extRank, mtimeNS: a.mtimeNS})
			case "folder":
				rankedPosters = append(rankedPosters, rankedSidecar{relPath: a.relPath, rank: 20 + extRank, mtimeNS: a.mtimeNS})
			case "backdrop":
				rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.relPath, rank: 10 + extRank, mtimeNS: a.mtimeNS})
			case "fanart":
				rankedBackdrops = append(rankedBackdrops, rankedSidecar{relPath: a.relPath, rank: 20 + extRank, mtimeNS: a.mtimeNS})
			}
		}
	}

	// Also match season-specific posters in the series root (e.g. season01-poster.jpg).
	wantPrefix := fmt.Sprintf("season%02d-poster", seasonNum)
	if seasonNum == 0 {
		wantPrefix = "season-specials-poster"
	}
	for _, a := range idx.dirArtwork[seriesDir] {
		base := strings.ToLower(path.Base(a.relPath))
		stem := strings.TrimSuffix(base, path.Ext(base))
		if stem == wantPrefix {
			rankedPosters = append(rankedPosters, rankedSidecar{
				relPath: a.relPath,
				rank:    5 + artworkExtRank(a.relPath),
				mtimeNS: a.mtimeNS,
			})
		}
	}

	meta, _ = sortRankedPaths(rankedMeta)
	posters, _ = sortRankedPaths(rankedPosters)
	backdrops, _ = sortRankedPaths(rankedBackdrops)
	return meta, posters, backdrops
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func isAssetActive(status string) bool {
	return status == "" || status == "active"
}

// ScanLibrary executes a complete (or prefix-scoped) read-only scan of target.
func (s *Scanner) ScanLibrary(ctx context.Context, target LibraryTarget) (ScanStats, error) {
	start := time.Now()
	stats := ScanStats{LibraryID: target.LibraryID}
	defer func() {
		stats.Duration = time.Since(start)
	}()

	if s == nil || s.repo == nil {
		return stats, errors.New("ingest: scanner repository is nil")
	}
	if target.Backend == nil {
		return stats, errors.New("ingest: library storage backend is nil")
	}

	existing, err := s.repo.LoadExistingAssets(ctx, target.LibraryID)
	if err != nil {
		return stats, fmt.Errorf("ingest: load existing assets for library %d: %w", target.LibraryID, err)
	}

	seenMedia := make(map[string]struct{}, len(existing))
	changedTasks := make([]probeTask, 0)
	unchangedMedia := make([]unchangedMediaFile, 0)
	sidecars := newSidecarIndex()

	visitEntry := func(entry storage.FileEntry) error {
		if entry.IsDir {
			return nil
		}
		stats.FilesVisited++
		rel := normalizeRelPath(entry.RelPath)
		if rel == "" {
			return nil
		}

		switch {
		case IsMediaFile(rel):
			seenMedia[rel] = struct{}{}
			if prev, ok := existing[rel]; ok && isAssetActive(prev.Status) && prev.FileSize == entry.Size && prev.MtimeNS == entry.MtimeNS {
				stats.UnchangedSkipped++
				unchangedMedia = append(unchangedMedia, unchangedMediaFile{relPath: rel, existing: prev})
				return nil
			}
			nextRev := int32(1)
			if prev, ok := existing[rel]; ok && prev.MediaRevision >= 1 {
				nextRev = prev.MediaRevision + 1
			}
			changedTasks = append(changedTasks, probeTask{
				entry:        entry,
				relPath:      rel,
				nextRevision: nextRev,
			})

		case IsSubtitleSidecar(rel):
			dir := path.Dir(rel)
			sidecars.dirSubtitles[dir] = append(sidecars.dirSubtitles[dir], sidecarFile{relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS})

		case IsMetadataSidecar(rel):
			dir := path.Dir(rel)
			sidecars.dirMetadata[dir] = append(sidecars.dirMetadata[dir], sidecarFile{relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS})

		case IsArtworkSidecar(rel):
			dir := path.Dir(rel)
			sidecars.dirArtwork[dir] = append(sidecars.dirArtwork[dir], sidecarFile{relPath: rel, size: entry.Size, mtimeNS: entry.MtimeNS})
		}
		return nil
	}

	// Phase 1: Single-pass streaming WalkStream when supported, otherwise paginated cursor Walk.
	if sw, ok := target.Backend.(storage.StreamWalker); ok {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if err := sw.WalkStream(ctx, target.Prefix, visitEntry); err != nil {
			return stats, fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
		}
	} else {
		cursor := ""
		for {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			page, err := target.Backend.Walk(ctx, target.Prefix, cursor, s.cfg.WalkPageSize)
			if err != nil {
				return stats, fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
			}

			for _, entry := range page.Entries {
				_ = visitEntry(entry)
			}

			if page.Done || page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
	}

	touchedItemIDs := make(map[int64]struct{})
	relocatedOldPaths := make(map[string]struct{})

	// Phase 1.5: Parallel fingerprint-based move/rename relocation (preserves asset_id,
	// extracted subtitles, ASS fonts, markers, and segcache entries).
	if relocRepo, ok := s.repo.(RelocationRepository); ok && len(changedTasks) > 0 && len(existing) > 0 {
		missingBySize := make(map[int64]int)
		missingByFPSize := make(map[fpSizeKey][]ExistingAsset)
		for relPath, ex := range existing {
			if ex.Fingerprint == "" {
				continue
			}
			if _, seen := seenMedia[relPath]; seen {
				continue
			}
			if target.Prefix != "" && ex.Status != "missing" {
				continue
			}
			key := fpSizeKey{fingerprint: ex.Fingerprint, fileSize: ex.FileSize}
			missingByFPSize[key] = append(missingByFPSize[key], ex)
			missingBySize[ex.FileSize]++
		}

		if len(missingByFPSize) > 0 {
			for key, cands := range missingByFPSize {
				if len(cands) > 1 {
					sort.Slice(cands, func(i, j int) bool {
						if cands[i].AssetID != cands[j].AssetID {
							return cands[i].AssetID < cands[j].AssetID
						}
						return cands[i].RelPath < cands[j].RelPath
					})
					missingByFPSize[key] = cands
				}
			}

			type fpOutcome struct {
				fp   string
				size int64
				err  error
			}
			candTaskIndices := make([]int, 0)
			for i, task := range changedTasks {
				if _, exists := existing[task.relPath]; !exists && missingBySize[task.entry.Size] > 0 {
					candTaskIndices = append(candTaskIndices, i)
				}
			}

			outcomes := make([]fpOutcome, len(candTaskIndices))
			if len(candTaskIndices) > 0 {
				workerCount := min(s.cfg.Workers, len(candTaskIndices))
				if workerCount < 1 {
					workerCount = 1
				}
				jobCh := make(chan int, len(candTaskIndices))
				for pos := range candTaskIndices {
					jobCh <- pos
				}
				close(jobCh)

				var fpWG sync.WaitGroup
				for w := 0; w < workerCount; w++ {
					fpWG.Add(1)
					go func() {
						defer fpWG.Done()
						for pos := range jobCh {
							if err := ctx.Err(); err != nil {
								outcomes[pos] = fpOutcome{err: err}
								continue
							}
							task := changedTasks[candTaskIndices[pos]]
							ra, size, openErr := target.Backend.OpenReaderAt(ctx, task.relPath)
							if openErr != nil {
								outcomes[pos] = fpOutcome{err: fmt.Errorf("ingest: open %s: %w", task.relPath, openErr)}
								continue
							}
							fp, fpErr := ComputeFingerprint(ra, size)
							_ = ra.Close()
							if fpErr != nil {
								outcomes[pos] = fpOutcome{err: fmt.Errorf("ingest: fingerprint %s: %w", task.relPath, fpErr)}
								continue
							}
							outcomes[pos] = fpOutcome{fp: fp, size: size}
						}
					}()
				}
				fpWG.Wait()
			}

			if err := ctx.Err(); err != nil {
				return stats, err
			}

			candPosByTask := make(map[int]int, len(candTaskIndices))
			for pos, taskIdx := range candTaskIndices {
				candPosByTask[taskIdx] = pos
			}

			var relocations []RelocateRequest
			remainingTasks := make([]probeTask, 0, len(changedTasks))
			for idx, task := range changedTasks {
				if pos, isCand := candPosByTask[idx]; isCand {
					out := outcomes[pos]
					if out.err != nil {
						if isContextError(out.err) {
							return stats, out.err
						}
						stats.Errors++
						continue
					}
					if out.size == task.entry.Size {
						key := fpSizeKey{fingerprint: out.fp, fileSize: out.size}
						if cands := missingByFPSize[key]; len(cands) > 0 {
							cand := cands[0]
							missingByFPSize[key] = cands[1:]
							missingBySize[out.size]--
							relocatedOldPaths[cand.RelPath] = struct{}{}
							relocations = append(relocations, RelocateRequest{
								AssetID:    cand.AssetID,
								NewRelPath: task.relPath,
								MtimeNS:    task.entry.MtimeNS,
							})
							continue
						}
					}
					task.fingerprint = out.fp
				}
				remainingTasks = append(remainingTasks, task)
			}
			changedTasks = remainingTasks

			if len(relocations) > 0 {
				relocRecords, err := relocRepo.RelocateAssets(ctx, target.LibraryID, relocations)
				if err != nil {
					return stats, fmt.Errorf("ingest: relocate assets for library %d: %w", target.LibraryID, err)
				}
				stats.Relocated += len(relocRecords)
				for _, rec := range relocRecords {
					if rec.ItemID > 0 {
						touchedItemIDs[rec.ItemID] = struct{}{}
					}
				}
			}
		}
	}

	// Attach matching local sidecar subtitles, metadata, artwork hints, and
	// deterministic sidecar digest to each changed media file.
	for i := range changedTasks {
		var subDigest, metaDigest string
		changedTasks[i].sidecarSubtitles, _, subDigest = sidecars.matchSubtitles(changedTasks[i].relPath)
		changedTasks[i].sidecarMetadata, changedTasks[i].sidecarPosters, changedTasks[i].sidecarBackdrops, _, metaDigest = sidecars.matchMediaSidecars(changedTasks[i].relPath)
		changedTasks[i].sidecarDigest = formatCombinedSidecarDigest(metaDigest, subDigest)
	}

	// Phase 2: Bounded worker pool probing (pure-Go probe first, optional fallback)
	// and batched MVCC upserts with single-file error tolerance.
	enqueuedParents := make(map[string]struct{})
	if len(changedTasks) > 0 {
		if err := s.probeAndUpsert(ctx, target, changedTasks, sidecars, enqueuedParents, &stats, touchedItemIDs); err != nil {
			return stats, err
		}
	}

	// Phase 2.5: Sidecar change detection for unchanged media files.
	// Compare the deterministic digest over discovered sidecar (rel_path, size, mtime_ns)
	// tuples against the persisted media_assets.sidecar_digest so modified/added sidecars
	// enqueue MetadataImport / SubtitleExtract once and subsequent scans with unchanged
	// sidecars enqueue zero duplicate jobs.
	if s.queue != nil && len(unchangedMedia) > 0 {
		var sidecarJobs []jobs.EnqueueRequest
		var digestUpdates []SidecarDigestUpdate
		for _, u := range unchangedMedia {
			if u.existing.ItemID <= 0 {
				continue
			}
			metaPaths, posterPaths, backdropPaths, maxMetaMtime, metaDigest := sidecars.matchMediaSidecars(u.relPath)
			subPaths, maxSubMtime, subDigest := sidecars.matchSubtitles(u.relPath)
			currentDigest := formatCombinedSidecarDigest(metaDigest, subDigest)
			if currentDigest == u.existing.SidecarDigest {
				continue
			}

			prevMetaDigest, prevSubDigest, hasPrevDigest := parseCombinedSidecarDigest(u.existing.SidecarDigest)
			metaChanged := (hasPrevDigest && metaDigest != prevMetaDigest) || (!hasPrevDigest && maxMetaMtime > u.existing.MtimeNS)
			if metaChanged && (len(metaPaths) > 0 || len(posterPaths) > 0 || len(backdropPaths) > 0) {
				parsed := ParsePath(target.Kind, u.relPath)
				metaKey := fmt.Sprintf("lib:%d:work:%s:sidecar:%s", target.LibraryID, parsed.CanonicalKey, metaDigest)
				sidecarJobs = append(sidecarJobs, jobs.EnqueueRequest{
					Kind:        jobs.KindMetadataImport,
					ResourceKey: metaKey,
					Priority:    priorityMetadataImport,
					Payload: MetadataImportPayload{
						LibraryID:         target.LibraryID,
						ItemID:            u.existing.ItemID,
						CanonicalKey:      parsed.CanonicalKey,
						Kind:              parsed.Kind,
						RelPath:           u.relPath,
						SidecarMetadata:   metaPaths,
						SidecarPosters:    posterPaths,
						SidecarBackdrops:  backdropPaths,
						SidecarHintsKnown: true,
						ExternalIDs:       parsed.ExternalIDs,
						SeriesTitle:       parsed.SeriesTitle,
						ReleaseYear:       int(parsed.ReleaseYear),
						SeasonNumber:      parsed.SeasonNumber,
						EpisodeNumber:     parsed.EpisodeNumber,
					},
				})
			}

			subChanged := (hasPrevDigest && subDigest != prevSubDigest) || (!hasPrevDigest && maxSubMtime > u.existing.MtimeNS)
			if subChanged && len(subPaths) > 0 {
				rev := u.existing.MediaRevision
				if rev < 1 {
					rev = 1
				}
				subKey := fmt.Sprintf("lib:%d:asset:%s:sub:%s", target.LibraryID, u.relPath, subDigest)
				sidecarJobs = append(sidecarJobs, jobs.EnqueueRequest{
					Kind:        jobs.KindSubtitleExtract,
					ResourceKey: subKey,
					Priority:    prioritySubtitleExtract,
					Payload: SubtitleExtractPayload{
						LibraryID:        target.LibraryID,
						ItemID:           u.existing.ItemID,
						AssetID:          u.existing.AssetID,
						RelPath:          u.relPath,
						MediaRevision:    rev,
						SidecarSubtitles: subPaths,
					},
				})
			}

			if u.existing.AssetID > 0 {
				digestUpdates = append(digestUpdates, SidecarDigestUpdate{
					AssetID:       u.existing.AssetID,
					SidecarDigest: currentDigest,
				})
			}
		}
		if len(sidecarJobs) > 0 {
			if err := s.enqueueJobs(ctx, target.LibraryID, sidecarJobs, &stats); err != nil {
				return stats, err
			}
		}
		if len(digestUpdates) > 0 {
			if digestRepo, ok := s.repo.(SidecarDigestRepository); ok {
				if err := digestRepo.UpdateSidecarDigests(ctx, target.LibraryID, digestUpdates); err != nil {
					return stats, fmt.Errorf("ingest: update sidecar digests for library %d: %w", target.LibraryID, err)
				}
			}
		}
	}

	// Phase 3: Non-destructive missing detection after a complete library walk.
	// Only updates media_assets.status = 'missing'; preserves catalog_items and watch history.
	if target.Prefix == "" && len(existing) > 0 {
		var missingPaths []string
		for relPath, ex := range existing {
			if !isAssetActive(ex.Status) {
				continue
			}
			if _, seen := seenMedia[relPath]; seen {
				continue
			}
			if _, relocated := relocatedOldPaths[relPath]; relocated {
				continue
			}
			missingPaths = append(missingPaths, relPath)
		}
		if len(missingPaths) > 0 {
			sort.Strings(missingPaths)
			marked, err := s.repo.MarkMissing(ctx, target.LibraryID, missingPaths)
			if err != nil {
				return stats, fmt.Errorf("ingest: mark missing for library %d: %w", target.LibraryID, err)
			}
			stats.MarkedMissing = marked
		}
	}

	if len(touchedItemIDs) > 0 && len(touchedItemIDs) <= maxTargetedDeltaItemIDs {
		stats.ItemIDs = make([]int64, 0, len(touchedItemIDs))
		for id := range touchedItemIDs {
			stats.ItemIDs = append(stats.ItemIDs, id)
		}
		sort.Slice(stats.ItemIDs, func(i, j int) bool { return stats.ItemIDs[i] < stats.ItemIDs[j] })
	}

	// Phase 4: Publish compact event-bus notifications for CQRS refresh and job wakeup.
	if s.eventBus != nil {
		if stats.Upserted > 0 || stats.Relocated > 0 || stats.MarkedMissing > 0 {
			ev := CatalogDeltaEvent{
				LibraryID:     target.LibraryID,
				Upserted:      stats.Upserted,
				Relocated:     stats.Relocated,
				MarkedMissing: stats.MarkedMissing,
			}
			if stats.MarkedMissing == 0 && len(stats.ItemIDs) > 0 {
				ev.ItemIDs = stats.ItemIDs
			}
			_ = s.eventBus.Publish(ctx, bus.TopicCatalogDelta, ev)
		}
		if stats.JobsEnqueued > 0 {
			_ = s.eventBus.Publish(ctx, bus.TopicJobsWakeup, map[string]any{
				"library_id":    target.LibraryID,
				"jobs_enqueued": stats.JobsEnqueued,
			})
		}
	}

	return stats, nil
}

func (s *Scanner) probeAndUpsert(
	ctx context.Context,
	target LibraryTarget,
	tasks []probeTask,
	sidecars *sidecarIndex,
	enqueuedParents map[string]struct{},
	stats *ScanStats,
	touchedItemIDs map[int64]struct{},
) error {
	workerCount := min(s.cfg.Workers, len(tasks))
	if workerCount < 1 {
		workerCount = 1
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()

	taskCh := make(chan probeTask, workerCount*2)
	resCh := make(chan probeResult, max(workerCount*4, 32))
	flushCh := make(chan []ScannedAsset, 4)
	var jobCh chan []jobs.EnqueueRequest
	if s.queue != nil {
		jobCh = make(chan []jobs.EnqueueRequest, 4)
	}

	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range taskCh {
				if workerCtx.Err() != nil {
					return
				}
				res := s.probeOne(workerCtx, target, task)
				select {
				case resCh <- res:
				case <-workerCtx.Done():
					return
				}
			}
		}()
	}

	// Stage 3: Dedicated async job-enqueuer goroutine overlaps jobs.EnqueueBatch
	// (no FK/lock overlap with catalog_items/media_assets) with Stage 2 DB upserts.
	// Only the job-enqueuer mutates stats.JobsEnqueued.
	var (
		jobErr error
		jobWG  sync.WaitGroup
	)
	if jobCh != nil {
		jobWG.Add(1)
		go func() {
			defer jobWG.Done()
			for pending := range jobCh {
				if jobErr != nil {
					continue
				}
				if err := s.enqueueJobs(ctx, target.LibraryID, pending, stats); err != nil {
					jobErr = err
					cancelWorkers()
				}
			}
		}()
	}

	// Stage 2: Dedicated async DB flusher goroutine overlaps PostgreSQL MVCC
	// UpsertBatch commits with Stage 1 disk/container probing and Stage 3 job
	// enqueueing. Only the flusher mutates stats.Upserted, enqueuedParents, and
	// touchedItemIDs, so there is zero shared mutable state across stages.
	var (
		flushErr error
		flushWG  sync.WaitGroup
	)
	flushWG.Add(1)
	go func() {
		defer flushWG.Done()
		for batch := range flushCh {
			if flushErr != nil || workerCtx.Err() != nil {
				continue
			}
			pendingJobs, err := s.upsertBatchAndBuildJobs(ctx, target.LibraryID, batch, sidecars, enqueuedParents, stats, touchedItemIDs)
			if err != nil {
				flushErr = err
				cancelWorkers()
				continue
			}
			if jobCh != nil && len(pendingJobs) > 0 {
				select {
				case jobCh <- pendingJobs:
				case <-workerCtx.Done():
				}
			}
		}
	}()

	// Feeder goroutine pushes tasks and closes taskCh; waiter closes resCh once workers exit.
	go func() {
		defer close(taskCh)
		for _, task := range tasks {
			select {
			case taskCh <- task:
			case <-workerCtx.Done():
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		close(resCh)
	}()

	batchCap := min(s.cfg.BatchSize, len(tasks))
	batch := make([]ScannedAsset, 0, batchCap)
	var firstErr error

	sendBatch := func(b []ScannedAsset) {
		select {
		case flushCh <- b:
		case <-workerCtx.Done():
		}
	}

	for res := range resCh {
		if res.err != nil {
			if isContextError(res.err) || ctx.Err() != nil {
				if firstErr == nil {
					firstErr = res.err
					cancelWorkers()
				}
				continue
			}
			// Tolerate per-file open/fingerprint/probe failures so remaining
			// healthy files complete scanning cleanly.
			stats.Errors++
			continue
		}
		if res.probed {
			stats.Probed++
		}
		if res.pendingProbe {
			stats.PendingProbe++
		}
		batch = append(batch, res.asset)

		if len(batch) >= s.cfg.BatchSize {
			sendBatch(batch)
			batch = make([]ScannedAsset, 0, batchCap)
		}
	}

	if firstErr == nil && len(batch) > 0 {
		sendBatch(batch)
	}
	close(flushCh)
	flushWG.Wait()
	if jobCh != nil {
		close(jobCh)
		jobWG.Wait()
	}

	if firstErr != nil {
		return firstErr
	}
	if flushErr != nil {
		return flushErr
	}
	return jobErr
}

func (s *Scanner) probeOne(ctx context.Context, target LibraryTarget, task probeTask) probeResult {
	parsed := ParsePath(target.Kind, task.relPath)

	fingerprint := task.fingerprint
	if fingerprint == "" {
		readerAt, size, err := target.Backend.OpenReaderAt(ctx, task.relPath)
		if err != nil {
			return probeResult{err: fmt.Errorf("ingest: open %s: %w", task.relPath, err)}
		}
		var fpErr error
		fingerprint, fpErr = ComputeFingerprint(readerAt, size)
		_ = readerAt.Close()
		if fpErr != nil {
			return probeResult{err: fmt.Errorf("ingest: fingerprint %s: %w", task.relPath, fpErr)}
		}
	}

	var (
		facts        probe.AssetFacts
		probed       bool
		pendingProbe bool
	)
	if s.cfg.SyncProbe && s.prober != nil {
		pFacts, pErr := s.prober.Probe(ctx, target.Backend, task.relPath)
		if pErr != nil {
			return probeResult{err: fmt.Errorf("ingest: probe %s: %w", task.relPath, pErr)}
		}
		facts = pFacts
		if facts.Container == "" {
			facts.Container = ContainerHint(task.relPath)
		}
		if facts.ProbeSource == "" {
			facts.ProbeSource = probe.SourceRust
		}
		probed = true
	} else {
		facts = probe.AssetFacts{
			Container:   ContainerHint(task.relPath),
			ProbeSource: probe.SourcePending,
		}
		pendingProbe = true
	}

	return probeResult{
		asset: ScannedAsset{
			RelPath:          task.relPath,
			FileSize:         task.entry.Size,
			MtimeNS:          task.entry.MtimeNS,
			Fingerprint:      fingerprint,
			Parsed:           parsed,
			Facts:            facts,
			SidecarSubtitles: task.sidecarSubtitles,
			SidecarMetadata:  task.sidecarMetadata,
			SidecarPosters:   task.sidecarPosters,
			SidecarBackdrops: task.sidecarBackdrops,
			SidecarDigest:    task.sidecarDigest,
			MediaRevision:    task.nextRevision,
		},
		probed:       probed,
		pendingProbe: pendingProbe,
	}
}

func (s *Scanner) upsertBatchAndBuildJobs(
	ctx context.Context,
	libraryID int64,
	assets []ScannedAsset,
	sidecars *sidecarIndex,
	enqueuedParents map[string]struct{},
	stats *ScanStats,
	touchedItemIDs map[int64]struct{},
) ([]jobs.EnqueueRequest, error) {
	if len(assets) == 0 {
		return nil, nil
	}

	records, err := s.repo.UpsertBatch(ctx, libraryID, IngestBatch{Assets: assets})
	if err != nil {
		return nil, fmt.Errorf("ingest: upsert batch for library %d: %w", libraryID, err)
	}
	stats.Upserted += len(assets)

	for _, rec := range records {
		if rec.ItemID > 0 {
			touchedItemIDs[rec.ItemID] = struct{}{}
		}
		if rec.SeriesID > 0 {
			touchedItemIDs[rec.SeriesID] = struct{}{}
		}
		if rec.SeasonID > 0 {
			touchedItemIDs[rec.SeasonID] = struct{}{}
		}
	}

	if s.queue == nil {
		return nil, nil
	}

	recsByPath := make(map[string][]UpsertedRecord, len(records))
	for _, rec := range records {
		recsByPath[rec.RelPath] = append(recsByPath[rec.RelPath], rec)
	}

	pendingJobs := make([]jobs.EnqueueRequest, 0, len(assets)*2)
	for _, asset := range assets {
		recs := recsByPath[asset.RelPath]
		if len(recs) == 0 {
			recs = []UpsertedRecord{{}}
		}
		primaryRec := recs[0]
		rev := asset.MediaRevision
		if primaryRec.MediaRevision > 0 {
			rev = primaryRec.MediaRevision
		}

		// Enqueue parent series and season MetadataImport jobs (deduplicated) with
		// higher priority than episodes so series-level TMDB IDs populate first.
		if asset.Parsed.Kind == ItemKindEpisode {
			if primaryRec.SeriesID > 0 && asset.Parsed.SeriesCanonicalKey != "" {
				seriesKey := fmt.Sprintf("lib:%d:work:%s", libraryID, asset.Parsed.SeriesCanonicalKey)
				if _, seen := enqueuedParents[seriesKey]; !seen {
					enqueuedParents[seriesKey] = struct{}{}
					sMeta, sPosters, sBackdrops := sidecars.matchSeriesSidecars(asset.RelPath)
					pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
						Kind:        jobs.KindMetadataImport,
						ResourceKey: seriesKey,
						Priority:    prioritySeriesMetadataImport,
						Payload: MetadataImportPayload{
							LibraryID:         libraryID,
							ItemID:            primaryRec.SeriesID,
							CanonicalKey:      asset.Parsed.SeriesCanonicalKey,
							Kind:              ItemKindSeries,
							RelPath:           asset.RelPath,
							SidecarMetadata:   sMeta,
							SidecarPosters:    sPosters,
							SidecarBackdrops:  sBackdrops,
							SidecarHintsKnown: true,
							ExternalIDs:       asset.Parsed.ExternalIDs,
							SeriesTitle:       asset.Parsed.SeriesTitle,
							ReleaseYear:       int(asset.Parsed.ReleaseYear),
						},
					})
				}
			}

			if primaryRec.SeasonID > 0 && asset.Parsed.SeasonCanonicalKey != "" {
				seasonKey := fmt.Sprintf("lib:%d:work:%s", libraryID, asset.Parsed.SeasonCanonicalKey)
				if _, seen := enqueuedParents[seasonKey]; !seen {
					enqueuedParents[seasonKey] = struct{}{}
					snMeta, snPosters, snBackdrops := sidecars.matchSeasonSidecars(asset.RelPath, asset.Parsed.SeasonNumber)
					pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
						Kind:        jobs.KindMetadataImport,
						ResourceKey: seasonKey,
						Priority:    prioritySeasonMetadataImport,
						Payload: MetadataImportPayload{
							LibraryID:         libraryID,
							ItemID:            primaryRec.SeasonID,
							CanonicalKey:      asset.Parsed.SeasonCanonicalKey,
							Kind:              ItemKindSeason,
							RelPath:           asset.RelPath,
							SidecarMetadata:   snMeta,
							SidecarPosters:    snPosters,
							SidecarBackdrops:  snBackdrops,
							SidecarHintsKnown: true,
							ExternalIDs:       asset.Parsed.ExternalIDs,
							SeriesTitle:       asset.Parsed.SeriesTitle,
							ReleaseYear:       int(asset.Parsed.ReleaseYear),
							SeasonNumber:      asset.Parsed.SeasonNumber,
						},
					})
				}
			}
		}

		// Enqueue asynchronous metadata import (deduplicated per canonical work,
		// emitting one job per covered episode for multi-episode files).
		for _, rec := range recs {
			canonicalKey := rec.CanonicalKey
			if canonicalKey == "" {
				canonicalKey = asset.Parsed.CanonicalKey
			}
			epNum := rec.EpisodeNumber
			if epNum <= 0 {
				epNum = asset.Parsed.EpisodeNumber
			}
			metaKey := fmt.Sprintf("lib:%d:work:%s", libraryID, canonicalKey)
			pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
				Kind:        jobs.KindMetadataImport,
				ResourceKey: metaKey,
				Priority:    priorityMetadataImport,
				Payload: MetadataImportPayload{
					LibraryID:         libraryID,
					ItemID:            rec.ItemID,
					CanonicalKey:      canonicalKey,
					Kind:              asset.Parsed.Kind,
					RelPath:           asset.RelPath,
					SidecarMetadata:   asset.SidecarMetadata,
					SidecarPosters:    asset.SidecarPosters,
					SidecarBackdrops:  asset.SidecarBackdrops,
					SidecarHintsKnown: true,
					ExternalIDs:       asset.Parsed.ExternalIDs,
					SeriesTitle:       asset.Parsed.SeriesTitle,
					ReleaseYear:       int(asset.Parsed.ReleaseYear),
					SeasonNumber:      asset.Parsed.SeasonNumber,
					EpisodeNumber:     epNum,
				},
			})
		}

		// Enqueue low-priority subtitle extraction once per physical asset when embedded or sidecar subtitles exist.
		var embeddedSubIndices []int
		for _, st := range asset.Facts.Streams {
			if st.Kind == probe.KindSubtitle {
				embeddedSubIndices = append(embeddedSubIndices, st.Index)
			}
		}
		if len(embeddedSubIndices) > 0 || len(asset.SidecarSubtitles) > 0 {
			subKey := fmt.Sprintf("lib:%d:asset:%s:rev:%d", libraryID, asset.RelPath, rev)
			pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
				Kind:        jobs.KindSubtitleExtract,
				ResourceKey: subKey,
				Priority:    prioritySubtitleExtract,
				Payload: SubtitleExtractPayload{
					LibraryID:             libraryID,
					ItemID:                primaryRec.ItemID,
					AssetID:               primaryRec.AssetID,
					RelPath:               asset.RelPath,
					MediaRevision:         rev,
					EmbeddedStreamIndices: embeddedSubIndices,
					SidecarSubtitles:      asset.SidecarSubtitles,
				},
			})
		}

		// Enqueue Phase 2 Rust media probe + precomputed CMAF container index build
		// once per physical asset (all pending assets get probed; indexable containers
		// additionally build goby.idx.v2).
		if asset.Facts.ProbeSource == probe.SourcePending || isCMAFIndexableContainer(asset.Facts.Container, asset.RelPath) {
			idxKey := fmt.Sprintf("lib:%d:asset:%s:rev:%d", libraryID, asset.RelPath, rev)
			if primaryRec.AssetID > 0 {
				idxKey = "asset:" + strconv.FormatInt(primaryRec.AssetID, 10)
			}
			pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
				Kind:        jobs.KindBuildMediaIndex,
				ResourceKey: idxKey,
				Priority:    priorityBuildMediaIndex,
				Payload: BuildMediaIndexPayload{
					LibraryID:     libraryID,
					AssetID:       primaryRec.AssetID,
					RelPath:       asset.RelPath,
					MediaRevision: rev,
				},
			})
		}
	}

	return pendingJobs, nil
}

func isCMAFIndexableContainer(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mp4", "m4v", "mov", "mkv", "matroska", "webm":
		return true
	default:
		return false
	}
}

func (s *Scanner) enqueueJobs(
	ctx context.Context,
	libraryID int64,
	pendingJobs []jobs.EnqueueRequest,
	stats *ScanStats,
) error {
	if len(pendingJobs) == 0 || s.queue == nil {
		return nil
	}
	if batcher, ok := s.queue.(jobs.BatchEnqueuer); ok {
		inserted, err := batcher.EnqueueBatch(ctx, pendingJobs)
		if err != nil {
			return fmt.Errorf("ingest: bulk enqueue jobs for library %d: %w", libraryID, err)
		}
		stats.JobsEnqueued += inserted
	} else {
		for _, req := range pendingJobs {
			_, inserted, err := s.queue.Enqueue(ctx, req)
			if err != nil {
				return fmt.Errorf("ingest: enqueue %s (%s): %w", req.Kind, req.ResourceKey, err)
			}
			if inserted {
				stats.JobsEnqueued++
			}
		}
	}
	return nil
}
