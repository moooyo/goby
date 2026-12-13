package identity

import (
	"context"
	"encoding/hex"
	"sort"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/platform/pg"
)

// MemoryRepository is a thread-safe in-memory Repository implementation intended
// for fast unit and integration tests.
type MemoryRepository struct {
	mu sync.RWMutex

	nextUserID    int64
	nextSessionID int64

	usersByID   map[int64]User
	userIDByKey map[string]int64

	sessionsByID   map[int64]Session
	sessionByToken map[string]int64

	revocations []RevocationEntry
}

// NewMemoryRepository creates an empty thread-safe in-memory repository.
func NewMemoryRepository() *MemoryRepository {
	return &MemoryRepository{
		usersByID:      make(map[int64]User),
		userIDByKey:    make(map[string]int64),
		sessionsByID:   make(map[int64]Session),
		sessionByToken: make(map[string]int64),
	}
}

func (r *MemoryRepository) CreateUser(_ context.Context, user User) (User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.userIDByKey[user.Username]; exists {
		return User{}, ErrConflict
	}

	u := user.Clone()
	if u.ID <= 0 {
		r.nextUserID++
		u.ID = r.nextUserID
	} else if u.ID > r.nextUserID {
		r.nextUserID = u.ID
	}
	if u.PolicyVersion <= 0 {
		u.PolicyVersion = 1
	}
	if u.AuthGen <= 0 {
		u.AuthGen = 1
	}
	u.BlockedTags = pg.NormalizeLowerTags(u.BlockedTags)
	if u.AllowedLibraries == nil {
		u.AllowedLibraries = []int64{}
	}
	if u.UIPrefs == nil {
		u.UIPrefs = map[string]any{}
	}

	r.usersByID[u.ID] = u
	r.userIDByKey[u.Username] = u.ID
	return u.Clone(), nil
}

func (r *MemoryRepository) GetUser(_ context.Context, userID int64) (User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	u, ok := r.usersByID[userID]
	if !ok {
		return User{}, ErrNotFound
	}
	return u.Clone(), nil
}

func (r *MemoryRepository) GetUserByUsername(_ context.Context, username string) (User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	id, ok := r.userIDByKey[username]
	if !ok {
		return User{}, ErrNotFound
	}
	return r.usersByID[id].Clone(), nil
}

func (r *MemoryRepository) ListUsers(_ context.Context) ([]User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]User, 0, len(r.usersByID))
	for _, u := range r.usersByID {
		out = append(out, u.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *MemoryRepository) ListUserAuthStates(_ context.Context) ([]UserAuthState, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]UserAuthState, 0, len(r.usersByID))
	for _, u := range r.usersByID {
		out = append(out, u.AuthState())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UserID < out[j].UserID })
	return out, nil
}

func (r *MemoryRepository) UpdateUserPolicy(_ context.Context, userID int64, update PolicyUpdate, now time.Time) (User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	u, ok := r.usersByID[userID]
	if !ok {
		return User{}, ErrNotFound
	}
	u = u.Clone()
	applyPolicyUpdate(&u, update)
	u.BlockedTags = pg.NormalizeLowerTags(u.BlockedTags)
	u.PolicyVersion++
	u.AuthGen++
	u.UpdatedAt = now.UTC()

	r.usersByID[userID] = u
	return u.Clone(), nil
}

func (r *MemoryRepository) UpdateUserUIPrefs(_ context.Context, userID int64, uiPrefs map[string]any, now time.Time) (User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	u, ok := r.usersByID[userID]
	if !ok {
		return User{}, ErrNotFound
	}
	u = u.Clone()
	u.UIPrefs = cloneMapOrEmpty(uiPrefs)
	u.UpdatedAt = now.UTC()

	r.usersByID[userID] = u
	return u.Clone(), nil
}

func (r *MemoryRepository) SetLibraryGrants(_ context.Context, userID int64, libraryIDs []int64, now time.Time) (User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	u, ok := r.usersByID[userID]
	if !ok {
		return User{}, ErrNotFound
	}
	u = u.Clone()
	u.AllowedLibraries = normalizeLibraryIDs(libraryIDs)
	u.PolicyVersion++
	u.AuthGen++
	u.UpdatedAt = now.UTC()

	r.usersByID[userID] = u
	return u.Clone(), nil
}

func (r *MemoryRepository) UpdatePasswordHash(_ context.Context, userID int64, passwordHash string, now time.Time) (UserAuthState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	u, ok := r.usersByID[userID]
	if !ok {
		return UserAuthState{}, ErrNotFound
	}
	u.PasswordHash = passwordHash
	u.AuthGen++
	u.UpdatedAt = now.UTC()
	r.usersByID[userID] = u
	return u.AuthState(), nil
}

func (r *MemoryRepository) SetUserDisabled(_ context.Context, userID int64, disabled bool, now time.Time) (UserAuthState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	u, ok := r.usersByID[userID]
	if !ok {
		return UserAuthState{}, ErrNotFound
	}
	u.Disabled = disabled
	u.AuthGen++
	u.UpdatedAt = now.UTC()
	r.usersByID[userID] = u
	return u.AuthState(), nil
}

func (r *MemoryRepository) DeleteUser(_ context.Context, userID int64, _ time.Time) (UserAuthState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	u, ok := r.usersByID[userID]
	if !ok {
		return UserAuthState{}, ErrNotFound
	}
	st := UserAuthState{
		UserID:        u.ID,
		AuthGen:       u.AuthGen + 1,
		Disabled:      true,
		PolicyVersion: u.PolicyVersion,
	}
	delete(r.usersByID, userID)
	delete(r.userIDByKey, u.Username)

	deletedSessions := make(map[int64]struct{})
	for sid, sess := range r.sessionsByID {
		if sess.UserID == userID {
			delete(r.sessionsByID, sid)
			deletedSessions[sid] = struct{}{}
		}
	}
	if len(deletedSessions) > 0 {
		for h, sid := range r.sessionByToken {
			if _, ok := deletedSessions[sid]; ok {
				delete(r.sessionByToken, h)
			}
		}
	}
	return st, nil
}

func (r *MemoryRepository) CreateSession(_ context.Context, session Session, tokenHash []byte) (Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.usersByID[session.UserID]; !ok {
		return Session{}, ErrNotFound
	}
	hashKey := hex.EncodeToString(tokenHash)
	if _, exists := r.sessionByToken[hashKey]; exists {
		return Session{}, ErrConflict
	}

	s := session.Clone()
	if s.ID <= 0 {
		r.nextSessionID++
		s.ID = r.nextSessionID
	} else if s.ID > r.nextSessionID {
		r.nextSessionID = s.ID
	}

	r.sessionsByID[s.ID] = s
	r.sessionByToken[hashKey] = s.ID
	return s.Clone(), nil
}

func (r *MemoryRepository) GetSessionByTokenHash(_ context.Context, tokenHash []byte) (Session, User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	hashKey := hex.EncodeToString(tokenHash)
	sessID, ok := r.sessionByToken[hashKey]
	if !ok {
		return Session{}, User{}, ErrNotFound
	}
	sess, ok := r.sessionsByID[sessID]
	if !ok {
		return Session{}, User{}, ErrNotFound
	}
	user, ok := r.usersByID[sess.UserID]
	if !ok {
		return Session{}, User{}, ErrNotFound
	}
	return sess.Clone(), user.Clone(), nil
}

func (r *MemoryRepository) ListUserSessions(_ context.Context, userID int64, now time.Time) ([]Session, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]Session, 0)
	for _, s := range r.sessionsByID {
		if s.UserID == userID && s.RevokedAt == nil && s.ExpiresAt.After(now) {
			out = append(out, s.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastSeenAt.Equal(out[j].LastSeenAt) {
			return out[i].LastSeenAt.After(out[j].LastSeenAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (r *MemoryRepository) CountActiveSessions(_ context.Context, userID int64, now time.Time) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	count := 0
	for _, s := range r.sessionsByID {
		if s.UserID == userID && s.RevokedAt == nil && s.ExpiresAt.After(now) {
			count++
		}
	}
	return count, nil
}

func (r *MemoryRepository) TouchSession(_ context.Context, sessionID int64, seenAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	s, ok := r.sessionsByID[sessionID]
	if !ok {
		return ErrNotFound
	}
	s.LastSeenAt = seenAt.UTC()
	r.sessionsByID[sessionID] = s
	return nil
}

func (r *MemoryRepository) RevokeSession(_ context.Context, sessionID int64, revokedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	s, ok := r.sessionsByID[sessionID]
	if !ok {
		return ErrNotFound
	}
	if s.RevokedAt == nil {
		t := revokedAt.UTC()
		s.RevokedAt = &t
		r.sessionsByID[sessionID] = s
	}
	return nil
}

func (r *MemoryRepository) RecordRevocation(_ context.Context, entry RevocationEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.revocations = append(r.revocations, entry)
	return nil
}

func (r *MemoryRepository) DeleteUserRevocations(_ context.Context, userID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	kept := r.revocations[:0]
	for _, e := range r.revocations {
		if e.Scope == RevocationUser && e.TargetID == userID {
			continue
		}
		kept = append(kept, e)
	}
	r.revocations = kept
	return nil
}

func (r *MemoryRepository) ListActiveRevocations(_ context.Context, now time.Time) ([]RevocationEntry, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]RevocationEntry, 0, len(r.revocations))
	for _, e := range r.revocations {
		if e.ExpiresAt.After(now) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (r *MemoryRepository) PruneRevocations(_ context.Context, now time.Time) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	kept := r.revocations[:0]
	var pruned int64
	for _, e := range r.revocations {
		if e.ExpiresAt.After(now) {
			kept = append(kept, e)
		} else {
			pruned++
		}
	}
	r.revocations = kept
	return pruned, nil
}

func (r *MemoryRepository) PruneExpiredSessions(_ context.Context, now time.Time) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	cutoff := now.UTC()
	var pruned int64
	prunedIDs := make(map[int64]struct{})
	for id, s := range r.sessionsByID {
		if s.ExpiresAt.Before(cutoff) {
			delete(r.sessionsByID, id)
			prunedIDs[id] = struct{}{}
			pruned++
			if pruned >= sessionPruneBatchLimit {
				break
			}
		}
	}
	if len(prunedIDs) > 0 {
		for hashKey, id := range r.sessionByToken {
			if _, ok := prunedIDs[id]; ok {
				delete(r.sessionByToken, hashKey)
			}
		}
	}
	return pruned, nil
}

var (
	_ Repository    = (*MemoryRepository)(nil)
	_ SessionPruner = (*MemoryRepository)(nil)
)
