package search

import (
	"cmp"
	"math"
	"slices"
	"strings"
)

const (
	bm25K1 = 1.2
	bm25B  = 0.75

	boostTitlePrefix    = 5.0
	boostTitle          = 3.0
	boostTitleCJK       = 3.0
	boostMultiWordTitle = 2.5
	boostOriginalTitle  = 2.0
	boostMultiWordOrig  = 1.8
	boostExtraCJK       = 1.5
	boostSearchExtra    = 1.0

	// Tombstone compaction thresholds balance O(1) incremental deletes/upserts
	// against bounded memory and exact posting-list lengths.
	compactMinTombstones      = 256
	compactMaxTombstones      = 2048
	compactBatchTombstones    = 64
	compactDirtyAllTombstones = 1024
	compactMaxDeadSlots       = 32768
	compactShrinkMinCap       = 64
)

type freqPosting struct {
	docID uint32
	tf    uint16
}

type termFreq struct {
	term string
	tf   uint16
}

// tokenizedDoc holds pre-tokenized fields computed outside any index lock.
type tokenizedDoc struct {
	itemID         int64
	libraryID      int64
	kind           string
	parentalRating int16
	tags           []string

	titleFolded      string
	origFolded       string
	extraOtherFolded string

	titleLen uint16
	origLen  uint16
	extraLen uint16

	titleTerms  []termFreq
	origTerms   []termFreq
	extraTerms  []termFreq
	titlePrefix []string
	titleCJK    []string
	extraCJK    []string
}

type docRecord struct {
	itemID           int64
	libraryID        int64
	kind             string
	parentalRating   int16
	alive            bool
	titleLen         uint16
	origLen          uint16
	extraLen         uint16
	tags             []string
	titleFolded      string
	origFolded       string
	extraOtherFolded string
}

// toDocument reconstructs a Document whose re-tokenization produces an
// identical index entry without duplicating tags inside extraOtherFolded.
func (rec *docRecord) toDocument() Document {
	d := Document{
		ItemID:         rec.itemID,
		LibraryID:      rec.libraryID,
		Kind:           rec.kind,
		Title:          rec.titleFolded,
		OriginalTitle:  rec.origFolded,
		ParentalRating: rec.parentalRating,
		Tags:           rec.tags,
	}
	if rec.extraOtherFolded != "" {
		d.EntityNames = []string{rec.extraOtherFolded}
	}
	return d
}

// extractLiveDocuments copies live docRecords into Documents for off-lock
// snapshot serialization. Caller must hold Client.indexMu.RLock().
func (idx *memIndex) extractLiveDocuments() []Document {
	if idx == nil || idx.docCount == 0 {
		return nil
	}
	docs := make([]Document, 0, idx.docCount)
	for i := range idx.docs {
		if idx.docs[i].alive {
			docs = append(docs, idx.docs[i].toDocument())
		}
	}
	return docs
}

type memIndex struct {
	docs      []docRecord
	itemToDoc map[int64]uint32
	docCount  int

	// Tombstoned doc slots are skipped during search (!rec.alive) until
	// selective or densifying compaction filters them out. Live writes always
	// allocate strictly monotonically increasing docIDs so 100% of posting
	// inserts hit the O(1) append fast path; dead holes are reclaimed by
	// off-lock copy-on-write densifying compaction.
	tombstoneBits   []uint64
	tombstonedSlots []uint32
	dirtyAll        bool
	dirtyTitle      map[string]struct{}
	dirtyOrig       map[string]struct{}
	dirtyExtra      map[string]struct{}
	dirtyPrefix     map[string]struct{}
	dirtyTitleCJK   map[string]struct{}
	dirtyExtraCJK   map[string]struct{}

	titlePostings       map[string][]freqPosting
	origTitlePostings   map[string][]freqPosting
	extraPostings       map[string][]freqPosting
	titlePrefixPostings map[string][]uint32
	titleCJKPostings    map[string][]uint32
	extraCJKPostings    map[string][]uint32

	titleTokenTotal uint64
	titleDocCount   int
	origTokenTotal  uint64
	origDocCount    int
	extraTokenTotal uint64
	extraDocCount   int
}

func newMemIndex(docHint int) *memIndex {
	if docHint < 0 {
		docHint = 0
	}
	return &memIndex{
		docs:                make([]docRecord, 0, docHint),
		itemToDoc:           make(map[int64]uint32, docHint),
		titlePostings:       make(map[string][]freqPosting, docHint),
		origTitlePostings:   make(map[string][]freqPosting, docHint/4),
		extraPostings:       make(map[string][]freqPosting, docHint),
		titlePrefixPostings: make(map[string][]uint32, docHint*2),
		titleCJKPostings:    make(map[string][]uint32, docHint/2),
		extraCJKPostings:    make(map[string][]uint32, docHint/2),
	}
}

func countTermFreqs(tokens []string) ([]termFreq, uint16) {
	if len(tokens) == 0 {
		return nil, 0
	}
	dl := uint16(min(len(tokens), math.MaxUint16))
	if len(tokens) == 1 {
		return []termFreq{{term: tokens[0], tf: 1}}, 1
	}
	counts := make(map[string]uint16, len(tokens))
	order := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if prev, ok := counts[tok]; ok {
			if prev < math.MaxUint16 {
				counts[tok] = prev + 1
			}
		} else {
			counts[tok] = 1
			order = append(order, tok)
		}
	}
	out := make([]termFreq, len(order))
	for i, tok := range order {
		out[i] = termFreq{term: tok, tf: counts[tok]}
	}
	return out, dl
}

func tokenizeDocument(d Document) tokenizedDoc {
	td := tokenizedDoc{
		itemID:         d.ItemID,
		libraryID:      d.LibraryID,
		kind:           strings.ToLower(strings.TrimSpace(d.Kind)),
		parentalRating: d.ParentalRating,
		titleFolded:    foldText(d.Title),
		origFolded:     foldText(d.OriginalTitle),
	}

	var extraOtherBuilder strings.Builder
	appendExtraOther := func(s string) {
		if s == "" {
			return
		}
		if extraOtherBuilder.Len() > 0 {
			extraOtherBuilder.WriteByte(' ')
		}
		extraOtherBuilder.WriteString(s)
	}
	for _, g := range d.Genres {
		appendExtraOther(foldText(g))
	}
	if len(d.Tags) > 0 {
		td.tags = make([]string, 0, len(d.Tags))
		for _, t := range d.Tags {
			if norm := foldText(t); norm != "" {
				td.tags = append(td.tags, norm)
			}
		}
	}
	for _, name := range d.EntityNames {
		appendExtraOther(foldText(name))
	}
	td.extraOtherFolded = extraOtherBuilder.String()

	td.titleTerms, td.titleLen = countTermFreqs(extractFoldTokensFolded(td.titleFolded))
	td.origTerms, td.origLen = countTermFreqs(extractFoldTokensFolded(td.origFolded))

	var extraTokens []string
	if td.extraOtherFolded != "" {
		extraTokens = extractFoldTokensFolded(td.extraOtherFolded)
	}
	for _, tag := range td.tags {
		extraTokens = append(extraTokens, extractFoldTokensFolded(tag)...)
	}
	td.extraTerms, td.extraLen = countTermFreqs(extraTokens)

	// Title prefixes combine title and original_title, deduplicated per doc.
	if td.origFolded == "" || td.origFolded == td.titleFolded {
		td.titlePrefix = extractEdgePrefixesFolded(td.titleFolded)
	} else {
		p1 := extractEdgePrefixesFolded(td.titleFolded)
		p2 := extractEdgePrefixesFolded(td.origFolded)
		seen := make(map[string]struct{}, len(p1)+len(p2))
		td.titlePrefix = make([]string, 0, len(p1)+len(p2))
		td.titlePrefix = appendUniqueStrings(td.titlePrefix, seen, p1)
		td.titlePrefix = appendUniqueStrings(td.titlePrefix, seen, p2)
	}

	// Title CJK bigrams combine title and original_title, deduplicated per doc.
	c1 := extractCJKBigramsFolded(td.titleFolded)
	c2 := extractCJKBigramsFolded(td.origFolded)
	if len(c1) > 0 || len(c2) > 0 {
		seen := make(map[string]struct{}, len(c1)+len(c2))
		td.titleCJK = make([]string, 0, len(c1)+len(c2))
		td.titleCJK = appendUniqueStrings(td.titleCJK, seen, c1)
		td.titleCJK = appendUniqueStrings(td.titleCJK, seen, c2)
	}

	var ec []string
	if td.extraOtherFolded != "" {
		ec = extractCJKBigramsFolded(td.extraOtherFolded)
	}
	for _, tag := range td.tags {
		if tbg := extractCJKBigramsFolded(tag); len(tbg) > 0 {
			ec = append(ec, tbg...)
		}
	}
	if len(ec) > 0 {
		seen := make(map[string]struct{}, len(ec))
		td.extraCJK = make([]string, 0, len(ec))
		td.extraCJK = appendUniqueStrings(td.extraCJK, seen, ec)
	}

	return td
}

func insertFreqPosting(m map[string][]freqPosting, term string, docID uint32, tf uint16) {
	list := m[term]
	n := len(list)
	if n == 0 || list[n-1].docID < docID {
		m[term] = append(list, freqPosting{docID: docID, tf: tf})
		return
	}
	idx, found := slices.BinarySearchFunc(list, docID, func(p freqPosting, target uint32) int {
		return cmp.Compare(p.docID, target)
	})
	if found {
		list[idx].tf = tf
		return
	}
	list = append(list, freqPosting{})
	copy(list[idx+1:], list[idx:])
	list[idx] = freqPosting{docID: docID, tf: tf}
	m[term] = list
}

func insertBasicPosting(m map[string][]uint32, term string, docID uint32) {
	list := m[term]
	n := len(list)
	if n == 0 || list[n-1] < docID {
		m[term] = append(list, docID)
		return
	}
	idx, found := slices.BinarySearch(list, docID)
	if found {
		return
	}
	list = append(list, 0)
	copy(list[idx+1:], list[idx:])
	list[idx] = docID
	m[term] = list
}

func (idx *memIndex) setTombstone(docID uint32) {
	word := int(docID >> 6)
	if word >= len(idx.tombstoneBits) {
		grown := make([]uint64, word+1)
		copy(grown, idx.tombstoneBits)
		idx.tombstoneBits = grown
	}
	idx.tombstoneBits[word] |= uint64(1) << (docID & 63)
}

func (idx *memIndex) isTombstoned(docID uint32) bool {
	word := int(docID >> 6)
	return word < len(idx.tombstoneBits) && (idx.tombstoneBits[word]&(uint64(1)<<(docID&63))) != 0
}

func (idx *memIndex) clearDirtySets() {
	clear(idx.dirtyTitle)
	clear(idx.dirtyOrig)
	clear(idx.dirtyExtra)
	clear(idx.dirtyPrefix)
	clear(idx.dirtyTitleCJK)
	clear(idx.dirtyExtraCJK)
}

func (idx *memIndex) resetEmpty() {
	idx.docs = nil
	clear(idx.itemToDoc)
	idx.docCount = 0
	idx.tombstoneBits = nil
	idx.tombstonedSlots = nil
	idx.dirtyAll = false
	idx.dirtyTitle = nil
	idx.dirtyOrig = nil
	idx.dirtyExtra = nil
	idx.dirtyPrefix = nil
	idx.dirtyTitleCJK = nil
	idx.dirtyExtraCJK = nil
	idx.titlePostings = make(map[string][]freqPosting)
	idx.origTitlePostings = make(map[string][]freqPosting)
	idx.extraPostings = make(map[string][]freqPosting)
	idx.titlePrefixPostings = make(map[string][]uint32)
	idx.titleCJKPostings = make(map[string][]uint32)
	idx.extraCJKPostings = make(map[string][]uint32)
	idx.titleTokenTotal = 0
	idx.titleDocCount = 0
	idx.origTokenTotal = 0
	idx.origDocCount = 0
	idx.extraTokenTotal = 0
	idx.extraDocCount = 0
}

func (idx *memIndex) allocSlot() uint32 {
	id := uint32(len(idx.docs))
	idx.docs = append(idx.docs, docRecord{})
	return id
}

func (idx *memIndex) deadSlots() int {
	return len(idx.docs) - idx.docCount
}

func (idx *memIndex) needsDensify() bool {
	if idx.docCount == 0 {
		return false
	}
	dead := idx.deadSlots()
	if dead <= 0 {
		return false
	}
	return idx.dirtyAll ||
		dead >= compactMaxDeadSlots ||
		(dead >= compactMinTombstones && dead*4 >= len(idx.docs)) ||
		len(idx.docs) >= math.MaxUint32/2
}

func (idx *memIndex) deleteItemID(itemID int64) bool {
	if itemID <= 0 {
		return false
	}
	docID, ok := idx.itemToDoc[itemID]
	if !ok {
		return false
	}
	idx.markTombstone(docID, true)
	return true
}

func (idx *memIndex) deleteLibrary(libraryID int64) int {
	if libraryID <= 0 || idx.docCount == 0 {
		return 0
	}
	var matched []uint32
	for i := range idx.docs {
		if idx.docs[i].alive && idx.docs[i].libraryID == libraryID {
			matched = append(matched, uint32(i))
		}
	}
	if len(matched) == 0 {
		return 0
	}
	if len(matched) == idx.docCount {
		idx.resetEmpty()
		return len(matched)
	}
	trackDirty := !idx.dirtyAll && len(matched) <= compactMinTombstones && len(matched)*8 < len(idx.docs)
	if !trackDirty {
		idx.dirtyAll = true
		idx.clearDirtySets()
	}
	for _, docID := range matched {
		idx.markTombstone(docID, trackDirty)
	}
	return len(matched)
}

func addDirtyTerms(dst *map[string]struct{}, terms []string) {
	if len(terms) == 0 {
		return
	}
	m := *dst
	if m == nil {
		m = make(map[string]struct{}, len(terms)*2)
		*dst = m
	}
	for _, t := range terms {
		m[t] = struct{}{}
	}
}

func (idx *memIndex) markTombstone(docID uint32, trackDirty bool) {
	rec := &idx.docs[docID]
	if !rec.alive {
		return
	}
	delete(idx.itemToDoc, rec.itemID)
	idx.docCount--
	if rec.titleLen > 0 {
		idx.titleTokenTotal -= uint64(rec.titleLen)
		idx.titleDocCount--
	}
	if rec.origLen > 0 {
		idx.origTokenTotal -= uint64(rec.origLen)
		idx.origDocCount--
	}
	if rec.extraLen > 0 {
		idx.extraTokenTotal -= uint64(rec.extraLen)
		idx.extraDocCount--
	}

	idx.setTombstone(docID)
	idx.tombstonedSlots = append(idx.tombstonedSlots, docID)

	if !idx.dirtyAll {
		if !trackDirty || len(idx.tombstonedSlots) >= compactDirtyAllTombstones || (len(idx.docs) > 0 && len(idx.tombstonedSlots)*4 >= len(idx.docs)) {
			idx.dirtyAll = true
			idx.clearDirtySets()
		} else {
			if rec.titleLen > 0 {
				addDirtyTerms(&idx.dirtyTitle, extractFoldTokensFolded(rec.titleFolded))
			}
			if rec.origLen > 0 {
				addDirtyTerms(&idx.dirtyOrig, extractFoldTokensFolded(rec.origFolded))
			}
			if rec.extraLen > 0 {
				if rec.extraOtherFolded != "" {
					addDirtyTerms(&idx.dirtyExtra, extractFoldTokensFolded(rec.extraOtherFolded))
				}
				for _, tag := range rec.tags {
					addDirtyTerms(&idx.dirtyExtra, extractFoldTokensFolded(tag))
				}
			}
			addDirtyTerms(&idx.dirtyPrefix, extractEdgePrefixesFolded(rec.titleFolded))
			if rec.origFolded != "" && rec.origFolded != rec.titleFolded {
				addDirtyTerms(&idx.dirtyPrefix, extractEdgePrefixesFolded(rec.origFolded))
			}
			addDirtyTerms(&idx.dirtyTitleCJK, extractCJKBigramsFolded(rec.titleFolded))
			addDirtyTerms(&idx.dirtyTitleCJK, extractCJKBigramsFolded(rec.origFolded))
			if rec.extraOtherFolded != "" {
				addDirtyTerms(&idx.dirtyExtraCJK, extractCJKBigramsFolded(rec.extraOtherFolded))
			}
			for _, tag := range rec.tags {
				addDirtyTerms(&idx.dirtyExtraCJK, extractCJKBigramsFolded(tag))
			}
		}
	}

	*rec = docRecord{}
}

func (idx *memIndex) compactFreqList(m map[string][]freqPosting, term string) {
	list := m[term]
	if len(list) == 0 {
		return
	}
	w := 0
	for _, p := range list {
		if !idx.isTombstoned(p.docID) {
			list[w] = p
			w++
		}
	}
	if w == 0 {
		delete(m, term)
		return
	}
	if w < len(list) {
		if cap(list) > compactShrinkMinCap && w*4 <= cap(list) {
			m[term] = slices.Clone(list[:w])
			return
		}
		clear(list[w:])
		m[term] = list[:w]
	}
}

func (idx *memIndex) compactBasicList(m map[string][]uint32, term string) {
	list := m[term]
	if len(list) == 0 {
		return
	}
	w := 0
	for _, docID := range list {
		if !idx.isTombstoned(docID) {
			list[w] = docID
			w++
		}
	}
	if w == 0 {
		delete(m, term)
		return
	}
	if w < len(list) {
		if cap(list) > compactShrinkMinCap && w*4 <= cap(list) {
			m[term] = slices.Clone(list[:w])
			return
		}
		m[term] = list[:w]
	}
}

// buildDenseCopy constructs a brand-new dense memIndex with live docIDs remapped
// strictly order-preservingly into [0, docCount) without mutating idx. Because
// oldID order is preserved, every remapped posting list stays sorted in one pass.
func (idx *memIndex) buildDenseCopy() *memIndex {
	const deadDocID = ^uint32(0)

	remap := make([]uint32, len(idx.docs))
	newDocs := make([]docRecord, 0, idx.docCount)
	newItemToDoc := make(map[int64]uint32, idx.docCount)
	for oldID := range idx.docs {
		rec := &idx.docs[oldID]
		if !rec.alive {
			remap[oldID] = deadDocID
			continue
		}
		newID := uint32(len(newDocs))
		remap[oldID] = newID
		newDocs = append(newDocs, *rec)
		newItemToDoc[rec.itemID] = newID
	}

	remapFreq := func(src map[string][]freqPosting) map[string][]freqPosting {
		dst := make(map[string][]freqPosting, len(src))
		for term, list := range src {
			keep := 0
			for _, p := range list {
				if remap[p.docID] != deadDocID {
					keep++
				}
			}
			if keep == 0 {
				continue
			}
			fresh := make([]freqPosting, 0, keep)
			for _, p := range list {
				if newID := remap[p.docID]; newID != deadDocID {
					fresh = append(fresh, freqPosting{docID: newID, tf: p.tf})
				}
			}
			dst[term] = fresh
		}
		return dst
	}

	remapBasic := func(src map[string][]uint32) map[string][]uint32 {
		dst := make(map[string][]uint32, len(src))
		for term, list := range src {
			keep := 0
			for _, docID := range list {
				if remap[docID] != deadDocID {
					keep++
				}
			}
			if keep == 0 {
				continue
			}
			fresh := make([]uint32, 0, keep)
			for _, docID := range list {
				if newID := remap[docID]; newID != deadDocID {
					fresh = append(fresh, newID)
				}
			}
			dst[term] = fresh
		}
		return dst
	}

	return &memIndex{
		docs:                newDocs,
		itemToDoc:           newItemToDoc,
		docCount:            len(newDocs),
		titlePostings:       remapFreq(idx.titlePostings),
		origTitlePostings:   remapFreq(idx.origTitlePostings),
		extraPostings:       remapFreq(idx.extraPostings),
		titlePrefixPostings: remapBasic(idx.titlePrefixPostings),
		titleCJKPostings:    remapBasic(idx.titleCJKPostings),
		extraCJKPostings:    remapBasic(idx.extraCJKPostings),
		titleTokenTotal:     idx.titleTokenTotal,
		titleDocCount:       idx.titleDocCount,
		origTokenTotal:      idx.origTokenTotal,
		origDocCount:        idx.origDocCount,
		extraTokenTotal:     idx.extraTokenTotal,
		extraDocCount:       idx.extraDocCount,
	}
}

func (idx *memIndex) compact() {
	if idx.docCount == 0 {
		if len(idx.docs) > 0 || len(idx.tombstonedSlots) > 0 {
			idx.resetEmpty()
		}
		return
	}
	if idx.deadSlots() > 0 {
		*idx = *idx.buildDenseCopy()
		return
	}
	if len(idx.tombstonedSlots) == 0 {
		return
	}
	for term := range idx.dirtyTitle {
		idx.compactFreqList(idx.titlePostings, term)
	}
	for term := range idx.dirtyOrig {
		idx.compactFreqList(idx.origTitlePostings, term)
	}
	for term := range idx.dirtyExtra {
		idx.compactFreqList(idx.extraPostings, term)
	}
	for term := range idx.dirtyPrefix {
		idx.compactBasicList(idx.titlePrefixPostings, term)
	}
	for term := range idx.dirtyTitleCJK {
		idx.compactBasicList(idx.titleCJKPostings, term)
	}
	for term := range idx.dirtyExtraCJK {
		idx.compactBasicList(idx.extraCJKPostings, term)
	}
	idx.clearDirtySets()

	for _, docID := range idx.tombstonedSlots {
		word := int(docID >> 6)
		if word < len(idx.tombstoneBits) {
			idx.tombstoneBits[word] &^= uint64(1) << (docID & 63)
		}
	}
	idx.tombstonedSlots = idx.tombstonedSlots[:0]
}

type freqPostingPatch struct {
	term string
	list []freqPosting // nil deletes term
}

type basicPostingPatch struct {
	term string
	list []uint32 // nil deletes term
}

// compactionPlan holds either a full densified copy-on-write memIndex or
// selective replacement posting slices built without holding Client.indexMu
// so concurrent Search readers never block during compaction.
type compactionPlan struct {
	dense    *memIndex
	title    []freqPostingPatch
	orig     []freqPostingPatch
	extra    []freqPostingPatch
	prefix   []basicPostingPatch
	titleCJK []basicPostingPatch
	extraCJK []basicPostingPatch
	dirtyAll bool
	slots    []uint32
}

func (idx *memIndex) planFreqList(m map[string][]freqPosting, term string) (freqPostingPatch, bool) {
	list := m[term]
	if len(list) == 0 {
		return freqPostingPatch{}, false
	}
	tombstones := 0
	for _, p := range list {
		if idx.isTombstoned(p.docID) {
			tombstones++
		}
	}
	if tombstones == 0 {
		return freqPostingPatch{}, false
	}
	keep := len(list) - tombstones
	if keep == 0 {
		return freqPostingPatch{term: term, list: nil}, true
	}
	fresh := make([]freqPosting, 0, keep)
	for _, p := range list {
		if !idx.isTombstoned(p.docID) {
			fresh = append(fresh, p)
		}
	}
	return freqPostingPatch{term: term, list: fresh}, true
}

func (idx *memIndex) planBasicList(m map[string][]uint32, term string) (basicPostingPatch, bool) {
	list := m[term]
	if len(list) == 0 {
		return basicPostingPatch{}, false
	}
	tombstones := 0
	for _, docID := range list {
		if idx.isTombstoned(docID) {
			tombstones++
		}
	}
	if tombstones == 0 {
		return basicPostingPatch{}, false
	}
	keep := len(list) - tombstones
	if keep == 0 {
		return basicPostingPatch{term: term, list: nil}, true
	}
	fresh := make([]uint32, 0, keep)
	for _, docID := range list {
		if !idx.isTombstoned(docID) {
			fresh = append(fresh, docID)
		}
	}
	return basicPostingPatch{term: term, list: fresh}, true
}

func (idx *memIndex) needsCompact(force bool) bool {
	if idx.docCount == 0 {
		return len(idx.docs) > 0 || len(idx.tombstonedSlots) > 0
	}
	if idx.needsDensify() {
		return true
	}
	n := len(idx.tombstonedSlots)
	if n == 0 {
		return false
	}
	return force || n >= compactMaxTombstones || (n >= compactMinTombstones && n*8 >= len(idx.docs))
}

// prepareCompaction builds a read-only copy-on-write compactionPlan without
// mutating any live slice or map. Caller MUST hold Client.writeMu (serializing
// all writers) and MAY leave Client.indexMu unlocked so concurrent readers proceed.
func (idx *memIndex) prepareCompaction() compactionPlan {
	if idx.docCount == 0 {
		return compactionPlan{}
	}
	if idx.needsDensify() {
		return compactionPlan{dense: idx.buildDenseCopy()}
	}
	plan := compactionPlan{
		dirtyAll: idx.dirtyAll,
		slots:    slices.Clone(idx.tombstonedSlots),
	}
	if len(plan.slots) == 0 {
		return plan
	}
	planFreq := func(dst *[]freqPostingPatch, m map[string][]freqPosting, dirty map[string]struct{}) {
		for term := range dirty {
			if p, changed := idx.planFreqList(m, term); changed {
				*dst = append(*dst, p)
			}
		}
	}
	planBasic := func(dst *[]basicPostingPatch, m map[string][]uint32, dirty map[string]struct{}) {
		for term := range dirty {
			if p, changed := idx.planBasicList(m, term); changed {
				*dst = append(*dst, p)
			}
		}
	}

	planFreq(&plan.title, idx.titlePostings, idx.dirtyTitle)
	planFreq(&plan.orig, idx.origTitlePostings, idx.dirtyOrig)
	planFreq(&plan.extra, idx.extraPostings, idx.dirtyExtra)
	planBasic(&plan.prefix, idx.titlePrefixPostings, idx.dirtyPrefix)
	planBasic(&plan.titleCJK, idx.titleCJKPostings, idx.dirtyTitleCJK)
	planBasic(&plan.extraCJK, idx.extraCJKPostings, idx.dirtyExtraCJK)
	return plan
}

// applyCompaction installs pre-built copy-on-write posting slices or a dense
// remapped index. Caller MUST hold both Client.writeMu and Client.indexMu.Lock().
func (idx *memIndex) applyCompaction(plan compactionPlan) {
	if idx.docCount == 0 {
		idx.resetEmpty()
		return
	}
	if plan.dense != nil {
		*idx = *plan.dense
		return
	}
	if len(plan.slots) == 0 {
		return
	}
	applyFreq := func(m map[string][]freqPosting, patches []freqPostingPatch) {
		for _, p := range patches {
			if p.list == nil {
				delete(m, p.term)
			} else {
				m[p.term] = p.list
			}
		}
	}
	applyBasic := func(m map[string][]uint32, patches []basicPostingPatch) {
		for _, p := range patches {
			if p.list == nil {
				delete(m, p.term)
			} else {
				m[p.term] = p.list
			}
		}
	}
	applyFreq(idx.titlePostings, plan.title)
	applyFreq(idx.origTitlePostings, plan.orig)
	applyFreq(idx.extraPostings, plan.extra)
	applyBasic(idx.titlePrefixPostings, plan.prefix)
	applyBasic(idx.titleCJKPostings, plan.titleCJK)
	applyBasic(idx.extraCJKPostings, plan.extraCJK)
	if plan.dirtyAll {
		idx.dirtyAll = false
	}
	idx.clearDirtySets()

	for _, docID := range plan.slots {
		word := int(docID >> 6)
		if word < len(idx.tombstoneBits) {
			idx.tombstoneBits[word] &^= uint64(1) << (docID & 63)
		}
	}
	idx.tombstonedSlots = idx.tombstonedSlots[:0]
}

func (idx *memIndex) maybeCompact(force bool) {
	if idx.needsCompact(force) {
		idx.compact()
	}
}

func (idx *memIndex) insertTokenized(td *tokenizedDoc, _ bool) {
	if td.itemID <= 0 {
		return
	}
	// Dedupe by item_id on both UpsertBatch and InsertBatch so item_id stays unique.
	if oldID, ok := idx.itemToDoc[td.itemID]; ok {
		idx.markTombstone(oldID, true)
	}

	docID := idx.allocSlot()
	idx.docs[docID] = docRecord{
		itemID:           td.itemID,
		libraryID:        td.libraryID,
		kind:             td.kind,
		parentalRating:   td.parentalRating,
		alive:            true,
		titleLen:         td.titleLen,
		origLen:          td.origLen,
		extraLen:         td.extraLen,
		tags:             td.tags,
		titleFolded:      td.titleFolded,
		origFolded:       td.origFolded,
		extraOtherFolded: td.extraOtherFolded,
	}
	idx.itemToDoc[td.itemID] = docID
	idx.docCount++

	if td.titleLen > 0 {
		idx.titleTokenTotal += uint64(td.titleLen)
		idx.titleDocCount++
		for _, tf := range td.titleTerms {
			insertFreqPosting(idx.titlePostings, tf.term, docID, tf.tf)
		}
	}
	if td.origLen > 0 {
		idx.origTokenTotal += uint64(td.origLen)
		idx.origDocCount++
		for _, tf := range td.origTerms {
			insertFreqPosting(idx.origTitlePostings, tf.term, docID, tf.tf)
		}
	}
	if td.extraLen > 0 {
		idx.extraTokenTotal += uint64(td.extraLen)
		idx.extraDocCount++
		for _, tf := range td.extraTerms {
			insertFreqPosting(idx.extraPostings, tf.term, docID, tf.tf)
		}
	}
	for _, p := range td.titlePrefix {
		insertBasicPosting(idx.titlePrefixPostings, p, docID)
	}
	for _, bg := range td.titleCJK {
		insertBasicPosting(idx.titleCJKPostings, bg, docID)
	}
	for _, bg := range td.extraCJK {
		insertBasicPosting(idx.extraCJKPostings, bg, docID)
	}
}

type compiledFilter struct {
	allLibraries bool
	allowedSlice []int64
	allowedMap   map[int64]struct{}
	hasMaxRating bool
	maxRating    int16
	blockedSlice []string
	blockedMap   map[string]struct{}
	kindsSlice   []string
	kindsMap     map[string]struct{}
}

func compileFilter(access AccessFilter, kinds []string) (compiledFilter, bool) {
	f := compiledFilter{
		allLibraries: access.AllLibraries,
	}
	if !access.AllLibraries {
		if len(access.AllowedLibraryIDs) == 0 {
			return f, false
		}
		if len(access.AllowedLibraryIDs) <= 8 {
			f.allowedSlice = access.AllowedLibraryIDs
		} else {
			f.allowedMap = make(map[int64]struct{}, len(access.AllowedLibraryIDs))
			for _, id := range access.AllowedLibraryIDs {
				f.allowedMap[id] = struct{}{}
			}
		}
	}
	if access.MaxParentalRating != nil {
		f.hasMaxRating = true
		f.maxRating = *access.MaxParentalRating
	}
	if len(access.BlockedTags) > 0 {
		folded := make([]string, 0, len(access.BlockedTags))
		for _, t := range access.BlockedTags {
			if nt := foldText(t); nt != "" {
				folded = append(folded, nt)
			}
		}
		if len(folded) <= 8 {
			f.blockedSlice = folded
		} else {
			f.blockedMap = make(map[string]struct{}, len(folded))
			for _, nt := range folded {
				f.blockedMap[nt] = struct{}{}
			}
		}
	}
	if len(kinds) > 0 {
		normKinds := make([]string, 0, len(kinds))
		for _, k := range kinds {
			if nk := strings.ToLower(strings.TrimSpace(k)); nk != "" {
				normKinds = append(normKinds, nk)
			}
		}
		if len(normKinds) <= 8 {
			f.kindsSlice = normKinds
		} else {
			f.kindsMap = make(map[string]struct{}, len(normKinds))
			for _, nk := range normKinds {
				f.kindsMap[nk] = struct{}{}
			}
		}
	}
	return f, true
}

func (f *compiledFilter) matches(rec *docRecord) bool {
	if !rec.alive {
		return false
	}
	if !f.allLibraries {
		if f.allowedMap != nil {
			if _, ok := f.allowedMap[rec.libraryID]; !ok {
				return false
			}
		} else if !slices.Contains(f.allowedSlice, rec.libraryID) {
			return false
		}
	}
	if f.hasMaxRating && rec.parentalRating > f.maxRating {
		return false
	}
	if len(rec.tags) > 0 {
		if f.blockedMap != nil {
			for _, t := range rec.tags {
				if _, blocked := f.blockedMap[t]; blocked {
					return false
				}
			}
		} else if len(f.blockedSlice) > 0 {
			for _, t := range rec.tags {
				if slices.Contains(f.blockedSlice, t) {
					return false
				}
			}
		}
	}
	if f.kindsMap != nil {
		if _, ok := f.kindsMap[rec.kind]; !ok {
			return false
		}
	} else if len(f.kindsSlice) > 0 {
		if !slices.Contains(f.kindsSlice, rec.kind) {
			return false
		}
	}
	return true
}

func bm25IDF(totalDocs, df int) float64 {
	if df > totalDocs {
		df = totalDocs
	}
	n := float64(totalDocs)
	d := float64(df)
	return math.Log(1.0 + (n-d+0.5)/(d+0.5))
}

func bm25TF(tf, docLen uint16, avgDL float64) float64 {
	f := float64(tf)
	dl := float64(docLen)
	return (f * (bm25K1 + 1.0)) / (f + bm25K1*(1.0-bm25B+bm25B*(dl/avgDL)))
}

func fieldAvgDL(total uint64, count int) float64 {
	if count <= 0 || total == 0 {
		return 1.0
	}
	return float64(total) / float64(count)
}

// advanceBasic finds target in sorted slice list[pos:] and returns (newPos, found).
func advanceBasic(list []uint32, pos int, target uint32) (int, bool) {
	n := len(list)
	if pos >= n {
		return n, false
	}
	if list[pos] == target {
		return pos, true
	}
	if list[pos] > target {
		return pos, false
	}
	// Galloping (exponential) search followed by binary search.
	step := 1
	lo := pos
	hi := pos + step
	for hi < n && list[hi] < target {
		lo = hi
		step <<= 1
		hi = pos + step
	}
	if hi >= n {
		hi = n - 1
	}
	rel, found := slices.BinarySearch(list[lo:hi+1], target)
	return lo + rel, found
}

// advanceFreq finds target in sorted slice list[pos:] and returns (newPos, tf, found).
func advanceFreq(list []freqPosting, pos int, target uint32) (int, uint16, bool) {
	n := len(list)
	if pos >= n {
		return n, 0, false
	}
	if list[pos].docID == target {
		return pos, list[pos].tf, true
	}
	if list[pos].docID > target {
		return pos, 0, false
	}
	step := 1
	lo := pos
	hi := pos + step
	for hi < n && list[hi].docID < target {
		lo = hi
		step <<= 1
		hi = pos + step
	}
	if hi >= n {
		hi = n - 1
	}
	rel, found := slices.BinarySearchFunc(list[lo:hi+1], target, func(p freqPosting, t uint32) int {
		return cmp.Compare(p.docID, t)
	})
	idx := lo + rel
	if found {
		return idx, list[idx].tf, true
	}
	return idx, 0, false
}

func (idx *memIndex) scoreBasicAND(
	postings map[string][]uint32,
	terms []string,
	boost float64,
	filter *compiledFilter,
	scores map[uint32]float64,
) {
	if len(terms) == 0 {
		return
	}
	lists := make([][]uint32, len(terms))
	idfs := make([]float64, len(terms))
	totalIDF := 0.0
	for i, term := range terms {
		l := postings[term]
		if len(l) == 0 {
			return
		}
		lists[i] = l
		idf := bm25IDF(idx.docCount, len(l))
		idfs[i] = idf
		totalIDF += idf
	}
	if len(lists) == 1 {
		score := boost * totalIDF
		for _, docID := range lists[0] {
			if filter.matches(&idx.docs[docID]) {
				scores[docID] += score
			}
		}
		return
	}
	// Drive intersection from shortest posting list.
	minIdx := 0
	for i := 1; i < len(lists); i++ {
		if len(lists[i]) < len(lists[minIdx]) {
			minIdx = i
		}
	}
	if minIdx != 0 {
		lists[0], lists[minIdx] = lists[minIdx], lists[0]
	}
	positions := make([]int, len(lists))
	score := boost * totalIDF
	for _, docID := range lists[0] {
		if !filter.matches(&idx.docs[docID]) {
			continue
		}
		matched := true
		for j := 1; j < len(lists); j++ {
			pos, ok := advanceBasic(lists[j], positions[j], docID)
			positions[j] = pos
			if !ok {
				matched = false
				break
			}
		}
		if matched {
			scores[docID] += score
		}
	}
}

func (idx *memIndex) scoreFreqAND(
	postings map[string][]freqPosting,
	terms []string,
	avgDL float64,
	docLenFn func(*docRecord) uint16,
	boost float64,
	filter *compiledFilter,
	scores map[uint32]float64,
) {
	if len(terms) == 0 {
		return
	}
	type termList struct {
		list []freqPosting
		idf  float64
	}
	tls := make([]termList, len(terms))
	for i, term := range terms {
		l := postings[term]
		if len(l) == 0 {
			return
		}
		tls[i] = termList{list: l, idf: bm25IDF(idx.docCount, len(l))}
	}
	if len(tls) == 1 {
		idf := tls[0].idf
		for _, p := range tls[0].list {
			rec := &idx.docs[p.docID]
			if !filter.matches(rec) {
				continue
			}
			scores[p.docID] += boost * idf * bm25TF(p.tf, docLenFn(rec), avgDL)
		}
		return
	}
	// Sort by posting list length ascending to minimize candidate probes.
	slices.SortFunc(tls, func(a, b termList) int {
		return cmp.Compare(len(a.list), len(b.list))
	})
	positions := make([]int, len(tls))
	tfs := make([]uint16, len(tls))
	for _, p0 := range tls[0].list {
		docID := p0.docID
		rec := &idx.docs[docID]
		if !filter.matches(rec) {
			continue
		}
		tfs[0] = p0.tf
		matched := true
		for j := 1; j < len(tls); j++ {
			pos, tf, ok := advanceFreq(tls[j].list, positions[j], docID)
			positions[j] = pos
			if !ok {
				matched = false
				break
			}
			tfs[j] = tf
		}
		if !matched {
			continue
		}
		dl := docLenFn(rec)
		sum := 0.0
		for j := range tls {
			sum += tls[j].idf * bm25TF(tfs[j], dl, avgDL)
		}
		scores[docID] += boost * sum
	}
}

func (idx *memIndex) scoreMultiWordPrefix(
	fieldPostings map[string][]freqPosting,
	prefixTokens []string,
	lastPrefix string,
	avgDL float64,
	docLenFn func(*docRecord) uint16,
	boost float64,
	filter *compiledFilter,
	scores map[uint32]float64,
) {
	pList := idx.titlePrefixPostings[lastPrefix]
	if len(pList) == 0 || len(prefixTokens) == 0 {
		return
	}
	type termList struct {
		list []freqPosting
		idf  float64
	}
	tls := make([]termList, len(prefixTokens))
	for i, term := range prefixTokens {
		l := fieldPostings[term]
		if len(l) == 0 {
			return
		}
		tls[i] = termList{list: l, idf: bm25IDF(idx.docCount, len(l))}
	}
	slices.SortFunc(tls, func(a, b termList) int {
		return cmp.Compare(len(a.list), len(b.list))
	})
	prefixIDF := bm25IDF(idx.docCount, len(pList))
	positions := make([]int, len(tls))
	tfs := make([]uint16, len(tls))

	// Drive from whichever list is shortest: pList or tls[0].
	if len(pList) <= len(tls[0].list) {
		for _, docID := range pList {
			rec := &idx.docs[docID]
			if !filter.matches(rec) {
				continue
			}
			matched := true
			for j := range tls {
				pos, tf, ok := advanceFreq(tls[j].list, positions[j], docID)
				positions[j] = pos
				if !ok {
					matched = false
					break
				}
				tfs[j] = tf
			}
			if !matched {
				continue
			}
			dl := docLenFn(rec)
			sum := prefixIDF
			for j := range tls {
				sum += tls[j].idf * bm25TF(tfs[j], dl, avgDL)
			}
			scores[docID] += boost * sum
		}
		return
	}

	pPos := 0
	for _, p0 := range tls[0].list {
		docID := p0.docID
		rec := &idx.docs[docID]
		if !filter.matches(rec) {
			continue
		}
		var ok bool
		pPos, ok = advanceBasic(pList, pPos, docID)
		if !ok {
			continue
		}
		tfs[0] = p0.tf
		matched := true
		for j := 1; j < len(tls); j++ {
			pos, tf, found := advanceFreq(tls[j].list, positions[j], docID)
			positions[j] = pos
			if !found {
				matched = false
				break
			}
			tfs[j] = tf
		}
		if !matched {
			continue
		}
		dl := docLenFn(rec)
		sum := prefixIDF
		for j := range tls {
			sum += tls[j].idf * bm25TF(tfs[j], dl, avgDL)
		}
		scores[docID] += boost * sum
	}
}

func (idx *memIndex) search(q SearchQuery) []int64 {
	if idx == nil || idx.docCount == 0 {
		return nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	qFolded := foldText(q.Q)
	if qFolded == "" {
		return nil
	}

	filter, ok := compileFilter(q.Access, q.Kinds)
	if !ok {
		return nil
	}

	scores := make(map[uint32]float64, 32)

	// 1. Leading prefix boost (mirrors COLLATE "C" prefix priority).
	if prefixKey := takePrefixRunes(qFolded, maxPrefixChars); prefixKey != "" {
		idx.scoreBasicAND(idx.titlePrefixPostings, []string{prefixKey}, boostTitlePrefix, &filter, scores)
	}

	// 2. CJK bigram queries across titles (3.0) and entities/genres/tags (1.5).
	if cjkBigrams := extractCJKBigramsFolded(qFolded); len(cjkBigrams) > 0 {
		idx.scoreBasicAND(idx.titleCJKPostings, cjkBigrams, boostTitleCJK, &filter, scores)
		idx.scoreBasicAND(idx.extraCJKPostings, cjkBigrams, boostExtraCJK, &filter, scores)
	}

	// 3. Folded word tokens across title (3.0), original_title (2.0), and search_extra (1.0),
	// plus multi-word type-ahead prefix matching (e.g. "dark knigh" -> "The Dark Knight").
	if tokens := extractFoldTokensFolded(qFolded); len(tokens) > 0 {
		titleAvgDL := fieldAvgDL(idx.titleTokenTotal, idx.titleDocCount)
		origAvgDL := fieldAvgDL(idx.origTokenTotal, idx.origDocCount)
		extraAvgDL := fieldAvgDL(idx.extraTokenTotal, idx.extraDocCount)

		idx.scoreFreqAND(idx.titlePostings, tokens, titleAvgDL, func(r *docRecord) uint16 { return r.titleLen }, boostTitle, &filter, scores)
		idx.scoreFreqAND(idx.origTitlePostings, tokens, origAvgDL, func(r *docRecord) uint16 { return r.origLen }, boostOriginalTitle, &filter, scores)
		idx.scoreFreqAND(idx.extraPostings, tokens, extraAvgDL, func(r *docRecord) uint16 { return r.extraLen }, boostSearchExtra, &filter, scores)

		if len(tokens) >= 2 {
			lastPrefix := takePrefixRunes(tokens[len(tokens)-1], maxPrefixChars)
			if lastPrefix != "" {
				head := tokens[:len(tokens)-1]
				idx.scoreMultiWordPrefix(idx.titlePostings, head, lastPrefix, titleAvgDL, func(r *docRecord) uint16 { return r.titleLen }, boostMultiWordTitle, &filter, scores)
				idx.scoreMultiWordPrefix(idx.origTitlePostings, head, lastPrefix, origAvgDL, func(r *docRecord) uint16 { return r.origLen }, boostMultiWordOrig, &filter, scores)
			}
		}
	}

	if len(scores) == 0 {
		return nil
	}

	ranked := make([]SearchHit, 0, len(scores))
	for docID, sc := range scores {
		itemID := idx.docs[docID].itemID
		if itemID > 0 {
			ranked = append(ranked, SearchHit{ItemID: itemID, Score: sc})
		}
	}
	slices.SortFunc(ranked, func(a, b SearchHit) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.ItemID, b.ItemID)
	})

	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	ids := make([]int64, len(ranked))
	for i, hit := range ranked {
		ids[i] = hit.ItemID
	}
	return ids
}
