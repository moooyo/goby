package plex

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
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
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

const (
	// DefaultListenAddr is the standard Plex Media Server HTTP port.
	DefaultListenAddr = ":32400"

	defaultMachineIdentifier = "goby-plex-local"
	defaultFriendlyName      = "Goby"
	defaultServerVersion     = "1.41.0.0-goby"
	defaultPlatform          = "Linux"
	defaultPlatformVersion   = "clean-room"
	defaultPlexProtocol      = "1.0"
)

// Compile-time check that *Adapter implements compat.Adapter.
var _ compat.Adapter = (*Adapter)(nil)

// Config configures the pluggable local Plex HTTP protocol adapter.
type Config struct {
	MachineIdentifier string
	FriendlyName      string
	Version           string
	Platform          string
	PlatformVersion   string
	TicketTTL                 time.Duration
	ServerVideoCodecs         []string
	ServerVideoCodecsProvider func() []string
	GridDurationMS            int64
	Now               func() time.Time

	Identity       *identity.Service
	Catalog        *catalog.Service
	Collections    *collections.Service
	Playstate      *playstate.Service
	MediaPlane     *mediaplane.Service
	Diagnostics    *playback.DecisionLog
	ReleaseSession func(sessionID int64)

	// Optional hooks to resolve an asset's owning library ID and catalog item ID
	// for direct-part RBAC, parental rating, and blocked-tag enforcement.
	AssetLibraryID func(ctx context.Context, assetID int64) (int64, bool)
	AssetItemID    func(ctx context.Context, assetID int64) (int64, bool)
}

// Adapter implements the local Plex Media Server HTTP protocol surface
// (XML + JSON dual serialization, MediaContainer, Hubs, direct int64 ratingKey,
// millisecond /:/timeline, and in-process mediaplane delegation with zero 302 redirects).
type Adapter struct {
	cfg     Config
	mux     *http.ServeMux
	handler http.Handler

	mu      sync.Mutex
	started bool
	closed  bool
}

// NewAdapter constructs a pluggable Plex protocol adapter wired to core services.
func NewAdapter(cfg Config) *Adapter {
	if cfg.MachineIdentifier == "" {
		cfg.MachineIdentifier = defaultMachineIdentifier
	}
	if cfg.FriendlyName == "" {
		cfg.FriendlyName = defaultFriendlyName
	}
	if cfg.Version == "" {
		cfg.Version = defaultServerVersion
	}
	if cfg.Platform == "" {
		cfg.Platform = defaultPlatform
	}
	if cfg.PlatformVersion == "" {
		cfg.PlatformVersion = defaultPlatformVersion
	}
	if cfg.TicketTTL <= 0 {
		cfg.TicketTTL = ticket.DefaultTTL
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}

	a := &Adapter{
		cfg: cfg,
		mux: http.NewServeMux(),
	}
	a.registerRoutes()
	a.handler = a.withPlexHeaders(a.mux)
	return a
}

// Name returns the adapter identifier "plex".
func (a *Adapter) Name() string { return "plex" }

// DefaultListenAddr returns the default Plex HTTP listen address ":32400".
func (a *Adapter) DefaultListenAddr() string { return DefaultListenAddr }

// Handler returns the HTTP handler serving the local Plex protocol surface.
func (a *Adapter) Handler() http.Handler { return a.handler }

// Start transitions the adapter into the running state.
func (a *Adapter) Start(_ context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return errors.New("plex: adapter already closed")
	}
	a.started = true
	return nil
}

// Close marks the adapter closed and releases any adapter-owned resources.
func (a *Adapter) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	a.started = false
	return nil
}

func (a *Adapter) now() time.Time {
	return a.cfg.Now().UTC()
}

func (a *Adapter) registerRoutes() {
	// Server discovery / identity endpoints.
	a.mux.HandleFunc("GET /identity", a.handleIdentity)
	a.mux.HandleFunc("GET /{$}", a.requireAuth(a.handleRoot))

	// Library, Hubs, Metadata, and Search endpoints.
	a.mux.HandleFunc("GET /library/sections", a.requireAuth(a.handleLibrarySections))
	a.mux.HandleFunc("GET /library/sections/{sectionId}/all", a.requireAuth(a.handleLibrarySectionAll))
	a.mux.HandleFunc("GET /library/sections/{sectionId}/collections", a.requireAuth(a.handlePlexSectionCollections))
	a.mux.HandleFunc("GET /library/sections/{sectionId}/recentlyAdded", a.requireAuth(a.handleLibrarySectionRecentlyAdded))
	a.mux.HandleFunc("GET /library/sections/{sectionId}/onDeck", a.requireAuth(a.handleLibrarySectionOnDeck))

	// Playlists.
	a.mux.HandleFunc("GET /playlists", a.requireAuth(a.handlePlexListPlaylists))
	a.mux.HandleFunc("POST /playlists", a.requireAuth(a.handlePlexCreatePlaylist))
	a.mux.HandleFunc("GET /playlists/{playlistId}/items", a.requireAuth(a.handlePlexPlaylistItems))
	a.mux.HandleFunc("PUT /playlists/{playlistId}/items", a.requireAuth(a.handlePlexAddPlaylistItems))
	a.mux.HandleFunc("DELETE /playlists/{playlistId}/items/{entryId}", a.requireAuth(a.handlePlexRemovePlaylistItem))
	a.mux.HandleFunc("DELETE /playlists/{playlistId}", a.requireAuth(a.handlePlexDeletePlaylist))
	a.mux.HandleFunc("GET /library/recentlyAdded", a.requireAuth(a.handleLibraryRecentlyAdded))
	a.mux.HandleFunc("GET /library/onDeck", a.requireAuth(a.handleLibraryOnDeck))
	a.mux.HandleFunc("GET /hubs", a.requireAuth(a.handleHubs))
	a.mux.HandleFunc("GET /hubs/continueWatching", a.requireAuth(a.handleContinueWatching))
	a.mux.HandleFunc("GET /library/metadata/{ratingKey}", a.requireAuth(a.handleMetadata))
	a.mux.HandleFunc("GET /library/metadata/{ratingKey}/children", a.requireAuth(a.handleMetadataChildren))
	a.mux.HandleFunc("GET /library/metadata/{ratingKey}/allLeaves", a.requireAuth(a.handleMetadataAllLeaves))
	a.mux.HandleFunc("GET /library/streams/{assetId}/{streamIndex}", a.requireAuth(a.handleLibraryStream))
	a.mux.HandleFunc("HEAD /library/streams/{assetId}/{streamIndex}", a.requireAuth(a.handleLibraryStream))
	a.mux.HandleFunc("GET /search", a.requireAuth(a.handleSearch))
	a.mux.HandleFunc("GET /hubs/search", a.requireAuth(a.handleSearch))

	// Playstate timeline & scrobble endpoints.
	a.mux.HandleFunc("GET /:/timeline", a.requireAuth(a.handleTimeline))
	a.mux.HandleFunc("POST /:/timeline", a.requireAuth(a.handleTimeline))
	a.mux.HandleFunc("GET /:/scrobble", a.requireAuth(a.handleScrobble))
	a.mux.HandleFunc("GET /:/unscrobble", a.requireAuth(a.handleUnscrobble))

	// Media delivery & Universal Transcode endpoints (delegated in-process to mediaplane).
	a.mux.HandleFunc("GET /video/:/transcode/universal/start.m3u8", a.requireAuth(a.handleUniversalTranscodeStart))
	a.mux.HandleFunc("HEAD /video/:/transcode/universal/start.m3u8", a.requireAuth(a.handleUniversalTranscodeStart))
	a.mux.HandleFunc("GET /video/:/transcode/universal/decision", a.requireAuth(a.handleUniversalTranscodeDecision))
	a.mux.HandleFunc("GET /video/:/transcode/universal/ping", a.requireAuth(a.handleUniversalTranscodePing))
	a.mux.HandleFunc("GET /video/:/transcode/universal/stop", a.requireAuth(a.handleUniversalTranscodeStop))
	a.mux.HandleFunc("DELETE /video/:/transcode/universal/stop", a.requireAuth(a.handleUniversalTranscodeStop))
	a.mux.HandleFunc("GET /photo/:/transcode", a.requireAuth(a.handlePhotoTranscode))
	a.mux.HandleFunc("HEAD /photo/:/transcode", a.requireAuth(a.handlePhotoTranscode))
	a.mux.HandleFunc("GET /library/parts/{assetId}/{fileName}", a.requireAuth(a.handlePartFile))
	a.mux.HandleFunc("HEAD /library/parts/{assetId}/{fileName}", a.requireAuth(a.handlePartFile))
	a.mux.HandleFunc("GET /library/parts/{assetId}/{partId}/{fileName}", a.requireAuth(a.handlePartFile))
	a.mux.HandleFunc("HEAD /library/parts/{assetId}/{partId}/{fileName}", a.requireAuth(a.handlePartFile))
	a.mux.HandleFunc("GET /library/metadata/{ratingKey}/thumb", a.requireAuth(a.handleMetadataThumb))
	a.mux.HandleFunc("GET /library/metadata/{ratingKey}/thumb/{ts}", a.requireAuth(a.handleMetadataThumb))
	a.mux.HandleFunc("GET /library/metadata/{ratingKey}/art", a.requireAuth(a.handleMetadataArt))
	a.mux.HandleFunc("GET /library/metadata/{ratingKey}/art/{ts}", a.requireAuth(a.handleMetadataArt))

	// Mount stateless HMAC-authenticated mediaplane routes so clients following
	// rewritten HLS playlist URIs can fetch init/segments directly on this listener.
	if a.cfg.MediaPlane != nil {
		mpHandler := a.cfg.MediaPlane.Handler()
		a.mux.Handle("/media/v1/", mpHandler)
	}
}

func (a *Adapter) withPlexHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Plex-Protocol", defaultPlexProtocol)
		next.ServeHTTP(w, r)
	})
}

type authedHandler func(w http.ResponseWriter, r *http.Request, principal identity.Principal)

func (a *Adapter) requireAuth(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.Identity == nil {
			http.Error(w, "identity service unavailable", http.StatusServiceUnavailable)
			return
		}
		tok := extractPlexToken(r)
		if tok == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		principal, err := a.cfg.Identity.ResolveToken(r.Context(), tok)
		if err != nil {
			switch {
			case errors.Is(err, identity.ErrDisabled), errors.Is(err, identity.ErrForbidden):
				http.Error(w, "forbidden", http.StatusForbidden)
			case errors.Is(err, identity.ErrUnauthorized):
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			default:
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
			return
		}
		next(w, r, principal)
	}
}

func extractPlexToken(r *http.Request) string {
	if tok := strings.TrimSpace(r.Header.Get("X-Plex-Token")); tok != "" {
		return tok
	}
	if r.URL != nil {
		if tok := strings.TrimSpace(r.URL.Query().Get("X-Plex-Token")); tok != "" {
			return tok
		}
	}
	return ""
}

func userAccessFromPrincipal(p identity.Principal) catalog.UserAccess {
	access := catalog.UserAccess{
		UserID:            p.User.ID,
		AllLibraries:      p.User.IsAdmin(),
		MaxParentalRating: p.User.MaxParentalRating,
		BlockedTags:       p.User.BlockedTags,
	}
	if !access.AllLibraries && len(p.User.AllowedLibraries) > 0 {
		allowed := make(map[int64]struct{}, len(p.User.AllowedLibraries))
		for _, id := range p.User.AllowedLibraries {
			allowed[id] = struct{}{}
		}
		access.AllowedLibraries = allowed
	}
	return access
}

func (a *Adapter) handleIdentity(w http.ResponseWriter, r *http.Request) {
	zero := 0
	writeContainer(w, r, MediaContainer{
		Size:              0,
		MachineIdentifier: a.cfg.MachineIdentifier,
		FriendlyName:      a.cfg.FriendlyName,
		Version:           a.cfg.Version,
		Platform:          a.cfg.Platform,
		PlatformVersion:   a.cfg.PlatformVersion,
		MyPlex:            &zero,
		Claimed:           &zero,
	})
}

func (a *Adapter) handleRoot(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	zero := 0
	dirs := []PlexDirectory{
		{Key: "library", Title: "library"},
		{Key: "hubs", Title: "hubs"},
		{Key: "search", Title: "search"},
	}
	writeContainer(w, r, MediaContainer{
		Size:              len(dirs),
		MachineIdentifier: a.cfg.MachineIdentifier,
		FriendlyName:      a.cfg.FriendlyName,
		Version:           a.cfg.Version,
		Platform:          a.cfg.Platform,
		PlatformVersion:   a.cfg.PlatformVersion,
		MyPlex:            &zero,
		Claimed:           &zero,
		Directory:         dirs,
	})
}

// --- Dual XML / JSON MediaContainer wire types ---

// MediaContainer is the top-level Plex response envelope supporting dual
// XML (<MediaContainer ...>) and JSON ({"MediaContainer": {...}}) serialization.
type MediaContainer struct {
	XMLName xml.Name `xml:"MediaContainer" json:"-"`

	Size                int    `xml:"size,attr" json:"size"`
	TotalSize           int    `xml:"totalSize,attr,omitempty" json:"totalSize,omitempty"`
	Offset              int    `xml:"offset,attr,omitempty" json:"offset,omitempty"`
	Identifier          string `xml:"identifier,attr,omitempty" json:"identifier,omitempty"`
	MachineIdentifier   string `xml:"machineIdentifier,attr,omitempty" json:"machineIdentifier,omitempty"`
	FriendlyName        string `xml:"friendlyName,attr,omitempty" json:"friendlyName,omitempty"`
	Version             string `xml:"version,attr,omitempty" json:"version,omitempty"`
	Platform            string `xml:"platform,attr,omitempty" json:"platform,omitempty"`
	PlatformVersion     string `xml:"platformVersion,attr,omitempty" json:"platformVersion,omitempty"`
	MyPlex              *int   `xml:"myPlex,attr,omitempty" json:"myPlex,omitempty"`
	Claimed             *int   `xml:"claimed,attr,omitempty" json:"claimed,omitempty"`
	Title1              string `xml:"title1,attr,omitempty" json:"title1,omitempty"`
	Title2              string `xml:"title2,attr,omitempty" json:"title2,omitempty"`
	LibrarySectionID    int64  `xml:"librarySectionID,attr,omitempty" json:"librarySectionID,omitempty"`
	LibrarySectionTitle string `xml:"librarySectionTitle,attr,omitempty" json:"librarySectionTitle,omitempty"`
	ViewGroup           string `xml:"viewGroup,attr,omitempty" json:"viewGroup,omitempty"`

	GeneralDecisionCode    int    `xml:"generalDecisionCode,attr,omitempty" json:"generalDecisionCode,omitempty"`
	GeneralDecisionText    string `xml:"generalDecisionText,attr,omitempty" json:"generalDecisionText,omitempty"`
	DirectPlayDecisionCode int    `xml:"directPlayDecisionCode,attr,omitempty" json:"directPlayDecisionCode,omitempty"`
	DirectPlayDecisionText string `xml:"directPlayDecisionText,attr,omitempty" json:"directPlayDecisionText,omitempty"`
	TranscodeDecisionCode  int    `xml:"transcodeDecisionCode,attr,omitempty" json:"transcodeDecisionCode,omitempty"`
	TranscodeDecisionText  string `xml:"transcodeDecisionText,attr,omitempty" json:"transcodeDecisionText,omitempty"`

	Directory []PlexDirectory `xml:"Directory,omitempty" json:"Directory,omitempty"`
	Hub       []PlexHub       `xml:"Hub,omitempty" json:"Hub,omitempty"`
	Metadata  []PlexMetadata  `xml:"Metadata,omitempty" json:"Metadata,omitempty"`
}

// PlexDirectory represents a Plex library section or top-level server directory.
type PlexDirectory struct {
	Key      string `xml:"key,attr" json:"key"`
	Type     string `xml:"type,attr,omitempty" json:"type,omitempty"`
	Title    string `xml:"title,attr" json:"title"`
	Agent    string `xml:"agent,attr,omitempty" json:"agent,omitempty"`
	Scanner  string `xml:"scanner,attr,omitempty" json:"scanner,omitempty"`
	Language string `xml:"language,attr,omitempty" json:"language,omitempty"`
	UUID     string `xml:"uuid,attr,omitempty" json:"uuid,omitempty"`
	Count    int    `xml:"count,attr,omitempty" json:"count,omitempty"`
}

// PlexHub represents a Plex home/discovery hub (e.g. Continue Watching, Recently Added).
type PlexHub struct {
	HubKey        string         `xml:"hubKey,attr,omitempty" json:"hubKey,omitempty"`
	Key           string         `xml:"key,attr,omitempty" json:"key,omitempty"`
	Title         string         `xml:"title,attr" json:"title"`
	Type          string         `xml:"type,attr" json:"type"`
	HubIdentifier string         `xml:"hubIdentifier,attr" json:"hubIdentifier"`
	Context       string         `xml:"context,attr,omitempty" json:"context,omitempty"`
	Size          int            `xml:"size,attr" json:"size"`
	More          bool           `xml:"more,attr,omitempty" json:"more,omitempty"`
	Style         string         `xml:"style,attr,omitempty" json:"style,omitempty"`
	Metadata      []PlexMetadata `xml:"Metadata,omitempty" json:"Metadata,omitempty"`
}

// PlexMetadata represents a Plex Video, Directory (show/season/album), or Track element.
// In XML, MarshalXML dynamically selects the standard Plex tag name based on Type;
// in JSON, it serializes inside MediaContainer.Metadata or Hub.Metadata.
type PlexMetadata struct {
	RatingKey             string  `xml:"ratingKey,attr" json:"ratingKey"`
	Key                   string  `xml:"key,attr" json:"key"`
	ParentRatingKey       string  `xml:"parentRatingKey,attr,omitempty" json:"parentRatingKey,omitempty"`
	GrandparentRatingKey  string  `xml:"grandparentRatingKey,attr,omitempty" json:"grandparentRatingKey,omitempty"`
	ParentKey             string  `xml:"parentKey,attr,omitempty" json:"parentKey,omitempty"`
	GrandparentKey        string  `xml:"grandparentKey,attr,omitempty" json:"grandparentKey,omitempty"`
	Type                  string  `xml:"type,attr" json:"type"`
	PlaylistType          string  `xml:"playlistType,attr,omitempty" json:"playlistType,omitempty"`
	PlaylistItemID        string  `xml:"playlistItemID,attr,omitempty" json:"playlistItemID,omitempty"`
	Title                 string  `xml:"title,attr" json:"title"`
	TitleSort             string  `xml:"titleSort,attr,omitempty" json:"titleSort,omitempty"`
	OriginalTitle         string  `xml:"originalTitle,attr,omitempty" json:"originalTitle,omitempty"`
	ParentTitle           string  `xml:"parentTitle,attr,omitempty" json:"parentTitle,omitempty"`
	GrandparentTitle      string  `xml:"grandparentTitle,attr,omitempty" json:"grandparentTitle,omitempty"`
	Summary               string  `xml:"summary,attr,omitempty" json:"summary,omitempty"`
	Tagline               string  `xml:"tagline,attr,omitempty" json:"tagline,omitempty"`
	Studio                string  `xml:"studio,attr,omitempty" json:"studio,omitempty"`
	Year                  int     `xml:"year,attr,omitempty" json:"year,omitempty"`
	OriginallyAvailableAt string  `xml:"originallyAvailableAt,attr,omitempty" json:"originallyAvailableAt,omitempty"`
	Rating                float32 `xml:"rating,attr,omitempty" json:"rating,omitempty"`
	Duration              int64   `xml:"duration,attr,omitempty" json:"duration,omitempty"`
	ViewOffset            int64   `xml:"viewOffset,attr,omitempty" json:"viewOffset,omitempty"`
	ViewCount             int32   `xml:"viewCount,attr,omitempty" json:"viewCount,omitempty"`
	LastViewedAt          int64   `xml:"lastViewedAt,attr,omitempty" json:"lastViewedAt,omitempty"`
	AddedAt               int64   `xml:"addedAt,attr,omitempty" json:"addedAt,omitempty"`
	Index                 int32   `xml:"index,attr,omitempty" json:"index,omitempty"`
	ParentIndex           int32   `xml:"parentIndex,attr,omitempty" json:"parentIndex,omitempty"`
	LeafCount             int32   `xml:"leafCount,attr,omitempty" json:"leafCount,omitempty"`
	ViewedLeafCount       int32   `xml:"viewedLeafCount,attr,omitempty" json:"viewedLeafCount,omitempty"`
	Thumb                 string  `xml:"thumb,attr,omitempty" json:"thumb,omitempty"`
	Art                   string  `xml:"art,attr,omitempty" json:"art,omitempty"`
	LibrarySectionID      int64   `xml:"librarySectionID,attr,omitempty" json:"librarySectionID,omitempty"`

	Media    []PlexMedia  `xml:"Media,omitempty" json:"Media,omitempty"`
	Genre    []PlexTag    `xml:"Genre,omitempty" json:"Genre,omitempty"`
	Director []PlexTag    `xml:"Director,omitempty" json:"Director,omitempty"`
	Writer   []PlexTag    `xml:"Writer,omitempty" json:"Writer,omitempty"`
	Role     []PlexTag    `xml:"Role,omitempty" json:"Role,omitempty"`
	Guid     []PlexGUID   `xml:"Guid,omitempty" json:"Guid,omitempty"`
	Marker   []PlexMarker `xml:"Marker,omitempty" json:"Marker,omitempty"`
}

// MarshalXML emits standard Plex element names (<Video>, <Directory>, or <Track>)
// while keeping JSON serialization under the unified "Metadata" array.
func (m PlexMetadata) MarshalXML(e *xml.Encoder, start xml.StartElement) error {
	switch m.Type {
	case "show", "season", "artist", "album", "collection":
		start.Name = xml.Name{Local: "Directory"}
	case "playlist":
		start.Name = xml.Name{Local: "Playlist"}
	case "track":
		start.Name = xml.Name{Local: "Track"}
	default:
		start.Name = xml.Name{Local: "Video"}
	}
	type alias PlexMetadata
	return e.EncodeElement(alias(m), start)
}

// PlexMedia represents one playable MediaVersion in Plex XML/JSON.
type PlexMedia struct {
	ID              int64      `xml:"id,attr" json:"id"`
	Duration        int64      `xml:"duration,attr,omitempty" json:"duration,omitempty"`
	Bitrate         int64      `xml:"bitrate,attr,omitempty" json:"bitrate,omitempty"`
	Width           int32      `xml:"width,attr,omitempty" json:"width,omitempty"`
	Height          int32      `xml:"height,attr,omitempty" json:"height,omitempty"`
	VideoCodec      string     `xml:"videoCodec,attr,omitempty" json:"videoCodec,omitempty"`
	AudioCodec      string     `xml:"audioCodec,attr,omitempty" json:"audioCodec,omitempty"`
	AudioChannels   int16      `xml:"audioChannels,attr,omitempty" json:"audioChannels,omitempty"`
	Container       string     `xml:"container,attr,omitempty" json:"container,omitempty"`
	VideoResolution string     `xml:"videoResolution,attr,omitempty" json:"videoResolution,omitempty"`
	Part            []PlexPart `xml:"Part,omitempty" json:"Part,omitempty"`
}

// PlexPart represents one physical MediaAsset file in Plex XML/JSON.
type PlexPart struct {
	ID        int64        `xml:"id,attr" json:"id"`
	Key       string       `xml:"key,attr" json:"key"`
	Duration  int64        `xml:"duration,attr,omitempty" json:"duration,omitempty"`
	File      string       `xml:"file,attr,omitempty" json:"file,omitempty"`
	Size      int64        `xml:"size,attr,omitempty" json:"size,omitempty"`
	Container string       `xml:"container,attr,omitempty" json:"container,omitempty"`
	Decision  string       `xml:"decision,attr,omitempty" json:"decision,omitempty"`
	Stream    []PlexStream `xml:"Stream,omitempty" json:"Stream,omitempty"`
}

// PlexStream represents a video (1), audio (2), or subtitle (3) track in Plex XML/JSON.
type PlexStream struct {
	ID           int32  `xml:"id,attr" json:"id"`
	StreamType   int    `xml:"streamType,attr" json:"streamType"`
	Index        int32  `xml:"index,attr" json:"index"`
	Codec        string `xml:"codec,attr" json:"codec"`
	Key          string `xml:"key,attr,omitempty" json:"key,omitempty"`
	Decision     string `xml:"decision,attr,omitempty" json:"decision,omitempty"`
	Language     string `xml:"language,attr,omitempty" json:"language,omitempty"`
	LanguageCode string `xml:"languageCode,attr,omitempty" json:"languageCode,omitempty"`
	DisplayTitle string `xml:"displayTitle,attr,omitempty" json:"displayTitle,omitempty"`
	Profile      string `xml:"profile,attr,omitempty" json:"profile,omitempty"`
	Width        int32  `xml:"width,attr,omitempty" json:"width,omitempty"`
	Height       int32  `xml:"height,attr,omitempty" json:"height,omitempty"`
	BitDepth     int16  `xml:"bitDepth,attr,omitempty" json:"bitDepth,omitempty"`
	Channels     int16  `xml:"channels,attr,omitempty" json:"channels,omitempty"`
	Default      bool   `xml:"default,attr,omitempty" json:"default,omitempty"`
	Forced       bool   `xml:"forced,attr,omitempty" json:"forced,omitempty"`
}

// PlexTag represents a genre, director, writer, or actor tag element.
type PlexTag struct {
	Tag  string `xml:"tag,attr" json:"tag"`
	Role string `xml:"role,attr,omitempty" json:"role,omitempty"`
}

// PlexGUID represents an external provider identifier (e.g. tmdb://12345).
type PlexGUID struct {
	ID string `xml:"id,attr" json:"id"`
}

// PlexMarker represents a timed media marker (intro, credits, chapter) in milliseconds.
type PlexMarker struct {
	Type        string `xml:"type,attr" json:"type"`
	StartTimeMS int64  `xml:"startTimeOffset,attr" json:"startTimeOffset"`
	EndTimeMS   int64  `xml:"endTimeOffset,attr" json:"endTimeOffset"`
}

type plexJSONEnvelope struct {
	MediaContainer MediaContainer `json:"MediaContainer"`
}

// wantsJSON reports whether the request asks for JSON via the Accept header.
func wantsJSON(r *http.Request) bool {
	if r == nil {
		return false
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json")
}

// writeContainer serializes c as Plex JSON when Accept contains application/json,
// otherwise as standard Plex XML (<MediaContainer ...>).
func writeContainer(w http.ResponseWriter, r *http.Request, c MediaContainer) {
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-cache")
	}

	if wantsJSON(r) {
		body, err := json.Marshal(plexJSONEnvelope{MediaContainer: c})
		if err != nil {
			http.Error(w, "failed to encode response", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r == nil || r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
		return
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	raw, err := xml.Marshal(c)
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}
	buf.Write(raw)

	body := buf.Bytes()
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r == nil || r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func unixToSeconds(ts int64) int64 {
	if ts <= 0 {
		return 0
	}
	if ts >= 1_000_000_000_000 {
		return ts / 1000
	}
	return ts
}

func parseIntParam(r *http.Request, headerName, queryName string, def int) int {
	raw := ""
	if headerName != "" {
		raw = strings.TrimSpace(r.Header.Get(headerName))
	}
	if raw == "" && queryName != "" && r.URL != nil {
		raw = strings.TrimSpace(r.URL.Query().Get(queryName))
	}
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

func parseRatingKey(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if trimmed, ok := strings.CutPrefix(raw, "/library/metadata/"); ok {
		raw = trimmed
	}
	if idx := strings.IndexByte(raw, '/'); idx >= 0 {
		raw = raw[:idx]
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("plex: invalid ratingKey")
	}
	return id, nil
}
