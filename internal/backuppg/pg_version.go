package backuppg

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// defaultPGMajor is the default registered PostgreSQL major version used by
// legacy single-version catalog helpers and test fixtures.
const defaultPGMajor = 17

// PGVersionProfile describes the tool banner, archive dump header, fixed
// pg_restore preamble, and embedded catalog conventions for a supported
// PostgreSQL major version.
type PGVersionProfile struct {
	Major            int
	RestorePreamble  []string
	toolVersionRegex *regexp.Regexp
}

// supportedPGProfiles registers every PostgreSQL major version that has
// compiled embedded schema catalogs and verified pg_restore output grammar.
//
// Fixed output state for PostgreSQL 17 follows REL_17_STABLE's
// src/bin/pg_dump/pg_backup_archiver.c, _doSetFixedOutputState. These statements
// are checked and discarded; the destination connection sets its own state.
var supportedPGProfiles = map[int]PGVersionProfile{
	17: {
		Major: 17,
		RestorePreamble: []string{
			"SET statement_timeout = 0;",
			"SET lock_timeout = 0;",
			"SET idle_in_transaction_session_timeout = 0;",
			"SET transaction_timeout = 0;",
			"SET client_encoding = 'UTF8';",
			"SET standard_conforming_strings = on;",
			"SELECT pg_catalog.set_config('search_path', '', false);",
			"SET check_function_bodies = false;",
			"SET xmloption = content;",
			"SET client_min_messages = warning;",
			"SET row_security = off;",
		},
		toolVersionRegex: compilePGToolVersionRegex(17),
	},
}

func compilePGToolVersionRegex(major int) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf(`^(pg_dump|pg_restore) \(PostgreSQL\) %d\.[0-9]+(?:\.[0-9]+)?(?: \([^\r\n]*\))?\n?$`, major))
}

// LookupPGProfile returns a defensive copy of the registered profile for major.
func LookupPGProfile(major int) (PGVersionProfile, bool) {
	profile, ok := supportedPGProfiles[major]
	if !ok {
		return PGVersionProfile{}, false
	}
	profile.RestorePreamble = slices.Clone(profile.RestorePreamble)
	return profile, true
}

// SupportedPGMajor reports whether major is registered in supportedPGProfiles.
func SupportedPGMajor(major int) bool {
	_, ok := supportedPGProfiles[major]
	return ok
}

// CatalogFilename returns the embedded catalog path for a schema version and
// PostgreSQL major version.
func CatalogFilename(schemaVersion, major int) string {
	return fmt.Sprintf("catalogs/schema-%d-postgresql-%d.json", schemaVersion, major)
}

// MatchPreamble reports whether lines exactly equal this profile's fixed
// pg_restore preamble statements in order.
func (p PGVersionProfile) MatchPreamble(lines []string) bool {
	if len(p.RestorePreamble) == 0 || len(lines) != len(p.RestorePreamble) {
		return false
	}
	return slices.Equal(lines, p.RestorePreamble)
}

// MatchPreambleStream consumes and verifies this profile's fixed pg_restore
// preamble statements from next in order.
func (p PGVersionProfile) MatchPreambleStream(next func() (string, error)) error {
	if len(p.RestorePreamble) == 0 || next == nil {
		return ErrArchive
	}
	for _, expected := range p.RestorePreamble {
		line, err := next()
		if err != nil {
			return err
		}
		if line != expected {
			return ErrArchive
		}
	}
	return nil
}

// MatchToolVersion reports whether output is a canonical `--version` banner
// for name ("pg_dump" or "pg_restore") matching this profile's major version.
func (p PGVersionProfile) MatchToolVersion(name string, output []byte) bool {
	if name != "pg_dump" && name != "pg_restore" {
		return false
	}
	regex := p.toolVersionRegex
	if regex == nil {
		if p.Major < 1 {
			return false
		}
		regex = compilePGToolVersionRegex(p.Major)
	}
	return regex.Match(output) && strings.HasPrefix(string(output), name+" ")
}

func matchSupportedToolVersion(name string, output []byte) (PGVersionProfile, bool) {
	for _, profile := range supportedPGProfiles {
		if profile.MatchToolVersion(name, output) {
			profile.RestorePreamble = slices.Clone(profile.RestorePreamble)
			return profile, true
		}
	}
	return PGVersionProfile{}, false
}

// parseDumpVersionHeader validates a pg_restore header version line such as
// "-- Dumped from database version 17.11 (Debian ...)" and returns the
// registered profile for its PostgreSQL major version.
func parseDumpVersionHeader(line, prefix string) (PGVersionProfile, bool) {
	rest, ok := strings.CutPrefix(line, prefix)
	if !ok {
		return PGVersionProfile{}, false
	}
	majorText, version, ok := strings.Cut(rest, ".")
	if !ok || len(majorText) == 0 || len(majorText) > 3 || majorText[0] == '0' {
		return PGVersionProfile{}, false
	}
	for i := range majorText {
		if majorText[i] < '0' || majorText[i] > '9' {
			return PGVersionProfile{}, false
		}
	}
	major, err := strconv.Atoi(majorText)
	if err != nil {
		return PGVersionProfile{}, false
	}
	profile, ok := LookupPGProfile(major)
	if !ok {
		return PGVersionProfile{}, false
	}
	minor, vendor, found := strings.Cut(version, " ")
	if len(minor) == 0 || len(minor) > 5 {
		return PGVersionProfile{}, false
	}
	for i := range minor {
		if minor[i] < '0' || minor[i] > '9' {
			return PGVersionProfile{}, false
		}
	}
	if !found {
		return profile, true
	}
	if len(vendor) < 3 || len(vendor) > 256 || vendor[0] != '(' || vendor[len(vendor)-1] != ')' {
		return PGVersionProfile{}, false
	}
	for i := range vendor {
		if vendor[i] < 32 || vendor[i] > 126 {
			return PGVersionProfile{}, false
		}
	}
	return profile, true
}

func pgMajorFromVersionNum(versionNum int) int {
	if versionNum <= 0 {
		return 0
	}
	return versionNum / 10000
}
