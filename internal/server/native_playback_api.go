package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/identity"
)

type nativePlaybackCapabilitiesResponse struct {
	NativePlaybackV1         bool `json:"NativePlaybackV1"`
	DemuxedMultiAudioHLS     bool `json:"DemuxedMultiAudioHLS"`
	NativeFMP4Remux          bool `json:"NativeFMP4Remux"`
	SignedMediaTickets       bool `json:"SignedMediaTickets"`
	ClientPGSExternal        bool `json:"ClientPGSExternal"`
	ClientASSExternal        bool `json:"ClientASSExternal"`
	SingleRTTPlaybackSession bool `json:"SingleRTTPlaybackSession"`
	NativeHomeV1             bool `json:"NativeHomeV1"`
	NativeCatalogSearchV1    bool `json:"NativeCatalogSearchV1"`
}

type nativePlaybackTicketRequest struct {
	ItemID     string `json:"ItemId"`
	PathPrefix string `json:"PathPrefix"`
	TTLSeconds int    `json:"TtlSeconds,omitempty"`
}

type nativePlaybackTicketResponse struct {
	Ticket      string `json:"Ticket"`
	ItemID      string `json:"ItemId"`
	PathPrefix  string `json:"PathPrefix"`
	ExpiresUnix int64  `json:"ExpiresUnix"`
	TTLSeconds  int    `json:"TtlSeconds"`
}

func (s *Server) registerNativePlaybackRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/playback/capabilities", s.requireEmby(s.nativePlaybackCapabilities))
	mux.HandleFunc("POST /api/v1/playback/tickets", s.requireEmby(s.issueNativePlaybackTicket))
	mux.HandleFunc("POST /api/v1/playback/session", s.requireEmby(s.createNativePlaybackSession))
	s.registerNativeCatalogRoutes(mux)
}

func (s *Server) nativePlaybackCapabilities(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, http.StatusOK, nativePlaybackCapabilitiesResponse{
		NativePlaybackV1:         true,
		DemuxedMultiAudioHLS:     true,
		NativeFMP4Remux:          true,
		SignedMediaTickets:       true,
		ClientPGSExternal:        true,
		ClientASSExternal:        true,
		SingleRTTPlaybackSession: true,
		NativeHomeV1:             true,
		NativeCatalogSearchV1:    true,
	})
}

func (s *Server) issueNativePlaybackTicket(w http.ResponseWriter, r *http.Request) {
	var req nativePlaybackTicketRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if s.mediaTickets == nil {
		apiError(w, r, http.StatusServiceUnavailable, "media_tickets_unavailable", "Signed media tickets are unavailable.")
		return
	}
	principal, ok := r.Context().Value(principalKey).(identity.Principal)
	if !ok || strings.TrimSpace(principal.SessionID) == "" {
		embyTextError(w, r, http.StatusUnauthorized, embyInvalidTokenMessage)
		return
	}
	if !isValidNativeTicketItemID(req.ItemID) {
		apiError(w, r, http.StatusBadRequest, "invalid_item_id", "ItemId is required and must be a valid item identifier.")
		return
	}
	if !validateNativePlaybackTicketPathPrefix(req.ItemID, req.PathPrefix) {
		apiError(w, r, http.StatusBadRequest, "invalid_path_prefix", "PathPrefix must be under /emby/Videos/{ItemId}/ or /emby/Items/{ItemId}/Images/.")
		return
	}

	ttl := mediaTicketDefaultTTL
	if req.TTLSeconds != 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
		if ttl < mediaTicketMinTTL || ttl > mediaTicketMaxTTL {
			apiError(w, r, http.StatusBadRequest, "invalid_ttl", "TtlSeconds must be between 1 and 1800.")
			return
		}
	}

	token, issued, err := s.mediaTickets.issueWithClaims(MediaTicketClaims{
		SessionID:  principal.SessionID,
		UserID:     principal.User.ID,
		ItemID:     req.ItemID,
		PathPrefix: req.PathPrefix,
	}, ttl)
	if err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_ticket_request", "The media ticket request could not be signed.")
		return
	}

	jsonResponse(w, http.StatusOK, nativePlaybackTicketResponse{
		Ticket:      token,
		ItemID:      issued.ItemID,
		PathPrefix:  issued.PathPrefix,
		ExpiresUnix: issued.ExpiresUnix,
		TTLSeconds:  int(ttl / time.Second),
	})
}

func isValidNativeTicketItemID(itemID string) bool {
	if itemID == "" || len(itemID) > 128 || strings.TrimSpace(itemID) != itemID {
		return false
	}
	if itemID == "." || itemID == ".." {
		return false
	}
	return !strings.ContainsAny(itemID, "/\\?#%\x00\r\n ")
}

func validateNativePlaybackTicketPathPrefix(itemID, pathPrefix string) bool {
	if !isValidNativeTicketItemID(itemID) || !isSafeMediaTicketPath(pathPrefix) {
		return false
	}
	videoPrefix := "/emby/Videos/" + itemID + "/"
	imagePrefix := "/emby/Items/" + itemID + "/Images/"
	return strings.HasPrefix(pathPrefix, videoPrefix) || strings.HasPrefix(pathPrefix, imagePrefix)
}
