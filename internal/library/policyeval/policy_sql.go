package policyeval

import (
	"fmt"
	"strings"
)

// AccessScope captures the policy and ACL state required to emit an item
// authorization SQL predicate without depending on pgx or identity packages.
type AccessScope struct {
	All              bool
	Folders          []string
	UserID           string
	Administrator    bool
	NoCollections    bool
	AllowPlaylists   bool
	AllowCollections bool
	Policy           ContentPolicy
}

// SQLString encodes data as an explicit PostgreSQL escape string. Policy
// predicates never concatenate an unescaped account value into executable SQL.
func SQLString(value string) string {
	return "E'" + strings.NewReplacer(`\`, `\\`, "'", "''").Replace(value) + "'"
}

// SQLArray encodes values as a PostgreSQL text[] literal using SQLString.
func SQLArray(values []string) string {
	quoted := make([]string, len(values))
	for index, value := range values {
		quoted[index] = SQLString(value)
	}
	return "ARRAY[" + strings.Join(quoted, ",") + "]::text[]"
}

// SQLParameters binds data for one SQL statement. Fixed semantic names reuse a
// placeholder when the same policy also protects an auxiliary owner. A nil
// builder preserves literal SQL for legacy callers.
type SQLParameters struct {
	Arguments []any
	Positions map[string]string
}

// Bind returns the typed positional placeholder for name, appending value to
// Arguments the first time name is bound.
func (parameters *SQLParameters) Bind(name, cast string, value any) string {
	if position, exists := parameters.Positions[name]; exists {
		return position
	}
	parameters.Arguments = append(parameters.Arguments, value)
	position := fmt.Sprintf("$%d::%s", len(parameters.Arguments), cast)
	if parameters.Positions == nil {
		parameters.Positions = make(map[string]string)
	}
	parameters.Positions[name] = position
	return position
}

// Text binds a text parameter or emits a SQLString literal when parameters is nil.
func (parameters *SQLParameters) Text(name, value string) string {
	if parameters == nil {
		return SQLString(value)
	}
	return parameters.Bind(name, "text", value)
}

// Array binds a non-nil text[] parameter or emits a SQLArray literal when
// parameters is nil. Nil slices become empty []string{}, never SQL NULL.
func (parameters *SQLParameters) Array(name string, values []string) string {
	if parameters == nil {
		return SQLArray(values)
	}
	if values == nil {
		values = []string{}
	}
	return parameters.Bind(name, "text[]", values)
}

// Integer binds an integer parameter or emits a decimal literal when parameters is nil.
func (parameters *SQLParameters) Integer(name string, value int) string {
	if parameters == nil {
		return fmt.Sprint(value)
	}
	return parameters.Bind(name, "integer", value)
}

// CollectionAccessSQL emits the collection ACL predicate for alias. userExpr is
// a package-built SQL literal or typed parameter, never raw input.
func CollectionAccessSQL(alias, userExpr string, administrator bool) string {
	permission := "collection_acl.is_public OR collection_acl.owner_id=" + userExpr + " OR EXISTS (SELECT 1 FROM media_collection_shares collection_share WHERE collection_share.collection_id=collection_acl.item_id AND collection_share.user_id=" + userExpr + ")"
	if administrator {
		permission = "true"
	}
	return "(" + alias + ".type NOT IN ('Playlist','BoxSet') OR EXISTS (SELECT 1 FROM media_collections collection_acl WHERE collection_acl.item_id=" + alias + ".id AND collection_acl.kind=" + alias + ".type AND (" + permission + ")))"
}

// ParentalRatingRankSQL emits the PostgreSQL CASE expression mapping ratingExpr
// to the canonical numeric rank table. Unknown vocabularies evaluate to NULL.
func ParentalRatingRankSQL(ratingExpr string) string {
	var b strings.Builder
	b.WriteString("CASE ")
	b.WriteString(ratingExpr)
	for _, entry := range parentalRatingTable {
		fmt.Fprintf(&b, " WHEN '%s' THEN %d", entry.Label, entry.Rank)
	}
	b.WriteString(" ELSE NULL END")
	return b.String()
}

// UnratedCategorySQL emits the PostgreSQL CASE expression classifying alias
// into its BlockUnratedItems category.
func UnratedCategorySQL(alias string) string {
	return "CASE WHEN " + alias + `.type='Movie' THEN 'Movie' WHEN ` + alias + `.type IN ('Series','Season','Episode') THEN 'Series'
				WHEN ` + alias + `.type IN ('Audio','MusicAlbum','MusicArtist','MusicVideo') THEN 'Music'
				WHEN EXISTS (SELECT 1 FROM item_extra_resources extra WHERE extra.resource_item_id=` + alias + `.id AND extra.active AND extra.kind='trailer') THEN 'Trailer' ELSE 'Other' END`
}

// HasShareablePolicySQL reports whether literal policy SQL emitted for scope
// contains no per-user or per-folder literals and is safe to share across users
// in pgx's prepared statement cache.
func HasShareablePolicySQL(scope AccessScope) bool {
	return scope.All && HasUnrestrictedContent(scope.Policy) && (scope.Administrator || scope.NoCollections)
}

// HasShareableParameterizedPolicySQL reports whether parameterized policy SQL
// emitted for scope contains no per-user or per-folder literals and is safe to
// cache across all users even when collections exist.
func HasShareableParameterizedPolicySQL(scope AccessScope) bool {
	return scope.All && HasUnrestrictedContent(scope.Policy)
}

// ItemPolicySQL emits the single item authorization SQL predicate used before
// counts, paging, projections, user-state writes, and media access. Only
// package-owned SQL aliases may be supplied.
func ItemPolicySQL(scope AccessScope, alias, collectionLibraryID, staleEpisodePairSQL string, parameters *SQLParameters) string {
	var conditions []string
	if scope.NoCollections {
		conditions = []string{"(" + alias + ".type NOT IN ('Playlist','BoxSet'))"}
	} else {
		user := ""
		if !scope.Administrator {
			user = parameters.Text("user", scope.UserID)
		}
		conditions = []string{CollectionAccessSQL(alias, user, scope.Administrator)}
	}
	if !scope.AllowPlaylists {
		conditions = append(conditions, alias+".type <> 'Playlist'")
	}
	if !scope.AllowCollections {
		conditions = append(conditions, alias+".type <> 'BoxSet'")
	}
	if !scope.All {
		conditions = append(conditions, "("+alias+".library_id="+SQLString(collectionLibraryID)+" OR "+alias+".library_id=ANY("+parameters.Array("folders", scope.Folders)+"))")
	}
	if HasUnrestrictedContent(scope.Policy) {
		return "(" + strings.Join(conditions, " AND ") + ")"
	}
	policy := scope.Policy
	// The visited set makes corrupt cycles terminate. Auxiliary resources inherit
	// their ordinary owner's restrictions through the same parent relationship.
	ancestry := `WITH RECURSIVE policy_ancestors AS (
			SELECT ` + alias + `.id, ` + alias + `.parent_id, ` + alias + `.library_id, ` + alias + `.path, 0 AS depth, ARRAY[` + alias + `.id] AS visited
			UNION ALL SELECT parent.id, parent.parent_id, parent.library_id, parent.path, child.depth+1, child.visited||parent.id
			FROM policy_ancestors child JOIN items parent ON parent.id=child.parent_id AND parent.library_id=child.library_id
			WHERE NOT parent.id=ANY(child.visited)
		) `
	ancestorConditions := []string{}
	noPendingRatingOrTags := `(NOT EXISTS (SELECT 1 FROM policy_ancestors ancestor
			JOIN local_metadata_ingest pending ON pending.item_id=ancestor.id WHERE pending.import_nfo)
			AND NOT ` + staleEpisodePairSQL + `)`
	pendingMatchesAll := policy.MaxParentalRating != nil || len(policy.BlockedTags) != 0 || len(policy.IncludeTags) != 0
	if pendingMatchesAll {
		ancestorConditions = append(ancestorConditions, noPendingRatingOrTags)
	}
	if len(policy.ExcludedSubFolders) != 0 {
		excluded := parameters.Array("excluded", policy.ExcludedSubFolders)
		ancestorConditions = append(ancestorConditions, "NOT EXISTS (SELECT 1 FROM policy_ancestors WHERE id=ANY("+excluded+") OR path=ANY("+excluded+"))")
	}
	tagMatch := func(name string, tags []string) string {
		return `EXISTS (SELECT 1 FROM policy_ancestors ancestor
				JOIN item_entities association ON association.item_id=ancestor.id
				JOIN catalog_entities tag ON tag.id=association.entity_id AND tag.kind='Tag'
				WHERE tag.normalized_name IN (SELECT lower(btrim(value)) FROM unnest(` + parameters.Array(name, tags) + ") AS allowed(value)))"
	}
	if denyTags := EffectiveDenyTags(policy); len(denyTags) != 0 {
		ancestorConditions = append(ancestorConditions, "NOT "+tagMatch("blocked_tags", denyTags))
	}
	allowTags := EffectiveAllowTags(policy)
	ratingConditions := []string{}
	if policy.MaxParentalRating != nil || len(policy.BlockUnratedItems) != 0 {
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
		value := ParentalRatingRankSQL(rating)
		ratingConditions = append(ratingConditions, "("+rating+" IS NULL OR "+value+" <= "+parameters.Integer("rating", *policy.MaxParentalRating)+")")
	}
	if len(policy.BlockUnratedItems) != 0 {
		category := UnratedCategorySQL(alias)
		unratedCategory := "(" + category + ")=ANY(" + parameters.Array("unrated", policy.BlockUnratedItems) + ")"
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
		ancestorConditions = append(ancestorConditions, "("+alias+".type IN ('CollectionFolder','Folder','Playlist','BoxSet') OR ("+content+"))")
	}
	conditions = append(conditions, "("+ancestry+"SELECT "+strings.Join(ancestorConditions, " AND ")+")")
	return "(" + strings.Join(conditions, " AND ") + ")"
}

// ScopeAliases are the standard correlated subquery aliases rewritten by
// RewriteScopeAliases to inject per-user policy predicates.
var ScopeAliases = []string{"child", "parent", "tv_series", "tv_parent", "leaf"}

// RewriteScopeAliases replaces ordinary visibility placeholders for each alias
// in statement with the user-scoped predicate returned by scopedFn.
func RewriteScopeAliases(statement string, ordinaryFn, scopedFn func(alias string) string) string {
	for _, alias := range ScopeAliases {
		statement = strings.ReplaceAll(statement, ordinaryFn(alias), scopedFn(alias))
	}
	return statement
}
