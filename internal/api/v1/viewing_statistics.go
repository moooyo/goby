package apiv1

import (
	"errors"
	"net/http"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

// ViewingStatisticsResponse summarizes the viewer's visible movie and episode state.
// EstimatedContentMS measures unique content covered, not time spent playing.
type ViewingStatisticsResponse catalog.ViewingStatistics

func (h *Handler) registerViewingStatsRoutes(reg *httpedge.Registry) {
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getViewingStatistics",
		Method:      http.MethodGet,
		Path:        "/api/v1/auth/me/viewing-statistics",
		Summary:     "Get the current viewer's watched movie and episode counts and estimated content covered in milliseconds",
		Tags:        []string{"Auth"},
		Auth:        httpedge.AuthBearer,
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: ViewingStatisticsResponse{}},
			{Status: http.StatusUnauthorized, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusServiceUnavailable, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleViewingStatistics)
}

func (h *Handler) handleViewingStatistics(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (ViewingStatisticsResponse, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	if h.catalog == nil {
		return ViewingStatisticsResponse{}, httpedge.ServiceUnavailable("viewing statistics unavailable")
	}
	stats, err := h.catalog.ViewingStatistics(r.Context(), userAccessFromPrincipal(principal))
	if errors.Is(err, catalog.ErrViewingStatisticsUnavailable) {
		return ViewingStatisticsResponse{}, httpedge.ServiceUnavailable("viewing statistics unavailable")
	}
	return ViewingStatisticsResponse(stats), err
}
