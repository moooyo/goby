package emby

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

type principalCtxKey struct{}

func withPrincipal(ctx context.Context, p identity.Principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, p)
}

func principalFromContext(ctx context.Context) (identity.Principal, bool) {
	p, ok := ctx.Value(principalCtxKey{}).(identity.Principal)
	return p, ok
}

func (a *Adapter) resolveEmbyToken(w http.ResponseWriter, r *http.Request, tok string) (identity.Principal, bool) {
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return identity.Principal{}, false
	}
	p, err := a.identity.ResolveToken(r.Context(), tok)
	if err != nil {
		if errors.Is(err, identity.ErrDisabled) {
			writeEmbyError(w, http.StatusForbidden, "user account disabled")
		} else {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired token")
		}
		return identity.Principal{}, false
	}
	return p, true
}

// requireAuth extracts Emby authentication tokens from X-Emby-Token,
// X-MediaBrowser-Token, Authorization / X-Emby-Authorization MediaBrowser
// headers, or api_key query param and resolves the Principal via identity.Service.
func (a *Adapter) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.identity == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
			return
		}
		tok := extractEmbyToken(r)
		if tok == "" {
			writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
			return
		}
		p, ok := a.resolveEmbyToken(w, r, tok)
		if !ok {
			return
		}
		next(w, r.WithContext(withPrincipal(r.Context(), p)))
	})
}

func (a *Adapter) verifyTicketUser(w http.ResponseWriter, r *http.Request, userID int64, policyVersion int32, allowZeroPolicy bool) (identity.User, bool) {
	if userID <= 0 {
		writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
		return identity.User{}, false
	}
	u, err := a.identity.GetUser(r.Context(), userID)
	if err != nil {
		writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
		return identity.User{}, false
	}
	if u.Disabled {
		writeEmbyError(w, http.StatusForbidden, "user account disabled")
		return identity.User{}, false
	}
	if (!allowZeroPolicy || policyVersion > 0) && policyVersion < u.PolicyVersion {
		writeEmbyError(w, http.StatusUnauthorized, "stale ticket policy")
		return identity.User{}, false
	}
	return u, true
}

func (a *Adapter) authorizeBlobTicketForUser(w http.ResponseWriter, r *http.Request, blobKey string) (identity.User, bool) {
	claims, err := a.mediaPlane.AuthorizeBlobRequest(r, blobKey)
	if err != nil {
		if errors.Is(err, mediaplane.ErrForbidden) {
			writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
		} else {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
		}
		return identity.User{}, false
	}
	return a.verifyTicketUser(w, r, claims.UserID, claims.PolicyVersion, false)
}

type embyMediaAuthOptions struct {
	AllowBlobTicket bool
	ExpectedAssetID int64
	AllowZeroPolicy bool
}

type embyMediaAuthResult struct {
	Access          catalog.UserAccess
	ViaTicket       bool
	TicketAssetID   int64
	SuppliedBlobKey string
}

// authorizeEmbyMediaRequest unifies Emby token and dual-ticket (b1. blob ticket
// or t1. asset ticket) authorization for image, subtitle, and trickplay BIF routes.
func (a *Adapter) authorizeEmbyMediaRequest(w http.ResponseWriter, r *http.Request, opts embyMediaAuthOptions) (embyMediaAuthResult, bool) {
	if tok := extractEmbyToken(r); tok != "" {
		p, ok := a.resolveEmbyToken(w, r, tok)
		if !ok {
			return embyMediaAuthResult{}, false
		}
		return embyMediaAuthResult{Access: p.User.CatalogAccess()}, true
	}

	ticketTok := ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam)
	if ticketTok == "" {
		writeEmbyError(w, http.StatusUnauthorized, "missing authentication token")
		return embyMediaAuthResult{}, false
	}
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return embyMediaAuthResult{}, false
	}

	if opts.AllowBlobTicket && strings.HasPrefix(ticketTok, "b1.") {
		q := r.URL.Query()
		suppliedBlobKey := firstNonEmpty(queryParam(q, "tag"), queryParam(q, "blob"))
		if suppliedBlobKey == "" {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			return embyMediaAuthResult{}, false
		}
		// Verify object-bound b1 HMAC + revocation cache BEFORE any catalog or identity lookup.
		u, ok := a.authorizeBlobTicketForUser(w, r, suppliedBlobKey)
		if !ok {
			return embyMediaAuthResult{}, false
		}
		return embyMediaAuthResult{
			Access:          u.CatalogAccess(),
			ViaTicket:       true,
			SuppliedBlobKey: suppliedBlobKey,
		}, true
	}

	// Verify path-scoped t1 HMAC + revocation cache BEFORE any catalog or identity lookup.
	claims, err := a.mediaPlane.AuthorizeRequest(r)
	if err != nil {
		if errors.Is(err, mediaplane.ErrForbidden) {
			writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
		} else {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
		}
		return embyMediaAuthResult{}, false
	}
	if opts.ExpectedAssetID > 0 && claims.AssetID != opts.ExpectedAssetID {
		writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
		return embyMediaAuthResult{}, false
	}
	u, ok := a.verifyTicketUser(w, r, claims.UserID, claims.PolicyVersion, opts.AllowZeroPolicy)
	if !ok {
		return embyMediaAuthResult{}, false
	}
	return embyMediaAuthResult{
		Access:        u.CatalogAccess(),
		ViaTicket:     true,
		TicketAssetID: claims.AssetID,
	}, true
}

type embyAuthHeader struct {
	Client   string
	Device   string
	DeviceID string
	Version  string
	Token    string
}

func extractEmbyToken(r *http.Request) string {
	if tok := firstNonEmpty(r.Header.Get("X-Emby-Token"), r.Header.Get("X-MediaBrowser-Token")); tok != "" {
		return tok
	}
	for _, hdrName := range []string{"Authorization", "X-Emby-Authorization"} {
		if raw := strings.TrimSpace(r.Header.Get(hdrName)); raw != "" {
			if parsed := parseMediaBrowserHeader(raw); parsed.Token != "" {
				return parsed.Token
			}
		}
	}
	q := r.URL.Query()
	for _, key := range []string{"api_key", "ApiKey", "X-Emby-Token", "X-MediaBrowser-Token"} {
		if tok := strings.TrimSpace(queryParam(q, key)); tok != "" {
			return tok
		}
	}
	return ""
}

func extractClientHeader(r *http.Request) embyAuthHeader {
	var out embyAuthHeader
	for _, hdrName := range []string{"Authorization", "X-Emby-Authorization"} {
		if raw := strings.TrimSpace(r.Header.Get(hdrName)); raw != "" {
			if p := parseMediaBrowserHeader(raw); p.Client != "" || p.Device != "" || p.DeviceID != "" || p.Token != "" {
				out = p
				break
			}
		}
	}
	q := r.URL.Query()
	hdrOrQuery := func(cur, name string) string {
		if cur != "" {
			return cur
		}
		return firstNonEmpty(r.Header.Get(name), queryParam(q, name))
	}
	out.Client = hdrOrQuery(out.Client, "X-Emby-Client")
	out.Device = hdrOrQuery(out.Device, "X-Emby-Device-Name")
	out.DeviceID = hdrOrQuery(out.DeviceID, "X-Emby-Device-Id")
	out.Version = hdrOrQuery(out.Version, "X-Emby-Client-Version")
	return out
}

// parseMediaBrowserHeader parses headers such as:
//
//	MediaBrowser Client="Emby Web", Device="Chrome", DeviceId="dev-1", Version="4.8.0", Token="abc"
func parseMediaBrowserHeader(raw string) embyAuthHeader {
	var out embyAuthHeader
	rest := strings.TrimSpace(raw)
	if idx := strings.IndexByte(rest, ' '); idx > 0 {
		if scheme := strings.ToLower(rest[:idx]); scheme == "mediabrowser" || scheme == "emby" {
			rest = strings.TrimSpace(rest[idx+1:])
		}
	}

	for len(rest) > 0 {
		rest = strings.TrimLeft(rest, " ,\t")
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = strings.TrimLeft(rest[eq+1:], " \t")
		var val string
		if len(rest) > 0 && rest[0] == '"' {
			val, rest, _ = strings.Cut(rest[1:], `"`)
		} else {
			val, rest, _ = strings.Cut(rest, ",")
			val = strings.TrimSpace(val)
		}

		switch key {
		case "client":
			out.Client = val
		case "device":
			out.Device = val
		case "deviceid":
			out.DeviceID = val
		case "version":
			out.Version = val
		case "token":
			out.Token = val
		}
	}
	return out
}

func userAccessFromUser(u identity.User) catalog.UserAccess {
	return u.CatalogAccess()
}

// resolveUserAccess checks that the authenticated principal is allowed to act on
// rawUserID (matching their own ID or holding the admin role) and returns the
// target user's catalog.UserAccess. When rawUserID is empty, it defaults to the
// authenticated principal.
func (a *Adapter) resolveUserAccess(ctx context.Context, principal identity.Principal, rawUserID string) (int64, catalog.UserAccess, int, string) {
	rawUserID = strings.TrimSpace(rawUserID)
	if rawUserID == "" {
		return principal.User.ID, principal.User.CatalogAccess(), 0, ""
	}
	targetID, err := idcodec.ParseFlexibleID(rawUserID)
	if err != nil {
		return 0, catalog.UserAccess{}, http.StatusBadRequest, "invalid userId"
	}
	if targetID == principal.User.ID {
		return targetID, principal.User.CatalogAccess(), 0, ""
	}
	if !principal.User.IsAdmin() {
		return 0, catalog.UserAccess{}, http.StatusForbidden, "cannot access another user's resources"
	}
	if a.identity != nil {
		if targetUser, err := a.identity.GetUser(ctx, targetID); err == nil {
			return targetID, targetUser.CatalogAccess(), 0, ""
		}
	}
	acc := principal.User.CatalogAccess()
	acc.UserID = targetID
	return targetID, acc, 0, ""
}

func pathOrQueryUserID(r *http.Request) string {
	if id := r.PathValue("userId"); id != "" {
		return id
	}
	return queryParam(r.URL.Query(), "UserId")
}

func (a *Adapter) resolveAccess(w http.ResponseWriter, r *http.Request, rawUserID string) (int64, catalog.UserAccess, bool) {
	principal, _ := principalFromContext(r.Context())
	userID, access, status, msg := a.resolveUserAccess(r.Context(), principal, rawUserID)
	if status != 0 {
		writeEmbyError(w, status, msg)
		return 0, catalog.UserAccess{}, false
	}
	return userID, access, true
}

func (a *Adapter) requireCatalogAccess(w http.ResponseWriter, r *http.Request, rawUserID string) (int64, catalog.UserAccess, bool) {
	if a.catalog == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "catalog service unavailable")
		return 0, catalog.UserAccess{}, false
	}
	return a.resolveAccess(w, r, rawUserID)
}
