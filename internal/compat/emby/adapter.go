package emby

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/compat"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/wshub"
)

const (
	// DefaultListenAddr is the standard Emby HTTP listen address.
	DefaultListenAddr = ":8096"

	// DefaultVersion is the advertised Emby-compatible server version string.
	DefaultVersion = "4.8.10.0"

	// TicksPerMillisecond converts canonical millisecond timestamps/durations to
	// Emby's 100-nanosecond tick unit (1 ms = 10,000 ticks) exclusively at the edge.
	TicksPerMillisecond int64 = 10_000

	// topicEmbyRemoteControl keeps Emby-specific remote-control capabilities and
	// playback commands strictly inside internal/compat/emby over the event bus.
	topicEmbyRemoteControl bus.Topic = "goby_emby_remote_control"

	// remoteCapsMaxEntries bounds per-node Emby remote-control capability cache size.
	remoteCapsMaxEntries = 16384
	// remoteCapsTTL expires stale remote-control capability registrations after 24 hours.
	remoteCapsTTL           = 24 * time.Hour
	remoteCapsPruneInterval = time.Minute

	// maxEmbyJSONBodyBytes caps JSON request bodies accepted by Emby compatibility
	// endpoints (including unauthenticated /Users/AuthenticateByName) to prevent OOM DoS.
	maxEmbyJSONBodyBytes int64 = 1 << 20
)

func decodeEmbyJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return io.EOF
	}
	limited := http.MaxBytesReader(w, r.Body, maxEmbyJSONBodyBytes)
	err := json.NewDecoder(limited).Decode(dst)
	if allowEmpty && errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func writeEmbyDecodeError(w http.ResponseWriter, err error, badReqMsg string) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeEmbyError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	writeEmbyError(w, http.StatusBadRequest, badReqMsg)
}

// Config configures the first-class Emby playback & consumption protocol adapter.
type Config struct {
	ServerID          string
	ServerName        string
	Version           string
	ListenAddr        string
	TicketTTL                 time.Duration
	ServerVideoCodecs         []string
	ServerVideoCodecsProvider func() []string
	GridDurationMS            int64
	TrustedProxies            []string

	Identity         *identity.Service
	LoginRateLimiter *identity.LoginRateLimiter
	Catalog          *catalog.Service
	Collections      *collections.Service
	Playstate      *playstate.Service
	MediaPlane     *mediaplane.Service
	Blobs          blob.Store
	Bus            bus.Bus
	Diagnostics    *playback.DecisionLog
	ReleaseSession func(sessionID int64)
	Now            func() time.Time
}

// Adapter implements compat.Adapter for the Emby playback & consumption protocol.
// Legacy Emby administration, plugin, and server-management endpoints are
// intentionally excluded (handled exclusively by Goby's native /admin/v1).
type Adapter struct {
	serverID          string
	serverName        string
	version           string
	listenAddr        string
	ticketTTL                 time.Duration
	serverVideoCodecs         []string
	serverVideoCodecsProvider func() []string
	gridDurationMS            int64

	identity       *identity.Service
	loginLimiter   *identity.LoginRateLimiter
	catalog        *catalog.Service
	collections    *collections.Service
	playstate      *playstate.Service
	mediaPlane     *mediaplane.Service
	blobs          blob.Store
	eventBus       bus.Bus
	diagnostics    *playback.DecisionLog
	releaseSession func(sessionID int64)
	playbackFacade *playback.SessionFacade
	now            func() time.Time

	handler http.Handler

	// Emby-local remote-control capability and command tracking (never enters Core).
	remoteMu            sync.RWMutex
	remoteCaps          map[int64]sessionCapabilities
	remoteCapsMax       int
	remoteCapsTTL       time.Duration
	remoteCapsLastPrune time.Time

	// Active RFC 6455 WebSocket connections keyed by auth session ID.
	wsHub          *wshub.Hub[*wsConn]
	trustedProxies *wshub.TrustedProxySet
	wsPingInterval time.Duration
	wsReadTimeout  time.Duration

	busMu           sync.Mutex
	unsubRC         func()
	unsubRevocation func()
	unsubPlaystate  func()
}

var _ compat.Adapter = (*Adapter)(nil)

type sessionCapabilities struct {
	SessionID            int64     `json:"session_id"`
	UserID               int64     `json:"user_id"`
	Client               string    `json:"client,omitempty"`
	DeviceID             string    `json:"device_id,omitempty"`
	DeviceName           string    `json:"device_name,omitempty"`
	SupportsMediaControl bool      `json:"supports_media_control"`
	PlayableMediaTypes   []string  `json:"playable_media_types,omitempty"`
	SupportedCommands    []string  `json:"supported_commands,omitempty"`
	UpdatedAtUnix        int64     `json:"updated_at_unix"`
	updatedAt            time.Time
}

type remoteControlBusMsg struct {
	Kind              string               `json:"kind"` // "capabilities" | "command" | "logout"
	Capabilities      *sessionCapabilities `json:"capabilities,omitempty"`
	SessionID         int64                `json:"session_id,omitempty"`
	Command           string               `json:"command,omitempty"`
	SeekPositionTicks *int64               `json:"seek_position_ticks,omitempty"`
	ControllingUserID int64                `json:"controlling_user_id,omitempty"`
}

// NewAdapter constructs an Emby consumption protocol adapter.
func NewAdapter(cfg Config) *Adapter {
	serverID := strings.TrimSpace(cfg.ServerID)
	if serverID == "" {
		serverID = idcodec.EncodeHex32(1)
	}
	serverName := strings.TrimSpace(cfg.ServerName)
	if serverName == "" {
		serverName = "Goby"
	}
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = DefaultVersion
	}
	listenAddr := strings.TrimSpace(cfg.ListenAddr)
	if listenAddr == "" {
		listenAddr = DefaultListenAddr
	}
	ticketTTL := cfg.TicketTTL
	if ticketTTL <= 0 {
		ticketTTL = ticket.DefaultTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	loginLimiter := cfg.LoginRateLimiter
	if loginLimiter == nil {
		rlCfg := identity.DefaultLoginRateLimiterConfig()
		rlCfg.Now = nowFn
		loginLimiter = identity.NewLoginRateLimiter(rlCfg)
	}

	a := &Adapter{
		serverID:                  serverID,
		serverName:                serverName,
		version:                   version,
		listenAddr:                listenAddr,
		ticketTTL:                 ticketTTL,
		serverVideoCodecs:         append([]string(nil), cfg.ServerVideoCodecs...),
		serverVideoCodecsProvider: cfg.ServerVideoCodecsProvider,
		gridDurationMS:            cfg.GridDurationMS,
		identity:                  cfg.Identity,
		loginLimiter:              loginLimiter,
		catalog:                   cfg.Catalog,
		collections:               cfg.Collections,
		playstate:         cfg.Playstate,
		mediaPlane:        cfg.MediaPlane,
		blobs:             cfg.Blobs,
		eventBus:          cfg.Bus,
		diagnostics:       cfg.Diagnostics,
		releaseSession:    cfg.ReleaseSession,
		now:               nowFn,
		remoteCaps:        make(map[int64]sessionCapabilities),
		wsHub:             wshub.NewHub[*wsConn](),
		trustedProxies:    wshub.NewTrustedProxySet(cfg.TrustedProxies),
	}
	var ticketMinter playback.TicketMinter
	if cfg.MediaPlane != nil {
		ticketMinter = cfg.MediaPlane
	}
	a.playbackFacade = playback.NewSessionFacade(playback.FacadeConfig{
		Catalog:                   cfg.Catalog,
		Playstate:                 cfg.Playstate,
		Tickets:                   ticketMinter,
		Diagnostics:               cfg.Diagnostics,
		ReleaseSession:            cfg.ReleaseSession,
		ServerVideoCodecs:         cfg.ServerVideoCodecs,
		ServerVideoCodecsProvider: cfg.ServerVideoCodecsProvider,
		GridDurationMS:            cfg.GridDurationMS,
		TicketTTL:                 ticketTTL,
		Now:                       nowFn,
	})
	a.handler = a.buildHandler()
	return a
}

// Name returns the unique protocol adapter name ("emby").
func (a *Adapter) Name() string { return "emby" }

// SetOnDemandProber attaches a playback-boundary fallback prober invoked only
// when Emby PlaybackInfo targets an asset still in probe_source='pending'.
func (a *Adapter) SetOnDemandProber(fn func(ctx context.Context, detail *catalog.ItemDetail) bool) {
	if a != nil && a.playbackFacade != nil {
		a.playbackFacade.SetOnDemandProber(fn)
	}
}

// DefaultListenAddr returns the default HTTP bind address (":8096").
func (a *Adapter) DefaultListenAddr() string { return a.listenAddr }

// Handler returns the HTTP handler serving Emby consumption routes (plus direct
// /media/v1/ ticketed delivery when MediaPlane is configured).
func (a *Adapter) Handler() http.Handler { return a.handler }

// Start attaches Emby-local event-bus subscriptions for remote-control signaling
// and cross-node session logout/revocation cleanup.
func (a *Adapter) Start(_ context.Context) error {
	if a.eventBus == nil {
		return nil
	}
	a.busMu.Lock()
	defer a.busMu.Unlock()
	if a.unsubRC != nil {
		return nil
	}
	a.unsubRC = a.eventBus.Subscribe(topicEmbyRemoteControl, func(_ context.Context, ev bus.Event) {
		var msg remoteControlBusMsg
		if err := json.Unmarshal(ev.Payload, &msg); err != nil {
			return
		}
		switch msg.Kind {
		case "capabilities":
			if msg.Capabilities != nil && msg.Capabilities.SessionID > 0 {
				a.putRemoteCaps(*msg.Capabilities)
			}
		case "command":
			if msg.SessionID > 0 && msg.Command != "" {
				a.pushPlaystateCommand(msg.SessionID, msg.Command, msg.SeekPositionTicks, msg.ControllingUserID)
			}
		case "logout":
			if msg.SessionID > 0 {
				a.cleanupSession(msg.SessionID)
			}
		}
	})
	a.unsubRevocation = a.eventBus.Subscribe(bus.TopicRevocation, func(_ context.Context, ev bus.Event) {
		if len(ev.Payload) == 0 {
			return
		}
		var entry identity.RevocationEntry
		if err := json.Unmarshal(ev.Payload, &entry); err != nil || entry.Clear || entry.RefreshTokenOnly {
			return
		}
		switch {
		case entry.Scope == identity.RevocationSession && entry.TargetID > 0:
			a.cleanupSession(entry.TargetID)
		case entry.AuthState != nil && entry.AuthState.Disabled && entry.AuthState.UserID > 0:
			a.cleanupUserSessions(entry.AuthState.UserID)
		case entry.Scope == identity.RevocationPolicy && entry.TargetID > 0:
			a.cleanupUserSessions(entry.TargetID)
		case entry.Scope == identity.RevocationUser && entry.AuthState == nil && entry.TargetID > 0:
			a.cleanupUserSessions(entry.TargetID)
		}
	})
	a.unsubPlaystate = a.eventBus.Subscribe(bus.TopicPlaystate, func(_ context.Context, ev bus.Event) {
		if len(ev.Payload) == 0 {
			return
		}
		var st playstate.ItemState
		if err := json.Unmarshal(ev.Payload, &st); err != nil {
			return
		}
		a.pushUserDataChanged(st)
	})
	return nil
}

// NotifyCatalogProjected pushes post-projection LibraryChanged notifications to
// authorized local Emby WebSocket clients strictly after the outbox projector
// commits Tantivy and refreshes local caches.
func (a *Adapter) NotifyCatalogProjected(batch catalog.CatalogProjectionBatch) {
	if a == nil || batch.InitialCatchUp || batch.FullReset {
		return
	}
	for _, lib := range batch.Libraries {
		itemIDs := make([]int64, 0, len(lib.UpsertedItemIDs)+len(lib.DeletedItemIDs)+len(lib.InvalidatedItems))
		itemIDs = append(itemIDs, lib.UpsertedItemIDs...)
		itemIDs = append(itemIDs, lib.DeletedItemIDs...)
		itemIDs = append(itemIDs, lib.InvalidatedItems...)
		if lib.AssetOnly && len(itemIDs) == 0 {
			continue
		}
		a.pushLibraryChanged(catalogDeltaBusMsg{
			LibraryID: lib.LibraryID,
			ItemIDs:   itemIDs,
			Upserted:  len(lib.UpsertedItemIDs),
		})
	}
}

// Close detaches any event-bus subscriptions and closes open WebSocket connections.
func (a *Adapter) Close() error {
	a.busMu.Lock()
	unsubRC := a.unsubRC
	unsubRev := a.unsubRevocation
	unsubPS := a.unsubPlaystate
	a.unsubRC = nil
	a.unsubRevocation = nil
	a.unsubPlaystate = nil
	a.busMu.Unlock()
	if unsubRC != nil {
		unsubRC()
	}
	if unsubRev != nil {
		unsubRev()
	}
	if unsubPS != nil {
		unsubPS()
	}
	a.closeAllWS()
	return nil
}

func (a *Adapter) effectiveRemoteCapsMax() int {
	if a.remoteCapsMax > 0 {
		return a.remoteCapsMax
	}
	return remoteCapsMaxEntries
}

func (a *Adapter) effectiveRemoteCapsTTL() time.Duration {
	if a.remoteCapsTTL > 0 {
		return a.remoteCapsTTL
	}
	return remoteCapsTTL
}

func (a *Adapter) remoteCapTimestamp(rc sessionCapabilities) time.Time {
	if !rc.updatedAt.IsZero() {
		return rc.updatedAt
	}
	if rc.UpdatedAtUnix > 0 {
		return time.Unix(rc.UpdatedAtUnix, 0).UTC()
	}
	return time.Time{}
}

func (a *Adapter) isRemoteCapExpired(rc sessionCapabilities, now time.Time) bool {
	ts := a.remoteCapTimestamp(rc)
	if ts.IsZero() {
		return false
	}
	return now.Sub(ts) >= a.effectiveRemoteCapsTTL()
}

func (a *Adapter) pruneRemoteCapsLocked(now time.Time) {
	ttl := a.effectiveRemoteCapsTTL()
	for sid, rc := range a.remoteCaps {
		ts := a.remoteCapTimestamp(rc)
		if !ts.IsZero() && now.Sub(ts) >= ttl {
			delete(a.remoteCaps, sid)
		}
	}
	a.remoteCapsLastPrune = now
}

func (a *Adapter) putRemoteCaps(caps sessionCapabilities) {
	if caps.SessionID <= 0 {
		return
	}
	now := a.now().UTC()
	if caps.updatedAt.IsZero() {
		if caps.UpdatedAtUnix > 0 {
			caps.updatedAt = time.Unix(caps.UpdatedAtUnix, 0).UTC()
		} else {
			caps.updatedAt = now
		}
	}
	caps.UpdatedAtUnix = caps.updatedAt.Unix()

	maxEntries := a.effectiveRemoteCapsMax()

	a.remoteMu.Lock()
	defer a.remoteMu.Unlock()

	if a.remoteCaps == nil {
		a.remoteCaps = make(map[int64]sessionCapabilities)
	}
	if len(a.remoteCaps) >= maxEntries || a.remoteCapsLastPrune.IsZero() || now.Sub(a.remoteCapsLastPrune) >= remoteCapsPruneInterval {
		a.pruneRemoteCapsLocked(now)
	}

	if _, exists := a.remoteCaps[caps.SessionID]; !exists {
		for len(a.remoteCaps) >= maxEntries {
			var (
				oldestSID  int64
				oldestTime time.Time
				haveOldest bool
			)
			for sid, rc := range a.remoteCaps {
				ts := a.remoteCapTimestamp(rc)
				if !haveOldest || ts.Before(oldestTime) || (ts.Equal(oldestTime) && sid < oldestSID) {
					oldestSID = sid
					oldestTime = ts
					haveOldest = true
				}
			}
			if !haveOldest {
				break
			}
			delete(a.remoteCaps, oldestSID)
		}
	}

	a.remoteCaps[caps.SessionID] = caps
}

func (a *Adapter) cleanupSession(sessionID int64) {
	if sessionID <= 0 {
		return
	}
	a.remoteMu.Lock()
	delete(a.remoteCaps, sessionID)
	a.remoteMu.Unlock()

	a.closeSessionWS(sessionID)
}

func (a *Adapter) cleanupUserSessions(userID int64) {
	if userID <= 0 {
		return
	}
	a.remoteMu.Lock()
	for sid, rc := range a.remoteCaps {
		if rc.UserID == userID {
			delete(a.remoteCaps, sid)
		}
	}
	a.remoteMu.Unlock()

	a.closeUserWS(userID)
}

func (a *Adapter) buildHandler() http.Handler {
	mux := http.NewServeMux()

	// Public identification, ping, branding & authentication.
	mux.HandleFunc("GET /emby/system/ping", a.handleSystemPing)
	mux.HandleFunc("POST /emby/system/ping", a.handleSystemPing)
	mux.HandleFunc("GET /emby/system/info/public", a.handleSystemInfoPublic)
	mux.HandleFunc("GET /emby/branding/configuration", a.handleBrandingConfiguration)
	mux.Handle("GET /emby/system/info", a.requireAuth(a.handleSystemInfo))
	mux.HandleFunc("GET /emby/users/public", a.handleUsersPublic)
	mux.Handle("GET /emby/users/me", a.requireAuth(a.handleGetCurrentUser))
	mux.Handle("GET /emby/users/{userId}", a.requireAuth(a.handleGetUser))
	mux.HandleFunc("POST /emby/users/authenticatebyname", a.handleAuthenticateByName)

	// WebSocket remote-control & keep-alive endpoints (matches /embywebsocket, /socket, /emby/embywebsocket, /emby/socket).
	mux.Handle("GET /emby/embywebsocket", a.requireAuth(a.handleWebSocket))
	mux.Handle("GET /emby/socket", a.requireAuth(a.handleWebSocket))

	// Catalog & browse consumption endpoints (authenticated).
	mux.Handle("GET /emby/users/{userId}/views", a.requireAuth(a.handleUserViews))
	mux.Handle("GET /emby/users/{userId}/items/counts", a.requireAuth(a.handleItemCounts))
	mux.Handle("GET /emby/items/counts", a.requireAuth(a.handleItemCounts))
	mux.Handle("GET /emby/users/{userId}/items/latest", a.requireAuth(a.handleUserItemsLatest))
	mux.Handle("GET /emby/users/{userId}/items/resume", a.requireAuth(a.handleUserItemsResume))
	mux.Handle("GET /emby/shows/nextup", a.requireAuth(a.handleShowsNextUp))
	mux.Handle("GET /emby/items", a.requireAuth(a.handleUserItemsOrCollections))
	mux.Handle("GET /emby/items/filters", a.requireAuth(a.handleItemsFilters))
	mux.Handle("GET /emby/genres", a.requireAuth(a.handleListEntities("genre", "Genre")))
	mux.Handle("GET /emby/persons", a.requireAuth(a.handleListEntities("person", "Person")))
	mux.Handle("GET /emby/studios", a.requireAuth(a.handleListEntities("studio", "Studio")))
	mux.Handle("GET /emby/users/{userId}/items", a.requireAuth(a.handleUserItemsOrCollections))
	mux.Handle("GET /emby/users/{userId}/items/{itemId}", a.requireAuth(a.handleUserItemDetailOrCollection))
	mux.Handle("GET /emby/items/{itemId}", a.requireAuth(a.handleUserItemDetailOrCollection))
	mux.Handle("GET /emby/users/{userId}/items/{itemId}/intros", a.requireAuth(a.handleItemIntros))
	mux.Handle("GET /emby/users/{userId}/items/{itemId}/specialfeatures", a.requireAuth(a.handleItemEmptyArray))
	mux.Handle("GET /emby/users/{userId}/items/{itemId}/localtrailers", a.requireAuth(a.handleItemEmptyArray))
	mux.Handle("GET /emby/items/{itemId}/similar", a.requireAuth(a.handleItemSimilar))
	mux.Handle("GET /emby/movies/{itemId}/similar", a.requireAuth(a.handleItemSimilar))
	mux.Handle("GET /emby/shows/{itemId}/similar", a.requireAuth(a.handleItemSimilar))
	mux.Handle("GET /emby/displaypreferences/{displayPreferencesId}", a.requireAuth(a.handleGetDisplayPreferences))
	mux.Handle("POST /emby/displaypreferences/{displayPreferencesId}", a.requireAuth(a.handlePostDisplayPreferences))

	// Collections (BoxSets) & Playlists.
	mux.Handle("POST /emby/collections", a.requireAuth(a.handleCreateCollection))
	mux.Handle("POST /emby/collections/{collectionId}/items", a.requireAuth(a.handleAddCollectionOrPlaylistItems))
	mux.Handle("DELETE /emby/collections/{collectionId}/items", a.requireAuth(a.handleRemoveCollectionOrPlaylistItems))
	mux.Handle("POST /emby/playlists", a.requireAuth(a.handleCreatePlaylist))
	mux.Handle("GET /emby/playlists/{collectionId}/items", a.requireAuth(a.handleGetPlaylistItems))
	mux.Handle("POST /emby/playlists/{collectionId}/items", a.requireAuth(a.handleAddCollectionOrPlaylistItems))
	mux.Handle("DELETE /emby/playlists/{collectionId}/items", a.requireAuth(a.handleRemoveCollectionOrPlaylistItems))
	mux.Handle("GET /emby/items/{itemId}/ancestors", a.requireAuth(a.handleItemAncestors))
	mux.Handle("GET /emby/items/{itemId}/thememedia", a.requireAuth(a.handleItemThemeMedia))
	mux.Handle("GET /emby/mediasegments/{itemId}", a.requireAuth(a.handleMediaSegments))
	mux.Handle("GET /emby/episode/{itemId}/introtimestamps", a.requireAuth(a.handleEpisodeIntroTimestamps))
	mux.Handle("GET /emby/shows/{seriesId}/seasons", a.requireAuth(a.handleShowSeasons))
	mux.Handle("GET /emby/shows/{seriesId}/episodes", a.requireAuth(a.handleShowEpisodes))
	mux.Handle("GET /emby/search/hints", a.requireAuth(a.handleSearchHints))

	// Playback negotiation, subtitle delivery & in-process zero-copy mediaplane delegation.
	mux.Handle("POST /emby/items/{itemId}/playbackinfo", a.requireAuth(a.handlePlaybackInfo))
	mux.Handle("GET /emby/items/{itemId}/playbackinfo", a.requireAuth(a.handlePlaybackInfo))
	mux.Handle("GET /emby/items/{itemId}/download", a.requireAuth(a.handleItemDownload))
	mux.Handle("GET /emby/items/{itemId}/file", a.requireAuth(a.handleItemDownload))
	mux.HandleFunc("GET /emby/items/{itemId}/trickplay.bif", a.handleTrickplayBIF)
	mux.HandleFunc("GET /emby/videos/{itemId}/trickplay.bif", a.handleTrickplayBIF)
	mux.HandleFunc("GET /emby/videos/{itemId}/index.bif", a.handleTrickplayBIF)
	mux.HandleFunc("GET /emby/videos/{itemId}/trickplay/{width}/{bifFile}", a.handleTrickplayBIF)
	mux.Handle("GET /emby/videos/{itemId}/{streamFile}", a.requireAuth(a.handleVideoStream))
	mux.Handle("GET /emby/audio/{itemId}/{streamFile}", a.requireAuth(a.handleAudioStream))
	mux.Handle("HEAD /emby/audio/{itemId}/{streamFile}", a.requireAuth(a.handleAudioStream))
	mux.Handle("DELETE /emby/videos/activeencodings", a.requireAuth(a.handleDeleteActiveEncodings))
	mux.HandleFunc("GET /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("HEAD /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("GET /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{startPosTicks}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("HEAD /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{startPosTicks}/{streamFile}", a.handleVideoSubtitle)
	mux.HandleFunc("GET /emby/items/{itemId}/images/{imageType}", a.handleItemImage)
	mux.HandleFunc("HEAD /emby/items/{itemId}/images/{imageType}", a.handleItemImage)
	mux.HandleFunc("GET /emby/items/{itemId}/images/{imageType}/{imageIndex}", a.handleItemImage)
	mux.HandleFunc("HEAD /emby/items/{itemId}/images/{imageType}/{imageIndex}", a.handleItemImage)

	// Playstate write-through & active sessions.
	mux.Handle("POST /emby/sessions/logout", a.requireAuth(a.handleSessionLogout))
	mux.Handle("POST /emby/sessions/playing", a.requireAuth(a.handleSessionPlaying))
	mux.Handle("POST /emby/sessions/playing/progress", a.requireAuth(a.handleSessionPlayingProgress))
	mux.Handle("POST /emby/sessions/playing/stopped", a.requireAuth(a.handleSessionPlayingStopped))
	mux.Handle("POST /emby/users/{userId}/playeditems/{itemId}", a.requireAuth(a.handleMarkPlayed))
	mux.Handle("DELETE /emby/users/{userId}/playeditems/{itemId}", a.requireAuth(a.handleUnmarkPlayed))
	mux.Handle("POST /emby/users/{userId}/favoriteitems/{itemId}", a.requireAuth(a.handleMarkFavorite))
	mux.Handle("DELETE /emby/users/{userId}/favoriteitems/{itemId}", a.requireAuth(a.handleUnmarkFavorite))
	mux.Handle("GET /emby/sessions", a.requireAuth(a.handleGetSessions))
	mux.Handle("POST /emby/sessions/capabilities", a.requireAuth(a.handlePostCapabilities))
	mux.Handle("POST /emby/sessions/capabilities/full", a.requireAuth(a.handlePostCapabilities))
	mux.Handle("POST /emby/sessions/{sessionId}/playing/{command}", a.requireAuth(a.handleRemotePlayCommand))

	// Dedicated sub-mux for in-process zero-transcode MPEG-TS HLS delivery so
	// /emby/videos/{itemId}/remux-ts/{track}/seg/{segment} does not collide with
	// /emby/videos/{itemId}/{mediaSourceId}/subtitles/{index}/{streamFile} in ServeMux.
	remuxTSMux := http.NewServeMux()
	remuxTSMux.HandleFunc("GET /emby/videos/{itemId}/remux-ts/master.m3u8", a.handleVideoRemuxTSMaster)
	remuxTSMux.HandleFunc("HEAD /emby/videos/{itemId}/remux-ts/master.m3u8", a.handleVideoRemuxTSMaster)
	remuxTSMux.HandleFunc("GET /emby/videos/{itemId}/remux-ts/{track}/main.m3u8", a.handleVideoRemuxTSPlaylist)
	remuxTSMux.HandleFunc("HEAD /emby/videos/{itemId}/remux-ts/{track}/main.m3u8", a.handleVideoRemuxTSPlaylist)
	remuxTSMux.HandleFunc("GET /emby/videos/{itemId}/remux-ts/{track}/seg/{segment}", a.handleVideoRemuxTSSegment)
	remuxTSMux.HandleFunc("HEAD /emby/videos/{itemId}/remux-ts/{track}/seg/{segment}", a.handleVideoRemuxTSSegment)

	var mpHandler http.Handler
	if a.mediaPlane != nil {
		mpHandler = a.mediaPlane.Handler()
	}

	return canonicalizeEmbyPath(mux, remuxTSMux, mpHandler)
}

// canonicalizeEmbyPath routes /media/v1/* directly to the stateless mediaplane
// handler (preserving exact path casing and skipping Emby auth), and normalizes
// both /emby/... and bare /... Emby paths in arbitrary casing to lowercase /emby/...
func canonicalizeEmbyPath(embyMux, remuxTSMux, mediaPlaneHandler http.Handler) http.Handler {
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
		targetMux := embyMux
		if remuxTSMux != nil && strings.HasPrefix(canon, "/emby/videos/") && strings.Contains(canon, "/remux-ts/") {
			targetMux = remuxTSMux
		}
		if canon == origPath {
			targetMux.ServeHTTP(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		u := *r.URL
		u.Path = canon
		u.RawPath = ""
		r2.URL = &u
		targetMux.ServeHTTP(w, r2)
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

type principalCtxKey struct{}

func withPrincipal(ctx context.Context, p identity.Principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, p)
}

func principalFromContext(ctx context.Context) (identity.Principal, bool) {
	p, ok := ctx.Value(principalCtxKey{}).(identity.Principal)
	return p, ok
}

// requireAuth extracts Emby authentication tokens from X-Emby-Token,
// X-MediaBrowser-Token, Authorization / X-Emby-Authorization MediaBrowser
// headers, or api_key query param and resolves the Principal via identity.Service.
func (a *Adapter) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.identity == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
			return
		}
		tok := extractEmbyToken(r)
		if tok == "" {
			writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
			return
		}
		p, err := a.identity.ResolveToken(r.Context(), tok)
		if err != nil {
			if errors.Is(err, identity.ErrDisabled) {
				writeEmbyError(w, http.StatusForbidden, "user account disabled")
				return
			}
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired token")
			return
		}
		next(w, r.WithContext(withPrincipal(r.Context(), p)))
	})
}

type embyAuthHeader struct {
	Client   string
	Device   string
	DeviceID string
	Version  string
	Token    string
}

func extractEmbyToken(r *http.Request) string {
	if tok := strings.TrimSpace(r.Header.Get("X-Emby-Token")); tok != "" {
		return tok
	}
	if tok := strings.TrimSpace(r.Header.Get("X-MediaBrowser-Token")); tok != "" {
		return tok
	}
	for _, hdrName := range []string{"Authorization", "X-Emby-Authorization"} {
		if raw := strings.TrimSpace(r.Header.Get(hdrName)); raw != "" {
			parsed := parseMediaBrowserHeader(raw)
			if parsed.Token != "" {
				return parsed.Token
			}
		}
	}
	q := r.URL.Query()
	for _, key := range []string{"api_key", "ApiKey", "X-Emby-Token", "X-MediaBrowser-Token"} {
		if tok := strings.TrimSpace(queryParam(q, key)); tok != "" {
			return tok
		}
	}
	return ""
}

func extractClientHeader(r *http.Request) embyAuthHeader {
	var out embyAuthHeader
	for _, hdrName := range []string{"Authorization", "X-Emby-Authorization"} {
		if raw := strings.TrimSpace(r.Header.Get(hdrName)); raw != "" {
			parsed := parseMediaBrowserHeader(raw)
			if parsed.Client != "" || parsed.Device != "" || parsed.DeviceID != "" || parsed.Token != "" {
				out = parsed
				break
			}
		}
	}
	q := r.URL.Query()
	if out.Client == "" {
		out.Client = firstNonEmpty(strings.TrimSpace(r.Header.Get("X-Emby-Client")), strings.TrimSpace(queryParam(q, "X-Emby-Client")))
	}
	if out.Device == "" {
		out.Device = firstNonEmpty(strings.TrimSpace(r.Header.Get("X-Emby-Device-Name")), strings.TrimSpace(queryParam(q, "X-Emby-Device-Name")))
	}
	if out.DeviceID == "" {
		out.DeviceID = firstNonEmpty(strings.TrimSpace(r.Header.Get("X-Emby-Device-Id")), strings.TrimSpace(queryParam(q, "X-Emby-Device-Id")))
	}
	if out.Version == "" {
		out.Version = firstNonEmpty(strings.TrimSpace(r.Header.Get("X-Emby-Client-Version")), strings.TrimSpace(queryParam(q, "X-Emby-Client-Version")))
	}
	return out
}

// parseMediaBrowserHeader parses headers such as:
//   MediaBrowser Client="Emby Web", Device="Chrome", DeviceId="dev-1", Version="4.8.0", Token="abc"
func parseMediaBrowserHeader(raw string) embyAuthHeader {
	var out embyAuthHeader
	rest := strings.TrimSpace(raw)
	if idx := strings.IndexByte(rest, ' '); idx > 0 {
		scheme := strings.ToLower(rest[:idx])
		if scheme == "mediabrowser" || scheme == "emby" {
			rest = strings.TrimSpace(rest[idx+1:])
		}
	}

	for len(rest) > 0 {
		rest = strings.TrimLeft(rest, " ,\t")
		if rest == "" {
			break
		}
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = strings.TrimLeft(rest[eq+1:], " \t")
		var val string
		if len(rest) > 0 && rest[0] == '"' {
			rest = rest[1:]
			end := strings.IndexByte(rest, '"')
			if end >= 0 {
				val = rest[:end]
				rest = rest[end+1:]
			} else {
				val = rest
				rest = ""
			}
		} else {
			end := strings.IndexByte(rest, ',')
			if end >= 0 {
				val = strings.TrimSpace(rest[:end])
				rest = rest[end+1:]
			} else {
				val = strings.TrimSpace(rest)
				rest = ""
			}
		}

		switch key {
		case "client":
			out.Client = val
		case "device":
			out.Device = val
		case "deviceid":
			out.DeviceID = val
		case "version":
			out.Version = val
		case "token":
			out.Token = val
		}
	}
	return out
}

// --- Public System Info & Login ---

type publicSystemInfoDto struct {
	ID              string `json:"Id"`
	ServerName      string `json:"ServerName"`
	Version         string `json:"Version"`
	LocalAddress    string `json:"LocalAddress,omitempty"`
	OperatingSystem string `json:"OperatingSystem,omitempty"`
}

type systemInfoDto struct {
	ID                     string `json:"Id"`
	ServerName             string `json:"ServerName"`
	Version                string `json:"Version"`
	OperatingSystem        string `json:"OperatingSystem"`
	HasPendingRestart      bool   `json:"HasPendingRestart"`
	SupportsLibraryMonitor bool   `json:"SupportsLibraryMonitor"`
}

func (a *Adapter) handleSystemPing(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte("Emby Server"))
	}
}

func (a *Adapter) handleSystemInfoPublic(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, publicSystemInfoDto{
		ID:              a.serverID,
		ServerName:      a.serverName,
		Version:         a.version,
		OperatingSystem: "Linux",
	})
}

func (a *Adapter) handleSystemInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, systemInfoDto{
		ID:                     a.serverID,
		ServerName:             a.serverName,
		Version:                a.version,
		OperatingSystem:        "Linux",
		HasPendingRestart:      false,
		SupportsLibraryMonitor: true,
	})
}

type brandingConfigDto struct {
	LoginDisclaimer     string `json:"LoginDisclaimer"`
	CustomCSS           string `json:"CustomCss"`
	SplashscreenEnabled bool   `json:"SplashscreenEnabled"`
}

func (a *Adapter) handleBrandingConfiguration(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, brandingConfigDto{
		LoginDisclaimer:     "",
		CustomCSS:           "",
		SplashscreenEnabled: false,
	})
}

// POST /emby/Sessions/Logout
func (a *Adapter) handleSessionLogout(w http.ResponseWriter, r *http.Request) {
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return
	}
	principal, ok := principalFromContext(r.Context())
	if !ok || principal.SessionID <= 0 {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if err := a.identity.RevokeSession(r.Context(), principal.SessionID); err != nil && !errors.Is(err, identity.ErrNotFound) {
		writeEmbyError(w, http.StatusInternalServerError, "failed to revoke session")
		return
	}

	a.cleanupSession(principal.SessionID)
	if a.eventBus != nil {
		_ = a.eventBus.Publish(r.Context(), topicEmbyRemoteControl, remoteControlBusMsg{
			Kind:      "logout",
			SessionID: principal.SessionID,
		})
	}
	if a.playstate != nil {
		a.playstate.ClearActiveStream(r.Context(), principal.SessionID)
	}
	if a.releaseSession != nil {
		a.releaseSession(principal.SessionID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *Adapter) handleUsersPublic(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []embyUserDto{})
}

// GET /emby/Users/Me
func (a *Adapter) handleGetCurrentUser(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFromContext(r.Context())
	writeJSON(w, http.StatusOK, a.toEmbyUserDto(principal.User))
}

func (a *Adapter) handleGetUser(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFromContext(r.Context())
	rawUserID := strings.TrimSpace(r.PathValue("userId"))
	targetID, err := idcodec.ParseFlexibleID(rawUserID)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid userId")
		return
	}
	if targetID == principal.User.ID {
		writeJSON(w, http.StatusOK, a.toEmbyUserDto(principal.User))
		return
	}
	if !principal.User.IsAdmin() {
		writeEmbyError(w, http.StatusForbidden, "cannot access another user's profile")
		return
	}
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return
	}
	targetUser, err := a.identity.GetUser(r.Context(), targetID)
	if err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			writeEmbyError(w, http.StatusNotFound, "user not found")
			return
		}
		writeEmbyError(w, http.StatusInternalServerError, "failed to load user")
		return
	}
	writeJSON(w, http.StatusOK, a.toEmbyUserDto(targetUser))
}

type authenticateByNameRequest struct {
	Username string `json:"Username"`
	Pw       string `json:"Pw"`
	Password string `json:"Password"`
}

type embyUserPolicyDto struct {
	IsAdministrator                bool     `json:"IsAdministrator"`
	IsDisabled                     bool     `json:"IsDisabled"`
	EnableMediaPlayback            bool     `json:"EnableMediaPlayback"`
	EnableAudioPlaybackTranscoding bool     `json:"EnableAudioPlaybackTranscoding"`
	EnableVideoPlaybackTranscoding bool     `json:"EnableVideoPlaybackTranscoding"`
	EnablePlaybackRemuxing         bool     `json:"EnablePlaybackRemuxing"`
	EnableContentDownloading       bool     `json:"EnableContentDownloading"`
	EnableAllFolders               bool     `json:"EnableAllFolders"`
	EnabledFolders                 []string `json:"EnabledFolders,omitempty"`
	RemoteClientBitrateLimit       int64    `json:"RemoteClientBitrateLimit,omitempty"`
}

type embyUserConfigDto struct {
	AudioLanguagePreference    string `json:"AudioLanguagePreference,omitempty"`
	PlayDefaultAudioTrack      bool   `json:"PlayDefaultAudioTrack"`
	SubtitleLanguagePreference string `json:"SubtitleLanguagePreference,omitempty"`
	SubtitleMode               string `json:"SubtitleMode"`
	EnableNextEpisodeAutoPlay  bool   `json:"EnableNextEpisodeAutoPlay"`
}

type embyUserDto struct {
	Name                  string            `json:"Name"`
	ServerID              string            `json:"ServerId"`
	ID                    string            `json:"Id"`
	HasPassword           bool              `json:"HasPassword"`
	HasConfiguredPassword bool              `json:"HasConfiguredPassword"`
	Configuration         embyUserConfigDto `json:"Configuration"`
	Policy                embyUserPolicyDto `json:"Policy"`
}

type authenticationResultDto struct {
	User        embyUserDto    `json:"User"`
	SessionInfo sessionInfoDto `json:"SessionInfo"`
	AccessToken string         `json:"AccessToken"`
	ServerID    string         `json:"ServerId"`
}

func (a *Adapter) handleAuthenticateByName(w http.ResponseWriter, r *http.Request) {
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return
	}
	var req authenticateByNameRequest
	if err := decodeEmbyJSON(w, r, &req, false); err != nil {
		writeEmbyDecodeError(w, err, "invalid request body")
		return
	}
	clientIP := a.loginLimiter.ClientIP(r)
	if a.loginLimiter != nil {
		if ok, retryAfter := a.loginLimiter.Allow(clientIP, req.Username); !ok {
			secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeEmbyError(w, http.StatusTooManyRequests, "too many failed login attempts; please try again later")
			return
		}
	}
	pw := req.Pw
	if pw == "" {
		pw = req.Password
	}
	hdr := extractClientHeader(r)
	clientName := hdr.Client
	if clientName == "" {
		clientName = "EmbyClient"
	}
	deviceID := hdr.DeviceID
	if deviceID == "" {
		deviceID = "emby-device"
	}
	deviceName := hdr.Device
	if deviceName == "" {
		deviceName = clientName
	}

	rawToken, principal, err := a.identity.Authenticate(
		r.Context(),
		req.Username,
		pw,
		clientName,
		deviceID,
		"emby",
		0,
	)
	if err != nil {
		if a.loginLimiter != nil && (errors.Is(err, identity.ErrUnauthorized) || errors.Is(err, identity.ErrDisabled)) {
			a.loginLimiter.RecordFailure(clientIP, req.Username)
		}
		switch {
		case errors.Is(err, identity.ErrUnauthorized):
			writeEmbyError(w, http.StatusUnauthorized, "invalid username or password")
		case errors.Is(err, identity.ErrDisabled):
			writeEmbyError(w, http.StatusForbidden, "user account disabled")
		case errors.Is(err, identity.ErrForbidden):
			writeEmbyError(w, http.StatusForbidden, "session limit reached")
		default:
			writeEmbyError(w, http.StatusInternalServerError, "authentication failed")
		}
		return
	}
	if a.loginLimiter != nil {
		a.loginLimiter.RecordSuccess(clientIP, req.Username)
	}

	nowStr := a.now().UTC().Format(time.RFC3339Nano)
	resp := authenticationResultDto{
		User: a.toEmbyUserDto(principal.User),
		SessionInfo: sessionInfoDto{
			ID:                    idcodec.EncodeHex32(principal.SessionID),
			UserID:                idcodec.EncodeHex32(principal.User.ID),
			UserName:              principal.User.Username,
			Client:                clientName,
			DeviceID:              deviceID,
			DeviceName:            deviceName,
			ServerID:              a.serverID,
			SupportsRemoteControl: false,
			LastActivityDate:      nowStr,
		},
		AccessToken: rawToken,
		ServerID:    a.serverID,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *Adapter) toEmbyUserDto(u identity.User) embyUserDto {
	enabledFolders := make([]string, 0, len(u.AllowedLibraries))
	for _, libID := range u.AllowedLibraries {
		enabledFolders = append(enabledFolders, idcodec.EncodeHex32(libID))
	}
	audioLang, _ := u.UIPrefs["preferred_audio_lang"].(string)
	subLang, _ := u.UIPrefs["preferred_sub_lang"].(string)
	autoPlayNext := true
	if v, ok := u.UIPrefs["auto_play_next"].(bool); ok {
		autoPlayNext = v
	}
	subtitleMode := "Default"
	if strings.EqualFold(strings.TrimSpace(subLang), "off") {
		subtitleMode = "None"
		subLang = ""
	}
	return embyUserDto{
		Name:                  u.Username,
		ServerID:              a.serverID,
		ID:                    idcodec.EncodeHex32(u.ID),
		HasPassword:           true,
		HasConfiguredPassword: true,
		Configuration: embyUserConfigDto{
			AudioLanguagePreference:    strings.TrimSpace(audioLang),
			PlayDefaultAudioTrack:      strings.TrimSpace(audioLang) == "",
			SubtitleLanguagePreference: strings.TrimSpace(subLang),
			SubtitleMode:               subtitleMode,
			EnableNextEpisodeAutoPlay:  autoPlayNext,
		},
		Policy: embyUserPolicyDto{
			IsAdministrator:                u.IsAdmin(),
			IsDisabled:                     u.Disabled,
			EnableMediaPlayback:            !u.Disabled,
			EnableAudioPlaybackTranscoding: u.AllowTranscode,
			EnableVideoPlaybackTranscoding: u.AllowTranscode,
			EnablePlaybackRemuxing:         true,
			EnableContentDownloading:       u.AllowDownload,
			EnableAllFolders:               u.IsAdmin(),
			EnabledFolders:                 enabledFolders,
			RemoteClientBitrateLimit:       u.MaxBitrateBPS,
		},
	}
}

// --- Edge Conversions & Shared HTTP Helpers ---

func msToTicks(ms int64) int64 {
	if ms <= 0 {
		return 0
	}
	return ms * TicksPerMillisecond
}

func ticksToMS(ticks int64) int64 {
	if ticks <= 0 {
		return 0
	}
	return ticks / TicksPerMillisecond
}

func formatUnixTimestamp(ts int64) string {
	if ts <= 0 {
		return ""
	}
	if ts >= 1_000_000_000_000 {
		return time.UnixMilli(ts).UTC().Format(time.RFC3339)
	}
	return time.Unix(ts, 0).UTC().Format(time.RFC3339)
}

func userAccessFromUser(u identity.User) catalog.UserAccess {
	acc := catalog.UserAccess{
		UserID:            u.ID,
		AllLibraries:      u.IsAdmin(),
		MaxParentalRating: u.MaxParentalRating,
		BlockedTags:       u.BlockedTags,
	}
	if !acc.AllLibraries {
		acc.AllowedLibraries = make(map[int64]struct{}, len(u.AllowedLibraries))
		for _, id := range u.AllowedLibraries {
			acc.AllowedLibraries[id] = struct{}{}
		}
	}
	return acc
}

// resolveUserAccess checks that the authenticated principal is allowed to act on
// rawUserID (matching their own ID or holding the admin role) and returns the
// target user's catalog.UserAccess. When rawUserID is empty, it defaults to the
// authenticated principal.
func (a *Adapter) resolveUserAccess(ctx context.Context, principal identity.Principal, rawUserID string) (int64, catalog.UserAccess, int, string) {
	rawUserID = strings.TrimSpace(rawUserID)
	if rawUserID == "" {
		return principal.User.ID, userAccessFromUser(principal.User), 0, ""
	}
	targetID, err := idcodec.ParseFlexibleID(rawUserID)
	if err != nil {
		return 0, catalog.UserAccess{}, http.StatusBadRequest, "invalid userId"
	}
	if targetID == principal.User.ID {
		return targetID, userAccessFromUser(principal.User), 0, ""
	}
	if !principal.User.IsAdmin() {
		return 0, catalog.UserAccess{}, http.StatusForbidden, "cannot access another user's resources"
	}
	if a.identity != nil {
		if targetUser, err := a.identity.GetUser(ctx, targetID); err == nil {
			return targetID, userAccessFromUser(targetUser), 0, ""
		}
	}
	acc := userAccessFromUser(principal.User)
	acc.UserID = targetID
	return targetID, acc, 0, ""
}

func queryParam(q url.Values, name string) string {
	if v := q.Get(name); v != "" {
		return v
	}
	for k, vals := range q {
		if strings.EqualFold(k, name) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

func queryInt(q url.Values, name string, def int) int {
	raw := strings.TrimSpace(queryParam(q, name))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

func queryInt64(q url.Values, name string, def int64) int64 {
	raw := strings.TrimSpace(queryParam(q, name))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	return v
}

func queryBoolPtr(q url.Values, name string) *bool {
	raw := strings.TrimSpace(queryParam(q, name))
	if raw == "" {
		return nil
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return nil
	}
	return &b
}

func queryIntPtr(q url.Values, name string) *int {
	raw := strings.TrimSpace(queryParam(q, name))
	if raw == "" {
		return nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return nil
	}
	return &v
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeEmbyError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"error":   http.StatusText(status),
		"message": msg,
	})
}

func writeCatalogError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, catalog.ErrNotFound):
		writeEmbyError(w, http.StatusNotFound, "item not found")
	case errors.Is(err, catalog.ErrForbidden):
		writeEmbyError(w, http.StatusForbidden, "access denied")
	case errors.Is(err, catalog.ErrSearchUnavailable):
		w.Header().Set("Retry-After", "1")
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog search index warming up")
	default:
		writeEmbyError(w, http.StatusInternalServerError, "catalog error")
	}
}
