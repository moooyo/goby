package identitygraph

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSetBasedContainerRollupRefreshSQLContracts(t *testing.T) {
	for _, want := range []string{
		"unnest($1::bigint[])",
		"unnest($2::bigint[])",
		"ORDER BY u.user_id ASC, c.container_id ASC",
		"pg_advisory_xact_lock",
	} {
		if !strings.Contains(lockUserContainerAdvisoryBatchSQL, want) {
			t.Errorf("lockUserContainerAdvisoryBatchSQL missing %q:\n%s", want, lockUserContainerAdvisoryBatchSQL)
		}
	}

	for _, want := range []string{
		"WHERE user_id = ANY($1::bigint[])",
		"AND container_id = ANY($2::bigint[])",
		"ORDER BY user_id ASC, container_id ASC, scheme ASC",
		"FOR UPDATE",
	} {
		if !strings.Contains(lockUserContainerStateRowsBatchSQL, want) {
			t.Errorf("lockUserContainerStateRowsBatchSQL missing %q:\n%s", want, lockUserContainerStateRowsBatchSQL)
		}
	}

	for _, want := range []string{
		"FROM unnest($1::bigint[]) AS uid",
		"FROM unnest($2::bigint[]) AS cid",
		"AND uis.user_id = ANY($1::bigint[])",
		"DELETE FROM user_container_state ucs",
		"INSERT INTO user_container_state (",
		"ORDER BY user_id ASC, container_id ASC, scheme ASC",
		"ON CONFLICT (user_id, container_id, scheme) DO UPDATE SET",
	} {
		if !strings.Contains(refreshUserContainerStateBatchSQL, want) {
			t.Errorf("refreshUserContainerStateBatchSQL missing %q:\n%s", want, refreshUserContainerStateBatchSQL)
		}
	}

	for _, want := range []string{"FROM unnest(", "ORDER BY u.user_id ASC", "ON CONFLICT (user_id, item_id) DO UPDATE"} {
		if !strings.Contains(mergeUserItemStateBatchSQL, want) {
			t.Fatalf("mergeUserItemStateBatchSQL missing %q:\n%s", want, mergeUserItemStateBatchSQL)
		}
	}
	for _, want := range []string{"FROM user_container_state", "FROM catalog_orderings", "JOIN user_item_state"} {
		if !strings.Contains(collectContainerAffectedUsersSQL, want) {
			t.Fatalf("collectContainerAffectedUsersSQL missing %q:\n%s", want, collectContainerAffectedUsersSQL)
		}
	}
}

func TestMergeUserPlaystatesAndMetadataUnion(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	watched := MergeUserPlaystates([]RawUserState{
		{UserID: 7, Watched: false, PositionMS: 45_000, PlayCount: 1, LastPlayedAt: &t1},
		{UserID: 7, Watched: true, PositionMS: 12_000, PlayCount: 2, Favorite: true, LastPlayedAt: &t2},
	})
	if !watched.Watched || watched.PositionMS != 0 || watched.PlayCount != 3 || !watched.Favorite {
		t.Fatalf("MergeUserPlaystates(watched) = %+v", watched)
	}

	unwatched := MergeUserPlaystates([]RawUserState{
		{UserID: 7, PositionMS: 45_000, PlayCount: 1, LastPlayedAt: &t1},
		{UserID: 7, PositionMS: 90_000, PlayCount: 2, LastPlayedAt: &t2},
	})
	if unwatched.Watched || unwatched.PositionMS != 90_000 || unwatched.PlayCount != 3 {
		t.Fatalf("MergeUserPlaystates(unwatched) = %+v", unwatched)
	}

	mergedMeta := MergeCatalogMetadata(
		&RawCatalogMetadata{
			Overview:     "Locked overview",
			Genres:       []string{"Sci-Fi"},
			Tags:         []string{"4K"},
			LockedFields: []string{"overview", "genres"},
		},
		[]RawCatalogMetadata{
			{
				Overview: "Source overview",
				Tagline:  "Inherited tagline",
				Genres:   []string{"Drama"},
				Tags:     []string{"hdr"},
			},
		},
	)
	if mergedMeta.Overview != "Locked overview" || mergedMeta.Tagline != "Inherited tagline" {
		t.Fatalf("unexpected mergedMeta text: %+v", mergedMeta)
	}
	if !slices.Equal(mergedMeta.Genres, []string{"Sci-Fi"}) {
		t.Fatalf("locked genres overwritten: %v", mergedMeta.Genres)
	}
	if !slices.Equal(mergedMeta.Tags, []string{"4k", "hdr"}) {
		t.Fatalf("merged tags = %v, want [4k hdr]", mergedMeta.Tags)
	}

	if got := mergeSortedUniqueIDs([]int64{5, 0, -1, 2}, []int64{2, 9, 1}); !slices.Equal(got, []int64{1, 2, 5, 9}) {
		t.Fatalf("mergeSortedUniqueIDs = %v, want [1 2 5 9]", got)
	}
}
