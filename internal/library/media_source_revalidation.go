package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/primaryio"
)

func usePoolCachedStatement(pool *pgxpool.Pool) bool {
	if pool == nil {
		return false
	}
	cfg := pool.Config()
	if cfg == nil || cfg.ConnConfig == nil || cfg.BeforeConnect != nil {
		return false
	}
	cc := cfg.ConnConfig
	return cc.DefaultQueryExecMode == pgx.QueryExecModeCacheDescribe && cc.StatementCacheCapacity > 0
}

var readMediaRevalidationSingleQuerySQL = `WITH cat_flags AS MATERIALIZED (
	SELECT
		NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)) AS no_themes,
		NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)) AS no_extras,
		EXISTS(SELECT 1 FROM media_operations WHERE publication_phase IN ('prepared','catalog_committed') LIMIT 1) AS has_publishing
)
SELECT
	u.is_administrator, u.is_disabled, u.policy,
	m.id, m.library_id, m.type, m.path, m.media,
	m.relative_path, m.file_identity, m.file_size, m.modified_at,
	m.root_id, m.root_library_id, m.root_path, m.root_allowed_path, m.root_relative_path, m.binding_revision,
	m.pub_revision, m.publishing, m.has_extra_or_theme
	FROM users u
	CROSS JOIN cat_flags cf
	LEFT JOIN LATERAL (
		SELECT i.id, i.library_id, i.type, i.path, i.media,
			i.relative_path, i.file_identity, i.file_size, i.modified_at,
			r.id AS root_id, r.library_id AS root_library_id, r.path AS root_path,
			r.allowed_path AS root_allowed_path, r.relative_path AS root_relative_path, r.binding_revision,
			` + MediaOperationSourceRevisionSQL + ` AS pub_revision,
			(cf.has_publishing AND EXISTS (SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
				AND publication.publication_phase IN ('prepared','catalog_committed'))) AS publishing,
			((NOT cf.no_extras AND EXISTS (SELECT 1 FROM item_extra_resources pe WHERE pe.resource_item_id=i.id AND pe.active))
				OR (NOT cf.no_themes AND EXISTS (SELECT 1 FROM item_theme_resources pt WHERE pt.resource_item_id=i.id AND pt.active))) AS has_extra_or_theme
		FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE i.id = $2 AND NOT i.is_folder AND i.media IS NOT NULL
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND ` + directItemWithFlagsSQL("i", "cf") + `
	) m ON true
	WHERE u.id = $1`

// RevalidateMediaSourceFor opens a fresh authorized source for an already
// captured delivery plan. Item contains only ID, LibraryID, Type, Path, CanPlay,
// the complete primary media facts, and optionally current external subtitles.
// Catalog metadata, entities, parents and intro projections are deliberately
// absent. Initial playback planning and public item projection must continue
// to use OpenMediaFor. No permission or filesystem observations are cached.
func (s *Store) RevalidateMediaSourceFor(ctx context.Context, subject Subject, itemID, sourceID string, includeSubtitles bool) (*os.File, MediaFile, error) {
	return s.revalidateMediaSourceFor(ctx, subject, itemID, sourceID, includeSubtitles, false)
}

// RevalidateBackgroundMediaSourceFor uses the same authority and source checks
// but joins actual storage work and reserves foreground capacity for viewers.
func (s *Store) RevalidateBackgroundMediaSourceFor(ctx context.Context, subject Subject, itemID, sourceID string) (*os.File, MediaFile, error) {
	return s.revalidateMediaSourceFor(ctx, subject, itemID, sourceID, false, true)
}

// VerifyMediaSourceFor revalidates subject access, catalog metadata, and
// physical file identity on disk via warm-root Lstat without opening a new
// source descriptor, spawning a handoff worker, or running a duplicate
// post-open catalog query. Falls back to RevalidateMediaSourceFor on cold roots.
func (s *Store) VerifyMediaSourceFor(ctx context.Context, subject Subject, itemID, sourceID string, includeSubtitles bool, hinted MediaFile) (MediaFile, error) {
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') || strings.ContainsRune(sourceID, '\x00') {
		return MediaFile{}, ErrInvalidInput
	}
	if s == nil || s.pool == nil || s.closing.Load() {
		return MediaFile{}, ErrUnavailable
	}
	worker, finish, err := s.beginMediaSourceLifetime(ctx)
	if err != nil {
		return MediaFile{}, err
	}
	defer finish()
	var root mediaSourceRootKey
	var domain string
	classified := false
	if proof := hinted.primaryReadProof; proof != nil && proof.store == s {
		if r, d, laneErr := s.mediaSourceRootLane(proof.hint); laneErr == nil {
			root, domain, classified = r, d, true
		}
	}
	if !classified {
		hint, err := s.prepareMediaSourceRoot(worker, false, func(ctx context.Context) (mediaSourceRootHint, error) { return s.readMediaSourceRootHint(ctx, itemID) })
		if err != nil {
			return MediaFile{}, err
		}
		root, domain, err = s.mediaSourceRootLane(hint)
		if err != nil {
			return MediaFile{}, err
		}
	}
	worker = mediaSourceAuthorizationContext(worker, root, domain, false)
	snapshot, err := s.readMediaRevalidationFor(worker, subject, itemID, sourceID, includeSubtitles)
	if err != nil {
		return MediaFile{}, err
	}
	warm, err := s.borrowWarmMediaSourceRoot(snapshot.root)
	if err != nil {
		return MediaFile{}, err
	}
	if warm == nil {
		file, current, err := s.RevalidateMediaSourceFor(ctx, subject, itemID, sourceID, includeSubtitles)
		if err != nil {
			return MediaFile{}, err
		}
		_ = file.Close()
		return current, nil
	}
	if err := s.runWarmMediaSourceVerify(ctx, root, domain, warm, snapshot); err != nil {
		return MediaFile{}, err
	}
	return snapshot.mediaFile, nil
}

func (s *Store) revalidateMediaSourceFor(ctx context.Context, subject Subject, itemID, sourceID string, includeSubtitles, background bool) (*os.File, MediaFile, error) {
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') || strings.ContainsRune(sourceID, '\x00') {
		return nil, MediaFile{}, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return nil, MediaFile{}, ErrUnavailable
	}
	if !background {
		return s.openPublicMediaSourcePipelined(ctx, itemID, func(ctx context.Context) (indexedMediaSource, error) {
			return s.readMediaRevalidationFor(ctx, subject, itemID, sourceID, includeSubtitles)
		})
	}
	return s.runPreparedMediaSourceWorker(ctx, background, func(ctx context.Context) (mediaSourceRootHint, error) {
		return s.readMediaSourceRootHint(ctx, itemID)
	}, func(ctx context.Context) (*os.File, MediaFile, error) {
		snapshot, err := s.readMediaRevalidationFor(ctx, subject, itemID, sourceID, includeSubtitles)
		if err != nil {
			return nil, MediaFile{}, err
		}
		if background {
			snapshot.mediaFile.primaryReadProof.class = primaryio.Background
		}
		// Reuse rooted pathname/descriptor identity checks and the fresh
		// post-open publication barrier, including a replaced directory entry.
		file, err := s.openPublicMediaSource(ctx, snapshot)
		if err != nil {
			return nil, MediaFile{}, err
		}
		return file, snapshot.mediaFile, nil
	}, func(ctx context.Context) error {
		_, err := s.readMediaRevalidationFor(ctx, subject, itemID, sourceID, includeSubtitles)
		return err
	})
}

func (s *Store) readMediaRevalidationFor(ctx context.Context, subject Subject, itemID, sourceID string, includeSubtitles bool) (indexedMediaSource, error) {
	ctx, release, err := beginMediaSourceAuthorization(ctx)
	if err != nil {
		return indexedMediaSource{}, err
	}
	defer release()
	if subject.ApplicationCredentialID == "" && !includeSubtitles && taskSourceGrant(ctx) == nil {
		if snapshot, handled, err := s.readMediaRevalidationSingleQuery(ctx, subject, itemID, sourceID); handled {
			return snapshot, err
		}
	}
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return indexedMediaSource{}, err
	}
	defer tx.Rollback(ctx)
	if !access.canPlay {
		return indexedMediaSource{}, ErrForbidden
	}
	captureInline := taskSourceGrant(ctx) == nil
	snapshot, err := s.readIndexedMediaRevalidationMode(ctx, tx, access, itemID, sourceID, includeSubtitles, captureInline)
	if err != nil {
		return indexedMediaSource{}, err
	}
	if !captureInline {
		if err := captureMediaPublicationRead(ctx, tx, &snapshot); err != nil {
			return indexedMediaSource{}, err
		}
	}
	// A blocked storage operation must not retain the policy transaction.
	if err := tx.Commit(ctx); err != nil {
		return indexedMediaSource{}, fmt.Errorf("%w: complete authorized media revalidation: %w", ErrUnavailable, err)
	}
	if err := s.sealPrimaryMediaReadSnapshot(ctx, &snapshot); err != nil {
		return indexedMediaSource{}, err
	}
	return snapshot, nil
}

// readMediaRevalidationSingleQuery collapses user authorization, slim media
// source lookup, and publication-barrier capture into one atomic read-only
// statement for unrestricted standard users, avoiding BEGIN/COMMIT and duplicate
// items/library_roots round-trips. Restricted policies or auxiliary resources
// fall back transparently to the full transactional path.
func (s *Store) readMediaRevalidationSingleQuery(ctx context.Context, subject Subject, itemID, sourceID string) (indexedMediaSource, bool, error) {
	if !validSubject(subject) {
		return indexedMediaSource{}, true, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return indexedMediaSource{}, true, ErrUnavailable
	}
	var (
		administrator, disabled bool
		policyRaw               []byte
		foundItemID             *string
		itemLibraryID           *string
		itemType                *string
		itemPath                *string
		encodedMedia            []byte
		relativePath            *string
		fileIdentity            *string
		fileSize                *int64
		modified                *time.Time
		rootID                  *string
		rootLibraryID           *string
		rootPath                *string
		rootAllowedPath         *string
		rootRelativePath        *string
		rootBindingRevision     *int64
		publicationRevision     *string
		publishing              *bool
		hasExtraOrTheme         *bool
	)
	var row pgx.Row
	if usePoolCachedStatement(s.pool) {
		row = s.pool.QueryRow(ctx, readMediaRevalidationSingleQuerySQL, pgx.QueryExecModeCacheStatement, subject.UserID, itemID)
	} else {
		row = s.pool.QueryRow(ctx, readMediaRevalidationSingleQuerySQL, subject.UserID, itemID)
	}
	err := row.Scan(&administrator, &disabled, &policyRaw,
		&foundItemID, &itemLibraryID, &itemType, &itemPath, &encodedMedia,
		&relativePath, &fileIdentity, &fileSize, &modified,
		&rootID, &rootLibraryID, &rootPath, &rootAllowedPath, &rootRelativePath, &rootBindingRevision,
		&publicationRevision, &publishing, &hasExtraOrTheme)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexedMediaSource{}, true, ErrForbidden
	}
	if err != nil {
		return indexedMediaSource{}, true, fmt.Errorf("%w: read media revalidation snapshot: %w", ErrUnavailable, err)
	}
	if disabled {
		return indexedMediaSource{}, true, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return indexedMediaSource{}, true, err
	}
	access.userID, access.administrator = subject.UserID, administrator
	if administrator {
		access.all = true
	}
	if !access.canPlay {
		return indexedMediaSource{}, true, ErrForbidden
	}
	if !access.hasUnrestrictedContentPolicy() {
		return indexedMediaSource{}, false, nil
	}
	if foundItemID == nil {
		return indexedMediaSource{}, true, ErrNotFound
	}
	if *itemLibraryID == collectionLibraryID || (hasExtraOrTheme != nil && *hasExtraOrTheme) {
		return indexedMediaSource{}, false, nil
	}
	if !access.all && !slices.Contains(access.folders, *itemLibraryID) {
		return indexedMediaSource{}, true, ErrNotFound
	}
	if publishing != nil && *publishing {
		return indexedMediaSource{}, true, fmt.Errorf("%w: this media source is being published", ErrBusy)
	}
	var snapshot indexedMediaSource
	item := &snapshot.mediaFile.Item
	item.ID = *foundItemID
	item.LibraryID = *itemLibraryID
	item.Type = *itemType
	item.Path = *itemPath
	snapshot.relativePath = *relativePath
	snapshot.identity = *fileIdentity
	snapshot.mediaFile.Size = *fileSize
	snapshot.root = libraryRoot{
		id:           *rootID,
		libraryID:    *rootLibraryID,
		path:         *rootPath,
		allowedPath:  *rootAllowedPath,
		relativePath: *rootRelativePath,
	}
	snapshot.rootBindingRevision = *rootBindingRevision
	if publicationRevision != nil {
		snapshot.publicationRevision = *publicationRevision
	}
	if len(encodedMedia) != 0 && string(encodedMedia) != "null" {
		decoded, err := s.decodeMediaInfo(encodedMedia)
		if err != nil {
			return indexedMediaSource{}, true, fmt.Errorf("%w: decode media revalidation snapshot: %w", ErrUnavailable, err)
		}
		item.Media = decoded
	}
	snapshot, err = prepareIndexedMediaSourceSnapshot(snapshot, sourceID, modified, access.canPlay)
	if err != nil {
		return indexedMediaSource{}, true, err
	}
	snapshot, err = finishIndexedMediaSourceSnapshot(snapshot)
	if err != nil {
		return indexedMediaSource{}, true, err
	}
	if err := s.sealPrimaryMediaReadSnapshot(ctx, &snapshot); err != nil {
		return indexedMediaSource{}, true, err
	}
	return snapshot, true, nil
}

func (s *Store) readIndexedMediaRevalidation(ctx context.Context, tx pgx.Tx, access libraryAccess, itemID, sourceID string, includeSubtitles bool) (indexedMediaSource, error) {
	return s.readIndexedMediaRevalidationMode(ctx, tx, access, itemID, sourceID, includeSubtitles, false)
}

func (s *Store) readIndexedMediaRevalidationMode(ctx context.Context, tx pgx.Tx, access libraryAccess, itemID, sourceID string, includeSubtitles, capturePublication bool) (indexedMediaSource, error) {
	var snapshot indexedMediaSource
	var modified *time.Time
	var encoded []byte
	var publicationRevision string
	var publishing bool
	pubColumns := `''::text, false`
	if capturePublication {
		pubColumns = MediaOperationSourceRevisionSQL + `,
			EXISTS (SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
				AND publication.publication_phase IN ('prepared','catalog_committed'))`
	}
	item := &snapshot.mediaFile.Item
	err := tx.QueryRow(ctx, `SELECT i.id, i.library_id, i.type, i.path, i.media,
		i.relative_path, i.file_identity, i.file_size, i.modified_at,
		r.id, r.library_id, r.path, r.allowed_path, r.relative_path, r.binding_revision,
		`+pubColumns+`
		FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE i.id = $1 AND NOT i.is_folder AND i.media IS NOT NULL
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND ($2::boolean OR i.library_id = ANY($3::text[])) AND `+access.directSQL("i"), itemID, access.all, access.folders).
		Scan(&item.ID, &item.LibraryID, &item.Type, &item.Path, &encoded,
			&snapshot.relativePath, &snapshot.identity, &snapshot.mediaFile.Size, &modified,
			&snapshot.root.id, &snapshot.root.libraryID, &snapshot.root.path, &snapshot.root.allowedPath, &snapshot.root.relativePath, &snapshot.rootBindingRevision,
			&publicationRevision, &publishing)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexedMediaSource{}, ErrNotFound
	}
	if err != nil {
		return indexedMediaSource{}, fmt.Errorf("%w: read media revalidation snapshot: %w", ErrUnavailable, err)
	}
	if capturePublication {
		if publishing {
			return indexedMediaSource{}, fmt.Errorf("%w: this media source is being published", ErrBusy)
		}
		snapshot.publicationRevision = publicationRevision
	}
	// Retain all primary probe facts: copied-track bitrate checks and bound
	// embedded subtitle validation must observe the same current stream facts
	// as complete opens, including fields added by future probe versions.
	if len(encoded) != 0 && string(encoded) != "null" {
		decoded, err := s.decodeMediaInfo(encoded)
		if err != nil {
			return indexedMediaSource{}, fmt.Errorf("%w: decode media revalidation snapshot: %w", ErrUnavailable, err)
		}
		item.Media = decoded
	}
	return completeIndexedMediaSource(ctx, tx, access, snapshot, sourceID, modified, includeSubtitles)
}
