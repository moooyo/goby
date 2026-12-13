package metadata

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/storage"
)

type sidecarMetadataCandidate struct {
	relPath   string
	codecName string
}

type sidecarArtworkSlot struct {
	slot       string
	candidates []string
}

// SidecarHints carries pre-discovered sidecar relative paths from a scanner
// directory walk so ImportSidecarWithHints opens only known-existing files
// without issuing speculative backend.Stat calls.
type SidecarHints struct {
	// Known indicates the caller already walked the directory and enumerated all
	// matching sidecars (so empty slices mean no sidecars exist).
	Known         bool
	MetadataPaths []string
	PosterPaths   []string
	BackdropPaths []string
}

func (h SidecarHints) hasHints() bool {
	return h.Known || len(h.MetadataPaths) > 0 || len(h.PosterPaths) > 0 || len(h.BackdropPaths) > 0
}

func sidecarCodecForPath(relPath string) string {
	lower := strings.ToLower(strings.TrimSpace(relPath))
	if strings.HasSuffix(lower, ".goby.json") {
		return "goby"
	}
	return "emby_nfo"
}

// ImportSidecar discovers adjacent metadata (.goby.json preferred over .nfo)
// and artwork (poster/backdrop) files strictly read-only from backend.
// Artwork bytes are validated via magic-header inspection and committed to
// blob.Store before persisting their SHA-256 blob keys into Repository.
func (s *Service) ImportSidecar(
	ctx context.Context,
	itemID int64,
	backend storage.Backend,
	mediaRelPath string,
) (StoredMetadata, error) {
	return s.ImportSidecarWithHints(ctx, itemID, backend, mediaRelPath, SidecarHints{})
}

// ImportSidecarWithHints imports adjacent metadata and artwork sidecars using
// pre-discovered SidecarHints when available (issuing zero speculative
// backend.Stat calls), falling back to candidate probing when hints are empty
// and Known is false.
func (s *Service) ImportSidecarWithHints(
	ctx context.Context,
	itemID int64,
	backend storage.Backend,
	mediaRelPath string,
	hints SidecarHints,
) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}
	if backend == nil {
		return StoredMetadata{}, errors.New("metadata: nil storage backend")
	}

	cleanPath, err := storage.CleanRelPath(mediaRelPath)
	if err != nil {
		return StoredMetadata{}, err
	}

	useHints := hints.hasHints()
	if useHints && len(hints.MetadataPaths) == 0 && len(hints.PosterPaths) == 0 && len(hints.BackdropPaths) == 0 {
		return StoredMetadata{}, fmt.Errorf("%w: no sidecars adjacent to %q", ErrNotFound, cleanPath)
	}

	existing, err := s.loadOrEmpty(ctx, itemID)
	if err != nil {
		return StoredMetadata{}, err
	}

	var (
		incoming      metacodec.CanonicalMetadata
		foundMetadata bool
		rawArtwork    = make(map[string][]byte)
	)

	if useHints {
		for _, metaPath := range hints.MetadataPaths {
			codecName := sidecarCodecForPath(metaPath)
			codec, ok := s.registry.Get(codecName)
			if !ok {
				return StoredMetadata{}, fmt.Errorf("%w: %q", metacodec.ErrUnknownCodec, codecName)
			}
			rc, openErr := backend.OpenRange(ctx, metaPath, 0, 0)
			if openErr != nil {
				if errors.Is(openErr, storage.ErrNotFound) {
					continue
				}
				return StoredMetadata{}, fmt.Errorf("metadata: open sidecar %q: %w", metaPath, openErr)
			}
			decoded, decErr := codec.Decode(rc)
			_ = rc.Close()
			if decErr != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: decode sidecar %q: %w", metaPath, decErr)
			}
			incoming = decoded
			foundMetadata = true
			break
		}

		hintedArtwork := []sidecarArtworkSlot{
			{slot: "poster", candidates: hints.PosterPaths},
			{slot: "backdrop", candidates: hints.BackdropPaths},
		}
		for _, slotDef := range hintedArtwork {
			for _, candPath := range slotDef.candidates {
				raw, readErr := readBoundedSidecar(ctx, backend, candPath, maxArtworkBytes)
				if readErr != nil {
					if errors.Is(readErr, storage.ErrNotFound) {
						continue
					}
					return StoredMetadata{}, fmt.Errorf("metadata: read artwork %q: %w", candPath, readErr)
				}
				if _, err := DetectImageFormat(raw); err != nil {
					return StoredMetadata{}, fmt.Errorf("metadata: artwork %q: %w", candPath, err)
				}
				rawArtwork[slotDef.slot] = raw
				break
			}
		}
	} else {
		dir := path.Dir(cleanPath)
		if dir == "." {
			dir = ""
		}
		ext := path.Ext(cleanPath)
		stem := strings.TrimSuffix(cleanPath, ext)

		metaCandidates := []sidecarMetadataCandidate{
			{relPath: stem + ".goby.json", codecName: "goby"},
			{relPath: joinRel(dir, "metadata.goby.json"), codecName: "goby"},
			{relPath: stem + ".nfo", codecName: "emby_nfo"},
			{relPath: joinRel(dir, "movie.nfo"), codecName: "emby_nfo"},
			{relPath: joinRel(dir, "tvshow.nfo"), codecName: "emby_nfo"},
			{relPath: joinRel(dir, "season.nfo"), codecName: "emby_nfo"},
		}

		for _, cand := range metaCandidates {
			exists, err := sidecarFileExists(ctx, backend, cand.relPath)
			if err != nil {
				return StoredMetadata{}, err
			}
			if !exists {
				continue
			}
			codec, ok := s.registry.Get(cand.codecName)
			if !ok {
				return StoredMetadata{}, fmt.Errorf("%w: %q", metacodec.ErrUnknownCodec, cand.codecName)
			}
			rc, err := backend.OpenRange(ctx, cand.relPath, 0, 0)
			if err != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: open sidecar %q: %w", cand.relPath, err)
			}
			decoded, decErr := codec.Decode(rc)
			_ = rc.Close()
			if decErr != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: decode sidecar %q: %w", cand.relPath, decErr)
			}
			incoming = decoded
			foundMetadata = true
			break
		}

		artworkSlots := []sidecarArtworkSlot{
			{
				slot: "poster",
				candidates: []string{
					stem + "-poster.jpg",
					stem + "-poster.jpeg",
					stem + "-poster.png",
					stem + "-poster.webp",
					joinRel(dir, "poster.jpg"),
					joinRel(dir, "poster.jpeg"),
					joinRel(dir, "poster.png"),
					joinRel(dir, "poster.webp"),
					joinRel(dir, "folder.jpg"),
					joinRel(dir, "folder.png"),
				},
			},
			{
				slot: "backdrop",
				candidates: []string{
					stem + "-backdrop.jpg",
					stem + "-backdrop.jpeg",
					stem + "-backdrop.png",
					stem + "-backdrop.webp",
					stem + "-fanart.jpg",
					stem + "-fanart.png",
					joinRel(dir, "backdrop.jpg"),
					joinRel(dir, "backdrop.jpeg"),
					joinRel(dir, "backdrop.png"),
					joinRel(dir, "backdrop.webp"),
					joinRel(dir, "fanart.jpg"),
					joinRel(dir, "fanart.png"),
				},
			},
		}

		// Read and validate all discovered sidecar artwork before committing any
		// blobs or repository state.
		for _, slotDef := range artworkSlots {
			for _, candPath := range slotDef.candidates {
				exists, err := sidecarFileExists(ctx, backend, candPath)
				if err != nil {
					return StoredMetadata{}, err
				}
				if !exists {
					continue
				}
				raw, err := readBoundedSidecar(ctx, backend, candPath, maxArtworkBytes)
				if err != nil {
					return StoredMetadata{}, fmt.Errorf("metadata: read artwork %q: %w", candPath, err)
				}
				if _, err := DetectImageFormat(raw); err != nil {
					return StoredMetadata{}, fmt.Errorf("metadata: artwork %q: %w", candPath, err)
				}
				rawArtwork[slotDef.slot] = raw
				break
			}
		}
	}

	if !foundMetadata && len(rawArtwork) == 0 {
		return StoredMetadata{}, fmt.Errorf("%w: no sidecars adjacent to %q", ErrNotFound, cleanPath)
	}

	// Write-before-commit: store validated artwork into blob.Store before entering
	// the transactional metadata update so disk/network I/O never holds DB locks.
	if len(rawArtwork) > 0 && !isFieldLocked(existing.LockedFields, "artwork") {
		if s.blobs == nil {
			return StoredMetadata{}, errors.New("metadata: nil blob store")
		}
		if incoming.Artwork == nil {
			incoming.Artwork = make(map[string]string, len(rawArtwork))
		}
		for _, slot := range sortedMapKeys(rawArtwork) {
			key, _, err := s.blobs.Put(ctx, bytes.NewReader(rawArtwork[slot]))
			if err != nil {
				return StoredMetadata{}, fmt.Errorf("metadata: store artwork %q: %w", slot, err)
			}
			incoming.Artwork[slot] = key
		}
	}

	stored, err := s.repo.Update(ctx, itemID, func(latest StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		merged := metacodec.ApplyWithLocks(latest.Canonical, incoming, latest.LockedFields)
		return merged, latest.LockedFields, nil
	})
	if err != nil {
		return StoredMetadata{}, err
	}

	s.publishDelta(ctx, stored, "sidecar")
	return stored, nil
}

// UpdateManual applies an administrator's manual metadata edit and appends
// locked fields so subsequent imports or scrapes cannot overwrite them.
// When lockFields is non-empty, those field names are added to locked_fields;
// when lockFields is empty, all non-zero fields set in patch are automatically
// locked.
func (s *Service) UpdateManual(
	ctx context.Context,
	itemID int64,
	patch metacodec.CanonicalMetadata,
	lockFields []string,
) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}

	toLock := lockFields
	if len(toLock) == 0 {
		toLock = editedFieldsFromPatch(patch)
	}

	stored, err := s.repo.Update(ctx, itemID, func(existing StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		// Admin edits intentionally override existing locks.
		merged := metacodec.ApplyWithLocks(existing.Canonical, patch, nil)

		combinedLocks := make([]string, 0, len(existing.LockedFields)+len(toLock))
		combinedLocks = append(combinedLocks, existing.LockedFields...)
		combinedLocks = append(combinedLocks, toLock...)
		return merged, combinedLocks, nil
	})
	if err != nil {
		return StoredMetadata{}, err
	}

	s.publishDelta(ctx, stored, "manual_update")
	return stored, nil
}

// UnlockFields removes the specified fields from itemID's locked_fields list
// so future imports and scrapes may update them again.
func (s *Service) UnlockFields(ctx context.Context, itemID int64, fields []string) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}

	remove := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		if norm := normalizeFieldName(f); norm != "" {
			remove[norm] = struct{}{}
		}
	}

	stored, err := s.repo.Update(ctx, itemID, func(existing StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
		if !exists {
			return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		remaining := make([]string, 0, len(existing.LockedFields))
		for _, f := range existing.LockedFields {
			if _, drop := remove[normalizeFieldName(f)]; !drop {
				remaining = append(remaining, f)
			}
		}
		return existing.Canonical, remaining, nil
	})
	if err != nil {
		return StoredMetadata{}, err
	}

	s.publishDelta(ctx, stored, "unlock")
	return stored, nil
}

// UnlockAllFields clears all locked_fields for itemID so future imports,
// scrapes, and re-identifications may update every field.
func (s *Service) UnlockAllFields(ctx context.Context, itemID int64) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}

	stored, err := s.repo.Update(ctx, itemID, func(existing StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
		if !exists {
			return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return existing.Canonical, nil, nil
	})
	if err != nil {
		return StoredMetadata{}, err
	}

	s.publishDelta(ctx, stored, "unlock")
	return stored, nil
}
