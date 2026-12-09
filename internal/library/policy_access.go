package library

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library/policyeval"
)

func unrestrictedLibraryAccess() libraryAccess {
	return libraryAccess{all: true, administrator: true, folders: []string{}, canPlay: true}
}

func readUserLibraryAccess(ctx context.Context, tx pgx.Tx, userID string) (libraryAccess, error) {
	var administrator bool
	var raw []byte
	if err := tx.QueryRow(ctx, "SELECT is_administrator, policy FROM users WHERE id=$1", userID).Scan(&administrator, &raw); err != nil {
		return libraryAccess{}, fmt.Errorf("read current aggregate policy: %w", err)
	}
	access, err := parseLibraryPolicy(raw)
	if err != nil {
		return libraryAccess{}, err
	}
	access.userID, access.administrator = userID, administrator
	if administrator {
		access.all = true
	}
	return access, nil
}

// policySQLString encodes data as an explicit PostgreSQL escape string. Policy
// predicates never concatenate an unescaped account value into executable SQL.
func policySQLString(value string) string {
	return policyeval.SQLString(value)
}

func policySQLArray(values []string) string {
	return policyeval.SQLArray(values)
}

// policySQLParameters binds data for one statement. Fixed semantic names reuse
// a placeholder when the same policy also protects an auxiliary owner. A nil
// builder preserves the literal SQL used by existing non-playback consumers.
type policySQLParameters struct {
	arguments []any
	positions map[string]string
}

func (parameters *policySQLParameters) toEval() *policyeval.SQLParameters {
	if parameters == nil {
		return nil
	}
	return &policyeval.SQLParameters{
		Arguments: parameters.arguments,
		Positions: parameters.positions,
	}
}

func (parameters *policySQLParameters) syncFromEval(eval *policyeval.SQLParameters) {
	if parameters != nil && eval != nil {
		parameters.arguments = eval.Arguments
		parameters.positions = eval.Positions
	}
}

func (parameters *policySQLParameters) bind(name, cast string, value any) string {
	eval := parameters.toEval()
	pos := eval.Bind(name, cast, value)
	parameters.syncFromEval(eval)
	return pos
}

func (parameters *policySQLParameters) text(name, value string) string {
	eval := parameters.toEval()
	pos := eval.Text(name, value)
	parameters.syncFromEval(eval)
	return pos
}

func (parameters *policySQLParameters) array(name string, values []string) string {
	eval := parameters.toEval()
	pos := eval.Array(name, values)
	parameters.syncFromEval(eval)
	return pos
}

func (parameters *policySQLParameters) integer(name string, value int) string {
	eval := parameters.toEval()
	pos := eval.Integer(name, value)
	parameters.syncFromEval(eval)
	return pos
}

func managedContentPolicy(policy identity.ManagedPolicy) policyeval.ContentPolicy {
	return policyeval.ContentPolicy{
		ExcludedSubFolders:         policy.ExcludedSubFolders,
		MaxParentalRating:          policy.MaxParentalRating,
		AllowTagOrRating:           policy.AllowTagOrRating,
		BlockedTags:                policy.BlockedTags,
		IsTagBlockingModeInclusive: policy.IsTagBlockingModeInclusive,
		IncludeTags:                policy.IncludeTags,
		BlockUnratedItems:          policy.BlockUnratedItems,
	}
}

func (access libraryAccess) evalScope() policyeval.AccessScope {
	return policyeval.AccessScope{
		All:              access.all,
		Folders:          access.folders,
		UserID:           access.userID,
		Administrator:    access.administrator,
		NoCollections:    access.noCollections,
		AllowPlaylists:   access.policy.AllowsFeature(identity.FeaturePlaylists),
		AllowCollections: access.policy.AllowsFeature(identity.FeatureCollections),
		Policy:           managedContentPolicy(access.policy),
	}
}

// itemPolicySQLWithParameters is the single item authorization predicate used
// before counts, paging, projections, user-state writes, and opening any media
// resource. Only package-owned SQL aliases may be supplied. A collection's own
// ACL never grants access to the source items it references.
func (access libraryAccess) itemPolicySQLWithParameters(alias string, parameters *policySQLParameters) string {
	eval := parameters.toEval()
	sql := policyeval.ItemPolicySQL(access.evalScope(), alias, collectionLibraryID, staleEpisodePairPolicySQL, eval)
	parameters.syncFromEval(eval)
	return sql
}

// policyHasUnrestrictedContent reports whether policy imposes none of the five
// content-filtering restrictions (excluded subfolders, parental rating ceiling,
// unrated item blocks, blocked tags, or required include tags).
func policyHasUnrestrictedContent(policy identity.ManagedPolicy) bool {
	return policyeval.HasUnrestrictedContent(managedContentPolicy(policy))
}

func (access libraryAccess) hasUnrestrictedContentPolicy() bool {
	return policyHasUnrestrictedContent(access.policy)
}

// hasShareablePolicySQL reports whether the SQL emitted for access contains no
// per-user or per-folder literals and is therefore safe to share across all
// users in pgx's per-connection prepared statement cache without memory bloat.
func (access libraryAccess) hasShareablePolicySQL() bool {
	return policyeval.HasShareablePolicySQL(access.evalScope())
}

// hasShareableParameterizedPolicySQL reports whether SQL emitted using
// policySQLParameters contains no per-user or per-folder literals and is safe
// to cache across all users even when collections exist.
func (access libraryAccess) hasShareableParameterizedPolicySQL() bool {
	return policyeval.HasShareableParameterizedPolicySQL(access.evalScope())
}

// withoutCollections returns a copy of access that omits collection ACL checks.
// Only use on queries whose type predicate already excludes Playlist and BoxSet.
func (access libraryAccess) withoutCollections() libraryAccess {
	access.noCollections = true
	return access
}

func (access libraryAccess) ordinaryItemVisibilitySQL(alias string) string {
	if access.noThemes && access.noExtras {
		return database.CatalogPathVisibleSQL(alias)
	}
	if access.noExtras {
		return "(" + database.CatalogPathVisibleSQL(alias) + " AND " + database.ThemeOrdinaryItemSQL(alias) + ")"
	}
	return ordinaryItemSQL(alias)
}

func (access libraryAccess) directItemVisibilitySQL(alias string) string {
	if access.noThemes && access.noExtras {
		return database.CatalogPathVisibleSQL(alias)
	}
	return directItemSQL(alias)
}

func (access libraryAccess) ordinarySQL(alias string) string {
	return access.ordinarySQLWithParameters(alias, nil)
}

func (access libraryAccess) ordinarySQLWithParameters(alias string, parameters *policySQLParameters) string {
	return "(" + access.ordinaryItemVisibilitySQL(alias) + " AND " + access.itemPolicySQLWithParameters(alias, parameters) + ")"
}

func (access libraryAccess) directSQL(alias string) string {
	return access.directSQLWithParameters(alias, nil)
}

func (access libraryAccess) directSQLWithParameters(alias string, parameters *policySQLParameters) string {
	return access.directSQLForResources(alias, true, true, parameters)
}

func (access libraryAccess) directSQLWithFlagsAndParameters(alias, flagsAlias string, parameters *policySQLParameters) string {
	hasExtra := !access.noExtras
	hasTheme := !access.noThemes
	visibility := access.directItemVisibilitySQL(alias)
	if hasExtra || hasTheme {
		visibility = directItemWithFlagsSQL(alias, flagsAlias)
	}
	parts := make([]string, 0, 4)
	parts = append(parts, visibility, access.itemPolicySQLWithParameters(alias, parameters))
	if hasExtra {
		parts = append(parts, `(`+flagsAlias+`.no_extras OR NOT EXISTS (
		SELECT 1 FROM item_extra_resources policy_extra JOIN items policy_owner ON policy_owner.id=policy_extra.owner_item_id
		WHERE policy_extra.resource_item_id=`+alias+`.id AND policy_extra.active AND NOT `+access.itemPolicySQLWithParameters("policy_owner", parameters)+`))`)
	}
	if hasTheme {
		parts = append(parts, `(`+flagsAlias+`.no_themes OR NOT EXISTS (
		SELECT 1 FROM item_theme_resources policy_theme JOIN items policy_owner ON policy_owner.id=policy_theme.owner_item_id
		WHERE policy_theme.resource_item_id=`+alias+`.id AND policy_theme.active AND NOT `+access.itemPolicySQLWithParameters("policy_owner", parameters)+`))`)
	}
	return "(" + strings.Join(parts, " AND ") + ")"
}

// directSQLForResources retains full owner-policy checks whenever any target
// row can be an active extra or theme resource in the current snapshot, and
// omits provably empty owner subqueries otherwise.
func (access libraryAccess) directSQLForResources(alias string, hasExtra, hasTheme bool, parameters *policySQLParameters) string {
	if access.noExtras {
		hasExtra = false
	}
	if access.noThemes {
		hasTheme = false
	}
	parts := make([]string, 0, 4)
	parts = append(parts, access.directItemVisibilitySQL(alias), access.itemPolicySQLWithParameters(alias, parameters))
	if hasExtra {
		parts = append(parts, `NOT EXISTS (
		SELECT 1 FROM item_extra_resources policy_extra JOIN items policy_owner ON policy_owner.id=policy_extra.owner_item_id
		WHERE policy_extra.resource_item_id=`+alias+`.id AND policy_extra.active AND NOT `+access.itemPolicySQLWithParameters("policy_owner", parameters)+`)`)
	}
	if hasTheme {
		parts = append(parts, `NOT EXISTS (
		SELECT 1 FROM item_theme_resources policy_theme JOIN items policy_owner ON policy_owner.id=policy_theme.owner_item_id
		WHERE policy_theme.resource_item_id=`+alias+`.id AND policy_theme.active AND NOT `+access.itemPolicySQLWithParameters("policy_owner", parameters)+`)`)
	}
	return "(" + strings.Join(parts, " AND ") + ")"
}

// scopeSQL also protects nested parent projections and folder count subqueries.
func (access libraryAccess) scopeSQL(statement string) string {
	return access.scopeSQLWithParameters(statement, nil)
}

func (access libraryAccess) scopeSQLWithParameters(statement string, parameters *policySQLParameters) string {
	return policyeval.RewriteScopeAliases(statement, ordinaryItemSQL, func(alias string) string {
		return access.ordinarySQLWithParameters(alias, parameters)
	})
}

func (access libraryAccess) itemColumnsSQL() string {
	return access.scopeSQL(itemColumns)
}

func parseLibraryPolicy(data []byte) (libraryAccess, error) {
	policy, err := identity.ParseRuntimePolicy(data)
	if err != nil {
		return libraryAccess{}, ErrForbidden
	}
	return libraryAccessFromPolicy(policy), nil
}

func libraryAccessFromPolicy(policy identity.ManagedPolicy) libraryAccess {
	return libraryAccess{all: policy.EnableAllFolders, folders: append([]string{}, policy.EnabledFolders...), canPlay: policy.EnableMediaPlayback && policy.AllowsFeature(identity.FeaturePlayback), policy: policy}
}
