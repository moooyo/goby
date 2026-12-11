package plex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
)

func plexCollectionActor(p identity.Principal) collections.Actor {
	return collections.Actor{
		UserID:  p.User.ID,
		IsAdmin: p.User.IsAdmin(),
	}
}

// GET /playlists
func (a *Adapter) handlePlexListPlaylists(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Collections == nil {
		http.Error(w, "collections service unavailable", http.StatusServiceUnavailable)
		return
	}
	offset := max(parseIntParam(r, "X-Plex-Container-Start", "X-Plex-Container-Start", 0), 0)
	limit := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", defaultSectionPageSize)
	if limit <= 0 {
		limit = defaultSectionPageSize
	}

	cols, total, err := a.cfg.Collections.List(r.Context(), plexCollectionActor(principal), collections.ListFilter{
		Kind:   collections.KindPlaylist,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		writePlexCollectionsError(w, err)
		return
	}

	meta := make([]PlexMetadata, 0, len(cols))
	for _, col := range cols {
		meta = append(meta, plexPlaylistMetadata(col))
	}

	writeContainer(w, r, MediaContainer{
		Size:       len(meta),
		TotalSize:  total,
		Offset:     offset,
		Identifier: "com.plexapp.plugins.library",
		Title1:     "Playlists",
		Metadata:   meta,
	})
}

// POST /playlists
func (a *Adapter) handlePlexCreatePlaylist(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Collections == nil {
		http.Error(w, "collections service unavailable", http.StatusServiceUnavailable)
		return
	}

	q := r.URL.Query()
	var body struct {
		Title      string  `json:"title"`
		URI        string  `json:"uri"`
		Overview   string  `json:"overview"`
		Visibility string  `json:"visibility"`
		ItemIDs    []int64 `json:"item_ids"`
	}
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				http.Error(w, "invalid request body", http.StatusBadRequest)
				return
			}
		}
	}

	title := strings.TrimSpace(q.Get("title"))
	if title == "" {
		title = strings.TrimSpace(body.Title)
	}
	if title == "" {
		http.Error(w, "missing title", http.StatusBadRequest)
		return
	}

	itemIDs, err := parsePlexPlaylistItemIDs(q.Get("uri"), q.Get("ids"), body.URI, body.ItemIDs)
	if err != nil {
		http.Error(w, "invalid playlist item ids", http.StatusBadRequest)
		return
	}
	access := userAccessFromPrincipal(principal)
	if err := a.verifyPlexCatalogItemsAccess(r.Context(), access, itemIDs); err != nil {
		writePlexCollectionsError(w, err)
		return
	}

	vis := collections.Visibility(strings.ToLower(strings.TrimSpace(q.Get("visibility"))))
	if vis == "" {
		vis = collections.Visibility(strings.ToLower(strings.TrimSpace(body.Visibility)))
	}

	created, err := a.cfg.Collections.Create(r.Context(), plexCollectionActor(principal), collections.CreateInput{
		Kind:       collections.KindPlaylist,
		Visibility: vis,
		Title:      title,
		Overview:   strings.TrimSpace(body.Overview),
		ItemIDs:    itemIDs,
	})
	if err != nil {
		writePlexCollectionsError(w, err)
		return
	}

	writeContainer(w, r, MediaContainer{
		Size:       1,
		TotalSize:  1,
		Identifier: "com.plexapp.plugins.library",
		Metadata:   []PlexMetadata{plexPlaylistMetadata(created)},
	})
}

// GET /playlists/{playlistId}/items
func (a *Adapter) handlePlexPlaylistItems(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Collections == nil {
		http.Error(w, "collections service unavailable", http.StatusServiceUnavailable)
		return
	}
	playlistID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("playlistId")), 10, 64)
	if err != nil || playlistID <= 0 {
		http.Error(w, "invalid playlistId", http.StatusBadRequest)
		return
	}

	detail, err := a.cfg.Collections.Get(r.Context(), plexCollectionActor(principal), playlistID)
	if err != nil {
		writePlexCollectionsError(w, err)
		return
	}

	access := userAccessFromPrincipal(principal)
	visible := make([]catalog.ItemSummary, 0, len(detail.Entries))
	if a.cfg.Catalog != nil {
		for _, entry := range detail.Entries {
			sum, sumErr := a.cfg.Catalog.GetItemSummary(r.Context(), access, entry.ItemID)
			if sumErr != nil {
				continue
			}
			visible = append(visible, sum)
		}
	}

	total := len(visible)
	offset := max(parseIntParam(r, "X-Plex-Container-Start", "X-Plex-Container-Start", 0), 0)
	limit := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", defaultSectionPageSize)
	if limit <= 0 {
		limit = defaultSectionPageSize
	}
	if offset >= len(visible) {
		visible = nil
	} else {
		visible = visible[offset:]
		if len(visible) > limit {
			visible = visible[:limit]
		}
	}

	meta := make([]PlexMetadata, 0, len(visible))
	for i := range visible {
		m := a.summaryToPlexMetadata(r.Context(), access, visible[i])
		m.PlaylistItemID = strconv.FormatInt(visible[i].ID, 10)
		meta = append(meta, m)
	}

	writeContainer(w, r, MediaContainer{
		Size:       len(meta),
		TotalSize:  total,
		Offset:     offset,
		Identifier: "com.plexapp.plugins.library",
		Title1:     detail.Title,
		Metadata:   meta,
	})
}

// PUT /playlists/{playlistId}/items
func (a *Adapter) handlePlexAddPlaylistItems(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Collections == nil {
		http.Error(w, "collections service unavailable", http.StatusServiceUnavailable)
		return
	}
	playlistID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("playlistId")), 10, 64)
	if err != nil || playlistID <= 0 {
		http.Error(w, "invalid playlistId", http.StatusBadRequest)
		return
	}

	q := r.URL.Query()
	var body struct {
		URI     string  `json:"uri"`
		ItemIDs []int64 `json:"item_ids"`
	}
	if r.Body != nil {
		raw, readErr := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if readErr == nil && len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				http.Error(w, "invalid request body", http.StatusBadRequest)
				return
			}
		}
	}

	itemIDs, err := parsePlexPlaylistItemIDs(q.Get("uri"), q.Get("ids"), body.URI, body.ItemIDs)
	if err != nil {
		http.Error(w, "invalid playlist item ids", http.StatusBadRequest)
		return
	}
	access := userAccessFromPrincipal(principal)
	if err := a.verifyPlexCatalogItemsAccess(r.Context(), access, itemIDs); err != nil {
		writePlexCollectionsError(w, err)
		return
	}

	detail, err := a.cfg.Collections.AddItems(r.Context(), plexCollectionActor(principal), playlistID, itemIDs)
	if err != nil {
		writePlexCollectionsError(w, err)
		return
	}

	writeContainer(w, r, MediaContainer{
		Size:       1,
		TotalSize:  1,
		Identifier: "com.plexapp.plugins.library",
		Metadata:   []PlexMetadata{plexPlaylistMetadata(detail.Collection)},
	})
}

// DELETE /playlists/{playlistId}/items/{entryId}
func (a *Adapter) handlePlexRemovePlaylistItem(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Collections == nil {
		http.Error(w, "collections service unavailable", http.StatusServiceUnavailable)
		return
	}
	playlistID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("playlistId")), 10, 64)
	if err != nil || playlistID <= 0 {
		http.Error(w, "invalid playlistId", http.StatusBadRequest)
		return
	}
	entryID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("entryId")), 10, 64)
	if err != nil || entryID <= 0 {
		http.Error(w, "invalid entryId", http.StatusBadRequest)
		return
	}

	detail, err := a.cfg.Collections.RemoveItems(r.Context(), plexCollectionActor(principal), playlistID, []int64{entryID})
	if err != nil {
		writePlexCollectionsError(w, err)
		return
	}

	writeContainer(w, r, MediaContainer{
		Size:       1,
		TotalSize:  1,
		Identifier: "com.plexapp.plugins.library",
		Metadata:   []PlexMetadata{plexPlaylistMetadata(detail.Collection)},
	})
}

// DELETE /playlists/{playlistId}
func (a *Adapter) handlePlexDeletePlaylist(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Collections == nil {
		http.Error(w, "collections service unavailable", http.StatusServiceUnavailable)
		return
	}
	playlistID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("playlistId")), 10, 64)
	if err != nil || playlistID <= 0 {
		http.Error(w, "invalid playlistId", http.StatusBadRequest)
		return
	}

	if err := a.cfg.Collections.Delete(r.Context(), plexCollectionActor(principal), playlistID); err != nil {
		writePlexCollectionsError(w, err)
		return
	}
	writeContainer(w, r, MediaContainer{Size: 0})
}

// GET /library/sections/{sectionId}/collections
func (a *Adapter) handlePlexSectionCollections(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Collections == nil {
		http.Error(w, "collections service unavailable", http.StatusServiceUnavailable)
		return
	}
	sectionID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("sectionId")), 10, 64)
	if err != nil || sectionID <= 0 {
		http.Error(w, "invalid sectionId", http.StatusBadRequest)
		return
	}

	access := userAccessFromPrincipal(principal)
	if !access.AllowsLibrary(sectionID) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	offset := max(parseIntParam(r, "X-Plex-Container-Start", "X-Plex-Container-Start", 0), 0)
	limit := parseIntParam(r, "X-Plex-Container-Size", "X-Plex-Container-Size", defaultSectionPageSize)
	if limit <= 0 {
		limit = defaultSectionPageSize
	}

	cols, total, err := a.cfg.Collections.List(r.Context(), plexCollectionActor(principal), collections.ListFilter{
		Kind:   collections.KindBoxSet,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		writePlexCollectionsError(w, err)
		return
	}

	var sectionTitle string
	if a.cfg.Catalog != nil {
		if home, homeErr := a.cfg.Catalog.Home(r.Context(), access, 1); homeErr == nil {
			for _, v := range home.Views {
				if v.ID == sectionID {
					sectionTitle = v.Name
					break
				}
			}
		}
	}

	meta := make([]PlexMetadata, 0, len(cols))
	for _, col := range cols {
		meta = append(meta, PlexMetadata{
			RatingKey:        strconv.FormatInt(col.ID, 10),
			Key:              fmt.Sprintf("/library/collections/%d/children", col.ID),
			Type:             "collection",
			Title:            col.Title,
			TitleSort:        col.SortTitle,
			Summary:          col.Overview,
			LeafCount:        int32(col.ItemCount),
			LibrarySectionID: sectionID,
			AddedAt:          col.CreatedAt.Unix(),
		})
	}

	writeContainer(w, r, MediaContainer{
		Size:                len(meta),
		TotalSize:           total,
		Offset:              offset,
		Identifier:          "com.plexapp.plugins.library",
		LibrarySectionID:    sectionID,
		LibrarySectionTitle: sectionTitle,
		Title1:              sectionTitle,
		Title2:              "Collections",
		ViewGroup:           "collection",
		Metadata:            meta,
	})
}

func plexPlaylistMetadata(col collections.Collection) PlexMetadata {
	return PlexMetadata{
		RatingKey:    strconv.FormatInt(col.ID, 10),
		Key:          fmt.Sprintf("/playlists/%d/items", col.ID),
		Type:         "playlist",
		PlaylistType: "video",
		Title:        col.Title,
		TitleSort:    col.SortTitle,
		Summary:      col.Overview,
		LeafCount:    int32(col.ItemCount),
		AddedAt:      col.CreatedAt.Unix(),
	}
}

func (a *Adapter) verifyPlexCatalogItemsAccess(ctx context.Context, access catalog.UserAccess, itemIDs []int64) error {
	if a.cfg.Catalog == nil || len(itemIDs) == 0 {
		return nil
	}
	for _, id := range itemIDs {
		if _, err := a.cfg.Catalog.GetItemSummary(ctx, access, id); err != nil {
			if errors.Is(err, catalog.ErrForbidden) {
				return collections.ErrForbidden
			}
		}
	}
	return nil
}

// parsePlexPlaylistItemIDs extracts positive int64 catalog item IDs from Plex
// playlist URIs (e.g. "server://<id>/com.plexapp.plugins.library/library/metadata/101,102"),
// comma-separated query IDs, or JSON item_ids arrays.
func parsePlexPlaylistItemIDs(queryURI, queryIDs, bodyURI string, bodyIDs []int64) ([]int64, error) {
	var out []int64

	parseURI := func(rawURI string) error {
		rawURI = strings.TrimSpace(rawURI)
		if rawURI == "" {
			return nil
		}
		if decoded, err := url.QueryUnescape(rawURI); err == nil {
			rawURI = decoded
		}
		const marker = "/library/metadata/"
		idx := strings.LastIndex(rawURI, marker)
		var tail string
		if idx >= 0 {
			tail = rawURI[idx+len(marker):]
		} else if slash := strings.LastIndexByte(rawURI, '/'); slash >= 0 {
			tail = rawURI[slash+1:]
		} else {
			tail = rawURI
		}
		if qIdx := strings.IndexByte(tail, '?'); qIdx >= 0 {
			tail = tail[:qIdx]
		}
		for _, part := range strings.Split(tail, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil || id <= 0 {
				return collections.ErrInvalidInput
			}
			out = append(out, id)
		}
		return nil
	}

	if err := parseURI(queryURI); err != nil {
		return nil, err
	}
	if err := parseURI(bodyURI); err != nil {
		return nil, err
	}
	if raw := strings.TrimSpace(queryIDs); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil || id <= 0 {
				return nil, collections.ErrInvalidInput
			}
			out = append(out, id)
		}
	}
	for _, id := range bodyIDs {
		if id <= 0 {
			return nil, collections.ErrInvalidInput
		}
		out = append(out, id)
	}
	return out, nil
}

func writePlexCollectionsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, collections.ErrInvalidInput):
		http.Error(w, "bad request", http.StatusBadRequest)
	case errors.Is(err, collections.ErrForbidden):
		http.Error(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, collections.ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, collections.ErrConflict):
		http.Error(w, "conflict", http.StatusConflict)
	default:
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}
