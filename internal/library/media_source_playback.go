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
)

var readPlaybackMediaSourceSingleQuerySQL = `SELECT
	u.is_administrator, u.is_disabled, u.policy,
	m.id, m.library_id, m.name, m.type, m.path, m.media,
	m.relative_path, m.file_identity, m.file_size, m.modified_at,
	m.root_id, m.root_library_id, m.root_path, m.root_allowed_path, m.root_relative_path, m.binding_revision,
	m.pub_revision, m.publishing, m.has_extra_or_theme, m.has_any_subtitle,
	m.intro, m.credits, m.analysis_rev, m.has_intro, m.has_credits
	FROM users u
	LEFT JOIN LATERAL (
		SELECT i.id, i.library_id, i.name, i.type, i.path, i.media,
			i.relative_path, i.file_identity, i.file_size, i.modified_at,
			r.id AS root_id, r.library_id AS root_library_id, r.path AS root_path,
			r.allowed_path AS root_allowed_path, r.relative_path AS root_relative_path, r.binding_revision,
			` + MediaOperationSourceRevisionSQL + ` AS pub_revision,
			EXISTS (SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
				AND publication.publication_phase IN ('prepared','catalog_committed')) AS publishing,
			(EXISTS (SELECT 1 FROM item_extra_resources pe WHERE pe.resource_item_id=i.id AND pe.active)
				OR EXISTS (SELECT 1 FROM item_theme_resources pt WHERE pt.resource_item_id=i.id AND pt.active)) AS has_extra_or_theme,
			(EXISTS(SELECT 1 FROM item_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)
				OR EXISTS(SELECT 1 FROM item_owned_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)
				OR EXISTS(SELECT 1 FROM item_bitmap_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)) AS has_any_subtitle,
			` + itemIntroColumn + ` AS intro,
			` + itemCreditsColumn + ` AS credits,
			CASE WHEN i.type IN ('Movie','Episode') THEN ` + introSourceRevisionSQL + ` ELSE '' END AS analysis_rev,
			CASE WHEN i.type='Episode' THEN EXISTS(SELECT 1 FROM analysis_detections ad WHERE ad.item_id=i.id AND ad.auto_published) ELSE false END AS has_intro,
			CASE WHEN i.type IN ('Movie','Episode') THEN EXISTS(SELECT 1 FROM analysis_credits_detections acd WHERE acd.item_id=i.id AND acd.auto_published) ELSE false END AS has_credits
		FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE i.id = $2 AND NOT i.is_folder AND i.media IS NOT NULL
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND ` + directItemSQL("i") + `
	) m ON true
	WHERE u.id = $1`

// OpenPlaybackMediaFor opens an authorized primary media source for PlaybackInfo
// negotiation with the exact same physical readability proof, warm-root
// governance, and post-open publication barrier as OpenMediaFor, while omitting
// catalog-entity, metadata-state, album-ancestor, and empty subtitle queries.
func (s *Store) OpenPlaybackMediaFor(ctx context.Context, subject Subject, itemID, mediaSourceID string) (*os.File, MediaFile, error) {
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') || strings.ContainsRune(mediaSourceID, '\x00') {
		return nil, MediaFile{}, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return nil, MediaFile{}, ErrUnavailable
	}
	return s.openPublicMediaSourcePipelined(ctx, itemID, func(ctx context.Context) (indexedMediaSource, error) {
		return s.readPlaybackMediaSourceFor(ctx, subject, itemID, mediaSourceID)
	})
}

func (s *Store) readPlaybackMediaSourceFor(ctx context.Context, subject Subject, itemID, sourceID string) (indexedMediaSource, error) {
	if subject.ApplicationCredentialID == "" && taskSourceGrant(ctx) == nil {
		if snapshot, handled, err := s.readPlaybackMediaSourceSingleQuery(ctx, subject, itemID, sourceID); handled {
			return snapshot, err
		}
	}
	return s.readMediaSourceFor(ctx, subject, itemID, sourceID)
}

func (s *Store) readPlaybackMediaSourceSingleQuery(ctx context.Context, subject Subject, itemID, sourceID string) (indexedMediaSource, bool, error) {
	if !validSubject(subject) {
		return indexedMediaSource{}, true, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return indexedMediaSource{}, true, ErrUnavailable
	}
	ctx, release, err := beginMediaSourceAuthorization(ctx)
	if err != nil {
		return indexedMediaSource{}, true, err
	}
	defer release()

	var (
		administrator, disabled bool
		policyRaw               []byte
		foundItemID             *string
		itemLibraryID           *string
		itemName                *string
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
		hasAnySubtitle          *bool
		encodedIntro            []byte
		encodedCredits          []byte
		analysisSourceRevision  *string
		hasDetectedIntro        *bool
		hasDetectedCredits      *bool
	)
	err = poolQueryRowCached(ctx, s.pool, readPlaybackMediaSourceSingleQuerySQL, subject.UserID, itemID).Scan(
		&administrator, &disabled, &policyRaw,
		&foundItemID, &itemLibraryID, &itemName, &itemType, &itemPath, &encodedMedia,
		&relativePath, &fileIdentity, &fileSize, &modified,
		&rootID, &rootLibraryID, &rootPath, &rootAllowedPath, &rootRelativePath, &rootBindingRevision,
		&publicationRevision, &publishing, &hasExtraOrTheme, &hasAnySubtitle,
		&encodedIntro, &encodedCredits, &analysisSourceRevision, &hasDetectedIntro, &hasDetectedCredits,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexedMediaSource{}, true, ErrForbidden
	}
	if err != nil {
		return indexedMediaSource{}, true, fmt.Errorf("%w: read playback media source: %w", ErrUnavailable, err)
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
	p := access.policy
	if len(p.ExcludedSubFolders) != 0 || p.MaxParentalRating != nil || len(p.BlockUnratedItems) != 0 ||
		len(p.BlockedTags) != 0 || len(p.IncludeTags) != 0 {
		return indexedMediaSource{}, false, nil
	}
	if foundItemID == nil {
		return indexedMediaSource{}, true, ErrNotFound
	}
	if *itemLibraryID == collectionLibraryID || (hasExtraOrTheme != nil && *hasExtraOrTheme) || (hasAnySubtitle != nil && *hasAnySubtitle) {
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
	item.Name = *itemName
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
		decoded, err := decodeMediaInfoCached(encodedMedia)
		if err != nil {
			return indexedMediaSource{}, true, fmt.Errorf("%w: decode playback media source: %w", ErrUnavailable, err)
		}
		item.Media = decoded
	}
	if err := projectItemIntro(item, encodedIntro); err != nil {
		return indexedMediaSource{}, true, err
	}
	if err := projectItemCredits(item, encodedCredits); err != nil {
		return indexedMediaSource{}, true, err
	}
	if analysisSourceRevision != nil {
		item.AnalysisSourceRevision = *analysisSourceRevision
		item.AnalysisProjectionChecked = *analysisSourceRevision != ""
	}
	if hasDetectedIntro != nil {
		item.HasDetectedIntro = *hasDetectedIntro
	}
	if hasDetectedCredits != nil {
		item.HasDetectedCredits = *hasDetectedCredits
	}
	item.Subtitles = []Subtitle{}
	item.BitmapSubtitles = []BitmapSubtitle{}
	item.bitmapSubtitleFacts = []storedBitmapSubtitle{}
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
