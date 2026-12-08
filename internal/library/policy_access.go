package library

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/identity"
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
	return "E'" + strings.NewReplacer(`\`, `\\`, "'", "''").Replace(value) + "'"
}

func policySQLArray(values []string) string {
	quoted := make([]string, len(values))
	for index, value := range values {
		quoted[index] = policySQLString(value)
	}
	return "ARRAY[" + strings.Join(quoted, ",") + "]::text[]"
}

// policySQLParameters binds data for one statement. Fixed semantic names reuse
// a placeholder when the same policy also protects an auxiliary owner. A nil
// builder preserves the literal SQL used by existing non-playback consumers.
type policySQLParameters struct {
	arguments []any
	positions map[string]string
}

func (parameters *policySQLParameters) bind(name, cast string, value any) string {
	if position, exists := parameters.positions[name]; exists {
		return position
	}
	parameters.arguments = append(parameters.arguments, value)
	position := fmt.Sprintf("$%d::%s", len(parameters.arguments), cast)
	if parameters.positions == nil {
		parameters.positions = make(map[string]string)
	}
	parameters.positions[name] = position
	return position
}

func (parameters *policySQLParameters) text(name, value string) string {
	if parameters == nil {
		return policySQLString(value)
	}
	return parameters.bind(name, "text", value)
}

func (parameters *policySQLParameters) array(name string, values []string) string {
	if parameters == nil {
		return policySQLArray(values)
	}
	// ARRAY[] in the literal predicate is an empty array, never SQL NULL.
	if values == nil {
		values = []string{}
	}
	return parameters.bind(name, "text[]", values)
}

func (parameters *policySQLParameters) integer(name string, value int) string {
	if parameters == nil {
		return fmt.Sprint(value)
	}
	return parameters.bind(name, "integer", value)
}

// itemPolicySQLWithParameters is the single item authorization predicate used
// before counts, paging, projections, user-state writes, and opening any media
// resource. Only package-owned SQL aliases may be supplied. A collection's own
// ACL never grants access to the source items it references.
func (access libraryAccess) itemPolicySQLWithParameters(alias string, parameters *policySQLParameters) string {
	var conditions []string
	if access.noCollections {
		conditions = []string{"(" + alias + ".type NOT IN ('Playlist','BoxSet'))"}
	} else {
		user := ""
		if !access.administrator {
			user = parameters.text("user", access.userID)
		}
		conditions = []string{collectionAccessSQLWithUser(alias, user, access.administrator)}
	}
	if !access.policy.AllowsFeature(identity.FeaturePlaylists) {
		conditions = append(conditions, alias+".type <> 'Playlist'")
	}
	if !access.policy.AllowsFeature(identity.FeatureCollections) {
		conditions = append(conditions, alias+".type <> 'BoxSet'")
	}
	if !access.all {
		conditions = append(conditions, "("+alias+".library_id="+policySQLString(collectionLibraryID)+" OR "+alias+".library_id=ANY("+parameters.array("folders", access.folders)+"))")
	}
	if access.hasUnrestrictedContentPolicy() {
		return "(" + strings.Join(conditions, " AND ") + ")"
	}
	policy := access.policy
	// The visited set makes corrupt cycles terminate. Auxiliary resources inherit
	// their ordinary owner's restrictions through the same parent relationship.
	ancestry := `WITH RECURSIVE policy_ancestors AS (
		SELECT ` + alias + `.id, ` + alias + `.parent_id, ` + alias + `.library_id, ` + alias + `.path, 0 AS depth, ARRAY[` + alias + `.id] AS visited
		UNION ALL SELECT parent.id, parent.parent_id, parent.library_id, parent.path, child.depth+1, child.visited||parent.id
		FROM policy_ancestors child JOIN items parent ON parent.id=child.parent_id AND parent.library_id=child.library_id
		WHERE NOT parent.id=ANY(child.visited)
	) `
	ancestorConditions := []string{}
	const noPendingRatingOrTags = `(NOT EXISTS (SELECT 1 FROM policy_ancestors ancestor
		JOIN local_metadata_ingest pending ON pending.item_id=ancestor.id WHERE pending.import_nfo)
		AND NOT ` + staleEpisodePairPolicySQL + `)`
	// Pending local metadata is not evidence that a source or its ancestors
	// are unrated or untagged. An unrelated unrated category does not hide it.
	pendingMatchesAll := policy.MaxParentalRating != nil || len(policy.BlockedTags) != 0 || len(policy.IncludeTags) != 0
	if pendingMatchesAll {
		ancestorConditions = append(ancestorConditions, noPendingRatingOrTags)
	}
	if len(policy.ExcludedSubFolders) != 0 {
		excluded := parameters.array("excluded", policy.ExcludedSubFolders)
		ancestorConditions = append(ancestorConditions, "NOT EXISTS (SELECT 1 FROM policy_ancestors WHERE id=ANY("+excluded+") OR path=ANY("+excluded+"))")
	}
	tagMatch := func(name string, tags []string) string {
		return `EXISTS (SELECT 1 FROM policy_ancestors ancestor
			JOIN item_entities association ON association.item_id=ancestor.id
			JOIN catalog_entities tag ON tag.id=association.entity_id AND tag.kind='Tag'
			WHERE tag.normalized_name IN (SELECT lower(btrim(value)) FROM unnest(` + parameters.array(name, tags) + ") AS allowed(value)))"
	}
	// Explicit block lists are denials. Inclusive mode changes BlockedTags into
	// the allow list used by older clients; IncludeTags is the current allow list.
	if len(policy.BlockedTags) != 0 && !policy.IsTagBlockingModeInclusive {
		ancestorConditions = append(ancestorConditions, "NOT "+tagMatch("blocked_tags", policy.BlockedTags))
	}
	allowTags := append([]string{}, policy.IncludeTags...)
	if policy.IsTagBlockingModeInclusive {
		allowTags = append(allowTags, policy.BlockedTags...)
	}
	ratingConditions := []string{}
	if policy.MaxParentalRating != nil || len(policy.BlockUnratedItems) != 0 {
		// Materialize the nearest rating only when it is used. Multiple rating
		// predicates then share its metadata lookup and the same ancestry walk.
		ancestry = strings.TrimSpace(ancestry) + `, policy_rating AS MATERIALIZED (
			SELECT upper(btrim(COALESCE(metadata.effective, item.local_metadata)->>'OfficialRating')) AS value
			FROM policy_ancestors ancestor JOIN items item ON item.id=ancestor.id
			LEFT JOIN item_metadata_state metadata ON metadata.item_id=item.id
			WHERE NULLIF(btrim(COALESCE(metadata.effective,item.local_metadata)->>'OfficialRating'),'') IS NOT NULL
			ORDER BY ancestor.depth LIMIT 1
		) `
	}
	rating := "(SELECT value FROM policy_rating)"
	if policy.MaxParentalRating != nil {
		// Values are pinned by metadata-m5b-metadata-editor.json. Unknown rating
		// vocabularies cannot silently bypass a configured parental ceiling.
		value := "CASE " + rating + ` WHEN 'TV-Y' THEN 1 WHEN 'APPROVED' THEN 1 WHEN 'G' THEN 1 WHEN 'E' THEN 1 WHEN 'EC' THEN 1 WHEN 'TV-G' THEN 1
			WHEN 'TV-Y7' THEN 3 WHEN 'TV-Y7-FV' THEN 4 WHEN 'PG' THEN 5 WHEN 'TV-PG' THEN 5 WHEN 'PG-13' THEN 7 WHEN 'T' THEN 7
			WHEN 'TV-14' THEN 8 WHEN 'R' THEN 9 WHEN 'M' THEN 9 WHEN 'TV-MA' THEN 9 WHEN 'NC-17' THEN 10
			WHEN 'AO' THEN 15 WHEN 'RP' THEN 15 WHEN 'UR' THEN 15 WHEN 'X' THEN 15 WHEN 'XXX' THEN 15 ELSE NULL END`
		ratingConditions = append(ratingConditions, "("+rating+" IS NULL OR "+value+" <= "+parameters.integer("rating", *policy.MaxParentalRating)+")")
	}
	if len(policy.BlockUnratedItems) != 0 {
		category := "CASE WHEN " + alias + `.type='Movie' THEN 'Movie' WHEN ` + alias + `.type IN ('Series','Season','Episode') THEN 'Series'
			WHEN ` + alias + `.type IN ('Audio','MusicAlbum','MusicArtist','MusicVideo') THEN 'Music'
			WHEN EXISTS (SELECT 1 FROM item_extra_resources extra WHERE extra.resource_item_id=` + alias + `.id AND extra.active AND extra.kind='trailer') THEN 'Trailer' ELSE 'Other' END`
		unratedCategory := "(" + category + ")=ANY(" + parameters.array("unrated", policy.BlockUnratedItems) + ")"
		if !pendingMatchesAll {
			ancestorConditions = append(ancestorConditions, "(NOT "+unratedCategory+" OR "+noPendingRatingOrTags+")")
		}
		ratingConditions = append(ratingConditions, "(("+rating+" IS NOT NULL AND "+rating+" NOT IN ('UR','NR','UNRATED','NOT RATED')) OR NOT "+unratedCategory+")")
	}
	content := strings.Join(ratingConditions, " AND ")
	if len(allowTags) != 0 {
		tags := tagMatch("allowed_tags", allowTags)
		if content == "" {
			content = tags
		} else if policy.AllowTagOrRating {
			content = "(" + content + ") OR " + tags
		} else {
			content = "(" + content + ") AND " + tags
		}
	}
	if content != "" {
		// Organizational folders stay navigable; their children are independently
		// filtered. A Series or MusicAlbum is itself subject to content policy.
		ancestorConditions = append(ancestorConditions, "("+alias+".type IN ('CollectionFolder','Folder','Playlist','BoxSet') OR ("+content+"))")
	}
	// Keep every ancestor-dependent rule in this one correlated SQL scope.
	// Recursive CTE references reuse one visited walk for this item and snapshot;
	// collection and library admission remain outside the content calculation.
	conditions = append(conditions, "("+ancestry+"SELECT "+strings.Join(ancestorConditions, " AND ")+")")
	return "(" + strings.Join(conditions, " AND ") + ")"
}

// policyHasUnrestrictedContent reports whether policy imposes none of the five
// content-filtering restrictions (excluded subfolders, parental rating ceiling,
// unrated item blocks, blocked tags, or required include tags).
func policyHasUnrestrictedContent(policy identity.ManagedPolicy) bool {
	return len(policy.ExcludedSubFolders) == 0 && policy.MaxParentalRating == nil &&
		len(policy.BlockUnratedItems) == 0 && len(policy.BlockedTags) == 0 && len(policy.IncludeTags) == 0
}

func (access libraryAccess) hasUnrestrictedContentPolicy() bool {
	return policyHasUnrestrictedContent(access.policy)
}

// hasShareablePolicySQL reports whether the SQL emitted for access contains no
// per-user or per-folder literals and is therefore safe to share across all
// users in pgx's per-connection prepared statement cache without memory bloat.
func (access libraryAccess) hasShareablePolicySQL() bool {
	return access.all && access.hasUnrestrictedContentPolicy() && (access.administrator || access.noCollections)
}

// hasShareableParameterizedPolicySQL reports whether SQL emitted using
// policySQLParameters contains no per-user or per-folder literals and is safe
// to cache across all users even when collections exist.
func (access libraryAccess) hasShareableParameterizedPolicySQL() bool {
	return access.all && access.hasUnrestrictedContentPolicy()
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
	for _, alias := range []string{"child", "parent", "tv_series", "tv_parent", "leaf"} {
		statement = strings.ReplaceAll(statement, ordinaryItemSQL(alias), access.ordinarySQLWithParameters(alias, parameters))
	}
	return statement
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
