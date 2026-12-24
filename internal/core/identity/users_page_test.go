package identity

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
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
	pool := pgtest.Open(t)
	pgtest.SeedLibrary(t, pool, 1, "", "mixed", "")
	pgtest.SeedLibrary(t, pool, 2, "", "mixed", "")
	pgtest.SeedLibrary(t, pool, 3, "", "mixed", "")
	repo := NewPGRepository(pool)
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

func TestBuildListUsersPageQueryEmitsLiteralPartialIndexPredicates(t *testing.T) {
	disabledTrue := true
	disabledFalse := false

	sqlAdmin, argsAdmin := buildListUsersPageQuery(ListUsersFilter{Role: RoleAdmin, Limit: 20}, "", userPageCursor{}, false)
	if !strings.Contains(sqlAdmin, "role = 'admin'") {
		t.Fatalf("expected literal role = 'admin' in SQL:\n%s", sqlAdmin)
	}
	if len(argsAdmin) != 1 || argsAdmin[0] != 21 {
		t.Fatalf("argsAdmin = %v, want [21]", argsAdmin)
	}

	sqlDisabled, argsDisabled := buildListUsersPageQuery(ListUsersFilter{Disabled: &disabledTrue, Limit: 10}, "", userPageCursor{}, false)
	if !strings.Contains(sqlDisabled, "disabled = TRUE") {
		t.Fatalf("expected literal disabled = TRUE in SQL:\n%s", sqlDisabled)
	}
	if len(argsDisabled) != 1 || argsDisabled[0] != 11 {
		t.Fatalf("argsDisabled = %v, want [11]", argsDisabled)
	}

	sqlActiveUser, argsActiveUser := buildListUsersPageQuery(ListUsersFilter{Role: RoleUser, Disabled: &disabledFalse, Limit: 5}, "", userPageCursor{}, false)
	if !strings.Contains(sqlActiveUser, "role = 'user'") || !strings.Contains(sqlActiveUser, "disabled = FALSE") {
		t.Fatalf("expected literal role/disabled predicates in SQL:\n%s", sqlActiveUser)
	}
	if len(argsActiveUser) != 1 || argsActiveUser[0] != 6 {
		t.Fatalf("argsActiveUser = %v, want [6]", argsActiveUser)
	}
}
