package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
)

func (s *Server) registerClientSessionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /emby/Sessions", s.requireEmby(s.clientSessions))
	mux.HandleFunc("POST /emby/Sessions/Capabilities", s.requireEmby(s.clientCapabilities(false)))
	mux.HandleFunc("POST /emby/Sessions/Capabilities/Full", s.requireEmby(s.clientCapabilities(true)))
	mux.HandleFunc("GET /emby/Shows/NextUp", s.requireEmby(s.nextUpItems))
}

func clientSessionTarget(values map[string]string) (string, error) {
	id, alternate := values["id"], values["sessionid"]
	if id != "" && alternate != "" && id != alternate {
		return "", identity.ErrInvalidInput
	}
	if id == "" {
		id = alternate
	}
	return id, nil
}

func (s *Server) clientCapabilities(full bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		values, err := streamValues(r)
		if err != nil {
			s.clientSessionError(w, r, identity.ErrInvalidInput)
			return
		}
		var encoded json.RawMessage
		if full {
			if !decodeEmbyJSONBody(w, r, &encoded) {
				return
			}
		} else {
			fields := map[string]any{}
			for _, field := range []struct{ key, name string }{
				{"playablemediatypes", "PlayableMediaTypes"}, {"supportedcommands", "SupportedCommands"},
			} {
				if raw, supplied := values[field.key]; supplied {
					entries := []string{}
					for _, entry := range strings.Split(raw, ",") {
						if entry = strings.TrimSpace(entry); entry != "" {
							entries = append(entries, entry)
						}
					}
					fields[field.name] = entries
				}
			}
			for _, field := range []struct{ key, name string }{
				{"supportsmediacontrol", "SupportsMediaControl"}, {"supportssync", "SupportsSync"},
			} {
				if raw, supplied := values[field.key]; supplied {
					value, err := strconv.ParseBool(raw)
					if err != nil {
						s.clientSessionError(w, r, identity.ErrInvalidInput)
						return
					}
					fields[field.name] = value
				}
			}
			encoded, _ = json.Marshal(fields)
		}
		capabilities, err := identity.ParseClientCapabilities(encoded)
		if err != nil {
			s.clientSessionError(w, r, err)
			return
		}
		principal := r.Context().Value(principalKey).(identity.Principal)
		// The reference binds capability reports to the current authenticated
		// client, even when a stale or unknown Id hint is supplied. A hint must
		// never grant permission to overwrite another authentication session.
		if err := s.identity.UpdateClientCapabilities(r.Context(), principal, clientSessionID(principal), capabilities); err != nil {
			s.clientSessionError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func idlePlayerStateDTO() map[string]any {
	return map[string]any{"CanSeek": false, "IsPaused": false, "IsMuted": false,
		"RepeatMode": "RepeatNone", "SleepTimerMode": "None", "SubtitleOffset": 0,
		"Shuffle": false, "PlaybackRate": 1}
}

var (
	sharedEmptyAnySlice    = []any{}
	sharedEmptyStringSlice = []string{}
)

func (s *Server) clientSessionDTO(session identity.ClientSession) map[string]any {
	return s.clientSessionDTOWithTransport(session, session.Capabilities.SupportsMediaControl && s.hasClientControlTransport(session.SessionID), true)
}

func (s *Server) clientSessionDTOWithTransport(session identity.ClientSession, supportsRemote, includeIdlePlayState bool) map[string]any {
	playable := sharedEmptyStringSlice
	if len(session.Capabilities.PlayableMediaTypes) > 0 {
		playable = append([]string(nil), session.Capabilities.PlayableMediaTypes...)
	}
	commands := sharedEmptyStringSlice
	if len(session.Capabilities.SupportedCommands) > 0 {
		commands = append([]string(nil), session.Capabilities.SupportedCommands...)
	}
	result := map[string]any{
		"Id": session.SessionID, "UserId": session.UserID, "UserName": session.UserName,
		"Client": session.Client.Name, "DeviceId": session.Client.DeviceID,
		"DeviceName": session.Client.Device, "ApplicationVersion": session.Client.Version,
		"ServerId": s.serverID, "LastActivityDate": session.LastSeenAt.UTC(),
		"PlayableMediaTypes":    playable,
		"SupportedCommands":     commands,
		"SupportsRemoteControl": supportsRemote, "AdditionalUsers": sharedEmptyAnySlice,
		"PlaylistIndex": 0, "PlaylistLength": 0,
	}
	if includeIdlePlayState {
		result["PlayState"] = idlePlayerStateDTO()
	}
	if session.Kind == identity.ApplicationKeyKind {
		delete(result, "UserId")
		delete(result, "UserName")
	}
	// An arbitrary client IconUrl is stored as a declaration but is not exposed
	// as an automatically loaded remote image in other users' session views.
	return result
}

func (s *Server) clientSessions(w http.ResponseWriter, r *http.Request) {
	values, err := streamValues(r)
	if err != nil {
		s.clientSessionError(w, r, identity.ErrInvalidInput)
		return
	}
	target, err := clientSessionTarget(values)
	if err != nil {
		s.clientSessionError(w, r, err)
		return
	}
	filter := identity.ClientSessionFilter{SessionID: target, DeviceID: values["deviceid"]}
	if raw, supplied := values["activewithinseconds"]; supplied {
		seconds, err := strconv.ParseInt(raw, 10, 32)
		if err != nil {
			s.clientSessionError(w, r, identity.ErrInvalidInput)
			return
		}
		value := int(seconds)
		filter.ActiveWithinSeconds = &value
	}
	principal := r.Context().Value(principalKey).(identity.Principal)
	sessions, err := s.identity.ListClientSessionSummaries(r.Context(), principal, filter)
	if err != nil {
		s.clientSessionError(w, r, err)
		return
	}
	if userID := values["controllablebyuserid"]; userID != "" {
		if userID != principal.User.ID && !principal.CanManageServer() {
			s.clientSessionError(w, r, identity.ErrClientSessionForbidden)
			return
		}
		controller, err := s.identity.GetClientSessionController(r.Context(), userID)
		if errors.Is(err, identity.ErrNotFound) || (err == nil && controller.IsDisabled) {
			jsonResponse(w, http.StatusOK, []any{})
			return
		}
		if err != nil {
			s.identityError(w, r, err)
			return
		}
		controlled := make([]identity.ClientSession, 0, len(sessions))
		control := identity.PrepareClientSessionControl(controller)
		for _, session := range sessions {
			if control.CanControl(session) && session.Capabilities.SupportsMediaControl && s.hasClientControlTransport(session.SessionID) {
				controlled = append(controlled, session)
			}
		}
		sessions = controlled
	}
	result, itemDTOs, err := s.clientSessionSnapshot(r.Context(), principal, sessions)
	if err != nil {
		s.clientSessionSnapshotError(w, r, err)
		return
	}
	p := s.readItemPresentation(r)
	if len(itemDTOs) > 0 && !s.applyIndexedImages(w, r, principal.User.ID, itemDTOs, false, p) {
		return
	}
	jsonResponse(w, http.StatusOK, result)
}

// clientSessionSnapshot is shared by HTTP lists and per-connection Sessions
// subscriptions. The caller obtains sessions through current identity authority.
func (s *Server) clientSessionSnapshot(ctx context.Context, principal identity.Principal, sessions []identity.ClientSession) ([]map[string]any, []map[string]any, error) {
	return s.clientSessionSnapshotForAudience(ctx, principal, sessions, false)
}

func (s *Server) clientSessionSnapshotForAudience(ctx context.Context, principal identity.Principal, sessions []identity.ClientSession, native bool) ([]map[string]any, []map[string]any, error) {
	policy := s.settingsForContext(ctx).Transcoding
	authIDs := make([]string, 0, len(sessions))
	for _, session := range sessions {
		authIDs = append(authIDs, session.SessionID)
	}
	subject := librarySubject(principal, principal.User.ID)
	playing, err := s.library.ListNowPlayingSessionsForSubject(ctx, subject, principal.CanManageServer(), authIDs)
	if err != nil {
		return nil, nil, err
	}
	bySession := map[string]library.PlaySession{}
	ids, seen := []string{}, map[string]bool{}
	for _, play := range playing {
		if play.State != "Playing" && play.State != "Paused" {
			continue
		}
		id := play.AuthSessionID
		if play.ApplicationKey {
			id = play.ApplicationClientID
		}
		if _, exists := bySession[id]; exists {
			continue
		}
		bySession[id] = play
		if !seen[play.ItemID] {
			ids, seen[play.ItemID] = append(ids, play.ItemID), true
		}
	}
	items, itemDTOs := map[string]map[string]any{}, []map[string]any{}
	if len(ids) > 0 {
		result, err := s.library.GetNowPlayingItemsByIDFor(ctx, subject, ids)
		if err != nil {
			return nil, nil, err
		}
		for _, item := range result {
			var fields []string
			if native {
				fields = []string{"Container", "MediaStreams", "Size", "Bitrate", "Width", "Height", "VideoCodec", "AudioCodec"}
			}
			dto := s.itemDTO(item, fields, false)
			applySubtitleDeliveryPolicy(dto, policy)
			items[item.ID], itemDTOs = dto, append(itemDTOs, dto)
		}
	}
	transports := s.clientControlTransportSet()
	result := make([]map[string]any, 0, len(sessions))
	for _, session := range sessions {
		play, exists := bySession[session.SessionID]
		hasPlaying := exists && items[play.ItemID] != nil
		connected := transports != nil && transports[session.SessionID]
		dto := s.clientSessionDTOWithTransport(session, session.Capabilities.SupportsMediaControl && connected, !hasPlaying)
		if hasPlaying {
			dto["NowPlayingItem"] = items[play.ItemID]
			state := idlePlayerStateDTO()
			// Only validated, persisted client hints are projected. Position and
			// pause/source identity remain authoritative state-machine fields.
			ps := play.PlayerState
			if ps.CanSeek != nil {
				state["CanSeek"] = *ps.CanSeek
			}
			if ps.IsMuted != nil {
				state["IsMuted"] = *ps.IsMuted
			}
			if ps.VolumeLevel != nil {
				state["VolumeLevel"] = *ps.VolumeLevel
			}
			if ps.AudioStreamIndex != nil {
				state["AudioStreamIndex"] = *ps.AudioStreamIndex
			}
			if ps.SubtitleStreamIndex != nil {
				state["SubtitleStreamIndex"] = *ps.SubtitleStreamIndex
			}
			if ps.PlayMethod != nil {
				state["PlayMethod"] = *ps.PlayMethod
			}
			if ps.RepeatMode != nil {
				state["RepeatMode"] = *ps.RepeatMode
			}
			if ps.PlaybackRate != nil {
				state["PlaybackRate"] = *ps.PlaybackRate
			}
			if ps.Shuffle != nil {
				state["Shuffle"] = *ps.Shuffle
			}
			if ps.SubtitleOffset != nil {
				state["SubtitleOffset"] = *ps.SubtitleOffset
			}
			state["PositionTicks"], state["IsPaused"] = play.PositionTicks, play.State == "Paused"
			state["MediaSourceId"] = play.MediaSourceID
			dto["PlayState"] = state
			if native {
				dto["PlaySessionId"] = play.ID
				dto["PlaybackUpdatedAt"] = play.UpdatedAt.UTC()
			}
		}
		if native {
			dto["TransportConnected"] = connected
			dto["Controls"] = nativePlaybackControls(principal, session, dto, connected)
		}
		result = append(result, dto)
	}
	return result, itemDTOs, nil
}

func (s *Server) clientSessionSnapshotError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, library.ErrForbidden) || errors.Is(err, library.ErrNotFound) || errors.Is(err, library.ErrUnavailable) || errors.Is(err, library.ErrInvalidInput) {
		s.libraryError(w, r, err)
		return
	}
	s.clientSessionError(w, r, err)
}

func (s *Server) clientSessionError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, identity.ErrInvalidInput):
		apiError(w, r, http.StatusBadRequest, "invalid_session_request", "Check the session identifiers, capability fields, and limits.")
	case errors.Is(err, identity.ErrClientSessionForbidden):
		apiError(w, r, http.StatusForbidden, "session_access_denied", "The requested session is not controlled by this account.")
	default:
		s.identityError(w, r, err)
	}
}
