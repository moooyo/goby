package emby

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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
	if err != nil || len(raw) != 16 {
		return 0, false
	}
	if binary.BigEndian.Uint64(raw[0:8]) != embyCollectionMagicUpper {
		return 0, false
	}
	id := int64(binary.BigEndian.Uint64(raw[8:16]))
	if id <= 0 {
		return 0, false
	}
	return id, true
}

func parseEmbyCollectionID(raw string) (int64, error) {
	if id, ok := decodeEmbyCollectionID(raw); ok {
		return id, nil
	}
	return idcodec.ParseFlexibleID(strings.TrimSpace(raw))
}

type embyCollectionCreateResult struct {
	ID   string `json:"Id"`
	Name string `json:"Name,omitempty"`
}

type embyCollectionCreateBody struct {
	Name       string   `json:"Name"`
	Ids        []string `json:"Ids"`
	Overview   string   `json:"Overview"`
	Visibility string   `json:"Visibility"`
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
		if rawParent := strings.TrimSpace(queryParam(q, "ParentId")); rawParent != "" {
			if colID, ok := decodeEmbyCollectionID(rawParent); ok {
				a.handleEmbyCollectionChildren(w, r, colID)
				return
			}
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
			principal, _ := principalFromContext(r.Context())
			userID, access, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId"))
			if status != 0 {
				writeEmbyError(w, status, msg)
				return
			}
			actor := collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}
			detail, err := a.collections.Get(r.Context(), actor, colID)
			if err != nil {
				writeEmbyCollectionsError(w, err)
				return
			}
			dto := a.toEmbyCollectionDto(detail.Collection, true)
			writeJSON(w, http.StatusOK, dto)
			return
		}
	}
	a.handleUserItemDetail(w, r)
}

// POST /emby/Collections
func (a *Adapter) handleCreateCollection(w http.ResponseWriter, r *http.Request) {
	a.handleCreateEmbyCollection(w, r, collections.KindBoxSet)
}

// POST /emby/Playlists
func (a *Adapter) handleCreatePlaylist(w http.ResponseWriter, r *http.Request) {
	a.handleCreateEmbyCollection(w, r, collections.KindPlaylist)
}

func (a *Adapter) handleCreateEmbyCollection(w http.ResponseWriter, r *http.Request, kind collections.Kind) {
	if a.collections == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "collections service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	q := r.URL.Query()
	userID, access, status, msg := a.resolveUserAccess(r.Context(), principal, queryParam(q, "UserId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	var body embyCollectionCreateBody
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeEmbyError(w, http.StatusBadRequest, "invalid request body")
				return
			}
		}
	}

	name := strings.TrimSpace(queryParam(q, "Name"))
	if name == "" {
		name = strings.TrimSpace(body.Name)
	}
	if name == "" {
		writeEmbyError(w, http.StatusBadRequest, "missing Name")
		return
	}

	rawIDs := splitCSVStrings(queryParam(q, "Ids"))
	if len(rawIDs) == 0 {
		rawIDs = body.Ids
	}
	itemIDs, err := parseEmbyFlexibleIDList(rawIDs)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid Ids")
		return
	}
	if err := a.verifyEmbyCatalogItemsAccess(r.Context(), access, itemIDs); err != nil {
		writeEmbyCollectionsError(w, err)
		return
	}

	vis := collections.Visibility(strings.ToLower(strings.TrimSpace(queryParam(q, "Visibility"))))
	if vis == "" {
		vis = collections.Visibility(strings.ToLower(strings.TrimSpace(body.Visibility)))
	}

	actor := collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}
	created, err := a.collections.Create(r.Context(), actor, collections.CreateInput{
		Kind:       kind,
		Visibility: vis,
		Title:      name,
		Overview:   strings.TrimSpace(body.Overview),
		ItemIDs:    itemIDs,
	})
	if err != nil {
		writeEmbyCollectionsError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, embyCollectionCreateResult{
		ID:   encodeEmbyCollectionID(created.ID),
		Name: created.Title,
	})
}

// POST /emby/Collections/{collectionId}/Items and POST /emby/Playlists/{playlistId}/Items
func (a *Adapter) handleAddCollectionOrPlaylistItems(w http.ResponseWriter, r *http.Request) {
	if a.collections == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "collections service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	q := r.URL.Query()
	userID, access, status, msg := a.resolveUserAccess(r.Context(), principal, queryParam(q, "UserId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	colID, err := parseEmbyCollectionID(r.PathValue("collectionId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid collection id")
		return
	}

	rawIDs := splitCSVStrings(queryParam(q, "Ids"))
	if len(rawIDs) == 0 && r.Body != nil {
		var body struct {
			Ids []string `json:"Ids"`
		}
		raw, readErr := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if readErr == nil && len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeEmbyError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			rawIDs = body.Ids
		}
	}
	itemIDs, err := parseEmbyFlexibleIDList(rawIDs)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid Ids")
		return
	}
	if err := a.verifyEmbyCatalogItemsAccess(r.Context(), access, itemIDs); err != nil {
		writeEmbyCollectionsError(w, err)
		return
	}

	actor := collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}
	if _, err := a.collections.AddItems(r.Context(), actor, colID, itemIDs); err != nil {
		writeEmbyCollectionsError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /emby/Collections/{collectionId}/Items?Ids=...
// DELETE /emby/Playlists/{collectionId}/Items?EntryIds=...
func (a *Adapter) handleRemoveCollectionOrPlaylistItems(w http.ResponseWriter, r *http.Request) {
	if a.collections == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "collections service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	q := r.URL.Query()
	userID, access, status, msg := a.resolveUserAccess(r.Context(), principal, queryParam(q, "UserId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	colID, err := parseEmbyCollectionID(r.PathValue("collectionId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid collection id")
		return
	}

	raw := queryParam(q, "EntryIds")
	if strings.TrimSpace(raw) == "" {
		raw = queryParam(q, "Ids")
	}
	itemIDs, err := parseEmbyFlexibleIDList(splitCSVStrings(raw))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid Ids or EntryIds")
		return
	}

	actor := collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}
	if _, err := a.collections.RemoveItems(r.Context(), actor, colID, itemIDs); err != nil {
		writeEmbyCollectionsError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET /emby/Playlists/{collectionId}/Items
func (a *Adapter) handleGetPlaylistItems(w http.ResponseWriter, r *http.Request) {
	if a.collections == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "collections service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	q := r.URL.Query()
	userID, access, status, msg := a.resolveUserAccess(r.Context(), principal, queryParam(q, "UserId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	colID, err := parseEmbyCollectionID(r.PathValue("collectionId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid playlist id")
		return
	}

	actor := collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}
	detail, err := a.collections.Get(r.Context(), actor, colID)
	if err != nil {
		writeEmbyCollectionsError(w, err)
		return
	}

	startIndex := max(queryInt(q, "StartIndex", 0), 0)
	limit := queryInt(q, "Limit", 50)
	if limit <= 0 {
		limit = 50
	}
	fields := parseRequestedFields(queryParam(q, "Fields"))

	summaries := a.hydrateEmbyCollectionEntries(r.Context(), access, detail.Entries)
	total := len(summaries)
	paged := slicePage(summaries, startIndex, limit)
	projected := a.projectItems(r.Context(), access, paged, fields)

	items := make([]embyPlaylistItemDto, 0, len(projected))
	for i, dto := range projected {
		entryID := dto.ID
		if i < len(paged) {
			entryID = idcodec.EncodeHex32(paged[i].ID)
		}
		items = append(items, embyPlaylistItemDto{
			baseItemDto:    dto,
			PlaylistItemID: entryID,
		})
	}

	writeJSON(w, http.StatusOK, embyPlaylistItemsResultDto{
		Items:            items,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

func (a *Adapter) handleEmbyListCollections(w http.ResponseWriter, r *http.Request, kind collections.Kind) {
	principal, _ := principalFromContext(r.Context())
	rawUserID := r.PathValue("userId")
	if rawUserID == "" {
		rawUserID = queryParam(r.URL.Query(), "UserId")
	}
	userID, access, status, msg := a.resolveUserAccess(r.Context(), principal, rawUserID)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	q := r.URL.Query()
	startIndex := max(queryInt(q, "StartIndex", 0), 0)
	limit := queryInt(q, "Limit", 50)
	if limit <= 0 {
		limit = 50
	}
	fields := parseRequestedFields(queryParam(q, "Fields"))

	actor := collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}
	cols, total, err := a.collections.List(r.Context(), actor, collections.ListFilter{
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
	principal, _ := principalFromContext(r.Context())
	rawUserID := r.PathValue("userId")
	if rawUserID == "" {
		rawUserID = queryParam(r.URL.Query(), "UserId")
	}
	userID, access, status, msg := a.resolveUserAccess(r.Context(), principal, rawUserID)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}

	actor := collections.Actor{UserID: userID, IsAdmin: access.AllLibraries}
	detail, err := a.collections.Get(r.Context(), actor, colID)
	if err != nil {
		writeEmbyCollectionsError(w, err)
		return
	}

	q := r.URL.Query()
	startIndex := max(queryInt(q, "StartIndex", 0), 0)
	limit := queryInt(q, "Limit", 50)
	if limit <= 0 {
		limit = 50
	}
	fields := parseRequestedFields(queryParam(q, "Fields"))

	summaries := a.hydrateEmbyCollectionEntries(r.Context(), access, detail.Entries)
	total := len(summaries)
	paged := slicePage(summaries, startIndex, limit)

	writeJSON(w, http.StatusOK, itemsResultDto{
		Items:            a.projectItems(r.Context(), access, paged, fields),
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
	out := make([]catalog.ItemSummary, 0, len(entries))
	for _, e := range entries {
		sum, err := a.catalog.GetItemSummary(ctx, access, e.ItemID)
		if err != nil {
			continue
		}
		out = append(out, sum)
	}
	return out
}

func (a *Adapter) verifyEmbyCatalogItemsAccess(ctx context.Context, access catalog.UserAccess, itemIDs []int64) error {
	if a.catalog == nil || len(itemIDs) == 0 {
		return nil
	}
	for _, id := range itemIDs {
		if _, err := a.catalog.GetItemSummary(ctx, access, id); err != nil {
			if errors.Is(err, catalog.ErrForbidden) {
				return collections.ErrForbidden
			}
		}
	}
	return nil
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
	if strings.TrimSpace(raw) == "" {
		return "", false
	}
	var wantBoxSet, wantPlaylist, wantOther bool
	for _, part := range strings.Split(raw, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "":
			continue
		case "boxset":
			wantBoxSet = true
		case "playlist":
			wantPlaylist = true
		default:
			wantOther = true
		}
	}
	if wantOther || (!wantBoxSet && !wantPlaylist) {
		return "", false
	}
	if wantBoxSet && wantPlaylist {
		return "", true
	}
	if wantBoxSet {
		return collections.KindBoxSet, true
	}
	return collections.KindPlaylist, true
}

func splitCSVStrings(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func parseEmbyFlexibleIDList(rawIDs []string) ([]int64, error) {
	if len(rawIDs) == 0 {
		return nil, nil
	}
	out := make([]int64, 0, len(rawIDs))
	for _, raw := range rawIDs {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			id, err := idcodec.ParseFlexibleID(part)
			if err != nil {
				return nil, err
			}
			out = append(out, id)
		}
	}
	return out, nil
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
