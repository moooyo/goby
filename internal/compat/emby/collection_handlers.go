package emby

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
)

type embyPlaylistItemDto struct {
	baseItemDto
	PlaylistItemID string `json:"PlaylistItemId,omitempty"`
}

type embyPlaylistItemsResultDto struct {
	Items            []embyPlaylistItemDto `json:"Items"`
	TotalRecordCount int                   `json:"TotalRecordCount"`
	StartIndex       int                   `json:"StartIndex,omitempty"`
}

// handleUserItemsOrCollections wraps handleUserItems to serve BoxSet/Playlist
// listings when IncludeItemTypes requests them and collection children when
// ParentId matches a collection ID, delegating all other requests to handleUserItems.
func (a *Adapter) handleUserItemsOrCollections(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if a.collections != nil {
		if colID, ok := decodeEmbyCollectionID(queryParam(q, "ParentId")); ok {
			a.handleEmbyCollectionChildren(w, r, q, colID)
			return
		}
		if kind, matched := parseEmbyCollectionIncludeTypes(queryParam(q, "IncludeItemTypes")); matched {
			a.handleEmbyListCollections(w, r, q, kind)
			return
		}
	}
	a.handleUserItemsWithQuery(w, r, q)
}

// handleUserItemDetailOrCollection wraps handleUserItemDetail so fetching a
// BoxSet or Playlist by its Emby hex32 collection ID returns its BaseItemDto.
func (a *Adapter) handleUserItemDetailOrCollection(w http.ResponseWriter, r *http.Request) {
	if a.collections != nil {
		if colID, ok := decodeEmbyCollectionID(r.PathValue("itemId")); ok {
			userID, access, ok := a.resolveAccess(w, r, r.PathValue("userId"))
			if !ok {
				return
			}
			detail, err := a.collections.Get(r.Context(), collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}, colID)
			if err != nil {
				writeEmbyCollectionsError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, a.toEmbyCollectionDto(detail.Collection, true))
			return
		}
	}
	a.handleUserItemDetail(w, r)
}

func (a *Adapter) loadCollectionPage(w http.ResponseWriter, r *http.Request, q url.Values, userID int64, access catalog.UserAccess, colID int64) ([]baseItemDto, int, int, bool) {
	detail, err := a.collections.Get(r.Context(), collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}, colID)
	if err != nil {
		writeEmbyCollectionsError(w, err)
		return nil, 0, 0, false
	}
	startIndex, limit := parsePageParams(q, 50)
	fields := parseRequestedFields(queryParam(q, "Fields"))

	summaries, err := a.hydrateEmbyCollectionEntries(r.Context(), access, detail.Entries)
	if err != nil {
		writeCatalogError(w, err)
		return nil, 0, 0, false
	}
	paged := slicePage(summaries, startIndex, limit)
	return a.projectItems(r.Context(), access, paged, fields), len(summaries), startIndex, true
}

// GET /emby/Playlists/{collectionId}/Items
func (a *Adapter) handleGetPlaylistItems(w http.ResponseWriter, r *http.Request) {
	if a.collections == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "collections service unavailable")
		return
	}
	q := r.URL.Query()
	userID, access, ok := a.resolveAccess(w, r, queryParam(q, "UserId"))
	if !ok {
		return
	}
	colID, err := parseEmbyCollectionID(r.PathValue("collectionId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid playlist id")
		return
	}
	projected, total, startIndex, ok := a.loadCollectionPage(w, r, q, userID, access, colID)
	if !ok {
		return
	}
	items := make([]embyPlaylistItemDto, len(projected))
	for i, dto := range projected {
		items[i] = embyPlaylistItemDto{baseItemDto: dto, PlaylistItemID: dto.ID}
	}
	writeJSON(w, http.StatusOK, embyPlaylistItemsResultDto{
		Items:            items,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

func (a *Adapter) handleEmbyListCollections(w http.ResponseWriter, r *http.Request, q url.Values, kind collections.Kind) {
	userID, access, ok := a.resolveAccess(w, r, pathOrQueryUserIDFrom(r, q))
	if !ok {
		return
	}
	startIndex, limit := parsePageParams(q, 50)
	fields := parseRequestedFields(queryParam(q, "Fields"))

	cols, total, err := a.collections.List(r.Context(), collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}, collections.ListFilter{
		Kind:   kind,
		Limit:  limit,
		Offset: startIndex,
	})
	if err != nil {
		writeEmbyCollectionsError(w, err)
		return
	}

	dtos := make([]baseItemDto, 0, len(cols))
	for _, col := range cols {
		dtos = append(dtos, a.toEmbyCollectionDto(col, fields.overview || fields.all))
	}
	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            dtos,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

func (a *Adapter) handleEmbyCollectionChildren(w http.ResponseWriter, r *http.Request, q url.Values, colID int64) {
	userID, access, ok := a.resolveAccess(w, r, pathOrQueryUserIDFrom(r, q))
	if !ok {
		return
	}
	projected, total, startIndex, ok := a.loadCollectionPage(w, r, q, userID, access, colID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            projected,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

func (a *Adapter) hydrateEmbyCollectionEntries(
	ctx context.Context,
	access catalog.UserAccess,
	entries []collections.Entry,
) ([]catalog.ItemSummary, error) {
	if a.catalog == nil || len(entries) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(entries))
	for _, e := range entries {
		if e.ItemID > 0 {
			ids = append(ids, e.ItemID)
		}
	}
	summaries, err := a.catalog.GetItemSummaries(ctx, access, ids)
	if err != nil {
		return nil, err
	}
	out := make([]catalog.ItemSummary, 0, len(summaries))
	for _, e := range entries {
		if sum, ok := summaries[e.ItemID]; ok {
			out = append(out, sum)
		}
	}
	return out, nil
}

func (a *Adapter) toEmbyCollectionDto(col collections.Collection, includeOverview bool) baseItemDto {
	embyType := "BoxSet"
	if col.Kind == collections.KindPlaylist {
		embyType = "Playlist"
	}
	dto := baseItemDto{
		Name:        col.Title,
		SortName:    col.SortTitle,
		ServerID:    a.serverID,
		ID:          encodeEmbyCollectionID(col.ID),
		Type:        embyType,
		IsFolder:    true,
		ChildCount:  col.ItemCount,
		DateCreated: formatUnixTimestamp(col.CreatedAt.UnixMilli()),
	}
	if includeOverview {
		dto.Overview = col.Overview
	}
	if col.PosterBlobKey != "" {
		dto.ImageTags = map[string]string{"Primary": shortBlobTag(col.PosterBlobKey)}
	}
	return dto
}

func parseEmbyCollectionIncludeTypes(raw string) (collections.Kind, bool) {
	var wantBoxSet, wantPlaylist bool
	for _, part := range strings.Split(raw, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "":
		case "boxset":
			wantBoxSet = true
		case "playlist":
			wantPlaylist = true
		default:
			return "", false
		}
	}
	switch {
	case wantBoxSet && wantPlaylist:
		return "", true
	case wantBoxSet:
		return collections.KindBoxSet, true
	case wantPlaylist:
		return collections.KindPlaylist, true
	default:
		return "", false
	}
}

func writeEmbyCollectionsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, collections.ErrInvalidInput):
		writeEmbyError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, collections.ErrForbidden):
		writeEmbyError(w, http.StatusForbidden, "access denied")
	case errors.Is(err, collections.ErrNotFound):
		writeEmbyError(w, http.StatusNotFound, "collection not found")
	case errors.Is(err, collections.ErrConflict):
		writeEmbyError(w, http.StatusConflict, "collection conflict")
	default:
		writeEmbyError(w, http.StatusInternalServerError, "collections operation failed")
	}
}
