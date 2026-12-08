package backuppg

import (
	"context"
	"io"
	"slices"

	"github.com/moooyo/goby/internal/backupformat"
)

// ValidateDump checks a generated custom archive through the same bounded
// pg_restore decoder and COPY grammar used by Restore. It consumes archive from
// its current position without closing it. Callers must rewind before later
// packaging and must not publish a generated backup if this check fails.
//
// This preflight verifies encoded and expanded byte limits, row limits, complete
// table/sequence grammar, and snapshot row counts without opening a database.
// It is not a replacement for restoration's fingerprints, constraints, sequence
// consumer checks, trusted migrations, or application finalizer.
func ValidateDump(ctx context.Context, archive io.Reader, facts backupformat.SourceFacts, options Options) error {
	if archive == nil {
		return ErrConfiguration
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	options, err := normalizeOptions(options)
	if err != nil {
		return err
	}
	catalog, _, err := archiveCatalog(facts, options)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()
	if err := checkRestoreVersionForMajor(ctx, options, pgMajorFromVersionNum(facts.PostgreSQLVersionNum)); err != nil {
		return err
	}
	expected := make(map[string]int64, len(facts.Tables))
	for _, table := range facts.Tables {
		expected[table.Name] = table.Rows
	}
	return decodeCommand(ctx, options, archive, func(decoded io.Reader) error {
		return decodeValidateRows(ctx, decoded, catalog, expected, DecodeOptions{MaxBytes: options.MaxDumpBytes,
			AllowEmptyManagedArtwork: factsOmitManagedArtwork(facts)})
	})
}

func sameMigrations(a, b []backupformat.MigrationFact) bool {
	return (a == nil) == (b == nil) && slices.Equal(a, b)
}

func sameTables(a, b []backupformat.TableFact) bool {
	return (a == nil) == (b == nil) && slices.Equal(a, b)
}

// Both preflight and restoration accept the same compiled catalog and source
// compatibility facts. No archive-provided name or SQL becomes a destination.
func archiveCatalog(facts backupformat.SourceFacts, options Options) (Catalog, []backupformat.MigrationFact, error) {
	pgMajor := pgMajorFromVersionNum(facts.PostgreSQLVersionNum)
	if facts.DatabaseSchema != options.Schema || !SupportedPGMajor(pgMajor) || facts.ProbeVersion < 1 || facts.ProbeVersion > options.ProbeVersion {
		return Catalog{}, nil, ErrArchive
	}
	catalog, migrations, err := loadCatalogForMajor(facts.SchemaVersion, pgMajor, options.Schema)
	if err != nil {
		return Catalog{}, nil, err
	}
	if facts.SchemaSHA256 != catalog.SHA256 || !sameMigrations(facts.MigrationChecksums, migrations) || len(facts.Tables) != len(catalog.Tables) {
		return Catalog{}, nil, ErrArchive
	}
	for index, table := range catalog.Tables {
		if facts.Tables[index].Name != table.Name || facts.Tables[index].Rows < 0 {
			return Catalog{}, nil, ErrArchive
		}
	}
	return catalog, migrations, nil
}
