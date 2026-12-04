package database

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ThemeReservedItemSQL returns a complete boolean expression for an existing
// items alias in the caller's trusted schema search path. Path comparisons are
// exact, including case and literal LIKE metacharacters; a directory marker
// also hides its entire descendant subtree. The alias is an internal SQL alias,
// never an item identifier or a client-supplied fragment.
func ThemeReservedItemSQL(alias string) string {
	return reservedPathItemSQL(alias, "theme_reserved_paths", "theme_reserved")
}

// reservedPathItemSQL partitions reserved path matching by leading slash
// segments so PostgreSQL can hash-join on (root_id, leading segments) instead
// of evaluating a cross-product against every reservation in a library root.
func reservedPathItemSQL(alias, table, suffix string) string {
	top, nested := reservedPathExistsClauses(alias, table, suffix)
	return `(` + top + ` OR ` + nested + `)`
}

// notReservedPathItemSQL emits top-level ANDed NOT EXISTS clauses rather than
// NOT (EXISTS OR EXISTS) so PostgreSQL pulls both up into Hash Anti Joins.
func notReservedPathItemSQL(alias, table, suffix string) string {
	top, nested := reservedPathExistsClauses(alias, table, suffix)
	return `(NOT ` + top + ` AND NOT ` + nested + `)`
}

func reservedPathExistsClauses(alias, table, suffix string) (string, string) {
	item := pgx.Identifier{alias}.Sanitize()
	top := pgx.Identifier{alias + "_" + suffix + "_top"}.Sanitize()
	nested := pgx.Identifier{alias + "_" + suffix}.Sanitize()
	topClause := `EXISTS (SELECT 1 FROM ` + table + ` AS ` + top +
		` WHERE ` + top + `.root_id = ` + item + `.root_id` +
		` AND strpos(` + top + `.relative_path, '/') = 0` +
		` AND split_part(` + top + `.relative_path, '/', 1) COLLATE "C" = split_part(` + item + `.relative_path, '/', 1) COLLATE "C"` +
		` AND (` + item + `.relative_path COLLATE "C" = ` + top + `.relative_path` +
		` OR (` + top + `.is_directory AND starts_with(` + item + `.relative_path, ` + top + `.relative_path || '/'))))`
	nestedClause := `EXISTS (SELECT 1 FROM ` + table + ` AS ` + nested +
		` WHERE ` + nested + `.root_id = ` + item + `.root_id` +
		` AND strpos(` + nested + `.relative_path, '/') > 0` +
		` AND split_part(` + nested + `.relative_path, '/', 1) COLLATE "C" = split_part(` + item + `.relative_path, '/', 1) COLLATE "C"` +
		` AND split_part(` + nested + `.relative_path, '/', 2) COLLATE "C" = split_part(` + item + `.relative_path, '/', 2) COLLATE "C"` +
		` AND (` + item + `.relative_path COLLATE "C" = ` + nested + `.relative_path` +
		` OR (` + nested + `.is_directory AND starts_with(` + item + `.relative_path, ` + nested + `.relative_path || '/'))))`
	return topClause, nestedClause
}

// ThemeOrdinaryItemSQL preserves schema 26 visibility for historical archives.
// Current-schema catalog reads must use CatalogOrdinaryItemSQL instead.
func ThemeOrdinaryItemSQL(alias string) string {
	item, link := pgx.Identifier{alias}.Sanitize(), pgx.Identifier{alias + "_theme_membership"}.Sanitize()
	return `(NOT EXISTS (SELECT 1 FROM item_theme_resources AS ` + link + ` WHERE ` + link + `.resource_item_id = ` + item + `.id)
		AND ` + notReservedPathItemSQL(alias, "theme_reserved_paths", "theme_reserved") + `)`
}

// ThemeDirectItemSQL preserves schema 26 direct visibility. Current-schema
// reads must use CatalogDirectItemSQL and independently enforce authorization.
func ThemeDirectItemSQL(alias string) string {
	return `(` + ThemeOrdinaryItemSQL(alias) + ` OR ` + themeResourceItemSQL(alias, true) + `)`
}

// Use one cross-row shape for direct reads and backup/restore validation.
// Inactive history retains its parent/library and reserved resource identity,
// even after its owner moves to another root or ceases to be ordinary. Those
// owner eligibility checks remain mandatory for every active association.
func themeResourceItemSQL(alias string, activeOnly bool) string {
	return themeResourceItemSQLWithSemantics(alias, activeOnly, false, ThemeOrdinaryItemSQL)
}

func themeResourceItemSQLWithSemantics(alias string, activeOnly, combined bool, ownerOrdinarySQL func(string) string) string {
	item := pgx.Identifier{alias}.Sanitize()
	link := pgx.Identifier{alias + "_theme_link"}.Sanitize()
	ownerAlias, rootAlias := alias+"_theme_owner", alias+"_theme_root"
	owner, root := pgx.Identifier{ownerAlias}.Sanitize(), pgx.Identifier{rootAlias}.Sanitize()
	active := ""
	if activeOnly {
		active = ` AND ` + link + `.active`
	}
	ordinary := ownerOrdinarySQL(ownerAlias)
	exclusive := ""
	if combined {
		extra := pgx.Identifier{alias + "_theme_extra_conflict"}.Sanitize()
		exclusive = ` AND NOT EXISTS (SELECT 1 FROM item_extra_resources AS ` + extra +
			` WHERE ` + extra + `.resource_item_id = ` + item + `.id)`
	}
	return `(EXISTS (SELECT 1 FROM item_theme_resources AS ` + link +
		` JOIN items AS ` + owner + ` ON ` + owner + `.id = ` + link + `.owner_item_id
		JOIN library_roots AS ` + root + ` ON ` + root + `.id = ` + item + `.root_id
		WHERE ` + link + `.resource_item_id = ` + item + `.id` + active +
		` AND ` + item + `.id <> ` + owner + `.id AND NOT ` + item + `.is_folder
		AND ((` + link + `.kind = 'song' AND ` + item + `.type = 'Audio')
		OR (` + link + `.kind = 'video' AND ` + item + `.type = 'Video'))
		AND ` + owner + `.library_id = ` + item + `.library_id AND ` + root + `.library_id = ` + item + `.library_id
		AND ` + item + `.parent_id = ` + owner + `.id
		AND (NOT ` + link + `.active OR ((` + owner + `.root_id = ` + item + `.root_id OR (` + owner + `.id = ` + item + `.library_id
		AND ` + owner + `.type = 'CollectionFolder' AND ` + owner + `.is_folder))
		AND ` + ordinary + `)) AND ` + ThemeReservedItemSQL(alias) + exclusive + `))`
}

// ErrThemeState means the schema's referential constraints do not suffice to
// prove complete owner mapping or valid cross-row resource classification.
var ErrThemeState = errors.New("incomplete or inconsistent theme state")

// ValidateThemeState reads the caller's transaction without allocating IDs or
// repairing rows. Callers must first verify the schema and trusted search path.
// Old archives retain their original schema semantics until migration reaches
// version 26; they must not query tables that did not exist in their source.
func ValidateThemeState(ctx context.Context, tx pgx.Tx, version int64) error {
	if version < 26 {
		return nil
	}
	if tx == nil {
		return errors.New("theme state validation requires a transaction")
	}
	var valid bool
	resource := themeResourceItemSQL("resource_item", false)
	if version >= 27 {
		resource = ThemeResourceItemSQL("resource_item", false)
	}
	statement := `SELECT
		(SELECT count(*) FROM theme_owner_ids WHERE virtual_root AND item_id IS NULL) = 1
		AND (SELECT count(*) FROM theme_owner_ids) = (SELECT count(*) + 1 FROM items)
		AND NOT EXISTS (SELECT 1 FROM items AS mapped_item LEFT JOIN theme_owner_ids AS owner_id
		ON owner_id.item_id = mapped_item.id WHERE owner_id.id IS NULL)
		AND NOT EXISTS (SELECT 1 FROM item_theme_resources AS resource_link LEFT JOIN items AS resource_item
		ON resource_item.id = resource_link.resource_item_id WHERE resource_item.id IS NULL OR NOT ` + resource + `)`
	if err := tx.QueryRow(ctx, statement).Scan(&valid); err != nil {
		return fmt.Errorf("read theme semantic state: %w", err)
	}
	if !valid {
		return ErrThemeState
	}
	return nil
}
