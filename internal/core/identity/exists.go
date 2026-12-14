package identity

import (
	"context"
	"errors"
)

// UserExistenceChecker is an optional Repository extension that checks whether
// at least one user exists without scanning and hydrating the full users table.
type UserExistenceChecker interface {
	HasAnyUser(ctx context.Context) (bool, error)
}

// HasAnyUser reports whether at least one user row exists in PostgreSQL.
func (r *PGRepository) HasAnyUser(ctx context.Context) (bool, error) {
	if r == nil || r.pool == nil {
		return false, errors.New("identity: nil pg pool")
	}
	var exists bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users)`).Scan(&exists); err != nil {
		return false, mapPGError(err)
	}
	return exists, nil
}

// HasAnyUser reports whether at least one user exists in memory.
func (r *MemoryRepository) HasAnyUser(_ context.Context) (bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.usersByID) > 0, nil
}

// HasAnyUser reports whether at least one user exists. When the underlying
// Repository implements UserExistenceChecker, it executes a lightweight O(1)
// existence probe instead of scanning all users.
func (s *Service) HasAnyUser(ctx context.Context) (bool, error) {
	if s == nil || s.repo == nil {
		return false, errors.New("identity: nil repository")
	}
	if checker, ok := s.repo.(UserExistenceChecker); ok {
		return checker.HasAnyUser(ctx)
	}
	users, err := s.repo.ListUsers(ctx)
	if err != nil {
		return false, err
	}
	return len(users) > 0, nil
}

// CountUsers provides a recovery baseline without loading account records or grants.
func (s *Service) CountUsers(ctx context.Context) (int, error) {
	if counter, ok := s.repo.(interface {
		CountUsers(context.Context) (int, error)
	}); ok {
		return counter.CountUsers(ctx)
	}
	users, err := s.repo.ListUsers(ctx)
	return len(users), err
}

func (r *PGRepository) CountUsers(ctx context.Context) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&count)
	return count, err
}

func (r *MemoryRepository) CountUsers(context.Context) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.usersByID), nil
}
