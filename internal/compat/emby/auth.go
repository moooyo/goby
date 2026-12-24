package emby

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
)

type principalCtxKey struct{}

type embyAuthContext struct {
	principal identity.Principal
	access    catalog.UserAccess
	hasAccess bool
}

func withPrincipal(ctx context.Context, p identity.Principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, embyAuthContext{principal: p})
}

func withAuthContext(ctx context.Context, p identity.Principal, access catalog.UserAccess) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, embyAuthContext{
		principal: p,
		access:    access,
		hasAccess: true,
	})
}

func principalFromContext(ctx context.Context) (identity.Principal, bool) {
	ac, ok := ctx.Value(principalCtxKey{}).(embyAuthContext)
	return ac.principal, ok
}

func (a *Adapter) principalAndAccess(ctx context.Context) (identity.Principal, catalog.UserAccess, bool) {
	ac, ok := ctx.Value(principalCtxKey{}).(embyAuthContext)
	if !ok {
		return identity.Principal{}, catalog.UserAccess{}, false
	}
	if ac.hasAccess {
		return ac.principal, ac.access, true
	}
	return ac.principal, userAccessFromUser(ac.principal.User), true
}

const (
	userAccessCacheShards        = 16
	userAccessCacheShardCapacity = 256 // 16 * 256 = 4096 total cached entries
)

type cachedUserAccess struct {
	policyVersion int32
	authGen       int64
	access        catalog.UserAccess
}

type userAccessNode struct {
	key        int64
	val        cachedUserAccess
	visited    atomic.Bool
	prev, next *userAccessNode
}

type userAccessShard struct {
	mu      sync.RWMutex
	entries map[int64]*userAccessNode
	head    *userAccessNode // newest insertions
	tail    *userAccessNode // oldest insertions
	hand    *userAccessNode // SIEVE eviction hand (walks tail -> head)
}

func (sh *userAccessShard) pushHeadLocked(node *userAccessNode) {
	node.prev = nil
	node.next = sh.head
	if sh.head != nil {
		sh.head.prev = node
	} else {
		sh.tail = node
	}
	sh.head = node
}

func (sh *userAccessShard) removeLocked(node *userAccessNode) {
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		sh.head = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		sh.tail = node.prev
	}
	node.prev = nil
	node.next = nil
}

func (sh *userAccessShard) evictOneLocked() {
	if sh.tail == nil {
		return
	}
	o := sh.hand
	if o == nil {
		o = sh.tail
	}
	for o.visited.Load() {
		o.visited.Store(false)
		o = o.prev
		if o == nil {
			o = sh.tail
		}
	}
	sh.hand = o.prev
	delete(sh.entries, o.key)
	sh.removeLocked(o)
}

// userAccessCache is a bounded, sharded SIEVE cache mapping user IDs to their
// epoch-tagged catalog.UserAccess snapshots. Steady-state hits require only a
// shared shard RLock and zero map allocations (no global write lock and no
// full-table clear() thundering herds).
type userAccessCache struct {
	shards [userAccessCacheShards]userAccessShard
}

func (c *userAccessCache) init() {
	for i := range c.shards {
		c.shards[i].entries = make(map[int64]*userAccessNode, 16)
	}
}

func (c *userAccessCache) shardFor(userID int64) *userAccessShard {
	h := uint64(userID) * 0x9e3779b97f4a7c15
	return &c.shards[h>>60]
}

func (c *userAccessCache) get(userID int64) (cachedUserAccess, bool) {
	if c == nil || userID <= 0 {
		return cachedUserAccess{}, false
	}
	sh := c.shardFor(userID)
	sh.mu.RLock()
	node, ok := sh.entries[userID]
	if !ok {
		sh.mu.RUnlock()
		return cachedUserAccess{}, false
	}
	val := node.val
	if !node.visited.Load() {
		node.visited.Store(true)
	}
	sh.mu.RUnlock()
	return val, true
}

func (c *userAccessCache) remember(u identity.User) catalog.UserAccess {
	if c == nil || u.ID <= 0 || u.Disabled {
		return u.CatalogAccess()
	}
	sh := c.shardFor(u.ID)
	// Fast path: check (ID, PolicyVersion, AuthGen) under shared shard RLock
	// BEFORE calling u.CatalogAccess() so steady-state auth takes zero map
	// allocations and zero write locks.
	sh.mu.RLock()
	if node, ok := sh.entries[u.ID]; ok && node.val.policyVersion == u.PolicyVersion && node.val.authGen == u.AuthGen {
		access := node.val.access
		if !node.visited.Load() {
			node.visited.Store(true)
		}
		sh.mu.RUnlock()
		return access
	}
	sh.mu.RUnlock()

	entry := cachedUserAccess{
		policyVersion: u.PolicyVersion,
		authGen:       u.AuthGen,
		access:        u.CatalogAccess(),
	}
	sh.mu.Lock()
	if sh.entries == nil {
		sh.entries = make(map[int64]*userAccessNode, 16)
	}
	if node, ok := sh.entries[u.ID]; ok {
		if node.val.policyVersion == entry.policyVersion && node.val.authGen == entry.authGen {
			access := node.val.access
			node.visited.Store(true)
			sh.mu.Unlock()
			return access
		}
		node.val = entry
		node.visited.Store(true)
		sh.mu.Unlock()
		return entry.access
	}
	if len(sh.entries) >= userAccessCacheShardCapacity {
		sh.evictOneLocked()
	}
	node := &userAccessNode{key: u.ID, val: entry}
	sh.pushHeadLocked(node)
	sh.entries[u.ID] = node
	sh.mu.Unlock()
	return entry.access
}

func (c *userAccessCache) delete(userID int64) {
	if c == nil || userID <= 0 {
		return
	}
	sh := c.shardFor(userID)
	sh.mu.Lock()
	if node, ok := sh.entries[userID]; ok {
		if sh.hand == node {
			sh.hand = node.prev
		}
		delete(sh.entries, userID)
		sh.removeLocked(node)
	}
	sh.mu.Unlock()
}

func (a *Adapter) rememberUserAccess(u identity.User) catalog.UserAccess {
	if a == nil {
		return u.CatalogAccess()
	}
	return a.accessCache.remember(u)
}

func (a *Adapter) lookupUserAccess(userID int64, policyVersion int32, authGen int64, allowZeroPolicy bool) (catalog.UserAccess, bool) {
	if a == nil || userID <= 0 {
		return catalog.UserAccess{}, false
	}
	entry, ok := a.accessCache.get(userID)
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

func (a *Adapter) resolveEmbyToken(w http.ResponseWriter, r *http.Request, tok string) (identity.Principal, catalog.UserAccess, bool) {
	if a.identity == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "identity service unavailable")
		return identity.Principal{}, catalog.UserAccess{}, false
	}
	p, err := a.identity.ResolveToken(r.Context(), tok)
	if err != nil {
		if errors.Is(err, identity.ErrDisabled) {
			writeEmbyError(w, http.StatusForbidden, "user account disabled")
		} else {
			writeEmbyError(w, http.StatusUnauthorized, "invalid or expired token")
		}
		return identity.Principal{}, catalog.UserAccess{}, false
	}
	access := a.rememberUserAccess(p.User)
	return p, access, true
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
		p, access, ok := a.resolveEmbyToken(w, r, tok)
		if !ok {
			return
		}
		next(w, r.WithContext(withAuthContext(r.Context(), p, access)))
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
	return a.rememberUserAccess(u), true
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
		_, access, ok := a.resolveEmbyToken(w, r, tok)
		if !ok {
			return embyMediaAuthResult{}, false
		}
		return embyMediaAuthResult{Access: access}, true
	}

	rawQuery := r.URL.RawQuery
	ticketTok := ticket.ExtractQueryParam(rawQuery, ticket.QueryParam)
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
		suppliedBlobKey := firstNonEmpty(rawQueryParamCI(rawQuery, "tag"), rawQueryParamCI(rawQuery, "blob"))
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
	if tok := firstNonEmpty(r.Header.Get("X-Emby-Token"), r.Header.Get("X-Mediabrowser-Token")); tok != "" {
		return tok
	}
	for _, hdrName := range []string{"Authorization", "X-Emby-Authorization"} {
		if raw := strings.TrimSpace(r.Header.Get(hdrName)); raw != "" {
			if parsed := parseMediaBrowserHeader(raw); parsed.Token != "" {
				return parsed.Token
			}
		}
	}
	return extractEmbyTokenFromQuery(r.URL.RawQuery)
}

func unescapeQueryComponent(s string) (string, bool) {
	if strings.IndexByte(s, '%') < 0 && strings.IndexByte(s, '+') < 0 {
		return s, true
	}
	u, err := url.QueryUnescape(s)
	if err != nil {
		return "", false
	}
	return u, true
}

// extractEmbyTokenFromQuery scans rawQuery once without allocating url.Values,
// preserving exact precedence: api_key > ApiKey > X-Emby-Token > X-MediaBrowser-Token
// (with exact-case matches preferred over case-insensitive matches at each tier).
func extractEmbyTokenFromQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	bestRank := 8
	var bestVal string
	rest := rawQuery
	for len(rest) > 0 {
		seg := rest
		if amp := strings.IndexByte(rest, '&'); amp >= 0 {
			seg = rest[:amp]
			rest = rest[amp+1:]
		} else {
			rest = ""
		}
		eq := strings.IndexByte(seg, '=')
		if eq <= 0 {
			continue
		}
		k, ok := unescapeQueryComponent(seg[:eq])
		if !ok {
			continue
		}
		rank := 8
		switch len(k) {
		case 7:
			if k == "api_key" {
				rank = 0
			} else if strings.EqualFold(k, "api_key") {
				rank = 1
			}
		case 6:
			if k == "ApiKey" {
				rank = 2
			} else if strings.EqualFold(k, "ApiKey") {
				rank = 3
			}
		case 12:
			if k == "X-Emby-Token" {
				rank = 4
			} else if strings.EqualFold(k, "X-Emby-Token") {
				rank = 5
			}
		case 20:
			if k == "X-MediaBrowser-Token" {
				rank = 6
			} else if strings.EqualFold(k, "X-MediaBrowser-Token") {
				rank = 7
			}
		}
		if rank >= bestRank {
			continue
		}
		v, ok := unescapeQueryComponent(seg[eq+1:])
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		bestRank = rank
		bestVal = v
		if bestRank == 0 {
			return bestVal
		}
	}
	return bestVal
}

// rawQueryParamCI extracts a single non-empty query parameter case-insensitively
// directly from rawQuery without allocating a url.Values map, preferring an
// exact key match over case-insensitive matches.
func rawQueryParamCI(rawQuery, name string) string {
	if rawQuery == "" || name == "" {
		return ""
	}
	var fallback string
	hasFallback := false
	rest := rawQuery
	for len(rest) > 0 {
		seg := rest
		if amp := strings.IndexByte(rest, '&'); amp >= 0 {
			seg = rest[:amp]
			rest = rest[amp+1:]
		} else {
			rest = ""
		}
		eq := strings.IndexByte(seg, '=')
		if eq <= 0 {
			continue
		}
		k, ok := unescapeQueryComponent(seg[:eq])
		if !ok {
			continue
		}
		if k == name {
			v, ok := unescapeQueryComponent(seg[eq+1:])
			if ok && v != "" {
				return v
			}
			continue
		}
		if !hasFallback && strings.EqualFold(k, name) {
			v, ok := unescapeQueryComponent(seg[eq+1:])
			if ok && v != "" {
				fallback = v
				hasFallback = true
			}
		}
	}
	return fallback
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
	rawQuery := r.URL.RawQuery
	hdrOrQuery := func(cur, name string) string {
		if cur != "" {
			return cur
		}
		return firstNonEmpty(r.Header.Get(name), rawQueryParamCI(rawQuery, name))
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
	return a.resolveUserAccessWithCached(ctx, principal, catalog.UserAccess{}, false, rawUserID)
}

func (a *Adapter) resolveUserAccessWithCached(
	ctx context.Context,
	principal identity.Principal,
	cachedAccess catalog.UserAccess,
	hasCachedAccess bool,
	rawUserID string,
) (int64, catalog.UserAccess, int, string) {
	selfAccess := func() catalog.UserAccess {
		if hasCachedAccess {
			return cachedAccess
		}
		return principal.User.CatalogAccess()
	}
	rawUserID = strings.TrimSpace(rawUserID)
	if rawUserID == "" {
		return principal.User.ID, selfAccess(), 0, ""
	}
	targetID, err := ParseFlexibleID(rawUserID)
	if err != nil {
		return 0, catalog.UserAccess{}, http.StatusBadRequest, "invalid userId"
	}
	if targetID == principal.User.ID {
		return targetID, selfAccess(), 0, ""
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
	return targetID, a.rememberUserAccess(targetUser), 0, ""
}

func pathOrQueryUserID(r *http.Request) string {
	if id := r.PathValue("userId"); id != "" {
		return id
	}
	return rawQueryParamCI(r.URL.RawQuery, "UserId")
}

func pathOrQueryUserIDFrom(r *http.Request, q url.Values) string {
	if id := r.PathValue("userId"); id != "" {
		return id
	}
	return queryParam(q, "UserId")
}

func (a *Adapter) resolveAccess(w http.ResponseWriter, r *http.Request, rawUserID string) (int64, catalog.UserAccess, bool) {
	ac, _ := r.Context().Value(principalCtxKey{}).(embyAuthContext)
	userID, access, status, msg := a.resolveUserAccessWithCached(r.Context(), ac.principal, ac.access, ac.hasAccess, rawUserID)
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
