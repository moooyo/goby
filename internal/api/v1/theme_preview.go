package apiv1

import (
	"net/http"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

// StagePreviewResponse contains only local, existing preview material for the requested item.
type StagePreviewResponse struct {
	Sources []mediaplane.StagePreviewSource `json:"sources"`
}

func (h *Handler) registerThemePreviewRoute(reg *httpedge.Registry, idParam func(string) httpedge.ParamSpec) {
	httpedge.HandleAuthed(reg, httpedge.OpMeta{
		OperationID: "getItemStagePreviews",
		Method:      http.MethodGet,
		Path:        "/api/v1/items/{itemId}/stage-previews",
		Summary:     "Get the visible work's existing, signed local stage preview sources",
		Tags:        []string{"Catalog"},
		Auth:        httpedge.AuthBearer,
		PathParams:  []httpedge.ParamSpec{idParam("itemId")},
		Responses: []httpedge.ResponseSpec{
			{Status: http.StatusOK, Body: StagePreviewResponse{}},
			{Status: http.StatusBadRequest, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusForbidden, Body: httpedge.ErrorEnvelope{}},
			{Status: http.StatusNotFound, Body: httpedge.ErrorEnvelope{}},
		},
	}, h.handleStagePreviews)
}

func (h *Handler) handleStagePreviews(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (StagePreviewResponse, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	if h.catalog == nil || h.mediaPlane == nil {
		return StagePreviewResponse{}, httpedge.ServiceUnavailable("stage preview service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return StagePreviewResponse{}, httpedge.BadRequest("invalid itemId")
	}
	detail, err := h.catalog.GetDetailStatic(r.Context(), userAccessFromPrincipal(principal), itemID)
	if err != nil {
		return StagePreviewResponse{}, err
	}
	if (detail.Kind != catalog.KindMovie && detail.Kind != catalog.KindSeries && detail.Kind != catalog.KindEpisode && detail.Kind != catalog.KindOther) || len(detail.StagePreviews) == 0 {
		return StagePreviewResponse{Sources: []mediaplane.StagePreviewSource{}}, nil
	}
	refs := make([]mediaplane.StagePreviewBlobRef, 0, len(detail.StagePreviews))
	for _, rec := range detail.StagePreviews {
		refs = append(refs, mediaplane.StagePreviewBlobRef{
			Slug:    rec.Slug,
			BlobKey: rec.BlobKey,
			Size:    rec.Size,
		})
	}
	sources, err := h.mediaPlane.SignedStagePreviews(r.Context(), detail.ID, refs, ticket.Claims{
		UserID: principal.User.ID, SessionID: principal.SessionID, LibraryID: detail.LibraryID,
		PolicyVersion: principal.User.PolicyVersion, AuthGen: principal.User.AuthGen, MaxBitrateBPS: principal.User.MaxBitrateBPS,
	}, h.ticketTTL)
	if err != nil {
		return StagePreviewResponse{}, err
	}
	return StagePreviewResponse{Sources: sources}, nil
}
