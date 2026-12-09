package apiv1

import (
	"errors"
	"net/http"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

// LoginRequest is the native credential payload for POST /api/v1/auth/login.
type LoginRequest struct {
	Username   string `json:"username"`
	Password   string `json:"password"`
	ClientName string `json:"client_name,omitempty"`
	DeviceID   string `json:"device_id,omitempty"`
}

// LoginResponse returns an opaque bearer access token and authenticated user profile.
type LoginResponse struct {
	AccessToken               string        `json:"access_token"`
	TokenType                 string        `json:"token_type"`
	SessionID                 int64         `json:"session_id"`
	User                      identity.User `json:"user"`
	BlobTicket                string        `json:"blob_ticket,omitempty"`
	BlobTicketExpiresAtUnixMS int64         `json:"blob_ticket_expires_at_unix_ms,omitempty"`
}

// MeResponse describes the currently authenticated session and user.
type MeResponse struct {
	SessionID                 int64         `json:"session_id"`
	Protocol                  string        `json:"protocol"`
	ClientName                string        `json:"client_name,omitempty"`
	DeviceID                  string        `json:"device_id,omitempty"`
	User                      identity.User `json:"user"`
	BlobTicket                string        `json:"blob_ticket,omitempty"`
	BlobTicketExpiresAtUnixMS int64         `json:"blob_ticket_expires_at_unix_ms,omitempty"`
}

// BlobTicketResponse returns a scoped read-only capability ticket authorizing
// GET /media/v1/blobs/{blobKey} requests (posters, backdrops, artwork) without
// exposing bearer credentials in URLs.
type BlobTicketResponse struct {
	Ticket          string `json:"ticket"`
	AllowedPrefix   string `json:"allowed_prefix"`
	ExpiresAtUnixMS int64  `json:"expires_at_unix_ms"`
}

func (h *Handler) mintSessionBlobTicket(principal identity.Principal) (tok string, prefix string, expiresAtUnixMS int64, err error) {
	if h.mediaPlane == nil {
		return "", "", 0, nil
	}
	claims := ticket.Claims{
		UserID:        principal.User.ID,
		SessionID:     principal.SessionID,
		PolicyVersion: principal.User.PolicyVersion,
		AllowedPrefix: "/media/v1/blobs/",
	}
	signedTok, signedPrefix, err := h.mediaPlane.MintBlobTicket(claims, h.ticketTTL)
	if err != nil {
		return "", "", 0, err
	}
	return signedTok, signedPrefix, h.now().UTC().Add(h.ticketTTL).UnixMilli(), nil
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if h.identity == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "identity service unavailable")
		return
	}
	var req LoginRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid login payload")
		return
	}
	rawToken, principal, err := h.identity.Authenticate(
		r.Context(),
		req.Username,
		req.Password,
		req.ClientName,
		req.DeviceID,
		identity.DefaultProtocol,
		h.sessionTTL,
	)
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrUnauthorized):
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid username or password")
		case errors.Is(err, identity.ErrDisabled):
			writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, identity.ErrForbidden):
			writeError(w, http.StatusForbidden, "session_limit_reached", "maximum active sessions reached")
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "authentication failed")
		}
		return
	}

	blobTok, _, blobExpMS, _ := h.mintSessionBlobTicket(principal)
	writeJSON(w, http.StatusOK, LoginResponse{
		AccessToken:               rawToken,
		TokenType:                 "Bearer",
		SessionID:                 principal.SessionID,
		User:                      principal.User,
		BlobTicket:                blobTok,
		BlobTicketExpiresAtUnixMS: blobExpMS,
	})
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if err := h.identity.RevokeSession(r.Context(), principal.SessionID); err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to revoke session")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleMe(w http.ResponseWriter, _ *http.Request, principal identity.Principal) {
	blobTok, _, blobExpMS, _ := h.mintSessionBlobTicket(principal)
	writeJSON(w, http.StatusOK, MeResponse{
		SessionID:                 principal.SessionID,
		Protocol:                  principal.Protocol,
		ClientName:                principal.ClientName,
		DeviceID:                  principal.DeviceID,
		User:                      principal.User,
		BlobTicket:                blobTok,
		BlobTicketExpiresAtUnixMS: blobExpMS,
	})
}

func (h *Handler) handleBlobTicket(w http.ResponseWriter, _ *http.Request, principal identity.Principal) {
	if h.mediaPlane == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "media plane unavailable")
		return
	}
	tok, prefix, expMS, err := h.mintSessionBlobTicket(principal)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to mint blob ticket")
		return
	}
	writeJSON(w, http.StatusOK, BlobTicketResponse{
		Ticket:          tok,
		AllowedPrefix:   prefix,
		ExpiresAtUnixMS: expMS,
	})
}
