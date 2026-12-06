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
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/primaryio"
)

var errDirectTokenFallback = errors.New("direct original token fast path fallback")

// DirectOriginalStreamTokenResult carries the authenticated Emby principal and
// optional read-only PlaySession correlation resolved alongside the primary
// media source snapshot in one atomic read-only statement.
type DirectOriginalStreamTokenResult struct {
	Principal           identity.Principal
	PlaySessionID       string
	PlaySessionResolved bool
	TouchDue            bool
}

var readDirectOriginalMediaByTokenSQL = `WITH auth AS MATERIALIZED (
	SELECT s.id, s.user_id, s.client_name, s.device_id, s.device_name, s.client_version,
		s.device_registry_id, s.expires_at, s.last_seen_at, s.local_auth
	FROM sessions s
	WHERE s.token_hash = $1
		AND s.kind = 'emby'
		AND s.revoked_at IS NULL
		AND s.expires_at > clock_timestamp()
		AND (NOT s.local_auth OR $2::boolean)
)
SELECT
	u.id, u.name, u.is_administrator, u.is_disabled, u.has_password,
	u.created_at, u.policy, u.configuration,
	u.local_password_hash IS NOT NULL, u.profile_pin_ciphertext IS NOT NULL,
	a.id, a.client_name, a.device_id,
	COALESCE(d.custom_name, a.device_name), a.client_version,
	a.expires_at, a.last_seen_at,
	(a.last_seen_at IS NULL OR a.last_seen_at <= clock_timestamp() - interval '15 seconds') AS touch_due,
	m.id, m.library_id, m.type, m.path, m.media,
	m.relative_path, m.file_identity, m.file_size, m.modified_at,
	m.root_id, m.root_library_id, m.root_path, m.root_allowed_path, m.root_relative_path, m.binding_revision,
	m.pub_revision, m.publishing, m.has_extra_or_theme,
	p.id,
	($4::text <> '' AND p.id IS NULL AND EXISTS (
		SELECT 1 FROM client_playback_references cr
		WHERE cr.user_id = u.id AND cr.auth_session_id = a.id AND cr.device_id = a.device_id AND cr.client_nonce = $4
	)) AS has_client_play_ref,
	clock_timestamp()
FROM auth a
JOIN users u ON u.id = a.user_id
LEFT JOIN devices d ON d.id = a.device_registry_id AND d.deleted_at IS NULL
LEFT JOIN LATERAL (
	SELECT i.id, i.library_id, i.type, i.path, i.media,
		i.relative_path, i.file_identity, i.file_size, i.modified_at,
		r.id AS root_id, r.library_id AS root_library_id, r.path AS root_path,
		r.allowed_path AS root_allowed_path, r.relative_path AS root_relative_path, r.binding_revision,
		` + MediaOperationSourceRevisionSQL + ` AS pub_revision,
		EXISTS (SELECT 1 FROM media_operations publication WHERE publication.source_item_id=i.id
			AND publication.publication_phase IN ('prepared','catalog_committed')) AS publishing,
		(EXISTS (SELECT 1 FROM item_extra_resources pe WHERE pe.resource_item_id=i.id AND pe.active)
			OR EXISTS (SELECT 1 FROM item_theme_resources pt WHERE pt.resource_item_id=i.id AND pt.active)) AS has_extra_or_theme
	FROM items i JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
	WHERE i.id = $3 AND NOT i.is_folder AND i.media IS NOT NULL
		AND i.type IN ('Movie', 'Episode', 'Video')
		AND ` + directItemSQL("i") + `
) m ON true
LEFT JOIN play_sessions p ON $4::text <> ''
	AND p.id = $4
	AND p.user_id = u.id
	AND p.auth_session_id = a.id
	AND p.device_id = a.device_id
	AND p.item_id = m.id
	AND p.media_source_id = 'mediasource_' || m.id
	AND p.application_client_id IS NULL
	AND NOT p.is_dynamic
	AND p.state IN ('Prepared', 'Playing', 'Paused')
	AND p.expires_at > clock_timestamp()
WHERE NOT u.is_disabled`

// OpenDirectOriginalMediaByToken collapses Emby token authentication, primary
// media revalidation, and optional PlaySession correlation for steady-state
// Direct Play video requests into one statement-cached read-only SQL query
// without row locks. Any non-standard condition (application key, due activity
// touch, restricted policy, missing/audio/extra item, or client play-session
// alias) returns handled=false, err=nil so the HTTP layer falls back cleanly to
// requireEmby + videoStream.
func (s *Store) OpenDirectOriginalMediaByToken(
	prepare, ctx context.Context,
	tokenDigest [32]byte,
	peerIP, itemID, sourceID, playSessionRef, expectedUserID, expectedDeviceID string,
	beforeOpen func(DirectOriginalStreamTokenResult, MediaFile) error,
) (DirectOriginalStreamTokenResult, *os.File, MediaFile, *primaryio.ReadSeeker, bool, error) {
	if s == nil || s.pool == nil || prepare == nil || ctx == nil {
		return DirectOriginalStreamTokenResult{}, nil, MediaFile{}, nil, false, nil
	}
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') ||
		strings.ContainsRune(sourceID, '\x00') || strings.ContainsRune(playSessionRef, '\x00') {
		return DirectOriginalStreamTokenResult{}, nil, MediaFile{}, nil, false, nil
	}
	if playSessionRef != "" && !validClientPlaybackReference(playSessionRef) {
		return DirectOriginalStreamTokenResult{}, nil, MediaFile{}, nil, false, nil
	}
	localPeer := identity.IsLocalPeer(peerIP)
	var resolved DirectOriginalStreamTokenResult
	readSnapshot := func(readCtx context.Context, _ Subject, itemID, sourceID string) (indexedMediaSource, error) {
		readCtx, release, err := beginMediaSourceAuthorization(readCtx)
		if err != nil {
			return indexedMediaSource{}, err
		}
		defer release()
		var (
			principal           identity.Principal
			createdAt           *time.Time
			expiresAt           *time.Time
			foundItemID         *string
			itemLibraryID       *string
			itemType            *string
			itemPath            *string
			encodedMedia        []byte
			relativePath        *string
			fileIdentity        *string
			fileSize            *int64
			modified            *time.Time
			rootID              *string
			rootLibraryID       *string
			rootPath            *string
			rootAllowedPath     *string
			rootRelativePath    *string
			rootBindingRevision *int64
			publicationRevision *string
			publishing          *bool
			hasExtraOrTheme     *bool
			matchedPlayID       *string
			hasClientPlayRef    bool
			touchDue            bool
			observedAt          time.Time
		)
		var row pgx.Row
		if usePoolCachedStatement(s.pool) {
			row = s.pool.QueryRow(readCtx, readDirectOriginalMediaByTokenSQL, pgx.QueryExecModeCacheStatement,
				tokenDigest[:], localPeer, itemID, playSessionRef)
		} else {
			row = s.pool.QueryRow(readCtx, readDirectOriginalMediaByTokenSQL,
				tokenDigest[:], localPeer, itemID, playSessionRef)
		}
		err = row.Scan(
			&principal.User.ID, &principal.User.Name, &principal.User.IsAdministrator, &principal.User.IsDisabled,
			&principal.User.HasPassword, &createdAt, &principal.User.Policy, &principal.User.Configuration,
			&principal.User.HasLocalPassword, &principal.User.HasProfilePin,
			&principal.SessionID, &principal.Client.Name, &principal.Client.DeviceID,
			&principal.Client.Device, &principal.Client.Version,
			&expiresAt, &principal.LastSeenAt, &touchDue,
			&foundItemID, &itemLibraryID, &itemType, &itemPath, &encodedMedia,
			&relativePath, &fileIdentity, &fileSize, &modified,
			&rootID, &rootLibraryID, &rootPath, &rootAllowedPath, &rootRelativePath, &rootBindingRevision,
			&publicationRevision, &publishing, &hasExtraOrTheme,
			&matchedPlayID, &hasClientPlayRef, &observedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if err != nil {
			return indexedMediaSource{}, fmt.Errorf("%w: direct token media revalidation: %w", ErrUnavailable, err)
		}
		if expectedUserID != "" && expectedUserID != principal.User.ID ||
			expectedDeviceID != "" && expectedDeviceID != principal.Client.DeviceID {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		principal.Kind = "emby"
		principal.PeerIP = peerIP
		if createdAt != nil {
			principal.User.CreatedAt = *createdAt
		}
		if expiresAt != nil {
			principal.ExpiresAt = *expiresAt
		}
		runtimePolicy, lockedOut, err := identity.ParseRuntimePolicyWithLockout(principal.User.Policy)
		if err != nil || lockedOut || !runtimePolicy.EnableMediaPlayback ||
			!runtimePolicy.AllowsDevice(principal.Client.DeviceID) ||
			!runtimePolicy.AllowsAccessAt(observedAt) ||
			(!runtimePolicy.EnableRemoteAccess && !localPeer) {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		access, err := parseLibraryPolicy(principal.User.Policy)
		if err != nil {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		access.userID, access.administrator = principal.User.ID, principal.User.IsAdministrator
		if principal.User.IsAdministrator {
			access.all = true
		}
		if !access.canPlay {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		p := access.policy
		if len(p.ExcludedSubFolders) != 0 || p.MaxParentalRating != nil || len(p.BlockUnratedItems) != 0 ||
			len(p.BlockedTags) != 0 || len(p.IncludeTags) != 0 {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if foundItemID == nil || *itemLibraryID == collectionLibraryID || (hasExtraOrTheme != nil && *hasExtraOrTheme) {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if !access.all && !slices.Contains(access.folders, *itemLibraryID) {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if hasClientPlayRef {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if publishing != nil && *publishing {
			return indexedMediaSource{}, fmt.Errorf("%w: this media source is being published", ErrBusy)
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
			decoded, err := decodeMediaInfoCached(encodedMedia)
			if err != nil {
				return indexedMediaSource{}, fmt.Errorf("%w: decode media revalidation snapshot: %w", ErrUnavailable, err)
			}
			item.Media = decoded
		}
		snapshot, err = prepareIndexedMediaSourceSnapshot(snapshot, sourceID, modified, access.canPlay)
		if err != nil {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		snapshot, err = finishIndexedMediaSourceSnapshot(snapshot)
		if err != nil {
			return indexedMediaSource{}, errDirectTokenFallback
		}
		if err := s.sealPrimaryMediaReadSnapshot(readCtx, &snapshot); err != nil {
			return indexedMediaSource{}, err
		}
		res := DirectOriginalStreamTokenResult{
			Principal:           principal,
			PlaySessionResolved: true,
			TouchDue:            touchDue,
		}
		if matchedPlayID != nil {
			res.PlaySessionID = *matchedPlayID
		}
		resolved = res
		return snapshot, nil
	}
	opener := func(openCtx context.Context, snapshot indexedMediaSource) (*os.File, error) {
		if beforeOpen != nil {
			if err := beforeOpen(resolved, snapshot.mediaFile); err != nil {
				return nil, err
			}
		}
		return s.openPublicMediaSourceWarm(openCtx, snapshot)
	}
	file, source, content, err := s.openPreparedOriginalReadFor(prepare, ctx, Subject{}, itemID, sourceID, "", false, readSnapshot, opener)
	if err != nil {
		if errors.Is(err, errDirectTokenFallback) {
			return DirectOriginalStreamTokenResult{}, nil, MediaFile{}, nil, false, nil
		}
		return DirectOriginalStreamTokenResult{}, nil, MediaFile{}, nil, true, err
	}
	return resolved, file, source, content, true, nil
}
