package pg

import (
	"regexp"
	"strings"
	"testing"
)

func TestEmbeddedCleanRoomSchema(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) != 1 || migrations[0].Version != 1 {
		t.Fatalf("expected 1 migration v1, got %d", len(migrations))
	}
	sql := migrations[0].SQL

	// Verify RFC v1.2 clean-room invariants on the SQL itself.
	for _, forbidden := range []string{"ticks", "EnableAllFolders", "is_hidden", "notification_journal_state", "auth_epoch", "catalog_epoch", "UNLOGGED"} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("clean-room schema contains forbidden legacy token %q", forbidden)
		}
	}

	re := regexp.MustCompile(`CREATE TABLE IF NOT EXISTS ([a-z_]+)`)
	matches := re.FindAllStringSubmatch(sql, -1)
	tables := make(map[string]bool, len(matches))
	for _, m := range matches {
		tables[m[1]] = true
	}

	required := []string{
		"users", "user_library_grants", "auth_sessions", "revocations",
		"libraries", "catalog_items", "catalog_orderings",
		"media_versions", "media_assets", "media_streams", "media_attachments", "media_markers",
		"collections", "collection_entries", "collection_shares",
		"catalog_metadata", "entities", "item_entities",
		"user_item_state", "jobs", "compute_workers",
	}
	for _, tbl := range required {
		if !tables[tbl] {
			t.Errorf("missing required RFC v1.2 table %q", tbl)
		}
	}
}
