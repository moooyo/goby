package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

// EditionUpdateRequest carries an edition assignment or undo command for PUT /admin/v1/items/{itemId}/edition.
type EditionUpdateRequest struct {
	VersionID int64   `json:"version_id"`
	Revision  *int64  `json:"edition_revision"`
	Key       *string `json:"edition_key,omitempty"`
	Undo      bool    `json:"undo,omitempty"`
}

func (h *Handler) handleEdition(_ http.ResponseWriter, r *http.Request, _ identity.Principal, body EditionUpdateRequest, audit *httpedge.AuditScope) (catalog.EditionState, error) {
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok || body.VersionID <= 0 || body.Revision == nil || body.Undo == (body.Key != nil) {
		return catalog.EditionState{}, httpedge.BadRequest("specify a version, revision and either an edition key or undo")
	}
	graph, ok := h.identityGraph.(interface {
		UpdateEdition(context.Context, int64, int64, int64, string, bool) (catalog.EditionState, error)
	})
	if !ok {
		return catalog.EditionState{}, httpedge.NewError(http.StatusServiceUnavailable, "unavailable", "edition changes unavailable")
	}
	audit.SetTarget(fmt.Sprintf("item:%d:version:%d:revision:%d:undo:%t", itemID, body.VersionID, *body.Revision, body.Undo))
	key := ""
	if body.Key != nil {
		key = *body.Key
	}
	result, err := graph.UpdateEdition(r.Context(), itemID, body.VersionID, *body.Revision, key, body.Undo)
	switch {
	case errors.Is(err, catalog.ErrEditionConflict):
		return catalog.EditionState{}, httpedge.Conflict("edition_conflict", "Version changed or no longer has an undo. Reload the item before editing.")
	case errors.Is(err, catalog.ErrInvalidEdition):
		return catalog.EditionState{}, httpedge.NewError(http.StatusBadRequest, "invalid_edition", "Use at most 80 printable characters and a valid revision.")
	case err != nil:
		return catalog.EditionState{}, httpedge.InternalError("Unable to save edition.")
	default:
		return result, nil
	}
}
