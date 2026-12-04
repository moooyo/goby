package library

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/identity"
)

// Subject keeps an application credential independent from an optional target
// account. UserID selects catalog scope and user data; it never supplies an
// application key's authority.
type Subject struct {
	UserID                  string
	ApplicationCredentialID string
	// Actor is the trusted login that selected UserID. A nil actor is reserved
	// for internal callers; HTTP user state writes always retain their principal.
	Actor *identity.Principal
}

func validSubject(subject Subject) bool {
	if subject.ApplicationCredentialID == "" {
		return strings.TrimSpace(subject.UserID) != "" && !strings.ContainsRune(subject.UserID, '\x00')
	}
	return strings.TrimSpace(subject.ApplicationCredentialID) != "" &&
		!strings.ContainsRune(subject.ApplicationCredentialID, '\x00') &&
		(subject.UserID == "" || strings.TrimSpace(subject.UserID) != "") &&
		!strings.ContainsRune(subject.UserID, '\x00')
}

func checkSubjectApplicationKey(ctx context.Context, tx pgx.Tx, credentialID string, lock bool) error {
	if err := identity.CheckApplicationKey(ctx, tx, credentialID, lock); err != nil {
		if errors.Is(err, identity.ErrUnauthorized) || errors.Is(err, identity.ErrInvalidCredentials) {
			return ErrForbidden
		}
		return fmt.Errorf("authorize application catalog credential: %w", err)
	}
	return nil
}

// A key and its optional target are checked in the same catalog snapshot as
// counts, pages, and projections. Target library policy scopes catalog reads;
// account disablement and playback policy do not remove the key's authority.
func (s *Store) beginSubjectRead(ctx context.Context, subject Subject) (pgx.Tx, libraryAccess, error) {
	if !validSubject(subject) {
		return nil, libraryAccess{}, ErrInvalidInput
	}
	if s == nil {
		return nil, libraryAccess{}, ErrUnavailable
	}
	return s.beginSubjectReadOnPool(ctx, subject, s.pool)
}

func (s *Store) beginSubjectReadOnPool(ctx context.Context, subject Subject, pool *pgxpool.Pool) (pgx.Tx, libraryAccess, error) {
	if subject.ApplicationCredentialID == "" {
		return s.beginUserReadOnPool(ctx, subject.UserID, pool)
	}
	if !validSubject(subject) {
		return nil, libraryAccess{}, ErrInvalidInput
	}
	if s == nil || pool == nil {
		return nil, libraryAccess{}, ErrUnavailable
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, libraryAccess{}, fmt.Errorf("begin application catalog read: %w", err)
	}
	if err := checkSubjectApplicationKey(ctx, tx, subject.ApplicationCredentialID, false); err != nil {
		rollback(tx)
		return nil, libraryAccess{}, err
	}
	if subject.UserID != "" {
		var administrator, noThemes, noExtras, noCollections bool
		var policy []byte
		if err := txQueryRowCached(ctx, tx, usePoolCachedStatement(pool), `SELECT is_administrator, policy,
			NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)),
			NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)),
			NOT EXISTS(SELECT 1 FROM media_collections LIMIT 1)
			FROM users WHERE id = $1`, subject.UserID).Scan(&administrator, &policy, &noThemes, &noExtras, &noCollections); err != nil {
			rollback(tx)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, libraryAccess{}, ErrNotFound
			}
			return nil, libraryAccess{}, fmt.Errorf("read application catalog target: %w", err)
		}
		access, err := parseLibraryPolicy(policy)
		if err != nil {
			rollback(tx)
			return nil, libraryAccess{}, err
		}
		access.userID, access.administrator, access.canPlay = subject.UserID, administrator, true
		access.noThemes, access.noExtras, access.noCollections = noThemes, noExtras, noCollections
		// Feature privileges belong to the server credential; UserID selects
		// catalog content and user state without borrowing account authority.
		access.policy.RestrictedFeatures = nil
		if administrator {
			access.all = true
		}
		return tx, access, nil
	}
	var noThemes, noExtras, noCollections bool
	if err := txQueryRowCached(ctx, tx, usePoolCachedStatement(pool), `SELECT
		NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)),
		NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)),
		NOT EXISTS(SELECT 1 FROM media_collections LIMIT 1)`).
		Scan(&noThemes, &noExtras, &noCollections); err != nil {
		rollback(tx)
		return nil, libraryAccess{}, fmt.Errorf("read application auxiliary visibility: %w", err)
	}
	return tx, libraryAccess{all: true, folders: []string{}, canPlay: true, administrator: true, noThemes: noThemes, noExtras: noExtras, noCollections: noCollections}, nil
}

// Target account locks precede credential locks throughout state writes. The
// target selects state ownership, not the server credential's write authority.
// An absent target is valid for playback lifecycle state, never user_item_data.
func (s *Store) beginSubjectStateWrite(ctx context.Context, subject Subject, requirePlayback bool) (pgx.Tx, libraryAccess, error) {
	if subject.ApplicationCredentialID == "" {
		return s.beginStateWrite(ctx, subject, requirePlayback)
	}
	if !validSubject(subject) || s == nil || s.pool == nil {
		return nil, libraryAccess{}, ErrInvalidInput
	}
	s.mu.Lock()
	closed := s.closed || s.closing.Load()
	s.mu.Unlock()
	if closed {
		return nil, libraryAccess{}, ErrUnavailable
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, libraryAccess{}, fmt.Errorf("begin application state update: %w", err)
	}
	access, err := checkSubjectStateWrite(ctx, tx, subject, requirePlayback, true)
	if err != nil {
		rollback(tx)
		return nil, libraryAccess{}, err
	}
	return tx, access, nil
}
