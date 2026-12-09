package server

import (
	"context"
	"net/http"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/mediaticket"
)

// MediaTicketQueryParam is the query parameter name carrying a signed
// ephemeral media ticket on HLS and media asset URLs.
const MediaTicketQueryParam = mediaticket.QueryParam

const (
	mediaTicketKeyBytes   = mediaticket.KeyBytes
	mediaTicketMinTTL     = mediaticket.MinTTL
	mediaTicketMaxTTL     = mediaticket.MaxTTL
	mediaTicketDefaultTTL = mediaticket.DefaultTTL
)

var (
	ErrMediaTicketInvalid        = mediaticket.ErrInvalid
	ErrMediaTicketExpired        = mediaticket.ErrExpired
	ErrMediaTicketPathDenied     = mediaticket.ErrPathDenied
	ErrMediaTicketInvalidTTL     = mediaticket.ErrInvalidTTL
	ErrMediaTicketInvalidClaim   = mediaticket.ErrInvalidClaim
	ErrMediaTicketSecretTooShort = mediaticket.ErrSecretTooShort
)

// MediaTicketClaims are the authenticated, path-scoped claims encoded inside a
// stateless ephemeral HMAC-SHA256 signed media ticket.
type MediaTicketClaims = mediaticket.Claims

type mediaTicketVerifiedCache struct {
	signer *mediaticket.Signer
}

func (c *mediaTicketVerifiedCache) get(token string) (MediaTicketClaims, bool) {
	if c == nil || c.signer == nil {
		return MediaTicketClaims{}, false
	}
	return c.signer.CachedClaims(token)
}

// mediaTicketSigner wraps mediaticket.Signer with server-side test hooks
// (clock override and session resolution) while delegating all signing,
// verification, path validation, and sharded caching to internal/mediaticket.
type mediaTicketSigner struct {
	signer         *mediaticket.Signer
	key            [mediaTicketKeyBytes]byte
	now            func() time.Time
	resolveSession func(ctx context.Context, sessionID, userID, peerIP string) (identity.Principal, error)
	verifiedCache  mediaTicketVerifiedCache
}

func wrapMediaTicketSigner(inner *mediaticket.Signer, err error) (*mediaTicketSigner, error) {
	if err != nil {
		return nil, err
	}
	return &mediaTicketSigner{
		signer:        inner,
		key:           inner.Key(),
		verifiedCache: mediaTicketVerifiedCache{signer: inner},
	}, nil
}

func newMediaTicketSigner() (*mediaTicketSigner, error) {
	return wrapMediaTicketSigner(mediaticket.NewSigner())
}

func newMediaTicketSignerWithSecret(secret []byte) (*mediaTicketSigner, error) {
	return wrapMediaTicketSigner(mediaticket.NewSignerWithSecret(secret))
}

func newMediaTicketSignerWithKey(key []byte) (*mediaTicketSigner, error) {
	return wrapMediaTicketSigner(mediaticket.NewSignerWithKey(key))
}

func (s *mediaTicketSigner) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *mediaTicketSigner) Issue(claims MediaTicketClaims, ttl time.Duration) (string, error) {
	token, _, err := s.issueWithClaims(claims, ttl)
	return token, err
}

func (s *mediaTicketSigner) issueWithClaims(claims MediaTicketClaims, ttl time.Duration) (string, MediaTicketClaims, error) {
	if s == nil || s.signer == nil {
		return "", MediaTicketClaims{}, ErrMediaTicketInvalid
	}
	return s.signer.IssueAt(claims, ttl, s.currentTime())
}

func (s *mediaTicketSigner) Verify(token string, now time.Time) (MediaTicketClaims, error) {
	if s == nil || s.signer == nil {
		return MediaTicketClaims{}, ErrMediaTicketInvalid
	}
	if now.IsZero() {
		now = s.currentTime()
	}
	return s.signer.Verify(token, now)
}

func (s *mediaTicketSigner) VerifyPath(token, requestPath string, now time.Time) (MediaTicketClaims, error) {
	if s == nil || s.signer == nil {
		return MediaTicketClaims{}, ErrMediaTicketInvalid
	}
	if now.IsZero() {
		now = s.currentTime()
	}
	return s.signer.VerifyPath(token, requestPath, now)
}

func isSafeMediaTicketPath(p string) bool {
	return mediaticket.IsSafePath(p)
}

func extractMediaTicketQueryParam(r *http.Request) (string, bool, bool) {
	if r == nil || r.URL == nil {
		return "", false, false
	}
	return mediaticket.ExtractQueryParam(r.URL.RawQuery)
}

// authenticateMediaTicketRequest verifies a signed ?goby_ticket=... query
// parameter against s.mediaTickets and r.URL.Path. It returns the verified
// claims and true only when a single valid, unexpired, path-matching ticket
// is present.
func (s *Server) authenticateMediaTicketRequest(r *http.Request) (MediaTicketClaims, bool) {
	if s == nil || s.mediaTickets == nil || r == nil || r.URL == nil {
		return MediaTicketClaims{}, false
	}
	ticket, present, valid := extractMediaTicketQueryParam(r)
	if !present || !valid {
		return MediaTicketClaims{}, false
	}
	return s.authenticateMediaTicketToken(r, ticket)
}

func (s *Server) authenticateMediaTicketToken(r *http.Request, ticket string) (MediaTicketClaims, bool) {
	if s == nil || s.mediaTickets == nil || r == nil || r.URL == nil || ticket == "" {
		return MediaTicketClaims{}, false
	}
	if r.URL.RawPath != "" && !isSafeMediaTicketPath(r.URL.RawPath) {
		return MediaTicketClaims{}, false
	}
	now := time.Now()
	if s.mediaTickets.now != nil {
		now = s.mediaTickets.now()
	}
	claims, err := s.mediaTickets.VerifyPath(ticket, r.URL.Path, now)
	if err != nil {
		return MediaTicketClaims{}, false
	}
	return claims, true
}

// resolveMediaTicketPrincipal resolves the live authenticated Principal for
// verified media ticket claims. When the request addresses an active HLS
// playlist session, it uses the in-memory HLS session binding without a
// database round-trip; otherwise (master.m3u8, main.m3u8, DirectPlay /stream,
// and Subtitles), it revalidates the live session against the identity store
// so revoked, expired, or disabled sessions are strictly rejected.
func (s *Server) resolveMediaTicketPrincipal(ctx context.Context, r *http.Request, claims MediaTicketClaims) (identity.Principal, error) {
	if s == nil || r == nil {
		return identity.Principal{}, identity.ErrUnauthorized
	}
	itemID := r.PathValue("Id")
	if itemID == "" || claims.ItemID != itemID {
		return identity.Principal{}, identity.ErrUnauthorized
	}
	if playlistID := r.PathValue("PlaylistId"); playlistID != "" && s.hls != nil {
		if session, err := s.hls.findByMediaTicket(playlistID, claims, itemID); err == nil && session != nil {
			return session.principal, nil
		}
	}
	peer := s.policyClientAddress(r)
	if s.mediaTickets != nil && s.mediaTickets.resolveSession != nil {
		return s.mediaTickets.resolveSession(ctx, claims.SessionID, claims.UserID, peer)
	}
	if s.identity == nil {
		return identity.Principal{}, identity.ErrUnauthorized
	}
	users, err := s.identity.ForPlaybackControl(ctx)
	if err != nil {
		return identity.Principal{}, err
	}
	return users.ResolveSessionByID(ctx, claims.SessionID, claims.UserID, peer)
}
