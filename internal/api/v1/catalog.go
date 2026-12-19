package apiv1

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/api/httpedge"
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
	Letters    []string              `json:"letters,omitempty"`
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

func (h *Handler) handleHome(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (catalog.HomeResult, error) {
	if h.catalog == nil {
		return catalog.HomeResult{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	limit, ok := httpedge.ParseIntQuery(r, "limit", 20, 1, 100)
	if !ok {
		return catalog.HomeResult{}, httpedge.BadRequest("invalid limit parameter")
	}
	res, err := h.catalog.Home(r.Context(), userAccessFromPrincipal(principal), limit)
	if err != nil {
		return catalog.HomeResult{}, err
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
	return res, nil
}

func (h *Handler) handleLibraryItems(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (ItemPageResponse, error) {
	if h.catalog == nil {
		return ItemPageResponse{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	libraryID, ok := httpedge.ParsePositiveID(r.PathValue("libraryId"))
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid libraryId")
	}
	offset, ok := httpedge.ParseIntQuery(r, "offset", 0, 0, 1_000_000)
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid offset parameter")
	}
	limit, ok := httpedge.ParseIntQuery(r, "limit", 50, 1, 500)
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid limit parameter")
	}

	kind := catalog.ItemKind(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind"))))
	sortBy, ok := parseSortField(r.URL.Query().Get("sort_by"))
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("unsupported sort_by parameter")
	}
	desc := parseDescending(r)

	genres := parseStringListQuery(r, "genre")
	tags := parseStringListQuery(r, "tag")
	years, ok := parseYearsQuery(r, "year")
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid year parameter")
	}
	yearMin, ok := parseOptionalYearQuery(r, "year_min")
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid year_min parameter")
	}
	yearMax, ok := parseOptionalYearQuery(r, "year_max")
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid year_max parameter")
	}
	if yearMin != nil && yearMax != nil && *yearMin > *yearMax {
		return ItemPageResponse{}, httpedge.BadRequest("year_min must not exceed year_max")
	}
	codec := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("codec")))
	minHeight, ok := parseOptionalHeightQuery(r, "min_height")
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid min_height parameter")
	}
	maxHeight, ok := parseOptionalHeightQuery(r, "max_height")
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid max_height parameter")
	}
	if minHeight > 0 && maxHeight > 0 && minHeight > maxHeight {
		return ItemPageResponse{}, httpedge.BadRequest("min_height must not exceed max_height")
	}
	videoRange, ok := parseOptionalVideoRangeQuery(r, "video_range")
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid video_range parameter")
	}
	watched, ok := parseOptionalBoolQuery(r, "watched")
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid watched parameter")
	}
	favorite, ok := parseOptionalBoolQuery(r, "favorite")
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid favorite parameter")
	}
	startsWith := strings.TrimSpace(r.URL.Query().Get("starts_with"))
	pinyinParam, ok := parseOptionalBoolQuery(r, "pinyin")
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid pinyin parameter")
	}
	pinyin := pinyinParam != nil && *pinyinParam
	startLetter := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("start_letter")))
	if startLetter != "" && (!pinyin || sortBy != catalog.SortBySortTitle || startsWith != "" ||
		len(startLetter) != 1 || (startLetter != "#" && (startLetter[0] < 'A' || startLetter[0] > 'Z'))) {
		return ItemPageResponse{}, httpedge.BadRequest("invalid start_letter parameter")
	}

	skipTotalParam, ok := parseOptionalBoolQuery(r, "skip_total")
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid skip_total parameter")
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
			return ItemPageResponse{}, httpedge.BadRequest("cursor cannot be combined with after_id or after_sort_key")
		}
		k, id, valid := catalog.DecodeBrowseCursor(rawCursor)
		if !valid {
			return ItemPageResponse{}, httpedge.BadRequest("invalid cursor parameter")
		}
		afterSortKey = k
		afterID = id
	} else if rawAfterID != "" {
		id, valid := httpedge.ParsePositiveID(rawAfterID)
		if !valid {
			return ItemPageResponse{}, httpedge.BadRequest("invalid after_id parameter")
		}
		afterID = id
		afterSortKey = rawAfterSortKey
	} else if rawAfterSortKey != "" {
		return ItemPageResponse{}, httpedge.BadRequest("after_sort_key requires after_id")
	}
	if afterID > 0 && !catalog.ValidateBrowseCursorKey(sortBy, afterSortKey) {
		return ItemPageResponse{}, httpedge.BadRequest("invalid after_sort_key for sort_by")
	}

	hasFacetFilter := len(genres) > 0 ||
		len(tags) > 0 ||
		len(years) > 0 ||
		yearMin != nil ||
		yearMax != nil ||
		codec != "" ||
		minHeight > 0 ||
		maxHeight > 0 ||
		videoRange != "" ||
		watched != nil ||
		favorite != nil ||
		startsWith != "" ||
		pinyin

	useKeysetOrSkipTotal := afterID > 0 || skipTotal

	access := userAccessFromPrincipal(principal)
	var (
		items   []catalog.ItemSummary
		letters []string
		total   int
		hasMore bool
		err     error
	)
	if !hasFacetFilter && !useKeysetOrSkipTotal {
		items, total, err = h.catalog.BrowseLibrary(r.Context(), access, libraryID, kind, sortBy, desc, offset, limit)
		hasMore = offset+len(items) < total
	} else {
		if !access.AllowsLibrary(libraryID) {
			return ItemPageResponse{}, catalog.ErrForbidden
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
			Codec:                 codec,
			MinHeight:             minHeight,
			MaxHeight:             maxHeight,
			VideoRange:            videoRange,
			AggregateSeriesHeight: minHeight > 0 || videoRange != "",
			Watched:               watched,
			Favorite:       favorite,
			NameStartsWith: startsWith,
			Pinyin:         pinyin,
			StartLetter:    startLetter,
			SortBy:         sortBy,
			Desc:           desc,
			Offset:         offset,
			Limit:          queryLimit,
			AfterSortKey:   afterSortKey,
			AfterID:        afterID,
			SkipTotal:      skipTotal,
		}
		items, total, err = h.catalog.QueryLongTail(r.Context(), access, lt)
		if err == nil && pinyin && !useKeysetOrSkipTotal {
			letters, err = h.catalog.CatalogLetters(r.Context(), access, lt)
		}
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
		return ItemPageResponse{}, err
	}
	if items == nil {
		items = []catalog.ItemSummary{}
	}
	var nextCursor string
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		if pinyin && sortBy == catalog.SortBySortTitle {
			nextCursor = catalog.EncodePinyinBrowseCursor(last)
		} else {
			nextCursor = catalog.EncodeBrowseCursor(sortBy, last)
		}
	}
	h.signItemSummaries(principal, items)
	return ItemPageResponse{
		Items:      items,
		Total:      total,
		Offset:     offset,
		Limit:      limit,
		NextCursor: nextCursor,
		Letters:    letters,
	}, nil
}

func (h *Handler) handleSeriesSeasons(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (ItemListResponse, error) {
	if h.catalog == nil {
		return ItemListResponse{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	seriesID, ok := httpedge.ParsePositiveID(r.PathValue("seriesId"))
	if !ok {
		return ItemListResponse{}, httpedge.BadRequest("invalid seriesId")
	}
	items, err := h.catalog.SeriesDrillDown(r.Context(), userAccessFromPrincipal(principal), seriesID, 0)
	if err != nil {
		return ItemListResponse{}, err
	}
	if items == nil {
		items = []catalog.ItemSummary{}
	}
	h.signItemSummaries(principal, items)
	return ItemListResponse{Items: items, Total: len(items)}, nil
}

func (h *Handler) handleSeriesEpisodes(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (ItemListResponse, error) {
	if h.catalog == nil {
		return ItemListResponse{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	seriesID, ok := httpedge.ParsePositiveID(r.PathValue("seriesId"))
	if !ok {
		return ItemListResponse{}, httpedge.BadRequest("invalid seriesId")
	}

	var seasonID int64
	if rawSeason := strings.TrimSpace(r.URL.Query().Get("season_id")); rawSeason != "" {
		parsed, valid := httpedge.ParsePositiveID(rawSeason)
		if !valid {
			return ItemListResponse{}, httpedge.BadRequest("invalid season_id parameter")
		}
		seasonID = parsed
	}

	episodes, err := h.catalog.SeriesEpisodes(r.Context(), userAccessFromPrincipal(principal), seriesID, seasonID)
	if err != nil {
		return ItemListResponse{}, err
	}
	if episodes == nil {
		episodes = []catalog.ItemSummary{}
	}
	h.signItemSummaries(principal, episodes)
	return ItemListResponse{Items: episodes, Total: len(episodes)}, nil
}

func (h *Handler) handleGetItem(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (*catalog.ItemDetail, error) {
	if h.catalog == nil {
		return nil, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return nil, httpedge.BadRequest("invalid itemId")
	}
	access := userAccessFromPrincipal(principal)
	detail, err := h.catalog.GetDetail(r.Context(), access, itemID)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			sum, sumErr := h.catalog.GetItemSummary(r.Context(), access, itemID)
			if sumErr == nil {
				det := &catalog.ItemDetail{ItemSummary: sum}
				h.signItemDetail(principal, det)
				return det, nil
			}
			return nil, sumErr
		}
		return nil, err
	}
	h.signItemDetail(principal, detail)
	return detail, nil
}

func (h *Handler) handleSearch(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (ItemListResponse, error) {
	if h.catalog == nil {
		return ItemListResponse{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		q = strings.TrimSpace(r.URL.Query().Get("query"))
	}
	limit, ok := httpedge.ParseIntQuery(r, "limit", 25, 1, 100)
	if !ok {
		return ItemListResponse{}, httpedge.BadRequest("invalid limit parameter")
	}
	if q == "" {
		return ItemListResponse{Items: []catalog.ItemSummary{}, Total: 0}, nil
	}

	items, err := h.catalog.Search(r.Context(), userAccessFromPrincipal(principal), q, parseItemKinds(r), limit)
	if err != nil {
		return ItemListResponse{}, err
	}
	if items == nil {
		items = []catalog.ItemSummary{}
	}
	h.signItemSummaries(principal, items)
	return ItemListResponse{Items: items, Total: len(items)}, nil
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

func parseOptionalVideoRangeQuery(r *http.Request, name string) (catalog.VideoRange, bool) {
	raw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(name)))
	switch catalog.VideoRange(raw) {
	case "":
		return "", true
	case catalog.VideoRangeHDR, catalog.VideoRangeHLG, catalog.VideoRangeDV:
		return catalog.VideoRange(raw), true
	default:
		return "", false
	}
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
