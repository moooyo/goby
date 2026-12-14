package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
)

const (
	// DefaultSessionTTL is used when Authenticate is called with ttl <= 0.
	DefaultSessionTTL = 30 * 24 * time.Hour

	// DefaultRevocationTTL exceeds ticket.MaxTTL so every active in-flight media
	// capability ticket is covered until natural expiration.
	DefaultRevocationTTL = ticket.MaxTTL + time.Minute

	// DefaultTokenCacheTTL bounds how long a resolved session may remain in the
	// in-memory tokenCache before mandatory revalidation against the authoritative
	// repository. It MUST remain strictly shorter than DefaultRevocationTTL so a
	// peer node can never resurrect a revoked or disabled session after a
	// revocation entry expires.
	DefaultTokenCacheTTL = 5 * time.Minute

	// DefaultRevocationPruneInterval is the default period between background
	// sweeps that purge expired revocation entries from memory and storage.
	DefaultRevocationPruneInterval = 15 * time.Minute

	// DefaultRevocationMaxStaleness is the fail-closed freshness fuse threshold
	// applied when StartPruneLoop runs against a real PostgreSQL repository.
	// If periodic reconciliation fails for longer than this window, RevocationCache
	// fails closed instead of accepting potentially revoked tickets.
	DefaultRevocationMaxStaleness = 2 * time.Minute

	// DefaultTouchFlushInterval is the default period between background batch
	// flushes of coalesced session last_seen_at touches.
	DefaultTouchFlushInterval = 15 * time.Second

	// DefaultProtocol is stored on auth_sessions when no protocol is specified.
	DefaultProtocol = "native"

	sessionTokenBytes    = 32
	touchSessionInterval = time.Minute
	maxPendingTouches    = 65536
	tokenFlightTimeout   = 15 * time.Second
)

type tokenFlightResult struct {
	principal Principal
}

// Repository defines persistence operations for users, normalized library grants,
// authentication sessions, and durable revocations.
type Repository interface {
	CreateUser(ctx context.Context, user User) (User, error)
	GetUser(ctx context.Context, userID int64) (User, error)
	GetUserByUsername(ctx context.Context, username string) (User, error)
	ListUsers(ctx context.Context) ([]User, error)
	ListUserAuthStates(ctx context.Context) ([]UserAuthState, error)
	UpdateUserPolicy(ctx context.Context, userID int64, update PolicyUpdate, now time.Time) (User, error)
	UpdateUserUIPrefs(ctx context.Context, userID int64, uiPrefs map[string]any, now time.Time) (User, error)
	SetLibraryGrants(ctx context.Context, userID int64, libraryIDs []int64, now time.Time) (User, error)
	UpdatePasswordHash(ctx context.Context, userID int64, passwordHash string, now time.Time) (UserAuthState, error)
	SetUserDisabled(ctx context.Context, userID int64, disabled bool, now time.Time) (UserAuthState, error)
	DeleteUser(ctx context.Context, userID int64, now time.Time) (UserAuthState, error)

	CreateSession(ctx context.Context, session Session, tokenHash []byte) (Session, error)
	GetSessionByTokenHash(ctx context.Context, tokenHash []byte) (Session, User, error)
	ListUserSessions(ctx context.Context, userID int64, now time.Time) ([]Session, error)
	CountActiveSessions(ctx context.Context, userID int64, now time.Time) (int, error)
	TouchSession(ctx context.Context, sessionID int64, seenAt time.Time) error
	RevokeSession(ctx context.Context, sessionID int64, revokedAt time.Time) error

	RecordRevocation(ctx context.Context, entry RevocationEntry) error
	DeleteUserRevocations(ctx context.Context, userID int64) error
	ListActiveRevocations(ctx context.Context, now time.Time) ([]RevocationEntry, error)
	PruneRevocations(ctx context.Context, now time.Time) (int64, error)
}

// SessionPruner is an optional extension implemented by repositories that
// prune expired auth_sessions rows in bounded batches.
type SessionPruner interface {
	PruneExpiredSessions(ctx context.Context, now time.Time) (int64, error)
}

// SessionTouchBatcher is an optional extension implemented by repositories that
// persist a coalesced batch of session last_seen_at updates in one round-trip.
type SessionTouchBatcher interface {
	TouchSessionsBatch(ctx context.Context, touches map[int64]time.Time) error
}

const sessionPruneBatchLimit = 1000

// Option customizes a Service instance.
type Option func(*Service)

// WithBcryptCost sets the bcrypt work factor used when hashing new passwords.
func WithBcryptCost(cost int) Option {
	return func(s *Service) {
		if cost >= bcrypt.MinCost && cost <= bcrypt.MaxCost {
			s.bcryptCost = cost
		}
	}
}

// WithRevocationTTL sets how long emitted revocation entries remain active.
func WithRevocationTTL(ttl time.Duration) Option {
	return func(s *Service) {
		if ttl > 0 {
			s.revocationTTL = ttl
		}
	}
}

// WithTokenCacheTTL sets the maximum duration a resolved bearer session may be
// served from the in-memory tokenCache before mandatory repository revalidation.
func WithTokenCacheTTL(ttl time.Duration) Option {
	return func(s *Service) {
		if ttl > 0 {
			s.tokenCacheTTL = ttl
		}
	}
}

// WithClock injects a custom clock function, primarily for deterministic tests.
func WithClock(nowFn func() time.Time) Option {
	return func(s *Service) {
		if nowFn != nil {
			s.now = nowFn
		}
	}
}

// WithRevocationCache injects a pre-constructed RevocationCache.
func WithRevocationCache(cache *RevocationCache) Option {
	return func(s *Service) {
		if cache != nil {
			s.revocations = cache
		}
	}
}

// WithTouchFlushInterval configures how frequently coalesced session touches
// are flushed in the background loop.
func WithTouchFlushInterval(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.touchFlushInterval = d
		}
	}
}

// WithRevocationMaxStaleness configures the fail-closed freshness fuse window
// on the service's RevocationCache.
func WithRevocationMaxStaleness(d time.Duration) Option {
	return func(s *Service) {
		s.revocationMaxStaleness = d
		s.revocationStalenessSet = true
	}
}

// WithRequireAuthGen toggles strict non-zero AuthGen enforcement on the
// service's RevocationCache.
func WithRequireAuthGen(require bool) Option {
	return func(s *Service) {
		s.requireAuthGen = require
	}
}

// Service coordinates protocol-neutral identity management, session auth,
// normalized RBAC policy updates, and cluster-wide revocation broadcasts.
type Service struct {
	repo                   Repository
	bus                    bus.Bus
	revocations            *RevocationCache
	tokens                 *tokenCache
	tokenFlight            *singleflight.Group[[32]byte, tokenFlightResult]
	bcryptCost             int
	revocationTTL          time.Duration
	tokenCacheTTL          time.Duration
	touchFlushInterval     time.Duration
	revocationMaxStaleness time.Duration
	revocationStalenessSet bool
	requireAuthGen         bool
	now                    func() time.Time

	touchMu        sync.Mutex
	pendingTouches map[int64]time.Time

	reconcileMu sync.Mutex

	unsubOnce sync.Once
	unsub     func()

	pruneMu     sync.Mutex
	pruneCancel context.CancelFunc
	pruneWG     sync.WaitGroup
	closed      bool
}

// NewService constructs a Service wired to repo and optional eventBus.
// When eventBus is non-nil, the service's RevocationCache immediately subscribes
// to bus.TopicRevocation. Call Close to detach the subscription.
func NewService(repo Repository, eventBus bus.Bus, opts ...Option) *Service {
	s := &Service{
		repo:               repo,
		bus:                eventBus,
		revocations:        NewRevocationCache(),
		tokens:             newTokenCache(),
		tokenFlight:        singleflight.New[[32]byte, tokenFlightResult](tokenFlightTimeout),
		bcryptCost:         bcrypt.DefaultCost,
		revocationTTL:      DefaultRevocationTTL,
		tokenCacheTTL:      DefaultTokenCacheTTL,
		touchFlushInterval: DefaultTouchFlushInterval,
		now:                func() time.Time { return time.Now().UTC() },
		pendingTouches:     make(map[int64]time.Time),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.revocationStalenessSet {
		s.revocations.SetMaxStaleness(s.revocationMaxStaleness)
	}
	if s.requireAuthGen {
		s.revocations.SetRequireAuthGen(true)
	}
	if s.bus != nil {
		unsubRev := s.revocations.Subscribe(s.bus)
		unsubTokenRefresh := s.bus.Subscribe(bus.TopicRevocation, func(_ context.Context, ev bus.Event) {
			if len(ev.Payload) == 0 || s.tokens == nil {
				return
			}
			var entry RevocationEntry
			if err := json.Unmarshal(ev.Payload, &entry); err != nil {
				return
			}
			if entry.RefreshTokenOnly && entry.TargetID > 0 {
				s.tokens.DeleteUser(entry.TargetID)
			}
		})
		unsubEpoch := s.bus.Subscribe(bus.TopicEpochReset, func(evCtx context.Context, _ bus.Event) {
			if evCtx == nil {
				evCtx = context.Background()
			}
			warmCtx, cancel := context.WithTimeout(evCtx, 10*time.Second)
			defer cancel()
			_ = s.WarmRevocationsFull(warmCtx)
		})
		s.unsub = func() {
			unsubRev()
			unsubTokenRefresh()
			unsubEpoch()
		}
	}
	return s
}

// Close detaches any event-bus subscriptions, stops background loops owned by
// the service, and flushes any pending coalesced session touches.
func (s *Service) Close() error {
	s.pruneMu.Lock()
	s.closed = true
	cancel := s.pruneCancel
	s.pruneCancel = nil
	s.pruneMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.pruneWG.Wait()

	flushCtx, cancelFlush := context.WithTimeout(context.Background(), 5*time.Second)
	_ = s.FlushPendingTouches(flushCtx)
	cancelFlush()

	s.unsubOnce.Do(func() {
		if s.unsub != nil {
			s.unsub()
		}
	})
	return nil
}

// recordTouch coalesces a session last_seen_at update in memory so hot-path
// ResolveToken calls perform zero synchronous database writes.
func (s *Service) recordTouch(sessionID int64, seenAt time.Time) {
	if sessionID <= 0 || s.repo == nil {
		return
	}
	s.touchMu.Lock()
	if prev, ok := s.pendingTouches[sessionID]; ok {
		if seenAt.After(prev) {
			s.pendingTouches[sessionID] = seenAt
		}
	} else if len(s.pendingTouches) < maxPendingTouches {
		s.pendingTouches[sessionID] = seenAt
	}
	s.touchMu.Unlock()
}

// FlushPendingTouches persists all coalesced session last_seen_at updates to
// the repository and returns the number of sessions flushed.
func (s *Service) FlushPendingTouches(ctx context.Context) int {
	if s.repo == nil {
		return 0
	}
	s.touchMu.Lock()
	if len(s.pendingTouches) == 0 {
		s.touchMu.Unlock()
		return 0
	}
	batch := s.pendingTouches
	s.pendingTouches = make(map[int64]time.Time)
	s.touchMu.Unlock()

	if batcher, ok := s.repo.(SessionTouchBatcher); ok {
		if err := batcher.TouchSessionsBatch(ctx, batch); err == nil {
			return len(batch)
		}
	}
	flushed := 0
	for sid, seenAt := range batch {
		if err := s.repo.TouchSession(ctx, sid, seenAt); err == nil {
			flushed++
		}
	}
	return flushed
}

// PruneExpired purges expired revocation entries from both the in-memory
// RevocationCache and durable repository storage, and prunes expired
// auth_sessions rows in bounded batches when supported by the repository.
func (s *Service) PruneExpired(ctx context.Context) (memPruned int, dbPruned int64, err error) {
	now := s.now().UTC()
	memPruned = s.revocations.PruneExpired(now)
	if s.repo == nil {
		return memPruned, 0, nil
	}
	revPruned, revErr := s.repo.PruneRevocations(ctx, now)
	dbPruned += revPruned
	var sessErr error
	if sp, ok := s.repo.(SessionPruner); ok {
		var sessPruned int64
		sessPruned, sessErr = sp.PruneExpiredSessions(ctx, now)
		dbPruned += sessPruned
	}
	return memPruned, dbPruned, errors.Join(revErr, sessErr)
}

// StartPruneLoop runs periodic PruneExpired sweeps and async coalesced
// TouchSession batch flushes until ctx is canceled or Close is called.
// Calling StartPruneLoop multiple times is idempotent.
func (s *Service) StartPruneLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultRevocationPruneInterval
	}
	touchInterval := s.touchFlushInterval
	if touchInterval <= 0 {
		touchInterval = DefaultTouchFlushInterval
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.pruneMu.Lock()
	if s.closed || s.pruneCancel != nil {
		s.pruneMu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	s.pruneCancel = cancel
	s.pruneWG.Add(2)
	s.pruneMu.Unlock()

	// Enable the fail-closed freshness fuse automatically when running against
	// a real PostgreSQL repository unless explicitly overridden via options.
	if s.revocationStalenessSet {
		s.revocations.SetMaxStaleness(s.revocationMaxStaleness)
	} else if _, isPG := s.repo.(*PGRepository); isPG {
		s.revocations.SetMaxStaleness(DefaultRevocationMaxStaleness)
	}

	const (
		// defaultRevocationReconcileInterval is the safety-net interval at which
		// each node reconciles RevocationCache against authoritative storage in case
		// a cluster bus event was dropped during transient backpressure or partition.
		defaultRevocationReconcileInterval = 30 * time.Second
		// defaultFullReconcileEvery periodically runs a full authoritative scan
		// (every 30 ticks = 15m) as a backstop against out-of-band SQL edits or
		// backup restores that bypassed auth_state_txid updates.
		defaultFullReconcileEvery = 30
		reconcileTimeout          = 5 * time.Second
	)

	// A saturated background pool must not delay the periodic freshness check.
	go func() {
		defer s.pruneWG.Done()
		sweep := time.NewTimer(interval)
		defer sweep.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-sweep.C:
				job, done := context.WithTimeout(loopCtx, 5*time.Second)
				_, removed, err := s.PruneExpired(job)
				done()
				delay := interval
				if err == nil && removed >= sessionPruneBatchLimit {
					delay = min(time.Second, interval)
				}
				sweep.Reset(delay)
			}
		}
	}()
	go func() {
		defer s.pruneWG.Done()
		touchTicker := time.NewTicker(touchInterval)
		defer touchTicker.Stop()
		reconcileTicker := time.NewTicker(defaultRevocationReconcileInterval)
		defer reconcileTicker.Stop()
		reconcileTicks := 0
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-touchTicker.C:
				_ = s.FlushPendingTouches(loopCtx)
			case <-reconcileTicker.C:
				reconcileTicks++
				rctx, rcancel := context.WithTimeout(loopCtx, reconcileTimeout)
				if reconcileTicks >= defaultFullReconcileEvery {
					if err := s.WarmRevocationsFull(rctx); err == nil {
						reconcileTicks = 0
					}
				} else {
					_ = s.WarmRevocations(rctx)
				}
				rcancel()
			}
		}
	}()
}

// RevocationCache returns the in-memory revocation table checked on hot media
// capability ticket verification.
func (s *Service) RevocationCache() *RevocationCache {
	return s.revocations
}

type authStateReconciler interface {
	reconcileStates(ctx context.Context, cache *RevocationCache, full bool) (nextWatermark uint64, hasWatermark bool, err error)
}

// WarmRevocations loads both authoritative monotonic UserAuthState snapshots
// (users.auth_gen, disabled, policy_version) and active TTL-bounded session
// revocations into memory. Once an initial full pass succeeds, supporting
// repositories reconcile subsequent passes incrementally behind the MVCC
// snapshot xmin fence while preserving monotonic merges and automatic fallback
// to full recovery on XID regression.
func (s *Service) WarmRevocations(ctx context.Context) error {
	return s.warmRevocations(ctx, false)
}

// WarmRevocationsFull resets any incremental reconciliation watermark and
// performs a full authoritative reconciliation of UserAuthState snapshots and
// active TTL-bounded revocations (used on TopicEpochReset and explicit recovery).
func (s *Service) WarmRevocationsFull(ctx context.Context) error {
	return s.warmRevocations(ctx, true)
}

func (s *Service) warmRevocations(ctx context.Context, full bool) error {
	if s.repo == nil {
		return nil
	}
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()

	if full {
		// Clear the incremental watermark up front so an interrupted recovery
		// pass cannot leave a stale watermark in place for the next tick.
		s.revocations.resetReconcileCursor()
	}

	var (
		nextWatermark uint64
		hasWatermark  bool
	)
	if repo, ok := s.repo.(authStateReconciler); ok {
		var err error
		nextWatermark, hasWatermark, err = repo.reconcileStates(ctx, s.revocations, full)
		if err != nil {
			return err
		}
	} else {
		states, err := s.repo.ListUserAuthStates(ctx)
		if err != nil {
			return err
		}
		s.revocations.LoadUserAuthStates(states)
	}

	entries, err := s.repo.ListActiveRevocations(ctx, s.now().UTC())
	if err != nil {
		return err
	}
	s.revocations.LoadSnapshot(entries)
	if hasWatermark {
		s.revocations.setReconcileCursor(nextWatermark)
	}
	s.revocations.MarkReconciled(s.now().UTC())
	return nil
}

// CreateUser validates input, hashes the password with bcrypt, and persists the
// new user together with any explicit library grants.
func (s *Service) CreateUser(ctx context.Context, input CreateUserInput) (User, error) {
	username := strings.TrimSpace(input.Username)
	if username == "" {
		return User{}, fmt.Errorf("identity: username must not be empty")
	}
	if input.Password == "" {
		return User{}, fmt.Errorf("identity: password must not be empty")
	}
	role := input.Role
	if role == "" {
		role = RoleUser
	}
	if !role.Valid() {
		return User{}, fmt.Errorf("identity: invalid role %q", role)
	}
	if input.MaxBitrateBPS < 0 {
		return User{}, fmt.Errorf("identity: max_bitrate_bps must be >= 0")
	}
	if input.MaxActiveSessions < 0 {
		return User{}, fmt.Errorf("identity: max_active_sessions must be >= 0")
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(input.Password), s.bcryptCost)
	if err != nil {
		return User{}, fmt.Errorf("identity: hash password: %w", err)
	}

	allowTranscode := true
	if input.AllowTranscode != nil {
		allowTranscode = *input.AllowTranscode
	}

	now := s.now().UTC()
	u := User{
		Username:          username,
		PasswordHash:      string(hash),
		Role:              role,
		Disabled:          input.Disabled,
		MaxParentalRating: cloneInt16Ptr(input.MaxParentalRating),
		BlockedTags:       normalizeTags(input.BlockedTags),
		MaxBitrateBPS:     input.MaxBitrateBPS,
		MaxActiveSessions: input.MaxActiveSessions,
		AllowTranscode:    allowTranscode,
		AllowDownload:     input.AllowDownload,
		UIPrefs:           cloneMapOrEmpty(input.UIPrefs),
		PolicyVersion:     1,
		AuthGen:           1,
		AllowedLibraries:  normalizeLibraryIDs(input.AllowedLibraries),
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	return s.repo.CreateUser(ctx, u)
}

// GetUser fetches a single user and its normalized library grants by ID.
func (s *Service) GetUser(ctx context.Context, userID int64) (User, error) {
	if userID <= 0 {
		return User{}, ErrNotFound
	}
	return s.repo.GetUser(ctx, userID)
}

// GetUserByUsername fetches a single user and its normalized library grants by username.
func (s *Service) GetUserByUsername(ctx context.Context, username string) (User, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return User{}, ErrNotFound
	}
	return s.repo.GetUserByUsername(ctx, username)
}

// ListUsers returns all users ordered by ID ascending.
func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	return s.repo.ListUsers(ctx)
}

// UpdateUserPolicy updates normalized RBAC/playback policy attributes, atomically
// increments policy_version and auth_gen, and broadcasts the monotonic
// UserAuthState over bus.TopicRevocation so peer nodes invalidate stale tickets immediately.
func (s *Service) UpdateUserPolicy(ctx context.Context, userID int64, update PolicyUpdate) (User, error) {
	if userID <= 0 {
		return User{}, ErrNotFound
	}
	if err := validatePolicyUpdate(update); err != nil {
		return User{}, err
	}

	now := s.now().UTC()
	updated, err := s.repo.UpdateUserPolicy(ctx, userID, update, now)
	if err != nil {
		return User{}, err
	}

	if err := s.broadcastUserAuthState(ctx, RevocationPolicy, updated.AuthState()); err != nil {
		return updated, err
	}
	return updated, nil
}

// SetLibraryGrants replaces userID's normalized library grants, atomically
// increments auth_gen and policy_version, and broadcasts the monotonic
// UserAuthState over bus.TopicRevocation so prior tickets are invalidated immediately.
func (s *Service) SetLibraryGrants(ctx context.Context, userID int64, libraryIDs []int64) (User, error) {
	if userID <= 0 {
		return User{}, ErrNotFound
	}
	now := s.now().UTC()
	updated, err := s.repo.SetLibraryGrants(ctx, userID, libraryIDs, now)
	if err != nil {
		return User{}, err
	}
	if err := s.broadcastUserAuthState(ctx, RevocationPolicy, updated.AuthState()); err != nil {
		return updated, err
	}
	return updated, nil
}

// DisableUser disables the user account, atomically increments auth_gen, and
// broadcasts the monotonic UserAuthState (Disabled=true) over bus.TopicRevocation.
func (s *Service) DisableUser(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return ErrNotFound
	}
	now := s.now().UTC()
	st, err := s.repo.SetUserDisabled(ctx, userID, true, now)
	if err != nil {
		return err
	}
	return s.broadcastUserAuthState(ctx, RevocationUser, st)
}

// EnableUser re-enables a previously disabled user account, atomically increments
// auth_gen so all pre-enable tickets remain revoked while new tickets minted at
// the higher auth_gen are immediately accepted across all peers and restarts,
// clears any explicit user-scoped revocation rows, and broadcasts UserAuthState.
func (s *Service) EnableUser(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return ErrNotFound
	}
	now := s.now().UTC()
	st, err := s.repo.SetUserDisabled(ctx, userID, false, now)
	if err != nil {
		return err
	}
	if err := s.repo.DeleteUserRevocations(ctx, userID); err != nil {
		return err
	}
	s.revocations.ClearUser(userID)
	return s.broadcastUserAuthState(ctx, RevocationUser, st)
}

// DeleteUser removes the user account, invalidates all existing tickets and
// sessions via an incremented disabled UserAuthState broadcast plus a durable
// user-scoped revocation entry (covering cold restarts while tickets remain
// within TTL), and returns ErrNotFound if userID does not exist.
func (s *Service) DeleteUser(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return ErrNotFound
	}
	now := s.now().UTC()
	st, err := s.repo.DeleteUser(ctx, userID, now)
	if err != nil {
		return err
	}
	entry := RevocationEntry{
		Scope:     RevocationUser,
		TargetID:  userID,
		ExpiresAt: now.Add(s.revocationTTL),
	}
	if err := s.repo.RecordRevocation(ctx, entry); err != nil {
		return err
	}
	return s.broadcastUserAuthState(ctx, RevocationUser, st)
}

// ResetPassword hashes newPassword with bcrypt, updates users.password_hash
// while incrementing auth_gen, broadcasts the updated UserAuthState, and revokes
// all active sessions for userID across the cluster for security.
func (s *Service) ResetPassword(ctx context.Context, userID int64, newPassword string) error {
	if userID <= 0 {
		return ErrNotFound
	}
	if newPassword == "" {
		return fmt.Errorf("identity: password must not be empty")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), s.bcryptCost)
	if err != nil {
		return fmt.Errorf("identity: hash password: %w", err)
	}
	now := s.now().UTC()
	st, err := s.repo.UpdatePasswordHash(ctx, userID, string(hash), now)
	if err != nil {
		return err
	}
	if err := s.broadcastUserAuthState(ctx, RevocationUser, st); err != nil {
		return err
	}
	sessions, err := s.repo.ListUserSessions(ctx, userID, now)
	if err != nil {
		return err
	}
	for _, sess := range sessions {
		if err := s.RevokeSession(ctx, sess.ID); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}

// ListUserSessions returns all non-revoked, unexpired sessions for userID.
func (s *Service) ListUserSessions(ctx context.Context, userID int64) ([]Session, error) {
	if userID <= 0 {
		return nil, ErrNotFound
	}
	if _, err := s.repo.GetUser(ctx, userID); err != nil {
		return nil, err
	}
	return s.repo.ListUserSessions(ctx, userID, s.now().UTC())
}

// ChangeOwnPassword verifies currentPassword against the user's stored bcrypt
// hash before updating to newPassword, incrementing auth_gen, and revoking all
// prior sessions for security.
func (s *Service) ChangeOwnPassword(ctx context.Context, userID int64, currentPassword, newPassword string) error {
	if userID <= 0 {
		return ErrNotFound
	}
	if currentPassword == "" {
		return ErrUnauthorized
	}
	if len(newPassword) < 8 {
		return fmt.Errorf("identity: new password must be at least 8 characters")
	}
	user, err := s.repo.GetUser(ctx, userID)
	if err != nil {
		return err
	}
	if user.Disabled {
		return ErrDisabled
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(currentPassword)); err != nil {
		return ErrUnauthorized
	}
	return s.ResetPassword(ctx, userID, newPassword)
}

// RevokeOwnSession revokes sessionID only if it currently belongs to userID.
func (s *Service) RevokeOwnSession(ctx context.Context, userID, sessionID int64) error {
	if userID <= 0 || sessionID <= 0 {
		return ErrNotFound
	}
	sessions, err := s.ListUserSessions(ctx, userID)
	if err != nil {
		return err
	}
	owned := false
	for _, sess := range sessions {
		if sess.ID == sessionID {
			owned = true
			break
		}
	}
	if !owned {
		return ErrNotFound
	}
	return s.RevokeSession(ctx, sessionID)
}

const (
	maxUIPrefsKeys  = 64
	maxUIPrefsBytes = 16 << 10 // 16 KiB
)

// UpdateOwnPreferences merges user-facing playback and subtitle preferences
// into users.ui_prefs with strict size bounds and invalidates cached session
// token views locally and across peers without bumping auth_gen, bumping
// policy_version, or revoking active media capability tickets.
func (s *Service) UpdateOwnPreferences(ctx context.Context, userID int64, patch map[string]any) (User, error) {
	if userID <= 0 {
		return User{}, ErrNotFound
	}
	user, err := s.repo.GetUser(ctx, userID)
	if err != nil {
		return User{}, err
	}
	if user.Disabled {
		return User{}, ErrDisabled
	}

	merged := cloneMapOrEmpty(user.UIPrefs)
	for k, v := range patch {
		key := strings.TrimSpace(k)
		if key == "" || len(key) > 64 {
			continue
		}
		if v == nil {
			delete(merged, key)
			continue
		}
		merged[key] = v
	}
	if len(merged) > maxUIPrefsKeys {
		return User{}, fmt.Errorf("identity: ui_prefs exceeds maximum key count (%d)", maxUIPrefsKeys)
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return User{}, fmt.Errorf("identity: marshal ui_prefs: %w", err)
	}
	if len(encoded) > maxUIPrefsBytes {
		return User{}, fmt.Errorf("identity: ui_prefs exceeds maximum size (%d bytes)", maxUIPrefsBytes)
	}

	now := s.now().UTC()
	updated, err := s.repo.UpdateUserUIPrefs(ctx, userID, merged, now)
	if err != nil {
		return User{}, err
	}
	if s.tokens != nil {
		s.tokens.DeleteUser(userID)
	}
	if s.bus != nil {
		entry := RevocationEntry{
			Scope:            RevocationUser,
			TargetID:         userID,
			RefreshTokenOnly: true,
		}
		if err := s.bus.Publish(ctx, bus.TopicRevocation, entry); err != nil {
			return updated, fmt.Errorf("identity: broadcast preference refresh: %w", err)
		}
	}
	return updated, nil
}

// Authenticate verifies username and password via bcrypt, enforces the disabled
// account policy, creates an auth_sessions row storing only the SHA-256 hash of
// the bearer token, and returns the raw token and Principal.
// Note: MaxActiveSessions governs concurrent live playback streams and is
// enforced at playback start across Native, Emby, and Plex rather than blocking
// long-lived login tokens.
func (s *Service) Authenticate(
	ctx context.Context,
	username, password, clientName, deviceID, protocol string,
	ttl time.Duration,
) (string, Principal, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return "", Principal{}, ErrUnauthorized
	}

	user, err := s.repo.GetUserByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// Run a dummy bcrypt verification at the service's configured cost so
			// missing-user logins match real-user password verification latency and
			// do not expose a username enumeration timing oracle.
			_ = bcrypt.CompareHashAndPassword(dummyBcryptHashForCost(s.bcryptCost), []byte(password))
			return "", Principal{}, ErrUnauthorized
		}
		return "", Principal{}, err
	}

	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)); err != nil {
		return "", Principal{}, ErrUnauthorized
	}
	if user.Disabled {
		return "", Principal{}, ErrDisabled
	}

	now := s.now().UTC()

	rawToken, tokenHash, err := generateSessionToken()
	if err != nil {
		return "", Principal{}, fmt.Errorf("identity: generate token: %w", err)
	}
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	protocol = strings.TrimSpace(protocol)
	if protocol == "" {
		protocol = DefaultProtocol
	}

	sess, err := s.repo.CreateSession(ctx, Session{
		UserID:     user.ID,
		ClientName: clientName,
		DeviceID:   deviceID,
		Protocol:   protocol,
		ExpiresAt:  now.Add(ttl),
		LastSeenAt: now,
		CreatedAt:  now,
	}, tokenHash)
	if err != nil {
		return "", Principal{}, err
	}

	return rawToken, Principal{
		User:       user,
		SessionID:  sess.ID,
		Protocol:   sess.Protocol,
		DeviceID:   sess.DeviceID,
		ClientName: sess.ClientName,
	}, nil
}

// ResolveToken hashes rawToken with SHA-256 and resolves the active Principal,
// using a bounded sharded in-memory session cache strictly gated by
// RevocationCache (user/session/policy) with singleflight deduplication on cold
// misses so hot API requests avoid per-request PostgreSQL lookups and stampedes.
func (s *Service) ResolveToken(ctx context.Context, rawToken string) (Principal, error) {
	if rawToken == "" {
		return Principal{}, ErrUnauthorized
	}
	sum := sha256.Sum256([]byte(rawToken))
	now := s.now().UTC()

	if p, ok := s.resolveTokenFromCache(sum, now); ok {
		return p, nil
	}

	if s.tokenFlight != nil {
		res, err, shared := s.tokenFlight.DoShared(ctx, sum, func(flightCtx context.Context) (tokenFlightResult, error) {
			flightNow := s.now().UTC()
			if p, ok := s.resolveTokenFromCache(sum, flightNow); ok {
				return tokenFlightResult{principal: p}, nil
			}
			p, err := s.resolveTokenFromRepo(flightCtx, sum, flightNow)
			if err != nil {
				return tokenFlightResult{}, err
			}
			return tokenFlightResult{principal: p}, nil
		})
		if err != nil {
			return Principal{}, err
		}
		p := res.principal
		if shared {
			p.User = p.User.Clone()
		}
		return p, nil
	}

	return s.resolveTokenFromRepo(ctx, sum, now)
}

func (s *Service) resolveTokenFromCache(sum [32]byte, now time.Time) (Principal, bool) {
	if s.tokens == nil {
		return Principal{}, false
	}
	entry, ok := s.tokens.get(sum)
	if !ok {
		return Principal{}, false
	}
	p := entry.principal
	revoked := s.revocations.IsTicketRevoked(ticket.Claims{
		UserID:        p.User.ID,
		SessionID:     p.SessionID,
		AuthGen:       p.User.AuthGen,
		PolicyVersion: p.User.PolicyVersion,
	}, now)
	if !revoked && entry.cachedUntil.After(now) && entry.expiresAt.After(now) {
		if now.Sub(entry.lastSeenAt) >= touchSessionInterval {
			s.recordTouch(p.SessionID, now)
			entry.lastSeenAt = now
			// Preserve entry.cachedUntil so TouchSession never extends
			// the mandatory repository revalidation deadline.
			s.tokens.put(sum, entry)
		}
		return Principal{
			User:       p.User.Clone(),
			SessionID:  p.SessionID,
			Protocol:   p.Protocol,
			DeviceID:   p.DeviceID,
			ClientName: p.ClientName,
		}, true
	}
	// Stale, expired, or revoked: evict and fall through to authoritative repo.
	s.tokens.delete(sum)
	return Principal{}, false
}

func (s *Service) resolveTokenFromRepo(ctx context.Context, sum [32]byte, now time.Time) (Principal, error) {
	sess, user, err := s.repo.GetSessionByTokenHash(ctx, sum[:])
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Principal{}, ErrUnauthorized
		}
		return Principal{}, err
	}

	if sess.RevokedAt != nil || !sess.ExpiresAt.After(now) {
		return Principal{}, ErrUnauthorized
	}
	if user.Disabled {
		return Principal{}, ErrDisabled
	}

	if now.Sub(sess.LastSeenAt) >= touchSessionInterval {
		s.recordTouch(sess.ID, now)
		sess.LastSeenAt = now
	}

	principal := Principal{
		User:       user,
		SessionID:  sess.ID,
		Protocol:   sess.Protocol,
		DeviceID:   sess.DeviceID,
		ClientName: sess.ClientName,
	}
	if s.tokens != nil && s.tokenCacheTTL > 0 {
		cachedUntil := now.Add(s.tokenCacheTTL)
		if sess.ExpiresAt.Before(cachedUntil) {
			cachedUntil = sess.ExpiresAt
		}
		s.tokens.put(sum, cachedSession{
			principal: Principal{
				User:       user.Clone(),
				SessionID:  sess.ID,
				Protocol:   sess.Protocol,
				DeviceID:   sess.DeviceID,
				ClientName: sess.ClientName,
			},
			expiresAt:   sess.ExpiresAt,
			cachedUntil: cachedUntil,
			lastSeenAt:  sess.LastSeenAt,
		})
	}
	return principal, nil
}

// RevokeSession marks the session revoked in storage, persists a session-scoped
// revocation entry, and broadcasts it over bus.TopicRevocation.
func (s *Service) RevokeSession(ctx context.Context, sessionID int64) error {
	if sessionID <= 0 {
		return ErrNotFound
	}
	now := s.now().UTC()
	if err := s.repo.RevokeSession(ctx, sessionID, now); err != nil {
		return err
	}

	entry := RevocationEntry{
		Scope:     RevocationSession,
		TargetID:  sessionID,
		ExpiresAt: now.Add(s.revocationTTL),
	}
	return s.recordAndBroadcastRevocation(ctx, entry)
}

func (s *Service) broadcastUserAuthState(ctx context.Context, scope RevocationScope, st UserAuthState) error {
	// Apply locally right away so read-your-writes holds even without a bus.
	s.revocations.ApplyUserAuthState(st)
	if s.bus != nil {
		stCopy := st
		entry := RevocationEntry{
			Scope:     scope,
			TargetID:  st.UserID,
			MinEpoch:  st.PolicyVersion,
			AuthState: &stCopy,
		}
		if err := s.bus.Publish(ctx, bus.TopicRevocation, entry); err != nil {
			return fmt.Errorf("identity: broadcast auth state: %w", err)
		}
	}
	return nil
}

func (s *Service) recordAndBroadcastRevocation(ctx context.Context, entry RevocationEntry) error {
	if err := s.repo.RecordRevocation(ctx, entry); err != nil {
		return err
	}
	// Apply locally right away so read-your-writes holds even without a bus.
	s.revocations.Record(entry)
	if s.bus != nil {
		if err := s.bus.Publish(ctx, bus.TopicRevocation, entry); err != nil {
			return fmt.Errorf("identity: broadcast revocation: %w", err)
		}
	}
	return nil
}

var (
	dummyBcryptMu     sync.RWMutex
	dummyBcryptHashes = make(map[int][]byte)
)

func dummyBcryptHashForCost(cost int) []byte {
	if cost < bcrypt.MinCost || cost > bcrypt.MaxCost {
		cost = bcrypt.DefaultCost
	}
	dummyBcryptMu.RLock()
	h, ok := dummyBcryptHashes[cost]
	dummyBcryptMu.RUnlock()
	if ok {
		return h
	}

	generated, err := bcrypt.GenerateFromPassword([]byte("goby-dummy-timing-equalizer-password"), cost)
	if err != nil {
		// Fall back to a valid cost-10 bcrypt hash if generation ever fails.
		generated = []byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy")
	}

	dummyBcryptMu.Lock()
	if existing, exists := dummyBcryptHashes[cost]; exists {
		dummyBcryptMu.Unlock()
		return existing
	}
	dummyBcryptHashes[cost] = generated
	dummyBcryptMu.Unlock()
	return generated
}

func generateSessionToken() (rawToken string, tokenHash []byte, err error) {
	buf := make([]byte, sessionTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", nil, err
	}
	raw := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(raw))
	return raw, sum[:], nil
}

func validatePolicyUpdate(update PolicyUpdate) error {
	if update.Role != nil && !update.Role.Valid() {
		return fmt.Errorf("identity: invalid role %q", *update.Role)
	}
	if update.MaxBitrateBPS != nil && *update.MaxBitrateBPS < 0 {
		return fmt.Errorf("identity: max_bitrate_bps must be >= 0")
	}
	if update.MaxActiveSessions != nil && *update.MaxActiveSessions < 0 {
		return fmt.Errorf("identity: max_active_sessions must be >= 0")
	}
	return nil
}

func applyPolicyUpdate(user *User, update PolicyUpdate) {
	if update.Role != nil {
		user.Role = *update.Role
	}
	if update.ClearMaxParental {
		user.MaxParentalRating = nil
	} else if update.MaxParentalRating != nil {
		v := *update.MaxParentalRating
		user.MaxParentalRating = &v
	}
	if update.BlockedTags != nil {
		user.BlockedTags = normalizeTags(*update.BlockedTags)
	}
	if update.MaxBitrateBPS != nil {
		user.MaxBitrateBPS = *update.MaxBitrateBPS
	}
	if update.MaxActiveSessions != nil {
		user.MaxActiveSessions = *update.MaxActiveSessions
	}
	if update.AllowTranscode != nil {
		user.AllowTranscode = *update.AllowTranscode
	}
	if update.AllowDownload != nil {
		user.AllowDownload = *update.AllowDownload
	}
	if update.UIPrefs != nil {
		user.UIPrefs = cloneMapOrEmpty(update.UIPrefs)
	}
	if update.AllowedLibraries != nil {
		user.AllowedLibraries = normalizeLibraryIDs(*update.AllowedLibraries)
	}
}

func cloneInt16Ptr(p *int16) *int16 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneMapOrEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return cloneMap(m)
}

func normalizeTags(tags []string) []string {
	return pg.NormalizeLowerTags(tags)
}

func normalizeLibraryIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return []int64{}
	}
	cp := slices.Clone(ids)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	out := cp[:0]
	for _, id := range cp {
		if id <= 0 {
			continue
		}
		if len(out) == 0 || out[len(out)-1] != id {
			out = append(out, id)
		}
	}
	return out
}
