package emby

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/idcodec"
)

// --- Playstate Write-Through Endpoints (ms <-> 100ns ticks at edge) ---

type playbackProgressRequest struct {
	ItemID        string `json:"ItemId"`
	MediaSourceID string `json:"MediaSourceId"`
	PositionTicks int64  `json:"PositionTicks"`
	IsPaused      bool   `json:"IsPaused"`
	PlayMethod    string `json:"PlayMethod"`
	PlaySessionID string `json:"PlaySessionId"`
	EventName     string `json:"EventName"`
	Failed        bool   `json:"Failed"`
}

// POST /emby/Sessions/Playing
func (a *Adapter) handleSessionPlaying(w http.ResponseWriter, r *http.Request) {
	a.handlePlaybackHeartbeat(w, r)
}

// POST /emby/Sessions/Playing/Progress
func (a *Adapter) handleSessionPlayingProgress(w http.ResponseWriter, r *http.Request) {
	a.handlePlaybackHeartbeat(w, r)
}

func (a *Adapter) handlePlaybackHeartbeat(w http.ResponseWriter, r *http.Request) {
	if a.playstate == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())

	var req playbackProgressRequest
	if err := decodeEmbyJSON(w, r, &req, false); err != nil {
		writeEmbyDecodeError(w, err, "invalid progress body")
		return
	}
	itemID, err := idcodec.ParseFlexibleID(req.ItemID)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid ItemId")
		return
	}

	if a.catalog != nil {
		access := userAccessFromUser(principal.User)
		if err := a.catalog.CheckItemAccess(r.Context(), access, itemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	var assetID int64
	if strings.TrimSpace(req.MediaSourceID) != "" {
		if id, err := idcodec.ParseFlexibleID(req.MediaSourceID); err == nil {
			assetID = id
		}
	}

	if req.PlaySessionID != "" {
		id, err := idcodec.ParseFlexibleID(req.PlaySessionID)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid PlaySessionId")
			return
		}
		result := a.playstate.ReportPlaybackProgress(r.Context(), playstate.PlaybackProgressReport{
			PlaybackID: id, AuthSessionID: principal.SessionID, UserID: principal.User.ID, ItemID: itemID, AssetID: assetID, Tier: mapPlayMethodToTier(req.PlayMethod), PositionMS: ticksToMS(req.PositionTicks), Paused: req.IsPaused, Presented: true, Now: a.now().UTC(),
		})
		if !result.Accepted && result.RejectReason == playstate.RejectPrincipalMismatch {
			writeEmbyError(w, http.StatusNotFound, "unknown playback")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Clients that omit PlaySessionId cannot identify an individual tab.
	a.playstate.ReportHeartbeat(r.Context(), playstate.ActiveStream{
		SessionID:  principal.SessionID,
		UserID:     principal.User.ID,
		ItemID:     itemID,
		AssetID:    assetID,
		Tier:       mapPlayMethodToTier(req.PlayMethod),
		PositionMS: ticksToMS(req.PositionTicks),
		Paused:     req.IsPaused,
	}, a.now().UTC())

	w.WriteHeader(http.StatusNoContent)
}

// POST /emby/Sessions/Playing/Stopped
func (a *Adapter) handleSessionPlayingStopped(w http.ResponseWriter, r *http.Request) {
	if a.playbackFacade == nil || a.playstate == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())

	var req playbackProgressRequest
	if err := decodeEmbyJSON(w, r, &req, false); err != nil {
		writeEmbyDecodeError(w, err, "invalid stopped body")
		return
	}
	itemID, err := idcodec.ParseFlexibleID(req.ItemID)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid ItemId")
		return
	}

	if req.PlaySessionID != "" {
		id, err := idcodec.ParseFlexibleID(req.PlaySessionID)
		if err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid PlaySessionId")
			return
		}
		if err := a.catalog.CheckItemAccess(r.Context(), userAccessFromUser(principal.User), itemID); err != nil {
			writeCatalogError(w, err)
			return
		}
		reason := playstate.StopReasonNormal
		if req.Failed {
			reason = playstate.StopReasonError
		}
		result, err := a.playstate.StopPlayback(r.Context(), playstate.StopPlaybackRequest{
			PlaybackID: id, AuthSessionID: principal.SessionID, UserID: principal.User.ID, ItemID: itemID, Reason: reason, TerminalOpID: "emby:" + playstate.FormatPlaybackID(id), PositionMS: ticksToMS(req.PositionTicks), Now: a.now().UTC(),
		})
		if err != nil {
			writeEmbyError(w, http.StatusConflict, "could not stop playback")
			return
		}
		if a.releaseSession != nil && !result.Deduplicated {
			a.releaseSession(id)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if _, err := a.playbackFacade.StopSession(
		r.Context(),
		principal,
		userAccessFromUser(principal.User),
		itemID,
		ticksToMS(req.PositionTicks),
		0,
	); err != nil {
		switch {
		case errors.Is(err, playback.ErrServiceUnavailable):
			writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		case errors.Is(err, catalog.ErrNotFound), errors.Is(err, catalog.ErrForbidden):
			writeCatalogError(w, err)
		default:
			writeEmbyError(w, http.StatusInternalServerError, "failed to record playback stop")
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// POST /emby/Users/{userId}/PlayedItems/{itemId}
func (a *Adapter) handleMarkPlayed(w http.ResponseWriter, r *http.Request) {
	a.handleSetWatched(w, r, true)
}

// DELETE /emby/Users/{userId}/PlayedItems/{itemId}
func (a *Adapter) handleUnmarkPlayed(w http.ResponseWriter, r *http.Request) {
	a.handleSetWatched(w, r, false)
}

func (a *Adapter) handleSetWatched(w http.ResponseWriter, r *http.Request, watched bool) {
	if a.playstate == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	targetUserID, access, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}
	if a.catalog != nil {
		if _, err := a.catalog.GetItemSummary(r.Context(), access, itemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	st, err := a.playstate.SetWatched(r.Context(), targetUserID, itemID, watched, a.now().UTC())
	if err != nil {
		writeEmbyError(w, http.StatusInternalServerError, "failed to update played state")
		return
	}
	writeJSON(w, http.StatusOK, playstateToUserItemDataDto(st))
}

// POST /emby/Users/{userId}/FavoriteItems/{itemId}
func (a *Adapter) handleMarkFavorite(w http.ResponseWriter, r *http.Request) {
	a.handleSetFavorite(w, r, true)
}

// DELETE /emby/Users/{userId}/FavoriteItems/{itemId}
func (a *Adapter) handleUnmarkFavorite(w http.ResponseWriter, r *http.Request) {
	a.handleSetFavorite(w, r, false)
}

func (a *Adapter) handleSetFavorite(w http.ResponseWriter, r *http.Request, favorite bool) {
	if a.playstate == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		return
	}
	principal, _ := principalFromContext(r.Context())
	targetUserID, access, status, msg := a.resolveUserAccess(r.Context(), principal, r.PathValue("userId"))
	if status != 0 {
		writeEmbyError(w, status, msg)
		return
	}
	itemID, err := idcodec.ParseFlexibleID(r.PathValue("itemId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid itemId")
		return
	}
	if a.catalog != nil {
		if _, err := a.catalog.GetItemSummary(r.Context(), access, itemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	st, err := a.playstate.SetFavorite(r.Context(), targetUserID, itemID, favorite)
	if err != nil {
		writeEmbyError(w, http.StatusInternalServerError, "failed to update favorite state")
		return
	}
	writeJSON(w, http.StatusOK, playstateToUserItemDataDto(st))
}

func playstateToUserItemDataDto(st playstate.ItemState) userItemDataDto {
	return userItemDataDto{
		PlaybackPositionTicks: msToTicks(st.PositionMS),
		PlayCount:             st.PlayCount,
		IsFavorite:            st.Favorite,
		Played:                st.Watched,
		LastPlayedDate:        formatUnixTimestamp(st.LastPlayedUnix),
		Key:                   idcodec.EncodeHex32(st.ItemID),
	}
}

// --- Sessions & Emby-Local Remote Control over Bus ---

type playerStateInfoDto struct {
	PositionTicks int64  `json:"PositionTicks,omitempty"`
	IsPaused      bool   `json:"IsPaused"`
	PlayMethod    string `json:"PlayMethod,omitempty"`
}

type sessionInfoDto struct {
	ID                    string              `json:"Id"`
	UserID                string              `json:"UserId"`
	UserName              string              `json:"UserName,omitempty"`
	Client                string              `json:"Client,omitempty"`
	DeviceID              string              `json:"DeviceId,omitempty"`
	DeviceName            string              `json:"DeviceName,omitempty"`
	ServerID              string              `json:"ServerId"`
	SupportsRemoteControl bool                `json:"SupportsRemoteControl"`
	PlayableMediaTypes    []string            `json:"PlayableMediaTypes,omitempty"`
	SupportedCommands     []string            `json:"SupportedCommands,omitempty"`
	NowPlayingItem        *baseItemDto        `json:"NowPlayingItem,omitempty"`
	PlayState             *playerStateInfoDto `json:"PlayState,omitempty"`
	LastActivityDate      string              `json:"LastActivityDate,omitempty"`
}

type capabilitiesRequest struct {
	PlayableMediaTypes   []string `json:"PlayableMediaTypes"`
	SupportedCommands    []string `json:"SupportedCommands"`
	SupportsMediaControl bool     `json:"SupportsMediaControl"`
}

// GET /emby/Sessions
func (a *Adapter) handleGetSessions(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFromContext(r.Context())
	out := a.collectAuthorizedSessions(r.Context(), principal)
	writeJSON(w, http.StatusOK, out)
}

func (a *Adapter) collectAuthorizedSessions(ctx context.Context, principal identity.Principal) []sessionInfoDto {
	now := a.now().UTC()
	access := userAccessFromUser(principal.User)

	seen := make(map[int64]struct{})
	out := make([]sessionInfoDto, 0)

	if a.playstate != nil {
		for _, st := range a.playstate.ActiveStreams(now) {
			// PlaybackInfo reserves capacity; it is not evidence the client is playing.
			if st.State == playstate.PlaybackStatePlanned {
				continue
			}
			if !principal.User.IsAdmin() && st.UserID != principal.User.ID {
				continue
			}
			seen[st.SessionID] = struct{}{}
			dto := sessionInfoDto{
				ID:               idcodec.EncodeHex32(st.SessionID),
				UserID:           idcodec.EncodeHex32(st.UserID),
				ServerID:         a.serverID,
				LastActivityDate: formatUnixTimestamp(st.UpdatedAt),
				PlayState: &playerStateInfoDto{
					PositionTicks: msToTicks(st.PositionMS),
					IsPaused:      st.Paused,
					PlayMethod:    mapTierToPlayMethod(st.Tier),
				},
			}
			if st.UserID == principal.User.ID {
				dto.UserName = principal.User.Username
				dto.Client = principal.ClientName
				dto.DeviceID = principal.DeviceID
			}
			if a.catalog != nil && st.ItemID > 0 {
				if summary, err := a.catalog.GetItemSummary(ctx, access, st.ItemID); err == nil {
					itemDto := a.toBaseItemDtoFromSummary(&summary, requestedFields{})
					dto.NowPlayingItem = &itemDto
				}
			}
			out = append(out, dto)
		}
	}

	return out
}

// POST /emby/Sessions/Capabilities & /emby/Sessions/Capabilities/Full
func (a *Adapter) handlePostCapabilities(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

// POST /emby/Sessions/{sessionId}/Playing/{command}
func (a *Adapter) handleRemotePlayCommand(w http.ResponseWriter, _ *http.Request) {
	writeEmbyError(w, http.StatusNotImplemented, "remote control commands are not supported")
}

// --- Helper Functions ---

func mapPlayMethodToTier(playMethod string) string {
	switch strings.ToLower(strings.TrimSpace(playMethod)) {
	case "directplay":
		return string(playback.TierDirectPlay)
	case "directstream":
		return string(playback.TierCMAFRemux)
	case "transcode":
		return "transcode"
	default:
		return string(playback.TierDirectPlay)
	}
}

func mapTierToPlayMethod(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case string(playback.TierDirectPlay):
		return "DirectPlay"
	case string(playback.TierCMAFRemux), string(playback.TierDemuxedHybrid):
		return "DirectStream"
	default:
		return "Transcode"
	}
}
