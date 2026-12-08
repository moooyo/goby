package catalogindex

import (
	"cmp"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/library/catalogmodel"
)

// Engine is a concurrency-safe CQRS in-memory read-model projection and search
// engine. Readers access catalog snapshots lock-free via atomic.Pointer while
// catalog mutations are serialized and published via copy-on-write snapshot swaps.
type Engine struct {
	snap    atomic.Pointer[catalogSnapshot]
	writeMu sync.Mutex
	nextGen atomic.Uint64
	users   *userStateStore
}

// NewEngine constructs an Engine with DefaultMaxTrackedUsers.
func NewEngine() *Engine {
	return NewEngineWithOptions(Options{})
}

// NewEngineWithOptions constructs an Engine with custom options.
func NewEngineWithOptions(opts Options) *Engine {
	maxUsers := opts.MaxTrackedUsers
	if maxUsers <= 0 {
		maxUsers = DefaultMaxTrackedUsers
	}
	e := &Engine{
		users: newUserStateStore(maxUsers),
	}
	empty := newEmptySnapshot(0, e.nextGen.Add(1))
	e.snap.Store(empty)
	return e
}

type docMeta struct {
	record            ItemRecord
	nameFold          string
	origTitleFold     string
	typeFold          string
	genresFold        []string
	effectiveSeriesID string
	active            bool
	isPlayable        bool
	isEpisode         bool
}

type containerSpan struct {
	tin       uint32
	tout      uint32
	playStart uint32
	playEnd   uint32
}

// catalogSnapshot is strictly immutable once stored in Engine.snap.
type catalogSnapshot struct {
	epoch          uint64
	gen            uint64
	activeDocCount int
	tombstoneCount int

	docs    []docMeta
	idToDoc map[string]uint32

	// Inverted index mapping 2-rune bigrams and 3-rune trigrams to sorted
	// ascending docID posting lists.
	postings map[string][]uint32

	// Pre-sorted Latest lists: CreatedAtUnix DESC, ID ASC.
	latestAll   []uint32
	latestByLib map[string][]uint32

	// Pre-sorted SortName lists: SortFold ASC, ID ASC.
	sortAll   []uint32
	sortByLib map[string][]uint32

	// Series -> Episodes ordered chain: SeasonNumber ASC, EpisodeNumber ASC, ID ASC.
	seriesEpisodes map[string][]uint32

	// Pre-indexed parent->child adjacency and Euler-tour spans for O(1)/cache-local
	// UnplayedCounts and ParentID containment checks.
	children     [][]uint32
	docSpans     []containerSpan
	virtualSpans map[string]containerSpan
	dfsPlayable  []uint32
}

func newEmptySnapshot(epoch, gen uint64) *catalogSnapshot {
	return &catalogSnapshot{
		epoch:          epoch,
		gen:            gen,
		idToDoc:        make(map[string]uint32),
		postings:       make(map[string][]uint32),
		latestByLib:    make(map[string][]uint32),
		sortByLib:      make(map[string][]uint32),
		seriesEpisodes: make(map[string][]uint32),
		virtualSpans:   make(map[string]containerSpan),
	}
}

func (s *catalogSnapshot) lookupContainerSpan(containerID string) (containerSpan, bool) {
	if containerID == "" {
		return containerSpan{}, false
	}
	if docID, ok := s.idToDoc[containerID]; ok {
		return s.docSpans[docID], true
	}
	span, ok := s.virtualSpans[containerID]
	return span, ok
}

func makeDocMeta(rec ItemRecord) docMeta {
	cloned := cloneItemRecord(rec)
	if cloned.SortFold == "" {
		if cloned.SortName != "" {
			cloned.SortFold = catalogmodel.SortFold(cloned.SortName)
		} else {
			cloned.SortFold = catalogmodel.SortFold(cloned.Name)
		}
	} else {
		cloned.SortFold = catalogmodel.SortFold(cloned.SortFold)
	}
	nameFold := catalogmodel.SortFold(cloned.Name)
	origFold := ""
	if cloned.OriginalTitle != "" {
		origFold = catalogmodel.SortFold(cloned.OriginalTitle)
	}
	typeFold := catalogmodel.SortFold(cloned.Type)
	var genresFold []string
	if len(cloned.Genres) > 0 {
		genresFold = make([]string, len(cloned.Genres))
		for i, g := range cloned.Genres {
			genresFold[i] = catalogmodel.SortFold(g)
		}
	}
	isEp := typeFold == "episode" && !cloned.IsFolder
	return docMeta{
		record:            cloned,
		nameFold:          nameFold,
		origTitleFold:     origFold,
		typeFold:          typeFold,
		genresFold:        genresFold,
		effectiveSeriesID: cloned.SeriesID,
		active:            true,
		isPlayable:        cloned.Playable && !cloned.Hidden,
		isEpisode:         isEp,
	}
}

// resolveEpisodeSeries fills effectiveSeriesID for episodes that omitted
// SeriesID by walking ParentID up to an ancestor Series doc (bounded hops).
func resolveEpisodeSeries(docs []docMeta, idToDoc map[string]uint32, docID uint32) string {
	d := &docs[docID]
	if !d.isEpisode {
		return ""
	}
	if d.record.SeriesID != "" {
		return d.record.SeriesID
	}
	curParent := d.record.ParentID
	for hops := 0; hops < 4 && curParent != ""; hops++ {
		pDocID, ok := idToDoc[curParent]
		if !ok || pDocID == docID {
			break
		}
		p := &docs[pDocID]
		if p.typeFold == "series" {
			return p.record.ID
		}
		if p.record.SeriesID != "" {
			return p.record.SeriesID
		}
		if p.record.ParentID == curParent {
			break
		}
		curParent = p.record.ParentID
	}
	return ""
}

// Rebuild replaces the entire catalog snapshot atomically from items at epoch.
// Duplicate IDs keep their last occurrence; records with an empty ID are skipped.
func (e *Engine) Rebuild(items []ItemRecord, epoch uint64) {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	gen := e.nextGen.Add(1)
	if len(items) == 0 {
		e.snap.Store(newEmptySnapshot(epoch, gen))
		return
	}

	// Deduplicate by ID preserving last-write-wins order.
	dedupIdx := make(map[string]int, len(items))
	ordered := make([]ItemRecord, 0, len(items))
	for _, item := range items {
		if item.ID == "" {
			continue
		}
		if existing, dup := dedupIdx[item.ID]; dup {
			ordered[existing] = item
		} else {
			dedupIdx[item.ID] = len(ordered)
			ordered = append(ordered, item)
		}
	}

	snap := buildFullSnapshot(ordered, epoch, gen)
	e.snap.Store(snap)
}

func buildFullSnapshot(items []ItemRecord, epoch, gen uint64) *catalogSnapshot {
	n := len(items)
	if n == 0 {
		return newEmptySnapshot(epoch, gen)
	}

	docs := make([]docMeta, n)
	idToDoc := make(map[string]uint32, n)
	for i, rec := range items {
		docID := uint32(i)
		docs[i] = makeDocMeta(rec)
		idToDoc[rec.ID] = docID
	}

	// Resolve effectiveSeriesID now that idToDoc is populated.
	for i := range docs {
		if docs[i].isEpisode && docs[i].effectiveSeriesID == "" {
			docs[i].effectiveSeriesID = resolveEpisodeSeries(docs, idToDoc, uint32(i))
		}
	}

	postings := make(map[string][]uint32, n*4)
	latestAll := make([]uint32, n)
	sortAll := make([]uint32, n)
	latestByLib := make(map[string][]uint32)
	sortByLib := make(map[string][]uint32)
	seriesEpisodes := make(map[string][]uint32)

	var gramScratch []string
	gramSeen := make(map[string]struct{}, 64)

	for i := range docs {
		docID := uint32(i)
		latestAll[i] = docID
		sortAll[i] = docID

		d := &docs[i]
		if d.record.LibraryID != "" {
			latestByLib[d.record.LibraryID] = append(latestByLib[d.record.LibraryID], docID)
			sortByLib[d.record.LibraryID] = append(sortByLib[d.record.LibraryID], docID)
		}
		if d.isEpisode && d.effectiveSeriesID != "" {
			seriesEpisodes[d.effectiveSeriesID] = append(seriesEpisodes[d.effectiveSeriesID], docID)
		}

		// Because docIDs iterate 0..n-1 in strictly ascending order, appending
		// directly produces sorted posting lists with zero per-gram sorting.
		gramScratch = extractDocGramsInto(d.nameFold, d.origTitleFold, gramScratch[:0], gramSeen)
		for _, g := range gramScratch {
			postings[g] = append(postings[g], docID)
		}
	}

	cmpLatest := func(a, b uint32) int { return compareLatestDoc(docs, a, b) }
	cmpSort := func(a, b uint32) int { return compareSortDoc(docs, a, b) }
	cmpEp := func(a, b uint32) int { return compareEpisodeDoc(docs, a, b) }

	slices.SortFunc(latestAll, cmpLatest)
	slices.SortFunc(sortAll, cmpSort)
	for lib, list := range latestByLib {
		slices.SortFunc(list, cmpLatest)
		latestByLib[lib] = list
	}
	for lib, list := range sortByLib {
		slices.SortFunc(list, cmpSort)
		sortByLib[lib] = list
	}
	for sid, list := range seriesEpisodes {
		slices.SortFunc(list, cmpEp)
		seriesEpisodes[sid] = list
	}

	children, docSpans, virtualSpans, dfsPlayable := buildTreeSpans(docs, idToDoc)

	return &catalogSnapshot{
		epoch:          epoch,
		gen:            gen,
		activeDocCount: n,
		docs:           docs,
		idToDoc:        idToDoc,
		postings:       postings,
		latestAll:      latestAll,
		latestByLib:    latestByLib,
		sortAll:        sortAll,
		sortByLib:      sortByLib,
		seriesEpisodes: seriesEpisodes,
		children:       children,
		docSpans:       docSpans,
		virtualSpans:   virtualSpans,
		dfsPlayable:    dfsPlayable,
	}
}

// ApplyCatalogDelta applies incremental deletes and upserts via a copy-on-write
// snapshot swap so concurrent readers never block or observe torn state.
func (e *Engine) ApplyCatalogDelta(delta CatalogDelta) {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	prev := e.snap.Load()
	nextEpoch := prev.epoch
	if delta.Epoch > 0 {
		nextEpoch = delta.Epoch
	}

	if len(delta.Deletes) == 0 && len(delta.Upserts) == 0 {
		if nextEpoch == prev.epoch {
			return
		}
		cloned := *prev
		cloned.epoch = nextEpoch
		e.snap.Store(&cloned)
		return
	}

	// Deduplicate deletes and upserts (deletes applied first, then upserts).
	deleteSet := make(map[string]struct{}, len(delta.Deletes))
	for _, id := range delta.Deletes {
		if id != "" {
			deleteSet[id] = struct{}{}
		}
	}
	upsertByID := make(map[string]ItemRecord, len(delta.Upserts))
	upsertOrder := make([]string, 0, len(delta.Upserts))
	for _, rec := range delta.Upserts {
		if rec.ID == "" {
			continue
		}
		if _, exists := upsertByID[rec.ID]; !exists {
			upsertOrder = append(upsertOrder, rec.ID)
		}
		upsertByID[rec.ID] = rec
		delete(deleteSet, rec.ID)
	}

	gen := e.nextGen.Add(1)

	// If tombstones would exceed 25% of table capacity (above a small floor),
	// or if the previous snapshot was empty, compact via a clean full rebuild.
	projectedTombstones := prev.tombstoneCount + len(deleteSet)
	if len(prev.docs) == 0 || (len(prev.docs)+len(upsertOrder) > 64 && projectedTombstones*4 > len(prev.docs)+len(upsertOrder)) {
		items := make([]ItemRecord, 0, prev.activeDocCount+len(upsertOrder))
		for i := range prev.docs {
			if !prev.docs[i].active {
				continue
			}
			id := prev.docs[i].record.ID
			if _, del := deleteSet[id]; del {
				continue
			}
			if up, ok := upsertByID[id]; ok {
				items = append(items, up)
				delete(upsertByID, id)
				continue
			}
			items = append(items, prev.docs[i].record)
		}
		for _, id := range upsertOrder {
			if up, ok := upsertByID[id]; ok {
				items = append(items, up)
			}
		}
		e.snap.Store(buildFullSnapshot(items, nextEpoch, gen))
		return
	}

	// Incremental copy-on-write update preserving existing docIDs for unchanged items.
	docs := make([]docMeta, len(prev.docs), len(prev.docs)+len(upsertOrder))
	copy(docs, prev.docs)
	idToDoc := maps.Clone(prev.idToDoc)

	postings := maps.Clone(prev.postings)
	ownedGrams := make(map[string]struct{})

	affectedLibs := make(map[string]struct{})
	affectedSeries := make(map[string]struct{})
	removedDocs := make(map[uint32]struct{}, len(deleteSet)+len(upsertOrder))
	addedDocs := make([]uint32, 0, len(upsertOrder))

	activeCount := prev.activeDocCount
	tombstoneCount := prev.tombstoneCount

	var gramScratch []string
	gramSeen := make(map[string]struct{}, 64)

	removeDocFromPostings := func(docID uint32, old docMeta) {
		gramScratch = extractDocGramsInto(old.nameFold, old.origTitleFold, gramScratch[:0], gramSeen)
		for _, g := range gramScratch {
			list, ok := postings[g]
			if !ok {
				continue
			}
			pos, found := slices.BinarySearch(list, docID)
			if !found {
				continue
			}
			if _, owned := ownedGrams[g]; !owned {
				list = slices.Clone(list)
				ownedGrams[g] = struct{}{}
			}
			list = slices.Delete(list, pos, pos+1)
			if len(list) == 0 {
				delete(postings, g)
			} else {
				postings[g] = list
			}
		}
	}

	addDocToPostings := func(docID uint32, cur docMeta) {
		gramScratch = extractDocGramsInto(cur.nameFold, cur.origTitleFold, gramScratch[:0], gramSeen)
		for _, g := range gramScratch {
			list := postings[g]
			pos, found := slices.BinarySearch(list, docID)
			if found {
				continue
			}
			if _, owned := ownedGrams[g]; !owned {
				cloned := make([]uint32, len(list)+1)
				copy(cloned, list[:pos])
				cloned[pos] = docID
				copy(cloned[pos+1:], list[pos:])
				postings[g] = cloned
				ownedGrams[g] = struct{}{}
			} else {
				list = slices.Insert(list, pos, docID)
				postings[g] = list
			}
		}
	}

	// 1. Apply deletes.
	for id := range deleteSet {
		docID, ok := idToDoc[id]
		if !ok {
			continue
		}
		old := docs[docID]
		delete(idToDoc, id)
		docs[docID] = docMeta{} // tombstone
		activeCount--
		tombstoneCount++
		removedDocs[docID] = struct{}{}
		if old.record.LibraryID != "" {
			affectedLibs[old.record.LibraryID] = struct{}{}
		}
		if old.isEpisode && old.effectiveSeriesID != "" {
			affectedSeries[old.effectiveSeriesID] = struct{}{}
		}
		removeDocFromPostings(docID, old)
	}

	// 2. Apply upserts (update existing docID in copied slice, or append new docID).
	updatedDocIDs := make([]uint32, 0, len(upsertOrder))
	for _, id := range upsertOrder {
		rec := upsertByID[id]
		meta := makeDocMeta(rec)
		if docID, exists := idToDoc[id]; exists {
			old := docs[docID]
			removedDocs[docID] = struct{}{}
			if old.record.LibraryID != "" {
				affectedLibs[old.record.LibraryID] = struct{}{}
			}
			if old.isEpisode && old.effectiveSeriesID != "" {
				affectedSeries[old.effectiveSeriesID] = struct{}{}
			}
			removeDocFromPostings(docID, old)
			docs[docID] = meta
			updatedDocIDs = append(updatedDocIDs, docID)
		} else {
			docID := uint32(len(docs))
			docs = append(docs, meta)
			idToDoc[id] = docID
			activeCount++
			updatedDocIDs = append(updatedDocIDs, docID)
		}
	}

	// Resolve effectiveSeriesID and update postings/affected sets for upserts.
	for _, docID := range updatedDocIDs {
		d := &docs[docID]
		if d.isEpisode && d.effectiveSeriesID == "" {
			d.effectiveSeriesID = resolveEpisodeSeries(docs, idToDoc, docID)
		}
		if d.record.LibraryID != "" {
			affectedLibs[d.record.LibraryID] = struct{}{}
		}
		if d.isEpisode && d.effectiveSeriesID != "" {
			affectedSeries[d.effectiveSeriesID] = struct{}{}
		}
		addDocToPostings(docID, *d)
		addedDocs = append(addedDocs, docID)
	}

	cmpLatest := func(a, b uint32) int { return compareLatestDoc(docs, a, b) }
	cmpSort := func(a, b uint32) int { return compareSortDoc(docs, a, b) }
	cmpEp := func(a, b uint32) int { return compareEpisodeDoc(docs, a, b) }

	// 3. Patch global Latest and SortName lists via linear merge (O(N + K log K)).
	addedLatest := slices.Clone(addedDocs)
	slices.SortFunc(addedLatest, cmpLatest)
	latestAll := mergePatchedSorted(prev.latestAll, removedDocs, addedLatest, cmpLatest)

	addedSort := slices.Clone(addedDocs)
	slices.SortFunc(addedSort, cmpSort)
	sortAll := mergePatchedSorted(prev.sortAll, removedDocs, addedSort, cmpSort)

	// 4. Patch per-library Latest and SortName lists only for affected libraries.
	latestByLib := maps.Clone(prev.latestByLib)
	sortByLib := maps.Clone(prev.sortByLib)
	if len(affectedLibs) > 0 {
		addedByLib := make(map[string][]uint32, len(affectedLibs))
		for _, docID := range addedDocs {
			lib := docs[docID].record.LibraryID
			if lib != "" {
				addedByLib[lib] = append(addedByLib[lib], docID)
			}
		}
		for lib := range affectedLibs {
			libAdded := addedByLib[lib]
			libAddedLatest := slices.Clone(libAdded)
			slices.SortFunc(libAddedLatest, cmpLatest)
			nextLatest := mergePatchedSorted(prev.latestByLib[lib], removedDocs, libAddedLatest, cmpLatest)
			if len(nextLatest) == 0 {
				delete(latestByLib, lib)
			} else {
				latestByLib[lib] = nextLatest
			}

			libAddedSort := slices.Clone(libAdded)
			slices.SortFunc(libAddedSort, cmpSort)
			nextSort := mergePatchedSorted(prev.sortByLib[lib], removedDocs, libAddedSort, cmpSort)
			if len(nextSort) == 0 {
				delete(sortByLib, lib)
			} else {
				sortByLib[lib] = nextSort
			}
		}
	}

	// 5. Patch series->episodes chains only for affected series.
	seriesEpisodes := maps.Clone(prev.seriesEpisodes)
	if len(affectedSeries) > 0 {
		addedBySeries := make(map[string][]uint32, len(affectedSeries))
		for _, docID := range addedDocs {
			d := &docs[docID]
			if d.isEpisode && d.effectiveSeriesID != "" {
				addedBySeries[d.effectiveSeriesID] = append(addedBySeries[d.effectiveSeriesID], docID)
			}
		}
		for sid := range affectedSeries {
			sAdded := addedBySeries[sid]
			slices.SortFunc(sAdded, cmpEp)
			nextChain := mergePatchedSorted(prev.seriesEpisodes[sid], removedDocs, sAdded, cmpEp)
			if len(nextChain) == 0 {
				delete(seriesEpisodes, sid)
			} else {
				seriesEpisodes[sid] = nextChain
			}
		}
	}

	// 6. Rebuild O(N) tree spans so UnplayedCounts and ParentID containment remain exact.
	children, docSpans, virtualSpans, dfsPlayable := buildTreeSpans(docs, idToDoc)

	nextSnap := &catalogSnapshot{
		epoch:          nextEpoch,
		gen:            gen,
		activeDocCount: activeCount,
		tombstoneCount: tombstoneCount,
		docs:           docs,
		idToDoc:        idToDoc,
		postings:       postings,
		latestAll:      latestAll,
		latestByLib:    latestByLib,
		sortAll:        sortAll,
		sortByLib:      sortByLib,
		seriesEpisodes: seriesEpisodes,
		children:       children,
		docSpans:       docSpans,
		virtualSpans:   virtualSpans,
		dfsPlayable:    dfsPlayable,
	}
	e.snap.Store(nextSnap)
}

func mergePatchedSorted(prev []uint32, removed map[uint32]struct{}, addedSorted []uint32, cmpFn func(a, b uint32) int) []uint32 {
	out := make([]uint32, 0, len(prev)+len(addedSorted))
	i, j := 0, 0
	for i < len(prev) && j < len(addedSorted) {
		p := prev[i]
		if _, skip := removed[p]; skip {
			i++
			continue
		}
		a := addedSorted[j]
		if cmpFn(p, a) <= 0 {
			out = append(out, p)
			i++
		} else {
			out = append(out, a)
			j++
		}
	}
	for i < len(prev) {
		p := prev[i]
		if _, skip := removed[p]; !skip {
			out = append(out, p)
		}
		i++
	}
	out = append(out, addedSorted[j:]...)
	return out
}

func compareLatestDoc(docs []docMeta, a, b uint32) int {
	da, db := &docs[a].record, &docs[b].record
	if da.CreatedAtUnix != db.CreatedAtUnix {
		if da.CreatedAtUnix > db.CreatedAtUnix {
			return -1
		}
		return 1
	}
	return cmp.Compare(da.ID, db.ID)
}

func compareSortDoc(docs []docMeta, a, b uint32) int {
	da, db := &docs[a].record, &docs[b].record
	if c := cmp.Compare(da.SortFold, db.SortFold); c != 0 {
		return c
	}
	return cmp.Compare(da.ID, db.ID)
}

func compareEpisodeDoc(docs []docMeta, a, b uint32) int {
	da, db := &docs[a].record, &docs[b].record
	if c := cmp.Compare(da.SeasonNumber, db.SeasonNumber); c != 0 {
		return c
	}
	if c := cmp.Compare(da.EpisodeNumber, db.EpisodeNumber); c != 0 {
		return c
	}
	return cmp.Compare(da.ID, db.ID)
}

func effectiveParentID(rec ItemRecord) string {
	if rec.ParentID != "" && rec.ParentID != rec.ID {
		return rec.ParentID
	}
	if rec.SeasonID != "" && rec.SeasonID != rec.ID {
		return rec.SeasonID
	}
	if rec.SeriesID != "" && rec.SeriesID != rec.ID {
		return rec.SeriesID
	}
	if rec.LibraryID != "" && rec.LibraryID != rec.ID {
		return rec.LibraryID
	}
	return ""
}

// buildTreeSpans constructs direct parent->child adjacency and Euler-tour spans
// via an iterative cycle-safe DFS so UnplayedCounts and ParentID filters execute
// without recursion or pointer chasing.
func buildTreeSpans(docs []docMeta, idToDoc map[string]uint32) (
	children [][]uint32,
	docSpans []containerSpan,
	virtualSpans map[string]containerSpan,
	dfsPlayable []uint32,
) {
	n := len(docs)
	children = make([][]uint32, n)
	docSpans = make([]containerSpan, n)
	virtualSpans = make(map[string]containerSpan)
	dfsPlayable = make([]uint32, 0, n)

	virtualChildren := make(map[string][]uint32)
	docRoots := make([]uint32, 0, 64)

	for i := range docs {
		if !docs[i].active {
			continue
		}
		docID := uint32(i)
		pid := effectiveParentID(docs[i].record)
		if pid == "" {
			docRoots = append(docRoots, docID)
			continue
		}
		if pDoc, ok := idToDoc[pid]; ok && pDoc != docID {
			children[pDoc] = append(children[pDoc], docID)
		} else {
			virtualChildren[pid] = append(virtualChildren[pid], docID)
		}
	}

	type dfsFrame struct {
		doc      uint32
		entering bool
	}

	visited := make([]bool, n)
	stack := make([]dfsFrame, 0, 64)
	var timer uint32

	walkDoc := func(root uint32) {
		stack = append(stack[:0], dfsFrame{doc: root, entering: true})
		for len(stack) > 0 {
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if f.entering {
				if visited[f.doc] {
					continue
				}
				visited[f.doc] = true
				timer++
				docSpans[f.doc].tin = timer
				if docs[f.doc].isPlayable {
					dfsPlayable = append(dfsPlayable, f.doc)
				}
				docSpans[f.doc].playStart = uint32(len(dfsPlayable))
				stack = append(stack, dfsFrame{doc: f.doc, entering: false})
				kids := children[f.doc]
				for i := len(kids) - 1; i >= 0; i-- {
					if !visited[kids[i]] {
						stack = append(stack, dfsFrame{doc: kids[i], entering: true})
					}
				}
			} else {
				docSpans[f.doc].playEnd = uint32(len(dfsPlayable))
				docSpans[f.doc].tout = timer
			}
		}
	}

	// Deterministic traversal of virtual roots (e.g. LibraryIDs not stored as docs).
	virtualKeys := make([]string, 0, len(virtualChildren))
	for k := range virtualChildren {
		virtualKeys = append(virtualKeys, k)
	}
	slices.Sort(virtualKeys)

	for _, vID := range virtualKeys {
		timer++
		vTin := timer
		vPlayStart := uint32(len(dfsPlayable))
		for _, child := range virtualChildren[vID] {
			if !visited[child] {
				walkDoc(child)
			}
		}
		virtualSpans[vID] = containerSpan{
			tin:       vTin,
			tout:      timer,
			playStart: vPlayStart,
			playEnd:   uint32(len(dfsPlayable)),
		}
	}

	for _, r := range docRoots {
		if !visited[r] {
			walkDoc(r)
		}
	}

	// Visit any remaining active nodes trapped in a corrupt parent cycle.
	for i := range docs {
		if docs[i].active && !visited[i] {
			walkDoc(uint32(i))
		}
	}

	return children, docSpans, virtualSpans, dfsPlayable
}

// extractDocGramsInto appends all unique 2-rune bigrams and 3-rune trigrams
// from folded Name and OriginalTitle into dst, avoiding heap allocations for
// individual gram substrings.
func extractDocGramsInto(nameFold, origTitleFold string, dst []string, seen map[string]struct{}) []string {
	clear(seen)
	dst = appendFieldGrams(nameFold, dst, seen)
	if origTitleFold != "" && origTitleFold != nameFold {
		dst = appendFieldGrams(origTitleFold, dst, seen)
	}
	return dst
}

func appendFieldGrams(folded string, dst []string, seen map[string]struct{}) []string {
	if len(folded) < 2 {
		return dst
	}
	// Fast path for pure ASCII: each byte is one rune.
	ascii := true
	for i := 0; i < len(folded); i++ {
		if folded[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		for i := 0; i+2 <= len(folded); i++ {
			g := folded[i : i+2]
			if _, dup := seen[g]; !dup {
				seen[g] = struct{}{}
				dst = append(dst, g)
			}
		}
		for i := 0; i+3 <= len(folded); i++ {
			g := folded[i : i+3]
			if _, dup := seen[g]; !dup {
				seen[g] = struct{}{}
				dst = append(dst, g)
			}
		}
		return dst
	}

	// UTF-8 path (CJK + accented Latin): track rune byte boundaries on stack when small.
	var offsetBuf [64]int
	offsets := offsetBuf[:0]
	for idx := range folded {
		offsets = append(offsets, idx)
	}
	offsets = append(offsets, len(folded))
	runeCount := len(offsets) - 1
	if runeCount < 2 {
		return dst
	}
	for i := 0; i+2 <= runeCount; i++ {
		g := folded[offsets[i]:offsets[i+2]]
		if _, dup := seen[g]; !dup {
			seen[g] = struct{}{}
			dst = append(dst, g)
		}
	}
	for i := 0; i+3 <= runeCount; i++ {
		g := folded[offsets[i]:offsets[i+3]]
		if _, dup := seen[g]; !dup {
			seen[g] = struct{}{}
			dst = append(dst, g)
		}
	}
	return dst
}

// extractQueryGrams derives posting lookup keys from whitespace-separated
// tokens while honoring catalogmodel.SearchGrams's 1:1 Unicode safety rules.
func extractQueryGrams(rawTokens, foldedTokens []string) []string {
	var grams []string
	var seen map[string]struct{}

	addGram := func(g string) {
		if seen == nil {
			seen = make(map[string]struct{}, 16)
		}
		if _, dup := seen[g]; dup {
			return
		}
		seen[g] = struct{}{}
		grams = append(grams, g)
	}

	for ti, rawTok := range rawTokens {
		// Honor catalogmodel.SearchGrams safety on the pre-folded token so
		// locale-sensitive runes (e.g. 'İ', 'K', 'ß') fall back cleanly to scan.
		bigrams := catalogmodel.SearchGrams(rawTok)
		if len(bigrams) == 0 {
			continue
		}
		tok := foldedTokens[ti]
		var offsetBuf [64]int
		offsets := offsetBuf[:0]
		for idx := range tok {
			offsets = append(offsets, idx)
		}
		offsets = append(offsets, len(tok))
		runeCount := len(offsets) - 1
		if runeCount == 2 {
			addGram(bigrams[0])
			continue
		}
		// Use higher-selectivity 3-rune trigrams for 3+ rune tokens, capped per token.
		emitted := 0
		for i := 0; i+3 <= runeCount && emitted < catalogmodel.MaxSearchGrams; i++ {
			addGram(tok[offsets[i]:offsets[i+3]])
			emitted++
		}
	}
	return grams
}

// intersectPostings intersects sorted ascending uint32 posting lists using
// shortest-first ordering and galloping search. Callers must not mutate the
// returned slice when len(lists) == 1.
func intersectPostings(lists [][]uint32) []uint32 {
	switch len(lists) {
	case 0:
		return nil
	case 1:
		return lists[0]
	}

	ordered := lists
	if len(lists) > 2 {
		ordered = slices.Clone(lists)
		slices.SortFunc(ordered, func(a, b []uint32) int {
			return cmp.Compare(len(a), len(b))
		})
	} else if len(lists[0]) > len(lists[1]) {
		ordered = [][]uint32{lists[1], lists[0]}
	}

	if len(ordered[0]) == 0 {
		return nil
	}

	cur := intersectTwoGallop(ordered[0], ordered[1], make([]uint32, 0, len(ordered[0])))
	if len(cur) == 0 || len(ordered) == 2 {
		return cur
	}

	scratch := make([]uint32, 0, len(cur))
	for _, next := range ordered[2:] {
		if len(cur) == 0 {
			return nil
		}
		if len(cur) <= len(next) {
			scratch = intersectTwoGallop(cur, next, scratch[:0])
		} else {
			scratch = intersectTwoGallop(next, cur, scratch[:0])
		}
		cur, scratch = scratch, cur
	}
	return cur
}

func intersectTwoGallop(small, large, dst []uint32) []uint32 {
	dst = dst[:0]
	if len(small) == 0 || len(large) == 0 {
		return dst
	}
	j := 0
	n := len(large)
	for _, target := range small {
		if j >= n {
			break
		}
		if large[j] > target {
			continue
		}
		if large[j] == target {
			dst = append(dst, target)
			j++
			continue
		}
		step := 1
		lo := j
		hi := j + step
		for hi < n && large[hi] < target {
			lo = hi
			step <<= 1
			hi = j + step
		}
		if hi >= n {
			hi = n - 1
		}
		left, right := lo+1, hi
		for left < right {
			mid := int(uint(left+right) >> 1)
			if large[mid] < target {
				left = mid + 1
			} else {
				right = mid
			}
		}
		j = left
		if j < n && large[j] == target {
			dst = append(dst, target)
			j++
		}
	}
	return dst
}

// --- Per-User Bounded Clock State Store & Immutable User Projections ---

type seriesActivity struct {
	seriesID         string
	lastActivityUnix int64
	maxPlayedIdx     int
	partialStartIdx  int
}

type resumeRef struct {
	docID                 uint32
	itemID                string
	playbackPositionTicks int64
	playCount             int
	lastPlayedUnix        int64
	favorite              bool
}

// userProjection is an immutable, snapshot-aligned view of one user's playback state.
type userProjection struct {
	snapGen       uint64
	userRev       uint64
	played        docBitset
	playedCount   int
	watchedSeries []seriesActivity
	watchedByID   map[string]int
	resumeItems   []resumeRef
}

type userEntry struct {
	mu     sync.Mutex
	states map[string]UserItemState
	rev    atomic.Uint64
	proj   atomic.Pointer[userProjection]
}

type userSlot struct {
	userID   string
	entry    *userEntry
	occupied bool
}

// userStateStore is a bounded Clock (second-chance) cache of per-user playback
// state. Steady-state reads take only an RLock and avoid mutating cache lines
// once the visited bit is set.
type userStateStore struct {
	limit   int
	mu      sync.RWMutex
	index   map[string]int
	slots   []userSlot
	visited []uint32
	free    []int
	hand    int
}

func newUserStateStore(limit int) *userStateStore {
	if limit <= 0 {
		limit = DefaultMaxTrackedUsers
	}
	initCap := min(limit, 64)
	return &userStateStore{
		limit:   limit,
		index:   make(map[string]int, initCap),
		slots:   make([]userSlot, 0, initCap),
		visited: make([]uint32, 0, initCap),
	}
}

func (s *userStateStore) get(userID string) *userEntry {
	if userID == "" {
		return nil
	}
	s.mu.RLock()
	idx, ok := s.index[userID]
	if !ok {
		s.mu.RUnlock()
		return nil
	}
	entry := s.slots[idx].entry
	if atomic.LoadUint32(&s.visited[idx]) == 0 {
		atomic.StoreUint32(&s.visited[idx], 1)
	}
	s.mu.RUnlock()
	return entry
}

func (s *userStateStore) getOrCreate(userID string) *userEntry {
	s.mu.RLock()
	if idx, ok := s.index[userID]; ok {
		entry := s.slots[idx].entry
		if atomic.LoadUint32(&s.visited[idx]) == 0 {
			atomic.StoreUint32(&s.visited[idx], 1)
		}
		s.mu.RUnlock()
		return entry
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	if idx, ok := s.index[userID]; ok {
		s.visited[idx] = 1
		return s.slots[idx].entry
	}

	entry := &userEntry{
		states: make(map[string]UserItemState),
	}

	var idx int
	if n := len(s.free); n > 0 {
		idx = s.free[n-1]
		s.free = s.free[:n-1]
		s.slots[idx] = userSlot{userID: userID, entry: entry, occupied: true}
		s.visited[idx] = 0
	} else if len(s.slots) < s.limit {
		idx = len(s.slots)
		s.slots = append(s.slots, userSlot{userID: userID, entry: entry, occupied: true})
		s.visited = append(s.visited, 0)
	} else {
		if s.hand >= len(s.slots) {
			s.hand = 0
		}
		for {
			if s.visited[s.hand] == 0 {
				idx = s.hand
				s.hand++
				if s.hand >= len(s.slots) {
					s.hand = 0
				}
				if s.slots[idx].occupied {
					delete(s.index, s.slots[idx].userID)
				}
				s.slots[idx] = userSlot{userID: userID, entry: entry, occupied: true}
				s.visited[idx] = 0
				break
			}
			s.visited[s.hand] = 0
			s.hand++
			if s.hand >= len(s.slots) {
				s.hand = 0
			}
		}
	}
	s.index[userID] = idx
	return entry
}

func (s *userStateStore) remove(userID string) {
	if userID == "" {
		return
	}
	s.mu.Lock()
	if idx, ok := s.index[userID]; ok {
		delete(s.index, userID)
		s.slots[idx] = userSlot{}
		s.visited[idx] = 0
		s.free = append(s.free, idx)
	}
	s.mu.Unlock()
}

func (s *userStateStore) len() int {
	s.mu.RLock()
	n := len(s.index)
	s.mu.RUnlock()
	return n
}

// SeedUser replaces all tracked playback state for userID. If userID is empty,
// the call is a no-op.
func (e *Engine) SeedUser(userID string, states []UserItemState) {
	if userID == "" {
		return
	}
	entry := e.users.getOrCreate(userID)
	nextStates := make(map[string]UserItemState, len(states))
	for _, st := range states {
		if st.ItemID == "" || st.isEmpty() {
			continue
		}
		nextStates[st.ItemID] = st
	}
	entry.mu.Lock()
	entry.states = nextStates
	entry.rev.Add(1)
	entry.proj.Store(nil)
	entry.mu.Unlock()
}

// ApplyUserDataDelta merges incremental playback state changes for delta.UserID.
func (e *Engine) ApplyUserDataDelta(delta UserDataDelta) {
	if delta.UserID == "" || len(delta.Changes) == 0 {
		return
	}
	entry := e.users.getOrCreate(delta.UserID)
	entry.mu.Lock()
	if entry.states == nil {
		entry.states = make(map[string]UserItemState, len(delta.Changes))
	}
	for _, st := range delta.Changes {
		if st.ItemID == "" {
			continue
		}
		if st.isEmpty() {
			delete(entry.states, st.ItemID)
		} else {
			entry.states[st.ItemID] = st
		}
	}
	entry.rev.Add(1)
	entry.proj.Store(nil)
	entry.mu.Unlock()
}

// EvictUser removes userID from the in-memory user state store.
func (e *Engine) EvictUser(userID string) {
	e.users.remove(userID)
}

// HasTrackedUser reports whether userID currently resides in the bounded user cache.
func (e *Engine) HasTrackedUser(userID string) bool {
	if userID == "" {
		return false
	}
	e.users.mu.RLock()
	_, ok := e.users.index[userID]
	e.users.mu.RUnlock()
	return ok
}

func (e *Engine) loadUserProjection(userID string, snap *catalogSnapshot) *userProjection {
	entry := e.users.get(userID)
	if entry == nil {
		return nil
	}
	rev := entry.rev.Load()
	if proj := entry.proj.Load(); proj != nil && proj.snapGen == snap.gen && proj.userRev == rev {
		return proj
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()

	rev = entry.rev.Load()
	if proj := entry.proj.Load(); proj != nil && proj.snapGen == snap.gen && proj.userRev == rev {
		return proj
	}

	proj := buildUserProjection(entry.states, snap, rev)
	if cur := entry.proj.Load(); cur == nil || snap.gen >= cur.snapGen {
		entry.proj.Store(proj)
	}
	return proj
}

func buildUserProjection(states map[string]UserItemState, snap *catalogSnapshot, userRev uint64) *userProjection {
	proj := &userProjection{
		snapGen: snap.gen,
		userRev: userRev,
	}
	if len(states) == 0 || len(snap.docs) == 0 {
		return proj
	}

	proj.played = newDocBitset(len(snap.docs))
	var touchedSeries map[string]struct{}

	for itemID, st := range states {
		docID, ok := snap.idToDoc[itemID]
		if !ok {
			continue
		}
		d := &snap.docs[docID]
		if st.Played {
			proj.played.Set(docID)
		}
		if !st.Played && st.PlaybackPositionTicks > 0 && !d.record.IsFolder {
			proj.resumeItems = append(proj.resumeItems, resumeRef{
				docID:                 docID,
				itemID:                itemID,
				playbackPositionTicks: st.PlaybackPositionTicks,
				playCount:             st.PlayCount,
				lastPlayedUnix:        st.LastPlayedUnix,
				favorite:              st.Favorite,
			})
		}
		if st.hasWatchHistory() && d.isEpisode && d.effectiveSeriesID != "" {
			if touchedSeries == nil {
				touchedSeries = make(map[string]struct{}, 8)
			}
			touchedSeries[d.effectiveSeriesID] = struct{}{}
		}
	}

	proj.playedCount = proj.played.Count()

	if len(proj.resumeItems) > 1 {
		slices.SortFunc(proj.resumeItems, func(a, b resumeRef) int {
			if a.lastPlayedUnix != b.lastPlayedUnix {
				if a.lastPlayedUnix > b.lastPlayedUnix {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.itemID, b.itemID)
		})
	}

	if len(touchedSeries) > 0 {
		proj.watchedSeries = make([]seriesActivity, 0, len(touchedSeries))
		for sid := range touchedSeries {
			epList := snap.seriesEpisodes[sid]
			if len(epList) == 0 {
				continue
			}
			act := seriesActivity{
				seriesID:        sid,
				maxPlayedIdx:    -1,
				partialStartIdx: -1,
			}
			bestPartialActivity := int64(-1)
			hasHistory := false
			for idx, epDocID := range epList {
				st, ok := states[snap.docs[epDocID].record.ID]
				if !ok || !st.hasWatchHistory() {
					continue
				}
				hasHistory = true
				if st.LastPlayedUnix > act.lastActivityUnix {
					act.lastActivityUnix = st.LastPlayedUnix
				}
				if st.Played {
					act.maxPlayedIdx = idx
				} else if st.PlaybackPositionTicks > 0 {
					if act.partialStartIdx == -1 || st.LastPlayedUnix > bestPartialActivity {
						act.partialStartIdx = idx
						bestPartialActivity = st.LastPlayedUnix
					}
				}
			}
			if hasHistory {
				proj.watchedSeries = append(proj.watchedSeries, act)
			}
		}

		if len(proj.watchedSeries) > 1 {
			slices.SortFunc(proj.watchedSeries, func(a, b seriesActivity) int {
				if a.lastActivityUnix != b.lastActivityUnix {
					if a.lastActivityUnix > b.lastActivityUnix {
						return -1
					}
					return 1
				}
				sa := seriesSortKey(snap, a.seriesID)
				sb := seriesSortKey(snap, b.seriesID)
				if c := cmp.Compare(sa, sb); c != 0 {
					return c
				}
				return cmp.Compare(a.seriesID, b.seriesID)
			})
		}

		proj.watchedByID = make(map[string]int, len(proj.watchedSeries))
		for i, act := range proj.watchedSeries {
			proj.watchedByID[act.seriesID] = i
		}
	}

	return proj
}

func seriesSortKey(snap *catalogSnapshot, seriesID string) string {
	if docID, ok := snap.idToDoc[seriesID]; ok {
		return snap.docs[docID].record.SortFold
	}
	return seriesID
}

// GetItem returns a cloned snapshot copy of a single item by ID.
func (e *Engine) GetItem(id string) (ItemRecord, bool) {
	if id == "" {
		return ItemRecord{}, false
	}
	snap := e.snap.Load()
	docID, ok := snap.idToDoc[id]
	if !ok {
		return ItemRecord{}, false
	}
	return cloneItemRecord(snap.docs[docID].record), true
}

// Stats returns current occupancy, trigram count, tracked user count, and epoch.
func (e *Engine) Stats() EngineStats {
	snap := e.snap.Load()
	return EngineStats{
		DocCount:     snap.activeDocCount,
		TrigramCount: len(snap.postings),
		TrackedUsers: e.users.len(),
		CatalogEpoch: snap.epoch,
	}
}
