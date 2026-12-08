package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const MaxUserQueryLimit = 1000

// UserQuery selects an administrator-visible directory page. Nil Boolean
// filters include both states; a zero Limit requests only the filtered count.
type UserQuery struct {
	IsHidden                *bool
	IsDisabled              *bool
	NameStartsWithOrGreater string
	Descending              bool
	StartIndex              int
	Limit                   int
}

type UserQueryPage struct {
	Items            []User
	TotalRecordCount int64
}

// ValidateUserQuery also protects callers that bypass an HTTP query parser.
func ValidateUserQuery(query UserQuery) error {
	name := query.NameStartsWithOrGreater
	if !utf8.ValidString(name) || len(name) > 512 || utf8.RuneCountInString(name) > 128 || strings.IndexFunc(name, unicode.IsControl) >= 0 ||
		query.StartIndex < 0 || query.StartIndex > math.MaxInt32 || query.Limit < 0 || query.Limit > MaxUserQueryLimit {
		return ErrInvalidInput
	}
	return nil
}

// QueryUsers rechecks current Emby administrator or application authority in
// the directory transaction. A single SELECT supplies count and page, while
// policy filtering uses the same conservative projection as the User DTO.
func (s *Store) QueryUsers(ctx context.Context, actor Principal, query UserQuery) (UserQueryPage, error) {
	if err := ValidateUserQuery(query); err != nil {
		return UserQueryPage{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return UserQueryPage{}, fmt.Errorf("begin user query: %w", err)
	}
	defer rollback(tx)
	if err := CheckAdministrator(ctx, tx, actor, AdministratorEmby, true); err != nil {
		return UserQueryPage{}, err
	}
	var page UserQueryPage
	if query.IsHidden == nil {
		page, err = queryUserDirectoryPage(ctx, tx, query)
	} else {
		page, err = queryUserDirectoryByVisibility(ctx, tx, query)
	}
	if err != nil {
		return UserQueryPage{}, err
	}
	if err := CheckAdministrator(ctx, tx, actor, AdministratorEmby, false); err != nil {
		return UserQueryPage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return UserQueryPage{}, fmt.Errorf("commit user query: %w", err)
	}
	return page, nil
}

const userDirectoryPredicate = `WHERE ($1::boolean IS NULL OR is_disabled = $1)
	AND ($2::text = '' OR normalized_name COLLATE "C" >= $2 COLLATE "C")`

// userDirectoryHiddenStateSQL classifies each user's JSONB policy inside
// PostgreSQL with exact parity to ProjectManagedPolicy(policy).IsHidden:
//   - true:  provably hidden (non-object, oversized, explicit IsHidden=true,
//            or non-boolean IsHidden).
//   - false: provably visible (canonical policy object with IsHidden absent or
//            false and every field valid under ParseRuntimePolicy).
//   - NULL:  exotic or malformed non-hidden policy requiring Go fallback.
var userDirectoryHiddenStateSQL = `CASE
	WHEN jsonb_typeof(policy) <> 'object' THEN true
	WHEN octet_length(policy::text) > ` + strconv.Itoa(MaxManagedPolicyBytes) + ` THEN true
	WHEN policy ? 'IsHidden' AND (jsonb_typeof(policy->'IsHidden') <> 'boolean' OR policy->'IsHidden' = 'true'::jsonb) THEN true
	WHEN policy = '{}'::jsonb OR policy = '{"IsHidden":false}'::jsonb THEN false
	WHEN NOT EXISTS (
		SELECT 1 FROM jsonb_each(policy) AS e(k, v)
		WHERE NOT (
			CASE
				WHEN e.k = ANY(ARRAY[
					'IsHidden','IsHiddenRemotely','IsHiddenFromUnusedDevices',
					'AllowTagOrRating','IsTagBlockingModeInclusive','EnableUserPreferenceAccess',
					'EnableRemoteControlOfOtherUsers','EnableSharedDeviceControl','EnableRemoteAccess',
					'EnableContentDeletion','EnableContentDownloading','EnableSubtitleDownloading',
					'EnableSubtitleManagement','EnableAllFolders','EnableAllDevices',
					'IsAdministrator','IsDisabled'
				]) THEN jsonb_typeof(e.v) = 'boolean'
				WHEN e.k = ANY(ARRAY[
					'EnableMediaPlayback','EnableAudioPlaybackTranscoding',
					'EnableVideoPlaybackTranscoding','EnablePlaybackRemuxing'
				]) THEN CASE jsonb_typeof(e.v)
					WHEN 'boolean' THEN true
					WHEN 'null' THEN true
					WHEN 'number' THEN true
					WHEN 'string' THEN octet_length(e.v #>> '{}') <= 16384
					ELSE false
				END
				WHEN e.k = ANY(ARRAY[
					'AutoRemoteQuality','RemoteClientBitrateLimit',
					'SimultaneousStreamLimit','InvalidLoginAttemptCount'
				]) THEN CASE
					WHEN jsonb_typeof(e.v) = 'number' AND e.v::text ~ '^(0|[1-9][0-9]{0,9})$'
					THEN (e.v::text)::bigint <= 2147483647
					ELSE false
				END
				WHEN e.k = 'MaxParentalRating' THEN CASE
					WHEN e.v = 'null'::jsonb THEN true
					WHEN jsonb_typeof(e.v) = 'number' AND e.v::text ~ '^(0|[1-9][0-9]{0,9})$'
					THEN (e.v::text)::bigint <= 2147483647
					ELSE false
				END
				WHEN e.k = 'LockedOutDate' THEN CASE
					WHEN e.v = 'null'::jsonb THEN true
					WHEN jsonb_typeof(e.v) = 'number' AND e.v::text ~ '^(0|[1-9][0-9]{0,18})$'
					THEN (e.v::text)::numeric <= 9223372036854775807
					ELSE false
				END
				WHEN e.k = ANY(ARRAY[
					'BlockedTags','IncludeTags','RestrictedFeatures',
					'EnableContentDeletionFromFolders','EnabledFolders',
					'ExcludedSubFolders','EnabledDevices'
				]) THEN CASE
					WHEN e.v = '[]'::jsonb THEN true
					WHEN jsonb_typeof(e.v) = 'array' THEN
						CASE WHEN jsonb_array_length(e.v) <= 256 THEN
							NOT EXISTS (
								SELECT 1 FROM jsonb_array_elements(e.v) AS elem
								WHERE NOT (
									CASE WHEN jsonb_typeof(elem) = 'string' THEN
										octet_length(elem #>> '{}') BETWEEN 1 AND 256
										AND (elem #>> '{}') ~ '^[!-~]([ -~]*[!-~])?$'
									ELSE false END
								)
							)
						ELSE false END
					ELSE false
				END
				WHEN e.k = 'BlockUnratedItems' THEN CASE
					WHEN e.v = '[]'::jsonb THEN true
					WHEN jsonb_typeof(e.v) = 'array' THEN
						CASE WHEN jsonb_array_length(e.v) <= 256 THEN
							NOT EXISTS (
								SELECT 1 FROM jsonb_array_elements(e.v) AS elem
								WHERE NOT (
									CASE WHEN jsonb_typeof(elem) = 'string' THEN
										(elem #>> '{}') = ANY(ARRAY[
											'Movie','Trailer','Series','Music','Game',
											'Book','LiveTvChannel','LiveTvProgram','ChannelContent','Other'
										])
									ELSE false END
								)
							)
						ELSE false END
					ELSE false
				END
				WHEN e.k = 'AccessSchedules' THEN e.v = '[]'::jsonb
				ELSE false
			END
		)
	) THEN false
	ELSE NULL
END`

func userDirectoryDirection(query UserQuery) string {
	direction := "ASC"
	if query.Descending {
		direction = "DESC"
	}
	return direction
}

func queryUserDirectoryPage(ctx context.Context, tx pgx.Tx, query UserQuery) (UserQueryPage, error) {
	page := UserQueryPage{Items: make([]User, 0, query.Limit)}
	name := foldedUserName(query.NameStartsWithOrGreater)
	if query.Limit == 0 {
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM users "+userDirectoryPredicate,
			query.IsDisabled, name).Scan(&page.TotalRecordCount); err != nil {
			return UserQueryPage{}, fmt.Errorf("count queried users: %w", err)
		}
		return page, nil
	}
	direction := userDirectoryDirection(query)
	// Keep only ordering keys for all matches. Count and page share one statement
	// snapshot, and full policy/configuration records are returned only for the page.
	rows, err := tx.Query(ctx, `WITH filtered AS MATERIALIZED (
		SELECT id, normalized_name FROM users `+userDirectoryPredicate+`
	), page_ids AS (
		SELECT id, normalized_name FROM filtered
		ORDER BY normalized_name COLLATE "C" `+direction+`, id `+direction+` LIMIT $3 OFFSET $4
	)
	SELECT `+userColumns+`, totals.total
	FROM (SELECT count(*) AS total FROM filtered) totals
	LEFT JOIN page_ids ON true
	LEFT JOIN users USING (id)
	ORDER BY page_ids.normalized_name COLLATE "C" `+direction+`, page_ids.id `+direction,
		query.IsDisabled, name, query.Limit, query.StartIndex)
	if err != nil {
		return UserQueryPage{}, fmt.Errorf("query users: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		if rows.RawValues()[0] == nil {
			// An empty page still returns its count through the outer join. Skip
			// its null account fields instead of manufacturing an empty User.
			columns := make([]any, len(rows.RawValues()))
			columns[len(columns)-1] = &page.TotalRecordCount
			if err := rows.Scan(columns...); err != nil {
				return UserQueryPage{}, fmt.Errorf("read empty user query page: %w", err)
			}
			continue
		}
		user, err := scanUser(rows, &page.TotalRecordCount)
		if err != nil {
			return UserQueryPage{}, fmt.Errorf("read queried user: %w", err)
		}
		page.Items = append(page.Items, user)
	}
	if err := rows.Err(); err != nil {
		return UserQueryPage{}, fmt.Errorf("read user query: %w", err)
	}
	return page, nil
}

func queryUserDirectoryByVisibility(ctx context.Context, tx pgx.Tx, query UserQuery) (UserQueryPage, error) {
	name := foldedUserName(query.NameStartsWithOrGreater)
	wantHidden := *query.IsHidden
	if query.Limit == 0 {
		var matched, ambiguous int64
		if err := tx.QueryRow(ctx, `WITH classified AS (
			SELECT `+userDirectoryHiddenStateSQL+` AS is_hidden
			FROM users `+userDirectoryPredicate+`
		)
		SELECT count(*) FILTER (WHERE is_hidden = $3),
			count(*) FILTER (WHERE is_hidden IS NULL)
		FROM classified`,
			query.IsDisabled, name, wantHidden).Scan(&matched, &ambiguous); err != nil {
			return UserQueryPage{}, fmt.Errorf("count queried users: %w", err)
		}
		if ambiguous == 0 {
			return UserQueryPage{Items: make([]User, 0), TotalRecordCount: matched}, nil
		}
		return queryUserDirectoryByVisibilityAmbiguous(ctx, tx, query, name)
	}
	direction := userDirectoryDirection(query)
	rows, err := tx.Query(ctx, `WITH classified AS MATERIALIZED (
		SELECT id, normalized_name, `+userDirectoryHiddenStateSQL+` AS is_hidden
		FROM users `+userDirectoryPredicate+`
	), ambiguous AS (
		SELECT count(*) AS cnt FROM classified WHERE is_hidden IS NULL
	), filtered AS MATERIALIZED (
		SELECT id, normalized_name FROM classified WHERE is_hidden = $3
	), page_ids AS (
		SELECT id, normalized_name FROM filtered
		ORDER BY normalized_name COLLATE "C" `+direction+`, id `+direction+` LIMIT $4 OFFSET $5
	)
	SELECT `+userColumns+`, totals.total, ambiguous.cnt
	FROM (SELECT count(*) AS total FROM filtered) totals
	CROSS JOIN ambiguous
	LEFT JOIN page_ids ON ambiguous.cnt = 0
	LEFT JOIN users USING (id)
	ORDER BY page_ids.normalized_name COLLATE "C" `+direction+`, page_ids.id `+direction,
		query.IsDisabled, name, wantHidden, query.Limit, query.StartIndex)
	if err != nil {
		return UserQueryPage{}, fmt.Errorf("query users: %w", err)
	}
	page, ambiguous, err := scanUserDirectoryPageWithAmbiguous(rows, query.Limit)
	if err != nil {
		return UserQueryPage{}, err
	}
	if ambiguous == 0 {
		return page, nil
	}
	return queryUserDirectoryByVisibilityAmbiguous(ctx, tx, query, name)
}

func scanUserDirectoryPageWithAmbiguous(rows pgx.Rows, limit int) (UserQueryPage, int64, error) {
	defer rows.Close()
	page := UserQueryPage{Items: make([]User, 0, limit)}
	var ambiguous int64
	for rows.Next() {
		if rows.RawValues()[0] == nil {
			columns := make([]any, len(rows.RawValues()))
			columns[len(columns)-2] = &page.TotalRecordCount
			columns[len(columns)-1] = &ambiguous
			if err := rows.Scan(columns...); err != nil {
				return UserQueryPage{}, 0, fmt.Errorf("read empty user query page: %w", err)
			}
			continue
		}
		user, err := scanUser(rows, &page.TotalRecordCount, &ambiguous)
		if err != nil {
			return UserQueryPage{}, 0, fmt.Errorf("read queried user: %w", err)
		}
		page.Items = append(page.Items, user)
	}
	if err := rows.Err(); err != nil {
		return UserQueryPage{}, 0, fmt.Errorf("read user query: %w", err)
	}
	return page, ambiguous, nil
}

// queryUserDirectoryByVisibilityAmbiguous resolves only the rare rows whose
// policy fell outside the SQL fast path, then executes a single-statement
// PostgreSQL count+page query verified by policy SHA-256 digests so count and
// page still share one MVCC snapshot.
func queryUserDirectoryByVisibilityAmbiguous(ctx context.Context, tx pgx.Tx, query UserQuery, name string) (UserQueryPage, error) {
	wantHidden := *query.IsHidden
	direction := userDirectoryDirection(query)
	for range 2 {
		ids, digests, hiddenFlags, err := loadAmbiguousVisibilityPolicies(ctx, tx, query.IsDisabled, name)
		if err != nil {
			return UserQueryPage{}, err
		}
		if query.Limit == 0 {
			var matched, unresolved int64
			if err := tx.QueryRow(ctx, `WITH resolved AS (
				SELECT id, digest, is_hidden
				FROM unnest($4::text[], $5::text[], $6::boolean[]) AS r(id, digest, is_hidden)
			), classified AS (
				SELECT COALESCE(
					u.sql_hidden,
					CASE WHEN r.id IS NOT NULL AND encode(pg_catalog.sha256(convert_to(u.policy::text, 'UTF8')), 'hex') = r.digest
						THEN r.is_hidden
						ELSE NULL
					END
				) AS is_hidden
				FROM (
					SELECT id, policy, `+userDirectoryHiddenStateSQL+` AS sql_hidden
					FROM users `+userDirectoryPredicate+`
				) u
				LEFT JOIN resolved r ON u.sql_hidden IS NULL AND r.id = u.id
			)
			SELECT count(*) FILTER (WHERE is_hidden = $3),
				count(*) FILTER (WHERE is_hidden IS NULL)
			FROM classified`,
				query.IsDisabled, name, wantHidden, ids, digests, hiddenFlags).Scan(&matched, &unresolved); err != nil {
				return UserQueryPage{}, fmt.Errorf("count queried users: %w", err)
			}
			if unresolved == 0 {
				return UserQueryPage{Items: make([]User, 0), TotalRecordCount: matched}, nil
			}
			continue
		}
		rows, err := tx.Query(ctx, `WITH resolved AS (
			SELECT id, digest, is_hidden
			FROM unnest($6::text[], $7::text[], $8::boolean[]) AS r(id, digest, is_hidden)
		), classified AS MATERIALIZED (
			SELECT u.id, u.normalized_name, COALESCE(
				u.sql_hidden,
				CASE WHEN r.id IS NOT NULL AND encode(pg_catalog.sha256(convert_to(u.policy::text, 'UTF8')), 'hex') = r.digest
					THEN r.is_hidden
					ELSE NULL
				END
			) AS is_hidden
			FROM (
				SELECT id, normalized_name, policy, `+userDirectoryHiddenStateSQL+` AS sql_hidden
				FROM users `+userDirectoryPredicate+`
			) u
			LEFT JOIN resolved r ON u.sql_hidden IS NULL AND r.id = u.id
		), unresolved AS (
			SELECT count(*) AS cnt FROM classified WHERE is_hidden IS NULL
		), filtered AS MATERIALIZED (
			SELECT id, normalized_name FROM classified WHERE is_hidden = $3
		), page_ids AS (
			SELECT id, normalized_name FROM filtered
			ORDER BY normalized_name COLLATE "C" `+direction+`, id `+direction+` LIMIT $4 OFFSET $5
		)
		SELECT `+userColumns+`, totals.total, unresolved.cnt
		FROM (SELECT count(*) AS total FROM filtered) totals
		CROSS JOIN unresolved
		LEFT JOIN page_ids ON unresolved.cnt = 0
		LEFT JOIN users USING (id)
		ORDER BY page_ids.normalized_name COLLATE "C" `+direction+`, page_ids.id `+direction,
			query.IsDisabled, name, wantHidden, query.Limit, query.StartIndex, ids, digests, hiddenFlags)
		if err != nil {
			return UserQueryPage{}, fmt.Errorf("query users: %w", err)
		}
		page, unresolved, err := scanUserDirectoryPageWithAmbiguous(rows, query.Limit)
		if err != nil {
			return UserQueryPage{}, err
		}
		if unresolved == 0 {
			return page, nil
		}
	}
	return queryUserDirectoryByVisibilityFallback(ctx, tx, query, name)
}

func loadAmbiguousVisibilityPolicies(ctx context.Context, tx pgx.Tx, isDisabled *bool, name string) ([]string, []string, []bool, error) {
	rows, err := tx.Query(ctx, `SELECT id, policy::text
		FROM users `+userDirectoryPredicate+`
			AND (`+userDirectoryHiddenStateSQL+`) IS NULL`,
		isDisabled, name)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("query ambiguous user policies: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	digests := make([]string, 0)
	hiddenFlags := make([]bool, 0)
	for rows.Next() {
		var id, policyText string
		if err := rows.Scan(&id, &policyText); err != nil {
			return nil, nil, nil, fmt.Errorf("read ambiguous user policy: %w", err)
		}
		sum := sha256.Sum256([]byte(policyText))
		ids = append(ids, id)
		digests = append(digests, hex.EncodeToString(sum[:]))
		hiddenFlags = append(hiddenFlags, ProjectManagedPolicy(json.RawMessage(policyText)).IsHidden)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("read ambiguous user policies: %w", err)
	}
	return ids, digests, hiddenFlags, nil
}

func queryUserDirectoryByVisibilityFallback(ctx context.Context, tx pgx.Tx, query UserQuery, name string) (UserQueryPage, error) {
	direction := userDirectoryDirection(query)
	rows, err := tx.Query(ctx, "SELECT "+userColumns+" FROM users "+userDirectoryPredicate+`
		ORDER BY normalized_name COLLATE "C" `+direction+", id "+direction,
		query.IsDisabled, name)
	if err != nil {
		return UserQueryPage{}, fmt.Errorf("query users: %w", err)
	}
	defer rows.Close()
	page := UserQueryPage{Items: make([]User, 0, query.Limit)}
	for rows.Next() {
		user, err := scanUser(rows)
		if err != nil {
			return UserQueryPage{}, fmt.Errorf("read queried user: %w", err)
		}
		if ProjectManagedPolicy(user.Policy).IsHidden != *query.IsHidden {
			continue
		}
		if page.TotalRecordCount >= int64(query.StartIndex) && len(page.Items) < query.Limit {
			page.Items = append(page.Items, user)
		}
		page.TotalRecordCount++
	}
	if err := rows.Err(); err != nil {
		return UserQueryPage{}, fmt.Errorf("read user query: %w", err)
	}
	return page, nil
}
