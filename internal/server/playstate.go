package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/embydto"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
)

type playbackReportBody struct {
	library.PlayerStateUpdate
	PlaySessionID string `json:"PlaySessionId"`
	ItemID        string `json:"ItemId"`
	MediaSourceID string `json:"MediaSourceId"`
	SessionID     string `json:"SessionId"`
	EventName     string `json:"EventName"`
	PositionTicks *int64
	IsPaused      bool
}

const maxFastProgressBodyBytes = 8192

func (s *Server) playbackProgressWithFastPath(standard http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, _, err := parseEmbyCredentials(r)
		if err != nil || token == "" {
			standard(w, r)
			return
		}
		digest, ok := identity.EmbyTokenDigest(token)
		if !ok {
			standard(w, r)
			return
		}
		if len(r.Header.Values("Content-Type")) != 1 {
			standard(w, r)
			return
		}
		rawCT := r.Header.Get("Content-Type")
		if rawCT != "application/json" && rawCT != "text/plain" {
			mediaType, _, err := mime.ParseMediaType(rawCT)
			if err != nil || (mediaType != "application/json" && mediaType != "text/plain") {
				standard(w, r)
				return
			}
		}
		origBody := r.Body
		peek, readErr := io.ReadAll(io.LimitReader(origBody, maxFastProgressBodyBytes+1))
		restoreBody := func() {
			r.Body = struct {
				io.Reader
				io.Closer
			}{Reader: io.MultiReader(bytes.NewReader(peek), origBody), Closer: origBody}
		}
		if readErr != nil || len(peek) > maxFastProgressBodyBytes {
			restoreBody()
			standard(w, r)
			return
		}
		var body playbackReportBody
		dec := json.NewDecoder(bytes.NewReader(peek))
		if err := dec.Decode(&body); err != nil {
			restoreBody()
			standard(w, r)
			return
		}
		var extra any
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			restoreBody()
			standard(w, r)
			return
		}
		if !strings.EqualFold(body.EventName, "TimeUpdate") || body.IsPaused || body.PlaySessionID == "" {
			restoreBody()
			standard(w, r)
			return
		}
		peer := s.policyClientAddress(r)
		report := library.PlaybackReport{
			PlaySessionID: body.PlaySessionID, ItemID: body.ItemID, MediaSourceID: body.MediaSourceID,
			Event: "Progress", EventName: body.EventName, PositionTicks: body.PositionTicks, IsPaused: body.IsPaused,
			PlayerState: &body.PlayerStateUpdate,
		}
		play, data, userPolicy, handled, err := s.library.ReportTokenTimeUpdateFastPath(r.Context(), digest, peer, body.SessionID, report)
		if err != nil {
			s.playbackError(w, r, err)
			return
		}
		if !handled {
			restoreBody()
			standard(w, r)
			return
		}
		principal := identity.Principal{
			Kind:      "emby",
			SessionID: play.AuthSessionID,
			PeerIP:    peer,
			User:      identity.User{ID: play.UserID, Policy: userPolicy},
			Client:    identity.Client{DeviceID: play.DeviceID},
		}
		if play.SessionTouchDue && s.identity != nil {
			s.originals.enqueueSessionTouch(s.identity, principal, peer)
		}
		if principal.User.ID != "" && !play.IsDynamic && !play.CoalescedUserData {
			s.notifier.Enqueue(principal.User.ID, data.ItemID, false)
		}
		s.hls.applyPlaybackSnapshot(play)
		s.hls.touchMatching(principal.SessionID, play.ID)
		if s.heartbeatPlaybackMediaPolicy(principal, play) && play.IsDynamic {
			s.heartbeatDynamicPlayback(r.Context(), principal, play)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func userDataDTO(data library.UserData, includeItemID bool) map[string]any {
	return embydto.BuildUserDataDTO(embydto.UserData{
		ItemID:                data.ItemID,
		PlaybackPositionTicks: data.PlaybackPositionTicks,
		PlayCount:             data.PlayCount,
		IsFavorite:            data.IsFavorite,
		Played:                data.Played,
		LastPlayedDate:        data.LastPlayedDate,
		UnplayedItemCount:     data.UnplayedItemCount,
		Rating:                data.Rating,
		Likes:                 data.Likes,
		HideFromResume:        data.HideFromResume,
	}, includeItemID)
}

func (s *Server) playbackReport(event string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			library.PlayerStateUpdate
			PlaySessionID string `json:"PlaySessionId"`
			ItemID        string `json:"ItemId"`
			MediaSourceID string `json:"MediaSourceId"`
			SessionID     string `json:"SessionId"`
			EventName     string `json:"EventName"`
			PositionTicks *int64
			IsPaused      bool
		}
		if !decodeEmbyJSONBody(w, r, &body) {
			return
		}
		principal := r.Context().Value(principalKey).(identity.Principal)
		principal, err := s.bindKeyPlaybackContext(r, principal, body.PlaySessionID)
		if err != nil {
			s.identityError(w, r, err)
			return
		}
		if body.SessionID != "" && body.SessionID != clientSessionID(principal) {
			apiError(w, r, http.StatusForbidden, "session_mismatch", "Playback reports must belong to the authenticated session.")
			return
		}
		report := library.PlaybackReport{
			PlaySessionID: body.PlaySessionID, ItemID: body.ItemID, MediaSourceID: body.MediaSourceID,
			Event: event, EventName: body.EventName, PositionTicks: body.PositionTicks, IsPaused: body.IsPaused, PlayerState: &body.PlayerStateUpdate}
		var play library.PlaySession
		var data library.UserData
		usedValidatedStop := false
		if event == "Stopped" && body.PlaySessionID != "" && s.correlatedHLSOwnershipEnabled && s.correlatedHLSEarlyStopEnabled &&
			s.playbackStopIntents.hasActiveIntentForAuth(principal.SessionID) {
			usedValidatedStop = true
			play, data, err = s.library.ReportPlaybackWithValidatedStop(r.Context(), playbackOwner(principal), report, s.correlatedHLSValidatedStop)
		} else {
			play, data, err = s.library.ReportPlayback(r.Context(), playbackOwner(principal), report)
		}
		if err != nil {
			s.playbackError(w, r, err)
			return
		}
		if event == "Stopped" && !usedValidatedStop && s.correlatedHLSOwnershipEnabled && !play.IsDynamic {
			s.playbackStopIntents.publishCommittedTerminal(playbackScopeForSession(play))
		}
		if principal.User.ID != "" && !play.IsDynamic && !play.CoalescedUserData {
			s.notifier.Enqueue(principal.User.ID, data.ItemID, false)
		}
		if event == "Stopped" {
			s.cancelPlaybackResources(principal.SessionID, play.ID)
			s.cancelMediaPolicySource(principal, play.ItemID, play.MediaSourceID)
		} else {
			s.hls.applyPlaybackSnapshot(play)
			s.hls.touchMatching(principal.SessionID, play.ID)
			if s.heartbeatPlaybackMediaPolicy(principal, play) && play.IsDynamic {
				s.heartbeatDynamicPlayback(r.Context(), principal, play)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) playbackPing(w http.ResponseWriter, r *http.Request) {
	values, err := streamValues(r)
	if err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_playback_request", "The playback ping query is invalid.")
		return
	}
	if values["playsessionid"] == "" {
		embyTextError(w, r, http.StatusBadRequest, "Value cannot be null. (Parameter 'key')")
		return
	}
	principal := r.Context().Value(principalKey).(identity.Principal)
	principal, err = s.bindKeyPlaybackContext(r, principal, values["playsessionid"])
	if err != nil {
		s.identityError(w, r, err)
		return
	}
	play, _, err := s.library.ReportPlayback(r.Context(), playbackOwner(principal), library.PlaybackReport{Event: "Ping", PlaySessionID: values["playsessionid"], ItemID: values["itemid"], MediaSourceID: values["mediasourceid"]})
	if err != nil && !errors.Is(err, library.ErrNotFound) {
		s.playbackError(w, r, err)
		return
	}
	if err == nil {
		s.hls.touchMatching(principal.SessionID, play.ID)
		if s.heartbeatPlaybackMediaPolicy(principal, play) && play.IsDynamic {
			s.heartbeatDynamicPlayback(r.Context(), principal, play)
		}
	}
	// Unknown or foreign play-session keys are inert, matching the captured
	// reference while disclosing no ownership information or changing state.
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setUserFlag(favorite, value bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, ok := s.itemUser(w, r)
		if !ok {
			return
		}
		var data library.UserData
		var err error
		if id, entity := positiveEntityID(r.PathValue("Id")); entity {
			patch := library.UserDataPatch{}
			if favorite {
				patch.IsFavorite = &value
			} else {
				patch.Played = &value
			}
			if !favorite {
				if raw := r.URL.Query().Get("DatePlayed"); raw != "" {
					parsed, parseErr := time.Parse(time.RFC3339Nano, raw)
					if parseErr != nil {
						apiError(w, r, http.StatusBadRequest, "invalid_input", "DatePlayed must be an RFC3339 timestamp.")
						return
					}
					if value {
						patch.LastPlayedDate = &parsed
					}
				}
				if !value {
					patch.ClearLastPlayedDate = true
				}
			}
			data, err = s.library.UpdateEntityUserDataFor(r.Context(), requestLibrarySubject(r, userID), id, patch)
			if err != nil {
				s.playbackError(w, r, err)
				return
			}
			s.notifier.Enqueue(userID, data.ItemID, false)
			jsonResponse(w, http.StatusOK, userDataDTO(data, false))
			return
		}
		if favorite {
			data, err = s.library.SetFavoriteFor(r.Context(), requestLibrarySubject(r, userID), r.PathValue("Id"), value)
		} else {
			var datePlayed *time.Time
			if raw := r.URL.Query().Get("DatePlayed"); raw != "" {
				parsed, parseErr := time.Parse(time.RFC3339Nano, raw)
				if parseErr != nil {
					apiError(w, r, http.StatusBadRequest, "invalid_input", "DatePlayed must be an RFC3339 timestamp.")
					return
				}
				datePlayed = &parsed
			}
			data, err = s.library.SetPlayedFor(r.Context(), requestLibrarySubject(r, userID), r.PathValue("Id"), value, datePlayed)
		}
		if err != nil {
			s.playbackError(w, r, err)
			return
		}
		s.notifier.Enqueue(userID, data.ItemID, !favorite)
		jsonResponse(w, http.StatusOK, userDataDTO(data, false))
	}
}

func (s *Server) resumeItems(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.itemUser(w, r)
	if !ok {
		return
	}
	query, ok := readItemQuery(w, r, userID)
	if !ok {
		return
	}
	attachApplicationCredentialID(r, &query)
	zeroLimit := query.Limit == 0
	if zeroLimit {
		query.Limit = 1
	}
	if s.tryEmbyResumeCQRS(w, r, userID, query, zeroLimit) {
		return
	}
	result, err := s.library.QueryResume(r.Context(), query)
	if err != nil {
		s.libraryError(w, r, err)
		return
	}
	p := s.readItemPresentation(r)
	items := make([]map[string]any, 0, len(result.Items))
	if !zeroLimit {
		for _, item := range result.Items {
			dto := s.itemDTOWithToken(item, p.fields, false, p.deliveryToken, p.transcoding)
			p.applySwitches(dto)
			items = append(items, dto)
		}
	}
	if !s.applyIndexedImages(w, r, userID, items, false, p) {
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": result.TotalRecordCount})
}
