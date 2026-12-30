package metadata

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
)

// GeneratedArtworkStore is an optional Repository extension implemented by
// *PGRepository for fast, lock-safe fallback video-frame poster binding.
type GeneratedArtworkStore interface {
	NeedsGeneratedArtwork(ctx context.Context, itemID int64, allowReplaceAuto bool) (bool, error)
	BindGeneratedArtwork(ctx context.Context, itemID int64, blobKey string, allowReplaceAuto bool) (libraryID int64, updated bool, err error)
}

var _ GeneratedArtworkStore = (*PGRepository)(nil)

var (
	// ErrInvalidArtworkSlot is returned when an unsupported artwork slot name is supplied.
	ErrInvalidArtworkSlot = errors.New("metadata: invalid artwork slot")

	// ErrArtworkTooLarge is returned when an artwork payload exceeds maxArtworkBytes.
	ErrArtworkTooLarge = errors.New("metadata: artwork payload too large")
)

// NormalizeArtworkSlot trims and lowercases an artwork slot name and validates
// that it belongs to the canonical set of supported media artwork slots.
func NormalizeArtworkSlot(slot string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(slot))
	switch norm {
	case "poster", "backdrop", "logo", "thumb", "banner", "clearart":
		return norm, true
	default:
		return "", false
	}
}

// UploadArtwork validates a raw JPEG/PNG/WebP image payload, stores it in the
// content-addressed BlobStore, binds the resulting blob key to itemID's artwork
// slot, locks the "artwork" field against future scraper overwrites, and emits a
// catalog delta event so search and detail views refresh immediately.
func (s *Service) UploadArtwork(
	ctx context.Context,
	itemID int64,
	slot string,
	data []byte,
) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	normSlot, ok := NormalizeArtworkSlot(slot)
	if !ok {
		return StoredMetadata{}, fmt.Errorf("%w: %q", ErrInvalidArtworkSlot, slot)
	}
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}
	if s.blobs == nil {
		return StoredMetadata{}, errors.New("metadata: nil blob store")
	}
	if int64(len(data)) > maxArtworkBytes {
		return StoredMetadata{}, fmt.Errorf("%w: exceeds %d bytes", ErrArtworkTooLarge, maxArtworkBytes)
	}
	if _, err := DetectImageFormat(data); err != nil {
		return StoredMetadata{}, err
	}

	// Verify item existence before writing to BlobStore to avoid orphaned blobs.
	var existingArtwork map[string]string
	if prechecker, ok := s.repo.(ImportPrecheckReader); ok {
		var err error
		_, existingArtwork, err = prechecker.GetImportPrecheck(ctx, itemID)
		if err != nil {
			return StoredMetadata{}, err
		}
	} else {
		existing, err := s.repo.Get(ctx, itemID)
		if err != nil {
			return StoredMetadata{}, err
		}
		existingArtwork = existing.Canonical.Artwork
	}

	var blobKey string
	if existingArtwork[normSlot] != "" {
		sum := sha256.Sum256(data)
		computedKey := hex.EncodeToString(sum[:])
		if existingArtwork[normSlot] == computedKey {
			if _, err := s.blobs.Stat(ctx, computedKey); err == nil {
				blobKey = computedKey
			}
		}
	}
	if blobKey == "" {
		var err error
		blobKey, _, err = s.blobs.Put(ctx, bytes.NewReader(data))
		if err != nil {
			return StoredMetadata{}, fmt.Errorf("metadata: store artwork %q: %w", normSlot, err)
		}
	}

	return s.updateAndPublish(ctx, itemID, "artwork_upload", false, func(existing StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
		if !exists {
			return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		doc := existing.Canonical.Clone()
		if doc.Artwork == nil {
			doc.Artwork = make(map[string]string, 1)
		} else {
			doc.Artwork = maps.Clone(doc.Artwork)
		}
		doc.Artwork[normSlot] = blobKey

		locks := make([]string, 0, len(existing.LockedFields)+1)
		locks = append(locks, existing.LockedFields...)
		locks = append(locks, "artwork")
		return doc, locks, nil
	})
}

// DeleteArtwork removes an artwork slot binding from itemID's canonical metadata
// and locks "artwork" so background scrapes do not immediately re-populate it
// unless the administrator unlocks artwork.
func (s *Service) DeleteArtwork(
	ctx context.Context,
	itemID int64,
	slot string,
) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	normSlot, ok := NormalizeArtworkSlot(slot)
	if !ok {
		return StoredMetadata{}, fmt.Errorf("%w: %q", ErrInvalidArtworkSlot, slot)
	}
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}

	return s.updateAndPublish(ctx, itemID, "artwork_delete", false, func(existing StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
		if !exists {
			return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		doc := existing.Canonical.Clone()
		if doc.Artwork != nil {
			doc.Artwork = maps.Clone(doc.Artwork)
			delete(doc.Artwork, normSlot)
			if len(doc.Artwork) == 0 {
				doc.Artwork = nil
			}
		}

		locks := make([]string, 0, len(existing.LockedFields)+1)
		locks = append(locks, existing.LockedFields...)
		locks = append(locks, "artwork")
		return doc, locks, nil
	})
}

// StoreGeneratedArtwork validates an auto-captured video frame image payload
// and stores it in the imported artwork BlobStore (falling back to CustomBlobs).
func (s *Service) StoreGeneratedArtwork(ctx context.Context, data []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if int64(len(data)) > maxArtworkBytes {
		return "", fmt.Errorf("%w: exceeds %d bytes", ErrArtworkTooLarge, maxArtworkBytes)
	}
	if _, err := DetectImageFormat(data); err != nil {
		return "", err
	}
	artStore := s.scrapedArtworkStore()
	if artStore == nil {
		return "", errors.New("metadata: nil blob store")
	}
	blobKey, _, err := artStore.Put(ctx, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("metadata: store generated artwork: %w", err)
	}
	return blobKey, nil
}

// NeedsGeneratedArtwork reports whether itemID has an unlocked empty (or, when
// allowReplaceAuto is true, previously auto-generated) poster or backdrop slot.
func (s *Service) NeedsGeneratedArtwork(ctx context.Context, itemID int64, allowReplaceAuto bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if itemID <= 0 {
		return false, ErrInvalidItemID
	}
	if err := s.ensureRepo(); err != nil {
		return false, err
	}
	if gs, ok := s.repo.(GeneratedArtworkStore); ok {
		return gs.NeedsGeneratedArtwork(ctx, itemID, allowReplaceAuto)
	}
	existing, err := s.repo.Get(ctx, itemID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if isFieldLocked(existing.LockedFields, "artwork") {
		return false, nil
	}
	return existing.Canonical.Artwork["poster"] == "" || existing.Canonical.Artwork["backdrop"] == "", nil
}

// BindGeneratedArtworkBlob binds a previously stored generated artwork blobKey
// onto itemID's unlocked empty (or replaceable auto-generated) poster and
// backdrop slots without locking "artwork", publishing a targeted CatalogDelta
// on change.
func (s *Service) BindGeneratedArtworkBlob(ctx context.Context, itemID int64, blobKey string, allowReplaceAuto bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if itemID <= 0 {
		return false, ErrInvalidItemID
	}
	if !blob.IsValidKey(blobKey) {
		return false, errors.New("metadata: invalid generated artwork blob key")
	}
	if err := s.ensureRepo(); err != nil {
		return false, err
	}
	if gs, ok := s.repo.(GeneratedArtworkStore); ok {
		libraryID, updated, err := gs.BindGeneratedArtwork(ctx, itemID, blobKey, allowReplaceAuto)
		if err != nil || !updated {
			return updated, err
		}
		s.publishDelta(ctx, StoredMetadata{ItemID: itemID, LibraryID: libraryID}, "auto_poster")
		return true, nil
	}

	var changed bool
	stored, err := s.repo.Update(ctx, itemID, func(existing StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
		if !exists {
			return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		if isFieldLocked(existing.LockedFields, "artwork") {
			return existing.Canonical, existing.LockedFields, nil
		}
		doc := existing.Canonical.Clone()
		if doc.Artwork == nil {
			doc.Artwork = make(map[string]string, 2)
		} else {
			doc.Artwork = maps.Clone(doc.Artwork)
		}
		for _, slot := range []string{"poster", "backdrop"} {
			if doc.Artwork[slot] == "" {
				doc.Artwork[slot] = blobKey
				changed = true
			}
		}
		return doc, existing.LockedFields, nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if changed {
		s.publishDelta(ctx, stored, "auto_poster")
	}
	return changed, nil
}
