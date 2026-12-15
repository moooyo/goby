package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

func (a *identityGraphAdminAdapter) UpdateEdition(ctx context.Context, itemID, versionID, revision int64, key string, undo bool) (catalog.EditionState, error) {
	return a.svc.UpdateEdition(ctx, itemID, versionID, revision, key, undo)
}

// EditionUpdateRequest carries an edition assignment or undo command for PUT /admin/v1/items/{itemId}/edition.
type EditionUpdateRequest struct {
	VersionID int64   `json:"version_id"`
	Revision  *int64  `json:"edition_revision"`
	Key       *string `json:"edition_key"`
	Undo      bool    `json:"undo"`
}

func (h *Handler) handleEdition(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	var body EditionUpdateRequest
	if !ok || decodeJSONBody(w, r, &body, false) != nil || body.VersionID <= 0 || body.Revision == nil || body.Undo == (body.Key != nil) {
		writeError(w, http.StatusBadRequest, "invalid_request", "specify a version, revision and either an edition key or undo")
		return
	}
	graph, ok := h.identityGraph.(interface {
		UpdateEdition(context.Context, int64, int64, int64, string, bool) (catalog.EditionState, error)
	})
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "edition changes unavailable")
		return
	}
	key := ""
	if body.Key != nil {
		key = *body.Key
	}
	result, err := graph.UpdateEdition(r.Context(), itemID, body.VersionID, *body.Revision, key, body.Undo)
	status := http.StatusOK
	switch {
	case errors.Is(err, catalog.ErrEditionConflict):
		status = http.StatusConflict
		writeError(w, status, "edition_conflict", "Version changed or no longer has an undo. Reload the item before editing.")
	case errors.Is(err, catalog.ErrInvalidEdition):
		status = http.StatusBadRequest
		writeError(w, status, "invalid_edition", "Use at most 80 printable characters and a valid revision.")
	case err != nil:
		status = http.StatusInternalServerError
		writeError(w, status, "internal_error", "Unable to save edition.")
	default:
		writeJSON(w, status, result)
	}
	h.audit(w, r, principal, "items.edition", fmt.Sprintf("item:%d:version:%d:revision:%d:undo:%t", itemID, body.VersionID, *body.Revision, body.Undo), status)
}
