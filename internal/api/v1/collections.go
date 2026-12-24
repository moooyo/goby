package apiv1

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
)

const maxCollectionItemIDs = 1000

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
) (CollectionDetailResponse, error) {
	h.signCollection(principal, &detail.Collection)

	entries := make([]CollectionEntryResponse, 0, len(detail.Entries))
	items := make([]catalog.ItemSummary, 0, len(detail.Entries))

	if h.catalog == nil {
		for _, e := range detail.Entries {
			entries = append(entries, CollectionEntryResponse{
				ItemID:   e.ItemID,
				Position: e.Position,
				AddedAt:  e.AddedAt,
			})
		}
	} else if len(detail.Entries) > 0 {
		ids := make([]int64, 0, len(detail.Entries))
		for _, e := range detail.Entries {
			if e.ItemID > 0 {
				ids = append(ids, e.ItemID)
			}
		}
		// Single batched PostgreSQL round-trip enforcing catalog RBAC strictly so
		// restricted media never leaks through shared or public collections.
		summaries, err := h.catalog.GetItemSummaries(ctx, userAccessFromPrincipal(principal), ids)
		if err != nil {
			return CollectionDetailResponse{}, err
		}
		for _, e := range detail.Entries {
			sum, ok := summaries[e.ItemID]
			if !ok {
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
	}

	col := detail.Collection
	col.ItemCount = len(entries)
	return CollectionDetailResponse{
		Collection: col,
		Entries:    entries,
		Items:      items,
		Shares:     detail.Shares,
	}, nil
}

func (h *Handler) verifyCatalogItemAccess(ctx context.Context, principal identity.Principal, itemIDs []int64) (map[int64]catalog.ItemSummary, error) {
	if len(itemIDs) > maxCollectionItemIDs {
		return nil, httpedge.BadRequest("too many item_ids (maximum 1000)")
	}
	if h.catalog == nil || len(itemIDs) == 0 {
		return nil, nil
	}
	positiveIDs := make([]int64, 0, len(itemIDs))
	seen := make(map[int64]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		positiveIDs = append(positiveIDs, id)
	}
	if len(positiveIDs) == 0 {
		return nil, nil
	}
	summaries, err := h.catalog.GetItemSummaries(ctx, userAccessFromPrincipal(principal), positiveIDs)
	if err != nil {
		return nil, err
	}
	for _, id := range positiveIDs {
		if _, ok := summaries[id]; !ok {
			return nil, collections.ErrForbidden
		}
	}
	return summaries, nil
}

func summariesContainArtworkBlob(summaries map[int64]catalog.ItemSummary, blobKey string) bool {
	for _, sum := range summaries {
		if sum.PosterBlobKey == blobKey || sum.BackdropBlobKey == blobKey {
			return true
		}
	}
	return false
}

func (h *Handler) requireCollectionsService() error {
	if h.collections == nil {
		return httpedge.ServiceUnavailable("collections service unavailable")
	}
	return nil
}

func (h *Handler) handleListCollections(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (CollectionListResponse, error) {
	if err := h.requireCollectionsService(); err != nil {
		return CollectionListResponse{}, err
	}
	offset, ok := httpedge.ParseIntQuery(r, "offset", 0, 0, 1_000_000)
	if !ok {
		return CollectionListResponse{}, httpedge.BadRequest("invalid offset parameter")
	}
	limit, ok := httpedge.ParseIntQuery(r, "limit", 50, 1, 500)
	if !ok {
		return CollectionListResponse{}, httpedge.BadRequest("invalid limit parameter")
	}

	kind := collections.Kind(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind"))))
	cols, total, err := h.collections.List(r.Context(), collectionActorFromPrincipal(principal), collections.ListFilter{
		Kind:   kind,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return CollectionListResponse{}, err
	}
	for i := range cols {
		h.signCollection(principal, &cols[i])
	}
	return CollectionListResponse{
		Collections: cols,
		Total:       total,
		Offset:      offset,
		Limit:       limit,
	}, nil
}

func (h *Handler) handleCreateCollection(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req collections.CreateInput) (CollectionDetailResponse, error) {
	if err := h.requireCollectionsService(); err != nil {
		return CollectionDetailResponse{}, err
	}
	summaries, err := h.verifyCatalogItemAccess(r.Context(), principal, req.ItemIDs)
	if err != nil {
		return CollectionDetailResponse{}, err
	}
	if posterKey := strings.TrimSpace(req.PosterBlobKey); posterKey != "" && !principal.User.IsAdmin() {
		if !summariesContainArtworkBlob(summaries, posterKey) {
			return CollectionDetailResponse{}, httpedge.Forbidden("poster_blob_key must match artwork of an accessible item in the collection")
		}
	}
	actor := collectionActorFromPrincipal(principal)
	created, err := h.collections.Create(r.Context(), actor, req)
	if err != nil {
		return CollectionDetailResponse{}, err
	}
	detail, err := h.collections.Get(r.Context(), actor, created.ID)
	if err != nil {
		return CollectionDetailResponse{}, err
	}
	return h.hydrateCollectionDetail(r.Context(), principal, detail)
}

func (h *Handler) handleGetCollection(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (CollectionDetailResponse, error) {
	if err := h.requireCollectionsService(); err != nil {
		return CollectionDetailResponse{}, err
	}
	collectionID, ok := httpedge.ParsePositiveID(r.PathValue("collectionId"))
	if !ok {
		return CollectionDetailResponse{}, httpedge.BadRequest("invalid collectionId")
	}
	detail, err := h.collections.Get(r.Context(), collectionActorFromPrincipal(principal), collectionID)
	if err != nil {
		return CollectionDetailResponse{}, err
	}
	return h.hydrateCollectionDetail(r.Context(), principal, detail)
}

func (h *Handler) handleUpdateCollection(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req collections.UpdateInput) (collections.Collection, error) {
	if err := h.requireCollectionsService(); err != nil {
		return collections.Collection{}, err
	}
	collectionID, ok := httpedge.ParsePositiveID(r.PathValue("collectionId"))
	if !ok {
		return collections.Collection{}, httpedge.BadRequest("invalid collectionId")
	}
	actor := collectionActorFromPrincipal(principal)
	if req.PosterBlobKey != nil {
		posterKey := strings.TrimSpace(*req.PosterBlobKey)
		if posterKey != "" && !principal.User.IsAdmin() {
			detail, err := h.collections.Get(r.Context(), actor, collectionID)
			if err != nil {
				return collections.Collection{}, err
			}
			if !detail.CanEdit {
				return collections.Collection{}, collections.ErrForbidden
			}
			if posterKey != detail.PosterBlobKey {
				if h.catalog == nil {
					return collections.Collection{}, httpedge.Forbidden("poster_blob_key must match artwork of an accessible item in the collection")
				}
				ids := make([]int64, 0, len(detail.Entries))
				for _, e := range detail.Entries {
					if e.ItemID > 0 {
						ids = append(ids, e.ItemID)
					}
				}
				summaries, err := h.catalog.GetItemSummaries(r.Context(), userAccessFromPrincipal(principal), ids)
				if err != nil {
					return collections.Collection{}, err
				}
				if !summariesContainArtworkBlob(summaries, posterKey) {
					return collections.Collection{}, httpedge.Forbidden("poster_blob_key must match artwork of an accessible item in the collection")
				}
			}
		}
	}
	updated, err := h.collections.Update(r.Context(), actor, collectionID, req)
	if err != nil {
		return collections.Collection{}, err
	}
	h.signCollection(principal, &updated)
	return updated, nil
}

func (h *Handler) handleDeleteCollection(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (httpedge.NoBody, error) {
	if err := h.requireCollectionsService(); err != nil {
		return httpedge.NoBody{}, err
	}
	collectionID, ok := httpedge.ParsePositiveID(r.PathValue("collectionId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid collectionId")
	}
	return httpedge.NoBody{}, h.collections.Delete(r.Context(), collectionActorFromPrincipal(principal), collectionID)
}

func (h *Handler) handleAddCollectionItems(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req collectionItemsRequest) (CollectionDetailResponse, error) {
	if err := h.requireCollectionsService(); err != nil {
		return CollectionDetailResponse{}, err
	}
	collectionID, ok := httpedge.ParsePositiveID(r.PathValue("collectionId"))
	if !ok {
		return CollectionDetailResponse{}, httpedge.BadRequest("invalid collectionId")
	}
	if _, err := h.verifyCatalogItemAccess(r.Context(), principal, req.ItemIDs); err != nil {
		return CollectionDetailResponse{}, err
	}
	detail, err := h.collections.AddItems(r.Context(), collectionActorFromPrincipal(principal), collectionID, req.ItemIDs)
	if err != nil {
		return CollectionDetailResponse{}, err
	}
	return h.hydrateCollectionDetail(r.Context(), principal, detail)
}

func (h *Handler) handleRemoveCollectionItem(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (CollectionDetailResponse, error) {
	if err := h.requireCollectionsService(); err != nil {
		return CollectionDetailResponse{}, err
	}
	collectionID, ok := httpedge.ParsePositiveID(r.PathValue("collectionId"))
	if !ok {
		return CollectionDetailResponse{}, httpedge.BadRequest("invalid collectionId")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return CollectionDetailResponse{}, httpedge.BadRequest("invalid itemId")
	}
	detail, err := h.collections.RemoveItems(r.Context(), collectionActorFromPrincipal(principal), collectionID, []int64{itemID})
	if err != nil {
		return CollectionDetailResponse{}, err
	}
	return h.hydrateCollectionDetail(r.Context(), principal, detail)
}

func (h *Handler) handleReorderCollectionItems(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req collectionItemsRequest) (CollectionDetailResponse, error) {
	if err := h.requireCollectionsService(); err != nil {
		return CollectionDetailResponse{}, err
	}
	collectionID, ok := httpedge.ParsePositiveID(r.PathValue("collectionId"))
	if !ok {
		return CollectionDetailResponse{}, httpedge.BadRequest("invalid collectionId")
	}
	if len(req.ItemIDs) > maxCollectionItemIDs {
		return CollectionDetailResponse{}, httpedge.BadRequest("too many item_ids (maximum 1000)")
	}
	detail, err := h.collections.ReorderItems(r.Context(), collectionActorFromPrincipal(principal), collectionID, req.ItemIDs)
	if err != nil {
		return CollectionDetailResponse{}, err
	}
	return h.hydrateCollectionDetail(r.Context(), principal, detail)
}

func (h *Handler) handleSetCollectionShare(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req collectionShareRequest) (collections.Share, error) {
	if err := h.requireCollectionsService(); err != nil {
		return collections.Share{}, err
	}
	collectionID, ok := httpedge.ParsePositiveID(r.PathValue("collectionId"))
	if !ok {
		return collections.Share{}, httpedge.BadRequest("invalid collectionId")
	}
	targetUserID, ok := httpedge.ParsePositiveID(r.PathValue("userId"))
	if !ok {
		return collections.Share{}, httpedge.BadRequest("invalid userId")
	}
	if err := h.collections.SetShare(r.Context(), collectionActorFromPrincipal(principal), collectionID, targetUserID, req.CanEdit); err != nil {
		return collections.Share{}, err
	}
	return collections.Share{
		CollectionID: collectionID,
		UserID:       targetUserID,
		CanEdit:      req.CanEdit,
	}, nil
}

func (h *Handler) handleRemoveCollectionShare(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (httpedge.NoBody, error) {
	if err := h.requireCollectionsService(); err != nil {
		return httpedge.NoBody{}, err
	}
	collectionID, ok := httpedge.ParsePositiveID(r.PathValue("collectionId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid collectionId")
	}
	targetUserID, ok := httpedge.ParsePositiveID(r.PathValue("userId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid userId")
	}
	return httpedge.NoBody{}, h.collections.RemoveShare(r.Context(), collectionActorFromPrincipal(principal), collectionID, targetUserID)
}
