package library

import "github.com/moooyo/goby/internal/database"

// Ordinary enumeration excludes attachment roles, reserved paths, and items
// previously indexed inside system directories now excluded from scans.
func ordinaryItemSQL(alias string) string {
	return database.CatalogOrdinaryItemSQL(alias)
}

// Direct reads retain active, correctly owned auxiliary media without making it an
// ordinary catalog item. Callers still apply their existing subject policy.
func directItemSQL(alias string) string {
	return database.CatalogDirectItemSQL(alias)
}

// catalogAuxFlagsCTESQL evaluates once per statement snapshot whether the theme
// and extra auxiliary tables are completely empty. Because it shares the same
// MVCC snapshot as the enclosing SQL statement, callers can linearly skip
// per-row auxiliary subqueries without cross-statement epoch races.
const catalogAuxFlagsCTESQL = `cat_flags AS MATERIALIZED (
	SELECT
		NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)) AS no_themes,
		NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)) AS no_extras
)`

func ordinaryItemWithFlagsSQL(alias, flagsAlias string) string {
	return "((" + flagsAlias + ".no_themes AND " + flagsAlias + ".no_extras AND " +
		database.CatalogPathVisibleSQL(alias) + ") OR " + ordinaryItemSQL(alias) + ")"
}

func directItemWithFlagsSQL(alias, flagsAlias string) string {
	return "((" + flagsAlias + ".no_themes AND " + flagsAlias + ".no_extras AND " +
		database.CatalogPathVisibleSQL(alias) + ") OR " + directItemSQL(alias) + ")"
}
