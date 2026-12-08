package database

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
)

// ErrMigrationIntegrity means the embedded SQL inventory differs from the
// reviewed publication manifest. It does not describe a database history hash.
var ErrMigrationIntegrity = errors.New("embedded migrations differ from the published manifest")

type publishedMigration struct {
	version int64
	name    string
	sha256  string
}

// Digests are never regenerated from the SQL being checked. Published entries
// are immutable; a new migration requires a reviewed manifest append.
// Existing schema_migrations rows contain no execution digest, so this manifest
// checks this release's SQL bytes without inventing historical evidence.
var publishedMigrations = [...]publishedMigration{
	{1, "0001_initial.sql", "b073b864220130464328037b64e29e9d7fe7a0a44d0960fdd8b8bf3f7d60bd7a"},
	{2, "0002_activity_counts_and_session_indexes.sql", "3383dd5110eac3f97d15947c7775b33fe098407892a0481d776d807279ffa771"},
	{3, "0003_catalog_epoch_nowplaying_triggers.sql", "a3d4f62fdda6eb1ce0cfe9d8d46bd69c00bcd5b63ddbbfd905d2f98cdde6343e"},
	{4, "0004_browse_latest_collections_perf_indexes.sql", "09d31bf28aea202e744aced1042dd6843b7565a7dc94634b1abddcbc8a832ef4"},
}

func validatePublishedMigrations(available []migration) error {
	if len(available) != len(publishedMigrations) {
		return fmt.Errorf("%w: unexpected SQL inventory", ErrMigrationIntegrity)
	}
	for index, expected := range publishedMigrations {
		item := available[index]
		if expected.version != int64(index+1) || item.version != expected.version || item.name != expected.name {
			return fmt.Errorf("%w: unexpected migration at version %d", ErrMigrationIntegrity, expected.version)
		}
		digest := sha256.Sum256([]byte(item.sql))
		if hex.EncodeToString(digest[:]) != expected.sha256 {
			return fmt.Errorf("%w: checksum mismatch at version %d", ErrMigrationIntegrity, expected.version)
		}
		available[index].sha256 = expected.sha256
	}
	return nil
}
