package database_test

import (
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/database"
)

func TestMigrateRejectsRenamedHistoryBeforeSQL(t *testing.T) {
	ctx, pool := migrationTestPool(t)
	if err := database.Migrate(ctx, pool); err != nil {
		t.Fatalf("create published schema fixture: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO server_settings(key,value)
		VALUES ('migration-integrity-sentinel','preserve this value')`); err != nil {
		t.Fatalf("seed retained application row: %v", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE schema_migrations SET name = '0001_renamed.sql' WHERE version = 1"); err != nil {
		t.Fatalf("create invalid historical prefix fixture: %v", err)
	}
	historyBefore := migrationHistory(t, ctx, pool)
	var settingsBefore string
	if err := pool.QueryRow(ctx, "SELECT jsonb_agg(to_jsonb(s) ORDER BY key)::text FROM server_settings s").Scan(&settingsBefore); err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(ctx, pool); err == nil || !strings.Contains(err.Error(), "unexpected filename") {
		t.Fatalf("history must be rejected before attempting already-applied DDL: %v", err)
	}
	if after := migrationHistory(t, ctx, pool); after != historyBefore {
		t.Fatal("rejected migration filled or rewrote historical rows")
	}
	var settingsAfter string
	if err := pool.QueryRow(ctx, "SELECT jsonb_agg(to_jsonb(s) ORDER BY key)::text FROM server_settings s").Scan(&settingsAfter); err != nil || settingsAfter != settingsBefore {
		t.Fatalf("rejected migration changed application state: %v", err)
	}
}
