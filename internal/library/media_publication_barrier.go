package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A prepared publication may have exchanged directory entries while the
// catalog still describes the original source. The reservation remains active
// until the new catalog is committed and old readers have been retired.
const mediaPublicationLibraryActiveSQL = `SELECT EXISTS (
	SELECT 1 FROM media_operations WHERE source_library_id=$1
	AND publication_phase IN ('prepared','catalog_committed'))`

var (
	readMediaPublicationRevisionDefaultSQL = `SELECT ` + MediaOperationSourceRevisionSQL + `,EXISTS (
		SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
		AND publication.publication_phase IN ('prepared','catalog_committed'))
		FROM items i JOIN library_roots r ON r.id=i.root_id AND r.library_id=i.library_id
		WHERE i.id=$1 AND i.root_id=$2 AND i.library_id=$3`
	readMediaPublicationRevisionTaskSQL = `SELECT ` + strings.ReplaceAll(MediaOperationSourceRevisionSQL,
		mediaOperationRootBindingRevisionSQL, "$4::bigint") + `,EXISTS (
		SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
		AND publication.publication_phase IN ('prepared','catalog_committed'))
		FROM items i JOIN library_roots r ON r.id=i.root_id AND r.library_id=i.library_id
		WHERE i.id=$1 AND i.root_id=$2 AND i.library_id=$3`
)

func readMediaPublicationRevision(ctx context.Context, query mediaOperationQuerier, source indexedMediaSource) (string, error) {
	var revision string
	var publishing bool
	pool, isPool := query.(*pgxpool.Pool)
	cacheStmt := isPool && usePoolCachedStatement(pool)
	var row pgx.Row
	if grant := taskSourceGrant(ctx); grant != nil {
		hint, _, err := grant.store.taskSourceRootHint(ctx, source.root)
		if err != nil {
			return "", err
		}
		if cacheStmt {
			row = query.QueryRow(ctx, readMediaPublicationRevisionTaskSQL, pgx.QueryExecModeCacheStatement,
				source.mediaFile.Item.ID, source.root.id, source.root.libraryID, hint.bindingRevision)
		} else {
			row = query.QueryRow(ctx, readMediaPublicationRevisionTaskSQL,
				source.mediaFile.Item.ID, source.root.id, source.root.libraryID, hint.bindingRevision)
		}
	} else if cacheStmt {
		row = query.QueryRow(ctx, readMediaPublicationRevisionDefaultSQL, pgx.QueryExecModeCacheStatement,
			source.mediaFile.Item.ID, source.root.id, source.root.libraryID)
	} else {
		row = query.QueryRow(ctx, readMediaPublicationRevisionDefaultSQL,
			source.mediaFile.Item.ID, source.root.id, source.root.libraryID)
	}
	err := row.Scan(&revision, &publishing)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("%w: read media publication barrier: %w", ErrUnavailable, err)
	}
	if publishing {
		return "", fmt.Errorf("%w: this media source is being published", ErrBusy)
	}
	return revision, nil
}

// captureMediaPublicationRead follows authorization inside the caller's media
// snapshot. It is intentionally separate from readIndexedMediaSource: the
// publication executor must still inspect its own old and candidate snapshots.
func captureMediaPublicationRead(ctx context.Context, query mediaOperationQuerier, source *indexedMediaSource) error {
	if source == nil {
		return ErrInvalidInput
	}
	revision, err := readMediaPublicationRevision(ctx, query, *source)
	if err != nil {
		return err
	}
	source.publicationRevision = revision
	return nil
}

// checkOpenedMediaPublication observes a fresh statement after descriptor
// opening. No database connection is retained across filesystem work. If a
// publication committed between the authorized snapshot and the open, either
// its reservation or its changed complete source stamp rejects the new reader.
func (s *Store) checkOpenedMediaPublication(ctx context.Context, source indexedMediaSource) error {
	if source.publicationRevision == "" {
		return fmt.Errorf("%w: public media source lacks a publication snapshot", ErrUnavailable)
	}
	revision, err := readMediaPublicationRevision(ctx, s.pool, source)
	if err != nil {
		return err
	}
	if revision != source.publicationRevision {
		return fmt.Errorf("%w: %w: catalog changed while opening media", ErrUnavailable, ErrSourceChanged)
	}
	return nil
}

func (s *Store) openPublicMediaSource(ctx context.Context, source indexedMediaSource) (*os.File, error) {
	file, err := s.openMediaSource(ctx, source)
	if err != nil {
		return nil, err
	}
	delivered := false
	defer func() {
		if !delivered {
			_ = file.Close()
		}
	}()
	if err := s.checkOpenedMediaPublication(ctx, source); err != nil {
		return nil, err
	}
	delivered = true
	return file, nil
}

// openPublicMediaSourceWarm prefers the cached approved *os.Root descriptor
// when warm (reducing cold directory opens) while preserving the exact
// root-binding, metadata identity, and post-open publication barrier checks.
func (s *Store) openPublicMediaSourceWarm(ctx context.Context, source indexedMediaSource) (*os.File, error) {
	warm, err := s.borrowWarmMediaSourceRoot(source.root)
	if err != nil {
		return nil, err
	}
	if warm == nil {
		return s.openPublicMediaSource(ctx, source)
	}
	if err := s.checkMediaSourceRootAdmission(ctx, source); err != nil {
		_ = warm.releasePrimary(ctx)
		return nil, err
	}
	file, err := warm.openMediaSourceAndRelease(ctx, source)
	if err != nil {
		return nil, err
	}
	delivered := false
	defer func() {
		if !delivered {
			_ = file.Close()
		}
	}()
	if err := s.checkOpenedMediaPublication(ctx, source); err != nil {
		return nil, err
	}
	delivered = true
	return file, nil
}

// openDirectOriginalMediaSourceWarm opens a verified Direct Play source via the
// warm approved *os.Root without repeating the post-open publication query.
// OpenDirectOriginalMediaByToken already checks media_operations in its single
// read query, registers the originalSourceLease before calling this opener (so
// any in-process publication retires it via retireSource), and verifies the
// exact physical file identity (dev, ino, size, mtime, ctime) on the opened fd.
func (s *Store) openDirectOriginalMediaSourceWarm(ctx context.Context, source indexedMediaSource) (*os.File, error) {
	warm, err := s.borrowWarmMediaSourceRoot(source.root)
	if err != nil {
		return nil, err
	}
	if warm == nil {
		return s.openPublicMediaSource(ctx, source)
	}
	if err := s.checkMediaSourceRootAdmission(ctx, source); err != nil {
		_ = warm.releasePrimary(ctx)
		return nil, err
	}
	return warm.openMediaSourceAndRelease(ctx, source)
}
