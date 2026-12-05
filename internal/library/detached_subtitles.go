package library

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/providers"
	"github.com/moooyo/goby/internal/subtitle"
)

func (m *metadataStore) ProbeWritable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m == nil {
		return ErrUnavailable
	}
	dir, err := m.OpenSubdir(true, metadataBucketSubtitles)
	if err != nil {
		return fmt.Errorf("%w: %w: metadata subtitle directory is not writable: %w", ErrUnavailable, ErrSubtitleTargetNotWritable, err)
	}
	defer dir.Close()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("prepare detached subtitle probe: %w", err)
	}
	name := ".goby-detached-subtitle-probe-" + hex.EncodeToString(nonce[:]) + ".tmp"
	file, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %w: metadata subtitle directory is not writable: %w", ErrUnavailable, ErrSubtitleTargetNotWritable, err)
	}
	closeErr := file.Close()
	removeErr := dir.Remove(name)
	if err := errors.Join(closeErr, removeErr); err != nil {
		return fmt.Errorf("%w: %w: metadata subtitle probe cleanup failed: %w", ErrUnavailable, ErrSubtitleTargetNotWritable, err)
	}
	return ctx.Err()
}

func (s *Store) registerDetachedProviderSubtitle(ctx context.Context, actor *identity.Principal, snapshot providerSubtitleSnapshot,
	download providers.SubtitleDownload, language, codec string, data []byte) error {
	if s.metadataStore == nil {
		return ErrUnavailable
	}
	path := filepath.FromSlash(snapshot.primary.relativePath)
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	digest := sha256.Sum256([]byte(download.RemoteID))
	suffix := "." + language + ".opensubtitles-" + hex.EncodeToString(digest[:])
	if download.IsForced {
		suffix += ".forced"
	}
	if download.HearingImpaired {
		suffix += ".sdh"
	}
	name := stem + suffix + "." + codec
	if len(name) > 255 || !safeSubtitleFilename(name) {
		return fmt.Errorf("%w: downloaded subtitle filename is too long", ErrInvalidInput)
	}
	track, ok := subtitleNameMetadata(name, suffix, codec)
	if !ok {
		return ErrInvalidInput
	}
	relativePath := filepath.ToSlash(filepath.Join(filepath.Dir(path), name))
	contentDigest := sha256.Sum256(data)
	tag := hex.EncodeToString(contentDigest[:])

	itemID := snapshot.primary.mediaFile.Item.ID
	dir, err := s.metadataStore.OpenItemBucket(metadataBucketSubtitles, itemID, true)
	if err != nil {
		return fmt.Errorf("%w: %w: open detached subtitle directory: %w", ErrUnavailable, ErrSubtitleTargetNotWritable, err)
	}
	defer dir.Close()

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("prepare detached subtitle staging name: %w", err)
	}
	stageName := ".goby-detached-subtitle-" + hex.EncodeToString(nonce[:]) + ".tmp"
	staged, err := dir.OpenFile(stageName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %w: create detached subtitle staging file: %w", ErrUnavailable, ErrSubtitleTargetNotWritable, err)
	}
	written, writeErr := io.Copy(staged, bytes.NewReader(data))
	syncErr := staged.Sync()
	closeErr := staged.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil || written != int64(len(data)) {
		_ = dir.Remove(stageName)
		return fmt.Errorf("%w: write detached subtitle staging file: %w", ErrUnavailable, err)
	}

	created := false
	if err := dir.Link(stageName, name); err == nil {
		created = true
		_ = dir.Remove(stageName)
	} else if errors.Is(err, os.ErrExist) {
		_ = dir.Remove(stageName)
		existing, openErr := openScanFile(dir, name)
		if openErr != nil {
			return fmt.Errorf("%w: inspect existing detached subtitle: %w", ErrUnavailable, openErr)
		}
		existingBytes, readErr := io.ReadAll(io.LimitReader(existing, int64(subtitle.MaxInputBytes)+1))
		_ = existing.Close()
		if readErr != nil {
			return fmt.Errorf("%w: read existing detached subtitle: %w", ErrUnavailable, readErr)
		}
		existingSum := sha256.Sum256(existingBytes)
		if hex.EncodeToString(existingSum[:]) != tag {
			return fmt.Errorf("%w: existing detached subtitle content differs", ErrInvalidInput)
		}
	} else {
		_ = dir.Remove(stageName)
		return fmt.Errorf("%w: publish detached subtitle: %w", ErrUnavailable, err)
	}

	keepFile := false
	defer func() {
		if created && !keepFile {
			_ = dir.Remove(name)
		}
	}()

	info, err := dir.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(data)) {
		return fmt.Errorf("%w: detached subtitle identity unavailable", ErrUnavailable)
	}
	source := storedSubtitle{
		Subtitle: Subtitle{
			Codec:             codec,
			Language:          track.Language,
			Title:             track.Title,
			MIMEType:          subtitleMIME(codec),
			Tag:               tag,
			Filename:          name,
			IsDefault:         track.IsDefault,
			IsForced:          track.IsForced,
			IsHearingImpaired: track.IsHearingImpaired,
			Size:              info.Size(),
			ModifiedAt:        catalogModifiedTime(info),
			Detached:          true,
		},
		relativePath: relativePath,
		identity:     fileIdentity(info),
		changeTimeNs: media.FileChangeTime(info),
	}

	protected := context.WithoutCancel(ctx)
	tx, err := s.beginOwnedTx(protected)
	if err != nil {
		return err
	}
	defer rollback(tx)
	current, err := queryProviderSubtitleSnapshot(protected, tx, itemID, true)
	if err != nil {
		return err
	}
	if err := s.applyTaskProviderSubtitleSnapshot(protected, actor, &current); err != nil {
		return err
	}
	if !snapshot.same(current) {
		return fmt.Errorf("%w: subtitle catalog target changed", ErrUnavailable)
	}
	if err := checkSubtitleProviderActor(protected, tx, actor, itemID, false); err != nil {
		return err
	}
	source.rootID = current.primary.root.id
	if err := validateSubtitleSnapshot(current.primary, source); err != nil {
		return err
	}
	embedded := highestEmbeddedStreamIndex(current.primary.mediaFile.Item.Media)
	before, err := readSubtitleCatalogProjection(protected, tx, itemID, embedded)
	if err != nil {
		return err
	}
	total, highest, active, err := subtitleCatalogCapacity(protected, tx, itemID)
	if err != nil {
		return fmt.Errorf("read subtitle catalog capacity: %w", err)
	}
	previous, previousErr := scanStoredSubtitle(tx.QueryRow(protected, "SELECT "+subtitleColumns+`
		FROM item_subtitles s WHERE s.item_id = $1 AND s.relative_path = $2 AND s.active`, itemID, relativePath))
	if previousErr != nil && !errors.Is(previousErr, pgx.ErrNoRows) {
		return fmt.Errorf("read existing downloaded subtitle: %w", previousErr)
	}
	index := -1
	if previousErr == nil && previous.Index > embedded {
		index = previous.Index
	} else {
		if previousErr == nil {
			if _, err := tx.Exec(protected, `UPDATE item_subtitles SET active = false WHERE item_id = $1 AND stream_index = $2`, itemID, previous.Index); err != nil {
				return err
			}
			active--
		}
		if embedded > highest {
			highest = embedded
		}
		if total >= maxSubtitleIdentities || active >= maxActiveSubtitles || highest >= maxSubtitleStreamIndex {
			return fmt.Errorf("%w: subtitle catalog capacity exceeded", ErrInvalidInput)
		}
		index = highest + 1
	}
	_, err = tx.Exec(protected, `INSERT INTO item_subtitles
		(item_id, root_id, stream_index, active, detached, relative_path, file_identity, source_hash,
		 file_size, modified_at, change_time_ns, codec, language, title,
		 is_default, is_forced, is_hearing_impaired, mime_type)
		VALUES ($1,$2,$3,true,true,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		ON CONFLICT (item_id, stream_index) DO UPDATE SET root_id = EXCLUDED.root_id,
		 detached = true, relative_path = EXCLUDED.relative_path, file_identity = EXCLUDED.file_identity,
		 source_hash = EXCLUDED.source_hash, file_size = EXCLUDED.file_size,
		 modified_at = EXCLUDED.modified_at, change_time_ns = EXCLUDED.change_time_ns,
		 codec = EXCLUDED.codec, language = EXCLUDED.language, title = EXCLUDED.title,
		 is_default = EXCLUDED.is_default, is_forced = EXCLUDED.is_forced,
		 is_hearing_impaired = EXCLUDED.is_hearing_impaired, mime_type = EXCLUDED.mime_type`,
		itemID, source.rootID, index, source.relativePath, source.identity, source.Tag,
		source.Size, source.ModifiedAt, source.changeTimeNs, source.Codec, source.Language, source.Title,
		source.IsDefault, source.IsForced, source.IsHearingImpaired, source.MIMEType)
	if err != nil {
		return fmt.Errorf("register detached downloaded subtitle: %w", err)
	}
	var recordedProvider, recordedID string
	err = tx.QueryRow(protected, `INSERT INTO item_subtitle_provider_sources (item_id, stream_index, provider, provider_id)
		VALUES ($1,$2,$3,$4) ON CONFLICT (item_id, stream_index) DO NOTHING
		RETURNING provider, provider_id`, itemID, index, download.Provider, download.RemoteID).Scan(&recordedProvider, &recordedID)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(protected, `SELECT provider, provider_id FROM item_subtitle_provider_sources
			WHERE item_id = $1 AND stream_index = $2`, itemID, index).Scan(&recordedProvider, &recordedID); err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("record downloaded subtitle source: %w", err)
	}
	if recordedProvider != download.Provider || recordedID != download.RemoteID {
		return fmt.Errorf("%w: downloaded subtitle source conflicts with its catalog identity", ErrInvalidInput)
	}
	after, err := readSubtitleCatalogProjection(protected, tx, itemID, embedded)
	if err != nil {
		return err
	}
	if before != after {
		item := current.primary.mediaFile.Item
		if err := recordCatalogChanges(tx, CatalogChange{Kind: CatalogUpdated, ItemID: item.ID, LibraryID: item.LibraryID, ParentID: item.ParentID}); err != nil {
			return err
		}
	}
	if err := checkSubtitleProviderActor(protected, tx, actor, itemID, false); err != nil {
		return err
	}
	if err := s.checkTaskProviderPublication(ctx, protected, tx, actor); err != nil {
		return err
	}
	keepFile = true
	return tx.Commit(protected)
}

func (s *Store) readDetachedSubtitleContent(ctx context.Context, subject Subject, itemID, mediaSourceID string, index int, track storedSubtitle) (SubtitleContent, error) {
	if s.metadataStore == nil {
		return SubtitleContent{}, fmt.Errorf("%w: detached subtitle storage is not configured", ErrUnavailable)
	}
	dir, err := s.metadataStore.OpenItemBucket(metadataBucketSubtitles, itemID, false)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return SubtitleContent{}, fmt.Errorf("%w: detached subtitle file is missing", ErrUnavailable)
		}
		return SubtitleContent{}, err
	}
	defer dir.Close()
	before, err := dir.Lstat(track.Filename)
	if err != nil || !track.matches(before) {
		return SubtitleContent{}, fmt.Errorf("%w: %w: detached subtitle changed or is unavailable", ErrUnavailable, ErrSourceChanged)
	}
	file, err := openScanFile(dir, track.Filename)
	if err != nil {
		return SubtitleContent{}, fmt.Errorf("%w: open detached subtitle: %w", ErrUnavailable, err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !sameMediaSourceFile(before, opened) {
		return SubtitleContent{}, fmt.Errorf("%w: %w: detached subtitle changed while opening", ErrUnavailable, ErrSourceChanged)
	}
	data, err := io.ReadAll(io.LimitReader(file, track.Size+1))
	if err != nil || int64(len(data)) != track.Size {
		return SubtitleContent{}, fmt.Errorf("%w: detached subtitle read size mismatch", ErrUnavailable)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != track.Tag {
		return SubtitleContent{}, fmt.Errorf("%w: %w: detached subtitle hash mismatch", ErrUnavailable, ErrSourceChanged)
	}
	if _, err := subtitle.Parse(data, subtitle.Format(track.Codec)); err != nil {
		return SubtitleContent{}, fmt.Errorf("%w: detached subtitle content is invalid", ErrUnavailable)
	}
	// Revalidate authorization and current source snapshot before returning bytes.
	if _, current, err := s.readSubtitleSnapshotFor(ctx, subject, itemID, mediaSourceID, index); err != nil {
		return SubtitleContent{}, err
	} else if !current.Detached || current.Tag != track.Tag || current.Filename != track.Filename {
		return SubtitleContent{}, fmt.Errorf("%w: %w: detached subtitle changed", ErrUnavailable, ErrSourceChanged)
	}
	modifiedAt := track.ModifiedAt
	if changedAt := time.Unix(0, track.changeTimeNs).UTC(); changedAt.After(modifiedAt) {
		modifiedAt = changedAt
	}
	return SubtitleContent{Data: data, Info: track.Subtitle, ModifiedAt: modifiedAt}, nil
}

// deleteDetachedSubtitleAsUser retires a detached subtitle stored under
// GOBY_METADATA_DIR without touching mounted media roots.
func (s *Store) deleteDetachedSubtitleAsUser(ctx context.Context, actor identity.Principal, itemID string, index int) (handled bool, err error) {
	if s == nil || s.pool == nil {
		return true, ErrUnavailable
	}
	if ctx == nil || !metadataIdentifier(itemID) || index < 0 || index > maxSubtitleStreamIndex {
		return true, ErrInvalidInput
	}
	tx, err := s.beginOwnedTx(ctx)
	if err != nil {
		return true, err
	}
	defer rollback(tx)
	access, err := checkFileMutationActor(ctx, tx, actor, true)
	if err != nil {
		return true, err
	}
	if !actor.IsApplicationKey() && (!access.policy.EnableSubtitleManagement || !access.policy.AllowsFeature(identity.FeatureSubtitleManagement)) {
		return true, ErrForbidden
	}
	var change CatalogChange
	change.Kind = CatalogUpdated
	err = tx.QueryRow(ctx, `SELECT i.id,i.library_id,COALESCE(i.parent_id,'') FROM items i
		WHERE i.id=$1 AND NOT i.is_folder AND i.media IS NOT NULL
		AND ($2::boolean OR i.library_id=ANY($3::text[])) AND `+access.directSQL("i")+`
		FOR UPDATE OF i`, itemID, access.all, access.folders).Scan(&change.ItemID, &change.LibraryID, &change.ParentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, ErrNotFound
	}
	if err != nil {
		return true, err
	}
	var detached, active bool
	var relativePath string
	err = tx.QueryRow(ctx, `SELECT s.detached, s.active, s.relative_path FROM item_subtitles s
		WHERE s.item_id=$1 AND s.stream_index=$2 FOR UPDATE OF s`, itemID, index).Scan(&detached, &active, &relativePath)
	if errors.Is(err, pgx.ErrNoRows) || !detached {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if !active {
		return true, ErrNotFound
	}
	if _, err := tx.Exec(ctx, `UPDATE item_subtitles SET active=false
		WHERE item_id=$1 AND stream_index=$2`, itemID, index); err != nil {
		return true, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM item_subtitle_provider_sources
		WHERE item_id=$1 AND stream_index=$2`, itemID, index); err != nil {
		return true, err
	}
	if err := recordCatalogChanges(tx, change); err != nil {
		return true, err
	}
	if _, err := checkFileMutationActor(ctx, tx, actor, false); err != nil {
		return true, err
	}
	if err := tx.Commit(ctx); err != nil {
		return true, err
	}
	if s.metadataStore != nil {
		filename := filepath.Base(filepath.FromSlash(relativePath))
		if dir, openErr := s.metadataStore.OpenItemBucket(metadataBucketSubtitles, itemID, false); openErr == nil {
			_ = dir.Remove(filename)
			_ = dir.Close()
		}
	}
	return true, nil
}
