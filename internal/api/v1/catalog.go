package apiv1

import (
	"errors"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

// ItemPageResponse wraps a paginated slice of protocol-neutral ItemSummary records.
type ItemPageResponse struct {
	Items  []catalog.ItemSummary `json:"items"`
	Total  int                   `json:"total"`
	Offset int                   `json:"offset"`
	Limit  int                   `json:"limit"`
}

// ItemListResponse wraps an unpaginated list of ItemSummary records.
type ItemListResponse struct {
	Items []catalog.ItemSummary `json:"items"`
	Total int                   `json:"total"`
}

func (h *Handler) handleHome(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "catalog service unavailable")
		return
	}
	limit, ok := parseIntQuery(r, "limit", 20, 1, 100)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid limit parameter")
		return
	}
	access := userAccessFromPrincipal(principal)
	res, err := h.catalog.Home(r.Context(), access, limit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if res.Views == nil {
		res.Views = []catalog.LibraryView{}
	}
	if res.Resume == nil {
		res.Resume = []catalog.ItemSummary{}
	}
	if res.NextUp == nil {
		res.NextUp = []catalog.ItemSummary{}
	}
	if res.Latest == nil {
		res.Latest = []catalog.ItemSummary{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleLibraryItems(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "catalog service unavailable")
		return
	}
	libraryID, ok := parsePositiveID(r.PathValue("libraryId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid libraryId")
		return
	}
	offset, ok := parseIntQuery(r, "offset", 0, 0, 1_000_000)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid offset parameter")
		return
	}
	limit, ok := parseIntQuery(r, "limit", 50, 1, 500)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid limit parameter")
		return
	}

	kind := catalog.ItemKind(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind"))))
	sortBy, ok := parseSortField(r.URL.Query().Get("sort_by"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "unsupported sort_by parameter")
		return
	}
	desc := parseDescending(r)

	access := userAccessFromPrincipal(principal)
	items, total, err := h.catalog.BrowseLibrary(r.Context(), access, libraryID, kind, sortBy, desc, offset, limit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if items == nil {
		items = []catalog.ItemSummary{}
	}
	writeJSON(w, http.StatusOK, ItemPageResponse{
		Items:  items,
		Total:  total,
		Offset: offset,
		Limit:  limit,
	})
}

func (h *Handler) handleSeriesSeasons(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "catalog service unavailable")
		return
	}
	seriesID, ok := parsePositiveID(r.PathValue("seriesId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid seriesId")
		return
	}
	access := userAccessFromPrincipal(principal)
	items, err := h.catalog.SeriesDrillDown(r.Context(), access, seriesID, 0)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if items == nil {
		items = []catalog.ItemSummary{}
	}
	writeJSON(w, http.StatusOK, ItemListResponse{
		Items: items,
		Total: len(items),
	})
}

func (h *Handler) handleSeriesEpisodes(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "catalog service unavailable")
		return
	}
	seriesID, ok := parsePositiveID(r.PathValue("seriesId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid seriesId")
		return
	}

	access := userAccessFromPrincipal(principal)
	rawSeason := strings.TrimSpace(r.URL.Query().Get("season_id"))
	if rawSeason != "" {
		seasonID, ok := parsePositiveID(rawSeason)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid season_id parameter")
			return
		}
		items, err := h.catalog.SeriesDrillDown(r.Context(), access, seriesID, seasonID)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		if items == nil {
			items = []catalog.ItemSummary{}
		}
		writeJSON(w, http.StatusOK, ItemListResponse{
			Items: items,
			Total: len(items),
		})
		return
	}

	// No season_id specified: gather all episodes across every visible season in display order.
	topLevel, err := h.catalog.SeriesDrillDown(r.Context(), access, seriesID, 0)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	episodes := make([]catalog.ItemSummary, 0)
	for _, entry := range topLevel {
		if entry.Kind == catalog.KindEpisode {
			episodes = append(episodes, entry)
			continue
		}
		if entry.Kind == catalog.KindSeason {
			seasonEps, err := h.catalog.SeriesDrillDown(r.Context(), access, seriesID, entry.ID)
			if err != nil {
				if errors.Is(err, catalog.ErrForbidden) || errors.Is(err, catalog.ErrNotFound) {
					continue
				}
				writeCatalogError(w, err)
				return
			}
			episodes = append(episodes, seasonEps...)
		}
	}
	writeJSON(w, http.StatusOK, ItemListResponse{
		Items: episodes,
		Total: len(episodes),
	})
}

func (h *Handler) handleGetItem(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "catalog service unavailable")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}
	access := userAccessFromPrincipal(principal)
	detail, err := h.catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			sum, sumErr := h.catalog.GetItemSummary(r.Context(), access, itemID)
			if sumErr == nil {
				writeJSON(w, http.StatusOK, &catalog.ItemDetail{ItemSummary: sum})
				return
			}
			writeCatalogError(w, sumErr)
			return
		}
		writeCatalogError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h *Handler) handleSearch(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "catalog service unavailable")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		q = strings.TrimSpace(r.URL.Query().Get("query"))
	}
	limit, ok := parseIntQuery(r, "limit", 25, 1, 100)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid limit parameter")
		return
	}
	if q == "" {
		writeJSON(w, http.StatusOK, ItemListResponse{Items: []catalog.ItemSummary{}, Total: 0})
		return
	}

	kinds := parseItemKinds(r)
	access := userAccessFromPrincipal(principal)
	items, err := h.catalog.Search(r.Context(), access, q, kinds, limit)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if items == nil {
		items = []catalog.ItemSummary{}
	}
	writeJSON(w, http.StatusOK, ItemListResponse{
		Items: items,
		Total: len(items),
	})
}

func parseSortField(raw string) (catalog.SortField, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "sort_title", "title":
		return catalog.SortBySortTitle, true
	case "added_at":
		return catalog.SortByAddedAt, true
	case "premiere_date":
		return catalog.SortByPremiereDate, true
	case "community_rating":
		return catalog.SortByCommunityRating, true
	default:
		return "", false
	}
}

func parseDescending(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("order")), "desc") {
		return true
	}
	desc := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("desc")))
	return desc == "true" || desc == "1"
}

func parseItemKinds(r *http.Request) []catalog.ItemKind {
	var kinds []catalog.ItemKind
	for _, key := range []string{"kinds", "kind"} {
		for _, val := range r.URL.Query()[key] {
			for part := range strings.SplitSeq(val, ",") {
				k := strings.ToLower(strings.TrimSpace(part))
				if k != "" {
					kinds = append(kinds, catalog.ItemKind(k))
				}
			}
		}
	}
	return kinds
}
