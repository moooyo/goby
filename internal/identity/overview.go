package identity

import (
	"context"
	"fmt"
)

// OverviewCounts summarizes account and active session totals for the
// administrative overview.
type OverviewCounts struct {
	Users          int
	ActiveSessions int
}

// OverviewCounts returns the total number of users and active non-disabled
// sessions (Emby logins and administrator sessions).
func (s *Store) OverviewCounts(ctx context.Context) (OverviewCounts, error) {
	var counts OverviewCounts
	err := s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM users),
		(SELECT count(*) FROM sessions JOIN users ON sessions.user_id=users.id
		WHERE revoked_at IS NULL AND expires_at>now() AND NOT users.is_disabled
		AND (sessions.kind='emby' OR users.is_administrator))`).Scan(&counts.Users, &counts.ActiveSessions)
	if err != nil {
		return OverviewCounts{}, fmt.Errorf("read identity overview counts: %w", err)
	}
	return counts, nil
}
