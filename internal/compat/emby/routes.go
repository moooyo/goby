package emby

import (
	"net/http"
	"strings"
)

func (a *Adapter) buildHandler() http.Handler {
	mux := http.NewServeMux()
	auth := func(pat string, h http.HandlerFunc) { mux.Handle(pat, a.requireAuth(h)) }

	// Public identification, ping, branding & authentication.
	mux.HandleFunc("GET /emby/system/ping", a.handleSystemPing)
	mux.HandleFunc("POST /emby/system/ping", a.handleSystemPing)
	mux.HandleFunc("GET /emby/system/info/public", a.handleSystemInfoPublic)
	mux.HandleFunc("GET /emby/branding/configuration", a.handleBrandingConfiguration)
	auth("GET /emby/system/info", a.handleSystemInfo)
	mux.HandleFunc("GET /emby/users/public", a.handleUsersPublic)
	auth("GET /emby/users/me", a.handleGetCurrentUser)
	auth("GET /emby/users/{userId}", a.handleGetUser)
	mux.HandleFunc("POST /emby/users/authenticatebyname", a.handleAuthenticateByName)

	// WebSocket keep-alive endpoints.
	auth("GET /emby/embywebsocket", a.handleWebSocket)
	auth("GET /emby/socket", a.handleWebSocket)

	// Catalog & browse consumption endpoints (authenticated).
	auth("GET /emby/users/{userId}/views", a.handleUserViews)
	auth("GET /emby/users/{userId}/items/counts", a.handleItemCounts)
	auth("GET /emby/items/counts", a.handleItemCounts)
	auth("GET /emby/users/{userId}/items/latest", a.handleUserItemsLatest)
	auth("GET /emby/users/{userId}/items/resume", a.handleUserItemsResume)
	auth("GET /emby/shows/nextup", a.handleShowsNextUp)
	auth("GET /emby/items", a.handleUserItemsOrCollections)
	auth("GET /emby/items/filters", a.handleItemsFilters)
	auth("GET /emby/genres", a.handleListEntities("genre", "Genre"))
	auth("GET /emby/persons", a.handleListEntities("person", "Person"))
	auth("GET /emby/studios", a.handleListEntities("studio", "Studio"))
	auth("GET /emby/users/{userId}/items", a.handleUserItemsOrCollections)
	auth("GET /emby/users/{userId}/items/{itemId}", a.handleUserItemDetailOrCollection)
	auth("GET /emby/items/{itemId}", a.handleUserItemDetailOrCollection)
	auth("GET /emby/users/{userId}/items/{itemId}/intros", a.handleEmptyUserItems(false))
	auth("GET /emby/users/{userId}/items/{itemId}/specialfeatures", a.handleEmptyUserItems(true))
	auth("GET /emby/users/{userId}/items/{itemId}/localtrailers", a.handleEmptyUserItems(true))
	auth("GET /emby/items/{itemId}/similar", a.handleItemSimilar)
	auth("GET /emby/movies/{itemId}/similar", a.handleItemSimilar)
	auth("GET /emby/shows/{itemId}/similar", a.handleItemSimilar)
	auth("GET /emby/displaypreferences/{displayPreferencesId}", a.handleGetDisplayPreferences)
	auth("POST /emby/displaypreferences/{displayPreferencesId}", handleNoContent)

	// Read-only Collections (BoxSets) & Playlists.
	auth("GET /emby/playlists/{collectionId}/items", a.handleGetPlaylistItems)
	auth("GET /emby/items/{itemId}/ancestors", a.handleItemAncestors)
	auth("GET /emby/items/{itemId}/thememedia", a.handleItemThemeMedia)
	auth("GET /emby/mediasegments/{itemId}", a.handleMediaSegments)
	auth("GET /emby/episode/{itemId}/introtimestamps", a.handleEpisodeIntroTimestamps)
	auth("GET /emby/shows/{seriesId}/seasons", a.handleShowSeasons)
	auth("GET /emby/shows/{seriesId}/episodes", a.handleShowEpisodes)
	auth("GET /emby/search/hints", a.handleSearchHints)

	// Playback negotiation, subtitle delivery & in-process zero-copy mediaplane delegation.
	auth("POST /emby/items/{itemId}/playbackinfo", a.handlePlaybackInfo)
	auth("GET /emby/items/{itemId}/playbackinfo", a.handlePlaybackInfo)
	auth("GET /emby/items/{itemId}/download", a.handleItemDownload)
	auth("GET /emby/items/{itemId}/file", a.handleItemDownload)
	mux.HandleFunc("GET /emby/items/{itemId}/trickplay.bif", a.handleTrickplayBIF)
	mux.HandleFunc("GET /emby/videos/{itemId}/trickplay.bif", a.handleTrickplayBIF)
	mux.HandleFunc("GET /emby/videos/{itemId}/index.bif", a.handleTrickplayBIF)
	mux.HandleFunc("GET /emby/videos/{itemId}/trickplay/{width}/{bifFile}", a.handleTrickplayBIF)
	auth("GET /emby/videos/{itemId}/{streamFile}", a.handleVideoStream)
	auth("GET /emby/audio/{itemId}/{streamFile}", a.handleAudioStream)
	auth("HEAD /emby/audio/{itemId}/{streamFile}", a.handleAudioStream)
	auth("DELETE /emby/videos/activeencodings", a.handleDeleteActiveEncodings)
	mux.HandleFunc("GET /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("HEAD /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("GET /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{startPosTicks}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("HEAD /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{startPosTicks}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("GET /emby/items/{itemId}/images/{imageType}", a.handleItemImage)
	mux.HandleFunc("HEAD /emby/items/{itemId}/images/{imageType}", a.handleItemImage)
	mux.HandleFunc("GET /emby/items/{itemId}/images/{imageType}/{imageIndex}", a.handleItemImage)
	mux.HandleFunc("HEAD /emby/items/{itemId}/images/{imageType}/{imageIndex}", a.handleItemImage)

	// Playstate write-through & active sessions.
	auth("POST /emby/sessions/logout", a.handleSessionLogout)
	auth("POST /emby/sessions/playing", a.handlePlaybackHeartbeat)
	auth("POST /emby/sessions/playing/progress", a.handlePlaybackHeartbeat)
	auth("POST /emby/sessions/playing/stopped", a.handleSessionPlayingStopped)
	auth("POST /emby/users/{userId}/playeditems/{itemId}", a.handleSetWatched(true))
	auth("DELETE /emby/users/{userId}/playeditems/{itemId}", a.handleSetWatched(false))
	auth("POST /emby/users/{userId}/favoriteitems/{itemId}", a.handleSetFavorite(true))
	auth("DELETE /emby/users/{userId}/favoriteitems/{itemId}", a.handleSetFavorite(false))
	auth("GET /emby/sessions", a.handleGetSessions)
	auth("POST /emby/sessions/capabilities", handleNoContent)
	auth("POST /emby/sessions/capabilities/full", handleNoContent)
	auth("POST /emby/sessions/{sessionId}/playing/{command}", a.handleRemotePlayCommand)

	var mpHandler http.Handler
	if a.mediaPlane != nil {
		mpHandler = a.mediaPlane.Handler()
	}
	return canonicalizeEmbyPath(mux, mpHandler)
}

// canonicalizeEmbyPath routes /media/v1/* directly to the stateless mediaplane
// handler (preserving exact path casing and skipping Emby auth), and normalizes
// both /emby/... and bare /... Emby paths in arbitrary casing to lowercase /emby/...
func canonicalizeEmbyPath(embyMux, mediaPlaneHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origPath := r.URL.Path
		if strings.HasPrefix(origPath, "/media/v1/") {
			if mediaPlaneHandler != nil {
				mediaPlaneHandler.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
			return
		}

		canon := normalizeEmbyPath(origPath)
		if canon == origPath {
			embyMux.ServeHTTP(w, r)
			return
		}
		// Routing only rewrites the URL. Share the read-only headers and
		// body instead of cloning the whole request on every media range.
		r2 := r.WithContext(r.Context())
		u := *r.URL
		u.Path = canon
		u.RawPath = ""
		r2.URL = &u
		embyMux.ServeHTTP(w, r2)
	})
}

func normalizeEmbyPath(p string) string {
	if p == "" {
		return "/emby/"
	}
	lower := strings.ToLower(p)
	for strings.Contains(lower, "//") {
		lower = strings.ReplaceAll(lower, "//", "/")
	}
	if !strings.HasPrefix(lower, "/") {
		lower = "/" + lower
	}
	if len(lower) > 1 && strings.HasSuffix(lower, "/") {
		lower = strings.TrimRight(lower, "/")
	}
	if lower == "/emby" {
		return "/emby/"
	}
	if strings.HasPrefix(lower, "/emby/") {
		return lower
	}
	return "/emby" + lower
}
