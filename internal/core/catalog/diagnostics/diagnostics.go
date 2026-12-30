package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/kernel/singleflight"
)

// Diagnostic category constants accepted by DiagnosticsStore.QueryMediaDiagnostics.
const (
	DiagCategoryUnmatched      = "unmatched"
	DiagCategoryMissingArtwork = "missing_artwork"
	DiagCategoryProbeFailed    = "probe_failed"
	DiagCategoryProbePending   = "probe_pending"
	DiagCategoryMissingFiles   = "missing_files"
	DiagCategoryDuplicates     = "duplicates"
)

// Reprobe scope constants accepted by DiagnosticsStore.ResetLibraryProbesPending.
const (
	ReprobeScopeFailed  = "failed"
	ReprobeScopePending = "pending"
	ReprobeScopeAll     = "all"
)

const (
	defaultMediaDiagnosticsLimit = 50
	maxMediaDiagnosticsLimit     = 200
	defaultReprobeLibraryLimit   = 500
	maxReprobeLibraryLimit       = 2000
	defaultSummaryCacheTTL       = 30 * time.Second
	defaultSummaryFlightTimeout  = 30 * time.Second
	maxSummaryCacheEntries       = 256
)

// ErrInvalidDiagnosticsFilter indicates an unsupported diagnostic category, kind, or reprobe scope.
var ErrInvalidDiagnosticsFilter = errors.New("catalog: invalid diagnostics filter")

// MediaDiagnosticsSummary aggregates library or server-wide media health counters.
type MediaDiagnosticsSummary struct {
	UnmatchedItems      int `json:"unmatched_items"`
	MissingArtworkItems int `json:"missing_artwork_items"`
	ProbeFailedAssets   int `json:"probe_failed_assets"`
	ProbePendingAssets  int `json:"probe_pending_assets"`
	MissingAssets       int `json:"missing_assets"`
	OrphanAssets        int `json:"orphan_assets"`
	DuplicateGroups     int `json:"duplicate_groups"`
}

// MediaDiagnosticEntry describes one catalog item or media asset flagged by diagnostics.
type MediaDiagnosticEntry struct {
	ItemID          int64     `json:"item_id,omitempty"`
	LibraryID       int64     `json:"library_id"`
	LibraryName     string    `json:"library_name"`
	Kind            string    `json:"kind,omitempty"`
	Title           string    `json:"title,omitempty"`
	ReleaseYear     int       `json:"release_year,omitempty"`
	AssetID         int64     `json:"asset_id,omitempty"`
	VersionID       int64     `json:"version_id,omitempty"`
	RelPath         string    `json:"rel_path,omitempty"`
	Status          string    `json:"status,omitempty"`
	ProbeSource     string    `json:"probe_source,omitempty"`
	DurationMS      int64     `json:"duration_ms,omitempty"`
	FileSize        int64     `json:"file_size,omitempty"`
	HasPoster       bool      `json:"has_poster"`
	HasOverview     bool      `json:"has_overview"`
	ExternalIDCount int       `json:"external_id_count"`
	Issues          []string  `json:"issues"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// MediaDuplicateItem describes one catalog item participating in a duplicate group.
type MediaDuplicateItem struct {
	ItemID       int64  `json:"item_id"`
	Title        string `json:"title"`
	ReleaseYear  int    `json:"release_year,omitempty"`
	VersionCount int    `json:"version_count"`
	AssetCount   int    `json:"asset_count"`
	RelPath      string `json:"rel_path,omitempty"`
	HasPoster    bool   `json:"has_poster"`
}

// MediaDuplicateGroup describes two or more active catalog items that appear to represent the same work.
type MediaDuplicateGroup struct {
	MatchType   string               `json:"match_type"` // "external_id" or "title_year"
	MatchKey    string               `json:"match_key"`
	LibraryID   int64                `json:"library_id"`
	LibraryName string               `json:"library_name"`
	Kind        string               `json:"kind"`
	Items       []MediaDuplicateItem `json:"items"`
}

// MediaDiagnosticsFilter parameterizes media health diagnostics queries.
type MediaDiagnosticsFilter struct {
	LibraryID int64
	Category  string
	Kind      string
	Query     string
	Limit     int
	Offset    int
	Refresh   bool // bypass short-TTL summary cache when true
}

// MediaDiagnosticsReport is returned by DiagnosticsStore.QueryMediaDiagnostics.
type MediaDiagnosticsReport struct {
	Summary    MediaDiagnosticsSummary `json:"summary"`
	Category   string                  `json:"category"`
	Total      int                     `json:"total"`
	Limit      int                     `json:"limit"`
	Offset     int                     `json:"offset"`
	Items      []MediaDiagnosticEntry  `json:"items"`
	Duplicates []MediaDuplicateGroup   `json:"duplicates"`
}

// AssetReprobeTarget identifies an active media asset queued for authoritative Rust re-probing.
type AssetReprobeTarget struct {
	AssetID       int64  `json:"asset_id"`
	LibraryID     int64  `json:"library_id"`
	RelPath       string `json:"rel_path"`
	MediaRevision int32  `json:"media_revision,omitempty"`
}

// ItemRescrapeTarget identifies an active catalog item and its representative asset path for re-scraping.
type ItemRescrapeTarget struct {
	ItemID       int64  `json:"item_id"`
	LibraryID    int64  `json:"library_id"`
	Kind         string `json:"kind"`
	CanonicalKey string `json:"canonical_key"`
	Title        string `json:"title"`
	ReleaseYear  int    `json:"release_year"`
	RelPath      string `json:"rel_path"`
}

type summaryCacheEntry struct {
	summary   MediaDiagnosticsSummary
	expiresAt time.Time
}

// DiagnosticsStore executes read-only media diagnostics queries and probe-reset updates against PostgreSQL.
type DiagnosticsStore struct {
	pool *pgxpool.Pool

	summaryMu      sync.RWMutex
	summaryCache   map[int64]summaryCacheEntry
	summaryFlight  *singleflight.Group[int64, MediaDiagnosticsSummary]
	summaryTTL     time.Duration
	now            func() time.Time
	querySummaryFn func(ctx context.Context, libraryID int64) (MediaDiagnosticsSummary, error)
}

// NewDiagnosticsStore creates a PostgreSQL-backed DiagnosticsStore.
func NewDiagnosticsStore(pool *pgxpool.Pool) *DiagnosticsStore {
	if pool == nil {
		return nil
	}
	return &DiagnosticsStore{
		pool:          pool,
		summaryCache:  make(map[int64]summaryCacheEntry),
		summaryFlight: singleflight.New[int64, MediaDiagnosticsSummary](defaultSummaryFlightTimeout),
		summaryTTL:    defaultSummaryCacheTTL,
		now:           time.Now,
	}
}

// InvalidateSummary evicts cached diagnostics summary counters for libraryID
// (and the server-wide libraryID=0 rollup). Passing libraryID <= 0 clears all
// cached summaries.
func (s *DiagnosticsStore) InvalidateSummary(libraryID int64) {
	if s == nil {
		return
	}
	s.summaryMu.Lock()
	defer s.summaryMu.Unlock()
	if s.summaryCache == nil {
		return
	}
	if libraryID <= 0 {
		clear(s.summaryCache)
		return
	}
	delete(s.summaryCache, libraryID)
	delete(s.summaryCache, 0)
}

// NormalizeDiagnosticsCategory validates and normalizes a media diagnostics category string.
func NormalizeDiagnosticsCategory(raw string) (string, bool) {
	cat := strings.ToLower(strings.TrimSpace(raw))
	if cat == "" {
		return DiagCategoryUnmatched, true
	}
	switch cat {
	case DiagCategoryUnmatched,
		DiagCategoryMissingArtwork,
		DiagCategoryProbeFailed,
		DiagCategoryProbePending,
		DiagCategoryMissingFiles,
		DiagCategoryDuplicates:
		return cat, true
	default:
		return "", false
	}
}

// NormalizeDiagnosticsKind validates an optional catalog item kind filter.
func NormalizeDiagnosticsKind(raw string) (string, bool) {
	k := strings.ToLower(strings.TrimSpace(raw))
	if k == "" {
		return "", true
	}
	switch catalog.ItemKind(k) {
	case catalog.KindMovie, catalog.KindSeries, catalog.KindSeason, catalog.KindEpisode, catalog.KindAlbum, catalog.KindTrack, catalog.KindOther:
		return k, true
	default:
		return "", false
	}
}

// NormalizeReprobeScope validates and normalizes a library reprobe scope string.
func NormalizeReprobeScope(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ReprobeScopeFailed, true
	}
	switch s {
	case ReprobeScopeFailed, ReprobeScopePending, ReprobeScopeAll:
		return s, true
	default:
		return "", false
	}
}

func escapeILIKEPattern(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var sb strings.Builder
	sb.Grow(len(trimmed) + 4)
	sb.WriteByte('%')
	for i := 0; i < len(trimmed); i++ {
		switch trimmed[i] {
		case '\\', '%', '_':
			sb.WriteByte('\\')
		}
		sb.WriteByte(trimmed[i])
	}
	sb.WriteByte('%')
	return sb.String()
}

func (s *DiagnosticsStore) ensurePool() error {
	if s == nil || s.pool == nil {
		return errors.New("catalog: diagnostics store pool is nil")
	}
	return nil
}

// QueryMediaDiagnostics computes summary counts and returns a paginated slice of
// diagnostic entries (or duplicate groups when category == "duplicates").
func (s *DiagnosticsStore) QueryMediaDiagnostics(
	ctx context.Context,
	filter MediaDiagnosticsFilter,
) (MediaDiagnosticsReport, error) {
	if err := s.ensurePool(); err != nil {
		return MediaDiagnosticsReport{}, err
	}

	category, ok := NormalizeDiagnosticsCategory(filter.Category)
	if !ok {
		return MediaDiagnosticsReport{}, fmt.Errorf("%w: unsupported category %q", ErrInvalidDiagnosticsFilter, filter.Category)
	}
	kind, ok := NormalizeDiagnosticsKind(filter.Kind)
	if !ok {
		return MediaDiagnosticsReport{}, fmt.Errorf("%w: unsupported kind %q", ErrInvalidDiagnosticsFilter, filter.Kind)
	}
	if filter.LibraryID < 0 {
		return MediaDiagnosticsReport{}, fmt.Errorf("%w: library_id must be non-negative", ErrInvalidDiagnosticsFilter)
	}
	if filter.Offset < 0 {
		return MediaDiagnosticsReport{}, fmt.Errorf("%w: offset must be non-negative", ErrInvalidDiagnosticsFilter)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultMediaDiagnosticsLimit
	}
	if limit > maxMediaDiagnosticsLimit {
		limit = maxMediaDiagnosticsLimit
	}
	pattern := escapeILIKEPattern(filter.Query)

	summary, err := s.getSummary(ctx, filter.LibraryID, filter.Refresh)
	if err != nil {
		return MediaDiagnosticsReport{}, err
	}

	report := MediaDiagnosticsReport{
		Summary:    summary,
		Category:   category,
		Limit:      limit,
		Offset:     filter.Offset,
		Items:      []MediaDiagnosticEntry{},
		Duplicates: []MediaDuplicateGroup{},
	}

	switch category {
	case DiagCategoryUnmatched, DiagCategoryMissingArtwork:
		items, total, err := s.queryItemDiagnostics(ctx, category, filter.LibraryID, kind, pattern, limit, filter.Offset)
		if err != nil {
			return MediaDiagnosticsReport{}, err
		}
		report.Total = total
		report.Items = items
	case DiagCategoryProbeFailed, DiagCategoryProbePending, DiagCategoryMissingFiles:
		items, total, err := s.queryAssetDiagnostics(ctx, category, filter.LibraryID, kind, pattern, limit, filter.Offset)
		if err != nil {
			return MediaDiagnosticsReport{}, err
		}
		report.Total = total
		report.Items = items
	case DiagCategoryDuplicates:
		dups, total, err := s.queryDuplicates(ctx, filter.LibraryID, kind, pattern, limit, filter.Offset)
		if err != nil {
			return MediaDiagnosticsReport{}, err
		}
		report.Total = total
		report.Duplicates = dups
	}

	return report, nil
}

func (s *DiagnosticsStore) summaryNow() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *DiagnosticsStore) summaryCacheTTL() time.Duration {
	if s != nil && s.summaryTTL > 0 {
		return s.summaryTTL
	}
	return defaultSummaryCacheTTL
}

func (s *DiagnosticsStore) readCachedSummary(libraryID int64, now time.Time) (MediaDiagnosticsSummary, bool) {
	s.summaryMu.RLock()
	ent, ok := s.summaryCache[libraryID]
	s.summaryMu.RUnlock()
	if !ok || !now.Before(ent.expiresAt) {
		return MediaDiagnosticsSummary{}, false
	}
	return ent.summary, true
}

func (s *DiagnosticsStore) storeCachedSummary(libraryID int64, summary MediaDiagnosticsSummary, now time.Time) {
	ttl := s.summaryCacheTTL()
	s.summaryMu.Lock()
	if s.summaryCache == nil {
		s.summaryCache = make(map[int64]summaryCacheEntry)
	}
	if len(s.summaryCache) >= maxSummaryCacheEntries {
		for k, v := range s.summaryCache {
			if !now.Before(v.expiresAt) {
				delete(s.summaryCache, k)
			}
		}
		if len(s.summaryCache) >= maxSummaryCacheEntries {
			clear(s.summaryCache)
		}
	}
	s.summaryCache[libraryID] = summaryCacheEntry{
		summary:   summary,
		expiresAt: now.Add(ttl),
	}
	s.summaryMu.Unlock()
}

func (s *DiagnosticsStore) fetchSummary(ctx context.Context, libraryID int64) (MediaDiagnosticsSummary, error) {
	if s.querySummaryFn != nil {
		return s.querySummaryFn(ctx, libraryID)
	}
	return s.querySummary(ctx, libraryID)
}

func (s *DiagnosticsStore) getSummary(ctx context.Context, libraryID int64, refresh bool) (MediaDiagnosticsSummary, error) {
	if !refresh {
		if cached, ok := s.readCachedSummary(libraryID, s.summaryNow()); ok {
			return cached, nil
		}
	}
	if refresh {
		summary, err := s.fetchSummary(ctx, libraryID)
		if err != nil {
			return MediaDiagnosticsSummary{}, err
		}
		s.storeCachedSummary(libraryID, summary, s.summaryNow())
		return summary, nil
	}

	fg := s.summaryFlight
	if fg == nil {
		summary, err := s.fetchSummary(ctx, libraryID)
		if err != nil {
			return MediaDiagnosticsSummary{}, err
		}
		s.storeCachedSummary(libraryID, summary, s.summaryNow())
		return summary, nil
	}

	return fg.Do(ctx, libraryID, func(flightCtx context.Context) (MediaDiagnosticsSummary, error) {
		if cached, ok := s.readCachedSummary(libraryID, s.summaryNow()); ok {
			return cached, nil
		}
		summary, err := s.fetchSummary(flightCtx, libraryID)
		if err != nil {
			return MediaDiagnosticsSummary{}, err
		}
		s.storeCachedSummary(libraryID, summary, s.summaryNow())
		return summary, nil
	})
}

func buildSummaryQuery(libraryID int64) (string, []any) {
	var (
		itemLibFilter  string
		assetLibFilter string
		args           []any
	)
	if libraryID > 0 {
		itemLibFilter = " AND ci.library_id = $1"
		assetLibFilter = " AND ma.library_id = $1"
		args = []any{libraryID}
	}

	query := `
		WITH active_items AS MATERIALIZED (
			SELECT
				ci.id,
				ci.library_id,
				ci.kind,
				lower(btrim(ci.title)) AS norm_title,
				ci.release_year,
				COALESCE(ci.artwork->>'poster', '') = '' AS missing_poster
			FROM catalog_items ci
			JOIN libraries l ON l.id = ci.library_id AND l.deleted_at IS NULL
			WHERE ci.deleted_at IS NULL` + itemLibFilter + `
		),
		active_ext AS MATERIALIZED (
			SELECT ai.id AS item_id, ai.library_id, ai.kind, e.provider, e.ext_id
			FROM active_items ai
			JOIN catalog_item_external_ids e ON e.item_id = ai.id
		),
		ext_dups AS (
			SELECT ae.library_id, ae.kind, array_agg(ae.item_id ORDER BY ae.item_id) AS item_ids
			FROM active_ext ae
			WHERE btrim(ae.ext_id) <> ''
			GROUP BY ae.library_id, ae.kind, ae.provider, ae.ext_id
			HAVING COUNT(*) >= 2
		),
		title_year_candidates AS (
			SELECT ai.library_id, ai.kind, array_agg(ai.id ORDER BY ai.id) AS item_ids
			FROM active_items ai
			WHERE ai.release_year IS NOT NULL
			  AND ai.release_year > 0
			  AND ai.norm_title <> ''
			GROUP BY ai.library_id, ai.kind, ai.norm_title, ai.release_year
			HAVING COUNT(*) >= 2
		),
		title_year_dups AS (
			SELECT ty.library_id, ty.kind, ty.item_ids
			FROM title_year_candidates ty
			WHERE NOT EXISTS (
				SELECT 1
				FROM ext_dups ed
				WHERE ed.library_id = ty.library_id
				  AND ed.kind = ty.kind
				  AND ed.item_ids @> ty.item_ids
			)
		),
		item_stats AS (
			SELECT
				COUNT(*) FILTER (WHERE ai.kind <> 'season' AND ext.item_id IS NULL)::int AS unmatched_items,
				COUNT(*) FILTER (WHERE ai.kind IN ('movie', 'series', 'album', 'other') AND ai.missing_poster)::int AS missing_artwork_items
			FROM active_items ai
			LEFT JOIN (SELECT DISTINCT item_id FROM active_ext) ext ON ext.item_id = ai.id
		),
		probe_stats AS (
			SELECT
				COUNT(*) FILTER (WHERE ma.probe_source = 'failed')::int AS probe_failed_assets,
				COUNT(*) FILTER (WHERE ma.probe_source = 'pending')::int AS probe_pending_assets
			FROM media_assets ma
			JOIN libraries l ON l.id = ma.library_id AND l.deleted_at IS NULL
			WHERE ma.status = 'active'
			  AND ma.probe_source IN ('failed', 'pending')` + assetLibFilter + `
		)
		SELECT
			item_stats.unmatched_items,
			item_stats.missing_artwork_items,
			probe_stats.probe_failed_assets,
			probe_stats.probe_pending_assets,
			(
				SELECT COUNT(*)::int
				FROM media_assets ma
				JOIN libraries l ON l.id = ma.library_id AND l.deleted_at IS NULL
				WHERE ma.status = 'missing'` + assetLibFilter + `
			) AS missing_assets,
			(
				SELECT COUNT(*)::int
				FROM media_assets ma
				JOIN libraries l ON l.id = ma.library_id AND l.deleted_at IS NULL
				LEFT JOIN playable_segments ps ON ps.asset_id = ma.id
				WHERE ps.asset_id IS NULL` + assetLibFilter + `
			) AS orphan_assets,
			(
				(SELECT COUNT(*)::int FROM ext_dups) +
				(SELECT COUNT(*)::int FROM title_year_dups)
			) AS duplicate_groups
		FROM item_stats, probe_stats
	`
	return query, args
}

func (s *DiagnosticsStore) querySummary(ctx context.Context, libraryID int64) (MediaDiagnosticsSummary, error) {
	query, args := buildSummaryQuery(libraryID)
	var summary MediaDiagnosticsSummary
	err := s.pool.QueryRow(ctx, query, args...).Scan(
		&summary.UnmatchedItems,
		&summary.MissingArtworkItems,
		&summary.ProbeFailedAssets,
		&summary.ProbePendingAssets,
		&summary.MissingAssets,
		&summary.OrphanAssets,
		&summary.DuplicateGroups,
	)
	if err != nil {
		return MediaDiagnosticsSummary{}, fmt.Errorf("catalog: query media diagnostics summary: %w", err)
	}
	return summary, nil
}

func (s *DiagnosticsStore) queryItemDiagnostics(
	ctx context.Context,
	category string,
	libraryID int64,
	kind string,
	pattern string,
	limit int,
	offset int,
) ([]MediaDiagnosticEntry, int, error) {
	var catPredicate string
	switch category {
	case DiagCategoryUnmatched:
		catPredicate = `ci.kind <> 'season' AND NOT EXISTS (SELECT 1 FROM catalog_item_external_ids e WHERE e.item_id = ci.id)`
	case DiagCategoryMissingArtwork:
		catPredicate = `ci.kind IN ('movie', 'series', 'album', 'other') AND COALESCE(ci.artwork->>'poster', '') = ''`
	default:
		return nil, 0, fmt.Errorf("%w: invalid item category %q", ErrInvalidDiagnosticsFilter, category)
	}

	whereClause := `
		WHERE ci.deleted_at IS NULL
		  AND ` + catPredicate + `
		  AND ($1::bigint = 0 OR ci.library_id = $1)
		  AND ($2::text = '' OR ci.kind = $2)
		  AND (
			  $3::text = ''
			  OR ci.title ILIKE $3 ESCAPE '\'
			  OR EXISTS (
				  SELECT 1
				  FROM media_versions mv2
				  JOIN playable_segments ps2 ON ps2.version_id = mv2.id
				  JOIN media_assets ma2 ON ma2.id = ps2.asset_id
				  WHERE mv2.item_id = ci.id
				    AND ma2.rel_path ILIKE $3 ESCAPE '\'
			  )
		  )
	`

	var total int
	countSQL := `
		SELECT COUNT(*)::int
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id AND l.deleted_at IS NULL
	` + whereClause
	if err := s.pool.QueryRow(ctx, countSQL, libraryID, kind, pattern).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("catalog: count %s diagnostics: %w", category, err)
	}
	if total == 0 || offset >= total {
		return []MediaDiagnosticEntry{}, total, nil
	}

	listSQL := `
		SELECT
			ci.id,
			ci.library_id,
			l.name,
			ci.kind,
			ci.title,
			COALESCE(ci.release_year, 0)::int,
			COALESCE(pa.asset_id, 0),
			COALESCE(pa.version_id, 0),
			COALESCE(pa.rel_path, ''),
			COALESCE(pa.status, ''),
			COALESCE(pa.probe_source, ''),
			COALESCE(pa.duration_ms, 0),
			COALESCE(pa.file_size, 0),
			COALESCE(ci.artwork->>'poster', '') <> '' AS has_poster,
			COALESCE(ci.overview, '') <> '' AS has_overview,
			(SELECT COUNT(*)::int FROM catalog_item_external_ids e WHERE e.item_id = ci.id) AS external_id_count,
			ci.updated_at
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id AND l.deleted_at IS NULL
		LEFT JOIN LATERAL (
			SELECT
				ma.id AS asset_id,
				mv.id AS version_id,
				ma.rel_path,
				ma.status,
				ma.probe_source,
				ma.duration_ms,
				ma.file_size
			FROM media_versions mv
			JOIN playable_segments ps ON ps.version_id = mv.id
			JOIN media_assets ma ON ma.id = ps.asset_id
			WHERE mv.item_id = ci.id
			ORDER BY (ma.status = 'active') DESC, mv.is_default DESC, ps.part_index ASC, ma.id ASC
			LIMIT 1
		) pa ON TRUE
	` + whereClause + `
		ORDER BY ci.updated_at DESC, ci.id DESC
		LIMIT $4 OFFSET $5
	`

	rows, err := s.pool.Query(ctx, listSQL, libraryID, kind, pattern, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("catalog: list %s diagnostics: %w", category, err)
	}
	defer rows.Close()

	entries := make([]MediaDiagnosticEntry, 0, min(limit, total))
	for rows.Next() {
		var e MediaDiagnosticEntry
		if err := rows.Scan(
			&e.ItemID,
			&e.LibraryID,
			&e.LibraryName,
			&e.Kind,
			&e.Title,
			&e.ReleaseYear,
			&e.AssetID,
			&e.VersionID,
			&e.RelPath,
			&e.Status,
			&e.ProbeSource,
			&e.DurationMS,
			&e.FileSize,
			&e.HasPoster,
			&e.HasOverview,
			&e.ExternalIDCount,
			&e.UpdatedAt,
		); err != nil {
			return nil, 0, fmt.Errorf("catalog: scan %s diagnostic row: %w", category, err)
		}
		e.Issues = computeDiagnosticIssues(e)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return entries, total, nil
}

func (s *DiagnosticsStore) queryAssetDiagnostics(
	ctx context.Context,
	category string,
	libraryID int64,
	kind string,
	pattern string,
	limit int,
	offset int,
) ([]MediaDiagnosticEntry, int, error) {
	var catPredicate string
	switch category {
	case DiagCategoryProbeFailed:
		catPredicate = `ma.status = 'active' AND ma.probe_source = 'failed'`
	case DiagCategoryProbePending:
		catPredicate = `ma.status = 'active' AND ma.probe_source = 'pending'`
	case DiagCategoryMissingFiles:
		catPredicate = `(ma.status = 'missing' OR ps0.version_id IS NULL)`
	default:
		return nil, 0, fmt.Errorf("%w: invalid asset category %q", ErrInvalidDiagnosticsFilter, category)
	}

	whereClause := `
		WHERE ` + catPredicate + `
		  AND ($1::bigint = 0 OR ma.library_id = $1)
		  AND ($2::text = '' OR COALESCE(ci.kind, '') = $2)
		  AND (
			  $3::text = ''
			  OR ma.rel_path ILIKE $3 ESCAPE '\'
			  OR COALESCE(ci.title, '') ILIKE $3 ESCAPE '\'
		  )
	`

	const primarySegJoin = `
		LEFT JOIN LATERAL (
			SELECT ps.version_id
			FROM playable_segments ps
			WHERE ps.asset_id = ma.id
			ORDER BY ps.version_id ASC, ps.part_index ASC
			LIMIT 1
		) ps0 ON TRUE
		LEFT JOIN media_versions mv ON mv.id = ps0.version_id`

	var total int
	countSQL := `
		SELECT COUNT(*)::int
		FROM media_assets ma
		JOIN libraries l ON l.id = ma.library_id AND l.deleted_at IS NULL` + primarySegJoin + `
		LEFT JOIN catalog_items ci ON ci.id = mv.item_id AND ci.deleted_at IS NULL
	` + whereClause
	if err := s.pool.QueryRow(ctx, countSQL, libraryID, kind, pattern).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("catalog: count %s diagnostics: %w", category, err)
	}
	if total == 0 || offset >= total {
		return []MediaDiagnosticEntry{}, total, nil
	}

	listSQL := `
		SELECT
			COALESCE(ci.id, 0),
			ma.library_id,
			l.name,
			COALESCE(ci.kind, ''),
			COALESCE(ci.title, ''),
			COALESCE(ci.release_year, 0)::int,
			ma.id,
			COALESCE(ps0.version_id, 0),
			ma.rel_path,
			ma.status,
			ma.probe_source,
			ma.duration_ms,
			ma.file_size,
			COALESCE(ci.artwork->>'poster', '') <> '' AS has_poster,
			COALESCE(ci.overview, '') <> '' AS has_overview,
			CASE WHEN ci.id IS NULL THEN 0
			     ELSE (SELECT COUNT(*)::int FROM catalog_item_external_ids e WHERE e.item_id = ci.id)
			END AS external_id_count,
			ma.updated_at
		FROM media_assets ma
		JOIN libraries l ON l.id = ma.library_id AND l.deleted_at IS NULL` + primarySegJoin + `
		LEFT JOIN catalog_items ci ON ci.id = mv.item_id AND ci.deleted_at IS NULL
	` + whereClause + `
		ORDER BY ma.updated_at DESC, ma.id DESC
		LIMIT $4 OFFSET $5
	`

	rows, err := s.pool.Query(ctx, listSQL, libraryID, kind, pattern, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("catalog: list %s diagnostics: %w", category, err)
	}
	defer rows.Close()

	entries := make([]MediaDiagnosticEntry, 0, min(limit, total))
	for rows.Next() {
		var e MediaDiagnosticEntry
		if err := rows.Scan(
			&e.ItemID,
			&e.LibraryID,
			&e.LibraryName,
			&e.Kind,
			&e.Title,
			&e.ReleaseYear,
			&e.AssetID,
			&e.VersionID,
			&e.RelPath,
			&e.Status,
			&e.ProbeSource,
			&e.DurationMS,
			&e.FileSize,
			&e.HasPoster,
			&e.HasOverview,
			&e.ExternalIDCount,
			&e.UpdatedAt,
		); err != nil {
			return nil, 0, fmt.Errorf("catalog: scan %s diagnostic row: %w", category, err)
		}
		e.Issues = computeDiagnosticIssues(e)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return entries, total, nil
}

func (s *DiagnosticsStore) queryDuplicates(
	ctx context.Context,
	libraryID int64,
	kind string,
	pattern string,
	limit int,
	offset int,
) ([]MediaDuplicateGroup, int, error) {
	baseCTE := `
		WITH active_items AS MATERIALIZED (
			SELECT
				ci.id,
				ci.library_id,
				ci.kind,
				ci.title,
				lower(btrim(ci.title)) AS norm_title,
				ci.release_year
			FROM catalog_items ci
			JOIN libraries l ON l.id = ci.library_id AND l.deleted_at IS NULL
			WHERE ci.deleted_at IS NULL
			  AND ($1::bigint = 0 OR ci.library_id = $1)
			  AND ($2::text = '' OR ci.kind = $2)
		),
		ext_dups AS (
			SELECT
				ai.library_id,
				ai.kind,
				e.provider || ':' || e.ext_id AS match_key,
				array_agg(ai.id ORDER BY ai.id) AS item_ids
			FROM active_items ai
			JOIN catalog_item_external_ids e ON e.item_id = ai.id
			WHERE btrim(e.ext_id) <> ''
			GROUP BY ai.library_id, ai.kind, e.provider, e.ext_id
			HAVING COUNT(*) >= 2
		),
		title_year_candidates AS (
			SELECT
				ai.library_id,
				ai.kind,
				ai.norm_title || ' (' || ai.release_year::text || ')' AS match_key,
				array_agg(ai.id ORDER BY ai.id) AS item_ids
			FROM active_items ai
			WHERE ai.release_year IS NOT NULL
			  AND ai.release_year > 0
			  AND ai.norm_title <> ''
			GROUP BY ai.library_id, ai.kind, ai.norm_title, ai.release_year
			HAVING COUNT(*) >= 2
		),
		title_year_dups AS (
			SELECT ty.library_id, ty.kind, ty.match_key, ty.item_ids
			FROM title_year_candidates ty
			WHERE NOT EXISTS (
				SELECT 1
				FROM ext_dups ed
				WHERE ed.library_id = ty.library_id
				  AND ed.kind = ty.kind
				  AND ed.item_ids @> ty.item_ids
			)
		),
		all_dups AS (
			SELECT 'external_id'::text AS match_type, match_key, library_id, kind, item_ids FROM ext_dups
			UNION ALL
			SELECT 'title_year'::text AS match_type, match_key, library_id, kind, item_ids FROM title_year_dups
		),
		filtered_dups AS (
			SELECT ad.match_type, ad.match_key, ad.library_id, l.name AS library_name, ad.kind, ad.item_ids
			FROM all_dups ad
			JOIN libraries l ON l.id = ad.library_id
			WHERE $3::text = ''
			   OR ad.match_key ILIKE $3 ESCAPE '\'
			   OR EXISTS (
				   SELECT 1
				   FROM active_items ai
				   WHERE ai.id = ANY(ad.item_ids)
				     AND (
					     ai.title ILIKE $3 ESCAPE '\'
					     OR EXISTS (
						     SELECT 1
						     FROM media_versions mv
						     JOIN playable_segments ps ON ps.version_id = mv.id
						     JOIN media_assets ma ON ma.id = ps.asset_id
						     WHERE mv.item_id = ai.id
						       AND ma.rel_path ILIKE $3 ESCAPE '\'
					     )
				     )
			   )
		)
	`

	rows, err := s.pool.Query(ctx, baseCTE+`
		SELECT match_type, match_key, library_id, library_name, kind, item_ids, (COUNT(*) OVER())::int AS total_count
		FROM filtered_dups
		ORDER BY library_id ASC, kind ASC, match_type ASC, match_key ASC
		LIMIT $4 OFFSET $5
	`, libraryID, kind, pattern, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("catalog: list duplicate groups: %w", err)
	}

	type rawGroup struct {
		group   MediaDuplicateGroup
		itemIDs []int64
	}
	rawGroups := make([]rawGroup, 0, min(limit, 32))
	seenItemIDs := make(map[int64]struct{})
	allItemIDs := make([]int64, 0, min(limit, 32)*2)
	var total int

	for rows.Next() {
		var (
			rg      rawGroup
			itemIDs []int64
		)
		if err := rows.Scan(
			&rg.group.MatchType,
			&rg.group.MatchKey,
			&rg.group.LibraryID,
			&rg.group.LibraryName,
			&rg.group.Kind,
			&itemIDs,
			&total,
		); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("catalog: scan duplicate group: %w", err)
		}
		rg.group.Items = []MediaDuplicateItem{}
		rg.itemIDs = itemIDs
		for _, id := range itemIDs {
			if _, ok := seenItemIDs[id]; !ok {
				seenItemIDs[id] = struct{}{}
				allItemIDs = append(allItemIDs, id)
			}
		}
		rawGroups = append(rawGroups, rg)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if len(rawGroups) == 0 {
		if offset > 0 {
			if err := s.pool.QueryRow(ctx, baseCTE+`SELECT COUNT(*)::int FROM filtered_dups`, libraryID, kind, pattern).Scan(&total); err != nil {
				return nil, 0, fmt.Errorf("catalog: count duplicate groups: %w", err)
			}
		}
		return []MediaDuplicateGroup{}, total, nil
	}

	itemsByID, err := s.loadDuplicateItems(ctx, allItemIDs)
	if err != nil {
		return nil, 0, err
	}

	groups := make([]MediaDuplicateGroup, 0, len(rawGroups))
	for _, rg := range rawGroups {
		g := rg.group
		g.Items = make([]MediaDuplicateItem, 0, len(rg.itemIDs))
		for _, id := range rg.itemIDs {
			if it, ok := itemsByID[id]; ok {
				g.Items = append(g.Items, it)
			}
		}
		groups = append(groups, g)
	}
	return groups, total, nil
}

func (s *DiagnosticsStore) loadDuplicateItems(ctx context.Context, itemIDs []int64) (map[int64]MediaDuplicateItem, error) {
	out := make(map[int64]MediaDuplicateItem, len(itemIDs))
	if len(itemIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT
			ci.id,
			ci.title,
			COALESCE(ci.release_year, 0)::int,
			(SELECT COUNT(*)::int FROM media_versions mv WHERE mv.item_id = ci.id) AS version_count,
			(
				SELECT COUNT(DISTINCT ps.asset_id)::int
				FROM media_versions mv
				JOIN playable_segments ps ON ps.version_id = mv.id
				WHERE mv.item_id = ci.id
			) AS asset_count,
			COALESCE(
				(
					SELECT ma.rel_path
					FROM media_versions mv
					JOIN playable_segments ps ON ps.version_id = mv.id
					JOIN media_assets ma ON ma.id = ps.asset_id
					WHERE mv.item_id = ci.id
					ORDER BY (ma.status = 'active') DESC, mv.is_default DESC, ps.part_index ASC, ma.id ASC
					LIMIT 1
				),
				''
			) AS rel_path,
			COALESCE(ci.artwork->>'poster', '') <> '' AS has_poster
		FROM catalog_items ci
		WHERE ci.id = ANY($1::bigint[])
		  AND ci.deleted_at IS NULL
	`, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("catalog: load duplicate group items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var it MediaDuplicateItem
		if err := rows.Scan(
			&it.ItemID,
			&it.Title,
			&it.ReleaseYear,
			&it.VersionCount,
			&it.AssetCount,
			&it.RelPath,
			&it.HasPoster,
		); err != nil {
			return nil, fmt.Errorf("catalog: scan duplicate item: %w", err)
		}
		out[it.ItemID] = it
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func computeDiagnosticIssues(e MediaDiagnosticEntry) []string {
	issues := make([]string, 0, 4)
	if e.AssetID > 0 {
		if e.Status == "missing" {
			issues = append(issues, "missing_file")
		}
		if e.VersionID == 0 {
			issues = append(issues, "orphan_asset")
		}
		if e.ProbeSource == "failed" {
			issues = append(issues, "probe_failed")
		} else if e.ProbeSource == "pending" {
			issues = append(issues, "probe_pending")
		}
	}
	if e.ItemID > 0 {
		if e.ExternalIDCount == 0 && e.Kind != string(catalog.KindSeason) {
			issues = append(issues, "unmatched")
		}
		if !e.HasPoster {
			issues = append(issues, "missing_poster")
		}
		if !e.HasOverview {
			issues = append(issues, "missing_overview")
		}
	}
	return issues
}

// GetAssetAnalysisTarget selects an active asset without modifying its probe state.
func (s *DiagnosticsStore) GetAssetAnalysisTarget(ctx context.Context, assetID int64) (AssetReprobeTarget, error) {
	if err := s.ensurePool(); err != nil {
		return AssetReprobeTarget{}, err
	}
	var target AssetReprobeTarget
	err := s.pool.QueryRow(ctx, `
		SELECT ma.id, ma.library_id, ma.rel_path, ma.media_revision
		FROM media_assets ma
		JOIN libraries l ON l.id = ma.library_id AND l.deleted_at IS NULL
		WHERE ma.id = $1 AND ma.status = 'active'
	`, assetID).Scan(&target.AssetID, &target.LibraryID, &target.RelPath, &target.MediaRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return AssetReprobeTarget{}, catalog.ErrNotFound
	}
	if err != nil {
		return AssetReprobeTarget{}, fmt.Errorf("catalog: find asset %d for analysis: %w", assetID, err)
	}
	return target, nil
}

// ResetAssetProbePending resets an active media_assets row to probe_source = 'pending'
// and returns its target coordinates, or ErrNotFound if the asset does not exist or is inactive.
func (s *DiagnosticsStore) ResetAssetProbePending(ctx context.Context, assetID int64) (AssetReprobeTarget, error) {
	if err := s.ensurePool(); err != nil {
		return AssetReprobeTarget{}, err
	}
	if assetID <= 0 {
		return AssetReprobeTarget{}, catalog.ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return AssetReprobeTarget{}, fmt.Errorf("catalog: begin reset asset %d probe_source tx: %w", assetID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var target AssetReprobeTarget
	err = tx.QueryRow(ctx, `
		UPDATE media_assets ma
		SET probe_source = 'pending',
		    updated_at   = NOW()
		FROM libraries l
		WHERE ma.id = $1
		  AND ma.status = 'active'
		  AND l.id = ma.library_id
		  AND l.deleted_at IS NULL
		RETURNING ma.id, ma.library_id, ma.rel_path, ma.media_revision
	`, assetID).Scan(&target.AssetID, &target.LibraryID, &target.RelPath, &target.MediaRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return AssetReprobeTarget{}, catalog.ErrNotFound
	}
	if err != nil {
		return AssetReprobeTarget{}, fmt.Errorf("catalog: reset asset %d probe_source: %w", assetID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return AssetReprobeTarget{}, fmt.Errorf("catalog: commit reset asset %d probe_source: %w", assetID, err)
	}
	s.InvalidateSummary(target.LibraryID)
	return target, nil
}

func buildResetLibraryProbesQuery(normScope string, libraryID, afterAssetID int64, limit int) (string, []any) {
	afterClause := ""
	limitParam := "$2"
	args := []any{libraryID, limit}
	if afterAssetID > 0 {
		afterClause = "\n\t\t\t\t  AND id > $2"
		limitParam = "$3"
		args = []any{libraryID, afterAssetID, limit}
	}

	switch normScope {
	case ReprobeScopePending:
		return `
			SELECT id, library_id, rel_path, media_revision
			FROM media_assets
			WHERE library_id = $1
			  AND status = 'active'
			  AND probe_source = 'pending'` + afterClause + `
			ORDER BY id ASC
			LIMIT ` + limitParam, args
	case ReprobeScopeFailed:
		return `
			WITH targets AS (
				SELECT id
				FROM media_assets
				WHERE library_id = $1
				  AND status = 'active'
				  AND probe_source = 'failed'` + afterClause + `
				ORDER BY id ASC
				LIMIT ` + limitParam + `
			)
			UPDATE media_assets ma
			SET probe_source = 'pending',
			    updated_at   = NOW()
			FROM targets t
			WHERE ma.id = t.id
			RETURNING ma.id, ma.library_id, ma.rel_path, ma.media_revision`, args
	case ReprobeScopeAll:
		return `
			WITH targets AS (
				SELECT id
				FROM media_assets
				WHERE library_id = $1
				  AND status = 'active'` + afterClause + `
				ORDER BY id ASC
				LIMIT ` + limitParam + `
			)
			UPDATE media_assets ma
			SET probe_source = 'pending',
			    updated_at   = NOW()
			FROM targets t
			WHERE ma.id = t.id
			RETURNING ma.id, ma.library_id, ma.rel_path, ma.media_revision`, args
	default:
		return "", nil
	}
}

// ResetLibraryProbesPending resets matching active assets in libraryID to probe_source = 'pending'
// according to scope ("failed", "pending", or "all"), bounded by limit, and returns the selected targets.
// For scope == "pending", matching assets are selected without failing or rewriting unchanged rows.
// Returns ErrNotFound if the library does not exist.
func (s *DiagnosticsStore) ResetLibraryProbesPending(
	ctx context.Context,
	libraryID int64,
	scope string,
	limit int,
) ([]AssetReprobeTarget, error) {
	return s.ResetLibraryProbesPendingAfter(ctx, libraryID, scope, 0, limit)
}

// ResetLibraryProbesPendingAfter behaves like ResetLibraryProbesPending while
// restricting selection to active assets with id > afterAssetID when afterAssetID > 0,
// enabling keyset cursor pagination across large libraries (especially scope == "all").
func (s *DiagnosticsStore) ResetLibraryProbesPendingAfter(
	ctx context.Context,
	libraryID int64,
	scope string,
	afterAssetID int64,
	limit int,
) ([]AssetReprobeTarget, error) {
	if err := s.ensurePool(); err != nil {
		return nil, err
	}
	if libraryID <= 0 {
		return nil, catalog.ErrNotFound
	}
	if afterAssetID < 0 {
		return nil, fmt.Errorf("%w: after_asset_id must be non-negative", ErrInvalidDiagnosticsFilter)
	}
	normScope, ok := NormalizeReprobeScope(scope)
	if !ok {
		return nil, fmt.Errorf("%w: unsupported reprobe scope %q", ErrInvalidDiagnosticsFilter, scope)
	}
	if limit <= 0 {
		limit = defaultReprobeLibraryLimit
	}
	if limit > maxReprobeLibraryLimit {
		limit = maxReprobeLibraryLimit
	}

	var exists int
	if err := s.pool.QueryRow(ctx, `
		SELECT 1
		FROM libraries
		WHERE id = $1 AND deleted_at IS NULL
	`, libraryID).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, catalog.ErrNotFound
		}
		return nil, fmt.Errorf("catalog: verify library %d: %w", libraryID, err)
	}

	query, args := buildResetLibraryProbesQuery(normScope, libraryID, afterAssetID, limit)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("catalog: begin reset library %d probes tx: %w", libraryID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: reset library %d probes (%s): %w", libraryID, normScope, err)
	}

	targets := make([]AssetReprobeTarget, 0)
	for rows.Next() {
		var t AssetReprobeTarget
		if err := rows.Scan(&t.AssetID, &t.LibraryID, &t.RelPath, &t.MediaRevision); err != nil {
			rows.Close()
			return nil, fmt.Errorf("catalog: scan reprobe target: %w", err)
		}
		targets = append(targets, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("catalog: commit reset library %d probes: %w", libraryID, err)
	}
	if normScope != ReprobeScopePending && len(targets) > 0 {
		s.InvalidateSummary(libraryID)
	}
	return targets, nil
}

// GetItemRescrapeTarget loads an active catalog item and its primary active asset rel_path
// (falling back to a child item's active asset path for series/season/album containers).
func (s *DiagnosticsStore) GetItemRescrapeTarget(ctx context.Context, itemID int64) (ItemRescrapeTarget, error) {
	if err := s.ensurePool(); err != nil {
		return ItemRescrapeTarget{}, err
	}
	if itemID <= 0 {
		return ItemRescrapeTarget{}, catalog.ErrNotFound
	}

	var target ItemRescrapeTarget
	err := s.pool.QueryRow(ctx, `
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			COALESCE(ci.canonical_key, ''),
			ci.title,
			COALESCE(ci.release_year, 0)::int,
			COALESCE(
				(
					SELECT ma.rel_path
					FROM media_versions mv
					JOIN playable_segments ps ON ps.version_id = mv.id
					JOIN media_assets ma ON ma.id = ps.asset_id
					WHERE mv.item_id = ci.id
					  AND ma.status = 'active'
					ORDER BY mv.is_default DESC, ps.part_index ASC, ma.id ASC
					LIMIT 1
				),
				(
					SELECT ma.rel_path
					FROM catalog_orderings co
					JOIN catalog_items child ON child.id = co.item_id AND child.deleted_at IS NULL
					JOIN media_versions mv ON mv.item_id = child.id
					JOIN playable_segments ps ON ps.version_id = mv.id
					JOIN media_assets ma ON ma.id = ps.asset_id
					WHERE (co.series_id = ci.id OR co.parent_id = ci.id)
					  AND ma.status = 'active'
					ORDER BY co.group_num ASC, co.item_num ASC, mv.is_default DESC, ps.part_index ASC, ma.id ASC
					LIMIT 1
				),
				''
			) AS rel_path
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id AND l.deleted_at IS NULL
		WHERE ci.id = $1
		  AND ci.deleted_at IS NULL
	`, itemID).Scan(
		&target.ItemID,
		&target.LibraryID,
		&target.Kind,
		&target.CanonicalKey,
		&target.Title,
		&target.ReleaseYear,
		&target.RelPath,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ItemRescrapeTarget{}, catalog.ErrNotFound
	}
	if err != nil {
		return ItemRescrapeTarget{}, fmt.Errorf("catalog: get item %d rescrape target: %w", itemID, err)
	}
	return target, nil
}
