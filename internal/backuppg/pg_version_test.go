package backuppg

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestPGVersionProfileLookupAndSupportedMajors(t *testing.T) {
	if !SupportedPGMajor(17) {
		t.Fatal("expected PostgreSQL 17 to be supported")
	}
	profile, ok := LookupPGProfile(17)
	if !ok || profile.Major != 17 || len(profile.RestorePreamble) == 0 {
		t.Fatalf("unexpected PostgreSQL 17 profile: %#v, ok=%v", profile, ok)
	}

	// Mutating the returned copy must not alter the package registry.
	originalFirst := profile.RestorePreamble[0]
	profile.RestorePreamble[0] = "SET ROLE attacker;"
	fresh, ok := LookupPGProfile(17)
	if !ok || fresh.RestorePreamble[0] != originalFirst {
		t.Fatal("LookupPGProfile did not return an isolated copy of RestorePreamble")
	}

	for _, unsupported := range []int{-1, 0, 15, 16, 18, 99} {
		if SupportedPGMajor(unsupported) {
			t.Fatalf("unsupported PostgreSQL major %d reported as supported", unsupported)
		}
		if got, ok := LookupPGProfile(unsupported); ok || got.Major != 0 || len(got.RestorePreamble) != 0 {
			t.Fatalf("LookupPGProfile(%d) = (%#v, %v), want zero value and false", unsupported, got, ok)
		}
	}
}

func TestPGVersionCatalogFilenameAndUnsupportedMajorRejection(t *testing.T) {
	for _, test := range []struct {
		schema int
		major  int
		want   string
	}{
		{4, 17, "catalogs/schema-4-postgresql-17.json"},
		{12, 18, "catalogs/schema-12-postgresql-18.json"},
		{1, 16, "catalogs/schema-1-postgresql-16.json"},
	} {
		if got := CatalogFilename(test.schema, test.major); got != test.want {
			t.Fatalf("CatalogFilename(%d, %d) = %q, want %q", test.schema, test.major, got, test.want)
		}
	}

	current := currentRecoveryVersion(t)
	if _, _, err := loadCatalogForMajor(current, 17, "public"); err != nil {
		t.Fatalf("loadCatalogForMajor(%d, 17) failed: %v", current, err)
	}
	for _, unsupported := range []int{16, 18} {
		if _, _, err := loadCatalogForMajor(current, unsupported, "public"); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("loadCatalogForMajor(%d, %d) = %v, want ErrUnsupported", current, unsupported, err)
		}
		if _, _, err := readCatalogBaselineForMajor(current, unsupported); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("readCatalogBaselineForMajor(%d, %d) = %v, want ErrUnsupported", current, unsupported, err)
		}
	}
}

func TestPGVersionProfilePreambleMatching(t *testing.T) {
	profile, ok := LookupPGProfile(17)
	if !ok {
		t.Fatal("missing PostgreSQL 17 profile")
	}

	valid := slices.Clone(profile.RestorePreamble)
	if !profile.MatchPreamble(valid) {
		t.Fatal("canonical PG17 preamble was rejected")
	}

	// Stream matcher accepts the exact sequence.
	index := 0
	if err := profile.MatchPreambleStream(func() (string, error) {
		if index >= len(valid) {
			return "", ErrArchive
		}
		line := valid[index]
		index++
		return line, nil
	}); err != nil {
		t.Fatalf("MatchPreambleStream rejected canonical PG17 preamble: %v", err)
	}

	// Reject truncated, extended, reordered, and mutated preambles.
	mutated := slices.Clone(valid)
	mutated[len(mutated)-1] = "SET ROLE administrator;"
	reordered := slices.Clone(valid)
	reordered[0], reordered[1] = reordered[1], reordered[0]
	for name, lines := range map[string][]string{
		"empty":     nil,
		"truncated": valid[:len(valid)-1],
		"extra":     append(slices.Clone(valid), "SET row_security = off;"),
		"mutated":   mutated,
		"reordered": reordered,
	} {
		t.Run(name, func(t *testing.T) {
			if profile.MatchPreamble(lines) {
				t.Fatalf("MatchPreamble accepted %s preamble", name)
			}
		})
	}

	// Stream matcher rejects wrong statement and propagates cancellation errors.
	pos := 0
	if err := profile.MatchPreambleStream(func() (string, error) {
		if pos >= len(mutated) {
			return "", ErrArchive
		}
		line := mutated[pos]
		pos++
		return line, nil
	}); !errors.Is(err, ErrArchive) {
		t.Fatalf("MatchPreambleStream mutated = %v, want ErrArchive", err)
	}
	if err := profile.MatchPreambleStream(func() (string, error) {
		return "", context.Canceled
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("MatchPreambleStream cancellation = %v, want context.Canceled", err)
	}

	// Zero-value profile rejects all preambles.
	var zero PGVersionProfile
	if zero.MatchPreamble(valid) {
		t.Fatal("zero-value profile accepted a preamble")
	}
	if err := zero.MatchPreambleStream(func() (string, error) { return "", nil }); !errors.Is(err, ErrArchive) {
		t.Fatalf("zero-value profile MatchPreambleStream = %v, want ErrArchive", err)
	}
}

func TestPGVersionProfileToolAndDumpHeaderMatching(t *testing.T) {
	for _, test := range []struct {
		name   string
		tool   string
		banner string
		want   bool
	}{
		{"pg_dump_upstream", "pg_dump", "pg_dump (PostgreSQL) 17.11\n", true},
		{"pg_dump_patch", "pg_dump", "pg_dump (PostgreSQL) 17.11.2", true},
		{"pg_restore_debian", "pg_restore", "pg_restore (PostgreSQL) 17.11 (Debian 17.11-1.pgdg120+1)\n", true},
		{"pg16_rejected", "pg_dump", "pg_dump (PostgreSQL) 16.11\n", false},
		{"pg18_rejected", "pg_restore", "pg_restore (PostgreSQL) 18.1\n", false},
		{"devel_rejected", "pg_dump", "pg_dump (PostgreSQL) 17devel\n", false},
		{"wrong_tool", "pg_dump", "pg_restore (PostgreSQL) 17.11\n", false},
		{"unknown_tool", "psql", "psql (PostgreSQL) 17.11\n", false},
		{"extra_line", "pg_dump", "pg_dump (PostgreSQL) 17.11\nextra", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			profile, got := matchSupportedToolVersion(test.tool, []byte(test.banner))
			if got != test.want {
				t.Fatalf("matchSupportedToolVersion(%q, %q) = %v, want %v", test.tool, test.banner, got, test.want)
			}
			if got && profile.Major != 17 {
				t.Fatalf("matched major = %d, want 17", profile.Major)
			}
		})
	}

	const prefix = "-- Dumped from database version "
	for _, test := range []struct {
		name string
		line string
		want bool
	}{
		{"pg17_plain", prefix + "17.5", true},
		{"pg17_vendor", prefix + "17.11 (Debian 17.11-1.pgdg12+1)", true},
		{"pg16_rejected", prefix + "16.11", false},
		{"pg18_rejected", prefix + "18.1", false},
		{"leading_zero", prefix + "017.11", false},
		{"missing_minor", prefix + "17.", false},
		{"devel_minor", prefix + "17.devel", false},
		{"vendor_tab", prefix + "17.11 (Debian\t17.11)", false},
	} {
		t.Run("header_"+test.name, func(t *testing.T) {
			profile, got := parseDumpVersionHeader(test.line, prefix)
			if got != test.want {
				t.Fatalf("parseDumpVersionHeader(%q) = %v, want %v", test.line, got, test.want)
			}
			if got && profile.Major != 17 {
				t.Fatalf("parsed major = %d, want 17", profile.Major)
			}
		})
	}

	for _, test := range []struct {
		num  int
		want int
	}{
		{170011, 17},
		{160004, 16},
		{180000, 18},
		{0, 0},
		{-10000, 0},
	} {
		if got := pgMajorFromVersionNum(test.num); got != test.want {
			t.Fatalf("pgMajorFromVersionNum(%d) = %d, want %d", test.num, got, test.want)
		}
	}
}
