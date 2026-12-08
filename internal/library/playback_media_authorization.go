package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
)

// PlaybackMediaAuthorization contains the current authority and source facts
// for one delivery authorization stage. It is never reusable across stages.
type PlaybackMediaAuthorization struct {
	Principal identity.Principal
	Play      PlaySession
	Source    MediaFile
}

// AuthorizePlaybackMediaFor combines credential, canonical playback and media
// validation in one short transaction. The principal must come from trusted
// authentication, and playID must be the canonical ID retained by the server.
// Compatible row locks protect the facts until the final database-clock check;
// no database connection or row lock survives a filesystem operation.
func (s *Store) AuthorizePlaybackMediaFor(ctx context.Context, principal identity.Principal, playID, itemID, sourceID string, includeSubtitles bool) (*os.File, PlaybackMediaAuthorization, error) {
	return s.AuthorizePlaybackMediaForChecked(ctx, principal, playID, itemID, sourceID, includeSubtitles, nil)
}

// AuthorizePlaybackMediaForChecked also applies an optional delivery-specific
// policy check after completing authority and before opening the source. The
// callback never runs while database locks or a database connection are held.
func (s *Store) AuthorizePlaybackMediaForChecked(ctx context.Context, principal identity.Principal, playID, itemID, sourceID string, includeSubtitles bool, check func(PlaybackMediaAuthorization) error) (*os.File, PlaybackMediaAuthorization, error) {
	owner := playbackMediaOwner(principal)
	if !validPlaybackMediaAuthority(principal, owner, playID, itemID, sourceID) {
		return nil, PlaybackMediaAuthorization{}, ErrInvalidInput
	}
	if s == nil || s.pool == nil || s.closing.Load() {
		return nil, PlaybackMediaAuthorization{}, ErrUnavailable
	}
	return s.openPlaybackMediaAuthorization(ctx, principal, owner, playID, itemID, sourceID, includeSubtitles, check)
}

// VerifyPlaybackMediaForChecked performs one fresh catalog authorization read
// and verifies the source file's physical identity on disk via Lstat without
// opening a retained descriptor, spawning a handoff worker, or running a second
// post-open publication query. Used for already-cached transcode artifacts that
// never read the original source bytes. Falls back to the full cold-root open
// when the warm root anchor is not yet published.
func (s *Store) VerifyPlaybackMediaForChecked(ctx context.Context, principal identity.Principal, playID, itemID, sourceID string, includeSubtitles bool, hinted MediaFile, check func(PlaybackMediaAuthorization) error) (PlaybackMediaAuthorization, error) {
	owner := playbackMediaOwner(principal)
	if !validPlaybackMediaAuthority(principal, owner, playID, itemID, sourceID) {
		return PlaybackMediaAuthorization{}, ErrInvalidInput
	}
	if s == nil || s.pool == nil || s.closing.Load() {
		return PlaybackMediaAuthorization{}, ErrUnavailable
	}
	worker, finish, err := s.beginMediaSourceLifetime(ctx)
	if err != nil {
		return PlaybackMediaAuthorization{}, err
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
			return PlaybackMediaAuthorization{}, err
		}
		root, domain, err = s.mediaSourceRootLane(hint)
		if err != nil {
			return PlaybackMediaAuthorization{}, err
		}
	}
	worker = mediaSourceAuthorizationContext(worker, root, domain, false)

	cacheEligible := !owner.ApplicationKey && !includeSubtitles && taskSourceGrant(ctx) == nil
	var hotKey hlsVerifyHotKey
	if cacheEligible {
		hotKey = hlsVerifyHotKey{
			userID:        owner.UserID,
			authSessionID: owner.SessionID,
			deviceID:      owner.DeviceID,
			localPeer:     identity.IsLocalPeer(owner.PeerIP),
			playID:        playID,
			itemID:        itemID,
			sourceID:      sourceID,
		}
		if entry, hit := s.hlsVerifyHot.get(hotKey); hit {
			if entry.validLocallyAt(time.Now()) {
				curAuth, curCat, epochErr := s.readRuntimeEpochsLinearizable(worker)
				if epochErr == nil && curAuth == entry.authEpoch && curCat == entry.catalogEpoch {
					snapshot := entry.snapshot
					if err := s.sealPrimaryMediaReadSnapshot(worker, &snapshot); err != nil {
						return PlaybackMediaAuthorization{}, err
					}
					current := PlaybackMediaAuthorization{
						Principal: clonePlaybackPrincipal(entry.principal, principal.PeerIP),
						Play:      clonePlaySession(entry.play),
						Source:    snapshot.mediaFile,
					}
					if check != nil {
						if err := check(current); err != nil {
							return PlaybackMediaAuthorization{}, err
						}
					}
					warm, err := s.borrowWarmMediaSourceRoot(snapshot.root)
					if err != nil {
						return PlaybackMediaAuthorization{}, err
					}
					if warm == nil {
						file, authorized, err := s.openPlaybackMediaAuthorization(ctx, principal, owner, playID, itemID, sourceID, includeSubtitles, check)
						if err != nil {
							return PlaybackMediaAuthorization{}, err
						}
						_ = file.Close()
						return authorized, nil
					}
					if err := s.runWarmMediaSourceVerify(ctx, root, domain, warm, snapshot); err != nil {
						return PlaybackMediaAuthorization{}, err
					}
					return current, nil
				}
				if epochErr == nil {
					s.hlsVerifyHot.delete(hotKey)
				}
			} else {
				s.hlsVerifyHot.delete(hotKey)
			}
		}
	}

	epochs := playbackAuthEpochCapture{enabled: cacheEligible}
	snapshot, current, err := s.readPlaybackMediaAuthorizationPreparedWithEpochs(worker, principal, owner, playID, itemID, sourceID, includeSubtitles, nil, nil, &epochs)
	if err != nil {
		return PlaybackMediaAuthorization{}, err
	}
	current.Source = snapshot.mediaFile
	if check != nil {
		if err := check(current); err != nil {
			return PlaybackMediaAuthorization{}, err
		}
	}
	warm, err := s.borrowWarmMediaSourceRoot(snapshot.root)
	if err != nil {
		return PlaybackMediaAuthorization{}, err
	}
	if warm == nil {
		// Cold root: use the full open path once to warm the root anchor safely.
		file, authorized, err := s.openPlaybackMediaAuthorization(ctx, principal, owner, playID, itemID, sourceID, includeSubtitles, check)
		if err != nil {
			return PlaybackMediaAuthorization{}, err
		}
		_ = file.Close()
		return authorized, nil
	}
	if err := s.runWarmMediaSourceVerify(ctx, root, domain, warm, snapshot); err != nil {
		return PlaybackMediaAuthorization{}, err
	}
	if epochs.stable() {
		if parsedPolicy, parseErr := identity.ParseRuntimePolicy(current.Principal.User.Policy); parseErr == nil {
			s.hlsVerifyHot.put(hotKey, &hlsVerifyHotEntry{
				authEpoch:          epochs.postAuth,
				catalogEpoch:       epochs.postCat,
				principal:          clonePlaybackPrincipal(current.Principal, ""),
				policy:             parsedPolicy,
				hasAccessSchedules: len(parsedPolicy.AccessSchedules) != 0,
				play:               clonePlaySession(current.Play),
				snapshot:           snapshot,
			})
		}
	}
	return current, nil
}

func validPlaybackMediaAuthority(principal identity.Principal, owner PlaybackOwner, playID, itemID, sourceID string) bool {
	return validPlaybackOwner(owner) && strings.TrimSpace(playID) != "" && !strings.ContainsRune(playID, '\x00') &&
		strings.TrimSpace(itemID) != "" && !strings.ContainsRune(itemID, '\x00') && !strings.ContainsRune(sourceID, '\x00') &&
		(owner.ApplicationKey && principal.ApplicationKeyID > 0 || !owner.ApplicationKey && principal.Kind == "emby")
}

// CompletePlaybackMediaAuthorization takes a second, catalog-only authority
// read after the caller has finished source I/O and closed the descriptor. The
// callback runs under the final authority SHARE locks and must be memory-only:
// no source work, database calls, or retirement callbacks. A callback may
// conservatively spend a one-shot grant even if transaction completion fails;
// the caller may report success only once this method returns nil.
func (s *Store) CompletePlaybackMediaAuthorization(ctx context.Context, principal identity.Principal, playID string, opened MediaFile, complete func(PlaybackMediaAuthorization) error) error {
	owner := playbackMediaOwner(principal)
	if complete == nil || !validPlaybackMediaAuthority(principal, owner, playID, opened.Item.ID, opened.SourceID) {
		return ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return ErrUnavailable
	}
	proof := opened.primaryReadProof
	if proof == nil || proof.store != s || opened.ReadVersion() == (MediaSourceReadVersion{}) {
		return ErrSourceChanged
	}
	worker, finish, err := s.beginMediaSourceLifetime(ctx)
	if err != nil {
		return err
	}
	defer finish()
	root, domain, err := s.mediaSourceRootLane(proof.hint)
	if err != nil {
		return err
	}
	worker = mediaSourceAuthorizationContext(worker, root, domain, false)
	_, _, err = s.readPlaybackMediaAuthorizationPrepared(worker, principal, owner, playID, proof.itemID, proof.sourceID, false, &proof.hint,
		func(snapshot indexedMediaSource, current PlaybackMediaAuthorization) error {
			if snapshot.mediaFile.ETag != proof.etag || snapshot.publicationRevision != proof.publicationRevision {
				return ErrSourceChanged
			}
			current.Source = snapshot.mediaFile
			return complete(current)
		})
	return err
}

func playbackMediaOwner(principal identity.Principal) PlaybackOwner {
	return PlaybackOwner{UserID: principal.User.ID, SessionID: principal.SessionID, DeviceID: principal.Client.DeviceID,
		PeerIP: principal.PeerIP, ApplicationClientID: principal.ClientSessionID, ApplicationKey: principal.IsApplicationKey()}
}

func (s *Store) readPlaybackMediaAuthorization(ctx context.Context, principal identity.Principal, owner PlaybackOwner, playID, itemID, sourceID string, includeSubtitles bool) (indexedMediaSource, PlaybackMediaAuthorization, error) {
	return s.readPlaybackMediaAuthorizationWithAdmission(ctx, principal, owner, playID, itemID, sourceID, includeSubtitles, nil)
}

func (s *Store) readPlaybackMediaAuthorizationWithAdmission(ctx context.Context, principal identity.Principal, owner PlaybackOwner, playID, itemID, sourceID string, includeSubtitles bool, admission func(indexedMediaSource) error) (indexedMediaSource, PlaybackMediaAuthorization, error) {
	var checked func(indexedMediaSource, PlaybackMediaAuthorization) error
	if admission != nil {
		checked = func(source indexedMediaSource, _ PlaybackMediaAuthorization) error { return admission(source) }
	}
	return s.readPlaybackMediaAuthorizationPrepared(ctx, principal, owner, playID, itemID, sourceID, includeSubtitles, nil, checked)
}

func (s *Store) readPlaybackMediaAuthorizationPrepared(ctx context.Context, principal identity.Principal, owner PlaybackOwner, playID, itemID, sourceID string, includeSubtitles bool, expectedBinding *mediaSourceRootHint, admission func(indexedMediaSource, PlaybackMediaAuthorization) error) (indexedMediaSource, PlaybackMediaAuthorization, error) {
	return s.readPlaybackMediaAuthorizationPreparedWithEpochs(ctx, principal, owner, playID, itemID, sourceID, includeSubtitles, expectedBinding, admission, nil)
}

func (s *Store) readPlaybackMediaAuthorizationPreparedWithEpochs(ctx context.Context, principal identity.Principal, owner PlaybackOwner, playID, itemID, sourceID string, includeSubtitles bool, expectedBinding *mediaSourceRootHint, admission func(indexedMediaSource, PlaybackMediaAuthorization) error, epochs *playbackAuthEpochCapture) (indexedMediaSource, PlaybackMediaAuthorization, error) {
	ctx, release, err := beginMediaSourceAuthorization(ctx)
	if err != nil {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, err
	}
	defer release()
	connection, err := s.pool.Acquire(ctx)
	if err != nil {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, fmt.Errorf("%w: acquire playback media authorization: %w", ErrUnavailable, err)
	}
	defer connection.Release()
	tx, err := connection.Begin(ctx)
	if err != nil {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, fmt.Errorf("%w: begin playback media authorization: %w", ErrUnavailable, err)
	}
	defer rollback(tx)
	// Keep the same account -> credential -> item -> playback lock order as
	// reports, Stop, policy mutation and playback preparation.
	captureEpochs := epochs != nil && epochs.enabled
	preAuth, preCat, preClean, err := lockPlaybackMediaAuthorityBatchWithEpochs(ctx, tx, principal, owner, captureEpochs)
	if err != nil {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, err
	}
	if captureEpochs {
		epochs.preAuth, epochs.preCat, epochs.preClean = preAuth, preCat, preClean
	}
	fresh, access, observation, err := readPlaybackMediaPrincipal(ctx, tx, principal)
	if err != nil {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, err
	}
	// Credential policy is fresh before item/source reads. Their complete
	// results are closed and validated before the play batch can wait.
	snapshot, err := readIndexedPlaybackMediaBatchWithCache(ctx, tx, s.mediaInfoCachePtr(), access, itemID, sourceID, includeSubtitles)
	if err != nil {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, err
	}
	if snapshot.mediaFile.Item.Media.DurationTicks < 0 {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, ErrNotFound
	}
	play, observedAt, isolation, binding, bindingErr, err := readPlaybackMediaPlayAndBindingBatch(ctx, tx, owner, playID, itemID, expectedBinding != nil, epochs)
	if err != nil {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, err
	}
	if play.IsDynamic {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, ErrSourceChanged
	}
	if play.ItemID != itemID || play.MediaSourceID != snapshot.mediaFile.SourceID || !play.live || !observedAt.Before(play.ExpiresAt) ||
		(play.State != "Prepared" && play.State != "Playing" && play.State != "Paused") {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, ErrNotFound
	}
	if err := observation.ValidateAt(observedAt); err != nil {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, err
	}
	if expectedBinding != nil {
		if bindingErr != nil {
			return indexedMediaSource{}, PlaybackMediaAuthorization{}, bindingErr
		}
		if binding != *expectedBinding || snapshot.root != binding.root || snapshot.rootBindingRevision != binding.bindingRevision {
			return indexedMediaSource{}, PlaybackMediaAuthorization{}, fmt.Errorf("%w: %w: prepared source binding changed", ErrUnavailable, ErrSourceChanged)
		}
	}
	authority := PlaybackMediaAuthorization{Principal: fresh, Play: play}
	// The admission hook is strictly memory-only and never enqueues. All
	// authority SHARE locks and the final database-clock check still apply at
	// the grant. Other policy callbacks and filesystem work remain outside.
	if admission != nil {
		if err := admission(snapshot, authority); err != nil {
			return indexedMediaSource{}, PlaybackMediaAuthorization{}, err
		}
	}
	// This transaction only reads and locks rows. READ COMMITTED has no
	// commit-time validation to retain, so discard its locks without committing
	// a transaction that has no business writes. Other isolation levels retain
	// their existing commit semantics. The acquired connection stays owned
	// until completion, including this active-transaction status check.
	if isolation == "read committed" {
		if connection.Conn().PgConn().TxStatus() != 'T' {
			return indexedMediaSource{}, PlaybackMediaAuthorization{}, fmt.Errorf("%w: playback media authorization transaction is not active", ErrUnavailable)
		}
		err = tx.Rollback(ctx)
	} else {
		err = tx.Commit(ctx)
	}
	if err != nil {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, fmt.Errorf("%w: complete playback media authorization: %w", ErrUnavailable, err)
	}
	connection.Release()
	if err := s.sealPrimaryMediaReadSnapshot(ctx, &snapshot); err != nil {
		return indexedMediaSource{}, PlaybackMediaAuthorization{}, err
	}
	return snapshot, authority, nil
}

type playbackMediaClockRow struct {
	pgx.Row
	observedAt *time.Time
	isolation  *string
	epochs     *playbackAuthEpochCapture
}

func (row playbackMediaClockRow) Scan(destinations ...any) error {
	args := append(destinations, row.observedAt, row.isolation)
	if row.epochs != nil && row.epochs.enabled {
		args = append(args, &row.epochs.postAuth, &row.epochs.postCat, &row.epochs.cleanSnapshot)
	}
	return row.Row.Scan(args...)
}

func indexedPlaybackMediaQuery(access libraryAccess, itemID string) (string, []any) {
	folders := access.folders
	if folders == nil {
		folders = []string{}
	}
	parameters := &policySQLParameters{
		arguments: []any{itemID, access.all, folders},
		positions: map[string]string{"folders": "$3::text[]"},
	}
	statement := indexedPlaybackMediaSQLWithPolicy(access.directSQLWithFlagsAndParameters("i", "cf", parameters))
	return statement, parameters.arguments
}

func indexedPlaybackMediaSQLWithPolicy(policy string) string {
	// Capture the source and its complete publication/binding revisions in one
	// READ COMMITTED statement. Never lock roots after locking the item.
	return `WITH cat_flags AS MATERIALIZED (
		SELECT
			NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)) AS no_themes,
			NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)) AS no_extras,
			EXISTS(SELECT 1 FROM media_operations WHERE publication_phase IN ('prepared','catalog_committed') LIMIT 1) AS has_publishing
	)
	SELECT i.id, i.library_id, i.type, i.path, i.media,
		i.relative_path, i.file_identity, i.file_size, i.modified_at,
		r.id, r.library_id, r.path, r.allowed_path, r.relative_path, r.binding_revision,
		` + MediaOperationSourceRevisionSQL + `, (cf.has_publishing AND EXISTS (SELECT 1 FROM media_operations publication
		WHERE publication.source_item_id=i.id AND publication.publication_phase IN ('prepared','catalog_committed')))
		FROM items i
		CROSS JOIN cat_flags cf
		JOIN library_roots r ON r.id=i.root_id AND r.library_id=i.library_id
		WHERE i.id=$1 AND NOT i.is_folder AND i.media IS NOT NULL
		AND i.type IN ('Movie', 'Episode', 'Video', 'Audio')
		AND ($2::boolean OR i.library_id=ANY($3::text[])) AND ` + policy
}

func scanIndexedPlaybackMedia(row rowScanner) (indexedMediaSource, *time.Time, error) {
	return scanIndexedPlaybackMediaWithCache(nil, row)
}

func scanIndexedPlaybackMediaWithCache(cache *mediaInfoDecodeCache, row rowScanner) (indexedMediaSource, *time.Time, error) {
	var snapshot indexedMediaSource
	var modified *time.Time
	var encoded []byte
	var publishing bool
	item := &snapshot.mediaFile.Item
	err := row.Scan(&item.ID, &item.LibraryID, &item.Type, &item.Path, &encoded,
		&snapshot.relativePath, &snapshot.identity, &snapshot.mediaFile.Size, &modified,
		&snapshot.root.id, &snapshot.root.libraryID, &snapshot.root.path, &snapshot.root.allowedPath, &snapshot.root.relativePath, &snapshot.rootBindingRevision,
		&snapshot.publicationRevision, &publishing)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexedMediaSource{}, nil, ErrNotFound
	}
	if err != nil {
		return indexedMediaSource{}, nil, fmt.Errorf("%w: read playback media snapshot: %w", ErrUnavailable, err)
	}
	if publishing {
		return indexedMediaSource{}, nil, fmt.Errorf("%w: this media source is being published", ErrBusy)
	}
	if len(encoded) != 0 && string(encoded) != "null" {
		decoded, err := cache.decode(encoded)
		if err != nil {
			return indexedMediaSource{}, nil, fmt.Errorf("%w: decode playback media snapshot: %w", ErrUnavailable, err)
		}
		item.Media = decoded
	}
	return snapshot, modified, nil
}

// CacheDescribe connections with an enabled statement cache retain one named
// plan for the complex source query. Other configurations keep the source batch.
func readIndexedPlaybackMediaBatch(ctx context.Context, tx pgx.Tx, access libraryAccess, itemID, sourceID string, includeSubtitles bool) (indexedMediaSource, error) {
	return readIndexedPlaybackMediaBatchWithCache(ctx, tx, nil, access, itemID, sourceID, includeSubtitles)
}

func readIndexedPlaybackMediaBatchWithCache(ctx context.Context, tx pgx.Tx, cache *mediaInfoDecodeCache, access libraryAccess, itemID, sourceID string, includeSubtitles bool) (indexedMediaSource, error) {
	statement, arguments := indexedPlaybackMediaQuery(access, itemID)
	configuration := tx.Conn().Config()
	if configuration.DefaultQueryExecMode == pgx.QueryExecModeCacheDescribe && configuration.StatementCacheCapacity > 0 {
		var id string
		if err := tx.QueryRow(ctx, "SELECT id FROM items WHERE id=$1 FOR SHARE", itemID).Scan(&id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return indexedMediaSource{}, ErrNotFound
			}
			return indexedMediaSource{}, fmt.Errorf("%w: lock playback media item: %w", ErrUnavailable, err)
		}
		// Each Scan closes its result and returns any completion error. The
		// second statement retains its fresh snapshot after the SHARE lock wait.
		cachedArguments := append([]any{pgx.QueryExecModeCacheStatement}, arguments...)
		snapshot, modified, err := scanIndexedPlaybackMediaWithCache(cache, tx.QueryRow(ctx, statement, cachedArguments...))
		if err != nil {
			return indexedMediaSource{}, err
		}
		return completeIndexedMediaSource(ctx, tx, access, snapshot, sourceID, modified, includeSubtitles)
	}
	batch := &pgx.Batch{}
	batch.Queue("SELECT id FROM items WHERE id=$1 FOR SHARE", itemID)
	batch.Queue(statement, arguments...)
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	var id string
	if err := results.QueryRow().Scan(&id); err != nil {
		_ = results.Close()
		if errors.Is(err, pgx.ErrNoRows) {
			return indexedMediaSource{}, ErrNotFound
		}
		return indexedMediaSource{}, fmt.Errorf("%w: lock playback media item: %w", ErrUnavailable, err)
	}
	snapshot, modified, err := scanIndexedPlaybackMediaWithCache(cache, results.QueryRow())
	closeErr := results.Close()
	if err != nil {
		return indexedMediaSource{}, err
	}
	if closeErr != nil {
		return indexedMediaSource{}, fmt.Errorf("%w: complete playback source batch: %w", ErrUnavailable, closeErr)
	}
	// Optional subtitle queries and all source validation happen after Close,
	// before any playback batch is sent. No busy-source error waits on play.
	return completeIndexedMediaSource(ctx, tx, access, snapshot, sourceID, modified, includeSubtitles)
}

func readPlaybackMediaPrincipal(ctx context.Context, tx pgx.Tx, previous identity.Principal) (identity.Principal, libraryAccess, identity.SessionObservation, error) {
	fresh, observation, err := identity.RevalidateSessionObservationInTransaction(ctx, tx, previous)
	if err != nil {
		return identity.Principal{}, libraryAccess{}, identity.SessionObservation{}, err
	}
	if fresh.Client.DeviceID != previous.Client.DeviceID {
		return identity.Principal{}, libraryAccess{}, identity.SessionObservation{}, ErrForbidden
	}
	fresh.PeerIP = previous.PeerIP
	if fresh.IsApplicationKey() {
		return fresh, unrestrictedLibraryAccess(), observation, nil
	}
	access := libraryAccessFromPolicy(observation.Policy())
	if !access.canPlay {
		return identity.Principal{}, libraryAccess{}, identity.SessionObservation{}, ErrForbidden
	}
	access.userID, access.administrator = fresh.User.ID, fresh.User.IsAdministrator
	if fresh.User.IsAdministrator {
		access.all = true
	}
	return fresh, access, observation, nil
}
