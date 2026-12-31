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
	"github.com/moooyo/goby/internal/platform/pg"
)

const (
	// DefaultSessionTTL is used when Authenticate is called with ttl <= 0.
	DefaultSessionTTL = 30 * 24 * time.Hour

	// DefaultRevocationTTL exceeds ticket.MaxTTL so every active in-flight media
	// capability ticket is covered until natural expiration.
	DefaultRevocationTTL = ticket.MaxTTL + time.Minute

	// DefaultTokenCacheTTL bounds how long a resolved session remains in the
	// in-process token SIEVE cache before revalidation (evicted synchronously on
	// logout/disable/policy update via RevocationCache).
	DefaultTokenCacheTTL = 15 * time.Minute

	// DefaultRevocationPruneInterval is the default period between background
	// sweeps that purge expired revocation entries from memory and storage.
	DefaultRevocationPruneInterval = 15 * time.Minute

	// DefaultTouchFlushInterval is the default period between background batch
	// flushes of coalesced session last_seen_at touches.
	DefaultTouchFlushInterval = 15 * time.Second

	// DefaultProtocol is stored on auth_sessions when no protocol is specified.
	DefaultProtocol = "native"

	sessionTokenBytes    = 32
	touchSessionInterval = time.Minute
	touchShardCount      = 64
	maxPendingTouches    = 65536
	maxTouchesPerShard   = maxPendingTouches / touchShardCount
	tokenFlightTimeout   = 15 * time.Second
)

type touchShard struct {
	mu      sync.Mutex
	pending map[int64]time.Time
	_pad    [24]byte
}

var errNilRepository = errors.New("identity: nil repository")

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
	UpdatePasswordHash(ctx context.Context, userID int64, passwordHash string, now time.Time) (UserAuthState, []int64, error)
	SetUserDisabled(ctx context.Context, userID int64, disabled bool, now time.Time) (UserAuthState, error)
	DeleteUser(ctx context.Context, userID int64, now time.Time) (UserAuthState, error)

	CreateSession(ctx context.Context, session Session, tokenHash []byte) (Session, error)
	GetSessionByTokenHash(ctx context.Context, tokenHash []byte) (Session, User, error)
	ListUserSessions(ctx context.Context, userID int64, now time.Time) ([]Session, error)
	CountActiveSessions(ctx context.Context, userID int64, now time.Time) (int, error)
	TouchSession(ctx context.Context, sessionID int64, seenAt time.Time) error
	RevokeSession(ctx context.Context, sessionID int64, revokedAt time.Time) (int64, error)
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

// WithRequireAuthGen toggles strict non-zero AuthGen enforcement on the
// service's RevocationCache.
func WithRequireAuthGen(require bool) Option {
	return func(s *Service) {
		s.requireAuthGen = require
	}
}

// Service coordinates protocol-neutral identity management, session auth,
// normalized RBAC policy updates, and in-process revocation tracking.
type Service struct {
	repo               Repository
	revocations        *RevocationCache
	tokens             *tokenCache
	tokenFlight        *singleflight.Group[[32]byte, tokenFlightResult]
	bcryptCost         int
	revocationTTL      time.Duration
	tokenCacheTTL      time.Duration
	touchFlushInterval time.Duration
	requireAuthGen     bool
	now                func() time.Time

	touchShards [touchShardCount]touchShard

	reconcileMu sync.Mutex

	hooksMu         sync.RWMutex
	revocationHooks []func(RevocationEntry)

	pruneMu     sync.Mutex
	pruneCancel context.CancelFunc
	pruneWG     sync.WaitGroup
	closed      bool
}

// NewService constructs a Service wired to repo.
func NewService(repo Repository, opts ...Option) *Service {
	s := &Service{
		repo:               repo,
		revocations:        NewRevocationCache(),
		tokens:             newTokenCache(),
		tokenFlight:        singleflight.New[[32]byte, tokenFlightResult](tokenFlightTimeout),
		bcryptCost:         bcrypt.DefaultCost,
		revocationTTL:      DefaultRevocationTTL,
		tokenCacheTTL:      DefaultTokenCacheTTL,
		touchFlushInterval: DefaultTouchFlushInterval,
		now:                time.Now,
	}
	for i := range s.touchShards {
		s.touchShards[i].pending = make(map[int64]time.Time)
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.requireAuthGen {
		s.revocations.SetRequireAuthGen(true)
	}
	return s
}

// OnRevocation registers a synchronous callback invoked after each committed
// revocation, authorization-state change, or token-cache refresh.
func (s *Service) OnRevocation(fn func(RevocationEntry)) {
	if s == nil || fn == nil {
		return
	}
	s.hooksMu.Lock()
	s.revocationHooks = append(s.revocationHooks, fn)
	s.hooksMu.Unlock()
}

// Close stops background loops owned by the service and flushes any pending
// coalesced session touches.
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

	return nil
}

// recordTouch coalesces a session last_seen_at update in memory across 64
// shards so hot-path ResolveToken calls perform zero synchronous DB writes
// without contending on a single global mutex.
func (s *Service) recordTouch(sessionID int64, seenAt time.Time) {
	if sessionID <= 0 || s.repo == nil {
		return
	}
	sh := &s.touchShards[revocationShardIndex(sessionID)]
	sh.mu.Lock()
	if prev, ok := sh.pending[sessionID]; ok {
		if seenAt.After(prev) {
			sh.pending[sessionID] = seenAt
		}
	} else if len(sh.pending) < maxTouchesPerShard {
		sh.pending[sessionID] = seenAt
	}
	sh.mu.Unlock()
}

// FlushPendingTouches persists all coalesced session last_seen_at updates to
// the repository and returns the number of sessions flushed.
func (s *Service) FlushPendingTouches(ctx context.Context) int {
	if s.repo == nil {
		return 0
	}
	var batch map[int64]time.Time
	for i := range s.touchShards {
		sh := &s.touchShards[i]
		sh.mu.Lock()
		if len(sh.pending) == 0 {
			sh.mu.Unlock()
			continue
		}
		shardBatch := sh.pending
		sh.pending = make(map[int64]time.Time)
		sh.mu.Unlock()
		if batch == nil {
			batch = shardBatch
		} else {
			for sid, ts := range shardBatch {
				batch[sid] = ts
			}
		}
	}
	if len(batch) == 0 {
		return 0
	}

	fallbackCap := 0
	if batcher, ok := s.repo.(SessionTouchBatcher); ok {
		if err := batcher.TouchSessionsBatch(ctx, batch); err == nil {
			return len(batch)
		}
		if ctx.Err() != nil {
			return 0
		}
		// Bound per-row fallback after a batch failure so transient background DB
		// hiccups never fan out into thousands of sequential writes.
		fallbackCap = 64
	}
	flushed := 0
	attempts := 0
	for sid, seenAt := range batch {
		if ctx.Err() != nil || (fallbackCap > 0 && attempts >= fallbackCap) {
			break
		}
		attempts++
		if err := s.repo.TouchSession(ctx, sid, seenAt); err == nil {
			flushed++
		}
	}
	return flushed
}

// PruneExpired purges expired revocation entries from the in-memory
// RevocationCache and prunes expired auth_sessions rows in bounded batches.
func (s *Service) PruneExpired(ctx context.Context) (memPruned int, dbPruned int64, err error) {
	now := s.now().UTC()
	memPruned = s.revocations.PruneExpired(now)
	if s.repo == nil {
		return memPruned, 0, nil
	}
	var sessErr error
	if sp, ok := s.repo.(SessionPruner); ok {
		var sessPruned int64
		sessPruned, sessErr = sp.PruneExpiredSessions(ctx, now)
		dbPruned += sessPruned
	}
	return memPruned, dbPruned, sessErr
}

// StartPruneLoop runs periodic PruneExpired sweeps and async coalesced
// TouchSession batch flushes until ctx is canceled or Close is called.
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
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-touchTicker.C:
				_ = s.FlushPendingTouches(loopCtx)
			}
		}
	}()
}

// RevocationCache returns the in-memory revocation table checked on hot media
// capability ticket verification.
func (s *Service) RevocationCache() *RevocationCache {
	return s.revocations
}

type startupAuthStateLoader interface {
	loadStartupAuthStates(ctx context.Context, visit func([]UserAuthState)) error
}

type startupRevokedSessionLoader interface {
	loadStartupRevokedSessions(ctx context.Context, since time.Time, ttl time.Duration, visit func([]RevocationEntry)) error
}

type startupDeletedUserLoader interface {
	loadStartupDeletedUsers(ctx context.Context, now time.Time, visit func([]RevocationEntry)) error
}

type passwordSessionRotator interface {
	UpdatePasswordAndCreateSession(ctx context.Context, userID int64, callerSessionID int64, expectedAuthGen int64, passwordHash string, session Session, tokenHash []byte, now time.Time) (User, Session, []int64, error)
}

type ownSessionRevoker interface {
	RevokeOwnSession(ctx context.Context, userID int64, callerSessionID int64, targetSessionID int64, now time.Time) error
}

type ownPrefsUpdater interface {
	UpdateOwnUIPrefs(ctx context.Context, userID int64, callerSessionID int64, patch map[string]any, now time.Time) (User, error)
}

type sessionLivenessChecker interface {
	IsSessionActive(ctx context.Context, userID int64, sessionID int64, now time.Time) (bool, error)
}

// WarmRevocations loads exceptional UserAuthState snapshots and recently
// revoked sessions into the in-memory RevocationCache at startup.
func (s *Service) WarmRevocations(ctx context.Context) error {
	return s.warmRevocations(ctx)
}

// WarmRevocationsFull reloads exceptional UserAuthState snapshots and recently
// revoked sessions into memory.
func (s *Service) WarmRevocationsFull(ctx context.Context) error {
	return s.warmRevocations(ctx)
}

func (s *Service) warmRevocations(ctx context.Context) error {
	if s.repo == nil {
		return nil
	}
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()

	disabledIDs := make(map[int64]struct{})
	loadBatch := func(states []UserAuthState) {
		for _, st := range states {
			if st.Disabled && st.UserID > 0 {
				disabledIDs[st.UserID] = struct{}{}
			}
		}
		s.revocations.LoadUserAuthStates(states)
	}
	if loader, ok := s.repo.(startupAuthStateLoader); ok {
		if err := loader.loadStartupAuthStates(ctx, loadBatch); err != nil {
			return err
		}
	} else {
		states, err := s.repo.ListUserAuthStates(ctx)
		if err != nil {
			return err
		}
		loadBatch(states)
	}
	if delLoader, ok := s.repo.(startupDeletedUserLoader); ok {
		now := s.now().UTC()
		if err := delLoader.loadStartupDeletedUsers(ctx, now, func(entries []RevocationEntry) {
			for _, e := range entries {
				if e.TargetID > 0 {
					disabledIDs[e.TargetID] = struct{}{}
				}
			}
			s.revocations.LoadSnapshot(entries)
		}); err != nil {
			return err
		}
	}
	s.revocations.ReconcileExplicitUsers(disabledIDs)

	if sessLoader, ok := s.repo.(startupRevokedSessionLoader); ok {
		ttl := s.revocationTTL
		if ttl <= 0 {
			ttl = DefaultRevocationTTL
		}
		since := s.now().UTC().Add(-ttl)
		if err := sessLoader.loadStartupRevokedSessions(ctx, since, ttl, s.revocations.LoadSnapshot); err != nil {
			return err
		}
	}
	return nil
}

// CreateUser validates input, hashes the password with bcrypt, and persists the
// new user together with any explicit library grants.
func (s *Service) CreateUser(ctx context.Context, input CreateUserInput) (User, error) {
	if s == nil || s.repo == nil {
		return User{}, errNilRepository
	}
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
	if s == nil || s.repo == nil {
		return User{}, errNilRepository
	}
	if userID <= 0 {
		return User{}, ErrNotFound
	}
	return s.repo.GetUser(ctx, userID)
}

// GetUserByUsername fetches a single user and its normalized library grants by username.
func (s *Service) GetUserByUsername(ctx context.Context, username string) (User, error) {
	if s == nil || s.repo == nil {
		return User{}, errNilRepository
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return User{}, ErrNotFound
	}
	return s.repo.GetUserByUsername(ctx, username)
}

// ListUsers returns all users ordered by ID ascending.
func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	if s == nil || s.repo == nil {
		return nil, errNilRepository
	}
	return s.repo.ListUsers(ctx)
}

// UpdateUserPolicy updates normalized RBAC/playback policy attributes, atomically
// increments policy_version and auth_gen, and applies the monotonic UserAuthState
// immediately so stale tickets are invalidated.
func (s *Service) UpdateUserPolicy(ctx context.Context, userID int64, update PolicyUpdate) (User, error) {
	if s == nil || s.repo == nil {
		return User{}, errNilRepository
	}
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

	s.broadcastUserAuthState(RevocationPolicy, updated.AuthState())
	return updated, nil
}

// SetLibraryGrants replaces userID's normalized library grants, atomically
// increments auth_gen and policy_version, and applies the monotonic UserAuthState
// immediately so prior tickets are invalidated.
func (s *Service) SetLibraryGrants(ctx context.Context, userID int64, libraryIDs []int64) (User, error) {
	if s == nil || s.repo == nil {
		return User{}, errNilRepository
	}
	if userID <= 0 {
		return User{}, ErrNotFound
	}
	now := s.now().UTC()
	updated, err := s.repo.SetLibraryGrants(ctx, userID, libraryIDs, now)
	if err != nil {
		return User{}, err
	}
	s.broadcastUserAuthState(RevocationPolicy, updated.AuthState())
	return updated, nil
}

// DisableUser disables the user account, atomically increments auth_gen, and
// applies the monotonic UserAuthState (Disabled=true).
func (s *Service) DisableUser(ctx context.Context, userID int64) error {
	if s == nil || s.repo == nil {
		return errNilRepository
	}
	if userID <= 0 {
		return ErrNotFound
	}
	now := s.now().UTC()
	st, err := s.repo.SetUserDisabled(ctx, userID, true, now)
	if err != nil {
		return err
	}
	s.broadcastUserAuthState(RevocationUser, st)
	return nil
}

// EnableUser re-enables a previously disabled user account, atomically increments
// auth_gen so all pre-enable tickets remain revoked while new tickets minted at
// the higher auth_gen are immediately accepted, clears any explicit user-scoped
// revocation rows, and applies UserAuthState.
func (s *Service) EnableUser(ctx context.Context, userID int64) error {
	if s == nil || s.repo == nil {
		return errNilRepository
	}
	if userID <= 0 {
		return ErrNotFound
	}
	now := s.now().UTC()
	st, err := s.repo.SetUserDisabled(ctx, userID, false, now)
	if err != nil {
		return err
	}
	s.revocations.ClearUser(userID)
	s.broadcastUserAuthState(RevocationUser, st)
	return nil
}

// DeleteUser removes the user account, invalidates all existing tickets and
// sessions in memory, and returns ErrNotFound if userID does not exist.
func (s *Service) DeleteUser(ctx context.Context, userID int64) error {
	if s == nil || s.repo == nil {
		return errNilRepository
	}
	if userID <= 0 {
		return ErrNotFound
	}
	now := s.now().UTC()
	st, err := s.repo.DeleteUser(ctx, userID, now)
	if err != nil {
		return err
	}
	s.revocations.Record(RevocationEntry{
		Scope:     RevocationUser,
		TargetID:  userID,
		ExpiresAt: now.Add(s.revocationTTL),
	})
	s.broadcastUserAuthState(RevocationUser, st)
	return nil
}

// ResetPassword hashes newPassword with bcrypt, atomically updates
// users.password_hash (incrementing auth_gen) and revokes all active sessions
// for userID inside a single transaction, then applies the updated
// UserAuthState and session revocations in memory.
func (s *Service) ResetPassword(ctx context.Context, userID int64, newPassword string) error {
	if s == nil || s.repo == nil {
		return errNilRepository
	}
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
	st, revokedIDs, err := s.repo.UpdatePasswordHash(ctx, userID, string(hash), now)
	if err != nil {
		return err
	}
	s.emitPasswordResetRevocation(st, revokedIDs, now)
	return nil
}

func (s *Service) emitPasswordResetRevocation(st UserAuthState, revokedIDs []int64, now time.Time) {
	stCopy := st
	s.applyRevocation(RevocationEntry{
		Scope:             RevocationUser,
		TargetID:          st.UserID,
		UserID:            st.UserID,
		MinEpoch:          st.PolicyVersion,
		ExpiresAt:         now.Add(s.revocationTTL),
		AuthState:         &stCopy,
		RevokedSessionIDs: revokedIDs,
	})
}

// ListUserSessions returns all non-revoked, unexpired sessions for userID
// (including disabled accounts, for administrative inspection).
func (s *Service) ListUserSessions(ctx context.Context, userID int64) ([]Session, error) {
	if s == nil || s.repo == nil {
		return nil, errNilRepository
	}
	if userID <= 0 {
		return nil, ErrNotFound
	}
	if _, err := s.repo.GetUser(ctx, userID); err != nil {
		return nil, err
	}
	return s.repo.ListUserSessions(ctx, userID, s.now().UTC())
}

func (s *Service) isSessionActive(ctx context.Context, userID, sessionID int64, now time.Time) (bool, error) {
	if sessionID <= 0 {
		return true, nil
	}
	if chk, ok := s.repo.(sessionLivenessChecker); ok {
		return chk.IsSessionActive(ctx, userID, sessionID, now)
	}
	sessions, err := s.repo.ListUserSessions(ctx, userID, now)
	if err != nil {
		return false, err
	}
	for _, sess := range sessions {
		if sess.ID == sessionID {
			return true, nil
		}
	}
	return false, nil
}

// ListOwnSessions returns all non-revoked, unexpired sessions for an active
// (non-disabled) user after verifying callerSessionID liveness (when > 0).
func (s *Service) ListOwnSessions(ctx context.Context, userID, callerSessionID int64) ([]Session, error) {
	if s == nil || s.repo == nil {
		return nil, errNilRepository
	}
	if userID <= 0 {
		if callerSessionID > 0 {
			return nil, ErrSessionRevoked
		}
		return nil, ErrNotFound
	}
	user, err := s.repo.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) && callerSessionID > 0 {
			return nil, ErrSessionRevoked
		}
		return nil, err
	}
	if user.Disabled {
		return nil, ErrDisabled
	}
	now := s.now().UTC()
	sessions, err := s.repo.ListUserSessions(ctx, userID, now)
	if err != nil {
		return nil, err
	}
	if callerSessionID > 0 {
		callerAlive := false
		for _, sess := range sessions {
			if sess.ID == callerSessionID {
				callerAlive = true
				break
			}
		}
		if !callerAlive {
			return nil, ErrSessionRevoked
		}
	}
	return sessions, nil
}

// ChangeOwnPassword verifies currentPassword against the user's stored bcrypt
// hash before updating to newPassword, incrementing auth_gen, and revoking all
// prior sessions for security.
func (s *Service) ChangeOwnPassword(ctx context.Context, userID int64, currentPassword, newPassword string) error {
	if s == nil || s.repo == nil {
		return errNilRepository
	}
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

// ChangeOwnPasswordWithSession verifies currentPassword once, hashes newPassword
// once, verifies caller session liveness inside the transaction, atomically
// updates the password hash, increments auth_gen, revokes all prior sessions,
// and mints a replacement session without a third bcrypt pass.
func (s *Service) ChangeOwnPasswordWithSession(
	ctx context.Context,
	userID int64,
	callerSessionID int64,
	currentPassword, newPassword string,
	clientName, deviceID, protocol string,
	ttl time.Duration,
) (string, Principal, error) {
	if s == nil || s.repo == nil {
		return "", Principal{}, errNilRepository
	}
	if userID <= 0 {
		return "", Principal{}, ErrNotFound
	}
	if currentPassword == "" {
		return "", Principal{}, ErrUnauthorized
	}
	if len(newPassword) < 8 {
		return "", Principal{}, fmt.Errorf("identity: new password must be at least 8 characters")
	}
	user, err := s.repo.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) && callerSessionID > 0 {
			return "", Principal{}, ErrSessionRevoked
		}
		return "", Principal{}, err
	}
	if user.Disabled {
		return "", Principal{}, ErrDisabled
	}
	if callerSessionID > 0 {
		alive, lErr := s.isSessionActive(ctx, userID, callerSessionID, s.now().UTC())
		if lErr != nil {
			return "", Principal{}, lErr
		}
		if !alive {
			return "", Principal{}, ErrSessionRevoked
		}
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(currentPassword)); err != nil {
		return "", Principal{}, ErrUnauthorized
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), s.bcryptCost)
	if err != nil {
		return "", Principal{}, fmt.Errorf("identity: hash password: %w", err)
	}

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
	now := s.now().UTC()
	nextSess := Session{
		UserID:     userID,
		ClientName: clientName,
		DeviceID:   deviceID,
		Protocol:   protocol,
		ExpiresAt:  now.Add(ttl),
		LastSeenAt: now,
		CreatedAt:  now,
	}

	var (
		updatedUser User
		createdSess Session
	)
	if rot, ok := s.repo.(passwordSessionRotator); ok {
		var revokedIDs []int64
		updatedUser, createdSess, revokedIDs, err = rot.UpdatePasswordAndCreateSession(ctx, userID, callerSessionID, user.AuthGen, string(hash), nextSess, tokenHash, now)
		if err != nil {
			return "", Principal{}, err
		}
		s.emitPasswordResetRevocation(updatedUser.AuthState(), revokedIDs, now)
	} else {
		freshUser, gErr := s.repo.GetUser(ctx, userID)
		if gErr != nil {
			if errors.Is(gErr, ErrNotFound) && (callerSessionID > 0 || user.AuthGen > 0) {
				return "", Principal{}, ErrSessionRevoked
			}
			return "", Principal{}, gErr
		}
		if freshUser.Disabled {
			return "", Principal{}, ErrDisabled
		}
		if callerSessionID <= 0 && freshUser.AuthGen != user.AuthGen {
			return "", Principal{}, ErrSessionRevoked
		}
		if callerSessionID > 0 {
			activeSessions, sErr := s.repo.ListUserSessions(ctx, userID, now)
			if sErr != nil {
				return "", Principal{}, sErr
			}
			alive := false
			for _, sess := range activeSessions {
				if sess.ID == callerSessionID {
					alive = true
					break
				}
			}
			if !alive {
				return "", Principal{}, ErrSessionRevoked
			}
		}
		st, ids, uErr := s.repo.UpdatePasswordHash(ctx, userID, string(hash), now)
		if uErr != nil {
			return "", Principal{}, uErr
		}
		// Emit revocation immediately after UpdatePasswordHash commits so old
		// tokens and media tickets are invalidated even if CreateSession fails.
		s.emitPasswordResetRevocation(st, ids, now)
		nextSess.ExpectedAuthGen = st.AuthGen
		createdSess, err = s.repo.CreateSession(ctx, nextSess, tokenHash)
		if err != nil {
			return "", Principal{}, err
		}
		updatedUser = freshUser.Clone()
		updatedUser.PasswordHash = string(hash)
		updatedUser.AuthGen = st.AuthGen
		updatedUser.PolicyVersion = st.PolicyVersion
		updatedUser.Disabled = st.Disabled
		updatedUser.UpdatedAt = now
	}

	return rawToken, Principal{
		User:       updatedUser,
		SessionID:  createdSess.ID,
		Protocol:   createdSess.Protocol,
		DeviceID:   createdSess.DeviceID,
		ClientName: createdSess.ClientName,
		ExpiresAt:  createdSess.ExpiresAt,
	}, nil
}

// RevokeOwnSession revokes targetSessionID only after verifying that userID
// still exists, is not disabled, callerSessionID (when > 0) is active, and
// targetSessionID belongs to userID.
func (s *Service) RevokeOwnSession(ctx context.Context, userID, targetSessionID, callerSessionID int64) error {
	if s == nil || s.repo == nil {
		return errNilRepository
	}
	if userID <= 0 {
		return ErrSessionRevoked
	}
	if targetSessionID <= 0 {
		return ErrNotFound
	}
	now := s.now().UTC()
	if rev, ok := s.repo.(ownSessionRevoker); ok {
		if err := rev.RevokeOwnSession(ctx, userID, callerSessionID, targetSessionID, now); err != nil {
			return err
		}
		s.applyRevocation(RevocationEntry{
			Scope:     RevocationSession,
			TargetID:  targetSessionID,
			UserID:    userID,
			ExpiresAt: now.Add(s.revocationTTL),
		})
		return nil
	}
	user, err := s.repo.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrSessionRevoked
		}
		return err
	}
	if user.Disabled {
		return ErrDisabled
	}
	sessions, err := s.repo.ListUserSessions(ctx, userID, now)
	if err != nil {
		return err
	}
	callerAlive := callerSessionID <= 0
	owned := false
	for _, sess := range sessions {
		if sess.ID == callerSessionID {
			callerAlive = true
		}
		if sess.ID == targetSessionID {
			owned = true
		}
	}
	if !callerAlive {
		return ErrSessionRevoked
	}
	if !owned {
		return ErrNotFound
	}
	return s.RevokeSession(ctx, targetSessionID)
}

const (
	maxUIPrefsKeys  = 64
	maxUIPrefsBytes = 16 << 10 // 16 KiB
)

func mergeAndValidateUIPrefs(existing, patch map[string]any) (map[string]any, error) {
	merged := cloneMapOrEmpty(existing)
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
		return nil, fmt.Errorf("identity: ui_prefs exceeds maximum key count (%d)", maxUIPrefsKeys)
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("identity: marshal ui_prefs: %w", err)
	}
	if len(encoded) > maxUIPrefsBytes {
		return nil, fmt.Errorf("identity: ui_prefs exceeds maximum size (%d bytes)", maxUIPrefsBytes)
	}
	return merged, nil
}

// UpdateOwnPreferences verifies caller session liveness (when callerSessionID > 0),
// merges user-facing playback and subtitle preferences into users.ui_prefs with
// strict size bounds, and invalidates cached session token views locally and
// across peers without bumping auth_gen, bumping policy_version, or revoking
// active media capability tickets.
func (s *Service) UpdateOwnPreferences(ctx context.Context, userID, callerSessionID int64, patch map[string]any) (User, error) {
	if s == nil || s.repo == nil {
		return User{}, errNilRepository
	}
	if userID <= 0 {
		if callerSessionID > 0 {
			return User{}, ErrSessionRevoked
		}
		return User{}, ErrNotFound
	}
	now := s.now().UTC()
	var (
		updated User
		err     error
	)
	if upd, ok := s.repo.(ownPrefsUpdater); ok {
		updated, err = upd.UpdateOwnUIPrefs(ctx, userID, callerSessionID, patch, now)
		if err != nil {
			return User{}, err
		}
	} else {
		user, gErr := s.repo.GetUser(ctx, userID)
		if gErr != nil {
			if errors.Is(gErr, ErrNotFound) && callerSessionID > 0 {
				return User{}, ErrSessionRevoked
			}
			return User{}, gErr
		}
		if user.Disabled {
			return User{}, ErrDisabled
		}
		if callerSessionID > 0 {
			sessions, sErr := s.repo.ListUserSessions(ctx, userID, now)
			if sErr != nil {
				return User{}, sErr
			}
			alive := false
			for _, sess := range sessions {
				if sess.ID == callerSessionID {
					alive = true
					break
				}
			}
			if !alive {
				return User{}, ErrSessionRevoked
			}
		}
		merged, mErr := mergeAndValidateUIPrefs(user.UIPrefs, patch)
		if mErr != nil {
			return User{}, mErr
		}
		updated, err = s.repo.UpdateUserUIPrefs(ctx, userID, merged, now)
		if err != nil {
			return User{}, err
		}
	}
	s.applyRevocation(RevocationEntry{
		Scope:            RevocationUser,
		TargetID:         userID,
		RefreshTokenOnly: true,
	})
	return updated, nil
}

// AuthenticateOptions tunes optional post-credential policy checks performed
// atomically before a new session is minted.
type AuthenticateOptions struct {
	// RequireAdmin rejects authenticated non-admin accounts with ErrAdminRequired
	// without minting a session or overwriting any existing browser cookie.
	RequireAdmin bool
}

// Authenticate verifies username and password via bcrypt, enforces the disabled
// account policy, creates an auth_sessions row storing only the SHA-256 hash of
// the bearer token, and returns the raw token and Principal.
// Note: MaxActiveSessions governs concurrent live playback streams and is
// enforced at playback start across all protocol edges rather than blocking
// long-lived login tokens.
func (s *Service) Authenticate(
	ctx context.Context,
	username, password, clientName, deviceID, protocol string,
	ttl time.Duration,
) (string, Principal, error) {
	return s.AuthenticateWithOptions(ctx, username, password, clientName, deviceID, protocol, ttl, AuthenticateOptions{})
}

// AuthenticateWithOptions verifies username and password and applies opts
// atomically before creating a new session token.
func (s *Service) AuthenticateWithOptions(
	ctx context.Context,
	username, password, clientName, deviceID, protocol string,
	ttl time.Duration,
	opts AuthenticateOptions,
) (string, Principal, error) {
	if s == nil || s.repo == nil {
		return "", Principal{}, errNilRepository
	}
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return "", Principal{}, ErrUnauthorized
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	if protocol == "" {
		protocol = DefaultProtocol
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
	if opts.RequireAdmin && !user.IsAdmin() {
		return "", Principal{}, ErrAdminRequired
	}

	// Native Web accounts with bound passkeys enforce passwordless sign-in;
	// checked after bcrypt and disabled checks to avoid leaking username or
	// passkey-enrollment status to unauthenticated callers. Third-party
	// compatibility protocols (e.g. Emby) keep password auth working.
	if protocol == DefaultProtocol {
		hasPasskeys, pkErr := s.HasUserPasskeys(ctx, user.ID)
		if pkErr != nil {
			return "", Principal{}, pkErr
		}
		if hasPasskeys {
			return "", Principal{}, ErrPasskeyRequired
		}
	}

	now := s.now().UTC()

	rawToken, tokenHash, err := generateSessionToken()
	if err != nil {
		return "", Principal{}, fmt.Errorf("identity: generate token: %w", err)
	}
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}

	sess, err := s.repo.CreateSession(ctx, Session{
		UserID:            user.ID,
		ExpectedAuthGen:   user.AuthGen,
		RequireNoPasskeys: protocol == DefaultProtocol,
		RequireAdmin:      opts.RequireAdmin,
		ClientName:        clientName,
		DeviceID:          deviceID,
		Protocol:          protocol,
		ExpiresAt:         now.Add(ttl),
		LastSeenAt:        now,
		CreatedAt:         now,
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
		ExpiresAt:  sess.ExpiresAt,
	}, nil
}

// ResolveToken hashes rawToken with SHA-256 and resolves the active Principal,
// using a bounded 64-sharded read-lock-free SIEVE session cache strictly gated
// by RevocationCache (user/session/policy) with singleflight deduplication on
// cold misses so hot API requests avoid per-request PostgreSQL lookups, write
// locks, and deep User clones. Callers must treat returned Principal.User
// slices and UIPrefs maps as read-only (call User.Clone() if mutating).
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
		res, err, _ := s.tokenFlight.DoShared(ctx, sum, func(flightCtx context.Context) (tokenFlightResult, error) {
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
		return res.principal, nil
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
		nowNano := now.UnixNano()
		prevNano := entry.lastSeenAtNano.Load()
		if nowNano-prevNano >= int64(touchSessionInterval) && entry.lastSeenAtNano.CompareAndSwap(prevNano, nowNano) {
			s.recordTouch(p.SessionID, now)
		}
		return p, true
	}
	// Stale, expired, or revoked: evict and fall through to authoritative repo.
	s.tokens.delete(sum)
	return Principal{}, false
}

func (s *Service) resolveTokenFromRepo(ctx context.Context, sum [32]byte, now time.Time) (Principal, error) {
	if s == nil || s.repo == nil {
		return Principal{}, errNilRepository
	}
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
		ExpiresAt:  sess.ExpiresAt,
	}
	if s.tokens != nil && s.tokenCacheTTL > 0 {
		cachedUntil := now.Add(s.tokenCacheTTL)
		if sess.ExpiresAt.Before(cachedUntil) {
			cachedUntil = sess.ExpiresAt
		}
		// Clone once on cache insertion so the cached Principal is isolated from
		// any external references while serving read-only hits with zero clones.
		cachedPrincipal := Principal{
			User:       user.Clone(),
			SessionID:  sess.ID,
			Protocol:   sess.Protocol,
			DeviceID:   sess.DeviceID,
			ClientName: sess.ClientName,
			ExpiresAt:  sess.ExpiresAt,
		}
		s.tokens.put(sum, newCachedSession(cachedPrincipal, sess.ExpiresAt, cachedUntil, sess.LastSeenAt))
	}
	return principal, nil
}

// RevokeSession marks the session revoked in storage, records a session-scoped
// revocation entry in memory, and notifies revocation listeners.
func (s *Service) RevokeSession(ctx context.Context, sessionID int64) error {
	if s == nil || s.repo == nil {
		return errNilRepository
	}
	if sessionID <= 0 {
		return ErrNotFound
	}
	now := s.now().UTC()
	userID, err := s.repo.RevokeSession(ctx, sessionID, now)
	if err != nil {
		return err
	}

	s.applyRevocation(RevocationEntry{
		Scope:     RevocationSession,
		TargetID:  sessionID,
		UserID:    userID,
		ExpiresAt: now.Add(s.revocationTTL),
	})
	return nil
}

func (s *Service) broadcastUserAuthState(scope RevocationScope, st UserAuthState) {
	stCopy := st
	s.applyRevocation(RevocationEntry{
		Scope:     scope,
		TargetID:  st.UserID,
		UserID:    st.UserID,
		MinEpoch:  st.PolicyVersion,
		AuthState: &stCopy,
	})
}

func (s *Service) applyRevocation(entry RevocationEntry) {
	if entry.RefreshTokenOnly {
		if s.tokens != nil && entry.TargetID > 0 {
			s.tokens.DeleteUser(entry.TargetID)
		}
	} else if s.revocations != nil {
		switch {
		case entry.AuthState != nil:
			s.revocations.ApplyUserAuthState(*entry.AuthState)
			if !entry.AuthState.Disabled {
				s.revocations.ClearUser(entry.AuthState.UserID)
			}
		case entry.Clear:
			if entry.Scope == RevocationUser {
				s.revocations.ClearUser(entry.TargetID)
			}
		default:
			s.revocations.Record(entry)
		}
		if len(entry.RevokedSessionIDs) > 0 && !entry.ExpiresAt.IsZero() {
			for _, sid := range entry.RevokedSessionIDs {
				s.revocations.Record(RevocationEntry{
					Scope:     RevocationSession,
					TargetID:  sid,
					UserID:    entry.UserID,
					ExpiresAt: entry.ExpiresAt,
				})
			}
		}
	}
	s.hooksMu.RLock()
	hooks := slices.Clone(s.revocationHooks)
	s.hooksMu.RUnlock()
	for _, fn := range hooks {
		fn(entry)
	}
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
