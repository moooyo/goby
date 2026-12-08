package identity_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/identity"
)

func TestStoreUserQueryHiddenSQLFastPathPagination(t *testing.T) {
	ctx, pool, store := identityTestStore(t)
	admin := bootstrapTestAdmin(t, ctx, store)
	_, actor := managedLogin(t, ctx, store, admin, "administrator-password", "emby")

	rating := 13
	type seedSpec struct {
		name      string
		policySQL string
		managed   *identity.ManagedPolicy
		disabled  bool
	}
	visibleManaged := identity.DefaultManagedPolicy()
	visibleManaged.IsHidden = false
	visibleManaged.EnableAllDevices = false
	visibleManaged.EnabledDevices = []string{"device-alpha", "device-bravo"}
	visibleManaged.BlockedTags = []string{"spoiler", "unrated-tag"}
	visibleManaged.BlockUnratedItems = []string{"Movie", "Series"}
	visibleManaged.MaxParentalRating = &rating

	hiddenManaged := identity.DefaultManagedPolicy()
	hiddenManaged.IsHidden = true
	hiddenManaged.EnabledDevices = []string{"device-1"}

	fixtures := []seedSpec{
		{name: "Fast A Empty", policySQL: `{}`},
		{name: "Fast B Explicit Visible", policySQL: `{"IsHidden":false}`},
		{name: "Fast C Explicit Hidden", policySQL: `{"IsHidden":true}`},
		{name: "Fast D Managed Visible", managed: &visibleManaged},
		{name: "Fast E Managed Hidden", managed: &hiddenManaged, disabled: true},
		{name: "Fast F Playback Fallback Visible", policySQL: `{"IsHidden":false,"EnableMediaPlayback":"bad"}`},
		{name: "Fast G NonBoolean Hidden", policySQL: `{"IsHidden":"false"}`},
		{name: "Fast H Null Hidden", policySQL: `null`, disabled: true},
		{name: "Fast I Array Hidden", policySQL: `[]`},
		{name: "Fast J Visible Disabled", policySQL: `{"IsHidden":false}`, disabled: true},
	}

	for _, fixture := range fixtures {
		user, err := store.CreateUser(ctx, fixture.name, "directory-password", false)
		if err != nil {
			t.Fatalf("create %q: %v", fixture.name, err)
		}
		if fixture.managed != nil {
			if _, err := store.UpdateManagedUser(ctx, actor, user.ID, identity.ManagedUserUpdate{
				Revision:   1,
				Name:       fixture.name,
				IsDisabled: fixture.disabled,
				Policy:     *fixture.managed,
			}); err != nil {
				t.Fatalf("update managed %q: %v", fixture.name, err)
			}
			continue
		}
		if _, err := pool.Exec(ctx, "UPDATE users SET policy=$2::jsonb, is_disabled=$3 WHERE id=$1", user.ID, fixture.policySQL, fixture.disabled); err != nil {
			t.Fatalf("seed %q: %v", fixture.name, err)
		}
	}

	hidden, visible := true, false
	disabled, enabled := true, false
	wantHidden := []string{
		"Fast C Explicit Hidden",
		"Fast E Managed Hidden",
		"Fast G NonBoolean Hidden",
		"Fast H Null Hidden",
		"Fast I Array Hidden",
	}
	wantVisible := []string{
		"Fast A Empty",
		"Fast B Explicit Visible",
		"Fast D Managed Visible",
		"Fast F Playback Fallback Visible",
		"Fast J Visible Disabled",
	}
	wantAll := []string{
		"Fast A Empty",
		"Fast B Explicit Visible",
		"Fast C Explicit Hidden",
		"Fast D Managed Visible",
		"Fast E Managed Hidden",
		"Fast F Playback Fallback Visible",
		"Fast G NonBoolean Hidden",
		"Fast H Null Hidden",
		"Fast I Array Hidden",
		"Fast J Visible Disabled",
	}

	for _, test := range []struct {
		name  string
		query identity.UserQuery
		want  []string
		total int64
	}{
		{"all nil filter", identity.UserQuery{NameStartsWithOrGreater: "Fast", Limit: 20}, wantAll, 10},
		{"hidden all", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &hidden, Limit: 20}, wantHidden, 5},
		{"visible all", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &visible, Limit: 20}, wantVisible, 5},
		{"hidden page 1", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &hidden, StartIndex: 0, Limit: 2}, wantHidden[0:2], 5},
		{"hidden page 2", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &hidden, StartIndex: 2, Limit: 2}, wantHidden[2:4], 5},
		{"hidden partial last page", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &hidden, StartIndex: 4, Limit: 2}, wantHidden[4:5], 5},
		{"hidden past end", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &hidden, StartIndex: 5, Limit: 2}, nil, 5},
		{"hidden count only", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &hidden, Limit: 0}, nil, 5},
		{"visible page 2", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &visible, StartIndex: 1, Limit: 3}, wantVisible[1:4], 5},
		{"visible count only", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &visible, Limit: 0}, nil, 5},
		{"visible descending page", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &visible, Descending: true, StartIndex: 1, Limit: 2}, []string{"Fast F Playback Fallback Visible", "Fast D Managed Visible"}, 5},
		{"hidden disabled", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &hidden, IsDisabled: &disabled, Limit: 20}, []string{"Fast E Managed Hidden", "Fast H Null Hidden"}, 2},
		{"visible enabled", identity.UserQuery{NameStartsWithOrGreater: "Fast", IsHidden: &visible, IsDisabled: &enabled, Limit: 20}, []string{"Fast A Empty", "Fast B Explicit Visible", "Fast D Managed Visible", "Fast F Playback Fallback Visible"}, 4},
		{"hidden lower bound", identity.UserQuery{NameStartsWithOrGreater: "Fast F", IsHidden: &hidden, Limit: 20}, []string{"Fast G NonBoolean Hidden", "Fast H Null Hidden", "Fast I Array Hidden"}, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertUserQueryReviewPage(t, ctx, store, actor, test.query, test.want, test.total)
		})
	}
}

func TestStoreUserQueryHiddenMixedCanonicalAndAmbiguousParity(t *testing.T) {
	ctx, pool, store := identityTestStore(t)
	admin := bootstrapTestAdmin(t, ctx, store)
	_, actor := managedLogin(t, ctx, store, admin, "administrator-password", "emby")

	oversized := `{"IsHidden":false,"Opaque":"` + strings.Repeat("x", identity.MaxManagedPolicyBytes) + `"}`
	fixtures := []struct {
		name     string
		policy   string
		disabled bool
	}{
		{"Parity 01 Empty", `{}`, false},
		{"Parity 02 Explicit False", `{"IsHidden":false}`, false},
		{"Parity 03 Explicit True", `{"IsHidden":true}`, false},
		{"Parity 04 Invalid Access", `{"IsHidden":false,"EnableRemoteAccess":null}`, true},
		{"Parity 05 Case Alias", `{"IsHidden":false,"ishidden":false}`, false},
		{"Parity 06 Valid Schedule", `{"IsHidden":false,"AccessSchedules":[{"DayOfWeek":"Everyday","StartHour":0,"EndHour":24}]}`, false},
		{"Parity 07 Invalid Schedule", `{"IsHidden":false,"AccessSchedules":[{"DayOfWeek":"Everyday","StartHour":12,"EndHour":6}]}`, false},
		{"Parity 08 Unknown Marker", `{"IsHidden":false,"OpaqueMarker":"visible-with-extra"}`, true},
		{"Parity 09 Unicode Tag", `{"IsHidden":false,"BlockedTags":["中文"]}`, false},
		{"Parity 10 Oversized", oversized, false},
		{"Parity 11 Null Policy", `null`, true},
	}

	allUsers := make([]identity.User, 0, len(fixtures))
	for _, fixture := range fixtures {
		user, err := store.CreateUser(ctx, fixture.name, "directory-password", false)
		if err != nil {
			t.Fatalf("create %q: %v", fixture.name, err)
		}
		if _, err := pool.Exec(ctx, "UPDATE users SET policy=$2::jsonb, is_disabled=$3 WHERE id=$1", user.ID, fixture.policy, fixture.disabled); err != nil {
			t.Fatalf("seed %q: %v", fixture.name, err)
		}
		reloaded, err := store.GetUser(ctx, user.ID)
		if err != nil {
			t.Fatalf("reload %q: %v", fixture.name, err)
		}
		allUsers = append(allUsers, reloaded)
	}

	boolFalse, boolTrue := false, true
	boolPtrs := []*bool{nil, &boolFalse, &boolTrue}
	for _, isHidden := range boolPtrs {
		for _, isDisabled := range boolPtrs {
			for _, descending := range []bool{false, true} {
				filtered := make([]identity.User, 0, len(allUsers))
				for _, user := range allUsers {
					if isDisabled != nil && user.IsDisabled != *isDisabled {
						continue
					}
					if isHidden != nil && identity.ProjectManagedPolicy(user.Policy).IsHidden != *isHidden {
						continue
					}
					filtered = append(filtered, user)
				}
				slices.SortFunc(filtered, func(a, b identity.User) int {
					cmp := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
					if cmp == 0 {
						cmp = strings.Compare(a.ID, b.ID)
					}
					if descending {
						return -cmp
					}
					return cmp
				})
				wantTotal := int64(len(filtered))

				for _, bounds := range []struct {
					start int
					limit int
				}{
					{0, 0},
					{0, 2},
					{1, 3},
					{len(filtered), 2},
					{0, 20},
				} {
					var wantNames []string
					if bounds.limit > 0 && bounds.start < len(filtered) {
						end := min(bounds.start+bounds.limit, len(filtered))
						for _, user := range filtered[bounds.start:end] {
							wantNames = append(wantNames, user.Name)
						}
					}
					assertUserQueryReviewPage(t, ctx, store, actor, identity.UserQuery{
						IsHidden:                isHidden,
						IsDisabled:              isDisabled,
						NameStartsWithOrGreater: "Parity",
						Descending:              descending,
						StartIndex:              bounds.start,
						Limit:                   bounds.limit,
					}, wantNames, wantTotal)
				}
			}
		}
	}
}
