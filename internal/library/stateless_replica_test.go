package library

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestStatelessReplicaCatalogScopeAndMediaSourceRootLane(t *testing.T) {
	t.Run("owned store resolves scope key from ownership", func(t *testing.T) {
		s := &Store{ownership: &scanOwnership{key: 42}}
		key, ok := s.effectiveCatalogScopeKey()
		if !ok || key != 42 {
			t.Fatalf("effectiveCatalogScopeKey() = (%d, %v), want (42, true)", key, ok)
		}
	})

	t.Run("stateless replica resolves scope key without ownership", func(t *testing.T) {
		s := &Store{
			statelessReplica: true,
			catalogScopeKey:  987654321,
			pool:             new(pgxpool.Pool),
			roots:            []approvedRoot{{path: "/media"}},
		}
		s.mediaSourceOwners.catalogScope = "postgres\x005432\x00987654321"

		key, ok := s.effectiveCatalogScopeKey()
		if !ok || key != 987654321 {
			t.Fatalf("effectiveCatalogScopeKey() = (%d, %v), want (987654321, true)", key, ok)
		}

		hint := mediaSourceRootHint{
			root:            libraryRoot{id: "root-1", allowedPath: "/media"},
			bindingRevision: 1,
		}
		laneKey, domain, err := s.mediaSourceRootLane(hint)
		if err != nil {
			t.Fatalf("mediaSourceRootLane() unexpected error: %v", err)
		}
		if laneKey.catalog != "postgres\x005432\x00987654321" || laneKey.id != "root-1" {
			t.Fatalf("mediaSourceRootLane() key = %+v, want catalog+root-1", laneKey)
		}
		if domain != "/media" {
			t.Fatalf("mediaSourceRootLane() domain = %q, want /media", domain)
		}
	})

	t.Run("stateless replica without scope key is unavailable", func(t *testing.T) {
		s := &Store{
			statelessReplica: true,
			pool:             new(pgxpool.Pool),
			roots:            []approvedRoot{{path: "/media"}},
		}
		if _, ok := s.effectiveCatalogScopeKey(); ok {
			t.Fatal("expected effectiveCatalogScopeKey() to be false when catalogScopeKey is 0")
		}
		hint := mediaSourceRootHint{
			root:            libraryRoot{id: "root-1", allowedPath: "/media"},
			bindingRevision: 1,
		}
		if _, _, err := s.mediaSourceRootLane(hint); err != ErrUnavailable {
			t.Fatalf("mediaSourceRootLane() err = %v, want ErrUnavailable", err)
		}
	})
}
