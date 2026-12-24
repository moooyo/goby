package emby

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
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

const maxCachedTicketAccessEntries = 4096

type cachedUserAccess struct {
	policyVersion int32
	authGen       int64
	access        catalog.UserAccess
}

func (a *Adapter) rememberUserAccess(u identity.User) {
	if a == nil || u.ID <= 0 || u.Disabled {
		return
	}
	entry := cachedUserAccess{
		policyVersion: u.PolicyVersion,
		authGen:       u.AuthGen,
		access:        u.CatalogAccess(),
	}
	a.accessMu.Lock()
	if a.accessCache == nil {
		a.accessCache = make(map[int64]cachedUserAccess)
	}
	if cur, ok := a.accessCache[u.ID]; ok && cur.policyVersion == entry.policyVersion && cur.authGen == entry.authGen {
		a.accessCache[u.ID] = entry
		a.accessMu.Unlock()
		return
	}
	if len(a.accessCache) >= maxCachedTicketAccessEntries {
		clear(a.accessCache)
	}
	a.accessCache[u.ID] = entry
	a.accessMu.Unlock()
}

func (a *Adapter) lookupUserAccess(userID int64, policyVersion int32, authGen int64, allowZeroPolicy bool) (catalog.UserAccess, bool) {
	if a == nil || userID <= 0 {
		return catalog.UserAccess{}, false
	}
	a.accessMu.RLock()
	entry, ok := a.accessCache[userID]
	a.accessMu.RUnlock()
	if !ok {
		return catalog.UserAccess{}, false
	}
	if authGen > 0 && entry.authGen > 0 && authGen != entry.authGen {
		return catalog.UserAccess{}, false
	}
	if (!allowZeroPolicy || policyVersion > 0) && policyVersion != entry.policyVersion {
		return catalog.UserAccess{}, false
	}
	return entry.access, true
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
	a.rememberUserAccess(p.User)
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

// verifyTicketClaimsStateless validates HMAC-verified capability ticket claims
// against identity's lock-free RevocationCache and the per-epoch cached
// catalog.UserAccess (populated on token auth), executing zero PostgreSQL
// queries on the hot path while immediately rejecting disabled users, revoked
// sessions, and stale AuthGen/PolicyVersion epochs.
func (a *Adapter) verifyTicketClaimsStateless(w http.ResponseWriter, r *http.Request, claims ticket.Claims, allowZeroPolicy bool) (catalog.UserAccess, bool) {
	if claims.UserID <= 0 {
		writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
		return catalog.UserAccess{}, false
	}
	if !allowZeroPolicy && claims.PolicyVersion <= 0 {
		writeEmbyError(w, http.StatusUnauthorized, "stale ticket policy")
		return catalog.UserAccess{}, false
	}
	if rev := a.identity.RevocationCache(); rev != nil {
		if err := rev.CheckTicket(claims, a.now().UTC()); err != nil {
			writeEmbyError(w, http.StatusUnauthorized, "ticket revoked or stale policy")
			return catalog.UserAccess{}, false
		}
	}
	if access, ok := a.lookupUserAccess(claims.UserID, claims.PolicyVersion, claims.AuthGen, allowZeroPolicy); ok {
		return access, true
	}
	// Cold cache miss only (e.g., ticket minted before any token request on this instance):
	// load once, verify policy/disabled state, and cache for subsequent ticket requests.
	u, err := a.identity.GetUser(r.Context(), claims.UserID)
	if err != nil {
		writeEmbyError(w, http.StatusUnauthorized, "invalid ticket user")
		return catalog.UserAccess{}, false
	}
	if u.Disabled {
		writeEmbyError(w, http.StatusForbidden, "user account disabled")
		return catalog.UserAccess{}, false
	}
	if (!allowZeroPolicy || claims.PolicyVersion > 0) && claims.PolicyVersion < u.PolicyVersion {
		writeEmbyError(w, http.StatusUnauthorized, "stale ticket policy")
		return catalog.UserAccess{}, false
	}
	if claims.AuthGen > 0 && u.AuthGen > 0 && claims.AuthGen < u.AuthGen {
		writeEmbyError(w, http.StatusUnauthorized, "stale ticket policy")
		return catalog.UserAccess{}, false
	}
	a.rememberUserAccess(u)
	return u.CatalogAccess(), true
}

func (a *Adapter) authorizeBlobTicketStateless(w http.ResponseWriter, r *http.Request, blobKey string, allowZeroPolicy bool) (catalog.UserAccess, bool) {
	if a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return catalog.UserAccess{}, false
	}
	claims, err := a.mediaPlane.AuthorizeBlobRequest(r, blobKey)
	if err != nil {
		if errors.Is(err, mediaplane.ErrForbidden) {
			writeEmbyError(w, http.StatusForbidden, "ticket scope mismatch")
		} else {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
		}
		return catalog.UserAccess{}, false
	}
	return a.verifyTicketClaimsStateless(w, r, claims.ToRevocationClaims(), allowZeroPolicy)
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

// authorizeEmbyMediaRequest unifies Emby token and stateless dual-ticket
// (b1. blob ticket or t1. asset ticket) authorization for image, subtitle, and
// trickplay BIF routes with zero database round trips on ticket paths.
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
	if a.mediaPlane == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "media service unavailable")
		return embyMediaAuthResult{}, false
	}

	if opts.AllowBlobTicket && strings.HasPrefix(ticketTok, "b1.") {
		q := r.URL.Query()
		suppliedBlobKey := firstNonEmpty(queryParam(q, "tag"), queryParam(q, "blob"))
		if suppliedBlobKey == "" {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired ticket")
			return embyMediaAuthResult{}, false
		}
		// Verify object-bound b1 HMAC + lock-free revocation cache BEFORE any catalog lookup.
		access, ok := a.authorizeBlobTicketStateless(w, r, suppliedBlobKey, opts.AllowZeroPolicy)
		if !ok {
			return embyMediaAuthResult{}, false
		}
		return embyMediaAuthResult{
			Access:          access,
			ViaTicket:       true,
			SuppliedBlobKey: suppliedBlobKey,
		}, true
	}

	// Verify path-scoped t1 HMAC + lock-free revocation cache BEFORE any catalog lookup.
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
	access, ok := a.verifyTicketClaimsStateless(w, r, claims, opts.AllowZeroPolicy)
	if !ok {
		return embyMediaAuthResult{}, false
	}
	return embyMediaAuthResult{
		Access:        access,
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
	targetID, err := ParseFlexibleID(rawUserID)
	if err != nil {
		return 0, catalog.UserAccess{}, http.StatusBadRequest, "invalid userId"
	}
	if targetID == principal.User.ID {
		return targetID, principal.User.CatalogAccess(), 0, ""
	}
	if !principal.User.IsAdmin() {
		return 0, catalog.UserAccess{}, http.StatusForbidden, "cannot access another user's resources"
	}
	if a.identity == nil {
		return 0, catalog.UserAccess{}, http.StatusServiceUnavailable, "identity service unavailable"
	}
	targetUser, err := a.identity.GetUser(ctx, targetID)
	if err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			return 0, catalog.UserAccess{}, http.StatusNotFound, "user not found"
		}
		return 0, catalog.UserAccess{}, http.StatusInternalServerError, "failed to load target user"
	}
	return targetID, targetUser.CatalogAccess(), 0, ""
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
