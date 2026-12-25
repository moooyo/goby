package apiv1

import (
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

// CatalogBrowseResponse is a cross-library page and optional favorites tab totals.
type CatalogBrowseResponse struct {
	Items      []catalog.ItemSummary        `json:"items"`
	Total      int                          `json:"total"`
	Offset     int                          `json:"offset"`
	Limit      int                          `json:"limit"`
	KindCounts *catalog.FavoriteVideoCounts `json:"kind_counts,omitempty"`
}

func (h *Handler) registerCatalogBrowseRoute(reg *httpedge.Registry) {
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "browseCatalog",
		Method:      http.MethodGet,
		Path:        "/api/v1/browse",
		Summary:     "Browse visible movies and series across libraries, with optional favorite, genre, year, and video quality filters",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		QueryParams: []httpedge.ParamSpec{
			{Name: "kind", EnumTypeName: "ItemKind"},
			{Name: "library_id", Type: "integer", Format: "int64"},
			{Name: "favorite", Type: "boolean"},
			{Name: "watched", Type: "boolean"},
			{Name: "genre", Type: "string"},
			{Name: "person_id", Type: "integer", Format: "int64"},
			{Name: "year", Type: "integer"},
			{Name: "min_height", Type: "integer"},
			{Name: "video_range", EnumTypeName: "VideoRange"},
			{Name: "starts_with", Type: "string"},
			{Name: "sort_by", EnumTypeName: "SortField"},
			{Name: "desc", Type: "boolean"},
			{Name: "offset", Type: "integer"},
			{Name: "limit", Type: "integer"},
		},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: CatalogBrowseResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusForbidden, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleBrowseCatalog)
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "searchCatalogSuggestions",
		Method:      http.MethodGet,
		Path:        "/api/v1/search/suggestions",
		Summary:     "Suggest visible credited people and film or series genres by prefix",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		QueryParams: []httpedge.ParamSpec{{Name: "q", Type: "string", Required: true}},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: CatalogSuggestionsResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleCatalogSuggestions)
}

type CatalogSuggestionsResponse struct {
	Suggestions []catalog.CatalogSuggestion `json:"suggestions"`
}

func (h *Handler) handleCatalogSuggestions(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (CatalogSuggestionsResponse, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	if h.catalog == nil {
		return CatalogSuggestionsResponse{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	length := utf8.RuneCountInString(q)
	if length > 80 || !utf8.ValidString(q) || strings.ContainsFunc(q, unicode.IsControl) {
		return CatalogSuggestionsResponse{}, httpedge.BadRequest("invalid q parameter")
	}
	out := CatalogSuggestionsResponse{Suggestions: []catalog.CatalogSuggestion{}}
	if length < 2 {
		return out, nil
	}
	suggestions, err := h.catalog.SearchCatalogSuggestions(r.Context(), userAccessFromPrincipal(principal), q)
	if err != nil {
		return CatalogSuggestionsResponse{}, err
	}
	out.Suggestions = append(out.Suggestions, suggestions...)
	return out, nil
}

func (h *Handler) handleBrowseCatalog(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (CatalogBrowseResponse, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	if h.catalog == nil {
		return CatalogBrowseResponse{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	q := r.URL.Query()
	access := userAccessFromPrincipal(principal)
	filter := catalog.LongTailFilter{Desc: parseDescending(r)}
	if kind := catalog.ItemKind(q.Get("kind")); kind != "" {
		if kind != catalog.KindMovie && kind != catalog.KindSeries {
			return CatalogBrowseResponse{}, httpedge.BadRequest("expected movie or series kind")
		}
		filter.Kinds = []catalog.ItemKind{kind}
	}
	if raw := q.Get("library_id"); raw != "" {
		id, ok := httpedge.ParsePositiveID(raw)
		if !ok {
			return CatalogBrowseResponse{}, httpedge.BadRequest("invalid library_id parameter")
		}
		if !access.AllowsLibrary(id) {
			return CatalogBrowseResponse{}, catalog.ErrForbidden
		}
		filter.LibraryIDs = []int64{id}
	}
	year, ok := parseOptionalYearQuery(r, "year")
	if !ok {
		return CatalogBrowseResponse{}, httpedge.BadRequest("invalid year parameter")
	}
	if year != nil {
		filter.Years = []int16{*year}
	}
	if genre := strings.TrimSpace(q.Get("genre")); genre != "" {
		if len(genre) > 1024 {
			return CatalogBrowseResponse{}, httpedge.BadRequest("invalid genre parameter")
		}
		filter.Genres = []string{genre}
	}
	if raw := q.Get("person_id"); raw != "" {
		personID, ok := httpedge.ParsePositiveID(raw)
		if !ok {
			return CatalogBrowseResponse{}, httpedge.BadRequest("invalid person_id parameter")
		}
		filter.EntityID = personID
		filter.EntityKind = "person"
	}
	if prefix := strings.TrimSpace(q.Get("starts_with")); prefix != "" {
		if len(prefix) != 1 || (prefix != "#" && (prefix[0] < 'A' || prefix[0] > 'Z') && (prefix[0] < 'a' || prefix[0] > 'z')) {
			return CatalogBrowseResponse{}, httpedge.BadRequest("invalid starts_with parameter")
		}
		filter.NameStartsWith = prefix
	}
	if filter.SortBy, ok = parseSortField(q.Get("sort_by")); !ok {
		return CatalogBrowseResponse{}, httpedge.BadRequest("unsupported sort_by parameter")
	}
	if filter.MinHeight, ok = parseOptionalHeightQuery(r, "min_height"); !ok {
		return CatalogBrowseResponse{}, httpedge.BadRequest("invalid min_height parameter")
	}
	if filter.VideoRange, ok = parseOptionalVideoRangeQuery(r, "video_range"); !ok {
		return CatalogBrowseResponse{}, httpedge.BadRequest("invalid video_range parameter")
	}
	if filter.Favorite, ok = parseOptionalBoolQuery(r, "favorite"); !ok {
		return CatalogBrowseResponse{}, httpedge.BadRequest("invalid favorite parameter")
	}
	if filter.Watched, ok = parseOptionalBoolQuery(r, "watched"); !ok {
		return CatalogBrowseResponse{}, httpedge.BadRequest("invalid watched parameter")
	}
	if filter.Offset, ok = httpedge.ParseIntQuery(r, "offset", 0, 0, 1_000_000); !ok {
		return CatalogBrowseResponse{}, httpedge.BadRequest("invalid offset parameter")
	}
	if filter.Limit, ok = httpedge.ParseIntQuery(r, "limit", 40, 1, 100); !ok {
		return CatalogBrowseResponse{}, httpedge.BadRequest("invalid limit parameter")
	}
	items, total, counts, err := h.catalog.BrowseVideos(r.Context(), access, filter)
	if err != nil {
		return CatalogBrowseResponse{}, err
	}
	if items == nil {
		items = []catalog.ItemSummary{}
	}
	h.signItemSummaries(principal, items)
	return CatalogBrowseResponse{Items: items, Total: total, Offset: filter.Offset, Limit: filter.Limit, KindCounts: counts}, nil
}
