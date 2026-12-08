package catalogindex

import (
	"cmp"
	"slices"
	"strings"

	"github.com/moooyo/goby/internal/library/catalogmodel"
)

// filterSet holds lightweight membership filters without allocating maps for
// tiny filter slices (1-3 entries).
type filterSet struct {
	raw []string
	set map[string]struct{}
}

func newFilterSet(values []string, fold bool) filterSet {
	if len(values) == 0 {
		return filterSet{}
	}
	if len(values) <= 4 {
		out := make([]string, 0, len(values))
		for _, v := range values {
			if v == "" {
				continue
			}
			if fold {
				v = catalogmodel.SortFold(v)
			}
			out = append(out, v)
		}
		return filterSet{raw: out}
	}
	m := make(map[string]struct{}, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if fold {
			v = catalogmodel.SortFold(v)
		}
		m[v] = struct{}{}
	}
	return filterSet{set: m}
}

func (f filterSet) empty() bool {
	return len(f.raw) == 0 && len(f.set) == 0
}

func (f filterSet) contains(val string) bool {
	if len(f.raw) > 0 {
		for _, item := range f.raw {
			if item == val {
				return true
			}
		}
		return false
	}
	if f.set != nil {
		_, ok := f.set[val]
		return ok
	}
	return true
}

func hasFoldedGenre(genresFold []string, target string) bool {
	for _, g := range genresFold {
		if g == target {
			return true
		}
	}
	return false
}

// Search performs CJK/ASCII inverted-index search with case-folded substring
// verification, exact/prefix/substring ranking, facet filtering, and pagination.
func (e *Engine) Search(req SearchQuery) SearchResult {
	normQuery, ok := catalogmodel.NormalizeSearchTerm(req.Query)
	if !ok {
		return SearchResult{Items: make([]ItemRecord, 0)}
	}

	snap := e.snap.Load()
	if snap.activeDocCount == 0 {
		return SearchResult{Items: make([]ItemRecord, 0)}
	}

	var parentSpan containerSpan
	hasParentFilter := req.ParentID != ""
	if hasParentFilter {
		var found bool
		parentSpan, found = snap.lookupContainerSpan(req.ParentID)
		if !found {
			return SearchResult{Items: make([]ItemRecord, 0)}
		}
	}

	allowedLibs := newFilterSet(req.AllowedLibraryIDs, false)
	includeTypes := newFilterSet(req.IncludeTypes, true)
	genreFold := ""
	if req.Genre != "" {
		genreFold = catalogmodel.SortFold(strings.TrimSpace(req.Genre))
	}

	var played *docBitset
	if req.PlayedFilter != nil {
		proj := e.loadUserProjection(req.UserID, snap)
		if proj != nil {
			played = &proj.played
		}
		// If filtering for played items and user has zero played items, exit early.
		if *req.PlayedFilter && (proj == nil || proj.playedCount == 0) {
			return SearchResult{Items: make([]ItemRecord, 0)}
		}
	}

	matchesFacets := func(docID uint32) bool {
		d := &snap.docs[docID]
		if !d.active {
			return false
		}
		if !req.IncludeHidden && d.record.Hidden {
			return false
		}
		if !allowedLibs.empty() && !allowedLibs.contains(d.record.LibraryID) {
			return false
		}
		if !includeTypes.empty() && !includeTypes.contains(d.typeFold) {
			return false
		}
		if hasParentFilter {
			dTin := snap.docSpans[docID].tin
			if dTin <= parentSpan.tin || dTin > parentSpan.tout {
				return false
			}
		}
		if genreFold != "" && !hasFoldedGenre(d.genresFold, genreFold) {
			return false
		}
		if req.PlayedFilter != nil {
			isPlayed := played != nil && played.Has(docID)
			if isPlayed != *req.PlayedFilter {
				return false
			}
		}
		return true
	}

	offset := max(req.Offset, 0)

	// Empty query: return filtered items in pre-sorted SortName order.
	if normQuery == "" {
		source := snap.sortAll
		if len(req.AllowedLibraryIDs) == 1 && req.AllowedLibraryIDs[0] != "" {
			source = snap.sortByLib[req.AllowedLibraryIDs[0]]
		}
		total := 0
		capHint := 0
		if req.Limit > 0 {
			capHint = min(req.Limit, len(source))
		}
		items := make([]ItemRecord, 0, capHint)
		for _, docID := range source {
			if !matchesFacets(docID) {
				continue
			}
			if total >= offset && (req.Limit <= 0 || len(items) < req.Limit) {
				items = append(items, cloneItemRecord(snap.docs[docID].record))
			}
			total++
		}
		return SearchResult{Items: items, TotalCount: total}
	}

	rawTokens := strings.Fields(normQuery)
	if len(rawTokens) == 0 {
		return SearchResult{Items: make([]ItemRecord, 0)}
	}
	queryFold := catalogmodel.SortFold(normQuery)
	tokens := make([]string, len(rawTokens))
	for i, rt := range rawTokens {
		tokens[i] = catalogmodel.SortFold(rt)
	}

	grams := extractQueryGrams(rawTokens, tokens)

	var candidates []uint32
	if len(grams) > 0 {
		lists := make([][]uint32, 0, len(grams))
		for _, g := range grams {
			p := snap.postings[g]
			if len(p) == 0 {
				return SearchResult{Items: make([]ItemRecord, 0)}
			}
			lists = append(lists, p)
		}
		candidates = intersectPostings(lists)
		if len(candidates) == 0 {
			return SearchResult{Items: make([]ItemRecord, 0)}
		}
	} else {
		// Short (<2-rune) or locale-sensitive query fallback: scan pre-sorted table.
		if len(req.AllowedLibraryIDs) == 1 && req.AllowedLibraryIDs[0] != "" {
			candidates = snap.sortByLib[req.AllowedLibraryIDs[0]]
		} else {
			candidates = snap.sortAll
		}
	}

	type scoredDoc struct {
		docID uint32
		rank  uint8
	}

	matches := make([]scoredDoc, 0, min(len(candidates), 64))
	singleToken := len(tokens) == 1

	for _, docID := range candidates {
		if !matchesFacets(docID) {
			continue
		}
		d := &snap.docs[docID]
		rank, matched := matchAndRankDoc(d, queryFold, tokens, singleToken)
		if !matched {
			continue
		}
		matches = append(matches, scoredDoc{docID: docID, rank: rank})
	}

	total := len(matches)
	if total == 0 || offset >= total {
		return SearchResult{Items: make([]ItemRecord, 0), TotalCount: total}
	}

	slices.SortFunc(matches, func(a, b scoredDoc) int {
		if a.rank != b.rank {
			return cmp.Compare(a.rank, b.rank)
		}
		return compareSortDoc(snap.docs, a.docID, b.docID)
	})

	end := total
	if req.Limit > 0 && offset+req.Limit < end {
		end = offset + req.Limit
	}
	page := matches[offset:end]
	items := make([]ItemRecord, len(page))
	for i, m := range page {
		items[i] = cloneItemRecord(snap.docs[m.docID].record)
	}
	return SearchResult{
		Items:      items,
		TotalCount: total,
	}
}

// matchAndRankDoc verifies case-folded substring/multi-token match and assigns
// ranking priority:
//   0 = exact match on Name or OriginalTitle
//   1 = prefix match on Name or OriginalTitle
//   2 = contiguous full-query substring match
//   3 = all tokens matched across Name and/or OriginalTitle
func matchAndRankDoc(d *docMeta, queryFold string, tokens []string, singleToken bool) (uint8, bool) {
	if singleToken {
		tok := tokens[0]
		inName := strings.Contains(d.nameFold, tok)
		inOrig := d.origTitleFold != "" && strings.Contains(d.origTitleFold, tok)
		if !inName && !inOrig {
			return 0, false
		}
		if d.nameFold == tok || (inOrig && d.origTitleFold == tok) {
			return 0, true
		}
		if (inName && strings.HasPrefix(d.nameFold, tok)) || (inOrig && strings.HasPrefix(d.origTitleFold, tok)) {
			return 1, true
		}
		return 2, true
	}

	// Multi-token verification: every token must appear in Name or OriginalTitle.
	for _, tok := range tokens {
		if !strings.Contains(d.nameFold, tok) && (d.origTitleFold == "" || !strings.Contains(d.origTitleFold, tok)) {
			return 0, false
		}
	}

	if d.nameFold == queryFold || (d.origTitleFold != "" && d.origTitleFold == queryFold) {
		return 0, true
	}
	if strings.HasPrefix(d.nameFold, queryFold) || (d.origTitleFold != "" && strings.HasPrefix(d.origTitleFold, queryFold)) {
		return 1, true
	}
	if strings.Contains(d.nameFold, queryFold) || (d.origTitleFold != "" && strings.Contains(d.origTitleFold, queryFold)) {
		return 2, true
	}
	return 3, true
}

// Latest returns the most recently created matching items ordered by
// CreatedAtUnix DESC, ID ASC. When ExcludePlayed is true, played items are
// skipped via O(1) bitset lookups. When GroupBySeries is true, episodes from
// the same series are collapsed to one entry (preferring the Series record) at
// the position of the newest matching episode.
func (e *Engine) Latest(req LatestQuery) []ItemRecord {
	snap := e.snap.Load()
	if snap.activeDocCount == 0 {
		return make([]ItemRecord, 0)
	}

	allowedLibs := newFilterSet(req.AllowedLibraryIDs, false)
	if req.LibraryID != "" && !allowedLibs.empty() && !allowedLibs.contains(req.LibraryID) {
		return make([]ItemRecord, 0)
	}

	var source []uint32
	switch {
	case req.LibraryID != "":
		source = snap.latestByLib[req.LibraryID]
	case len(req.AllowedLibraryIDs) == 1 && req.AllowedLibraryIDs[0] != "":
		source = snap.latestByLib[req.AllowedLibraryIDs[0]]
	default:
		source = snap.latestAll
	}
	if len(source) == 0 {
		return make([]ItemRecord, 0)
	}

	includeTypes := newFilterSet(req.IncludeTypes, true)

	var played *docBitset
	if req.ExcludePlayed && req.UserID != "" {
		if proj := e.loadUserProjection(req.UserID, snap); proj != nil {
			played = &proj.played
		}
	}

	var seenSeries map[string]struct{}
	if req.GroupBySeries {
		seenSeries = make(map[string]struct{}, 16)
	}

	capHint := 16
	if req.Limit > 0 {
		capHint = min(req.Limit, len(source))
	}
	out := make([]ItemRecord, 0, capHint)

	for _, docID := range source {
		d := &snap.docs[docID]
		if !d.active {
			continue
		}
		if !req.IncludeHidden && d.record.Hidden {
			continue
		}
		if !allowedLibs.empty() && !allowedLibs.contains(d.record.LibraryID) {
			continue
		}
		if includeTypes.empty() {
			// Default Emby Latest scope selects leaf media items, not containers.
			if d.record.IsFolder {
				continue
			}
		} else if !includeTypes.contains(d.typeFold) {
			continue
		}
		if req.ExcludePlayed && played != nil && played.Has(docID) {
			continue
		}

		if req.GroupBySeries && d.isEpisode && d.effectiveSeriesID != "" {
			sid := d.effectiveSeriesID
			if _, seen := seenSeries[sid]; seen {
				continue
			}
			if sDocID, ok := snap.idToDoc[sid]; ok {
				sd := &snap.docs[sDocID]
				if !req.IncludeHidden && sd.record.Hidden {
					continue
				}
				if !allowedLibs.empty() && !allowedLibs.contains(sd.record.LibraryID) {
					continue
				}
				seenSeries[sid] = struct{}{}
				out = append(out, cloneItemRecord(sd.record))
			} else {
				seenSeries[sid] = struct{}{}
				out = append(out, cloneItemRecord(d.record))
			}
		} else {
			out = append(out, cloneItemRecord(d.record))
		}

		if req.Limit > 0 && len(out) >= req.Limit {
			break
		}
	}

	return out
}

// NextUp walks only the user's watched/in-progress series and returns the next
// unplayed episode after the user's highest watched (SeasonNumber, EpisodeNumber)
// cursor (or the active in-progress episode when none are completed), ordered by
// most-recently-watched series first.
func (e *Engine) NextUp(req NextUpQuery) []ItemRecord {
	if req.UserID == "" {
		return make([]ItemRecord, 0)
	}
	snap := e.snap.Load()
	if snap.activeDocCount == 0 {
		return make([]ItemRecord, 0)
	}
	proj := e.loadUserProjection(req.UserID, snap)
	if proj == nil || len(proj.watchedSeries) == 0 {
		return make([]ItemRecord, 0)
	}

	allowedLibs := newFilterSet(req.AllowedLibraryIDs, false)

	pickEpisode := func(act seriesActivity) (ItemRecord, bool) {
		if sDocID, ok := snap.idToDoc[act.seriesID]; ok {
			sd := &snap.docs[sDocID]
			if !req.IncludeHidden && sd.record.Hidden {
				return ItemRecord{}, false
			}
			if !allowedLibs.empty() && !allowedLibs.contains(sd.record.LibraryID) {
				return ItemRecord{}, false
			}
		}
		epList := snap.seriesEpisodes[act.seriesID]
		if len(epList) == 0 {
			return ItemRecord{}, false
		}

		startIdx := 0
		if act.maxPlayedIdx >= 0 {
			startIdx = act.maxPlayedIdx + 1
		} else if act.partialStartIdx >= 0 {
			startIdx = act.partialStartIdx
		}
		if startIdx >= len(epList) {
			return ItemRecord{}, false
		}

		for idx := startIdx; idx < len(epList); idx++ {
			epDocID := epList[idx]
			ep := &snap.docs[epDocID]
			if !ep.active {
				continue
			}
			if !req.IncludeHidden && ep.record.Hidden {
				continue
			}
			if !allowedLibs.empty() && !allowedLibs.contains(ep.record.LibraryID) {
				continue
			}
			if proj.played.Has(epDocID) {
				continue
			}
			return cloneItemRecord(ep.record), true
		}
		return ItemRecord{}, false
	}

	if req.SeriesID != "" {
		idx, ok := proj.watchedByID[req.SeriesID]
		if !ok {
			return make([]ItemRecord, 0)
		}
		rec, found := pickEpisode(proj.watchedSeries[idx])
		if !found {
			return make([]ItemRecord, 0)
		}
		return []ItemRecord{rec}
	}

	capHint := len(proj.watchedSeries)
	if req.Limit > 0 && req.Limit < capHint {
		capHint = req.Limit
	}
	out := make([]ItemRecord, 0, capHint)
	for _, act := range proj.watchedSeries {
		rec, found := pickEpisode(act)
		if !found {
			continue
		}
		out = append(out, rec)
		if req.Limit > 0 && len(out) >= req.Limit {
			break
		}
	}
	return out
}

// Resume returns the user's in-progress items (PlaybackPositionTicks > 0 && !Played)
// ordered by LastPlayedUnix DESC, ID ASC.
func (e *Engine) Resume(req ResumeQuery) []ResumeEntry {
	if req.UserID == "" {
		return make([]ResumeEntry, 0)
	}
	snap := e.snap.Load()
	if snap.activeDocCount == 0 {
		return make([]ResumeEntry, 0)
	}
	proj := e.loadUserProjection(req.UserID, snap)
	if proj == nil || len(proj.resumeItems) == 0 {
		return make([]ResumeEntry, 0)
	}

	allowedLibs := newFilterSet(req.AllowedLibraryIDs, false)
	includeTypes := newFilterSet(req.IncludeTypes, true)

	capHint := len(proj.resumeItems)
	if req.Limit > 0 && req.Limit < capHint {
		capHint = req.Limit
	}
	out := make([]ResumeEntry, 0, capHint)

	for _, ref := range proj.resumeItems {
		d := &snap.docs[ref.docID]
		if !d.active {
			continue
		}
		if !req.IncludeHidden && d.record.Hidden {
			continue
		}
		if !allowedLibs.empty() && !allowedLibs.contains(d.record.LibraryID) {
			continue
		}
		if !includeTypes.empty() && !includeTypes.contains(d.typeFold) {
			continue
		}
		out = append(out, ResumeEntry{
			Item:                  cloneItemRecord(d.record),
			PlaybackPositionTicks: ref.playbackPositionTicks,
			PlayCount:             ref.playCount,
			LastPlayedUnix:        ref.lastPlayedUnix,
			Favorite:              ref.favorite,
		})
		if req.Limit > 0 && len(out) >= req.Limit {
			break
		}
	}
	return out
}

// UnplayedCounts returns the number of playable, non-hidden unplayed descendant
// items for each requested container ID (folders, libraries, series, seasons).
func (e *Engine) UnplayedCounts(userID string, containerIDs []string) map[string]int {
	out := make(map[string]int, len(containerIDs))
	if len(containerIDs) == 0 {
		return out
	}

	snap := e.snap.Load()
	var played *docBitset
	playedCount := 0
	if userID != "" {
		if proj := e.loadUserProjection(userID, snap); proj != nil {
			played = &proj.played
			playedCount = proj.playedCount
		}
	}

	for _, cid := range containerIDs {
		span, ok := snap.lookupContainerSpan(cid)
		if !ok {
			out[cid] = 0
			continue
		}
		total := int(span.playEnd - span.playStart)
		if total == 0 || playedCount == 0 {
			out[cid] = total
			continue
		}
		// Choose the cheaper side: scan contiguous subtree playables for normal
		// containers, or iterate set bits in the user's played bitset for huge
		// containers (e.g. a 50k-item library when user has played a small subset).
		if total <= playedCount*2 || total <= 256 {
			unplayed := 0
			for _, docID := range snap.dfsPlayable[span.playStart:span.playEnd] {
				if !played.Has(docID) {
					unplayed++
				}
			}
			out[cid] = unplayed
			continue
		}
		playedInContainer := 0
		tin, tout := span.tin, span.tout
		played.ForEachSet(func(docID uint32) bool {
			if int(docID) < len(snap.docs) && snap.docs[docID].isPlayable {
				dTin := snap.docSpans[docID].tin
				if dTin > tin && dTin <= tout {
					playedInContainer++
				}
			}
			return true
		})
		out[cid] = total - playedInContainer
	}
	return out
}
