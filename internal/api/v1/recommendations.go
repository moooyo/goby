package apiv1

import (
	"net/http"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

func (h *Handler) registerRecommendationsRoutes(reg *httpedge.Registry, idParam func(string) httpedge.ParamSpec) {
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "listItemRecommendations",
		Method:      http.MethodGet,
		Path:        "/api/v1/items/{itemId}/recommendations",
		Summary:     "List up to 16 visible films and series related by genre or credited people",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		PathParams:  []httpedge.ParamSpec{idParam("itemId")},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: ItemListResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleItemRecommendations)
}

func (h *Handler) handleItemRecommendations(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (ItemListResponse, error) {
	if h.catalog == nil {
		return ItemListResponse{}, httpedge.ServiceUnavailable("catalog service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return ItemListResponse{}, httpedge.BadRequest("invalid itemId")
	}
	items, err := h.catalog.ListRecommendations(r.Context(), userAccessFromPrincipal(principal), itemID)
	if err != nil {
		return ItemListResponse{}, err
	}
	if items == nil {
		items = []catalog.ItemSummary{}
	}
	h.signItemSummaries(principal, items)
	return ItemListResponse{Items: items, Total: len(items)}, nil
}
