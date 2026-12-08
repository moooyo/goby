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

var readPlaybackMediaSourceSingleQuerySQL = `WITH cat_flags AS MATERIALIZED (
	SELECT
		NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)) AS no_themes,
		NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)) AS no_extras,
		EXISTS(SELECT 1 FROM media_operations WHERE publication_phase IN ('prepared','catalog_committed') LIMIT 1) AS has_publishing,
		(EXISTS(SELECT 1 FROM item_subtitles WHERE active LIMIT 1)
			OR EXISTS(SELECT 1 FROM item_owned_subtitles WHERE active LIMIT 1)
			OR EXISTS(SELECT 1 FROM item_bitmap_subtitles WHERE active LIMIT 1)) AS has_subtitles,
		EXISTS(SELECT 1 FROM analysis_detections WHERE auto_published LIMIT 1) AS has_intro_detections,
		EXISTS(SELECT 1 FROM analysis_credits_detections WHERE auto_published LIMIT 1) AS has_credits_detections
)
SELECT
	u.is_administrator, u.is_disabled, u.policy,
	CASE WHEN r.id IS NOT NULL THEN i.id END,
	CASE WHEN r.id IS NOT NULL THEN i.library_id END,
	CASE WHEN r.id IS NOT NULL THEN i.name END,
	CASE WHEN r.id IS NOT NULL THEN i.type END,
	CASE WHEN r.id IS NOT NULL THEN i.path END,
	CASE WHEN r.id IS NOT NULL THEN i.media END,
	CASE WHEN r.id IS NOT NULL THEN i.relative_path END,
	CASE WHEN r.id IS NOT NULL THEN i.file_identity END,
	CASE WHEN r.id IS NOT NULL THEN i.file_size END,
	CASE WHEN r.id IS NOT NULL THEN i.modified_at END,
	r.id, r.library_id, r.path, r.allowed_path, r.relative_path, r.binding_revision,
	CASE WHEN r.id IS NOT NULL THEN ` + MediaOperationSourceRevisionSQL + ` END,
	CASE WHEN r.id IS NOT NULL THEN (cf.has_publishing AND EXISTS (SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
		AND publication.publication_phase IN ('prepared','catalog_committed'))) END,
	CASE WHEN r.id IS NOT NULL THEN ((NOT cf.no_extras AND EXISTS (SELECT 1 FROM item_extra_resources pe WHERE pe.resource_item_id=i.id AND pe.active))
		OR (NOT cf.no_themes AND EXISTS (SELECT 1 FROM item_theme_resources pt WHERE pt.resource_item_id=i.id AND pt.active))) END,
	CASE WHEN r.id IS NOT NULL THEN (cf.has_subtitles AND (EXISTS(SELECT 1 FROM item_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)
		OR EXISTS(SELECT 1 FROM item_owned_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)
		OR EXISTS(SELECT 1 FROM item_bitmap_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active))) END,
	CASE WHEN r.id IS NOT NULL THEN ` + itemIntroColumn + ` END,
	CASE WHEN r.id IS NOT NULL THEN ` + itemCreditsColumn + ` END,
	CASE WHEN r.id IS NOT NULL AND i.type IN ('Movie','Episode') THEN ` + introSourceRevisionSQL + ` ELSE '' END,
	CASE WHEN r.id IS NOT NULL AND i.type='Episode' THEN (cf.has_intro_detections AND EXISTS(SELECT 1 FROM analysis_detections ad WHERE ad.item_id=i.id AND ad.auto_published)) ELSE false END,
	CASE WHEN r.id IS NOT NULL AND i.type IN ('Movie','Episode') THEN (cf.has_credits_detections AND EXISTS(SELECT 1 FROM analysis_credits_detections acd WHERE acd.item_id=i.id AND acd.auto_published)) ELSE false END,
	COALESCE(d.playback_position_ticks, 0),
	COALESCE(d.remembered_media_source_id, ''),
	COALESCE(d.remembered_media_stamp, ''),
	CASE WHEN r.id IS NULL OR (d.remembered_audio_stream_index IS NULL AND d.remembered_subtitle_stream_index IS NULL) THEN ''
		ELSE ` + playbackSelectionStampSQL + ` END,
	d.remembered_audio_stream_index,
	d.remembered_subtitle_stream_index
	FROM users u
	CROSS JOIN cat_flags cf
	LEFT JOIN items i ON i.id = $2 AND NOT i.is_folder AND i.media IS NOT NULL
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND ` + directItemWithFlagsSQL("i", "cf") + `
	LEFT JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
	LEFT JOIN user_item_data d ON r.id IS NOT NULL AND d.user_id = u.id AND d.item_id = i.id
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
		resumeTicks             int64
		storedSource            string
		storedStamp             string
		currentStamp            string
		audioStreamIndex        *int
		subtitleStreamIndex     *int
	)
	err = poolQueryRowCached(ctx, s.pool, readPlaybackMediaSourceSingleQuerySQL, subject.UserID, itemID).Scan(
		&administrator, &disabled, &policyRaw,
		&foundItemID, &itemLibraryID, &itemName, &itemType, &itemPath, &encodedMedia,
		&relativePath, &fileIdentity, &fileSize, &modified,
		&rootID, &rootLibraryID, &rootPath, &rootAllowedPath, &rootRelativePath, &rootBindingRevision,
		&publicationRevision, &publishing, &hasExtraOrTheme, &hasAnySubtitle,
		&encodedIntro, &encodedCredits, &analysisSourceRevision, &hasDetectedIntro, &hasDetectedCredits,
		&resumeTicks, &storedSource, &storedStamp, &currentStamp, &audioStreamIndex, &subtitleStreamIndex,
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
	if !access.hasUnrestrictedContentPolicy() {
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
		decoded, err := s.decodeMediaInfo(encodedMedia)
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
	prefs := PlaybackPreferences{
		ResumeTicks:         resumeTicks,
		AudioStreamIndex:    audioStreamIndex,
		SubtitleStreamIndex: subtitleStreamIndex,
	}
	if snapshot.mediaFile.SourceID != storedSource || currentStamp == "" || currentStamp != storedStamp {
		prefs.AudioStreamIndex, prefs.SubtitleStreamIndex = nil, nil
	}
	snapshot.mediaFile.PlaybackPreferences = &prefs
	snapshot, err = finishIndexedMediaSourceSnapshot(snapshot)
	if err != nil {
		return indexedMediaSource{}, true, err
	}
	if err := s.sealPrimaryMediaReadSnapshot(ctx, &snapshot); err != nil {
		return indexedMediaSource{}, true, err
	}
	return snapshot, true, nil
}
