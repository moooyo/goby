package library

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/primaryio"
	"github.com/moooyo/goby/internal/subtitle"
)

var subtitleSourceWorkers = make(chan struct{}, 4)

type subtitleWorkResult struct {
	content SubtitleContent
	err     error
}

// Cancellation abandons delivery, not the worker's slot. Blocking filesystem
// work retains its slot until every descriptor and buffer has been cleaned up.
func runSubtitleWorker(ctx context.Context, slots chan struct{}, work func() (SubtitleContent, error)) (SubtitleContent, error) {
	if err := ctx.Err(); err != nil {
		return SubtitleContent{}, err
	}
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return SubtitleContent{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-slots
		return SubtitleContent{}, err
	}
	result := make(chan subtitleWorkResult)
	go func() {
		defer func() { <-slots }()
		if ctx.Err() != nil {
			return
		}
		content, err := work()
		if err != nil {
			content = SubtitleContent{}
		}
		select {
		case result <- subtitleWorkResult{content: content, err: err}:
		case <-ctx.Done():
		}
	}()
	select {
	case result := <-result:
		if err := ctx.Err(); err != nil {
			return SubtitleContent{}, err
		}
		return result.content, result.err
	case <-ctx.Done():
		return SubtitleContent{}, ctx.Err()
	}
}

// ReadSubtitle accepts catalog identifiers only. Every request checks current
// authorization, the primary media snapshot, and the sidecar bytes even when
// an HTTP caller already holds a converted or conditional response cache.
func (s *Store) ReadSubtitle(ctx context.Context, userID, itemID, mediaSourceID string, index int) (SubtitleContent, error) {
	return s.ReadSubtitleFor(ctx, Subject{UserID: userID}, itemID, mediaSourceID, index)
}

// ReadSubtitleFor authorizes and checks both catalog sources before storage work.
func (s *Store) ReadSubtitleFor(ctx context.Context, subject Subject, itemID, mediaSourceID string, index int) (SubtitleContent, error) {
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') ||
		strings.ContainsRune(mediaSourceID, '\x00') || index < 0 || index > maxSubtitleStreamIndex {
		return SubtitleContent{}, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return SubtitleContent{}, ErrUnavailable
	}
	return runSubtitleWorker(ctx, subtitleSourceWorkers, func() (SubtitleContent, error) {
		primary, initialTrack, err := s.readSubtitleSnapshotFor(ctx, subject, itemID, mediaSourceID, index)
		if err != nil {
			return SubtitleContent{}, err
		}
		if s.metadataStore != nil && initialTrack.Owned {
			return SubtitleContent{Data: initialTrack.ownedData, Info: initialTrack.Subtitle, ModifiedAt: initialTrack.ModifiedAt}, nil
		}
		if initialTrack.Detached {
			return s.readDetachedSubtitleContent(ctx, subject, itemID, mediaSourceID, index, initialTrack)
		}
		operation, hint, err := s.prepareSidecarRootIO(ctx, primary.root)
		if err != nil {
			return SubtitleContent{}, err
		}
		var content SubtitleContent
		err = operation.Run(ctx, primary.root.id, primaryio.Foreground, func(work context.Context) error {
			if err := s.checkSidecarRootHint(work, hint); err != nil {
				return err
			}
			// Admission can wait for another root consumer. Repeat both policy
			// and source selection before the first filesystem operation.
			current, track, err := s.readSubtitleSnapshotFor(work, subject, itemID, mediaSourceID, index)
			if err != nil {
				return err
			}
			if current.root != primary.root {
				return fmt.Errorf("%w: %w: subtitle root changed while queued", ErrUnavailable, ErrSourceChanged)
			}
			content, err = s.readSubtitleContent(work, current, track)
			return err
		})
		err = errors.Join(err, operation.Close())
		if err != nil {
			return SubtitleContent{}, err
		}
		return content, nil
	})
}

// ReadExternalSubtitleIfPresentFor serves standalone active sidecar subtitles
// for standard unrestricted users in one atomic single-statement snapshot before
// admission and one after admission, avoiding a redundant media revalidation
// open and BEGIN/COMMIT overhead. Any embedded stream, owned/detached subtitle,
// restricted policy, non-ordinary item, or missing sidecar returns handled=false
// so the caller runs its standard RevalidateMediaSourceFor + ReadSubtitleFor flow.
func (s *Store) ReadExternalSubtitleIfPresentFor(ctx context.Context, subject Subject, itemID, mediaSourceID string, index int) (SubtitleContent, bool, error) {
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') ||
		strings.ContainsRune(mediaSourceID, '\x00') || index < 0 || index > maxSubtitleStreamIndex {
		return SubtitleContent{}, true, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return SubtitleContent{}, true, ErrUnavailable
	}
	primary, _, handled, err := s.readSidecarSubtitleSingleQueryFor(ctx, subject, itemID, mediaSourceID, index)
	if !handled {
		return SubtitleContent{}, false, nil
	}
	if err != nil {
		return SubtitleContent{}, true, err
	}
	content, err := runSubtitleWorker(ctx, subtitleSourceWorkers, func() (SubtitleContent, error) {
		operation, hint, err := s.prepareSidecarRootIO(ctx, primary.root)
		if err != nil {
			return SubtitleContent{}, err
		}
		var out SubtitleContent
		err = operation.Run(ctx, primary.root.id, primaryio.Foreground, func(work context.Context) error {
			if err := s.checkSidecarRootHint(work, hint); err != nil {
				return err
			}
			// Admission can wait for another root consumer. Repeat both policy
			// and source selection before the first filesystem operation.
			current, track, ok, err := s.readSidecarSubtitleSingleQueryFor(work, subject, itemID, mediaSourceID, index)
			if !ok {
				current, track, err = s.readSubtitleSnapshotFor(work, subject, itemID, mediaSourceID, index)
			}
			if err != nil {
				return err
			}
			if current.root != primary.root {
				return fmt.Errorf("%w: %w: subtitle root changed while queued", ErrUnavailable, ErrSourceChanged)
			}
			if s.metadataStore != nil && track.Owned {
				out = SubtitleContent{Data: track.ownedData, Info: track.Subtitle, ModifiedAt: track.ModifiedAt}
				return nil
			}
			if track.Detached {
				out, err = s.readDetachedSubtitleContent(work, subject, itemID, mediaSourceID, index, track)
				return err
			}
			out, err = s.readSubtitleContent(work, current, track)
			return err
		})
		err = errors.Join(err, operation.Close())
		if err != nil {
			return SubtitleContent{}, err
		}
		return out, nil
	})
	return content, true, err
}

func (s *Store) readSubtitleContent(ctx context.Context, primary indexedMediaSource, source storedSubtitle) (SubtitleContent, error) {
	var data []byte
	err := s.withSubtitlePrimarySource(ctx, primary, func() error {
		var err error
		data, err = s.readSubtitleSource(ctx, primary, source)
		return err
	})
	if err != nil {
		return SubtitleContent{}, err
	}
	modifiedAt := source.ModifiedAt
	if changedAt := time.Unix(0, source.changeTimeNs).UTC(); changedAt.After(modifiedAt) {
		modifiedAt = changedAt
	}
	return SubtitleContent{Data: data, Info: source.Subtitle, ModifiedAt: modifiedAt}, nil
}

// One source descriptor covers a bounded sequence of subtitle reads. Its final
// fresh open also checks the current catalog publication before any success is
// delivered; every descriptor remains owned until actual retirement completes.
func (s *Store) withSubtitlePrimarySource(ctx context.Context, primary indexedMediaSource, work func() error) (resultErr error) {
	file, err := s.openPublicMediaSource(ctx, primary)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, closePrimarySidecarResource(ctx, file)) }()
	if err := work(); err != nil {
		return err
	}
	// Recheck the original descriptor and pathname after sidecar storage work.
	// Reading the video contents is unnecessary for this snapshot contract.
	after, err := file.Stat()
	if err != nil {
		return fmt.Errorf("%w: primary media metadata cannot be rechecked during subtitle reading", ErrUnavailable)
	}
	if !primary.matches(after) {
		return fmt.Errorf("%w: %w: primary media changed during subtitle reading", ErrUnavailable, ErrSourceChanged)
	}
	current, err := s.openPublicMediaSource(ctx, primary)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, closePrimarySidecarResource(ctx, current)) }()
	currentInfo, err := current.Stat()
	if err != nil {
		return fmt.Errorf("%w: current media metadata cannot be read during subtitle reading", ErrUnavailable)
	}
	if !sameMediaSourceFile(after, currentInfo) {
		return fmt.Errorf("%w: %w: primary media was replaced during subtitle reading", ErrUnavailable, ErrSourceChanged)
	}
	return ctx.Err()
}

var readSubtitleSnapshotSingleSQL = `SELECT
	u.is_administrator, u.is_disabled, u.policy,
	i.id, i.library_id, i.type, i.path, i.media,
	i.relative_path, i.file_identity, i.file_size, i.modified_at,
	CASE WHEN i.id IS NULL THEN false ELSE NOT (` + ordinaryItemSQL("i") + `) END AS non_ordinary,
	r.id, r.library_id, r.path, r.allowed_path, r.relative_path,
	CASE WHEN i.id IS NOT NULL AND r.id IS NOT NULL THEN ` + MediaOperationSourceRevisionSQL + ` ELSE '' END,
	CASE WHEN i.id IS NOT NULL THEN EXISTS (
		SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
		AND publication.publication_phase IN ('prepared','catalog_committed')
	) ELSE false END,
	s.stream_index, s.codec, s.language, s.title, s.mime_type,
	s.source_hash, s.is_default, s.is_forced, s.is_hearing_impaired,
	s.file_size, s.modified_at, s.relative_path, s.file_identity, s.change_time_ns, s.root_id, s.detached
FROM users u
LEFT JOIN items i ON i.id = $2
	AND NOT i.is_folder AND i.media IS NOT NULL
	AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
LEFT JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
LEFT JOIN item_subtitles s ON s.item_id = i.id AND s.root_id = r.id AND s.stream_index = $3 AND s.active
WHERE u.id = $1`

// readSidecarSubtitleSingleQueryFor executes readSubtitleSnapshotSingleSQL as a
// single atomic statement directly on the pool (no BEGIN/COMMIT round-trips) for
// active non-detached sidecar subtitles of standard unrestricted users. Embedded
// streams, owned/detached subtitles, restricted policies, non-ordinary items, or
// missing tracks return handled=false so callers run their standard path.
func (s *Store) readSidecarSubtitleSingleQueryFor(ctx context.Context, subject Subject, itemID, sourceID string, index int) (indexedMediaSource, storedSubtitle, bool, error) {
	if s == nil || s.pool == nil || subject.UserID == "" || subject.ApplicationCredentialID != "" || taskSourceGrant(ctx) != nil {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	var (
		administrator, disabled bool
		policyRaw               []byte
		foundItemID             *string
		itemLibraryID           *string
		itemType                *string
		itemPath                *string
		mediaRaw                []byte
		relPath                 *string
		fileIdentity            *string
		fileSize                *int64
		modified                *time.Time
		nonOrdinary             bool
		rootID, rootLibID       *string
		rootPath, rootAllowed   *string
		rootRelPath             *string
		pubRev                  string
		publishing              bool
		subIdx                  *int
		subCodec, subLang       *string
		subTitle, subMIME       *string
		subTag                  *string
		subDef, subForc, subHI  *bool
		subSize                 *int64
		subMod                  *time.Time
		subRelPath, subIdent    *string
		subChangeNs             *int64
		subRootID               *string
		subDetached             *bool
	)
	var row pgx.Row
	if usePoolCachedStatement(s.pool) {
		row = s.pool.QueryRow(ctx, readSubtitleSnapshotSingleSQL, pgx.QueryExecModeCacheStatement, subject.UserID, itemID, index)
	} else {
		row = s.pool.QueryRow(ctx, readSubtitleSnapshotSingleSQL, subject.UserID, itemID, index)
	}
	err := row.Scan(
		&administrator, &disabled, &policyRaw,
		&foundItemID, &itemLibraryID, &itemType, &itemPath, &mediaRaw,
		&relPath, &fileIdentity, &fileSize, &modified, &nonOrdinary,
		&rootID, &rootLibID, &rootPath, &rootAllowed, &rootRelPath,
		&pubRev, &publishing,
		&subIdx, &subCodec, &subLang, &subTitle, &subMIME,
		&subTag, &subDef, &subForc, &subHI,
		&subSize, &subMod, &subRelPath, &subIdent, &subChangeNs, &subRootID, &subDetached,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrForbidden
	}
	if err != nil {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	if disabled {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	access.userID, access.administrator = subject.UserID, administrator
	if administrator {
		access.all = true
	}
	if !access.canPlay {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrForbidden
	}
	p := access.policy
	if len(p.ExcludedSubFolders) != 0 || p.MaxParentalRating != nil || len(p.BlockUnratedItems) != 0 ||
		len(p.BlockedTags) != 0 || len(p.IncludeTags) != 0 {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	if foundItemID == nil || rootID == nil {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrNotFound
	}
	if nonOrdinary {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	if !access.all && !slices.Contains(access.folders, *itemLibraryID) {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrNotFound
	}
	var decoded *media.Info
	if len(mediaRaw) != 0 && string(mediaRaw) != "null" {
		decoded, err = decodeMediaInfoCached(mediaRaw)
		if err != nil {
			return indexedMediaSource{}, storedSubtitle{}, false, nil
		}
	}
	if decoded == nil || len(decoded.Streams) == 0 || sourceID != media.SourceID(*foundItemID) {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrNotFound
	}
	for _, stream := range decoded.Streams {
		if stream.Index == index && !stream.IsExternal {
			return indexedMediaSource{}, storedSubtitle{}, false, nil
		}
	}
	if subIdx == nil || (subDetached != nil && *subDetached) {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	track := storedSubtitle{
		Subtitle: Subtitle{
			Index:             *subIdx,
			Codec:             *subCodec,
			Language:          *subLang,
			Title:             *subTitle,
			MIMEType:          *subMIME,
			Tag:               *subTag,
			IsDefault:         *subDef,
			IsForced:          *subForc,
			IsHearingImpaired: *subHI,
			Size:              *subSize,
			ModifiedAt:        subMod.UTC(),
			Filename:          filepath.Base(filepath.FromSlash(*subRelPath)),
			Detached:          *subDetached,
		},
		relativePath: *subRelPath,
		identity:     *subIdent,
		changeTimeNs: *subChangeNs,
		rootID:       *subRootID,
	}
	if track.Index <= highestEmbeddedStreamIndex(decoded) {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrNotFound
	}
	if decoded.ProbeVersion < media.CurrentProbeVersion || decoded.FileChangeTimeNs <= 0 ||
		modified == nil || modified.IsZero() || fileIdentity == nil || *fileIdentity == "" || fileSize == nil || *fileSize <= 0 {
		return indexedMediaSource{}, storedSubtitle{}, true, fmt.Errorf("%w: primary media snapshot is outdated; rescan required", ErrUnavailable)
	}
	snapshot := indexedMediaSource{
		mediaFile: MediaFile{
			Item: Item{
				ID:        *foundItemID,
				LibraryID: *itemLibraryID,
				Type:      *itemType,
				Path:      *itemPath,
				Media:     decoded,
				CanPlay:   true,
			},
			SourceID:   sourceID,
			Size:       *fileSize,
			ModifiedAt: modified.UTC(),
		},
		relativePath:        *relPath,
		identity:            *fileIdentity,
		publicationRevision: pubRev,
		root: libraryRoot{
			id:           *rootID,
			libraryID:    *rootLibID,
			path:         *rootPath,
			allowedPath:  *rootAllowed,
			relativePath: *rootRelPath,
		},
	}
	if err := validateMediaSource(snapshot); err != nil {
		return indexedMediaSource{}, storedSubtitle{}, true, err
	}
	if err := validateSubtitleSnapshot(snapshot, track); err != nil {
		return indexedMediaSource{}, storedSubtitle{}, true, err
	}
	if publishing {
		return indexedMediaSource{}, storedSubtitle{}, true, fmt.Errorf("%w: this media source is being published", ErrBusy)
	}
	return snapshot, track, true, nil
}

// readSubtitleSnapshotFastFor collapses user authorization, item/root lookup,
// active sidecar subtitle lookup, and media publication barrier capture into a
// single statement-cached SELECT inside one repeatable-read transaction for
// standard unrestricted users. Owned subtitles reuse the same transaction; any
// restricted content policy, application credential, non-ordinary/extra/theme
// item, or task source grant falls back cleanly to readSubtitleSnapshotsFor.
func (s *Store) readSubtitleSnapshotFastFor(ctx context.Context, subject Subject, itemID, sourceID string, index int) (indexedMediaSource, storedSubtitle, bool, error) {
	if s == nil || s.pool == nil || subject.UserID == "" || subject.ApplicationCredentialID != "" || taskSourceGrant(ctx) != nil {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return indexedMediaSource{}, storedSubtitle{}, true, fmt.Errorf("%w: begin subtitle read: %w", ErrUnavailable, err)
	}
	defer tx.Rollback(ctx)
	var (
		administrator, disabled bool
		policyRaw               []byte
		foundItemID             *string
		itemLibraryID           *string
		itemType                *string
		itemPath                *string
		mediaRaw                []byte
		relPath                 *string
		fileIdentity            *string
		fileSize                *int64
		modified                *time.Time
		nonOrdinary             bool
		rootID, rootLibID       *string
		rootPath, rootAllowed   *string
		rootRelPath             *string
		pubRev                  string
		publishing              bool
		subIdx                  *int
		subCodec, subLang       *string
		subTitle, subMIME       *string
		subTag                  *string
		subDef, subForc, subHI  *bool
		subSize                 *int64
		subMod                  *time.Time
		subRelPath, subIdent    *string
		subChangeNs             *int64
		subRootID               *string
		subDetached             *bool
	)
	cacheStmt := usePoolCachedStatement(s.pool)
	row := txQueryRowCached(ctx, tx, cacheStmt, readSubtitleSnapshotSingleSQL, subject.UserID, itemID, index)
	err = row.Scan(
		&administrator, &disabled, &policyRaw,
		&foundItemID, &itemLibraryID, &itemType, &itemPath, &mediaRaw,
		&relPath, &fileIdentity, &fileSize, &modified, &nonOrdinary,
		&rootID, &rootLibID, &rootPath, &rootAllowed, &rootRelPath,
		&pubRev, &publishing,
		&subIdx, &subCodec, &subLang, &subTitle, &subMIME,
		&subTag, &subDef, &subForc, &subHI,
		&subSize, &subMod, &subRelPath, &subIdent, &subChangeNs, &subRootID, &subDetached,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrForbidden
	}
	if err != nil {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	if disabled {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	access.userID, access.administrator = subject.UserID, administrator
	if administrator {
		access.all = true
	}
	if !access.canPlay {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrForbidden
	}
	p := access.policy
	if len(p.ExcludedSubFolders) != 0 || p.MaxParentalRating != nil || len(p.BlockUnratedItems) != 0 ||
		len(p.BlockedTags) != 0 || len(p.IncludeTags) != 0 {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	if foundItemID == nil || rootID == nil {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrNotFound
	}
	if nonOrdinary {
		return indexedMediaSource{}, storedSubtitle{}, false, nil
	}
	if !access.all && !slices.Contains(access.folders, *itemLibraryID) {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrNotFound
	}
	var decoded *media.Info
	if len(mediaRaw) != 0 && string(mediaRaw) != "null" {
		decoded, err = decodeMediaInfoCached(mediaRaw)
		if err != nil {
			return indexedMediaSource{}, storedSubtitle{}, false, nil
		}
	}
	if decoded == nil || len(decoded.Streams) == 0 || sourceID != media.SourceID(*foundItemID) {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrNotFound
	}
	var track storedSubtitle
	if subIdx != nil {
		track = storedSubtitle{
			Subtitle: Subtitle{
				Index:             *subIdx,
				Codec:             *subCodec,
				Language:          *subLang,
				Title:             *subTitle,
				MIMEType:          *subMIME,
				Tag:               *subTag,
				IsDefault:         *subDef,
				IsForced:          *subForc,
				IsHearingImpaired: *subHI,
				Size:              *subSize,
				ModifiedAt:        subMod.UTC(),
				Filename:          filepath.Base(filepath.FromSlash(*subRelPath)),
				Detached:          *subDetached,
			},
			relativePath: *subRelPath,
			identity:     *subIdent,
			changeTimeNs: *subChangeNs,
			rootID:       *subRootID,
		}
	} else {
		track, err = readOwnedSubtitle(ctx, tx, itemID, *rootID, index)
		if errors.Is(err, pgx.ErrNoRows) {
			return indexedMediaSource{}, storedSubtitle{}, true, ErrNotFound
		}
		if err != nil {
			return indexedMediaSource{}, storedSubtitle{}, true, fmt.Errorf("%w: read indexed subtitle: %w", ErrUnavailable, err)
		}
	}
	if track.Index <= highestEmbeddedStreamIndex(decoded) {
		return indexedMediaSource{}, storedSubtitle{}, true, ErrNotFound
	}
	if decoded.ProbeVersion < media.CurrentProbeVersion || decoded.FileChangeTimeNs <= 0 ||
		modified == nil || modified.IsZero() || fileIdentity == nil || *fileIdentity == "" || fileSize == nil || *fileSize <= 0 {
		return indexedMediaSource{}, storedSubtitle{}, true, fmt.Errorf("%w: primary media snapshot is outdated; rescan required", ErrUnavailable)
	}
	snapshot := indexedMediaSource{
		mediaFile: MediaFile{
			Item: Item{
				ID:        *foundItemID,
				LibraryID: *itemLibraryID,
				Type:      *itemType,
				Path:      *itemPath,
				Media:     decoded,
				CanPlay:   true,
			},
			SourceID:   sourceID,
			Size:       *fileSize,
			ModifiedAt: modified.UTC(),
		},
		relativePath:        *relPath,
		identity:            *fileIdentity,
		publicationRevision: pubRev,
		root: libraryRoot{
			id:           *rootID,
			libraryID:    *rootLibID,
			path:         *rootPath,
			allowedPath:  *rootAllowed,
			relativePath: *rootRelPath,
		},
	}
	if err := validateMediaSource(snapshot); err != nil {
		return indexedMediaSource{}, storedSubtitle{}, true, err
	}
	if err := validateSubtitleSnapshot(snapshot, track); err != nil {
		return indexedMediaSource{}, storedSubtitle{}, true, err
	}
	if track.Owned {
		track.ownedValidated = true
	}
	if publishing {
		return indexedMediaSource{}, storedSubtitle{}, true, fmt.Errorf("%w: this media source is being published", ErrBusy)
	}
	if err := tx.Commit(ctx); err != nil {
		return indexedMediaSource{}, storedSubtitle{}, true, fmt.Errorf("%w: complete authorized subtitle read: %w", ErrUnavailable, err)
	}
	return snapshot, track, true, nil
}

func (s *Store) readSubtitleSnapshotFor(ctx context.Context, subject Subject, itemID, sourceID string, index int) (indexedMediaSource, storedSubtitle, error) {
	if primary, track, handled, err := s.readSubtitleSnapshotFastFor(ctx, subject, itemID, sourceID, index); handled {
		return primary, track, err
	}
	primary, tracks, err := s.readSubtitleSnapshotsFor(ctx, subject, itemID, sourceID, []int{index}, false)
	if err != nil {
		return indexedMediaSource{}, storedSubtitle{}, err
	}
	return primary, tracks[0], nil
}

func (s *Store) readSubtitleSnapshotsFor(ctx context.Context, subject Subject, itemID, sourceID string, indices []int, discardOwnedContent bool) (indexedMediaSource, []storedSubtitle, error) {
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return indexedMediaSource{}, nil, err
	}
	defer tx.Rollback(ctx)
	if !access.canPlay {
		return indexedMediaSource{}, nil, ErrForbidden
	}
	var snapshot indexedMediaSource
	var modified *time.Time
	item, err := scanItem(tx.QueryRow(ctx, "SELECT "+access.itemColumnsSQL()+`,
		i.relative_path, i.file_identity, i.file_size, i.modified_at,
		r.id, r.library_id, r.path, r.allowed_path, r.relative_path
		FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE i.id = $1 AND NOT i.is_folder AND i.media IS NOT NULL
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND ($2::boolean OR i.library_id = ANY($3::text[])) AND `+access.directSQL("i"), itemID, access.all, access.folders),
		&snapshot.relativePath, &snapshot.identity, &snapshot.mediaFile.Size, &modified,
		&snapshot.root.id, &snapshot.root.libraryID, &snapshot.root.path, &snapshot.root.allowedPath, &snapshot.root.relativePath)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexedMediaSource{}, nil, ErrNotFound
	}
	if err != nil {
		return indexedMediaSource{}, nil, fmt.Errorf("%w: read subtitle media snapshot: %w", ErrUnavailable, err)
	}
	if item.Media == nil || len(item.Media.Streams) == 0 || sourceID != media.SourceID(item.ID) {
		return indexedMediaSource{}, nil, ErrNotFound
	}
	tracks := make([]storedSubtitle, 0, len(indices))
	highestEmbedded := highestEmbeddedStreamIndex(item.Media)
	for position, index := range indices {
		track, err := scanStoredSubtitle(tx.QueryRow(ctx, "SELECT "+subtitleColumns+` FROM item_subtitles s
			WHERE s.item_id = $1 AND s.root_id = $2 AND s.stream_index = $3 AND s.active`, itemID, snapshot.root.id, index))
		if errors.Is(err, pgx.ErrNoRows) {
			track, err = readOwnedSubtitle(ctx, tx, itemID, snapshot.root.id, index)
		}
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && track.Index <= highestEmbedded) {
			return indexedMediaSource{}, nil, ErrNotFound
		}
		if err != nil {
			return indexedMediaSource{}, nil, fmt.Errorf("%w: read indexed subtitle: %w", ErrUnavailable, err)
		}
		if position == 0 {
			// Preserve the single-track selector's not-found precedence over
			// outdated primary metadata while preparing the source only once.
			if item.Media.ProbeVersion < media.CurrentProbeVersion || item.Media.FileChangeTimeNs <= 0 ||
				modified == nil || modified.IsZero() || snapshot.identity == "" || snapshot.mediaFile.Size <= 0 {
				return indexedMediaSource{}, nil, fmt.Errorf("%w: primary media snapshot is outdated; rescan required", ErrUnavailable)
			}
			item.CanPlay = true
			snapshot.mediaFile.Item = item
			snapshot.mediaFile.SourceID = sourceID
			snapshot.mediaFile.ModifiedAt = modified.UTC()
			if err := validateMediaSource(snapshot); err != nil {
				return indexedMediaSource{}, nil, err
			}
		}
		if err := validateSubtitleSnapshot(snapshot, track); err != nil {
			return indexedMediaSource{}, nil, err
		}
		if track.Owned {
			track.ownedValidated = true
		}
		// Validation-only groups consume owned payloads in the authorized
		// snapshot, retaining metadata rather than up to eight full buffers.
		if discardOwnedContent {
			track.ownedData = nil
			track.ownedValidated = false
		}
		tracks = append(tracks, track)
	}
	if err := captureMediaPublicationRead(ctx, tx, &snapshot); err != nil {
		return indexedMediaSource{}, nil, err
	}
	// Authorization and both catalog sources share one repeatable read snapshot;
	// release the database before touching potentially unavailable storage.
	if err := tx.Commit(ctx); err != nil {
		return indexedMediaSource{}, nil, fmt.Errorf("%w: complete authorized subtitle read: %w", ErrUnavailable, err)
	}
	return snapshot, tracks, nil
}

func validateSubtitleSnapshot(primary indexedMediaSource, source storedSubtitle) error {
	if source.Owned {
		if source.rootID != primary.root.id {
			return fmt.Errorf("%w: owned subtitle root differs from primary media", ErrUnavailable)
		}
		return validateOwnedSubtitle(source)
	}
	path := filepath.FromSlash(source.relativePath)
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(primary.relativePath), filepath.Ext(primary.relativePath)))
	stem := strings.ToLower(strings.TrimSuffix(source.Filename, filepath.Ext(source.Filename)))
	validName := stem == base || strings.HasPrefix(stem, base+".")
	if !validMediaSourceRelativePath(path) || filepath.Clean(path) != path ||
		filepath.Dir(path) != filepath.Dir(filepath.FromSlash(primary.relativePath)) ||
		source.rootID != primary.root.id || !validName || source.identity == "" || source.changeTimeNs <= 0 ||
		source.Size < 1 || source.Size > subtitle.MaxInputBytes || source.ModifiedAt.IsZero() ||
		source.MIMEType == "" || source.MIMEType != subtitleMIME(source.Codec) ||
		strings.ToLower(filepath.Ext(source.Filename)) != "."+source.Codec || len(source.Tag) != 64 {
		return fmt.Errorf("%w: invalid indexed subtitle path or metadata", ErrUnavailable)
	}
	if _, err := hex.DecodeString(source.Tag); err != nil || strings.ToLower(source.Tag) != source.Tag {
		return fmt.Errorf("%w: invalid indexed subtitle hash", ErrUnavailable)
	}
	if _, ok := subtitleNameMetadata(source.Filename, stem[len(base):], source.Codec); !ok {
		return fmt.Errorf("%w: invalid indexed subtitle filename", ErrUnavailable)
	}
	return nil
}

func (source storedSubtitle) matches(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Size() == source.Size && samePersistedFileIdentity(info, source.identity) &&
		catalogModifiedTime(info).Equal(source.ModifiedAt) && media.FileChangeTime(info) == source.changeTimeNs
}

func (s *Store) readSubtitleSource(ctx context.Context, primary indexedMediaSource, source storedSubtitle) (_ []byte, resultErr error) {
	if source.Owned {
		if !source.ownedValidated {
			if err := validateOwnedSubtitle(source); err != nil {
				return nil, err
			}
		}
		return source.ownedData, nil
	}
	root, err := s.openLibraryRoot(primary.root)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, closePrimarySidecarResource(ctx, root)) }()
	directoryPath := filepath.Dir(filepath.FromSlash(source.relativePath))
	parent, err := openRegisteredRoot(root, directoryPath)
	if err != nil {
		return nil, fmt.Errorf("%w: subtitle directory cannot be opened safely", ErrUnavailable)
	}
	defer func() { resultErr = errors.Join(resultErr, closePrimarySidecarResource(ctx, parent)) }()
	file, err := openScanFile(parent, source.Filename)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %w: indexed subtitle was removed while opening", ErrUnavailable, ErrSourceChanged)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w: indexed subtitle cannot be opened safely", ErrUnavailable, ErrSourceChanged)
	}
	defer func() { resultErr = errors.Join(resultErr, closePrimarySidecarResource(ctx, file)) }()
	opened, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: open subtitle metadata cannot be read", ErrUnavailable)
	}
	if !source.matches(opened) {
		return nil, fmt.Errorf("%w: %w: indexed subtitle changed before reading; rescan required", ErrUnavailable, ErrSourceChanged)
	}
	data, err := readSubtitleBytes(ctx, file)
	if err != nil {
		return nil, fmt.Errorf("%w: read subtitle bytes: %w", ErrUnavailable, err)
	}
	if int64(len(data)) != source.Size {
		return nil, fmt.Errorf("%w: %w: indexed subtitle size changed while reading; rescan required", ErrUnavailable, ErrSourceChanged)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return data, nil
}
