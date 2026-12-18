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

// GenreCard is the public genre count with optional signed artwork.
type GenreCard struct {
	Name        string `json:"name"`
	Count       int    `json:"count"`
	BackdropURL string `json:"backdrop_url,omitempty"`
	PosterURL   string `json:"poster_url,omitempty"`
}

// GenreCardsResponse contains the most common genres in the viewer's catalog.
type GenreCardsResponse struct {
	Genres []GenreCard `json:"genres"`
}

func (h *Handler) handleGenreCards(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (GenreCardsResponse, error) {
	if h.catalog == nil {
		return GenreCardsResponse{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	cards, err := h.catalog.ListGenreCards(r.Context(), userAccessFromPrincipal(principal))
	if err != nil {
		return GenreCardsResponse{}, err
	}
	out := GenreCardsResponse{Genres: make([]GenreCard, 0, len(cards))}
	for _, card := range cards {
		item := catalog.ItemSummary{PosterBlobKey: card.PosterBlobKey, BackdropBlobKey: card.BackdropBlobKey}
		h.signItemSummary(principal, &item)
		out.Genres = append(out.Genres, GenreCard{
			Name: card.Name, Count: card.Count, BackdropURL: item.BackdropURL, PosterURL: item.PosterURL,
		})
	}
	return out, nil
}

func (h *Handler) handleBrowseGenre(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (ItemPageResponse, error) {
	if h.catalog == nil {
		return ItemPageResponse{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	params := r.URL.Query()["genre"]
	if len(params) != 1 {
		return ItemPageResponse{}, httpedge.BadRequest("expected one genre parameter")
	}
	name := strings.TrimSpace(params[0])
	if name == "" || len(name) > 1024 || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return ItemPageResponse{}, httpedge.BadRequest("invalid genre parameter")
	}
	offset, ok := httpedge.ParseIntQuery(r, "offset", 0, 0, 1_000_000)
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid offset parameter")
	}
	limit, ok := httpedge.ParseIntQuery(r, "limit", 40, 1, 100)
	if !ok {
		return ItemPageResponse{}, httpedge.BadRequest("invalid limit parameter")
	}
	items, total, err := h.catalog.BrowseGenre(r.Context(), userAccessFromPrincipal(principal), name, offset, limit)
	if err != nil {
		return ItemPageResponse{}, err
	}
	if items == nil {
		items = []catalog.ItemSummary{}
	}
	h.signItemSummaries(principal, items)
	return ItemPageResponse{Items: items, Total: total, Offset: offset, Limit: limit}, nil
}
