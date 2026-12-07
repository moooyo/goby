package library

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/identity"
)

func TestItemPolicySQLWithParametersEmitsNoLiterals(t *testing.T) {
	maxRating := 42
	makeAccess := func(suffix string) libraryAccess {
		return libraryAccess{
			userID:  "user-sentinel-" + suffix + "'\\id",
			all:     false,
			folders: []string{"folder-sentinel-" + suffix + "'\\a", "folder-sentinel-" + suffix + "-b"},
			policy: identity.ManagedPolicy{
				ExcludedSubFolders: []string{"excluded-sentinel-" + suffix + "'\\dir"},
				MaxParentalRating:  &maxRating,
				BlockUnratedItems:  []string{"unrated-sentinel-" + suffix},
				BlockedTags:        []string{"blocked-tag-sentinel-" + suffix + "'\\x"},
				IncludeTags:        []string{"include-tag-sentinel-" + suffix + "'\\y"},
			},
		}
	}

	first := makeAccess("one")
	paramsOne := &policySQLParameters{arguments: []any{"existing-arg-1"}}
	sqlOne := first.itemPolicySQLWithParameters("i", paramsOne)

	forbiddenLiterals := []string{
		first.userID,
		"user-sentinel-one",
		first.folders[0],
		first.folders[1],
		first.policy.ExcludedSubFolders[0],
		first.policy.BlockUnratedItems[0],
		first.policy.BlockedTags[0],
		first.policy.IncludeTags[0],
		strconv.Itoa(maxRating),
	}
	for _, literal := range forbiddenLiterals {
		if strings.Contains(sqlOne, literal) {
			t.Fatalf("parameterized itemPolicySQLWithParameters leaked literal %q in SQL:\n%s", literal, sqlOne)
		}
	}

	// Pre-seeded $1 must remain untouched and policy bindings must start at $2.
	if len(paramsOne.arguments) != 8 {
		t.Fatalf("expected 8 arguments (1 pre-seeded + 7 policy params), got %d: %#v", len(paramsOne.arguments), paramsOne.arguments)
	}
	if paramsOne.arguments[0] != "existing-arg-1" {
		t.Fatalf("expected pre-seeded arg at index 0, got %#v", paramsOne.arguments[0])
	}
	if !strings.Contains(sqlOne, "$2::text") || !strings.Contains(sqlOne, "$8::text[]") {
		t.Fatalf("expected positional parameters $2..$8 in SQL:\n%s", sqlOne)
	}

	// Reusing the same policySQLParameters for another alias must reuse placeholders
	// rather than appending duplicate arguments.
	argCountBeforeReuse := len(paramsOne.arguments)
	_ = first.itemPolicySQLWithParameters("policy_owner", paramsOne)
	if len(paramsOne.arguments) != argCountBeforeReuse {
		t.Fatalf("expected placeholder reuse across aliases, argument count grew from %d to %d", argCountBeforeReuse, len(paramsOne.arguments))
	}

	// Two distinct users/policies with the same restriction shape must emit
	// identical SQL text so pgx prepared statement caching stays bounded.
	second := makeAccess("two")
	paramsTwo := &policySQLParameters{arguments: []any{"existing-arg-2"}}
	sqlTwo := second.itemPolicySQLWithParameters("i", paramsTwo)
	if sqlOne != sqlTwo {
		t.Fatalf("expected identical SQL template for matching policy shapes:\nfirst:\n%s\nsecond:\n%s", sqlOne, sqlTwo)
	}

	// Inclusive tag blocking mode must bind BlockedTags via parameters too.
	inclusive := first
	inclusive.policy.IsTagBlockingModeInclusive = true
	inclusive.policy.IncludeTags = nil
	paramsInc := &policySQLParameters{}
	sqlInc := inclusive.itemPolicySQLWithParameters("i", paramsInc)
	if strings.Contains(sqlInc, inclusive.policy.BlockedTags[0]) || strings.Contains(sqlInc, "blocked-tag-sentinel") {
		t.Fatalf("inclusive tag blocking leaked literal tag in SQL:\n%s", sqlInc)
	}

	// Nil folders must bind an empty []string{} slice rather than SQL NULL.
	nilFolders := libraryAccess{userID: "user-nil-folders", all: false, folders: nil}
	paramsNil := &policySQLParameters{}
	_ = nilFolders.itemPolicySQLWithParameters("i", paramsNil)
	foundEmptySlice := false
	for _, arg := range paramsNil.arguments {
		if slice, ok := arg.([]string); ok && slice != nil && len(slice) == 0 {
			foundEmptySlice = true
		}
	}
	if !foundEmptySlice {
		t.Fatalf("expected nil folders to bind non-nil empty []string{}, got %#v", paramsNil.arguments)
	}
}

func TestPolicyHasUnrestrictedContent(t *testing.T) {
	zeroRating := 0
	pgRating := 5

	cases := []struct {
		name   string
		policy identity.ManagedPolicy
		want   bool
	}{
		{
			name:   "empty policy is unrestricted",
			policy: identity.ManagedPolicy{},
			want:   true,
		},
		{
			name: "non-content flags do not restrict content",
			policy: identity.ManagedPolicy{
				EnableAllFolders:           false,
				EnabledFolders:             []string{"lib-1"},
				EnableMediaPlayback:        false,
				EnableContentDeletion:      true,
				AllowTagOrRating:           true,
				IsTagBlockingModeInclusive: true,
				RestrictedFeatures:         []string{identity.FeaturePlaylists, identity.FeatureCollections},
			},
			want: true,
		},
		{
			name: "excluded subfolders restricts content",
			policy: identity.ManagedPolicy{
				ExcludedSubFolders: []string{"sub-1"},
			},
			want: false,
		},
		{
			name: "max parental rating restricts content",
			policy: identity.ManagedPolicy{
				MaxParentalRating: &pgRating,
			},
			want: false,
		},
		{
			name: "zero max parental rating restricts content",
			policy: identity.ManagedPolicy{
				MaxParentalRating: &zeroRating,
			},
			want: false,
		},
		{
			name: "block unrated items restricts content",
			policy: identity.ManagedPolicy{
				BlockUnratedItems: []string{"Movie"},
			},
			want: false,
		},
		{
			name: "blocked tags restricts content",
			policy: identity.ManagedPolicy{
				BlockedTags: []string{"Adults"},
			},
			want: false,
		},
		{
			name: "include tags restricts content",
			policy: identity.ManagedPolicy{
				IncludeTags: []string{"Family"},
			},
			want: false,
		},
		{
			name: "all five fields combined restrict content",
			policy: identity.ManagedPolicy{
				ExcludedSubFolders: []string{"sub-1"},
				MaxParentalRating:  &pgRating,
				BlockUnratedItems:  []string{"Movie"},
				BlockedTags:        []string{"Adults"},
				IncludeTags:        []string{"Family"},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := policyHasUnrestrictedContent(tc.policy); got != tc.want {
				t.Fatalf("policyHasUnrestrictedContent() = %v, want %v", got, tc.want)
			}
			access := libraryAccess{policy: tc.policy}
			if got := access.hasUnrestrictedContentPolicy(); got != tc.want {
				t.Fatalf("access.hasUnrestrictedContentPolicy() = %v, want %v", got, tc.want)
			}
			// Verify itemPolicySQLWithParameters takes the fast unrestricted branch
			// (no WITH RECURSIVE policy_ancestors) iff unrestricted.
			params := &policySQLParameters{}
			predicate := access.itemPolicySQLWithParameters("i", params)
			hasAncestry := strings.Contains(predicate, "policy_ancestors")
			if hasAncestry == tc.want {
				t.Fatalf("itemPolicySQLWithParameters ancestry presence=%v contradicts unrestricted=%v", hasAncestry, tc.want)
			}
		})
	}
}

func TestRuntimeEpochSQLConstants(t *testing.T) {
	if !strings.Contains(readRuntimeEpochsSQL, runtimeAuthEpochExprSQL) || !strings.Contains(readRuntimeEpochsSQL, runtimeCatalogEpochExprSQL) {
		t.Fatalf("readRuntimeEpochsSQL missing canonical epoch expressions: %s", readRuntimeEpochsSQL)
	}
	if !strings.Contains(readCatalogEpochSnapshotSQL, runtimeCatalogEpochExprSQL) {
		t.Fatalf("readCatalogEpochSnapshotSQL missing canonical catalog epoch expression: %s", readCatalogEpochSnapshotSQL)
	}
	if !slices.Contains([]string{
		"SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq",
	}, readCatalogEpochOnlySQL) {
		t.Fatalf("unexpected readCatalogEpochOnlySQL: %s", readCatalogEpochOnlySQL)
	}
}
