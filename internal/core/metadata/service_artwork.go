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
)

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
