package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/bus"
)

type plainRepoWrapper struct {
	Repository
}

func TestUTF8PrefixUpperBound(t *testing.T) {
	tests := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"abc", "abd", true},
		{"viewer-1", "viewer-2", true},
		{"퟿", "", true}, // skips UTF-16 surrogate gap
		{"a\U0010FFFF", "b", true},
		{"\U0010FFFF", "", false},
	}
	for _, tc := range tests {
		got, ok := utf8PrefixUpperBound(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("utf8PrefixUpperBound(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestListUsersPageCursorPaginationSearchAndFilters(t *testing.T) {
	ctx := context.Background()
	repo := NewMemoryRepository()
	svc := NewService(repo, nil, WithBcryptCost(bcrypt.MinCost))
	defer svc.Close()

	seed := []CreateUserInput{
		{Username: "admin-root", Password: "pw1", Role: RoleAdmin, AllowedLibraries: []int64{1}},
		{Username: "Alice", Password: "pw2", Role: RoleUser, AllowedLibraries: []int64{2, 3}},
		{Username: "alice:tv", Password: "pw3", Role: RoleUser, Disabled: true},
		{Username: "alicia", Password: "pw4", Role: RoleUser},
		{Username: "bob", Password: "pw5", Role: RoleAdmin, Disabled: true},
		{Username: "charlie", Password: "pw6", Role: RoleUser},
	}
	for _, in := range seed {
		if _, err := svc.CreateUser(ctx, in); err != nil {
			t.Fatalf("CreateUser(%q): %v", in.Username, err)
		}
	}

	// 1. Traverse all users with exact-multiple limit=2: 3 pages, zero trailing empty page.
	var seenIDs []int64
	cursor := ""
	pages := 0
	for {
		page, err := svc.ListUsersPage(ctx, ListUsersFilter{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatalf("ListUsersPage page %d: %v", pages, err)
		}
		if page.Limit != 2 {
			t.Fatalf("page.Limit = %d, want 2", page.Limit)
		}
		for _, u := range page.Users {
			seenIDs = append(seenIDs, u.ID)
		}
		pages++
		if !page.HasMore {
			if page.NextCursor != "" {
				t.Fatalf("expected empty NextCursor when HasMore=false, got %q", page.NextCursor)
			}
			break
		}
		if page.NextCursor == "" {
			t.Fatalf("expected non-empty NextCursor when HasMore=true")
		}
		cursor = page.NextCursor
	}
	if pages != 3 {
		t.Fatalf("pages = %d, want 3", pages)
	}
	if !slices.Equal(seenIDs, []int64{1, 2, 3, 4, 5, 6}) {
		t.Fatalf("seenIDs = %v, want [1 2 3 4 5 6]", seenIDs)
	}

	// 2. Case-insensitive prefix search across multiple pages (including colon in username).
	var searchNames []string
	searchCursor := ""
	for {
		page, err := svc.ListUsersPage(ctx, ListUsersFilter{
			Query:  "ALI",
			Limit:  2,
			Cursor: searchCursor,
		})
		if err != nil {
			t.Fatalf("ListUsersPage search: %v", err)
		}
		for _, u := range page.Users {
			searchNames = append(searchNames, u.Username)
		}
		if !page.HasMore {
			break
		}
		searchCursor = page.NextCursor
	}
	if !slices.Equal(searchNames, []string{"Alice", "alice:tv", "alicia"}) {
		t.Fatalf("searchNames = %v, want [Alice alice:tv alicia]", searchNames)
	}

	// 3. Role and disabled status filters.
	disabledTrue := true
	disabledFalse := false
	disabledPage, err := svc.ListUsersPage(ctx, ListUsersFilter{Disabled: &disabledTrue})
	if err != nil {
		t.Fatalf("ListUsersPage disabled: %v", err)
	}
	if len(disabledPage.Users) != 2 || disabledPage.Users[0].Username != "alice:tv" || disabledPage.Users[1].Username != "bob" {
		t.Fatalf("unexpected disabled users: %+v", disabledPage.Users)
	}

	activeAdmins, err := svc.ListUsersPage(ctx, ListUsersFilter{Role: RoleAdmin, Disabled: &disabledFalse})
	if err != nil {
		t.Fatalf("ListUsersPage active admins: %v", err)
	}
	if len(activeAdmins.Users) != 1 || activeAdmins.Users[0].Username != "admin-root" {
		t.Fatalf("unexpected active admins: %+v", activeAdmins.Users)
	}

	// 4. Limit clamping to MaxListUsersLimit.
	clamped, err := svc.ListUsersPage(ctx, ListUsersFilter{Limit: MaxListUsersLimit + 500})
	if err != nil {
		t.Fatalf("ListUsersPage clamped: %v", err)
	}
	if clamped.Limit != MaxListUsersLimit {
		t.Fatalf("clamped.Limit = %d, want %d", clamped.Limit, MaxListUsersLimit)
	}

	// 5. Invalid and mismatched cursors return ErrInvalidCursor.
	browsePage1, err := svc.ListUsersPage(ctx, ListUsersFilter{Limit: 1})
	if err != nil || browsePage1.NextCursor == "" {
		t.Fatalf("browsePage1 = (%+v, %v)", browsePage1, err)
	}
	searchPage1, err := svc.ListUsersPage(ctx, ListUsersFilter{Query: "ali", Limit: 1})
	if err != nil || searchPage1.NextCursor == "" {
		t.Fatalf("searchPage1 = (%+v, %v)", searchPage1, err)
	}
	badFilters := []ListUsersFilter{
		{Cursor: "%%%not-base64%%%"},
		{Cursor: encodeUserIDCursor(0)},
		{Query: "ali", Cursor: browsePage1.NextCursor}, // browse cursor used with search query
		{Cursor: searchPage1.NextCursor},               // search cursor used without query
		{Query: "bob", Cursor: searchPage1.NextCursor}, // search cursor prefix mismatch
	}
	for i, bf := range badFilters {
		if _, err := svc.ListUsersPage(ctx, bf); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("badFilters[%d] err = %v, want ErrInvalidCursor", i, err)
		}
	}

	// 6. Fallback when Repository does not implement UserPager.
	fallbackSvc := NewService(plainRepoWrapper{Repository: repo}, nil)
	defer fallbackSvc.Close()
	fbPage, err := fallbackSvc.ListUsersPage(ctx, ListUsersFilter{Query: "ali", Limit: 2})
	if err != nil {
		t.Fatalf("fallback ListUsersPage: %v", err)
	}
	if len(fbPage.Users) != 2 || !fbPage.HasMore || fbPage.NextCursor == "" {
		t.Fatalf("unexpected fallback page: %+v", fbPage)
	}
}

// syntheticIncrementalRepo simulates PostgreSQL's MVCC xid8 + snapshot xmin
// incremental reconciliation contract without requiring a live PG server.
type syntheticIncrementalRepo struct {
	*MemoryRepository

	simMu          sync.Mutex
	nextXID        uint64
	inFlightXID    uint64 // when > 0, snapshot xmin is pinned at inFlightXID and rows with this xid are hidden
	stateXID       map[int64]uint64
	hiddenState    map[int64]UserAuthState
	failNext       error
	failActiveRevs error
	fullPasses     int
	incPasses      int
	scannedRows    int
}

func newSyntheticIncrementalRepo() *syntheticIncrementalRepo {
	return &syntheticIncrementalRepo{
		MemoryRepository: NewMemoryRepository(),
		nextXID:          100,
		stateXID:         make(map[int64]uint64),
		hiddenState:      make(map[int64]UserAuthState),
	}
}

func (r *syntheticIncrementalRepo) commitState(userID int64, st UserAuthState) uint64 {
	r.simMu.Lock()
	defer r.simMu.Unlock()
	xid := r.nextXID
	r.nextXID++
	r.stateXID[userID] = xid
	r.MemoryRepository.mu.Lock()
	if u, ok := r.MemoryRepository.usersByID[userID]; ok {
		u.AuthGen = st.AuthGen
		u.Disabled = st.Disabled
		u.PolicyVersion = st.PolicyVersion
		r.MemoryRepository.usersByID[userID] = u
	}
	r.MemoryRepository.mu.Unlock()
	return xid
}

func (r *syntheticIncrementalRepo) beginUncommitted(userID int64, st UserAuthState) uint64 {
	r.simMu.Lock()
	defer r.simMu.Unlock()
	xid := r.nextXID
	r.nextXID++
	r.inFlightXID = xid
	r.hiddenState[userID] = st
	return xid
}

func (r *syntheticIncrementalRepo) commitUncommitted(userID int64) {
	r.simMu.Lock()
	defer r.simMu.Unlock()
	st, ok := r.hiddenState[userID]
	if !ok {
		return
	}
	xid := r.inFlightXID
	delete(r.hiddenState, userID)
	r.inFlightXID = 0
	r.stateXID[userID] = xid
	r.MemoryRepository.mu.Lock()
	if u, exists := r.MemoryRepository.usersByID[userID]; exists {
		u.AuthGen = st.AuthGen
		u.Disabled = st.Disabled
		u.PolicyVersion = st.PolicyVersion
		r.MemoryRepository.usersByID[userID] = u
	}
	r.MemoryRepository.mu.Unlock()
}

func (r *syntheticIncrementalRepo) ListActiveRevocations(ctx context.Context, now time.Time) ([]RevocationEntry, error) {
	r.simMu.Lock()
	err := r.failActiveRevs
	r.failActiveRevs = nil
	r.simMu.Unlock()
	if err != nil {
		return nil, err
	}
	return r.MemoryRepository.ListActiveRevocations(ctx, now)
}

func (r *syntheticIncrementalRepo) reconcileStates(ctx context.Context, cache *RevocationCache, full bool) (uint64, bool, error) {
	r.simMu.Lock()
	if r.failNext != nil {
		err := r.failNext
		r.failNext = nil
		r.simMu.Unlock()
		return 0, false, err
	}
	xmin := r.nextXID
	if r.inFlightXID > 0 && r.inFlightXID < xmin {
		xmin = r.inFlightXID
	}
	prevWatermark, hasPrev := cache.reconcileCursor()
	incremental := !full && hasPrev && prevWatermark > 0
	if incremental && xmin < prevWatermark {
		// XID regression -> fall back to full recovery immediately.
		cache.resetReconcileCursor()
		incremental = false
	}
	if incremental {
		r.incPasses++
	} else {
		r.fullPasses++
	}
	stateXID := make(map[int64]uint64, len(r.stateXID))
	for k, v := range r.stateXID {
		stateXID[k] = v
	}
	r.simMu.Unlock()

	all, err := r.MemoryRepository.ListUserAuthStates(ctx)
	if err != nil {
		return 0, false, err
	}
	recheckSet := make(map[int64]struct{})
	for _, id := range cache.explicitUserIDs() {
		recheckSet[id] = struct{}{}
	}
	var batch []UserAuthState
	for _, st := range all {
		nonDefault := st.Disabled || st.AuthGen != 1 || st.PolicyVersion != 1
		_, recheck := recheckSet[st.UserID]
		if incremental {
			txid := stateXID[st.UserID]
			if (nonDefault && txid >= prevWatermark) || recheck {
				batch = append(batch, st)
			}
		} else if nonDefault || recheck {
			batch = append(batch, st)
		}
	}
	r.simMu.Lock()
	r.scannedRows += len(batch)
	r.simMu.Unlock()

	cache.LoadUserAuthStates(batch)
	return xmin, xmin > 0, nil
}

func TestIncrementalAuthStateReconciliationMonotonicAndFullRecovery(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	repo := newSyntheticIncrementalRepo()
	memBus := bus.NewMemoryBus("test-node")
	svc := NewService(repo, memBus, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer svc.Close()

	// Seed 20 users with dense non-default policy_version=4 (simulating dense population).
	for i := 1; i <= 20; i++ {
		u, err := svc.CreateUser(ctx, CreateUserInput{
			Username: fmt.Sprintf("viewer-%d", i),
			Password: "secret",
			Role:     RoleUser,
		})
		if err != nil {
			t.Fatalf("CreateUser %d: %v", i, err)
		}
		repo.commitState(u.ID, UserAuthState{UserID: u.ID, AuthGen: 1, Disabled: false, PolicyVersion: 4})
	}

	// 1. Initial WarmRevocations runs full pass (scans all 20 non-default users).
	if err := svc.WarmRevocations(ctx); err != nil {
		t.Fatalf("initial WarmRevocations: %v", err)
	}
	if repo.fullPasses != 1 || repo.incPasses != 0 || repo.scannedRows != 20 {
		t.Fatalf("after initial pass: full=%d inc=%d scanned=%d", repo.fullPasses, repo.incPasses, repo.scannedRows)
	}

	// 2. Idle incremental pass scans 0 rows!
	if err := svc.WarmRevocations(ctx); err != nil {
		t.Fatalf("idle WarmRevocations: %v", err)
	}
	if repo.fullPasses != 1 || repo.incPasses != 1 || repo.scannedRows != 20 {
		t.Fatalf("after idle incremental pass: full=%d inc=%d scanned=%d", repo.fullPasses, repo.incPasses, repo.scannedRows)
	}

	// 3. Uncommitted Tx A (user 5) holds xmin back while Tx B (user 6) commits!
	repo.beginUncommitted(5, UserAuthState{UserID: 5, AuthGen: 2, Disabled: true, PolicyVersion: 4})
	repo.commitState(6, UserAuthState{UserID: 6, AuthGen: 2, Disabled: true, PolicyVersion: 4})

	if err := svc.WarmRevocations(ctx); err != nil {
		t.Fatalf("WarmRevocations during uncommitted Tx A: %v", err)
	}
	// User 6 is already revoked immediately, user 5 not yet committed.
	if !svc.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: 6, AuthGen: 1, PolicyVersion: 4}, now) {
		t.Fatal("expected committed user 6 to be revoked immediately")
	}
	if svc.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: 5, AuthGen: 1, PolicyVersion: 4}, now) {
		t.Fatal("expected uncommitted user 5 not yet revoked")
	}

	// Now Tx A commits! Because watermark stayed at xmin (Tx A's xid), next incremental pass MUST see user 5!
	repo.commitUncommitted(5)
	if err := svc.WarmRevocations(ctx); err != nil {
		t.Fatalf("WarmRevocations after Tx A commit: %v", err)
	}
	if !svc.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: 5, AuthGen: 1, PolicyVersion: 4}, now) {
		t.Fatal("expected previously in-flight user 5 to be caught on next incremental pass")
	}

	// 4. Stale explicit user revocation on untouched user 7 is still cleared by recheck.
	svc.RevocationCache().Record(RevocationEntry{
		Scope:     RevocationUser,
		TargetID:  7,
		ExpiresAt: now.Add(time.Hour),
	})
	if !svc.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: 7, AuthGen: 1, PolicyVersion: 4}, now) {
		t.Fatal("expected explicit revocation to block user 7")
	}
	if err := svc.WarmRevocations(ctx); err != nil {
		t.Fatalf("WarmRevocations recheck: %v", err)
	}
	if svc.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: 7, AuthGen: 1, PolicyVersion: 4}, now) {
		t.Fatal("expected recheck to clear stale explicit user revocation on enabled user 7")
	}

	// 5. Failed ListActiveRevocations must NOT advance watermark.
	wmBeforeFail, _ := svc.RevocationCache().reconcileCursor()
	repo.commitState(8, UserAuthState{UserID: 8, AuthGen: 2, Disabled: true, PolicyVersion: 4})
	repo.failActiveRevs = errors.New("transient revocation read error")
	if err := svc.WarmRevocations(ctx); err == nil {
		t.Fatal("expected WarmRevocations to fail when ListActiveRevocations fails")
	}
	wmAfterFail, _ := svc.RevocationCache().reconcileCursor()
	if wmAfterFail != wmBeforeFail {
		t.Fatalf("watermark advanced on failed WarmRevocations: got %d, want %d", wmAfterFail, wmBeforeFail)
	}

	// 6. XID regression (simulated backup restore) triggers automatic full pass!
	repo.simMu.Lock()
	repo.nextXID = 50 // strictly below wmBeforeFail
	repo.simMu.Unlock()
	fullBefore := repo.fullPasses
	if err := svc.WarmRevocations(ctx); err != nil {
		t.Fatalf("WarmRevocations after XID regression: %v", err)
	}
	if repo.fullPasses != fullBefore+1 {
		t.Fatalf("expected XID regression to trigger full pass; fullPasses=%d, want %d", repo.fullPasses, fullBefore+1)
	}

	// 7. TopicEpochReset forces full recovery, and if interrupted, next pass also runs full!
	repo.failNext = errors.New("temporary outage during epoch reset")
	if err := memBus.Publish(ctx, bus.TopicEpochReset, bus.EpochResetPayload{Reason: "test_reset"}); err != nil {
		t.Fatalf("Publish TopicEpochReset: %v", err)
	}
	if _, hasWM := svc.RevocationCache().reconcileCursor(); hasWM {
		t.Fatal("expected failed TopicEpochReset full recovery to leave watermark cleared")
	}
	fullBeforeRecovery := repo.fullPasses
	if err := svc.WarmRevocations(ctx); err != nil {
		t.Fatalf("recovery WarmRevocations: %v", err)
	}
	if repo.fullPasses != fullBeforeRecovery+1 {
		t.Fatalf("expected full pass after failed TopicEpochReset; fullPasses=%d, want %d", repo.fullPasses, fullBeforeRecovery+1)
	}
	// Monotonic check: user 5 (auth_gen=2, disabled=true) remains revoked after full recovery.
	if !svc.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: 5, AuthGen: 1, PolicyVersion: 4}, now) {
		t.Fatal("expected monotonic disabled state for user 5 to survive full recovery")
	}
}
