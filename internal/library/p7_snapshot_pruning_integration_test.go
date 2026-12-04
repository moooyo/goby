package library

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestP7SnapshotAuxiliaryPruningAndImmediateActivationOnInsert(t *testing.T) {
	ctx, fixturePool, store, owner, ids := playSessionFixture(t, 2)
	tracer := &sqlRecordTracer{}
	cfg := fixturePool.Config()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create traced pool: %v", err)
	}
	libraryIntegrationPoolCleanup(t, tracedPool)
	store.pool = tracedPool
	t.Cleanup(func() { store.pool = fixturePool })

	// 1. With empty theme/extra tables, QueryItems omits all 6 NOT EXISTS anti-joins
	//    and omits polymorphic ($1::boolean OR library_id = ANY($2)) for all-folder users.
	tracer.reset()
	tracer.enabled.Store(true)
	page, err := store.QueryItems(ctx, Query{
		UserID:           owner.UserID,
		Recursive:        true,
		IncludeItemTypes: []string{"Movie"},
		Limit:            10,
	})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("QueryItems failed: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("expected 2 movies, got %d", len(page.Items))
	}
	for _, sql := range tracer.snapshot() {
		if strings.Contains(sql, "FROM users WHERE id = $1") {
			continue
		}
		if strings.Contains(sql, "theme_reserved_paths") || strings.Contains(sql, "extra_reserved_paths") ||
			strings.Contains(sql, "item_theme_resources") || strings.Contains(sql, "item_extra_resources") {
			t.Fatalf("QueryItems did not prune empty auxiliary table predicates: %s", sql)
		}
		if strings.Contains(sql, "$1::boolean OR i.library_id = ANY($2::text[])") {
			t.Fatalf("QueryItems retained polymorphic all-folders predicate: %s", sql)
		}
	}

	// 2. Inserting a raw-SQL theme reservation immediately activates the full
	//    visibility predicate in the very next RepeatableRead snapshot with zero staleness.
	var rootID string
	if err := fixturePool.QueryRow(ctx, `SELECT r.id FROM library_roots r JOIN items i ON i.library_id = r.library_id WHERE i.id = $1 LIMIT 1`, ids[0]).Scan(&rootID); err != nil {
		t.Fatalf("read library root id: %v", err)
	}
	const relPath = "theme-reserved-movie.mkv"
	if _, err := fixturePool.Exec(ctx, `UPDATE items SET root_id = $1, relative_path = $2 WHERE id = $3`, rootID, relPath, ids[0]); err != nil {
		t.Fatalf("assign item root/path: %v", err)
	}
	if _, err := fixturePool.Exec(ctx, `INSERT INTO theme_reserved_paths(root_id, relative_path, is_directory) VALUES ($1, $2, false)`, rootID, relPath); err != nil {
		t.Fatalf("insert theme reservation: %v", err)
	}

	tracer.reset()
	tracer.enabled.Store(true)
	after, err := store.QueryItems(ctx, Query{
		UserID:           owner.UserID,
		Recursive:        true,
		IncludeItemTypes: []string{"Movie"},
		Limit:            10,
	})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("QueryItems after theme reservation failed: %v", err)
	}
	if len(after.Items) != 1 || after.Items[0].ID != ids[1] {
		t.Fatalf("expected reserved movie %s to be hidden immediately, got %+v", ids[0], after.Items)
	}
	sawThemeCheck := false
	for _, sql := range tracer.snapshot() {
		if strings.Contains(sql, "FROM users WHERE id = $1") {
			continue
		}
		if strings.Contains(sql, "theme_reserved_paths") {
			sawThemeCheck = true
		}
		if strings.Contains(sql, "extra_reserved_paths") {
			t.Fatalf("expected empty extra tables to remain pruned when only themes exist: %s", sql)
		}
	}
	if !sawThemeCheck {
		t.Fatalf("expected theme_reserved_paths predicate to re-activate after insert")
	}

	// 3. Clearing theme_reserved_paths and inserting into extra_reserved_paths
	//    immediately activates extra visibility filtering too.
	if _, err := fixturePool.Exec(ctx, `DELETE FROM theme_reserved_paths`); err != nil {
		t.Fatalf("delete theme reservation: %v", err)
	}
	if _, err := fixturePool.Exec(ctx, `INSERT INTO extra_reserved_paths(root_id, relative_path, is_directory) VALUES ($1, $2, false)`, rootID, relPath); err != nil {
		t.Fatalf("insert extra reservation: %v", err)
	}
	tracer.reset()
	tracer.enabled.Store(true)
	afterExtra, err := store.QueryItems(ctx, Query{
		UserID:           owner.UserID,
		Recursive:        true,
		IncludeItemTypes: []string{"Movie"},
		Limit:            10,
	})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("QueryItems after extra reservation failed: %v", err)
	}
	if len(afterExtra.Items) != 1 || afterExtra.Items[0].ID != ids[1] {
		t.Fatalf("expected extra-reserved movie %s to be hidden immediately, got %+v", ids[0], afterExtra.Items)
	}
	sawExtraCheck := false
	for _, sql := range tracer.snapshot() {
		if strings.Contains(sql, "FROM users WHERE id = $1") {
			continue
		}
		if strings.Contains(sql, "extra_reserved_paths") {
			sawExtraCheck = true
			break
		}
	}
	if !sawExtraCheck {
		t.Fatalf("expected extra_reserved_paths predicate to activate after insert")
	}
}
