package emby

import (
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/mediaplane"
)

func (a *Adapter) buildHandler() http.Handler {
	mux := http.NewServeMux()
	hotOnly := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			h(w, r.WithContext(mediaplane.WithColdOriginDenied(r.Context())))
		}
	}
	pub := func(pat string, h http.HandlerFunc) { mux.HandleFunc(pat, hotOnly(h)) }
	auth := func(pat string, h http.HandlerFunc) { mux.Handle(pat, a.requireAuth(hotOnly(h))) }
	authOrigin := func(pat string, h http.HandlerFunc) { mux.Handle(pat, a.requireAuth(h)) }

	// Public identification, ping, branding & authentication.
	pub("GET /emby/system/ping", a.handleSystemPing)
	pub("POST /emby/system/ping", a.handleSystemPing)
	pub("GET /emby/system/info/public", a.handleSystemInfoPublic)
	pub("GET /emby/branding/configuration", a.handleBrandingConfiguration)
	auth("GET /emby/system/info", a.handleSystemInfo)
	pub("GET /emby/users/public", a.handleUsersPublic)
	auth("GET /emby/users/me", a.handleGetCurrentUser)
	auth("GET /emby/users/{userId}", a.handleGetUser)
	pub("POST /emby/users/authenticatebyname", a.handleAuthenticateByName)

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
	authOrigin("POST /emby/items/{itemId}/playbackinfo", a.handlePlaybackInfo)
	authOrigin("GET /emby/items/{itemId}/playbackinfo", a.handlePlaybackInfo)
	authOrigin("GET /emby/items/{itemId}/download", a.handleItemDownload)
	authOrigin("GET /emby/items/{itemId}/file", a.handleItemDownload)
	pub("GET /emby/items/{itemId}/trickplay.bif", a.handleTrickplayBIF)
	pub("GET /emby/videos/{itemId}/trickplay.bif", a.handleTrickplayBIF)
	pub("GET /emby/videos/{itemId}/index.bif", a.handleTrickplayBIF)
	pub("GET /emby/videos/{itemId}/trickplay/{width}/{bifFile}", a.handleTrickplayBIF)
	authOrigin("GET /emby/videos/{itemId}/{streamFile}", a.handleVideoStream)
	authOrigin("GET /emby/audio/{itemId}/{streamFile}", a.handleAudioStream)
	auth("DELETE /emby/videos/activeencodings", a.handleDeleteActiveEncodings)
	mux.HandleFunc("GET /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("GET /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{startPosTicks}/{streamFile}", a.handleVideoSubtitle)
	pub("GET /emby/items/{itemId}/images/{imageType}", a.handleItemImage)
	pub("GET /emby/items/{itemId}/images/{imageType}/{imageIndex}", a.handleItemImage)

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

	return canonicalizeEmbyPath(mux)
}

// canonicalizeEmbyPath normalizes both /emby/... and bare /... Emby paths in
// arbitrary casing to lowercase /emby/... (/media/v1/* is mounted directly by
// router.BuildPrimaryHandler and never enters the Emby adapter).
func canonicalizeEmbyPath(embyMux http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origPath := r.URL.Path
		if isCanonicalEmbyPath(origPath) {
			embyMux.ServeHTTP(w, r)
			return
		}
		canon := normalizeEmbyPath(origPath)
		if canon == origPath {
			embyMux.ServeHTTP(w, r)
			return
		}
		// Routing only rewrites the URL. Share the read-only headers and
		// body instead of cloning the whole request on every media range.
		r2 := *r
		u := *r.URL
		u.Path = canon
		u.RawPath = ""
		r2.URL = &u
		embyMux.ServeHTTP(w, &r2)
	})
}

func isCanonicalEmbyPath(p string) bool {
	if len(p) < len("/emby/") || p[:len("/emby/")] != "/emby/" {
		return false
	}
	if len(p) == len("/emby/") {
		return true
	}
	if p[len(p)-1] == '/' {
		return false
	}
	prevSlash := true
	for i := len("/emby/"); i < len(p); i++ {
		c := p[i]
		if c == '/' {
			if prevSlash {
				return false
			}
			prevSlash = true
			continue
		}
		prevSlash = false
		if (c >= 'A' && c <= 'Z') || c >= 0x80 {
			return false
		}
	}
	return true
}

func normalizeEmbyPath(p string) string {
	if p == "" {
		return "/emby/"
	}
	for i := 0; i < len(p); i++ {
		if p[i] >= 0x80 {
			return normalizeEmbyPathUnicode(p)
		}
	}

	// Single-pass ASCII normalization into a stack buffer with 5 leading bytes
	// reserved for prepending "/emby" when p does not already start with "/emby/".
	var stackBuf [256]byte
	buf := stackBuf[:]
	if need := len(p) + 6; need > len(buf) {
		buf = make([]byte, need)
	}
	n := 5
	if p[0] != '/' {
		buf[n] = '/'
		n++
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c == '/' && n > 5 && buf[n-1] == '/' {
			continue
		}
		buf[n] = c
		n++
	}
	if n > 6 && buf[n-1] == '/' {
		n--
	}
	norm := buf[5:n]
	if len(norm) == 5 && string(norm) == "/emby" {
		return "/emby/"
	}
	if len(norm) >= 6 && string(norm[:6]) == "/emby/" {
		return string(norm)
	}
	copy(buf[:5], "/emby")
	return string(buf[:n])
}

func normalizeEmbyPathUnicode(p string) string {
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
