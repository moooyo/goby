package metadata

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/sidecar"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

type sidecarArtworkSlot struct {
	slot       string
	candidates []string
}

type sidecarNFOCacheKey struct {
	backend   storage.Backend
	relPath   string
	codecName string
	size      int64
	mtimeNS   int64
}

type sidecarArtworkCacheKey struct {
	store   blob.Store
	backend storage.Backend
	relPath string
	size    int64
	mtimeNS int64
}

// SidecarFileStamp carries the scanner-observed file size and mtime for a
// sidecar path so Service can safely cache decoded NFOs and imported artwork
// blob keys across episodes/tracks sharing folder-level sidecars.
type SidecarFileStamp struct {
	Size    int64
	MtimeNS int64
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
	FileStamps    map[string]SidecarFileStamp
}

func (h SidecarHints) hasHints() bool {
	return h.Known || len(h.MetadataPaths) > 0 || len(h.PosterPaths) > 0 || len(h.BackdropPaths) > 0
}

func sidecarCodecForPath(_ string) string {
	return "emby_nfo"
}

// ImportSidecar discovers adjacent .nfo metadata and artwork (poster/backdrop)
// files strictly read-only from backend.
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

	lockedFields, existingArtwork, persistedArtStamps, err := s.loadSidecarImportPrecheck(ctx, itemID)
	if err != nil {
		return StoredMetadata{}, err
	}
	artworkLocked := isFieldLocked(lockedFields, "artwork")

	var (
		metaCands     []string
		posterCands   []string
		backdropCands []string
	)
	if useHints {
		metaCands = hints.MetadataPaths
		if !artworkLocked {
			posterCands = hints.PosterPaths
			backdropCands = hints.BackdropPaths
		}
	} else {
		metaCands, posterCands, backdropCands, err = discoverUnhintedSidecars(ctx, backend, cleanPath, artworkLocked)
		if err != nil {
			return StoredMetadata{}, err
		}
	}

	if len(metaCands) == 0 && len(posterCands) == 0 && len(backdropCands) == 0 {
		return StoredMetadata{}, fmt.Errorf("%w: no sidecars adjacent to %q", ErrNotFound, cleanPath)
	}

	var (
		incoming          metacodec.CanonicalMetadata
		foundMetadata     bool
		rawArtwork        = make(map[string][]byte)
		rawArtworkPaths   = make(map[string]string)
		cachedArtworkKeys = make(map[string]string)
		nextArtStamps     map[string]PersistedSidecarArtworkStamp
		artStore          = s.scrapedArtworkStore()
	)
	if len(persistedArtStamps) > 0 {
		nextArtStamps = maps.Clone(persistedArtStamps)
	}

	for _, metaPath := range metaCands {
		codecName := sidecarCodecForPath(metaPath)
		codec, ok := s.registry.Get(codecName)
		if !ok {
			return StoredMetadata{}, fmt.Errorf("%w: %q", metacodec.ErrUnknownCodec, codecName)
		}
		stamp, hasStamp := sidecarValidStamp(hints.FileStamps, metaPath)
		if hasStamp {
			if stamp.Size <= 0 && stamp.MtimeNS > 0 {
				continue
			}
			if stamp.Size > maxSidecarNFOBytes {
				return StoredMetadata{}, fmt.Errorf("metadata: decode sidecar %q: %w", metaPath, metacodec.ErrPayloadTooLarge)
			}
			cacheKey := sidecarNFOCacheKey{
				backend:   backend,
				relPath:   metaPath,
				codecName: codecName,
				size:      stamp.Size,
				mtimeNS:   stamp.MtimeNS,
			}
			if cached, hit := s.nfoCache.Get(cacheKey); hit {
				incoming = cached.Clone()
				foundMetadata = true
				break
			}
		}
		rc, openErr := backend.OpenRange(ctx, metaPath, 0, maxSidecarNFOBytes+1)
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
		// Trust boundary: untrusted sidecar documents must never overwrite
		// internal catalog identity keys or inject arbitrary BlobStore keys/URLs.
		decoded.CanonicalKey = ""
		decoded.Artwork = nil
		if hasStamp {
			s.nfoCache.Put(sidecarNFOCacheKey{
				backend:   backend,
				relPath:   metaPath,
				codecName: codecName,
				size:      stamp.Size,
				mtimeNS:   stamp.MtimeNS,
			}, decoded.Clone())
		}
		incoming = decoded
		foundMetadata = true
		break
	}

	if !artworkLocked {
		artworkSlots := []sidecarArtworkSlot{
			{slot: sidecar.SlotPoster.Name(), candidates: posterCands},
			{slot: sidecar.SlotBackdrop.Name(), candidates: backdropCands},
		}
		// Read and validate all discovered sidecar artwork before committing any
		// blobs or repository state.
		for _, slotDef := range artworkSlots {
			for _, candPath := range slotDef.candidates {
				stamp, hasStamp := sidecarValidStamp(hints.FileStamps, candPath)
				if hasStamp {
					if stamp.Size <= 0 && stamp.MtimeNS > 0 {
						return StoredMetadata{}, fmt.Errorf("metadata: artwork %q: %w", candPath, ErrInvalidImage)
					}
					if stamp.Size > maxArtworkBytes {
						return StoredMetadata{}, fmt.Errorf("metadata: read artwork %q: file exceeds %d byte limit", candPath, maxArtworkBytes)
					}
				}
				if hasStamp && artStore != nil {
					artKey := sidecarArtworkCacheKey{
						store:   artStore,
						backend: backend,
						relPath: candPath,
						size:    stamp.Size,
						mtimeNS: stamp.MtimeNS,
					}
					if cachedBlobKey, hit := s.sidecarArtCache.Get(artKey); hit && blob.IsValidKey(cachedBlobKey) {
						cachedArtworkKeys[slotDef.slot] = cachedBlobKey
						if nextArtStamps == nil {
							nextArtStamps = make(map[string]PersistedSidecarArtworkStamp, 2)
						}
						nextArtStamps[slotDef.slot] = PersistedSidecarArtworkStamp{
							Path:    candPath,
							Size:    stamp.Size,
							MtimeNS: stamp.MtimeNS,
							BlobKey: cachedBlobKey,
						}
						break
					}
					// Persistent stamp fallback (survives server restarts): when the
					// walk-observed (path, size, mtime) matches the last imported
					// sidecar artwork AND catalog_items.artwork[slot] still points to
					// that blob AND local CAS still has the blob, skip reading cold storage.
					if prev, ok := persistedArtStamps[slotDef.slot]; ok &&
						prev.Path == candPath &&
						prev.Size == stamp.Size &&
						prev.MtimeNS == stamp.MtimeNS &&
						blob.IsValidKey(prev.BlobKey) &&
						existingArtwork[slotDef.slot] == prev.BlobKey {
						if _, statErr := artStore.Stat(ctx, prev.BlobKey); statErr == nil {
							cachedArtworkKeys[slotDef.slot] = prev.BlobKey
							s.sidecarArtCache.Put(artKey, prev.BlobKey)
							break
						}
					}
				}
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
				rawArtworkPaths[slotDef.slot] = candPath
				break
			}
		}
	}

	if !foundMetadata && len(rawArtwork) == 0 && len(cachedArtworkKeys) == 0 {
		return StoredMetadata{}, fmt.Errorf("%w: no sidecars adjacent to %q", ErrNotFound, cleanPath)
	}

	// Write-before-commit: store validated artwork into blob.Store before entering
	// the transactional metadata update so disk/network I/O never holds DB locks.
	if !artworkLocked && (len(rawArtwork) > 0 || len(cachedArtworkKeys) > 0) {
		if len(rawArtwork) > 0 && artStore == nil {
			return StoredMetadata{}, errors.New("metadata: nil blob store")
		}
		incoming.Artwork = make(map[string]string, len(rawArtwork)+len(cachedArtworkKeys))
		for slot, key := range cachedArtworkKeys {
			incoming.Artwork[slot] = key
		}
		for _, slot := range sortedMapKeys(rawArtwork) {
			data := rawArtwork[slot]
			sum := sha256.Sum256(data)
			computedKey := hex.EncodeToString(sum[:])

			var key string
			if existingArtwork[slot] == computedKey {
				if _, statErr := artStore.Stat(ctx, computedKey); statErr == nil {
					key = computedKey
				}
			}
			if key == "" {
				var putErr error
				key, _, putErr = artStore.Put(ctx, bytes.NewReader(data))
				if putErr != nil {
					return StoredMetadata{}, fmt.Errorf("metadata: store artwork %q: %w", slot, putErr)
				}
			}
			incoming.Artwork[slot] = key
			if candPath := rawArtworkPaths[slot]; candPath != "" {
				if stamp, hasStamp := sidecarValidStamp(hints.FileStamps, candPath); hasStamp {
					s.sidecarArtCache.Put(sidecarArtworkCacheKey{
						store:   artStore,
						backend: backend,
						relPath: candPath,
						size:    stamp.Size,
						mtimeNS: stamp.MtimeNS,
					}, key)
					if nextArtStamps == nil {
						nextArtStamps = make(map[string]PersistedSidecarArtworkStamp, 2)
					}
					nextArtStamps[slot] = PersistedSidecarArtworkStamp{
						Path:    candPath,
						Size:    stamp.Size,
						MtimeNS: stamp.MtimeNS,
						BlobKey: key,
					}
				}
			}
		}
	}

	updateCtx := ctx
	if len(nextArtStamps) > 0 {
		updateCtx = withSidecarArtworkStamps(ctx, nextArtStamps)
	}
	return s.updateAndPublish(updateCtx, itemID, "sidecar", foundMetadata, func(latest StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		merged := metacodec.ApplyWithLocks(latest.Canonical, incoming, latest.LockedFields)
		return merged, latest.LockedFields, nil
	})
}

func (s *Service) loadSidecarImportPrecheck(ctx context.Context, itemID int64) ([]string, map[string]string, map[string]PersistedSidecarArtworkStamp, error) {
	if reader, ok := s.repo.(SidecarImportPrecheckReader); ok {
		locked, artwork, stamps, err := reader.GetSidecarImportPrecheck(ctx, itemID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, nil, nil, nil
			}
			return nil, nil, nil, err
		}
		return locked, artwork, stamps, nil
	}
	if reader, ok := s.repo.(ImportPrecheckReader); ok {
		locked, artwork, err := reader.GetImportPrecheck(ctx, itemID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, nil, nil, nil
			}
			return nil, nil, nil, err
		}
		return locked, artwork, nil, nil
	}
	existing, err := s.loadOrEmpty(ctx, itemID)
	if err != nil {
		return nil, nil, nil, err
	}
	return existing.LockedFields, existing.Canonical.Artwork, nil, nil
}

func sidecarValidStamp(stamps map[string]SidecarFileStamp, relPath string) (SidecarFileStamp, bool) {
	if len(stamps) == 0 {
		return SidecarFileStamp{}, false
	}
	st, ok := stamps[relPath]
	if !ok || (st.Size <= 0 && st.MtimeNS <= 0) {
		return SidecarFileStamp{}, false
	}
	return st, true
}

func discoverUnhintedSidecars(
	ctx context.Context,
	backend storage.Backend,
	cleanPath string,
	artworkLocked bool,
) (metaCands, posterCands, backdropCands []string, err error) {
	metaCands = sidecar.MetadataCandidates(cleanPath)
	if !artworkLocked {
		posterCands = sidecar.PosterCandidates(cleanPath)
		backdropCands = sidecar.BackdropCandidates(cleanPath)
	}

	dirReader, ok := backend.(storage.DirReader)
	if !ok {
		return metaCands, posterCands, backdropCands, nil
	}

	dirs := make([]string, 0, 2)
	seenDirs := make(map[string]struct{}, 2)
	addDirs := func(paths []string) {
		for _, p := range paths {
			d := path.Dir(p)
			if d == "." {
				d = ""
			}
			if _, seen := seenDirs[d]; !seen {
				seenDirs[d] = struct{}{}
				dirs = append(dirs, d)
			}
		}
	}
	addDirs(metaCands)
	addDirs(posterCands)
	addDirs(backdropCands)

	existingFiles := make(map[string]struct{}, 16)
	for _, d := range dirs {
		entries, readErr := dirReader.ReadDir(ctx, d)
		if readErr != nil {
			if errors.Is(readErr, storage.ErrNotFound) {
				continue
			}
			return nil, nil, nil, fmt.Errorf("metadata: list sidecar dir %q: %w", d, readErr)
		}
		for _, e := range entries {
			if !e.IsDir {
				existingFiles[e.RelPath] = struct{}{}
			}
		}
	}

	return filterExistingPaths(metaCands, existingFiles),
		filterExistingPaths(posterCands, existingFiles),
		filterExistingPaths(backdropCands, existingFiles),
		nil
}

func filterExistingPaths(cands []string, existing map[string]struct{}) []string {
	if len(cands) == 0 || len(existing) == 0 {
		return nil
	}
	var out []string
	for _, p := range cands {
		if _, ok := existing[p]; ok {
			out = append(out, p)
		}
	}
	return out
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

	return s.updateAndPublish(ctx, itemID, "manual_update", false, func(existing StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		// Admin edits intentionally override existing locks.
		merged := metacodec.ApplyWithLocks(existing.Canonical, patch, nil)

		combinedLocks := make([]string, 0, len(existing.LockedFields)+len(toLock))
		combinedLocks = append(combinedLocks, existing.LockedFields...)
		combinedLocks = append(combinedLocks, toLock...)
		return merged, combinedLocks, nil
	})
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

	return s.updateAndPublish(ctx, itemID, "unlock", false, func(existing StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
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

	return s.updateAndPublish(ctx, itemID, "unlock", false, func(existing StoredMetadata, exists bool) (metacodec.CanonicalMetadata, []string, error) {
		if !exists {
			return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: item %d", ErrNotFound, itemID)
		}
		return existing.Canonical, nil, nil
	})
}
