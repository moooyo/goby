package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

const (
	defaultSectionPageSize = 50
	defaultHubLimit        = 20
	defaultSearchLimit     = 25
)

func (a *Adapter) handleLibrarySections(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	access := userAccessFromPrincipal(principal)
	home, err := a.cfg.Catalog.Home(r.Context(), access, 1)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	dirs := make([]PlexDirectory, 0, len(home.Views))
	for _, view := range home.Views {
		dirs = append(dirs, PlexDirectory{
			Key:      strconv.FormatInt(view.ID, 10),
			Type:     libraryKindToPlexType(view.Kind),
			Title:    view.Name,
			Agent:    "com.plexapp.agents.none",
			Scanner:  "Goby Scanner",
			Language: "en",
			UUID:     fmt.Sprintf("goby-section-%d", view.ID),
			Count:    view.ItemCount,
		})
	}

	writeContainer(w, r, MediaContainer{
		Size:       len(dirs),
		Title1:     "Plex Library",
		Identifier: "com.plexapp.plugins.library",
		Directory:  dirs,
	})
}

func (a *Adapter) handleLibrarySectionAll(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	sectionID, err := strconv.ParseInt(r.PathValue("sectionId"), 10, 64)
	if err != nil || sectionID <= 0 {
		http.Error(w, "invalid sectionId", http.StatusBadRequest)
		return
	}

	access := userAccessFromPrincipal(principal)
	offset := max(parseIntParam(r, "X-Plex-Container-Start", "X-Plex-Container-Start", 0), 0)
	limit := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", defaultSectionPageSize)
	if limit <= 0 {
		limit = defaultSectionPageSize
	}

	// Determine section metadata and default top-level item kind for the section.
	var sectionTitle string
	var defaultKind catalog.ItemKind
	if home, homeErr := a.cfg.Catalog.Home(r.Context(), access, 1); homeErr == nil {
		for _, v := range home.Views {
			if v.ID == sectionID {
				sectionTitle = v.Name
				defaultKind = defaultKindForLibrary(v.Kind)
				break
			}
		}
	}

	kind := defaultKind
	if rawType := strings.TrimSpace(r.URL.Query().Get("type")); rawType != "" {
		if parsed, ok := plexTypeParamToKind(rawType); ok {
			kind = parsed
		}
	}
	sortBy, desc := parsePlexSort(r.URL.Query().Get("sort"))

	items, total, err := a.cfg.Catalog.BrowseLibrary(r.Context(), access, sectionID, kind, sortBy, desc, offset, limit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	meta := make([]PlexMetadata, 0, len(items))
	for i := range items {
		meta = append(meta, a.summaryToPlexMetadata(r.Context(), access, items[i]))
	}

	writeContainer(w, r, MediaContainer{
		Size:                len(meta),
		TotalSize:           total,
		Offset:              offset,
		Identifier:          "com.plexapp.plugins.library",
		LibrarySectionID:    sectionID,
		LibrarySectionTitle: sectionTitle,
		Title1:              sectionTitle,
		ViewGroup:           itemKindToPlexType(kind),
		Metadata:            meta,
	})
}

func (a *Adapter) handleLibrarySectionRecentlyAdded(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	sectionID, err := strconv.ParseInt(r.PathValue("sectionId"), 10, 64)
	if err != nil || sectionID <= 0 {
		http.Error(w, "invalid sectionId", http.StatusBadRequest)
		return
	}
	access := userAccessFromPrincipal(principal)
	if !access.AllowsLibrary(sectionID) {
		writeCatalogError(w, catalog.ErrForbidden)
		return
	}

	offset := max(parseIntParam(r, "X-Plex-Container-Start", "X-Plex-Container-Start", 0), 0)
	limit := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", defaultSectionPageSize)
	if limit <= 0 {
		limit = defaultSectionPageSize
	}

	var sectionTitle string
	var defaultKind catalog.ItemKind
	if home, homeErr := a.cfg.Catalog.Home(r.Context(), access, 1); homeErr == nil {
		for _, v := range home.Views {
			if v.ID == sectionID {
				sectionTitle = v.Name
				defaultKind = defaultKindForLibrary(v.Kind)
				break
			}
		}
	}

	kind := defaultKind
	if rawType := strings.TrimSpace(r.URL.Query().Get("type")); rawType != "" {
		if parsed, ok := plexTypeParamToKind(rawType); ok {
			kind = parsed
		}
	}

	items, total, err := a.cfg.Catalog.BrowseLibrary(r.Context(), access, sectionID, kind, catalog.SortByAddedAt, true, offset, limit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	meta := make([]PlexMetadata, 0, len(items))
	for i := range items {
		meta = append(meta, a.summaryToPlexMetadata(r.Context(), access, items[i]))
	}

	writeContainer(w, r, MediaContainer{
		Size:                len(meta),
		TotalSize:           total,
		Offset:              offset,
		Identifier:          "com.plexapp.plugins.library",
		LibrarySectionID:    sectionID,
		LibrarySectionTitle: sectionTitle,
		Title1:              sectionTitle,
		Title2:              "Recently Added",
		ViewGroup:           itemKindToPlexType(kind),
		Metadata:            meta,
	})
}

func (a *Adapter) handleLibrarySectionOnDeck(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	sectionID, err := strconv.ParseInt(r.PathValue("sectionId"), 10, 64)
	if err != nil || sectionID <= 0 {
		http.Error(w, "invalid sectionId", http.StatusBadRequest)
		return
	}
	access := userAccessFromPrincipal(principal)
	if !access.AllowsLibrary(sectionID) {
		writeCatalogError(w, catalog.ErrForbidden)
		return
	}

	offset := max(parseIntParam(r, "X-Plex-Container-Start", "X-Plex-Container-Start", 0), 0)
	limit := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", defaultHubLimit)
	if limit <= 0 {
		limit = defaultHubLimit
	}

	fetchLimit := max(offset+limit, defaultHubLimit) * 4
	home, err := a.cfg.Catalog.Home(r.Context(), access, fetchLimit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	var sectionTitle string
	for _, v := range home.Views {
		if v.ID == sectionID {
			sectionTitle = v.Name
			break
		}
	}

	merged := mergeContinueWatching(home.Resume, home.NextUp, 0)
	filtered := make([]catalog.ItemSummary, 0, len(merged))
	for _, it := range merged {
		if it.LibraryID == sectionID {
			filtered = append(filtered, it)
		}
	}

	total := len(filtered)
	if offset >= len(filtered) {
		filtered = nil
	} else {
		filtered = filtered[offset:]
		if len(filtered) > limit {
			filtered = filtered[:limit]
		}
	}

	meta := make([]PlexMetadata, 0, len(filtered))
	for i := range filtered {
		meta = append(meta, a.summaryToPlexMetadata(r.Context(), access, filtered[i]))
	}

	writeContainer(w, r, MediaContainer{
		Size:                len(meta),
		TotalSize:           total,
		Offset:              offset,
		Identifier:          "com.plexapp.plugins.library",
		LibrarySectionID:    sectionID,
		LibrarySectionTitle: sectionTitle,
		Title1:              sectionTitle,
		Title2:              "On Deck",
		Metadata:            meta,
	})
}

func (a *Adapter) handleLibraryRecentlyAdded(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	access := userAccessFromPrincipal(principal)
	offset := max(parseIntParam(r, "X-Plex-Container-Start", "X-Plex-Container-Start", 0), 0)
	limit := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", defaultSectionPageSize)
	if limit <= 0 {
		limit = defaultSectionPageSize
	}

	var wantKind catalog.ItemKind
	if rawType := strings.TrimSpace(r.URL.Query().Get("type")); rawType != "" {
		if parsed, ok := plexTypeParamToKind(rawType); ok {
			wantKind = parsed
		}
	}

	fetchLimit := max(offset+limit, defaultSectionPageSize)
	if wantKind != "" {
		fetchLimit *= 4
	}
	home, err := a.cfg.Catalog.Home(r.Context(), access, fetchLimit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	items := home.Latest
	if wantKind != "" {
		filtered := make([]catalog.ItemSummary, 0, len(items))
		for _, it := range items {
			if it.Kind == wantKind {
				filtered = append(filtered, it)
			}
		}
		items = filtered
	}

	total := len(items)
	if offset >= len(items) {
		items = nil
	} else {
		items = items[offset:]
		if len(items) > limit {
			items = items[:limit]
		}
	}

	meta := make([]PlexMetadata, 0, len(items))
	for i := range items {
		meta = append(meta, a.summaryToPlexMetadata(r.Context(), access, items[i]))
	}

	writeContainer(w, r, MediaContainer{
		Size:       len(meta),
		TotalSize:  total,
		Offset:     offset,
		Identifier: "com.plexapp.plugins.library",
		Title1:     "Recently Added",
		Metadata:   meta,
	})
}

func (a *Adapter) handleLibraryOnDeck(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	access := userAccessFromPrincipal(principal)
	offset := max(parseIntParam(r, "X-Plex-Container-Start", "X-Plex-Container-Start", 0), 0)
	limit := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", defaultHubLimit)
	if limit <= 0 {
		limit = defaultHubLimit
	}

	fetchLimit := max(offset+limit, defaultHubLimit)
	home, err := a.cfg.Catalog.Home(r.Context(), access, fetchLimit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	items := mergeContinueWatching(home.Resume, home.NextUp, fetchLimit)
	total := len(items)
	if offset >= len(items) {
		items = nil
	} else {
		items = items[offset:]
		if len(items) > limit {
			items = items[:limit]
		}
	}

	meta := make([]PlexMetadata, 0, len(items))
	for i := range items {
		meta = append(meta, a.summaryToPlexMetadata(r.Context(), access, items[i]))
	}

	writeContainer(w, r, MediaContainer{
		Size:       len(meta),
		TotalSize:  total,
		Offset:     offset,
		Identifier: "com.plexapp.plugins.library",
		Title1:     "On Deck",
		Metadata:   meta,
	})
}

func (a *Adapter) handleHubs(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	access := userAccessFromPrincipal(principal)
	limit := parseHubLimit(r)

	home, err := a.cfg.Catalog.Home(r.Context(), access, limit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	var hubs []PlexHub

	cwItems := mergeContinueWatching(home.Resume, home.NextUp, limit)
	if len(cwItems) > 0 {
		hubs = append(hubs, a.buildContinueWatchingHub(r.Context(), access, cwItems))
	}

	if len(home.Latest) > 0 {
		latestMeta := make([]PlexMetadata, 0, len(home.Latest))
		for i := range home.Latest {
			latestMeta = append(latestMeta, a.summaryToPlexMetadata(r.Context(), access, home.Latest[i]))
		}
		hubs = append(hubs, PlexHub{
			Key:           "/hubs/recentlyAdded",
			Title:         "Recently Added",
			Type:          "mixed",
			HubIdentifier: "home.recentlyadded",
			Context:       "hub.recentlyAdded",
			Size:          len(latestMeta),
			Style:         "shelf",
			Metadata:      latestMeta,
		})
	}

	writeContainer(w, r, MediaContainer{
		Size:       len(hubs),
		Identifier: "com.plexapp.plugins.library",
		Hub:        hubs,
	})
}

func (a *Adapter) handleContinueWatching(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	access := userAccessFromPrincipal(principal)
	limit := parseHubLimit(r)

	home, err := a.cfg.Catalog.Home(r.Context(), access, limit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	cwItems := mergeContinueWatching(home.Resume, home.NextUp, limit)
	hub := a.buildContinueWatchingHub(r.Context(), access, cwItems)

	writeContainer(w, r, MediaContainer{
		Size:       1,
		Identifier: "com.plexapp.plugins.library",
		Hub:        []PlexHub{hub},
	})
}

// mergeContinueWatching performs an O(k) two-pointer merge of Home.Resume and
// Home.NextUp (both already sorted by UserState.LastPlayedUnix DESC by
// catalog.Service.Home) into a single Plex Continue Watching slice.
func mergeContinueWatching(resume, nextUp []catalog.ItemSummary, limit int) []catalog.ItemSummary {
	total := len(resume) + len(nextUp)
	if total == 0 {
		return nil
	}
	capHint := total
	if limit > 0 && capHint > limit {
		capHint = limit
	}
	merged := make([]catalog.ItemSummary, 0, capHint)
	seen := make(map[int64]struct{}, capHint)

	i, j := 0, 0
	for (i < len(resume) || j < len(nextUp)) && (limit <= 0 || len(merged) < limit) {
		var pick catalog.ItemSummary
		switch {
		case i >= len(resume):
			pick = nextUp[j]
			j++
		case j >= len(nextUp):
			pick = resume[i]
			i++
		case resume[i].UserState.LastPlayedUnix >= nextUp[j].UserState.LastPlayedUnix:
			pick = resume[i]
			i++
		default:
			pick = nextUp[j]
			j++
		}
		if _, dup := seen[pick.ID]; dup {
			continue
		}
		seen[pick.ID] = struct{}{}
		merged = append(merged, pick)
	}
	return merged
}

func (a *Adapter) buildContinueWatchingHub(ctx context.Context, access catalog.UserAccess, items []catalog.ItemSummary) PlexHub {
	meta := make([]PlexMetadata, 0, len(items))
	for i := range items {
		meta = append(meta, a.summaryToPlexMetadata(ctx, access, items[i]))
	}
	return PlexHub{
		HubKey:        "/hubs/continueWatching",
		Key:           "/hubs/continueWatching",
		Title:         "Continue Watching",
		Type:          "mixed",
		HubIdentifier: "home.continue",
		Context:       "hub.continueWatching",
		Size:          len(meta),
		Style:         "shelf",
		Metadata:      meta,
	}
}

func (a *Adapter) handleMetadata(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	itemID, err := parseRatingKey(r.PathValue("ratingKey"))
	if err != nil {
		http.Error(w, "invalid ratingKey", http.StatusBadRequest)
		return
	}
	access := userAccessFromPrincipal(principal)

	detail, err := a.cfg.Catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		if errors.Is(err, catalog.ErrForbidden) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !errors.Is(err, catalog.ErrNotFound) {
			writeCatalogError(w, err)
			return
		}
		// Fall back to CQRS ItemSummary when running without a detail repository.
		summary, sumErr := a.cfg.Catalog.GetItemSummary(r.Context(), access, itemID)
		if sumErr != nil {
			writeCatalogError(w, sumErr)
			return
		}
		meta := a.summaryToPlexMetadata(r.Context(), access, summary)
		writeContainer(w, r, MediaContainer{
			Size:             1,
			Identifier:       "com.plexapp.plugins.library",
			LibrarySectionID: summary.LibraryID,
			Metadata:         []PlexMetadata{meta},
		})
		return
	}

	meta := a.detailToPlexMetadata(r.Context(), access, detail)
	writeContainer(w, r, MediaContainer{
		Size:             1,
		Identifier:       "com.plexapp.plugins.library",
		LibrarySectionID: detail.LibraryID,
		Metadata:         []PlexMetadata{meta},
	})
}

func (a *Adapter) handleMetadataChildren(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	itemID, err := parseRatingKey(r.PathValue("ratingKey"))
	if err != nil {
		http.Error(w, "invalid ratingKey", http.StatusBadRequest)
		return
	}
	access := userAccessFromPrincipal(principal)

	parent, err := a.cfg.Catalog.GetItemSummary(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	var children []catalog.ItemSummary
	switch parent.Kind {
	case catalog.KindSeries:
		children, err = a.cfg.Catalog.SeriesDrillDown(r.Context(), access, parent.ID, 0)
	case catalog.KindSeason:
		seriesID := parent.SeriesID
		if seriesID == 0 {
			seriesID = parent.ParentID
		}
		children, err = a.cfg.Catalog.SeriesDrillDown(r.Context(), access, seriesID, parent.ID)
	case catalog.KindAlbum:
		children, err = a.cfg.Catalog.AlbumDrillDown(r.Context(), access, parent.ID)
	default:
		children = nil
	}
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	total := len(children)
	offset := max(parseIntParam(r, "X-Plex-Container-Start", "X-Plex-Container-Start", 0), 0)
	limit := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", 0)
	if offset >= len(children) {
		children = nil
	} else {
		children = children[offset:]
		if limit > 0 && len(children) > limit {
			children = children[:limit]
		}
	}

	meta := make([]PlexMetadata, 0, len(children))
	for i := range children {
		m := a.summaryToPlexMetadata(r.Context(), access, children[i])
		if m.ParentTitle == "" {
			m.ParentTitle = parent.Title
		}
		meta = append(meta, m)
	}

	viewGroup := "season"
	switch parent.Kind {
	case catalog.KindSeason:
		viewGroup = "episode"
	case catalog.KindAlbum:
		viewGroup = "track"
	}
	writeContainer(w, r, MediaContainer{
		Size:             len(meta),
		TotalSize:        total,
		Offset:           offset,
		Identifier:       "com.plexapp.plugins.library",
		LibrarySectionID: parent.LibraryID,
		Title1:           parent.Title,
		ViewGroup:        viewGroup,
		Metadata:         meta,
	})
}

func (a *Adapter) handleMetadataAllLeaves(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	itemID, err := parseRatingKey(r.PathValue("ratingKey"))
	if err != nil {
		http.Error(w, "invalid ratingKey", http.StatusBadRequest)
		return
	}
	access := userAccessFromPrincipal(principal)

	parent, err := a.cfg.Catalog.GetItemSummary(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	var leaves []catalog.ItemSummary
	switch parent.Kind {
	case catalog.KindSeries:
		children, drillErr := a.cfg.Catalog.SeriesDrillDown(r.Context(), access, parent.ID, 0)
		if drillErr != nil {
			writeCatalogError(w, drillErr)
			return
		}
		for _, ch := range children {
			switch ch.Kind {
			case catalog.KindEpisode:
				leaves = append(leaves, ch)
			case catalog.KindSeason:
				eps, epErr := a.cfg.Catalog.SeriesDrillDown(r.Context(), access, parent.ID, ch.ID)
				if epErr != nil {
					continue
				}
				leaves = append(leaves, eps...)
			}
		}
	case catalog.KindSeason:
		seriesID := parent.SeriesID
		if seriesID == 0 {
			seriesID = parent.ParentID
		}
		eps, drillErr := a.cfg.Catalog.SeriesDrillDown(r.Context(), access, seriesID, parent.ID)
		if drillErr != nil {
			writeCatalogError(w, drillErr)
			return
		}
		leaves = eps
	case catalog.KindAlbum:
		tracks, drillErr := a.cfg.Catalog.AlbumDrillDown(r.Context(), access, parent.ID)
		if drillErr != nil {
			writeCatalogError(w, drillErr)
			return
		}
		leaves = tracks
	}

	total := len(leaves)
	offset := max(parseIntParam(r, "X-Plex-Container-Start", "X-Plex-Container-Start", 0), 0)
	limit := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", 0)
	if offset >= len(leaves) {
		leaves = nil
	} else {
		leaves = leaves[offset:]
		if limit > 0 && len(leaves) > limit {
			leaves = leaves[:limit]
		}
	}

	meta := make([]PlexMetadata, 0, len(leaves))
	for i := range leaves {
		m := a.summaryToPlexMetadata(r.Context(), access, leaves[i])
		if parent.Kind == catalog.KindSeries && m.GrandparentTitle == "" {
			m.GrandparentTitle = parent.Title
		}
		if parent.Kind == catalog.KindAlbum && m.ParentTitle == "" {
			m.ParentTitle = parent.Title
		}
		meta = append(meta, m)
	}

	viewGroup := "episode"
	if parent.Kind == catalog.KindAlbum {
		viewGroup = "track"
	}
	writeContainer(w, r, MediaContainer{
		Size:             len(meta),
		TotalSize:        total,
		Offset:           offset,
		Identifier:       "com.plexapp.plugins.library",
		LibrarySectionID: parent.LibraryID,
		Title1:           parent.Title,
		ViewGroup:        viewGroup,
		Metadata:         meta,
	})
}

func (a *Adapter) handleSearch(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil {
		http.Error(w, "catalog service unavailable", http.StatusServiceUnavailable)
		return
	}
	access := userAccessFromPrincipal(principal)
	query := strings.TrimSpace(r.URL.Query().Get("query"))

	limit := parseIntParam(r, "X-Plex-Container-Size", "limit", defaultSearchLimit)
	if limit <= 0 {
		limit = defaultSearchLimit
	}

	var kinds []catalog.ItemKind
	if rawType := strings.TrimSpace(r.URL.Query().Get("type")); rawType != "" {
		if parsed, ok := plexTypeParamToKind(rawType); ok {
			kinds = []catalog.ItemKind{parsed}
		}
	}

	items, err := a.cfg.Catalog.Search(r.Context(), access, query, kinds, limit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	meta := make([]PlexMetadata, 0, len(items))
	for i := range items {
		meta = append(meta, a.summaryToPlexMetadata(r.Context(), access, items[i]))
	}

	writeContainer(w, r, MediaContainer{
		Size:       len(meta),
		Identifier: "com.plexapp.plugins.library",
		Metadata:   meta,
	})
}

// --- Mapping helpers ---

func (a *Adapter) summaryToPlexMetadata(ctx context.Context, access catalog.UserAccess, it catalog.ItemSummary) PlexMetadata {
	rk := strconv.FormatInt(it.ID, 10)
	key := "/library/metadata/" + rk
	if it.Kind.IsContainer() {
		key = key + "/children"
	}

	m := PlexMetadata{
		RatingKey:             rk,
		Key:                   key,
		Type:                  itemKindToPlexType(it.Kind),
		Title:                 it.Title,
		TitleSort:             it.SortTitle,
		OriginalTitle:         it.OriginalTitle,
		Year:                  int(it.ReleaseYear),
		OriginallyAvailableAt: it.PremiereDate,
		Rating:                it.CommunityRating,
		Duration:              it.DurationMS,
		ViewOffset:            it.UserState.PositionMS,
		ViewCount:             it.UserState.PlayCount,
		LastViewedAt:          unixToSeconds(it.UserState.LastPlayedUnix),
		AddedAt:               unixToSeconds(it.AddedAtUnix),
		LibrarySectionID:      it.LibraryID,
	}

	if it.UserState.Watched && m.ViewCount == 0 {
		m.ViewCount = 1
	}
	if it.PosterBlobKey != "" {
		m.Thumb = "/library/metadata/" + rk + "/thumb"
	}
	if it.BackdropBlobKey != "" {
		m.Art = "/library/metadata/" + rk + "/art"
	}

	switch it.Kind {
	case catalog.KindSeason:
		m.Index = it.GroupNum
		if it.ParentID > 0 {
			m.ParentRatingKey = strconv.FormatInt(it.ParentID, 10)
			m.ParentKey = "/library/metadata/" + m.ParentRatingKey
		} else if it.SeriesID > 0 {
			m.ParentRatingKey = strconv.FormatInt(it.SeriesID, 10)
			m.ParentKey = "/library/metadata/" + m.ParentRatingKey
		}
	case catalog.KindEpisode:
		m.Index = it.ItemNum
		m.ParentIndex = it.GroupNum
		if it.ParentID > 0 {
			m.ParentRatingKey = strconv.FormatInt(it.ParentID, 10)
			m.ParentKey = "/library/metadata/" + m.ParentRatingKey
		}
		if it.SeriesID > 0 {
			m.GrandparentRatingKey = strconv.FormatInt(it.SeriesID, 10)
			m.GrandparentKey = "/library/metadata/" + m.GrandparentRatingKey
			if a.cfg.Catalog != nil {
				if series, err := a.cfg.Catalog.GetItemSummary(ctx, access, it.SeriesID); err == nil {
					m.GrandparentTitle = series.Title
				}
			}
		}
	case catalog.KindTrack:
		m.Index = it.ItemNum
		m.ParentIndex = it.GroupNum
		if it.ParentID > 0 {
			m.ParentRatingKey = strconv.FormatInt(it.ParentID, 10)
			m.ParentKey = "/library/metadata/" + m.ParentRatingKey
		}
	}

	return m
}

func (a *Adapter) detailToPlexMetadata(ctx context.Context, access catalog.UserAccess, d *catalog.ItemDetail) PlexMetadata {
	m := a.summaryToPlexMetadata(ctx, access, d.ItemSummary)
	m.Summary = d.Overview
	m.Tagline = d.Tagline
	if len(d.Studios) > 0 {
		m.Studio = d.Studios[0]
	}

	for _, g := range d.Genres {
		if g != "" {
			m.Genre = append(m.Genre, PlexTag{Tag: g})
		}
	}

	for _, ent := range d.Entities {
		switch strings.ToLower(ent.Kind) {
		case "genre":
			if len(d.Genres) == 0 && ent.Name != "" {
				m.Genre = append(m.Genre, PlexTag{Tag: ent.Name})
			}
		case "person":
			switch strings.ToLower(ent.Role) {
			case "director":
				m.Director = append(m.Director, PlexTag{Tag: ent.Name})
			case "writer":
				m.Writer = append(m.Writer, PlexTag{Tag: ent.Name})
			default:
				m.Role = append(m.Role, PlexTag{Tag: ent.Name, Role: ent.CharacterName})
			}
		}
	}

	if len(d.ExternalIDs) > 0 {
		keys := make([]string, 0, len(d.ExternalIDs))
		for k := range d.ExternalIDs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if v := d.ExternalIDs[k]; v != "" {
				m.Guid = append(m.Guid, PlexGUID{ID: k + "://" + v})
			}
		}
	}

	for _, mk := range d.Markers {
		m.Marker = append(m.Marker, PlexMarker{
			Type:        mk.Kind,
			StartTimeMS: mk.StartMS,
			EndTimeMS:   mk.EndMS,
		})
	}

	for _, ver := range d.Versions {
		if len(ver.Assets) == 0 {
			continue
		}
		pm := PlexMedia{
			ID: ver.ID,
		}
		for _, asset := range ver.Assets {
			if pm.ID == 0 {
				pm.ID = asset.ID
			}
			if pm.Duration == 0 {
				pm.Duration = asset.DurationMS
			}
			if pm.Bitrate == 0 && asset.BitrateBPS > 0 {
				pm.Bitrate = asset.BitrateBPS / 1000
			}
			if pm.Container == "" {
				pm.Container = asset.Container
			}

			part := PlexPart{
				ID:        asset.ID,
				Key:       fmt.Sprintf("/library/parts/%d/file", asset.ID),
				Duration:  asset.DurationMS,
				File:      asset.RelPath,
				Size:      asset.FileSize,
				Container: asset.Container,
			}

			for i, st := range asset.Streams {
				stType := 0
				streamKey := ""
				switch strings.ToLower(st.Kind) {
				case "video":
					stType = 1
					if pm.Width == 0 {
						pm.Width = st.Width
						pm.Height = st.Height
						pm.VideoCodec = st.Codec
						pm.VideoResolution = videoResolutionLabel(st.Height)
					}
				case "audio":
					stType = 2
					if pm.AudioCodec == "" || st.IsDefault {
						pm.AudioCodec = st.Codec
						pm.AudioChannels = st.Channels
					}
				case "subtitle":
					stType = 3
					if st.IsExternal || st.BlobKey != "" {
						streamKey = fmt.Sprintf("/library/streams/%d/%d", asset.ID, st.StreamIndex)
					}
				}
				part.Stream = append(part.Stream, PlexStream{
					ID:           int32(i + 1),
					StreamType:   stType,
					Index:        st.StreamIndex,
					Codec:        st.Codec,
					Key:          streamKey,
					Language:     st.Language,
					LanguageCode: st.Language,
					DisplayTitle: st.Title,
					Profile:      st.Profile,
					Width:        st.Width,
					Height:       st.Height,
					BitDepth:     st.BitDepth,
					Channels:     st.Channels,
					Default:      st.IsDefault,
					Forced:       st.IsForced,
				})
			}

			pm.Part = append(pm.Part, part)
		}
		m.Media = append(m.Media, pm)
	}

	return m
}

func parseHubLimit(r *http.Request) int {
	if r.URL != nil {
		if raw := strings.TrimSpace(r.URL.Query().Get("count")); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				return n
			}
		}
	}
	if n := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", 0); n > 0 {
		return n
	}
	return defaultHubLimit
}

func libraryKindToPlexType(k catalog.LibraryKind) string {
	switch k {
	case catalog.LibraryKindTV:
		return "show"
	case catalog.LibraryKindMusic:
		return "artist"
	default:
		return "movie"
	}
}

func defaultKindForLibrary(k catalog.LibraryKind) catalog.ItemKind {
	switch k {
	case catalog.LibraryKindMovie:
		return catalog.KindMovie
	case catalog.LibraryKindTV:
		return catalog.KindSeries
	case catalog.LibraryKindMusic:
		return catalog.KindAlbum
	default:
		return ""
	}
}

func itemKindToPlexType(k catalog.ItemKind) string {
	switch k {
	case catalog.KindMovie:
		return "movie"
	case catalog.KindSeries:
		return "show"
	case catalog.KindSeason:
		return "season"
	case catalog.KindEpisode:
		return "episode"
	case catalog.KindAlbum:
		return "album"
	case catalog.KindTrack:
		return "track"
	default:
		return "clip"
	}
}

func plexTypeParamToKind(raw string) (catalog.ItemKind, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "movie":
		return catalog.KindMovie, true
	case "2", "show", "series":
		return catalog.KindSeries, true
	case "3", "season":
		return catalog.KindSeason, true
	case "4", "episode":
		return catalog.KindEpisode, true
	case "9", "album":
		return catalog.KindAlbum, true
	case "10", "track":
		return catalog.KindTrack, true
	default:
		return "", false
	}
}

func parsePlexSort(raw string) (catalog.SortField, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return catalog.SortBySortTitle, false
	}
	fieldPart := raw
	desc := false
	if idx := strings.IndexByte(raw, ':'); idx >= 0 {
		fieldPart = raw[:idx]
		desc = strings.EqualFold(raw[idx+1:], "desc")
	}
	switch strings.ToLower(fieldPart) {
	case "addedat":
		return catalog.SortByAddedAt, desc
	case "originallyavailableat", "year":
		return catalog.SortByPremiereDate, desc
	case "rating", "audiencerating":
		return catalog.SortByCommunityRating, desc
	default:
		return catalog.SortBySortTitle, desc
	}
}

func videoResolutionLabel(height int32) string {
	switch {
	case height >= 2160:
		return "4k"
	case height >= 1080:
		return "1080"
	case height >= 720:
		return "720"
	case height >= 480:
		return "480"
	case height > 0:
		return "sd"
	default:
		return ""
	}
}

func writeCatalogError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, catalog.ErrForbidden):
		http.Error(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, catalog.ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	default:
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}
