package apiv1

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
)

// CollectionListResponse wraps a paginated list of accessible collections.
type CollectionListResponse struct {
	Collections []collections.Collection `json:"collections"`
	Total       int                      `json:"total"`
	Offset      int                      `json:"offset"`
	Limit       int                      `json:"limit"`
}

// CollectionEntryResponse pairs an ordered collection entry with its RBAC-hydrated ItemSummary.
type CollectionEntryResponse struct {
	ItemID   int64                `json:"item_id"`
	Position int                  `json:"position"`
	AddedAt  time.Time            `json:"added_at"`
	Item     *catalog.ItemSummary `json:"item,omitempty"`
}

// CollectionDetailResponse bundles a collection with its hydrated entries, item summaries, and shares.
type CollectionDetailResponse struct {
	collections.Collection
	Entries []CollectionEntryResponse `json:"entries"`
	Items   []catalog.ItemSummary     `json:"items"`
	Shares  []collections.Share       `json:"shares,omitempty"`
}

type collectionItemsRequest struct {
	ItemIDs []int64 `json:"item_ids"`
}

type collectionShareRequest struct {
	CanEdit bool `json:"can_edit"`
}

func collectionActorFromPrincipal(p identity.Principal) collections.Actor {
	return collections.Actor{
		UserID:  p.User.ID,
		IsAdmin: p.User.IsAdmin(),
	}
}

func (h *Handler) signCollection(principal identity.Principal, col *collections.Collection) {
	if h.mediaPlane == nil || col == nil || col.PosterBlobKey == "" {
		return
	}
	claims := blobClaimsForPrincipal(principal)
	if u, err := h.mediaPlane.SignedImageURL(col.PosterBlobKey, defaultPosterSignWidth, 0, defaultArtworkQuality, claims, h.blobTicketTTL()); err == nil {
		col.PosterURL = u
	}
}

func (h *Handler) hydrateCollectionDetail(
	ctx context.Context,
	principal identity.Principal,
	detail collections.CollectionDetail,
) CollectionDetailResponse {
	h.signCollection(principal, &detail.Collection)

	access := userAccessFromPrincipal(principal)
	entries := make([]CollectionEntryResponse, 0, len(detail.Entries))
	items := make([]catalog.ItemSummary, 0, len(detail.Entries))

	for _, e := range detail.Entries {
		if h.catalog == nil {
			entries = append(entries, CollectionEntryResponse{
				ItemID:   e.ItemID,
				Position: e.Position,
				AddedAt:  e.AddedAt,
			})
			continue
		}
		sum, err := h.catalog.GetItemSummary(ctx, access, e.ItemID)
		if err != nil {
			// Enforce catalog RBAC strictly: skip forbidden or deleted items so
			// restricted media never leaks through shared or public collections.
			continue
		}
		h.signItemSummary(principal, &sum)
		sumCopy := sum
		entries = append(entries, CollectionEntryResponse{
			ItemID:   e.ItemID,
			Position: e.Position,
			AddedAt:  e.AddedAt,
			Item:     &sumCopy,
		})
		items = append(items, sum)
	}

	col := detail.Collection
	col.ItemCount = len(entries)
	return CollectionDetailResponse{
		Collection: col,
		Entries:    entries,
		Items:      items,
		Shares:     detail.Shares,
	}
}

func (h *Handler) verifyCatalogItemAccess(ctx context.Context, principal identity.Principal, itemIDs []int64) error {
	if h.catalog == nil || len(itemIDs) == 0 {
		return nil
	}
	access := userAccessFromPrincipal(principal)
	for _, id := range itemIDs {
		if id <= 0 {
			continue
		}
		if _, err := h.catalog.GetItemSummary(ctx, access, id); err != nil {
			if errors.Is(err, catalog.ErrForbidden) {
				return collections.ErrForbidden
			}
		}
	}
	return nil
}

func (h *Handler) handleListCollections(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.collections == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "collections service unavailable")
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

	kind := collections.Kind(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind"))))
	actor := collectionActorFromPrincipal(principal)
	cols, total, err := h.collections.List(r.Context(), actor, collections.ListFilter{
		Kind:   kind,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		writeCollectionsError(w, err)
		return
	}
	for i := range cols {
		h.signCollection(principal, &cols[i])
	}
	writeJSON(w, http.StatusOK, CollectionListResponse{
		Collections: cols,
		Total:       total,
		Offset:      offset,
		Limit:       limit,
	})
}

func (h *Handler) handleCreateCollection(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.collections == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "collections service unavailable")
		return
	}
	var req collections.CreateInput
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if err := h.verifyCatalogItemAccess(r.Context(), principal, req.ItemIDs); err != nil {
		writeCollectionsError(w, err)
		return
	}

	actor := collectionActorFromPrincipal(principal)
	created, err := h.collections.Create(r.Context(), actor, req)
	if err != nil {
		writeCollectionsError(w, err)
		return
	}
	detail, err := h.collections.Get(r.Context(), actor, created.ID)
	if err != nil {
		writeCollectionsError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, h.hydrateCollectionDetail(r.Context(), principal, detail))
}

func (h *Handler) handleGetCollection(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.collections == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "collections service unavailable")
		return
	}
	collectionID, ok := parsePositiveID(r.PathValue("collectionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid collectionId")
		return
	}

	actor := collectionActorFromPrincipal(principal)
	detail, err := h.collections.Get(r.Context(), actor, collectionID)
	if err != nil {
		writeCollectionsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.hydrateCollectionDetail(r.Context(), principal, detail))
}

func (h *Handler) handleUpdateCollection(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.collections == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "collections service unavailable")
		return
	}
	collectionID, ok := parsePositiveID(r.PathValue("collectionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid collectionId")
		return
	}
	var req collections.UpdateInput
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}

	actor := collectionActorFromPrincipal(principal)
	updated, err := h.collections.Update(r.Context(), actor, collectionID, req)
	if err != nil {
		writeCollectionsError(w, err)
		return
	}
	h.signCollection(principal, &updated)
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) handleDeleteCollection(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.collections == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "collections service unavailable")
		return
	}
	collectionID, ok := parsePositiveID(r.PathValue("collectionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid collectionId")
		return
	}

	actor := collectionActorFromPrincipal(principal)
	if err := h.collections.Delete(r.Context(), actor, collectionID); err != nil {
		writeCollectionsError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleAddCollectionItems(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.collections == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "collections service unavailable")
		return
	}
	collectionID, ok := parsePositiveID(r.PathValue("collectionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid collectionId")
		return
	}
	var req collectionItemsRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if err := h.verifyCatalogItemAccess(r.Context(), principal, req.ItemIDs); err != nil {
		writeCollectionsError(w, err)
		return
	}

	actor := collectionActorFromPrincipal(principal)
	detail, err := h.collections.AddItems(r.Context(), actor, collectionID, req.ItemIDs)
	if err != nil {
		writeCollectionsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.hydrateCollectionDetail(r.Context(), principal, detail))
}

func (h *Handler) handleRemoveCollectionItem(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.collections == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "collections service unavailable")
		return
	}
	collectionID, ok := parsePositiveID(r.PathValue("collectionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid collectionId")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}

	actor := collectionActorFromPrincipal(principal)
	detail, err := h.collections.RemoveItems(r.Context(), actor, collectionID, []int64{itemID})
	if err != nil {
		writeCollectionsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.hydrateCollectionDetail(r.Context(), principal, detail))
}

func (h *Handler) handleReorderCollectionItems(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.collections == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "collections service unavailable")
		return
	}
	collectionID, ok := parsePositiveID(r.PathValue("collectionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid collectionId")
		return
	}
	var req collectionItemsRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}

	actor := collectionActorFromPrincipal(principal)
	detail, err := h.collections.ReorderItems(r.Context(), actor, collectionID, req.ItemIDs)
	if err != nil {
		writeCollectionsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.hydrateCollectionDetail(r.Context(), principal, detail))
}

func (h *Handler) handleSetCollectionShare(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.collections == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "collections service unavailable")
		return
	}
	collectionID, ok := parsePositiveID(r.PathValue("collectionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid collectionId")
		return
	}
	targetUserID, ok := parsePositiveID(r.PathValue("userId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid userId")
		return
	}
	var req collectionShareRequest
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}

	actor := collectionActorFromPrincipal(principal)
	if err := h.collections.SetShare(r.Context(), actor, collectionID, targetUserID, req.CanEdit); err != nil {
		writeCollectionsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, collections.Share{
		CollectionID: collectionID,
		UserID:       targetUserID,
		CanEdit:      req.CanEdit,
	})
}

func (h *Handler) handleRemoveCollectionShare(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.collections == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "collections service unavailable")
		return
	}
	collectionID, ok := parsePositiveID(r.PathValue("collectionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid collectionId")
		return
	}
	targetUserID, ok := parsePositiveID(r.PathValue("userId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid userId")
		return
	}

	actor := collectionActorFromPrincipal(principal)
	if err := h.collections.RemoveShare(r.Context(), actor, collectionID, targetUserID); err != nil {
		writeCollectionsError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeCollectionsError(w http.ResponseWriter, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	switch {
	case errors.Is(err, collections.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, collections.ErrForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "access denied")
	case errors.Is(err, collections.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "collection not found")
	case errors.Is(err, collections.ErrConflict):
		writeError(w, http.StatusConflict, "conflict", "collection conflict")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "collections operation failed")
	}
}
