package emby

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
)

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

type brandingConfigDto struct {
	LoginDisclaimer     string `json:"LoginDisclaimer"`
	CustomCSS           string `json:"CustomCss"`
	SplashscreenEnabled bool   `json:"SplashscreenEnabled"`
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
		SupportsLibraryMonitor: true,
	})
}

func (a *Adapter) handleBrandingConfiguration(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, brandingConfigDto{})
}

func handleNoContent(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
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
	a.playbackFacade.ReleaseLogin(r.Context(), principal.User.ID, principal.SessionID)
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
	targetID, ok := parsePathID(w, r, "userId", "userId")
	if !ok {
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
		} else {
			writeEmbyError(w, http.StatusInternalServerError, "failed to load user")
		}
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
	pw := req.Pw
	if pw == "" {
		pw = req.Password
	}
	hdr := extractClientHeader(r)
	clientName := firstNonEmpty(hdr.Client, "EmbyClient")
	deviceID := firstNonEmpty(hdr.DeviceID, "emby-device")
	deviceName := firstNonEmpty(hdr.Device, clientName)

	rawToken, principal, retryAfter, err := a.loginLimiter.AuthenticateWithRateLimit(
		r.Context(), a.identity, r, req.Username, pw, clientName, deviceID, "emby", 0,
	)
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrRateLimited):
			secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeEmbyError(w, http.StatusTooManyRequests, "too many failed login attempts; please try again later")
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

	a.rememberUserAccess(principal.User)
	writeJSON(w, http.StatusOK, authenticationResultDto{
		User: a.toEmbyUserDto(principal.User),
		SessionInfo: sessionInfoDto{
			ID:               idcodec.EncodeHex32(principal.SessionID),
			UserID:           idcodec.EncodeHex32(principal.User.ID),
			UserName:         principal.User.Username,
			Client:           clientName,
			DeviceID:         deviceID,
			DeviceName:       deviceName,
			ServerID:         a.serverID,
			LastActivityDate: a.now().UTC().Format(time.RFC3339Nano),
		},
		AccessToken: rawToken,
		ServerID:    a.serverID,
	})
}

func (a *Adapter) toEmbyUserDto(u identity.User) embyUserDto {
	enabledFolders := make([]string, 0, len(u.AllowedLibraries))
	for _, libID := range u.AllowedLibraries {
		enabledFolders = append(enabledFolders, idcodec.EncodeHex32(libID))
	}
	audioLang, _ := u.UIPrefs["preferred_audio_lang"].(string)
	audioLang = strings.TrimSpace(audioLang)
	subLang, _ := u.UIPrefs["preferred_sub_lang"].(string)
	subLang = strings.TrimSpace(subLang)
	autoPlayNext := true
	if v, ok := u.UIPrefs["auto_play_next"].(bool); ok {
		autoPlayNext = v
	}
	subtitleMode := "Default"
	if strings.EqualFold(subLang, "off") {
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
			AudioLanguagePreference:    audioLang,
			PlayDefaultAudioTrack:      audioLang == "",
			SubtitleLanguagePreference: subLang,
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
