package emby

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/kernel/idcodec"
)

// embyCollectionMagicUpper distinguishes collection/playlist hex32 IDs from
// catalog item and library hex32 IDs (which use v1MagicUpper = 0x676f627900010000)
// so independent PostgreSQL IDENTITY sequences never collide in ParentId or ItemId.
const embyCollectionMagicUpper uint64 = 0x676f627900010002

func encodeEmbyCollectionID(id int64) string {
	var raw [16]byte
	binary.BigEndian.PutUint64(raw[0:8], embyCollectionMagicUpper)
	binary.BigEndian.PutUint64(raw[8:16], uint64(id))
	return hex.EncodeToString(raw[:])
}

func decodeEmbyCollectionID(s string) (int64, bool) {
	cleaned := strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	if len(cleaned) != 32 {
		return 0, false
	}
	raw, err := hex.DecodeString(cleaned)
	if err != nil || len(raw) != 16 || binary.BigEndian.Uint64(raw[0:8]) != embyCollectionMagicUpper {
		return 0, false
	}
	id := int64(binary.BigEndian.Uint64(raw[8:16]))
	return id, id > 0
}

func parseEmbyCollectionID(raw string) (int64, error) {
	if id, ok := decodeEmbyCollectionID(raw); ok {
		return id, nil
	}
	return idcodec.ParseFlexibleID(strings.TrimSpace(raw))
}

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
	if a.collections != nil {
		q := r.URL.Query()
		if colID, ok := decodeEmbyCollectionID(queryParam(q, "ParentId")); ok {
			a.handleEmbyCollectionChildren(w, r, colID)
			return
		}
		if kind, matched := parseEmbyCollectionIncludeTypes(queryParam(q, "IncludeItemTypes")); matched {
			a.handleEmbyListCollections(w, r, kind)
			return
		}
	}
	a.handleUserItems(w, r)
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

func (a *Adapter) loadCollectionPage(w http.ResponseWriter, r *http.Request, userID int64, access catalog.UserAccess, colID int64) ([]baseItemDto, int, int, bool) {
	detail, err := a.collections.Get(r.Context(), collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}, colID)
	if err != nil {
		writeEmbyCollectionsError(w, err)
		return nil, 0, 0, false
	}
	q := r.URL.Query()
	startIndex, limit := parsePageParams(q, 50)
	fields := parseRequestedFields(queryParam(q, "Fields"))

	summaries := a.hydrateEmbyCollectionEntries(r.Context(), access, detail.Entries)
	paged := slicePage(summaries, startIndex, limit)
	return a.projectItems(r.Context(), access, paged, fields), len(summaries), startIndex, true
}

// GET /emby/Playlists/{collectionId}/Items
func (a *Adapter) handleGetPlaylistItems(w http.ResponseWriter, r *http.Request) {
	if a.collections == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "collections service unavailable")
		return
	}
	userID, access, ok := a.resolveAccess(w, r, queryParam(r.URL.Query(), "UserId"))
	if !ok {
		return
	}
	colID, err := parseEmbyCollectionID(r.PathValue("collectionId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid playlist id")
		return
	}
	projected, total, startIndex, ok := a.loadCollectionPage(w, r, userID, access, colID)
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

func (a *Adapter) handleEmbyListCollections(w http.ResponseWriter, r *http.Request, kind collections.Kind) {
	userID, access, ok := a.resolveAccess(w, r, pathOrQueryUserID(r))
	if !ok {
		return
	}
	q := r.URL.Query()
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

func (a *Adapter) handleEmbyCollectionChildren(w http.ResponseWriter, r *http.Request, colID int64) {
	userID, access, ok := a.resolveAccess(w, r, pathOrQueryUserID(r))
	if !ok {
		return
	}
	projected, total, startIndex, ok := a.loadCollectionPage(w, r, userID, access, colID)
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
) []catalog.ItemSummary {
	if a.catalog == nil || len(entries) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(entries))
	for _, e := range entries {
		if e.ItemID > 0 {
			ids = append(ids, e.ItemID)
		}
	}
	summaries, err := a.catalog.GetItemSummaries(ctx, access, ids)
	if err != nil {
		return nil
	}
	out := make([]catalog.ItemSummary, 0, len(summaries))
	for _, e := range entries {
		if sum, ok := summaries[e.ItemID]; ok {
			out = append(out, sum)
		}
	}
	return out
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
