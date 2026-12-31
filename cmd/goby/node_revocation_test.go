package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

type revocationMemIdentityRepo struct {
	mu          sync.Mutex
	nextUserID  int64
	nextSessID  int64
	users       map[int64]identity.User
	byName      map[string]int64
	sessions    map[int64]identity.Session
	byTokenHash map[string]int64
}

func newRevocationMemIdentityRepo() *revocationMemIdentityRepo {
	return &revocationMemIdentityRepo{
		users:       make(map[int64]identity.User),
		byName:      make(map[string]int64),
		sessions:    make(map[int64]identity.Session),
		byTokenHash: make(map[string]int64),
	}
}

func (r *revocationMemIdentityRepo) CreateUser(_ context.Context, user identity.User) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byName[user.Username]; exists {
		return identity.User{}, identity.ErrConflict
	}
	r.nextUserID++
	u := user.Clone()
	u.ID = r.nextUserID
	if u.AuthGen <= 0 {
		u.AuthGen = 1
	}
	if u.PolicyVersion <= 0 {
		u.PolicyVersion = 1
	}
	r.users[u.ID] = u
	r.byName[u.Username] = u.ID
	return u.Clone(), nil
}

func (r *revocationMemIdentityRepo) GetUser(_ context.Context, userID int64) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	return u.Clone(), nil
}

func (r *revocationMemIdentityRepo) GetUserByUsername(_ context.Context, username string) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, ok := r.byName[username]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	return r.users[id].Clone(), nil
}

func (r *revocationMemIdentityRepo) ListUsers(_ context.Context) ([]identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]identity.User, 0, len(r.users))
	for _, u := range r.users {
		out = append(out, u.Clone())
	}
	return out, nil
}

func (r *revocationMemIdentityRepo) ListUserAuthStates(_ context.Context) ([]identity.UserAuthState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]identity.UserAuthState, 0, len(r.users))
	for _, u := range r.users {
		out = append(out, u.AuthState())
	}
	return out, nil
}

func (r *revocationMemIdentityRepo) UpdateUserPolicy(_ context.Context, userID int64, update identity.PolicyUpdate, now time.Time) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	if update.Role != nil {
		u.Role = *update.Role
	}
	if update.MaxBitrateBPS != nil {
		u.MaxBitrateBPS = *update.MaxBitrateBPS
	}
	if update.MaxActiveSessions != nil {
		u.MaxActiveSessions = *update.MaxActiveSessions
	}
	if update.AllowTranscode != nil {
		u.AllowTranscode = *update.AllowTranscode
	}
	if update.AllowDownload != nil {
		u.AllowDownload = *update.AllowDownload
	}
	if update.AllowedLibraries != nil {
		u.AllowedLibraries = append([]int64(nil), (*update.AllowedLibraries)...)
	}
	u.PolicyVersion++
	u.AuthGen++
	u.UpdatedAt = now.UTC()
	r.users[userID] = u
	return u.Clone(), nil
}

func (r *revocationMemIdentityRepo) UpdateUserUIPrefs(_ context.Context, userID int64, uiPrefs map[string]any, now time.Time) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	u.UIPrefs = uiPrefs
	u.UpdatedAt = now.UTC()
	r.users[userID] = u
	return u.Clone(), nil
}

func (r *revocationMemIdentityRepo) SetLibraryGrants(_ context.Context, userID int64, libraryIDs []int64, now time.Time) (identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return identity.User{}, identity.ErrNotFound
	}
	u.AllowedLibraries = append([]int64(nil), libraryIDs...)
	u.PolicyVersion++
	u.AuthGen++
	u.UpdatedAt = now.UTC()
	r.users[userID] = u
	return u.Clone(), nil
}

func (r *revocationMemIdentityRepo) revokeUserSessionsLocked(userID int64, now time.Time) []int64 {
	t := now.UTC()
	var revoked []int64
	for id, s := range r.sessions {
		if s.UserID == userID && s.RevokedAt == nil {
			tc := t
			s.RevokedAt = &tc
			r.sessions[id] = s
			revoked = append(revoked, id)
		}
	}
	return revoked
}

func (r *revocationMemIdentityRepo) UpdatePasswordHash(_ context.Context, userID int64, passwordHash string, now time.Time) (identity.UserAuthState, []int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return identity.UserAuthState{}, nil, identity.ErrNotFound
	}
	u.PasswordHash = passwordHash
	u.AuthGen++
	u.UpdatedAt = now.UTC()
	r.users[userID] = u
	revoked := r.revokeUserSessionsLocked(userID, now)
	return u.AuthState(), revoked, nil
}

func (r *revocationMemIdentityRepo) UpdatePasswordAndCreateSession(
	_ context.Context,
	userID int64,
	callerSessionID int64,
	expectedAuthGen int64,
	passwordHash string,
	session identity.Session,
	tokenHash []byte,
	now time.Time,
) (identity.User, identity.Session, []int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		if callerSessionID > 0 || expectedAuthGen > 0 {
			return identity.User{}, identity.Session{}, nil, identity.ErrSessionRevoked
		}
		return identity.User{}, identity.Session{}, nil, identity.ErrNotFound
	}
	if u.Disabled {
		return identity.User{}, identity.Session{}, nil, identity.ErrDisabled
	}
	if callerSessionID > 0 {
		sess, exists := r.sessions[callerSessionID]
		if !exists || sess.UserID != userID || sess.RevokedAt != nil || !sess.ExpiresAt.After(now.UTC()) {
			return identity.User{}, identity.Session{}, nil, identity.ErrSessionRevoked
		}
	} else if expectedAuthGen > 0 && u.AuthGen != expectedAuthGen {
		return identity.User{}, identity.Session{}, nil, identity.ErrSessionRevoked
	}
	u.PasswordHash = passwordHash
	u.AuthGen++
	u.UpdatedAt = now.UTC()
	r.users[userID] = u
	revoked := r.revokeUserSessionsLocked(userID, now)

	r.nextSessID++
	s := session.Clone()
	s.ID = r.nextSessID
	s.UserID = userID
	r.sessions[s.ID] = s
	r.byTokenHash[hex.EncodeToString(tokenHash)] = s.ID
	return u.Clone(), s.Clone(), revoked, nil
}

func (r *revocationMemIdentityRepo) SetUserDisabled(_ context.Context, userID int64, disabled bool, now time.Time) (identity.UserAuthState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return identity.UserAuthState{}, identity.ErrNotFound
	}
	u.Disabled = disabled
	u.AuthGen++
	u.UpdatedAt = now.UTC()
	r.users[userID] = u
	return u.AuthState(), nil
}

func (r *revocationMemIdentityRepo) DeleteUser(_ context.Context, userID int64, _ time.Time) (identity.UserAuthState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return identity.UserAuthState{}, identity.ErrNotFound
	}
	delete(r.users, userID)
	delete(r.byName, u.Username)
	return identity.UserAuthState{
		UserID:        userID,
		AuthGen:       u.AuthGen + 1,
		Disabled:      true,
		PolicyVersion: u.PolicyVersion,
	}, nil
}

func (r *revocationMemIdentityRepo) CreateSession(_ context.Context, session identity.Session, tokenHash []byte) (identity.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[session.UserID]
	if !ok {
		return identity.Session{}, identity.ErrNotFound
	}
	if session.ExpectedAuthGen > 0 && u.AuthGen != session.ExpectedAuthGen {
		return identity.Session{}, identity.ErrUnauthorized
	}
	r.nextSessID++
	s := session.Clone()
	s.ID = r.nextSessID
	r.sessions[s.ID] = s
	r.byTokenHash[hex.EncodeToString(tokenHash)] = s.ID
	return s.Clone(), nil
}

func (r *revocationMemIdentityRepo) GetSessionByTokenHash(_ context.Context, tokenHash []byte) (identity.Session, identity.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sid, ok := r.byTokenHash[hex.EncodeToString(tokenHash)]
	if !ok {
		return identity.Session{}, identity.User{}, identity.ErrNotFound
	}
	s := r.sessions[sid]
	u, ok := r.users[s.UserID]
	if !ok {
		return identity.Session{}, identity.User{}, identity.ErrNotFound
	}
	return s.Clone(), u.Clone(), nil
}

func (r *revocationMemIdentityRepo) ListUserSessions(_ context.Context, userID int64, now time.Time) ([]identity.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []identity.Session
	for _, s := range r.sessions {
		if s.UserID == userID && s.RevokedAt == nil && s.ExpiresAt.After(now) {
			out = append(out, s.Clone())
		}
	}
	return out, nil
}

func (r *revocationMemIdentityRepo) CountActiveSessions(ctx context.Context, userID int64, now time.Time) (int, error) {
	sessions, err := r.ListUserSessions(ctx, userID, now)
	return len(sessions), err
}

func (r *revocationMemIdentityRepo) TouchSession(_ context.Context, sessionID int64, seenAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[sessionID]
	if !ok {
		return identity.ErrNotFound
	}
	s.LastSeenAt = seenAt.UTC()
	r.sessions[sessionID] = s
	return nil
}

func (r *revocationMemIdentityRepo) RevokeSession(_ context.Context, sessionID int64, revokedAt time.Time) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[sessionID]
	if !ok {
		return 0, identity.ErrNotFound
	}
	if s.RevokedAt == nil {
		t := revokedAt.UTC()
		s.RevokedAt = &t
		r.sessions[sessionID] = s
	}
	return s.UserID, nil
}

type trackingTranscodeRunner struct {
	mu       sync.Mutex
	started  map[int64]chan struct{}
	canceled map[int64]chan struct{}
}

func newTrackingTranscodeRunner() *trackingTranscodeRunner {
	return &trackingTranscodeRunner{
		started:  make(map[int64]chan struct{}),
		canceled: make(map[int64]chan struct{}),
	}
}

func (r *trackingTranscodeRunner) ensureChannelsLocked(sessionID int64) (chan struct{}, chan struct{}) {
	st, ok := r.started[sessionID]
	if !ok {
		st = make(chan struct{})
		r.started[sessionID] = st
	}
	cn, ok := r.canceled[sessionID]
	if !ok {
		cn = make(chan struct{})
		r.canceled[sessionID] = cn
	}
	return st, cn
}

func (r *trackingTranscodeRunner) RunStreamFrames(
	ctx context.Context,
	req compute.SegmentRequest,
	_ func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error,
) error {
	r.mu.Lock()
	st, cn := r.ensureChannelsLocked(req.SessionID)
	r.mu.Unlock()

	select {
	case <-st:
	default:
		close(st)
	}
	<-ctx.Done()
	select {
	case <-cn:
	default:
		close(cn)
	}
	return ctx.Err()
}

func (r *trackingTranscodeRunner) waitStarted(t *testing.T, sessionID int64) {
	t.Helper()
	r.mu.Lock()
	st, _ := r.ensureChannelsLocked(sessionID)
	r.mu.Unlock()
	select {
	case <-st:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for transcode session %d to start", sessionID)
	}
}

func (r *trackingTranscodeRunner) waitCanceled(t *testing.T, sessionID int64) {
	t.Helper()
	r.mu.Lock()
	_, cn := r.ensureChannelsLocked(sessionID)
	r.mu.Unlock()
	select {
	case <-cn:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for transcode session %d to be canceled", sessionID)
	}
}

func (r *trackingTranscodeRunner) isCanceled(sessionID int64) bool {
	r.mu.Lock()
	cn := r.canceled[sessionID]
	r.mu.Unlock()
	if cn == nil {
		return false
	}
	select {
	case <-cn:
		return true
	default:
		return false
	}
}

func TestNodeOnRevocationDetachesPlaybackAndCompute(t *testing.T) {
	ctx := context.Background()
	repo := newRevocationMemIdentityRepo()
	runner := newTrackingTranscodeRunner()

	node, err := NewNode(Config{
		NodeID:        "revocation-test",
		TicketSecret:  strings.Repeat("r", 32),
		SegCacheMaxMB: 16,
	}, Dependencies{
		IdentityRepo:    repo,
		IdentityOpts:    []identity.Option{identity.WithBcryptCost(bcrypt.MinCost)},
		TranscodeRunner: runner,
		SchedulerConfig: compute.SchedulerConfig{MaxPoolSlots: 8, IdleTimeout: -1},
		PlaystateConfig: playstate.Config{ActiveTTL: 5 * time.Minute, FlushInterval: time.Hour},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close(ctx) }()

	alice, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "alice", Password: "password-123", Role: identity.RoleUser, MaxActiveSessions: 8,
	})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "bob", Password: "password-123", Role: identity.RoleUser, MaxActiveSessions: 8,
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	var fetchWG sync.WaitGroup
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer func() {
		cancelFetch()
		fetchWG.Wait()
	}()

	startLive := func(userID, authSessID, playbackID, itemID int64) {
		t.Helper()
		if _, err := node.Playstate().AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
			PlaybackID:        playbackID,
			AuthSessionID:     authSessID,
			UserID:            userID,
			ItemID:            itemID,
			AssetID:           itemID * 10,
			LogicalDurationMS: 60_000,
			Tier:              "window_transcode",
			IntentRevision:    1,
			MaxActiveSessions: 8,
		}); err != nil {
			t.Fatalf("AdmitPlayback(%d): %v", playbackID, err)
		}
		fetchWG.Add(1)
		go func() {
			defer fetchWG.Done()
			_, _ = node.Scheduler().FetchSegment(fetchCtx, compute.SegmentRequest{
				SessionID:     playbackID,
				AssetID:       itemID * 10,
				MediaRevision: 1,
				ProfileHash:   "1080p-h264",
				Mode:          compute.ModeWindowCMAF,
				Track:         "video",
				SegmentIndex:  0,
			})
		}()
		runner.waitStarted(t, playbackID)
	}

	_, aliceP1, err := node.Identity().Authenticate(ctx, "alice", "password-123", "Web", "d1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth alice1: %v", err)
	}
	_, aliceP2, err := node.Identity().Authenticate(ctx, "alice", "password-123", "TV", "d2", "emby", time.Hour)
	if err != nil {
		t.Fatalf("auth alice2: %v", err)
	}
	_, bobP1, err := node.Identity().Authenticate(ctx, "bob", "password-123", "Web", "b1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth bob1: %v", err)
	}

	startLive(alice.ID, aliceP1.SessionID, 1001, 1)
	startLive(alice.ID, aliceP2.SessionID, 1002, 2)
	startLive(bob.ID, bobP1.SessionID, 2001, 3)

	// 1. RevocationSession (with UserID) detaches ONLY aliceP1 (1001), leaving sibling aliceP2 (1002) and bob (2001) intact.
	if err := node.Identity().RevokeSession(ctx, aliceP1.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	runner.waitCanceled(t, 1001)
	if streams := node.Playstate().ActiveStreamsForUser(alice.ID, time.Now().UTC()); len(streams) != 1 || streams[0].PlaybackID != 1002 {
		t.Fatalf("alice active streams after RevokeSession = %+v, want only playback 1002", streams)
	}
	if runner.isCanceled(1002) || runner.isCanceled(2001) {
		t.Fatal("RevokeSession unexpectedly canceled sibling or other user's transcode")
	}

	// 2. RevocationPolicy (revoking AllowTranscode) immediately detaches all active Alice transcodes, not Bob's.
	_, aliceP3, err := node.Identity().Authenticate(ctx, "alice", "password-123", "Mobile", "d3", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth alice3: %v", err)
	}
	startLive(alice.ID, aliceP3.SessionID, 1003, 4)

	disallow := false
	if _, err := node.Identity().UpdateUserPolicy(ctx, alice.ID, identity.PolicyUpdate{AllowTranscode: &disallow}); err != nil {
		t.Fatalf("UpdateUserPolicy(AllowTranscode=false): %v", err)
	}
	runner.waitCanceled(t, 1002)
	runner.waitCanceled(t, 1003)
	if got := len(node.Playstate().ActiveStreamsForUser(alice.ID, time.Now().UTC())); got != 0 {
		t.Fatalf("alice active streams after RevocationPolicy = %d, want 0", got)
	}
	if runner.isCanceled(2001) || len(node.Playstate().ActiveStreamsForUser(bob.ID, time.Now().UTC())) != 1 {
		t.Fatal("RevocationPolicy disturbed Bob's active playback")
	}

	// 3. ResetPassword detaches all active Alice sessions across devices.
	allow := true
	if _, err := node.Identity().UpdateUserPolicy(ctx, alice.ID, identity.PolicyUpdate{AllowTranscode: &allow}); err != nil {
		t.Fatalf("UpdateUserPolicy(AllowTranscode=true): %v", err)
	}
	_, aliceP4, err := node.Identity().Authenticate(ctx, "alice", "password-123", "Web", "d4", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth alice4: %v", err)
	}
	_, aliceP5, err := node.Identity().Authenticate(ctx, "alice", "password-123", "TV", "d5", "emby", time.Hour)
	if err != nil {
		t.Fatalf("auth alice5: %v", err)
	}
	startLive(alice.ID, aliceP4.SessionID, 1004, 5)
	startLive(alice.ID, aliceP5.SessionID, 1005, 6)

	if err := node.Identity().ResetPassword(ctx, alice.ID, "reset-pass-456"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	runner.waitCanceled(t, 1004)
	runner.waitCanceled(t, 1005)
	if got := len(node.Playstate().ActiveStreamsForUser(alice.ID, time.Now().UTC())); got != 0 {
		t.Fatalf("alice active streams after ResetPassword = %d, want 0", got)
	}
	if runner.isCanceled(2001) {
		t.Fatal("ResetPassword disturbed Bob's active playback")
	}

	// 4. ChangeOwnPasswordWithSession detaches prior active playback and issues a working replacement session.
	_, aliceP6, err := node.Identity().Authenticate(ctx, "alice", "reset-pass-456", "Web", "d6", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth alice6: %v", err)
	}
	startLive(alice.ID, aliceP6.SessionID, 1006, 7)

	_, aliceP7, err := node.Identity().ChangeOwnPasswordWithSession(ctx, alice.ID, aliceP6.SessionID, "reset-pass-456", "final-pass-789", "Web", "d6", "native", time.Hour)
	if err != nil {
		t.Fatalf("ChangeOwnPasswordWithSession: %v", err)
	}
	runner.waitCanceled(t, 1006)
	if got := len(node.Playstate().ActiveStreamsForUser(alice.ID, time.Now().UTC())); got != 0 {
		t.Fatalf("alice active streams after ChangeOwnPasswordWithSession = %d, want 0", got)
	}

	// 5. UpdateOwnPreferences (RefreshTokenOnly) and EnableUser must NOT detach active playback.
	startLive(alice.ID, aliceP7.SessionID, 1007, 8)
	if _, err := node.Identity().UpdateOwnPreferences(ctx, alice.ID, aliceP7.SessionID, map[string]any{"subtitle_scale": 1.1}); err != nil {
		t.Fatalf("UpdateOwnPreferences: %v", err)
	}
	if err := node.Identity().EnableUser(ctx, alice.ID); err != nil {
		t.Fatalf("EnableUser: %v", err)
	}
	if runner.isCanceled(1007) || len(node.Playstate().ActiveStreamsForUser(alice.ID, time.Now().UTC())) != 1 {
		t.Fatal("UpdateOwnPreferences/EnableUser must not detach active playback")
	}

	// 6. DisableUser detaches active playback while keeping Bob untouched.
	if err := node.Identity().DisableUser(ctx, alice.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	runner.waitCanceled(t, 1007)
	if got := len(node.Playstate().ActiveStreamsForUser(alice.ID, time.Now().UTC())); got != 0 {
		t.Fatalf("alice active streams after DisableUser = %d, want 0", got)
	}
	if runner.isCanceled(2001) || len(node.Playstate().ActiveStreamsForUser(bob.ID, time.Now().UTC())) != 1 {
		t.Fatal("DisableUser disturbed Bob's active playback")
	}
}

type closerSpyBlobStore struct {
	blob.Store
	closed atomic.Int32
}

func (s *closerSpyBlobStore) Close() error {
	s.closed.Add(1)
	return nil
}

func TestNodeBlobCloserOwnershipAndDualPoolWiring(t *testing.T) {
	ctx := context.Background()

	t.Run("does_not_close_caller_injected_blob_stores", func(t *testing.T) {
		customSpy := &closerSpyBlobStore{Store: blob.NewMemoryStore()}
		derivedSpy := &closerSpyBlobStore{Store: blob.NewMemoryStore()}

		node, err := NewNode(Config{
			NodeID:       "injected-blobs",
			TicketSecret: strings.Repeat("b", 32),
		}, Dependencies{
			CustomBlobs: customSpy,
			Blobs:       derivedSpy,
		})
		if err != nil {
			t.Fatalf("NewNode: %v", err)
		}
		if err := node.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if customSpy.closed.Load() != 0 || derivedSpy.closed.Load() != 0 {
			t.Fatalf("injected blob stores closed unexpectedly: custom=%d derived=%d", customSpy.closed.Load(), derivedSpy.closed.Load())
		}

		// When only Blobs is injected without PG pools, ResolveNodeStores aliases CustomBlobs = Blobs.
		sharedSpy := &closerSpyBlobStore{Store: blob.NewMemoryStore()}
		node2, err := NewNode(Config{
			NodeID:       "injected-shared-blob",
			TicketSecret: strings.Repeat("b", 32),
		}, Dependencies{Blobs: sharedSpy})
		if err != nil {
			t.Fatalf("NewNode(shared): %v", err)
		}
		if err := node2.Close(ctx); err != nil {
			t.Fatalf("Close(shared): %v", err)
		}
		if sharedSpy.closed.Load() != 0 {
			t.Fatalf("aliased injected Blobs store closed %d times, want 0", sharedSpy.closed.Load())
		}
	})

	t.Run("addOwnedCloser_registers_owned_disk_readthrough_cache", func(t *testing.T) {
		rtc, err := blob.NewDiskReadThroughCache(blob.NewMemoryStore(), t.TempDir(), 4<<20)
		if err != nil {
			t.Fatalf("NewDiskReadThroughCache: %v", err)
		}
		b := &nodeBuilder{lc: &lifecycleGroup{}}
		b.addOwnedCloser("custom_blobs", rtc, true)

		b.lc.mu.Lock()
		found := len(b.lc.hooks) == 1 && b.lc.hooks[0].name == "custom_blobs"
		b.lc.mu.Unlock()
		if !found {
			t.Fatal("expected DiskReadThroughCache closer to be registered on lifecycleGroup")
		}
		if err := b.lc.Close(ctx); err != nil {
			t.Fatalf("lifecycle Close: %v", err)
		}
	})

	t.Run("pg_dual_pool_custom_blobs_and_closer_order", func(t *testing.T) {
		_, dsn := pgtest.OpenURL(t)
		pools, err := pg.Open(ctx, pg.DefaultConfig(dsn))
		if err != nil {
			t.Fatalf("pg.Open: %v", err)
		}
		defer pools.Close()

		node, err := NewNode(Config{
			NodeID:       "pg-blob-dual-pool",
			TicketSecret: strings.Repeat("p", 32),
			BlobDir:      t.TempDir(),
		}, Dependencies{Pools: pools})
		if err != nil {
			t.Fatalf("NewNode: %v", err)
		}
		defer func() { _ = node.Close(ctx) }()

		if _, ok := node.customBlobs.(*blob.DiskReadThroughCache); !ok {
			t.Fatalf("customBlobs = %T, want *blob.DiskReadThroughCache", node.customBlobs)
		}

		customIdx, segIdx := -1, -1
		node.lifecycle.mu.Lock()
		for i, h := range node.lifecycle.hooks {
			switch h.name {
			case "custom_blobs":
				customIdx = i
			case "segcache":
				segIdx = i
			}
		}
		node.lifecycle.mu.Unlock()
		if customIdx < 0 || segIdx < 0 || customIdx >= segIdx {
			t.Fatalf("expected custom_blobs (idx=%d) registered before segcache (idx=%d) for LIFO shutdown", customIdx, segIdx)
		}

		payload := []byte("dual-pool-custom-blob-payload")
		key, _, err := node.customBlobs.Put(ctx, bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("customBlobs.Put: %v", err)
		}
		rc, size, err := node.customBlobs.Get(ctx, key)
		if err != nil {
			t.Fatalf("customBlobs.Get: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if size != int64(len(payload)) || !bytes.Equal(got, payload) {
			t.Fatalf("customBlobs.Get = (%q, %d), want (%q, %d)", got, size, payload, len(payload))
		}
	})
}
