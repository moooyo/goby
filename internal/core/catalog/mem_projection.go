package catalog

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"
)

const defaultProjectionLatestCap = 128

// ProjectionItem extends ItemSummary with static facet metadata materialized
// into the lock-free in-memory catalog projection.
type ProjectionItem struct {
	Summary           ItemSummary
	Genres            []string // direct item genres (catalog_items.genres)
	EntityGenres      []string // optional entity-linked genres (item_entities where kind='genre')
	PrimaryVideoCodec string
	MaxVideoHeight    int32
	HasHDR            bool
}

// ProjectionSource is an optional Repository capability for bulk-loading static
// projection items for a library or a specific item batch in one query.
type ProjectionSource interface {
	LoadLibraryProjectionItems(ctx context.Context, libraryID int64) ([]ProjectionItem, error)
}

// ProjectionBatchSource is an optional Repository capability for point-loading
// projection items by ID during synchronous RefreshItems updates.
type ProjectionBatchSource interface {
	LoadProjectionItemsByIDs(ctx context.Context, itemIDs []int64) ([]ProjectionItem, error)
}

// ProjectionStats reports live operational metrics for the lock-free in-memory
// catalog projection.
type ProjectionStats struct {
	Enabled        bool
	Warmed         bool
	Complete       bool
	Libraries      int
	TotalItems     int
	Generation     uint64
	EstimatedBytes int64
}

type projectedRecord struct {
	summary           ItemSummary
	sortTitleLower    string
	genresLower       []string // lowercased catalog_items.genres for LongTailFilter.Genres
	facetGenres       []string // trimmed union of Genres + EntityGenres for ListFacets
	tagsLower         []string // lowercased trimmed tags for RBAC & LongTailFilter.Tags
	primaryVideoCodec string   // lowercased primary_video_codec
	maxVideoHeight    int32
	hasHDR            bool
}

type librarySnap struct {
	libraryID      int64
	byID           map[int64]*projectedRecord
	bySortTitle    []*projectedRecord // ASC: lower(sort_title) COLLATE "C" ASC, id ASC
	byAddedDesc    []*projectedRecord // DESC: added_at DESC, id DESC
	byPremiereDesc []*projectedRecord // DESC: premiere_date DESC NULLS LAST, release_year DESC NULLS LAST, id DESC
	byPremiereAsc  []*projectedRecord // ASC:  premiere_date ASC NULLS LAST,  release_year ASC NULLS LAST,  id ASC
	byRatingDesc   []*projectedRecord // DESC: community_rating DESC NULLS LAST, id DESC
	byRatingAsc    []*projectedRecord // ASC:  community_rating ASC NULLS LAST,  id ASC

	countsByKind map[ItemKind]int64

	// Compact inverted facet indexes for O(1) facet inspection and lookup.
	genres      map[string][]*projectedRecord
	tags        map[string][]*projectedRecord
	years       map[int16][]*projectedRecord
	videoCodecs map[string][]*projectedRecord
	minHeights  map[int32][]*projectedRecord
	hasHDR      []*projectedRecord

	// Pre-computed Home Latest top-N summaries (kind != KindSeason, added_at DESC, id DESC).
	latestTop []*projectedRecord

	// Pre-computed unfiltered CatalogFacets for O(1) single-library ListFacets.
	allFacets CatalogFacets
	estBytes  int64
}

type catalogSnapshot struct {
	gen        uint64
	complete   bool
	libs       map[int64]*librarySnap
	allByID    map[int64]*projectedRecord
	totalItems int
	estBytes   int64
}

// catalogProjection maintains an immutable copy-on-write snapshot of static
// catalog summaries, pre-sorted library slices, kind counts, and inverted facet
// maps. Readers load a single atomic.Pointer with zero locks and zero writes.
type catalogProjection struct {
	snap    atomic.Pointer[catalogSnapshot]
	enabled atomic.Bool
	warmed  atomic.Bool

	writeMu sync.Mutex
	gen     uint64
}

func newCatalogProjection() *catalogProjection {
	return &catalogProjection{}
}

func (p *catalogProjection) load() *catalogSnapshot {
	if p == nil || !p.enabled.Load() {
		return nil
	}
	return p.snap.Load()
}

func (p *catalogProjection) stats() ProjectionStats {
	if p == nil {
		return ProjectionStats{}
	}
	st := ProjectionStats{
		Enabled: p.enabled.Load(),
		Warmed:  p.warmed.Load(),
	}
	if snap := p.snap.Load(); snap != nil {
		st.Complete = snap.complete
		st.Libraries = len(snap.libs)
		st.TotalItems = snap.totalItems
		st.Generation = snap.gen
		st.EstimatedBytes = snap.estBytes
	}
	return st
}

func (p *catalogProjection) clearSnapshot() {
	if p == nil {
		return
	}
	p.writeMu.Lock()
	p.gen++
	p.snap.Store(nil)
	p.warmed.Store(false)
	p.writeMu.Unlock()
}

func (p *catalogProjection) disable() {
	if p == nil {
		return
	}
	p.writeMu.Lock()
	p.enabled.Store(false)
	p.warmed.Store(false)
	p.gen++
	p.snap.Store(nil)
	p.writeMu.Unlock()
}

func (p *catalogProjection) evictLibrary(libraryID int64, markIncomplete bool) {
	if p == nil || libraryID <= 0 {
		return
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	old := p.snap.Load()
	if old == nil {
		return
	}
	if _, ok := old.libs[libraryID]; !ok {
		if markIncomplete && old.complete {
			p.gen++
			next := &catalogSnapshot{
				gen:        p.gen,
				complete:   false,
				libs:       old.libs,
				allByID:    old.allByID,
				totalItems: old.totalItems,
				estBytes:   old.estBytes,
			}
			p.snap.Store(next)
		}
		return
	}
	nextLibs := make(map[int64]*librarySnap, len(old.libs)-1)
	for id, ls := range old.libs {
		if id != libraryID {
			nextLibs[id] = ls
		}
	}
	p.gen++
	complete := old.complete && !markIncomplete
	next := assembleCatalogSnapshot(p.gen, complete, nextLibs)
	p.snap.Store(next)
	p.warmed.Store(len(next.libs) > 0)
}

func (p *catalogProjection) evictItemLibrary(itemID int64) int64 {
	if p == nil || itemID <= 0 {
		return 0
	}
	old := p.snap.Load()
	if old == nil {
		return 0
	}
	rec, ok := old.allByID[itemID]
	if !ok || rec == nil {
		return 0
	}
	libID := rec.summary.LibraryID
	p.evictLibrary(libID, true)
	return libID
}

func (p *catalogProjection) replaceAll(libs map[int64]*librarySnap, complete bool) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	p.gen++
	next := assembleCatalogSnapshot(p.gen, complete, libs)
	p.snap.Store(next)
	p.enabled.Store(true)
	p.warmed.Store(true)
}

func (p *catalogProjection) putLibrary(libraryID int64, ls *librarySnap, completeIfAll bool, expectedLibCount int) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	old := p.snap.Load()
	var nextLibs map[int64]*librarySnap
	if old != nil {
		nextLibs = make(map[int64]*librarySnap, len(old.libs)+1)
		maps.Copy(nextLibs, old.libs)
	} else {
		nextLibs = make(map[int64]*librarySnap, 1)
	}
	nextLibs[libraryID] = ls
	complete := completeIfAll && expectedLibCount > 0 && len(nextLibs) >= expectedLibCount
	if old != nil && old.complete && completeIfAll {
		complete = true
	}
	p.gen++
	next := assembleCatalogSnapshot(p.gen, complete, nextLibs)
	p.snap.Store(next)
	p.enabled.Store(true)
	p.warmed.Store(true)
}

func assembleCatalogSnapshot(gen uint64, complete bool, libs map[int64]*librarySnap) *catalogSnapshot {
	total := 0
	var est int64
	for _, ls := range libs {
		total += len(ls.byID)
		est += ls.estBytes
	}
	allByID := make(map[int64]*projectedRecord, total)
	for _, ls := range libs {
		maps.Copy(allByID, ls.byID)
	}
	est += int64(total) * 24
	return &catalogSnapshot{
		gen:        gen,
		complete:   complete,
		libs:       libs,
		allByID:    allByID,
		totalItems: total,
		estBytes:   est,
	}
}

func newProjectedRecord(item ProjectionItem) *projectedRecord {
	sum := item.Summary
	sum.UserState = UserItemSummary{}
	if len(sum.Tags) > 0 {
		sum.Tags = slices.Clone(sum.Tags)
	}
	tagsLower := normalizeBlockedTagsLower(sum.Tags)
	genresLower := normalizeBlockedTagsLower(item.Genres)

	var rawFacetGenres []string
	if len(item.Genres) > 0 {
		rawFacetGenres = append(rawFacetGenres, item.Genres...)
	}
	if len(item.EntityGenres) > 0 {
		rawFacetGenres = append(rawFacetGenres, item.EntityGenres...)
	}
	facetGenres := dedupSortStringsCI(rawFacetGenres)

	return &projectedRecord{
		summary:           sum,
		sortTitleLower:    strings.ToLower(sum.SortTitle),
		genresLower:       genresLower,
		facetGenres:       facetGenres,
		tagsLower:         tagsLower,
		primaryVideoCodec: strings.ToLower(strings.TrimSpace(item.PrimaryVideoCodec)),
		maxVideoHeight:    max(item.MaxVideoHeight, 0),
		hasHDR:            item.HasHDR,
	}
}

func buildLibrarySnap(libraryID int64, items []ProjectionItem) *librarySnap {
	records := make([]*projectedRecord, 0, len(items))
	byID := make(map[int64]*projectedRecord, len(items))
	for _, item := range items {
		if item.Summary.ID <= 0 {
			continue
		}
		if item.Summary.LibraryID == 0 {
			item.Summary.LibraryID = libraryID
		}
		rec := newProjectedRecord(item)
		byID[rec.summary.ID] = rec
	}
	for _, rec := range byID {
		records = append(records, rec)
	}
	return buildLibrarySnapFromRecords(libraryID, byID, records)
}

func buildLibrarySnapFromRecords(libraryID int64, byID map[int64]*projectedRecord, records []*projectedRecord) *librarySnap {
	n := len(records)
	ls := &librarySnap{
		libraryID:      libraryID,
		byID:           byID,
		bySortTitle:    make([]*projectedRecord, n),
		byAddedDesc:    make([]*projectedRecord, n),
		byPremiereDesc: make([]*projectedRecord, n),
		byPremiereAsc:  make([]*projectedRecord, n),
		byRatingDesc:   make([]*projectedRecord, n),
		byRatingAsc:    make([]*projectedRecord, n),
		countsByKind:   make(map[ItemKind]int64, 7),
		genres:         make(map[string][]*projectedRecord),
		tags:           make(map[string][]*projectedRecord),
		years:          make(map[int16][]*projectedRecord),
		videoCodecs:    make(map[string][]*projectedRecord),
		minHeights:     make(map[int32][]*projectedRecord),
	}

	copy(ls.bySortTitle, records)
	slices.SortFunc(ls.bySortTitle, compareSortTitleAsc)

	copy(ls.byAddedDesc, records)
	slices.SortFunc(ls.byAddedDesc, compareAddedDesc)

	copy(ls.byPremiereDesc, records)
	slices.SortFunc(ls.byPremiereDesc, func(a, b *projectedRecord) int { return comparePremiere(a, b, true) })

	copy(ls.byPremiereAsc, records)
	slices.SortFunc(ls.byPremiereAsc, func(a, b *projectedRecord) int { return comparePremiere(a, b, false) })

	copy(ls.byRatingDesc, records)
	slices.SortFunc(ls.byRatingDesc, func(a, b *projectedRecord) int { return compareRating(a, b, true) })

	copy(ls.byRatingAsc, records)
	slices.SortFunc(ls.byRatingAsc, func(a, b *projectedRecord) int { return compareRating(a, b, false) })

	var (
		allGenresRaw []string
		allTagsRaw   []string
		yearSet      = make(map[int]struct{})
		est          = int64(unsafe.Sizeof(*ls)) + int64(n)*6*8
	)

	// Iterate in canonical sort_title order so inverted lists are deterministic.
	for _, rec := range ls.bySortTitle {
		ls.countsByKind[rec.summary.Kind]++
		for _, g := range rec.genresLower {
			ls.genres[g] = append(ls.genres[g], rec)
		}
		if len(rec.facetGenres) > 0 {
			allGenresRaw = append(allGenresRaw, rec.facetGenres...)
		}
		for _, tg := range rec.tagsLower {
			ls.tags[tg] = append(ls.tags[tg], rec)
		}
		if len(rec.summary.Tags) > 0 {
			allTagsRaw = append(allTagsRaw, rec.summary.Tags...)
		}
		if rec.summary.ReleaseYear > 0 {
			ls.years[rec.summary.ReleaseYear] = append(ls.years[rec.summary.ReleaseYear], rec)
			yearSet[int(rec.summary.ReleaseYear)] = struct{}{}
		}
		if rec.primaryVideoCodec != "" {
			ls.videoCodecs[rec.primaryVideoCodec] = append(ls.videoCodecs[rec.primaryVideoCodec], rec)
		}
		if rec.maxVideoHeight > 0 {
			ls.minHeights[rec.maxVideoHeight] = append(ls.minHeights[rec.maxVideoHeight], rec)
		}
		if rec.hasHDR {
			ls.hasHDR = append(ls.hasHDR, rec)
		}
		est += estimateProjectedRecordBytes(rec)
	}

	latestCap := min(defaultProjectionLatestCap, n)
	ls.latestTop = make([]*projectedRecord, 0, latestCap)
	for _, rec := range ls.byAddedDesc {
		if rec.summary.Kind == KindSeason {
			continue
		}
		ls.latestTop = append(ls.latestTop, rec)
		if len(ls.latestTop) >= defaultProjectionLatestCap {
			break
		}
	}

	years := make([]int, 0, len(yearSet))
	for y := range yearSet {
		years = append(years, y)
	}
	slices.SortFunc(years, func(a, b int) int { return cmp.Compare(b, a) })
	ls.allFacets = CatalogFacets{
		Genres: dedupSortStringsCI(allGenresRaw),
		Tags:   dedupSortStringsCI(allTagsRaw),
		Years:  years,
	}
	ls.estBytes = est
	return ls
}

func estimateProjectedRecordBytes(rec *projectedRecord) int64 {
	if rec == nil {
		return 0
	}
	n := int64(unsafe.Sizeof(*rec))
	s := &rec.summary
	n += int64(len(s.Title) + len(s.SortTitle) + len(s.OriginalTitle) + len(s.PremiereDate) +
		len(s.PosterBlobKey) + len(s.BackdropBlobKey) + len(rec.sortTitleLower) + len(rec.primaryVideoCodec))
	for _, t := range s.Tags {
		n += int64(len(t)) + 16
	}
	for _, g := range rec.facetGenres {
		n += int64(len(g)) + 16
	}
	for _, g := range rec.genresLower {
		n += int64(len(g)) + 16
	}
	for _, t := range rec.tagsLower {
		n += int64(len(t)) + 16
	}
	return n
}

func recordAddedAt(r *projectedRecord) time.Time {
	if !r.summary.addedAtExact.IsZero() {
		return r.summary.addedAtExact
	}
	return time.UnixMilli(r.summary.AddedAtUnix).UTC()
}

func compareSortTitleAsc(a, b *projectedRecord) int {
	if c := cmp.Compare(a.sortTitleLower, b.sortTitleLower); c != 0 {
		return c
	}
	return cmp.Compare(a.summary.ID, b.summary.ID)
}

func compareAddedDesc(a, b *projectedRecord) int {
	if c := recordAddedAt(b).Compare(recordAddedAt(a)); c != 0 {
		return c
	}
	return cmp.Compare(b.summary.ID, a.summary.ID)
}

func comparePremiere(a, b *projectedRecord, desc bool) int {
	aHasDate := a.summary.PremiereDate != ""
	bHasDate := b.summary.PremiereDate != ""
	if aHasDate != bHasDate {
		if aHasDate {
			return -1
		}
		return 1
	}
	if aHasDate && bHasDate {
		c := cmp.Compare(a.summary.PremiereDate, b.summary.PremiereDate)
		if desc {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	aHasYear := a.summary.ReleaseYear > 0
	bHasYear := b.summary.ReleaseYear > 0
	if aHasYear != bHasYear {
		if aHasYear {
			return -1
		}
		return 1
	}
	if aHasYear && bHasYear {
		c := cmp.Compare(a.summary.ReleaseYear, b.summary.ReleaseYear)
		if desc {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	if desc {
		return cmp.Compare(b.summary.ID, a.summary.ID)
	}
	return cmp.Compare(a.summary.ID, b.summary.ID)
}

func compareRating(a, b *projectedRecord, desc bool) int {
	aHas := a.summary.hasCommunityRating || a.summary.CommunityRating != 0
	bHas := b.summary.hasCommunityRating || b.summary.CommunityRating != 0
	if aHas != bHas {
		if aHas {
			return -1
		}
		return 1
	}
	if aHas && bHas {
		c := cmp.Compare(a.summary.CommunityRating, b.summary.CommunityRating)
		if desc {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	if desc {
		return cmp.Compare(b.summary.ID, a.summary.ID)
	}
	return cmp.Compare(a.summary.ID, b.summary.ID)
}

func compareRecords(a, b *projectedRecord, sortBy SortField, desc bool) int {
	switch sortBy {
	case SortByAddedAt:
		c := compareAddedDesc(a, b)
		if !desc {
			return -c
		}
		return c
	case SortByPremiereDate:
		return comparePremiere(a, b, desc)
	case SortByCommunityRating:
		return compareRating(a, b, desc)
	default: // SortBySortTitle
		c := compareSortTitleAsc(a, b)
		if desc {
			return -c
		}
		return c
	}
}

func (ls *librarySnap) orderedSlice(sortBy SortField, desc bool) (items []*projectedRecord, reverse bool) {
	switch sortBy {
	case SortByAddedAt:
		return ls.byAddedDesc, !desc
	case SortByPremiereDate:
		if desc {
			return ls.byPremiereDesc, false
		}
		return ls.byPremiereAsc, false
	case SortByCommunityRating:
		if desc {
			return ls.byRatingDesc, false
		}
		return ls.byRatingAsc, false
	default: // SortBySortTitle
		return ls.bySortTitle, desc
	}
}

func orderedAt(slice []*projectedRecord, reverse bool, idx int) *projectedRecord {
	if reverse {
		return slice[len(slice)-1-idx]
	}
	return slice[idx]
}

func cloneProjectedSummary(rec *projectedRecord) ItemSummary {
	cp := rec.summary
	cp.UserState = UserItemSummary{}
	if len(rec.summary.Tags) > 0 {
		cp.Tags = slices.Clone(rec.summary.Tags)
	}
	return cp
}

func allowsProjectedRecord(access UserAccess, blockedLower []string, rec *projectedRecord) bool {
	if rec == nil {
		return false
	}
	if !access.AllowsLibrary(rec.summary.LibraryID) {
		return false
	}
	if access.MaxParentalRating != nil && rec.summary.ParentalRating > *access.MaxParentalRating {
		return false
	}
	if len(blockedLower) > 0 && len(rec.tagsLower) > 0 {
		for _, tg := range rec.tagsLower {
			if slices.Contains(blockedLower, tg) {
				return false
			}
		}
	}
	return true
}

func buildCursorRecord(sortBy SortField, afterSortKey string, afterID int64) (*projectedRecord, bool) {
	switch sortBy {
	case SortByAddedAt:
		ts, ok := parseAddedAtCursor(afterSortKey)
		if !ok {
			return nil, false
		}
		return &projectedRecord{
			summary: ItemSummary{
				ID:           afterID,
				AddedAtUnix:  ts.UnixMilli(),
				addedAtExact: ts,
			},
		}, true
	case SortByPremiereDate:
		pd, ry, ok := parsePremiereDateCursor(afterSortKey)
		if !ok {
			return nil, false
		}
		var pdStr string
		if pd != nil {
			pdStr = pd.Format("2006-01-02")
		}
		var ryVal int16
		if ry != nil {
			ryVal = *ry
		}
		return &projectedRecord{
			summary: ItemSummary{
				ID:           afterID,
				PremiereDate: pdStr,
				ReleaseYear:  ryVal,
			},
		}, true
	case SortByCommunityRating:
		if afterSortKey == "" {
			return &projectedRecord{
				summary: ItemSummary{ID: afterID, hasCommunityRating: false},
			}, true
		}
		f, err := strconv.ParseFloat(afterSortKey, 32)
		if err != nil {
			return nil, false
		}
		return &projectedRecord{
			summary: ItemSummary{
				ID:                 afterID,
				CommunityRating:    float32(f),
				hasCommunityRating: true,
			},
		}, true
	default: // SortBySortTitle
		return &projectedRecord{
			sortTitleLower: strings.ToLower(afterSortKey),
			summary:        ItemSummary{ID: afterID},
		}, true
	}
}

// binarySearchAfterCursor returns the first logical index in (slice, reverse)
// whose element is strictly greater than cursor in (sortBy, desc) order.
func binarySearchAfterCursor(slice []*projectedRecord, reverse bool, sortBy SortField, desc bool, cursor *projectedRecord) int {
	return sort.Search(len(slice), func(i int) bool {
		return compareRecords(orderedAt(slice, reverse, i), cursor, sortBy, desc) > 0
	})
}

func (s *Service) warmProjectionWithLibs(ctx context.Context, libs []LibraryView) error {
	snaps := make(map[int64]*librarySnap, len(libs))
	for _, lib := range libs {
		items, loadErr := s.loadLibraryProjectionItems(ctx, lib.ID)
		if loadErr != nil {
			return loadErr
		}
		snaps[lib.ID] = buildLibrarySnap(lib.ID, items)
	}
	s.memProj.replaceAll(snaps, true)
	return nil
}

// WarmProjection enables the lock-free in-memory catalog projection and loads
// an immutable read snapshot across all active libraries.
func (s *Service) WarmProjection(ctx context.Context) error {
	if s == nil || s.repo == nil {
		return nil
	}
	libs, err := s.refreshCachedLibraries(ctx)
	if err != nil {
		return err
	}
	return s.warmProjectionWithLibs(ctx, libs)
}

// EnableMemoryProjection is an alias for WarmProjection that explicitly activates
// and warms the lock-free in-memory catalog projection across all libraries.
func (s *Service) EnableMemoryProjection(ctx context.Context) error {
	return s.WarmProjection(ctx)
}

// WarmLibraryProjection enables the projection and warms (or rebuilds) a single
// library's immutable snapshot without blocking concurrent readers.
func (s *Service) WarmLibraryProjection(ctx context.Context, libraryID int64) error {
	if s == nil || s.repo == nil || libraryID <= 0 {
		return nil
	}
	items, err := s.loadLibraryProjectionItems(ctx, libraryID)
	if err != nil {
		return err
	}
	ls := buildLibrarySnap(libraryID, items)
	libs, _ := s.getLibrariesPG(ctx)
	s.memProj.putLibrary(libraryID, ls, true, len(libs))
	return nil
}

// DisableMemoryProjection drops the in-memory projection snapshot and returns
// all catalog reads to direct Repository execution.
func (s *Service) DisableMemoryProjection() {
	if s != nil && s.memProj != nil {
		s.memProj.disable()
	}
}

// ProjectionStats returns operational metrics for the lock-free in-memory
// catalog projection.
func (s *Service) ProjectionStats() ProjectionStats {
	if s == nil || s.memProj == nil {
		return ProjectionStats{}
	}
	return s.memProj.stats()
}

func (s *Service) refreshProjectionLibrary(ctx context.Context, libraryID int64) {
	if s == nil || s.memProj == nil || !s.memProj.enabled.Load() || libraryID <= 0 {
		return
	}
	items, err := s.loadLibraryProjectionItems(ctx, libraryID)
	if err != nil {
		s.memProj.evictLibrary(libraryID, true)
		return
	}
	ls := buildLibrarySnap(libraryID, items)
	libs, _ := s.getLibrariesPG(ctx)
	s.memProj.putLibrary(libraryID, ls, true, len(libs))
}

func (s *Service) refreshProjectionItems(ctx context.Context, libraryID int64, groups [][]int64) {
	if s == nil || s.memProj == nil || !s.memProj.enabled.Load() {
		return
	}
	oldSnap := s.memProj.snap.Load()
	if oldSnap == nil {
		return
	}
	seen := make(map[int64]struct{})
	var ids []int64
	for _, g := range groups {
		for _, id := range g {
			if id <= 0 {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		if libraryID > 0 {
			s.refreshProjectionLibrary(ctx, libraryID)
		}
		return
	}

	if len(oldSnap.libs) == 0 {
		return
	}

	// Determine whether any affected library is currently warmed in the snapshot.
	affectedLibs := make(map[int64]struct{})
	if libraryID > 0 {
		if _, warmed := oldSnap.libs[libraryID]; warmed {
			affectedLibs[libraryID] = struct{}{}
		}
	}
	for _, id := range ids {
		if rec, ok := oldSnap.allByID[id]; ok && rec != nil {
			if _, warmed := oldSnap.libs[rec.summary.LibraryID]; warmed {
				affectedLibs[rec.summary.LibraryID] = struct{}{}
			}
		}
	}
	// When libraryID == 0, newly inserted items are absent from oldSnap.allByID;
	// load them first so we can discover whether they belong to a warmed library.
	if len(affectedLibs) == 0 && libraryID > 0 {
		return
	}

	fetched, err := s.loadProjectionItemsByIDs(ctx, ids)
	if err != nil {
		if len(affectedLibs) > 0 {
			for libID := range affectedLibs {
				s.memProj.evictLibrary(libID, true)
			}
		} else {
			for libID := range oldSnap.libs {
				s.memProj.evictLibrary(libID, true)
			}
		}
		return
	}

	fetchedByID := make(map[int64]ProjectionItem, len(fetched))
	for _, it := range fetched {
		if it.Summary.ID <= 0 {
			continue
		}
		if it.Summary.LibraryID == 0 && libraryID > 0 {
			it.Summary.LibraryID = libraryID
		}
		fetchedByID[it.Summary.ID] = it
		if _, warmed := oldSnap.libs[it.Summary.LibraryID]; warmed {
			affectedLibs[it.Summary.LibraryID] = struct{}{}
		}
	}
	if len(affectedLibs) == 0 {
		return
	}

	s.memProj.writeMu.Lock()
	defer s.memProj.writeMu.Unlock()
	cur := s.memProj.snap.Load()
	if cur == nil {
		return
	}
	nextLibs := make(map[int64]*librarySnap, len(cur.libs))
	maps.Copy(nextLibs, cur.libs)

	for libID := range affectedLibs {
		curLib, ok := cur.libs[libID]
		if !ok {
			continue
		}
		nextByID := make(map[int64]*projectedRecord, len(curLib.byID)+len(ids))
		maps.Copy(nextByID, curLib.byID)
		// Remove all refreshed IDs first (handles deletions and cross-library moves).
		for _, id := range ids {
			delete(nextByID, id)
		}
		// Insert fresh records belonging to libID.
		for _, it := range fetchedByID {
			if it.Summary.LibraryID == libID {
				nextByID[it.Summary.ID] = newProjectedRecord(it)
			}
		}
		recs := make([]*projectedRecord, 0, len(nextByID))
		for _, rec := range nextByID {
			recs = append(recs, rec)
		}
		nextLibs[libID] = buildLibrarySnapFromRecords(libID, nextByID, recs)
	}

	s.memProj.gen++
	next := assembleCatalogSnapshot(s.memProj.gen, cur.complete, nextLibs)
	s.memProj.snap.Store(next)
}

func (s *Service) loadLibraryProjectionItems(ctx context.Context, libraryID int64) ([]ProjectionItem, error) {
	if src, ok := s.repo.(ProjectionSource); ok {
		return src.LoadLibraryProjectionItems(ctx, libraryID)
	}
	if pgRepo, ok := s.repo.(*PGRepository); ok && pgRepo != nil && pgRepo.pool != nil {
		return loadPGLibraryProjectionItems(ctx, pgRepo, libraryID)
	}
	return s.loadGenericLibraryProjectionItems(ctx, libraryID)
}

func (s *Service) loadProjectionItemsByIDs(ctx context.Context, itemIDs []int64) ([]ProjectionItem, error) {
	if src, ok := s.repo.(ProjectionBatchSource); ok {
		return src.LoadProjectionItemsByIDs(ctx, itemIDs)
	}
	if pgRepo, ok := s.repo.(*PGRepository); ok && pgRepo != nil && pgRepo.pool != nil {
		return loadPGProjectionItemsByIDs(ctx, pgRepo, itemIDs)
	}
	return s.loadGenericProjectionItemsByIDs(ctx, itemIDs)
}

func (s *Service) loadGenericLibraryProjectionItems(ctx context.Context, libraryID int64) ([]ProjectionItem, error) {
	anon := UserAccess{AllLibraries: true}
	const chunkSize = 512
	var out []ProjectionItem
	for off := 0; ; off += chunkSize {
		chunk, total, err := s.repo.QueryLibrary(ctx, anon, libraryID, "", SortBySortTitle, false, off, chunkSize)
		if err != nil {
			return nil, err
		}
		if len(chunk) == 0 {
			break
		}
		ids := make([]int64, len(chunk))
		for i, it := range chunk {
			ids[i] = it.ID
		}
		details, _ := s.repo.GetItemDetails(ctx, ids)
		for _, it := range chunk {
			pi := ProjectionItem{Summary: it}
			if det, ok := details[it.ID]; ok {
				enrichProjectionItemFromDetail(&pi, &det)
			}
			out = append(out, pi)
		}
		if off+len(chunk) >= total {
			break
		}
	}
	return out, nil
}

func (s *Service) loadGenericProjectionItemsByIDs(ctx context.Context, itemIDs []int64) ([]ProjectionItem, error) {
	details, err := s.repo.GetItemDetails(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	out := make([]ProjectionItem, 0, len(details))
	for _, det := range details {
		d := det
		normalizeDetailTags(&d)
		pi := ProjectionItem{Summary: d.ItemSummary}
		enrichProjectionItemFromDetail(&pi, &d)
		out = append(out, pi)
	}
	return out, nil
}

func enrichProjectionItemFromDetail(pi *ProjectionItem, det *ItemDetail) {
	if pi == nil || det == nil {
		return
	}
	if len(pi.Summary.Tags) == 0 && len(det.Tags) > 0 {
		pi.Summary.Tags = slices.Clone(det.Tags)
	}
	if len(det.Genres) > 0 {
		pi.Genres = slices.Clone(det.Genres)
	}
	for _, ec := range det.Entities {
		if strings.EqualFold(ec.Kind, "genre") && strings.TrimSpace(ec.Name) != "" {
			pi.EntityGenres = append(pi.EntityGenres, ec.Name)
		}
	}
	for _, ver := range det.Versions {
		for _, asset := range ver.Assets {
			for _, st := range asset.Streams {
				if !strings.EqualFold(st.Kind, "video") {
					continue
				}
				if pi.PrimaryVideoCodec == "" && st.Codec != "" {
					pi.PrimaryVideoCodec = strings.ToLower(strings.TrimSpace(st.Codec))
				}
				if st.Height > pi.MaxVideoHeight {
					pi.MaxVideoHeight = st.Height
				}
				if st.DVProfile > 0 ||
					strings.EqualFold(st.ColorTransfer, "smpte2084") ||
					strings.EqualFold(st.ColorTransfer, "arib-std-b67") {
					pi.HasHDR = true
				}
			}
		}
	}
}

const pgLoadLibraryProjectionSQL = `
	WITH lib_durations AS (
		SELECT DISTINCT ON (mv.item_id)
			mv.item_id,
			mv.duration_ms
		FROM media_versions mv
		JOIN catalog_items ci ON ci.id = mv.item_id
		WHERE ci.library_id = $1 AND ci.deleted_at IS NULL AND mv.primary_asset_id IS NOT NULL
		ORDER BY mv.item_id, mv.is_default DESC, mv.id ASC
	),
	lib_entity_genres AS (
		SELECT ie.item_id, array_agg(DISTINCT btrim(e.name)) AS entity_genres
		FROM item_entities ie
		JOIN catalog_items ci ON ci.id = ie.item_id
		JOIN entities e ON e.id = ie.entity_id AND lower(e.kind) = 'genre'
		WHERE ci.library_id = $1 AND ci.deleted_at IS NULL AND btrim(e.name) <> ''
		GROUP BY ie.item_id
	)
	SELECT
		ci.id,
		ci.library_id,
		ci.kind,
		ci.title,
		ci.sort_title,
		ci.original_title,
		ci.release_year,
		ci.premiere_date,
		ci.parental_rating,
		ci.community_rating,
		ci.added_at,
		COALESCE(ci.artwork->>'poster', '') AS poster_blob_key,
		COALESCE(ci.artwork->>'backdrop', '') AS backdrop_blob_key,
		COALESCE(dur.duration_ms, 0) AS duration_ms,
		co.series_id,
		co.parent_id,
		co.group_num,
		co.item_num,
		COALESCE(ci.tags, '{}'::text[]) AS tags,
		COALESCE(ci.genres, '{}'::text[]) AS genres,
		COALESCE(eg.entity_genres, '{}'::text[]) AS entity_genres,
		COALESCE(ci.primary_video_codec, '') AS primary_video_codec,
		COALESCE(ci.max_video_height, 0) AS max_video_height,
		COALESCE(ci.has_hdr, FALSE) AS has_hdr
	FROM catalog_items ci
	JOIN libraries l ON l.id = ci.library_id AND l.deleted_at IS NULL
	LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
	LEFT JOIN lib_durations dur ON dur.item_id = ci.id
	LEFT JOIN lib_entity_genres eg ON eg.item_id = ci.id
	WHERE ci.library_id = $1 AND ci.deleted_at IS NULL`

const pgLoadProjectionByIDsSQL = `
	WITH target_durations AS (
		SELECT DISTINCT ON (mv.item_id)
			mv.item_id,
			mv.duration_ms
		FROM media_versions mv
		WHERE mv.item_id = ANY($1::bigint[]) AND mv.primary_asset_id IS NOT NULL
		ORDER BY mv.item_id, mv.is_default DESC, mv.id ASC
	),
	target_entity_genres AS (
		SELECT ie.item_id, array_agg(DISTINCT btrim(e.name)) AS entity_genres
		FROM item_entities ie
		JOIN entities e ON e.id = ie.entity_id AND lower(e.kind) = 'genre'
		WHERE ie.item_id = ANY($1::bigint[]) AND btrim(e.name) <> ''
		GROUP BY ie.item_id
	)
	SELECT
		ci.id,
		ci.library_id,
		ci.kind,
		ci.title,
		ci.sort_title,
		ci.original_title,
		ci.release_year,
		ci.premiere_date,
		ci.parental_rating,
		ci.community_rating,
		ci.added_at,
		COALESCE(ci.artwork->>'poster', '') AS poster_blob_key,
		COALESCE(ci.artwork->>'backdrop', '') AS backdrop_blob_key,
		COALESCE(dur.duration_ms, 0) AS duration_ms,
		co.series_id,
		co.parent_id,
		co.group_num,
		co.item_num,
		COALESCE(ci.tags, '{}'::text[]) AS tags,
		COALESCE(ci.genres, '{}'::text[]) AS genres,
		COALESCE(eg.entity_genres, '{}'::text[]) AS entity_genres,
		COALESCE(ci.primary_video_codec, '') AS primary_video_codec,
		COALESCE(ci.max_video_height, 0) AS max_video_height,
		COALESCE(ci.has_hdr, FALSE) AS has_hdr
	FROM catalog_items ci
	JOIN libraries l ON l.id = ci.library_id AND l.deleted_at IS NULL
	LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
	LEFT JOIN target_durations dur ON dur.item_id = ci.id
	LEFT JOIN target_entity_genres eg ON eg.item_id = ci.id
	WHERE ci.id = ANY($1::bigint[]) AND ci.deleted_at IS NULL`

func loadPGLibraryProjectionItems(ctx context.Context, r *PGRepository, libraryID int64) ([]ProjectionItem, error) {
	rows, err := r.pool.Query(ctx, pgLoadLibraryProjectionSQL, libraryID)
	if err != nil {
		return nil, fmt.Errorf("catalog: warm library %d projection: %w", libraryID, err)
	}
	defer rows.Close()
	return scanPGProjectionRows(rows)
}

func loadPGProjectionItemsByIDs(ctx context.Context, r *PGRepository, itemIDs []int64) ([]ProjectionItem, error) {
	rows, err := r.pool.Query(ctx, pgLoadProjectionByIDsSQL, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("catalog: refresh projection items: %w", err)
	}
	defer rows.Close()
	return scanPGProjectionRows(rows)
}

type projectionRowCursor interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}

func scanPGProjectionRows(rows projectionRowCursor) ([]ProjectionItem, error) {
	var out []ProjectionItem
	for rows.Next() {
		var (
			pi              ProjectionItem
			kind            string
			releaseYear     *int16
			premiereDate    *time.Time
			parentalRating  *int16
			communityRating *float32
			addedAt         time.Time
			seriesID        *int64
			parentID        *int64
			groupNum        *int32
			itemNum         *int32
		)
		if err := rows.Scan(
			&pi.Summary.ID,
			&pi.Summary.LibraryID,
			&kind,
			&pi.Summary.Title,
			&pi.Summary.SortTitle,
			&pi.Summary.OriginalTitle,
			&releaseYear,
			&premiereDate,
			&parentalRating,
			&communityRating,
			&addedAt,
			&pi.Summary.PosterBlobKey,
			&pi.Summary.BackdropBlobKey,
			&pi.Summary.DurationMS,
			&seriesID,
			&parentID,
			&groupNum,
			&itemNum,
			&pi.Summary.Tags,
			&pi.Genres,
			&pi.EntityGenres,
			&pi.PrimaryVideoCodec,
			&pi.MaxVideoHeight,
			&pi.HasHDR,
		); err != nil {
			return nil, fmt.Errorf("catalog: scan projection row: %w", err)
		}
		applyScannedItemFields(&pi.Summary, kind, releaseYear, premiereDate, parentalRating, communityRating, addedAt, seriesID, parentID, groupNum, itemNum)
		out = append(out, pi)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// hydrateProjectedUserStates overlays persisted per-user playstate (via zero-join
// LoadUserStatesForSummaries when available, or LoadUserItemStates) plus the live
// write-through overlay onto items. When userID == 0 this performs zero I/O.
func (s *Service) hydrateProjectedUserStates(ctx context.Context, userID int64, items []ItemSummary) error {
	if userID <= 0 || len(items) == 0 || s == nil {
		return nil
	}
	if s.repo != nil {
		if loader, ok := s.repo.(userStateSummaryLoader); ok {
			if err := loader.LoadUserStatesForSummaries(ctx, userID, items); err != nil {
				return err
			}
		} else {
			ids := make([]int64, len(items))
			for i := range items {
				ids[i] = items[i].ID
			}
			states, err := s.repo.LoadUserItemStates(ctx, userID, ids)
			if err != nil {
				return err
			}
			for i := range items {
				if st, ok := states[items[i].ID]; ok {
					items[i].UserState = st
				}
			}
		}
	}
	s.overlayWriteThroughList(userID, items)
	return nil
}

func (snap *catalogSnapshot) coversLibraries(libIDs []int64) bool {
	if snap == nil || len(libIDs) == 0 {
		return false
	}
	for _, id := range libIDs {
		if _, ok := snap.libs[id]; !ok {
			return false
		}
	}
	return true
}

func (s *Service) tryProjCountItemsByKind(access UserAccess, libIDs []int64) (map[ItemKind]int, bool) {
	snap := s.memProj.load()
	if !snap.coversLibraries(libIDs) {
		return nil, false
	}
	out := make(map[ItemKind]int, 7)
	if !access.HasItemFilters() {
		for _, libID := range libIDs {
			ls := snap.libs[libID]
			for kind, cnt := range ls.countsByKind {
				if cnt > 0 {
					out[kind] += int(cnt)
				}
			}
		}
		return out, true
	}
	blockedLower := normalizeBlockedTagsLower(access.BlockedTags)
	for _, libID := range libIDs {
		ls := snap.libs[libID]
		for _, rec := range ls.bySortTitle {
			if allowsProjectedRecord(access, blockedLower, rec) {
				out[rec.summary.Kind]++
			}
		}
	}
	return out, true
}

func (s *Service) tryProjGetItemStaticSummary(access UserAccess, itemID int64) (ItemSummary, error, bool) {
	snap := s.memProj.load()
	if snap == nil {
		return ItemSummary{}, nil, false
	}
	rec, ok := snap.allByID[itemID]
	if !ok {
		if snap.complete {
			return ItemSummary{}, ErrNotFound, true
		}
		return ItemSummary{}, nil, false
	}
	blockedLower := normalizeBlockedTagsLower(access.BlockedTags)
	if !allowsProjectedRecord(access, blockedLower, rec) {
		return ItemSummary{}, ErrForbidden, true
	}
	return cloneProjectedSummary(rec), nil, true
}

func (s *Service) tryProjGetItemSummary(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error, bool) {
	sum, err, handled := s.tryProjGetItemStaticSummary(access, itemID)
	if !handled || err != nil {
		return sum, err, handled
	}
	if access.UserID > 0 {
		buf := [1]ItemSummary{sum}
		if hErr := s.hydrateProjectedUserStates(ctx, access.UserID, buf[:]); hErr != nil {
			return ItemSummary{}, hErr, true
		}
		sum = buf[0]
	}
	return sum, nil, true
}

func (s *Service) tryProjGetItemSummaries(ctx context.Context, access UserAccess, itemIDs []int64) (map[int64]ItemSummary, error, bool) {
	snap := s.memProj.load()
	if snap == nil {
		return nil, nil, false
	}
	seen := make(map[int64]struct{}, len(itemIDs))
	blockedLower := normalizeBlockedTagsLower(access.BlockedTags)
	items := make([]ItemSummary, 0, len(itemIDs))
	for _, id := range itemIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		rec, ok := snap.allByID[id]
		if !ok {
			if !snap.complete {
				return nil, nil, false
			}
			continue
		}
		if !allowsProjectedRecord(access, blockedLower, rec) {
			continue
		}
		items = append(items, cloneProjectedSummary(rec))
	}
	if err := s.hydrateProjectedUserStates(ctx, access.UserID, items); err != nil {
		return nil, err, true
	}
	out := make(map[int64]ItemSummary, len(items))
	for _, it := range items {
		out[it.ID] = it
	}
	return out, nil, true
}

func (s *Service) tryProjListFacets(access UserAccess, libIDs []int64, kinds []ItemKind) (CatalogFacets, bool) {
	snap := s.memProj.load()
	if !snap.coversLibraries(libIDs) {
		return CatalogFacets{}, false
	}
	normKinds := normalizeItemKindStrings(kinds)
	if len(libIDs) == 1 && len(normKinds) == 0 && !access.HasItemFilters() {
		f := snap.libs[libIDs[0]].allFacets
		return CatalogFacets{
			Genres: slices.Clone(f.Genres),
			Tags:   slices.Clone(f.Tags),
			Years:  slices.Clone(f.Years),
		}, true
	}

	var kindSet map[ItemKind]struct{}
	if len(normKinds) > 0 {
		kindSet = make(map[ItemKind]struct{}, len(normKinds))
		for _, k := range normKinds {
			kindSet[ItemKind(k)] = struct{}{}
		}
	}
	blockedLower := normalizeBlockedTagsLower(access.BlockedTags)
	var (
		rawGenres []string
		rawTags   []string
		yearSet   = make(map[int]struct{})
	)
	for _, libID := range libIDs {
		ls := snap.libs[libID]
		for _, rec := range ls.bySortTitle {
			if kindSet != nil {
				if _, ok := kindSet[rec.summary.Kind]; !ok {
					continue
				}
			}
			if !allowsProjectedRecord(access, blockedLower, rec) {
				continue
			}
			if len(rec.facetGenres) > 0 {
				rawGenres = append(rawGenres, rec.facetGenres...)
			}
			if len(rec.summary.Tags) > 0 {
				rawTags = append(rawTags, rec.summary.Tags...)
			}
			if rec.summary.ReleaseYear > 0 {
				yearSet[int(rec.summary.ReleaseYear)] = struct{}{}
			}
		}
	}
	years := make([]int, 0, len(yearSet))
	for y := range yearSet {
		years = append(years, y)
	}
	slices.SortFunc(years, func(a, b int) int { return cmp.Compare(b, a) })
	return CatalogFacets{
		Genres: dedupSortStringsCI(rawGenres),
		Tags:   dedupSortStringsCI(rawTags),
		Years:  years,
	}, true
}

func (s *Service) tryProjHomeLatest(ctx context.Context, access UserAccess, libIDs []int64, limit int) ([]ItemSummary, error, bool) {
	snap := s.memProj.load()
	if !snap.coversLibraries(libIDs) {
		return nil, nil, false
	}
	if limit <= 0 {
		return nil, nil, true
	}

	var items []ItemSummary
	if len(libIDs) == 1 && !access.HasItemFilters() {
		ls := snap.libs[libIDs[0]]
		if limit <= len(ls.latestTop) {
			items = make([]ItemSummary, limit)
			for i := range limit {
				items[i] = cloneProjectedSummary(ls.latestTop[i])
			}
		} else {
			items = make([]ItemSummary, 0, min(limit, len(ls.byAddedDesc)))
			for _, rec := range ls.byAddedDesc {
				if rec.summary.Kind == KindSeason {
					continue
				}
				items = append(items, cloneProjectedSummary(rec))
				if len(items) >= limit {
					break
				}
			}
		}
	} else {
		blockedLower := normalizeBlockedTagsLower(access.BlockedTags)
		heads := make([]int, len(libIDs))
		slicesByLib := make([][]*projectedRecord, len(libIDs))
		for i, libID := range libIDs {
			ls := snap.libs[libID]
			if !access.HasItemFilters() && limit <= len(ls.latestTop) {
				slicesByLib[i] = ls.latestTop
			} else {
				slicesByLib[i] = ls.byAddedDesc
			}
		}
		advance := func(li int) {
			sl := slicesByLib[li]
			for heads[li] < len(sl) {
				rec := sl[heads[li]]
				if rec.summary.Kind != KindSeason && allowsProjectedRecord(access, blockedLower, rec) {
					return
				}
				heads[li]++
			}
		}
		for i := range libIDs {
			advance(i)
		}
		items = make([]ItemSummary, 0, limit)
		for len(items) < limit {
			bestLib := -1
			var bestRec *projectedRecord
			for i := range libIDs {
				if heads[i] >= len(slicesByLib[i]) {
					continue
				}
				cand := slicesByLib[i][heads[i]]
				if bestLib < 0 || compareAddedDesc(cand, bestRec) < 0 {
					bestLib = i
					bestRec = cand
				}
			}
			if bestLib < 0 {
				break
			}
			items = append(items, cloneProjectedSummary(bestRec))
			heads[bestLib]++
			advance(bestLib)
		}
	}

	if err := s.hydrateProjectedUserStates(ctx, access.UserID, items); err != nil {
		return nil, err, true
	}
	return items, nil, true
}

func (s *Service) tryProjBrowseLibrary(
	ctx context.Context,
	access UserAccess,
	libraryID int64,
	kind ItemKind,
	sortBy SortField,
	desc bool,
	offset, limit int,
) ([]ItemSummary, int, error, bool) {
	snap := s.memProj.load()
	if snap == nil {
		return nil, 0, nil, false
	}
	ls, ok := snap.libs[libraryID]
	if !ok {
		return nil, 0, nil, false
	}

	ordered, reverse := ls.orderedSlice(sortBy, desc)
	// Ultra-fast O(limit) direct slice path when no kind/RBAC item filters are active.
	if kind == "" && !access.HasItemFilters() {
		total := len(ordered)
		if offset >= total || limit == 0 {
			return nil, total, nil, true
		}
		end := min(offset+limit, total)
		items := make([]ItemSummary, end-offset)
		for i := offset; i < end; i++ {
			items[i-offset] = cloneProjectedSummary(orderedAt(ordered, reverse, i))
		}
		if err := s.hydrateProjectedUserStates(ctx, access.UserID, items); err != nil {
			return nil, 0, err, true
		}
		return items, total, nil, true
	}

	blockedLower := normalizeBlockedTagsLower(access.BlockedTags)
	total := 0
	var items []ItemSummary
	if limit > 0 {
		items = make([]ItemSummary, 0, min(limit, len(ordered)))
	}
	for i := range len(ordered) {
		rec := orderedAt(ordered, reverse, i)
		if kind != "" && rec.summary.Kind != kind {
			continue
		}
		if !allowsProjectedRecord(access, blockedLower, rec) {
			continue
		}
		if total >= offset && len(items) < limit {
			items = append(items, cloneProjectedSummary(rec))
		}
		total++
	}
	if len(items) == 0 {
		return nil, total, nil, true
	}
	if err := s.hydrateProjectedUserStates(ctx, access.UserID, items); err != nil {
		return nil, 0, err, true
	}
	return items, total, nil, true
}

type compiledProjectionFilter struct {
	access        UserAccess
	blockedLower  []string
	idSet         map[int64]struct{}
	kindSet       map[ItemKind]struct{}
	genresLower   []string
	tagsLower     []string
	yearSet       map[int16]struct{}
	yearMin       *int16
	yearMax       *int16
	prefixHash    bool
	prefixLower   string
	codecLower    string
	minHeight     int32
	maxHeight     int32
	hasAnyFilter  bool
}

func (cf *compiledProjectionFilter) matches(rec *projectedRecord) bool {
	if !allowsProjectedRecord(cf.access, cf.blockedLower, rec) {
		return false
	}
	if cf.idSet != nil {
		if _, ok := cf.idSet[rec.summary.ID]; !ok {
			return false
		}
	}
	if cf.kindSet != nil {
		if _, ok := cf.kindSet[rec.summary.Kind]; !ok {
			return false
		}
	}
	if len(cf.genresLower) > 0 {
		matched := false
		for _, g := range rec.genresLower {
			if slices.Contains(cf.genresLower, g) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(cf.tagsLower) > 0 {
		matched := false
		for _, tg := range rec.tagsLower {
			if slices.Contains(cf.tagsLower, tg) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if cf.yearSet != nil {
		if rec.summary.ReleaseYear <= 0 {
			return false
		}
		if _, ok := cf.yearSet[rec.summary.ReleaseYear]; !ok {
			return false
		}
	}
	if cf.yearMin != nil && (rec.summary.ReleaseYear <= 0 || rec.summary.ReleaseYear < *cf.yearMin) {
		return false
	}
	if cf.yearMax != nil && (rec.summary.ReleaseYear <= 0 || rec.summary.ReleaseYear > *cf.yearMax) {
		return false
	}
	if cf.prefixHash {
		r, sz := utf8.DecodeRuneInString(rec.summary.SortTitle)
		if sz == 0 || unicode.IsLetter(r) {
			return false
		}
	} else if cf.prefixLower != "" {
		if !strings.HasPrefix(rec.sortTitleLower, cf.prefixLower) {
			return false
		}
	}
	if cf.codecLower != "" && rec.primaryVideoCodec != cf.codecLower {
		return false
	}
	if cf.minHeight > 0 && rec.maxVideoHeight < cf.minHeight {
		return false
	}
	if cf.maxHeight > 0 && (rec.maxVideoHeight <= 0 || rec.maxVideoHeight > cf.maxHeight) {
		return false
	}
	return true
}

func (s *Service) tryProjQueryLongTail(
	ctx context.Context,
	access UserAccess,
	filter LongTailFilter,
) ([]ItemSummary, int, error, bool) {
	// EntityID and user-playstate filters (Watched/Favorite) are unprojected; fall back to PG.
	if filter.EntityID > 0 || filter.Watched != nil || filter.Favorite != nil {
		return nil, 0, nil, false
	}
	snap := s.memProj.load()
	if snap == nil {
		return nil, 0, nil, false
	}

	// Resolve authorized target libraries (mirrors buildLongTailQuery).
	var allowedLibs []int64
	if len(filter.LibraryIDs) > 0 {
		seen := make(map[int64]struct{}, len(filter.LibraryIDs))
		for _, id := range filter.LibraryIDs {
			if id <= 0 || !access.AllowsLibrary(id) {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			allowedLibs = append(allowedLibs, id)
		}
		if len(allowedLibs) == 0 {
			return nil, 0, nil, true
		}
	} else {
		var buf [16]int64
		var err error
		allowedLibs, err = s.collectAllowedLibIDsPG(ctx, access, buf[:0])
		if err != nil {
			return nil, 0, err, true
		}
		if len(allowedLibs) == 0 {
			return nil, 0, nil, true
		}
	}
	if !snap.coversLibraries(allowedLibs) {
		return nil, 0, nil, false
	}

	if filter.Offset < 0 {
		filter.Offset = 0
	}
	if filter.Limit < 0 {
		filter.Limit = 0
	}
	sortBy := filter.SortBy
	if sortBy == "" {
		sortBy = SortBySortTitle
	}

	var cursorRec *projectedRecord
	useKeyset := filter.AfterID > 0
	if useKeyset {
		var ok bool
		cursorRec, ok = buildCursorRecord(sortBy, filter.AfterSortKey, filter.AfterID)
		if !ok {
			return nil, 0, nil, true
		}
	}

	cf := compiledProjectionFilter{
		access:       access,
		blockedLower: normalizeBlockedTagsLower(access.BlockedTags),
		genresLower:  normalizeBlockedTagsLower(filter.Genres),
		tagsLower:    normalizeBlockedTagsLower(filter.Tags),
		yearMin:      filter.YearMin,
		yearMax:      filter.YearMax,
		codecLower:   strings.ToLower(strings.TrimSpace(filter.Codec)),
		minHeight:    filter.MinHeight,
		maxHeight:    filter.MaxHeight,
	}
	if len(filter.IDs) > 0 {
		cf.idSet = make(map[int64]struct{}, len(filter.IDs))
		for _, id := range filter.IDs {
			if id > 0 {
				cf.idSet[id] = struct{}{}
			}
		}
		if len(cf.idSet) == 0 {
			return nil, 0, nil, true
		}
	}
	if normKinds := normalizeItemKindStrings(filter.Kinds); len(normKinds) > 0 {
		cf.kindSet = make(map[ItemKind]struct{}, len(normKinds))
		for _, k := range normKinds {
			cf.kindSet[ItemKind(k)] = struct{}{}
		}
	}
	if len(filter.Years) > 0 {
		cf.yearSet = make(map[int16]struct{}, len(filter.Years))
		for _, y := range filter.Years {
			cf.yearSet[y] = struct{}{}
		}
	}
	if p := strings.TrimSpace(filter.NameStartsWith); p != "" {
		if p == "#" {
			cf.prefixHash = true
		} else {
			cf.prefixLower = strings.ToLower(p)
		}
	}
	cf.hasAnyFilter = access.HasItemFilters() ||
		cf.idSet != nil ||
		cf.kindSet != nil ||
		len(cf.genresLower) > 0 ||
		len(cf.tagsLower) > 0 ||
		cf.yearSet != nil ||
		cf.yearMin != nil ||
		cf.yearMax != nil ||
		cf.prefixHash ||
		cf.prefixLower != "" ||
		cf.codecLower != "" ||
		cf.minHeight > 0 ||
		cf.maxHeight > 0

	var (
		items []ItemSummary
		total int
	)

	// Fast path 1: small explicit IDs lookup directly via snap.allByID.
	if cf.idSet != nil && len(cf.idSet) <= 64 {
		libSet := make(map[int64]struct{}, len(allowedLibs))
		for _, id := range allowedLibs {
			libSet[id] = struct{}{}
		}
		matched := make([]*projectedRecord, 0, len(cf.idSet))
		for id := range cf.idSet {
			rec, ok := snap.allByID[id]
			if !ok {
				continue
			}
			if _, ok := libSet[rec.summary.LibraryID]; !ok {
				continue
			}
			if cf.matches(rec) {
				matched = append(matched, rec)
			}
		}
		slices.SortFunc(matched, func(a, b *projectedRecord) int {
			return compareRecords(a, b, sortBy, filter.Desc)
		})
		if filter.SkipTotal {
			total = -1
		} else {
			total = len(matched)
		}
		start := filter.Offset
		if useKeyset {
			start = binarySearchAfterCursor(matched, false, sortBy, filter.Desc, cursorRec)
		}
		if start < len(matched) && filter.Limit > 0 {
			end := min(start+filter.Limit, len(matched))
			items = make([]ItemSummary, end-start)
			for i := start; i < end; i++ {
				items[i-start] = cloneProjectedSummary(matched[i])
			}
		}
	} else if len(allowedLibs) == 1 {
		// Fast path 2: single-library direct slice traversal with O(log N) keyset seek.
		ls := snap.libs[allowedLibs[0]]
		ordered, reverse := ls.orderedSlice(sortBy, filter.Desc)
		if !cf.hasAnyFilter {
			if filter.SkipTotal {
				total = -1
			} else {
				total = len(ordered)
			}
			start := filter.Offset
			if useKeyset {
				start = binarySearchAfterCursor(ordered, reverse, sortBy, filter.Desc, cursorRec)
			}
			if start < len(ordered) && filter.Limit > 0 {
				end := min(start+filter.Limit, len(ordered))
				items = make([]ItemSummary, end-start)
				for i := start; i < end; i++ {
					items[i-start] = cloneProjectedSummary(orderedAt(ordered, reverse, i))
				}
			}
		} else if useKeyset && filter.SkipTotal {
			total = -1
			start := binarySearchAfterCursor(ordered, reverse, sortBy, filter.Desc, cursorRec)
			if filter.Limit > 0 {
				items = make([]ItemSummary, 0, min(filter.Limit, max(0, len(ordered)-start)))
			}
			for i := start; i < len(ordered) && len(items) < filter.Limit; i++ {
				rec := orderedAt(ordered, reverse, i)
				if cf.matches(rec) {
					items = append(items, cloneProjectedSummary(rec))
				}
			}
		} else {
			if filter.Limit > 0 {
				items = make([]ItemSummary, 0, min(filter.Limit, len(ordered)))
			}
			cursorIdx := 0
			if useKeyset {
				cursorIdx = binarySearchAfterCursor(ordered, reverse, sortBy, filter.Desc, cursorRec)
			}
			for i := range len(ordered) {
				rec := orderedAt(ordered, reverse, i)
				if !cf.matches(rec) {
					continue
				}
				if useKeyset {
					if i >= cursorIdx && len(items) < filter.Limit {
						items = append(items, cloneProjectedSummary(rec))
					}
				} else if total >= filter.Offset && len(items) < filter.Limit {
					items = append(items, cloneProjectedSummary(rec))
				}
				total++
				if filter.SkipTotal && len(items) >= filter.Limit {
					break
				}
			}
			if filter.SkipTotal {
				total = -1
			}
		}
	} else {
		// Multi-library k-way merge across pre-sorted library slices.
		k := len(allowedLibs)
		slicesByLib := make([][]*projectedRecord, k)
		reverses := make([]bool, k)
		heads := make([]int, k)
		for i, libID := range allowedLibs {
			sl, rev := snap.libs[libID].orderedSlice(sortBy, filter.Desc)
			slicesByLib[i] = sl
			reverses[i] = rev
			if useKeyset && filter.SkipTotal {
				heads[i] = binarySearchAfterCursor(sl, rev, sortBy, filter.Desc, cursorRec)
			}
		}
		advance := func(li int) {
			sl := slicesByLib[li]
			rev := reverses[li]
			for heads[li] < len(sl) {
				rec := orderedAt(sl, rev, heads[li])
				if !cf.hasAnyFilter || cf.matches(rec) {
					return
				}
				heads[li]++
			}
		}
		for i := range k {
			advance(i)
		}
		if filter.Limit > 0 {
			items = make([]ItemSummary, 0, filter.Limit)
		}
		for {
			bestLib := -1
			var bestRec *projectedRecord
			for i := range k {
				if heads[i] >= len(slicesByLib[i]) {
					continue
				}
				cand := orderedAt(slicesByLib[i], reverses[i], heads[i])
				if bestLib < 0 || compareRecords(cand, bestRec, sortBy, filter.Desc) < 0 {
					bestLib = i
					bestRec = cand
				}
			}
			if bestLib < 0 {
				break
			}
			if useKeyset {
				if (filter.SkipTotal || compareRecords(bestRec, cursorRec, sortBy, filter.Desc) > 0) && len(items) < filter.Limit {
					items = append(items, cloneProjectedSummary(bestRec))
				}
			} else if total >= filter.Offset && len(items) < filter.Limit {
				items = append(items, cloneProjectedSummary(bestRec))
			}
			total++
			heads[bestLib]++
			advance(bestLib)
			if filter.SkipTotal && len(items) >= filter.Limit {
				break
			}
		}
		if filter.SkipTotal {
			total = -1
		}
	}

	if len(items) == 0 {
		return nil, total, nil, true
	}
	if err := s.hydrateProjectedUserStates(ctx, access.UserID, items); err != nil {
		return nil, 0, err, true
	}
	return items, total, nil, true
}
