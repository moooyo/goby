package identity

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultListUsersLimit is the default page size for bounded cursor-paginated user listing.
	DefaultListUsersLimit = 50

	// MaxListUsersLimit caps a single admin user page so requests stay strictly bounded.
	MaxListUsersLimit = 200
)

// ErrInvalidCursor indicates a malformed pagination cursor or one that does not
// match the active search filter.
var ErrInvalidCursor = errors.New("identity: invalid cursor")

// ListUsersFilter parameterizes bounded cursor-paginated user listing and prefix search.
type ListUsersFilter struct {
	Query    string
	Role     Role
	Disabled *bool
	Limit    int
	Cursor   string
}

// UserPage is one bounded page of users returned by ListUsersPage.
type UserPage struct {
	Users      []User
	Limit      int
	HasMore    bool
	NextCursor string
}

// UserPager is an optional Repository extension for bounded cursor-paginated
// user listing and case-insensitive username prefix search.
type UserPager interface {
	ListUsersPage(ctx context.Context, filter ListUsersFilter) (UserPage, error)
}

type userPageCursor struct {
	id            int64
	lowerUsername string
	byUsername    bool
}

func encodeUserIDCursor(id int64) string {
	raw := "i:" + strconv.FormatInt(id, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func encodeUserSearchCursor(lowerUsername string, id int64) string {
	raw := "u:" + strconv.FormatInt(id, 10) + ":" + lowerUsername
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func parseUserCursor(raw, lowerQuery string) (userPageCursor, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return userPageCursor{}, false, nil
	}
	decodedBytes, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(decodedBytes) == 0 || !utf8.Valid(decodedBytes) {
		return userPageCursor{}, false, ErrInvalidCursor
	}
	decoded := string(decodedBytes)
	parts := strings.SplitN(decoded, ":", 3)
	if len(parts) < 2 {
		return userPageCursor{}, false, ErrInvalidCursor
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id <= 0 {
		return userPageCursor{}, false, ErrInvalidCursor
	}
	switch parts[0] {
	case "i":
		if len(parts) != 2 || lowerQuery != "" {
			return userPageCursor{}, false, ErrInvalidCursor
		}
		return userPageCursor{id: id}, true, nil
	case "u":
		if len(parts) != 3 || lowerQuery == "" || parts[2] == "" {
			return userPageCursor{}, false, ErrInvalidCursor
		}
		if !strings.HasPrefix(parts[2], lowerQuery) {
			return userPageCursor{}, false, ErrInvalidCursor
		}
		return userPageCursor{
			id:            id,
			lowerUsername: parts[2],
			byUsername:    true,
		}, true, nil
	default:
		return userPageCursor{}, false, ErrInvalidCursor
	}
}

// utf8PrefixUpperBound computes the exact exclusive upper bound in UTF-8 byte
// order (PostgreSQL COLLATE "C") for all strings starting with prefix.
// It returns ("", false) only when every rune in prefix is utf8.MaxRune.
func utf8PrefixUpperBound(prefix string) (string, bool) {
	runes := []rune(prefix)
	for i := len(runes) - 1; i >= 0; i-- {
		r := runes[i]
		if r >= utf8.MaxRune {
			continue
		}
		next := r + 1
		if next >= 0xD800 && next <= 0xDFFF {
			next = 0xE000
		}
		out := make([]rune, i+1)
		copy(out, runes[:i])
		out[i] = next
		return string(out), true
	}
	return "", false
}

func normalizeListUsersFilter(filter ListUsersFilter) (ListUsersFilter, string, userPageCursor, bool, error) {
	out := filter
	out.Query = strings.TrimSpace(out.Query)
	out.Cursor = strings.TrimSpace(out.Cursor)
	if out.Role != "" && !out.Role.Valid() {
		return ListUsersFilter{}, "", userPageCursor{}, false, fmt.Errorf("identity: invalid role %q", out.Role)
	}
	if out.Limit <= 0 {
		out.Limit = DefaultListUsersLimit
	}
	if out.Limit > MaxListUsersLimit {
		out.Limit = MaxListUsersLimit
	}
	lowerQuery := strings.ToLower(out.Query)
	cur, hasCur, err := parseUserCursor(out.Cursor, lowerQuery)
	if err != nil {
		return ListUsersFilter{}, "", userPageCursor{}, false, err
	}
	return out, lowerQuery, cur, hasCur, nil
}

func paginateUsersSlice(users []User, filter ListUsersFilter, lowerQuery string, cur userPageCursor, hasCur bool) UserPage {
	matched := make([]User, 0, min(len(users), filter.Limit+1))
	for _, u := range users {
		if filter.Role != "" && u.Role != filter.Role {
			continue
		}
		if filter.Disabled != nil && u.Disabled != *filter.Disabled {
			continue
		}
		if lowerQuery != "" {
			lu := strings.ToLower(u.Username)
			if !strings.HasPrefix(lu, lowerQuery) {
				continue
			}
			if hasCur && (lu < cur.lowerUsername || (lu == cur.lowerUsername && u.ID <= cur.id)) {
				continue
			}
		} else if hasCur && u.ID <= cur.id {
			continue
		}
		matched = append(matched, u)
	}

	if lowerQuery != "" {
		sort.Slice(matched, func(i, j int) bool {
			li := strings.ToLower(matched[i].Username)
			lj := strings.ToLower(matched[j].Username)
			if li != lj {
				return li < lj
			}
			return matched[i].ID < matched[j].ID
		})
	} else {
		sort.Slice(matched, func(i, j int) bool {
			return matched[i].ID < matched[j].ID
		})
	}

	hasMore := len(matched) > filter.Limit
	if hasMore {
		matched = matched[:filter.Limit]
	}

	nextCursor := ""
	if hasMore && len(matched) > 0 {
		last := matched[len(matched)-1]
		if lowerQuery != "" {
			nextCursor = encodeUserSearchCursor(strings.ToLower(last.Username), last.ID)
		} else {
			nextCursor = encodeUserIDCursor(last.ID)
		}
	}

	return UserPage{
		Users:      matched,
		Limit:      filter.Limit,
		HasMore:    hasMore,
		NextCursor: nextCursor,
	}
}

// ListUsersPage returns a single bounded, cursor-paginated page of users matching filter.
func (s *Service) ListUsersPage(ctx context.Context, filter ListUsersFilter) (UserPage, error) {
	if s == nil || s.repo == nil {
		return UserPage{}, errors.New("identity: nil repository")
	}
	norm, lowerQuery, cur, hasCur, err := normalizeListUsersFilter(filter)
	if err != nil {
		return UserPage{}, err
	}
	if pager, ok := s.repo.(UserPager); ok {
		return pager.ListUsersPage(ctx, norm)
	}
	all, err := s.repo.ListUsers(ctx)
	if err != nil {
		return UserPage{}, err
	}
	return paginateUsersSlice(all, norm, lowerQuery, cur, hasCur), nil
}

// ListUsersPage returns a bounded, cursor-paginated page of matching users from memory.
func (r *MemoryRepository) ListUsersPage(_ context.Context, filter ListUsersFilter) (UserPage, error) {
	norm, lowerQuery, cur, hasCur, err := normalizeListUsersFilter(filter)
	if err != nil {
		return UserPage{}, err
	}

	r.mu.RLock()
	all := make([]User, 0, len(r.usersByID))
	for _, u := range r.usersByID {
		all = append(all, u.Clone())
	}
	r.mu.RUnlock()

	return paginateUsersSlice(all, norm, lowerQuery, cur, hasCur), nil
}

// ListUsersPage queries one bounded page of users and loads library grants only
// for the returned page's user IDs.
func (r *PGRepository) ListUsersPage(ctx context.Context, filter ListUsersFilter) (UserPage, error) {
	if r == nil || r.pool == nil {
		return UserPage{}, errors.New("identity: nil pg pool")
	}
	norm, lowerQuery, cur, hasCur, err := normalizeListUsersFilter(filter)
	if err != nil {
		return UserPage{}, err
	}

	var (
		conds []string
		args  []any
	)
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if lowerQuery != "" {
		loPlaceholder := addArg(lowerQuery)
		conds = append(conds, fmt.Sprintf(`lower(username) COLLATE "C" >= %s`, loPlaceholder))
		if hi, ok := utf8PrefixUpperBound(lowerQuery); ok {
			hiPlaceholder := addArg(hi)
			conds = append(conds, fmt.Sprintf(`lower(username) COLLATE "C" < %s`, hiPlaceholder))
		}
		if hasCur {
			namePlaceholder := addArg(cur.lowerUsername)
			idPlaceholder := addArg(cur.id)
			conds = append(conds, fmt.Sprintf(`(lower(username) COLLATE "C", id) > (%s, %s)`, namePlaceholder, idPlaceholder))
		}
	} else if hasCur {
		idPlaceholder := addArg(cur.id)
		conds = append(conds, fmt.Sprintf(`id > %s`, idPlaceholder))
	}

	if norm.Role != "" {
		rolePlaceholder := addArg(string(norm.Role))
		conds = append(conds, fmt.Sprintf(`role = %s`, rolePlaceholder))
	}
	if norm.Disabled != nil {
		disabledPlaceholder := addArg(*norm.Disabled)
		conds = append(conds, fmt.Sprintf(`disabled = %s`, disabledPlaceholder))
	}

	limitPlaceholder := addArg(norm.Limit + 1)

	var sb strings.Builder
	sb.WriteString(`SELECT
		id, username, password_hash, role, disabled,
		max_parental_rating, blocked_tags, max_bitrate_bps,
		max_active_sessions, allow_transcode, allow_download,
		ui_prefs, policy_version, auth_gen, created_at, updated_at
	FROM users`)
	if len(conds) > 0 {
		sb.WriteString("\nWHERE ")
		sb.WriteString(strings.Join(conds, " AND "))
	}
	if lowerQuery != "" {
		sb.WriteString("\nORDER BY lower(username) COLLATE \"C\" ASC, id ASC")
	} else {
		sb.WriteString("\nORDER BY id ASC")
	}
	sb.WriteString("\nLIMIT ")
	sb.WriteString(limitPlaceholder)

	rows, err := r.pool.Query(ctx, sb.String(), args...)
	if err != nil {
		return UserPage{}, mapPGError(err)
	}
	defer rows.Close()

	users := make([]User, 0, norm.Limit+1)
	for rows.Next() {
		u, err := scanUserRow(rows)
		if err != nil {
			return UserPage{}, err
		}
		u.AllowedLibraries = []int64{}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return UserPage{}, err
	}

	hasMore := len(users) > norm.Limit
	if hasMore {
		users = users[:norm.Limit]
	}

	if len(users) > 0 {
		userIDs := make([]int64, len(users))
		indexByID := make(map[int64]int, len(users))
		for i, u := range users {
			userIDs[i] = u.ID
			indexByID[u.ID] = i
		}
		grantRows, err := r.pool.Query(ctx, `
			SELECT user_id, library_id
			FROM user_library_grants
			WHERE user_id = ANY($1::bigint[])
			ORDER BY user_id ASC, library_id ASC`,
			userIDs,
		)
		if err != nil {
			return UserPage{}, mapPGError(err)
		}
		defer grantRows.Close()

		for grantRows.Next() {
			var uid, libID int64
			if err := grantRows.Scan(&uid, &libID); err != nil {
				return UserPage{}, err
			}
			if idx, ok := indexByID[uid]; ok {
				users[idx].AllowedLibraries = append(users[idx].AllowedLibraries, libID)
			}
		}
		if err := grantRows.Err(); err != nil {
			return UserPage{}, err
		}
	}

	nextCursor := ""
	if hasMore && len(users) > 0 {
		last := users[len(users)-1]
		if lowerQuery != "" {
			nextCursor = encodeUserSearchCursor(strings.ToLower(last.Username), last.ID)
		} else {
			nextCursor = encodeUserIDCursor(last.ID)
		}
	}

	return UserPage{
		Users:      users,
		Limit:      norm.Limit,
		HasMore:    hasMore,
		NextCursor: nextCursor,
	}, nil
}

var (
	_ UserPager = (*MemoryRepository)(nil)
	_ UserPager = (*PGRepository)(nil)
)
