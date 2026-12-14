package emby

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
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
		if _, err := a.catalog.GetItemStaticSummary(r.Context(), access, itemID); err != nil {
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
		if _, err := a.catalog.GetItemStaticSummary(r.Context(), userAccessFromUser(principal.User), itemID); err != nil {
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
			a.applyRemoteCaps(&dto, st.SessionID)
			if a.catalog != nil && st.ItemID > 0 {
				if summary, err := a.catalog.GetItemSummary(ctx, access, st.ItemID); err == nil {
					itemDto := a.toBaseItemDtoFromSummary(&summary, requestedFields{})
					dto.NowPlayingItem = &itemDto
				}
			}
			out = append(out, dto)
		}
	}

	// Include Emby sessions registered with remote-control capabilities even when idle.
	a.remoteMu.RLock()
	for sid, rc := range a.remoteCaps {
		if a.isRemoteCapExpired(rc, now) {
			continue
		}
		if _, already := seen[sid]; already {
			continue
		}
		if !principal.User.IsAdmin() && rc.UserID != principal.User.ID {
			continue
		}
		out = append(out, sessionInfoDto{
			ID:                    idcodec.EncodeHex32(rc.SessionID),
			UserID:                idcodec.EncodeHex32(rc.UserID),
			Client:                rc.Client,
			DeviceID:              rc.DeviceID,
			DeviceName:            rc.DeviceName,
			ServerID:              a.serverID,
			SupportsRemoteControl: rc.SupportsMediaControl,
			PlayableMediaTypes:    slices.Clone(rc.PlayableMediaTypes),
			SupportedCommands:     slices.Clone(rc.SupportedCommands),
			LastActivityDate:      formatUnixTimestamp(rc.UpdatedAtUnix),
		})
	}
	a.remoteMu.RUnlock()

	return out
}

func (a *Adapter) applyRemoteCaps(dto *sessionInfoDto, sessionID int64) {
	now := a.now().UTC()
	a.remoteMu.RLock()
	rc, ok := a.remoteCaps[sessionID]
	a.remoteMu.RUnlock()
	if !ok || a.isRemoteCapExpired(rc, now) {
		return
	}
	dto.SupportsRemoteControl = rc.SupportsMediaControl
	if len(rc.PlayableMediaTypes) > 0 {
		dto.PlayableMediaTypes = slices.Clone(rc.PlayableMediaTypes)
	}
	if len(rc.SupportedCommands) > 0 {
		dto.SupportedCommands = slices.Clone(rc.SupportedCommands)
	}
	if rc.Client != "" {
		dto.Client = rc.Client
	}
	if rc.DeviceID != "" {
		dto.DeviceID = rc.DeviceID
	}
	if rc.DeviceName != "" {
		dto.DeviceName = rc.DeviceName
	}
}

// POST /emby/Sessions/Capabilities & /emby/Sessions/Capabilities/Full
func (a *Adapter) handlePostCapabilities(w http.ResponseWriter, r *http.Request) {
	principal, _ := principalFromContext(r.Context())
	var req capabilitiesRequest
	if err := decodeEmbyJSON(w, r, &req, true); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeEmbyError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
	}
	hdr := extractClientHeader(r)
	now := a.now().UTC()
	caps := sessionCapabilities{
		SessionID:            principal.SessionID,
		UserID:               principal.User.ID,
		Client:               firstNonEmpty(hdr.Client, principal.ClientName),
		DeviceID:             firstNonEmpty(hdr.DeviceID, principal.DeviceID),
		DeviceName:           firstNonEmpty(hdr.Device, principal.ClientName),
		SupportsMediaControl: req.SupportsMediaControl,
		PlayableMediaTypes:   req.PlayableMediaTypes,
		SupportedCommands:    req.SupportedCommands,
		UpdatedAtUnix:        now.Unix(),
		updatedAt:            now,
	}

	a.putRemoteCaps(caps)

	if a.eventBus != nil {
		_ = a.eventBus.Publish(r.Context(), topicEmbyRemoteControl, remoteControlBusMsg{
			Kind:         "capabilities",
			Capabilities: &caps,
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /emby/Sessions/{sessionId}/Playing/{command}
func (a *Adapter) handleRemotePlayCommand(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalFromContext(r.Context())
	if !ok {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	sessionID, err := idcodec.ParseFlexibleID(r.PathValue("sessionId"))
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid sessionId")
		return
	}
	command := strings.TrimSpace(r.PathValue("command"))
	if command == "" {
		writeEmbyError(w, http.StatusBadRequest, "missing command")
		return
	}
	if !a.canControlSession(principal, sessionID) {
		writeEmbyError(w, http.StatusForbidden, "cannot control another user's session")
		return
	}

	var seekTicks *int64
	if rawSeek := strings.TrimSpace(queryParam(r.URL.Query(), "SeekPositionTicks")); rawSeek != "" {
		if v, err := strconv.ParseInt(rawSeek, 10, 64); err == nil && v >= 0 {
			seekTicks = &v
		}
	}
	if seekTicks == nil && r.Body != nil {
		var body struct {
			SeekPositionTicks *int64 `json:"SeekPositionTicks"`
		}
		if err := decodeEmbyJSON(w, r, &body, true); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeEmbyError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
		} else if body.SeekPositionTicks != nil && *body.SeekPositionTicks >= 0 {
			seekTicks = body.SeekPositionTicks
		}
	}

	if a.eventBus != nil {
		_ = a.eventBus.Publish(r.Context(), topicEmbyRemoteControl, remoteControlBusMsg{
			Kind:              "command",
			SessionID:         sessionID,
			Command:           command,
			SeekPositionTicks: seekTicks,
			ControllingUserID: principal.User.ID,
		})
	} else {
		a.pushPlaystateCommand(sessionID, command, seekTicks, principal.User.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *Adapter) canControlSession(principal identity.Principal, sessionID int64) bool {
	if principal.User.IsAdmin() {
		return true
	}
	if sessionID <= 0 || principal.User.ID <= 0 {
		return false
	}
	if a.playstate != nil {
		if stream, ok := a.playstate.GetPlaybackInstance(sessionID, a.now().UTC()); ok {
			return stream.UserID == principal.User.ID
		}
	}
	if sessionID == principal.SessionID {
		return true
	}
	now := a.now().UTC()
	a.remoteMu.RLock()
	rc, ok := a.remoteCaps[sessionID]
	a.remoteMu.RUnlock()
	if ok && !a.isRemoteCapExpired(rc, now) && rc.UserID == principal.User.ID {
		return true
	}
	if a.playstate != nil {
		for _, st := range a.playstate.ActiveStreams(a.now().UTC()) {
			if st.SessionID == sessionID && st.UserID == principal.User.ID {
				return true
			}
		}
	}
	return false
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
