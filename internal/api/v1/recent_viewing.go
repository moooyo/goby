package apiv1

import (
	"errors"
	"net/http"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

// RecentViewingResponse contains one entry per recently played film or series.
type RecentViewingResponse struct {
	Items []catalog.RecentViewingItem `json:"items"`
}

func (h *Handler) registerRecentViewingRoutes(reg *httpedge.Registry) {
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getRecentViewing",
		Method:      http.MethodGet,
		Path:        "/api/v1/auth/me/recent-viewing",
		Summary:     "List the viewer's six most recently played movies or series, with the last episode for each series",
		Tags:        []string{"Auth"},
		Auth:        httpedge.AuthBearer,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: RecentViewingResponse{}},
			{Status: http.StatusUnauthorized, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusServiceUnavailable, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleRecentViewing)
}

func (h *Handler) handleRecentViewing(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (RecentViewingResponse, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	if h.catalog == nil {
		return RecentViewingResponse{}, httpedge.ServiceUnavailable("recent viewing unavailable")
	}
	items, err := h.catalog.RecentViewing(r.Context(), userAccessFromPrincipal(principal))
	if errors.Is(err, catalog.ErrRecentViewingUnavailable) {
		return RecentViewingResponse{}, httpedge.ServiceUnavailable("recent viewing unavailable")
	}
	if err != nil {
		return RecentViewingResponse{}, err
	}
	if items == nil {
		items = []catalog.RecentViewingItem{}
	}
	for i := range items {
		h.signItemSummary(principal, &items[i].Item)
		h.signItemSummary(principal, items[i].Series)
	}
	return RecentViewingResponse{Items: items}, nil
}
