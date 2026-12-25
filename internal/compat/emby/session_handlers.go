package emby

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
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

func (a *Adapter) resolveOrAdmitPlaybackID(
	ctx context.Context,
	principal identity.Principal,
	itemID, assetID, logicalDurationMS, positionMS int64,
	tier string,
	now time.Time,
	enforceQuota bool,
) (int64, error) {
	var (
		best          playstate.ActiveStream
		staleProbeIDs []int64
	)
	for _, st := range a.playstate.ActiveStreamsForUser(principal.User.ID, now) {
		if st.SessionID != principal.SessionID || st.PlaybackID <= 0 {
			continue
		}
		if st.ItemID == itemID && (best.PlaybackID == 0 || st.UpdatedAt >= best.UpdatedAt) {
			best = st
		} else if enforceQuota && principal.SessionID > 0 && st.State == playstate.PlaybackStatePlanned {
			staleProbeIDs = append(staleProbeIDs, st.PlaybackID)
		}
	}
	if best.PlaybackID > 0 {
		return best.PlaybackID, nil
	}
	var maxActive int
	if enforceQuota && principal.User.MaxActiveSessions > 0 {
		for _, oldID := range staleProbeIDs {
			a.playstate.ReleasePlayback(ctx, oldID)
		}
		maxActive = principal.User.MaxActiveSessions
	}
	admitted, err := a.playstate.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
		AuthSessionID:     principal.SessionID,
		UserID:            principal.User.ID,
		MaxActiveSessions: maxActive,
		ItemID:            itemID,
		AssetID:           assetID,
		LogicalDurationMS: logicalDurationMS,
		Tier:              tier,
		PositionMS:        positionMS,
		Now:               now,
	})
	if err != nil {
		return 0, err
	}
	return admitted.PlaybackID, nil
}

func parsePlaybackProgressBody(w http.ResponseWriter, r *http.Request, badBodyMsg string) (playbackProgressRequest, int64, int64, bool) {
	var req playbackProgressRequest
	if err := decodeEmbyJSON(w, r, &req, false); err != nil {
		writeEmbyDecodeError(w, err, badBodyMsg)
		return req, 0, 0, false
	}
	itemID, err := ParseFlexibleID(req.ItemID)
	if err != nil {
		writeEmbyError(w, http.StatusBadRequest, "invalid ItemId")
		return req, 0, 0, false
	}
	var assetID int64
	if strings.TrimSpace(req.MediaSourceID) != "" {
		if id, err := ParseFlexibleID(req.MediaSourceID); err == nil {
			assetID = id
		}
	}
	return req, itemID, assetID, true
}

// POST /emby/Sessions/Playing and /emby/Sessions/Playing/Progress
func (a *Adapter) handlePlaybackHeartbeat(w http.ResponseWriter, r *http.Request) {
	if a.playstate == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		return
	}
	principal, access, _ := a.principalAndAccess(r.Context())
	req, itemID, assetID, ok := parsePlaybackProgressBody(w, r, "invalid progress body")
	if !ok {
		return
	}
	if a.catalog != nil {
		if err := a.catalog.CheckItemAccess(r.Context(), access, itemID); err != nil {
			writeCatalogError(w, err)
			return
		}
	}

	now := a.now().UTC()
	tier := mapPlayMethodToTier(req.PlayMethod)
	posMS := ticksToMS(req.PositionTicks)

	var playbackID int64
	if strings.TrimSpace(req.PlaySessionID) != "" {
		id, _, valid := parseOrDerivePlaySessionID(req.PlaySessionID, principal.User.ID, principal.SessionID)
		if !valid {
			writeEmbyError(w, http.StatusBadRequest, "invalid PlaySessionId")
			return
		}
		playbackID = id
	} else {
		// Clients that omit PlaySessionId reuse or mint a per-session playback instance.
		id, err := a.resolveOrAdmitPlaybackID(r.Context(), principal, itemID, assetID, 0, posMS, tier, now, true)
		if errors.Is(err, playstate.ErrConcurrencyLimit) {
			w.Header().Set("Retry-After", "5")
			writeEmbyError(w, http.StatusTooManyRequests, "maximum concurrent playback sessions reached")
			return
		}
		if err != nil {
			writeEmbyError(w, http.StatusInternalServerError, "failed to record playback progress")
			return
		}
		playbackID = id
	}

	report := playstate.PlaybackProgressReport{
		PlaybackID:        playbackID,
		AuthSessionID:     principal.SessionID,
		UserID:            principal.User.ID,
		ItemID:            itemID,
		AssetID:           assetID,
		Tier:              tier,
		PositionMS:        posMS,
		Paused:            req.IsPaused,
		Presented:         true,
		MaxActiveSessions: principal.User.MaxActiveSessions,
		Now:               now,
	}
	result := a.playstate.ReportPlaybackProgress(r.Context(), report)
	if !result.Accepted && result.RejectReason == playstate.RejectConcurrencyLimit {
		w.Header().Set("Retry-After", "5")
		writeEmbyError(w, http.StatusTooManyRequests, "maximum concurrent playback sessions reached")
		return
	}
	if !result.Accepted && result.RejectReason == playstate.RejectUnknownPlayback {
		// Automatically admit/recover unknown PlaySessionIds (e.g., IsPlayback=false
		// probe reuse, >90s idle planned probe eviction, or third-party client UUIDs)
		// so subsequent Progress/Stopped calls persist watch history cleanly.
		if principal.User.MaxActiveSessions > 0 && principal.SessionID > 0 {
			for _, st := range a.playstate.ActiveStreamsForUser(principal.User.ID, now) {
				if st.SessionID == principal.SessionID && st.State == playstate.PlaybackStatePlanned && st.PlaybackID > 0 && st.PlaybackID != playbackID {
					a.playstate.ReleasePlayback(r.Context(), st.PlaybackID)
				}
			}
		}
		var logicalDurationMS int64
		if a.catalog != nil {
			if sum, sumErr := a.catalog.GetItemStaticSummary(r.Context(), access, itemID); sumErr == nil {
				logicalDurationMS = sum.DurationMS
			}
		}
		_, admitErr := a.playstate.AdmitPlayback(r.Context(), playstate.AdmitPlaybackRequest{
			PlaybackID:        playbackID,
			AuthSessionID:     principal.SessionID,
			UserID:            principal.User.ID,
			MaxActiveSessions: principal.User.MaxActiveSessions,
			ItemID:            itemID,
			AssetID:           assetID,
			LogicalDurationMS: logicalDurationMS,
			Tier:              tier,
			PositionMS:        posMS,
			Now:               now,
		})
		if errors.Is(admitErr, playstate.ErrConcurrencyLimit) {
			w.Header().Set("Retry-After", "5")
			writeEmbyError(w, http.StatusTooManyRequests, "maximum concurrent playback sessions reached")
			return
		}
		if admitErr == nil {
			result = a.playstate.ReportPlaybackProgress(r.Context(), report)
		}
	}
	if !result.Accepted && result.RejectReason == playstate.RejectPrincipalMismatch {
		writeEmbyError(w, http.StatusNotFound, "unknown playback")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /emby/Sessions/Playing/Stopped
func (a *Adapter) handleSessionPlayingStopped(w http.ResponseWriter, r *http.Request) {
	if a.playstate == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
		return
	}
	principal, access, _ := a.principalAndAccess(r.Context())
	req, itemID, assetID, ok := parsePlaybackProgressBody(w, r, "invalid stopped body")
	if !ok {
		return
	}

	reason := playstate.StopReasonNormal
	if req.Failed {
		reason = playstate.StopReasonError
	}
	now := a.now().UTC()
	posMS := ticksToMS(req.PositionTicks)

	stopReq := playstate.StopPlaybackRequest{
		AuthSessionID: principal.SessionID,
		UserID:        principal.User.ID,
		ItemID:        itemID,
		AssetID:       assetID,
		Reason:        reason,
		PositionMS:    posMS,
		Now:           now,
	}

	hasExplicitSession := strings.TrimSpace(req.PlaySessionID) != ""
	if hasExplicitSession {
		id, _, valid := parseOrDerivePlaySessionID(req.PlaySessionID, principal.User.ID, principal.SessionID)
		if !valid {
			writeEmbyError(w, http.StatusBadRequest, "invalid PlaySessionId")
			return
		}
		if a.catalog != nil {
			if err := a.catalog.CheckItemAccess(r.Context(), access, itemID); err != nil {
				writeCatalogError(w, err)
				return
			}
		}
		stopReq.PlaybackID = id
	} else {
		if a.catalog != nil {
			sum, err := a.catalog.GetItemStaticSummary(r.Context(), access, itemID)
			if err != nil {
				writeCatalogError(w, err)
				return
			}
			stopReq.LogicalDurationMS = sum.DurationMS
		}
		playbackID, err := a.resolveOrAdmitPlaybackID(
			r.Context(), principal, itemID, assetID, stopReq.LogicalDurationMS, posMS, mapPlayMethodToTier(req.PlayMethod), now, false,
		)
		if err != nil {
			writeEmbyError(w, http.StatusInternalServerError, "failed to record playback stop")
			return
		}
		presented := true
		stopReq.PlaybackID = playbackID
		stopReq.Presented = &presented
	}

	stopReq.TerminalOpID = "emby:" + playstate.FormatPlaybackID(stopReq.PlaybackID)
	var fallbackSessionID int64
	if !hasExplicitSession && principal.SessionID > 0 {
		fallbackSessionID = principal.SessionID
	}
	if _, err := a.playbackFacade.StopPlayback(r.Context(), stopReq, fallbackSessionID); err != nil {
		if hasExplicitSession {
			writeEmbyError(w, http.StatusConflict, "could not stop playback")
		} else {
			writeEmbyError(w, http.StatusInternalServerError, "failed to record playback stop")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *Adapter) handleSetWatched(watched bool) http.HandlerFunc {
	return a.handleMutateItemState("failed to update played state", func(ctx context.Context, userID, itemID int64) (playstate.ItemState, error) {
		return a.playstate.SetWatched(ctx, userID, itemID, watched, a.now().UTC())
	})
}

func (a *Adapter) handleSetFavorite(favorite bool) http.HandlerFunc {
	return a.handleMutateItemState("failed to update favorite state", func(ctx context.Context, userID, itemID int64) (playstate.ItemState, error) {
		return a.playstate.SetFavorite(ctx, userID, itemID, favorite)
	})
}

func (a *Adapter) handleMutateItemState(errMsg string, mutate func(ctx context.Context, userID, itemID int64) (playstate.ItemState, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.playstate == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "playstate service unavailable")
			return
		}
		targetUserID, access, ok := a.resolveAccess(w, r, r.PathValue("userId"))
		if !ok {
			return
		}
		itemID, ok := parsePathID(w, r, "itemId", "itemId")
		if !ok {
			return
		}
		if a.catalog != nil {
			if err := a.catalog.CheckItemAccess(r.Context(), access, itemID); err != nil {
				writeCatalogError(w, err)
				return
			}
		}
		st, err := mutate(r.Context(), targetUserID, itemID)
		if err != nil {
			writeEmbyError(w, http.StatusInternalServerError, errMsg)
			return
		}
		writeJSON(w, http.StatusOK, playstateToUserItemDataDto(st))
	}
}

func playstateToUserItemDataDto(st playstate.ItemState) userItemDataDto {
	return userItemDataDto{
		PlaybackPositionTicks: msToTicks(st.PositionMS),
		PlayCount:             st.PlayCount,
		IsFavorite:            st.Favorite,
		Played:                st.Watched,
		LastPlayedDate:        formatUnixTimestamp(st.LastPlayedUnix),
		Key:                   EncodeHex32(st.ItemID),
	}
}

// --- Sessions ---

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
	principal, access, _ := a.principalAndAccess(r.Context())
	now := a.now().UTC()
	out := make([]sessionInfoDto, 0)

	if a.playstate != nil {
		var rawStreams []playstate.ActiveStream
		if principal.User.IsAdmin() {
			rawStreams = a.playstate.ActiveStreams(now)
		} else {
			rawStreams = a.playstate.ActiveStreamsForUser(principal.User.ID, now)
		}
		visible := make([]playstate.ActiveStream, 0, len(rawStreams))
		var itemIDs []int64
		for _, st := range rawStreams {
			// PlaybackInfo reserves capacity; it is not evidence the client is playing.
			if st.State == playstate.PlaybackStatePlanned || (!principal.User.IsAdmin() && st.UserID != principal.User.ID) {
				continue
			}
			visible = append(visible, st)
			if a.catalog != nil && st.ItemID > 0 {
				itemIDs = append(itemIDs, st.ItemID)
			}
		}

		var summaries map[int64]catalog.ItemSummary
		if a.catalog != nil && len(itemIDs) > 0 {
			if loaded, err := a.catalog.GetItemSummaries(r.Context(), access, itemIDs); err == nil {
				summaries = loaded
			}
		}

		out = make([]sessionInfoDto, 0, len(visible))
		for _, st := range visible {
			dto := sessionInfoDto{
				ID:               EncodeHex32(st.SessionID),
				UserID:           EncodeHex32(st.UserID),
				ServerID:         a.serverID,
				LastActivityDate: formatUnixTimestamp(st.UpdatedAt),
				PlayState: &playerStateInfoDto{
					PositionTicks: msToTicks(st.PositionMS),
					IsPaused:      st.Paused,
					PlayMethod:    mapTierToPlayMethod(st.Tier),
				},
			}
			if st.SessionID > 0 && st.SessionID == principal.SessionID {
				dto.UserName = principal.User.Username
				dto.Client = principal.ClientName
				dto.DeviceID = principal.DeviceID
			}
			if st.ItemID > 0 {
				if summary, found := summaries[st.ItemID]; found {
					itemDto := a.toBaseItemDtoFromSummary(&summary, requestedFields{})
					dto.NowPlayingItem = &itemDto
				}
			}
			out = append(out, dto)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// POST /emby/Sessions/{sessionId}/Playing/{command}
func (a *Adapter) handleRemotePlayCommand(w http.ResponseWriter, _ *http.Request) {
	writeEmbyError(w, http.StatusNotImplemented, "remote control commands are not supported")
}

func mapPlayMethodToTier(playMethod string) string {
	switch strings.ToLower(strings.TrimSpace(playMethod)) {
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
