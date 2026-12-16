package apiv1

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

const (
	defaultPosterSignWidth   = 480
	defaultBackdropSignWidth = 1920
	defaultPortraitSignWidth = 240
	defaultArtworkQuality    = 85
)

// ItemPageResponse wraps a paginated slice of protocol-neutral ItemSummary records.
type ItemPageResponse struct {
	Items      []catalog.ItemSummary `json:"items"`
	Total      int                   `json:"total"`
	Offset     int                   `json:"offset"`
	Limit      int                   `json:"limit"`
	NextCursor string                `json:"next_cursor,omitempty"`
}

// ItemListResponse wraps an unpaginated list of ItemSummary records.
type ItemListResponse struct {
	Items []catalog.ItemSummary `json:"items"`
	Total int                   `json:"total"`
}

func (h *Handler) blobTicketTTL() time.Duration {
	if h.ticketTTL > 0 && h.ticketTTL < ticket.DefaultBlobTTL {
		return h.ticketTTL
	}
	return ticket.DefaultBlobTTL
}

func blobClaimsForPrincipal(principal identity.Principal) ticket.BlobClaims {
	return ticket.BlobClaims{
		UserID:        principal.User.ID,
		SessionID:     principal.SessionID,
		PolicyVersion: principal.User.PolicyVersion,
		AuthGen:       principal.User.AuthGen,
	}
}

func (h *Handler) signItemSummary(principal identity.Principal, item *catalog.ItemSummary) {
	if h.mediaPlane == nil || item == nil {
		return
	}
	claims := blobClaimsForPrincipal(principal)
	ttl := h.blobTicketTTL()
	if item.PosterBlobKey != "" {
		if u, err := h.mediaPlane.SignedImageURL(item.PosterBlobKey, defaultPosterSignWidth, 0, defaultArtworkQuality, claims, ttl); err == nil {
			item.PosterURL = u
		}
	}
	if item.BackdropBlobKey != "" {
		if u, err := h.mediaPlane.SignedImageURL(item.BackdropBlobKey, defaultBackdropSignWidth, 0, defaultArtworkQuality, claims, ttl); err == nil {
			item.BackdropURL = u
		}
	}
}

func (h *Handler) signItemSummaries(principal identity.Principal, items []catalog.ItemSummary) {
	if h.mediaPlane == nil || len(items) == 0 {
		return
	}
	for i := range items {
		h.signItemSummary(principal, &items[i])
	}
}

func (h *Handler) signItemDetail(principal identity.Principal, detail *catalog.ItemDetail) {
	if h.mediaPlane == nil || detail == nil {
		return
	}
	h.signItemSummary(principal, &detail.ItemSummary)

	claims := blobClaimsForPrincipal(principal)
	ttl := h.blobTicketTTL()

	artworkURLs := make(map[string]string, 2)
	if detail.PosterURL != "" {
		artworkURLs["poster"] = detail.PosterURL
	}
	if detail.BackdropURL != "" {
		artworkURLs["backdrop"] = detail.BackdropURL
	}
	if len(artworkURLs) > 0 {
		detail.ArtworkURLs = artworkURLs
	}

	// Copy detail.Entities lazily before writing per-principal signed URLs so the
	// shared immutable DetailCache slice is never mutated in place.
	var signedEntities []catalog.EntityCredit
	for i := range detail.Entities {
		if detail.Entities[i].ImageBlobKey != "" {
			if u, err := h.mediaPlane.SignedImageURL(detail.Entities[i].ImageBlobKey, defaultPortraitSignWidth, 0, defaultArtworkQuality, claims, ttl); err == nil {
				if signedEntities == nil {
					signedEntities = slices.Clone(detail.Entities)
				}
				signedEntities[i].ImageURL = u
			}
		}
	}
	if signedEntities != nil {
		detail.Entities = signedEntities
	}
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
	h.signItemSummaries(principal, res.Resume)
	h.signItemSummaries(principal, res.NextUp)
	h.signItemSummaries(principal, res.Latest)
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

	genres := parseStringListQuery(r, "genre")
	tags := parseStringListQuery(r, "tag")
	years, ok := parseYearsQuery(r, "year")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid year parameter")
		return
	}
	yearMin, ok := parseOptionalYearQuery(r, "year_min")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid year_min parameter")
		return
	}
	yearMax, ok := parseOptionalYearQuery(r, "year_max")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid year_max parameter")
		return
	}
	if yearMin != nil && yearMax != nil && *yearMin > *yearMax {
		writeError(w, http.StatusBadRequest, "invalid_request", "year_min must not exceed year_max")
		return
	}
	codec := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("codec")))
	minHeight, ok := parseOptionalHeightQuery(r, "min_height")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid min_height parameter")
		return
	}
	maxHeight, ok := parseOptionalHeightQuery(r, "max_height")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid max_height parameter")
		return
	}
	if minHeight > 0 && maxHeight > 0 && minHeight > maxHeight {
		writeError(w, http.StatusBadRequest, "invalid_request", "min_height must not exceed max_height")
		return
	}
	watched, ok := parseOptionalBoolQuery(r, "watched")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid watched parameter")
		return
	}
	favorite, ok := parseOptionalBoolQuery(r, "favorite")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid favorite parameter")
		return
	}
	startsWith := strings.TrimSpace(r.URL.Query().Get("starts_with"))

	skipTotalParam, ok := parseOptionalBoolQuery(r, "skip_total")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid skip_total parameter")
		return
	}
	skipTotal := skipTotalParam != nil && *skipTotalParam

	rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	rawAfterID := strings.TrimSpace(r.URL.Query().Get("after_id"))
	rawAfterSortKey := r.URL.Query().Get("after_sort_key")
	var (
		afterSortKey string
		afterID      int64
	)
	if rawCursor != "" {
		if rawAfterID != "" || rawAfterSortKey != "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "cursor cannot be combined with after_id or after_sort_key")
			return
		}
		k, id, valid := catalog.DecodeBrowseCursor(rawCursor)
		if !valid {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid cursor parameter")
			return
		}
		afterSortKey = k
		afterID = id
	} else if rawAfterID != "" {
		id, valid := parsePositiveID(rawAfterID)
		if !valid {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid after_id parameter")
			return
		}
		afterID = id
		afterSortKey = rawAfterSortKey
	} else if rawAfterSortKey != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "after_sort_key requires after_id")
		return
	}
	if afterID > 0 && !catalog.ValidateBrowseCursorKey(sortBy, afterSortKey) {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid after_sort_key for sort_by")
		return
	}

	hasFacetFilter := len(genres) > 0 ||
		len(tags) > 0 ||
		len(years) > 0 ||
		yearMin != nil ||
		yearMax != nil ||
		codec != "" ||
		minHeight > 0 ||
		maxHeight > 0 ||
		watched != nil ||
		favorite != nil ||
		startsWith != ""

	useKeysetOrSkipTotal := afterID > 0 || skipTotal

	access := userAccessFromPrincipal(principal)
	var (
		items   []catalog.ItemSummary
		total   int
		hasMore bool
		err     error
	)
	if !hasFacetFilter && !useKeysetOrSkipTotal {
		items, total, err = h.catalog.BrowseLibrary(r.Context(), access, libraryID, kind, sortBy, desc, offset, limit)
		hasMore = offset+len(items) < total
	} else {
		if !access.AllowsLibrary(libraryID) {
			writeCatalogError(w, catalog.ErrForbidden)
			return
		}
		var kinds []catalog.ItemKind
		if kind != "" {
			kinds = []catalog.ItemKind{kind}
		}
		queryLimit := limit
		if useKeysetOrSkipTotal {
			queryLimit = limit + 1
		}
		lt := catalog.LongTailFilter{
			LibraryIDs:     []int64{libraryID},
			Kinds:          kinds,
			Genres:         genres,
			Tags:           tags,
			Years:          years,
			YearMin:        yearMin,
			YearMax:        yearMax,
			Codec:          codec,
			MinHeight:      minHeight,
			MaxHeight:      maxHeight,
			Watched:        watched,
			Favorite:       favorite,
			NameStartsWith: startsWith,
			SortBy:         sortBy,
			Desc:           desc,
			Offset:         offset,
			Limit:          queryLimit,
			AfterSortKey:   afterSortKey,
			AfterID:        afterID,
			SkipTotal:      skipTotal,
		}
		items, total, err = h.catalog.QueryLongTail(r.Context(), access, lt)
		if err == nil {
			if useKeysetOrSkipTotal {
				if len(items) > limit {
					hasMore = true
					items = items[:limit]
				}
			} else {
				hasMore = offset+len(items) < total
			}
		}
	}
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	if items == nil {
		items = []catalog.ItemSummary{}
	}
	var nextCursor string
	if hasMore && len(items) > 0 {
		nextCursor = catalog.EncodeBrowseCursor(sortBy, items[len(items)-1])
	}
	h.signItemSummaries(principal, items)
	writeJSON(w, http.StatusOK, ItemPageResponse{
		Items:      items,
		Total:      total,
		Offset:     offset,
		Limit:      limit,
		NextCursor: nextCursor,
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
	h.signItemSummaries(principal, items)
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
		h.signItemSummaries(principal, items)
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
	h.signItemSummaries(principal, episodes)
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
				det := &catalog.ItemDetail{ItemSummary: sum}
				h.signItemDetail(principal, det)
				writeJSON(w, http.StatusOK, det)
				return
			}
			writeCatalogError(w, sumErr)
			return
		}
		writeCatalogError(w, err)
		return
	}
	h.signItemDetail(principal, detail)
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
	h.signItemSummaries(principal, items)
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

const (
	minValidYear   = 1800
	maxValidYear   = 2200
	maxValidHeight = 32768
)

func parseStringListQuery(r *http.Request, name string) []string {
	var out []string
	for _, val := range r.URL.Query()[name] {
		for part := range strings.SplitSeq(val, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func parseYearsQuery(r *http.Request, name string) ([]int16, bool) {
	var out []int16
	for _, val := range r.URL.Query()[name] {
		for part := range strings.SplitSeq(val, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			v, err := strconv.Atoi(trimmed)
			if err != nil || v < minValidYear || v > maxValidYear {
				return nil, false
			}
			out = append(out, int16(v))
		}
	}
	return out, true
}

func parseOptionalYearQuery(r *http.Request, name string) (*int16, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return nil, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minValidYear || v > maxValidYear {
		return nil, false
	}
	y := int16(v)
	return &y, true
}

func parseOptionalHeightQuery(r *http.Request, name string) (int32, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 || v > maxValidHeight {
		return 0, false
	}
	return int32(v), true
}

func parseOptionalBoolQuery(r *http.Request, name string) (*bool, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return nil, true
	}
	switch strings.ToLower(raw) {
	case "true", "1":
		b := true
		return &b, true
	case "false", "0":
		b := false
		return &b, true
	default:
		return nil, false
	}
}
