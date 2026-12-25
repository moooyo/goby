package mediaplane

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/storage"
)

// StagePreviewSource points to a short, operator-provided browser-ready clip or
// theme song. Preview tickets cannot be used on original-file or playback routes.
type StagePreviewSource struct {
	Kind  string `json:"kind"`
	MIME  string `json:"mime"`
	Sound bool   `json:"sound"`
	URL   string `json:"url"`
}

const (
	stagePreviewVideoLimit = 32 << 20
	stagePreviewAudioLimit = 12 << 20
)

type stagePreviewFile struct {
	slug, kind, filename, mime string
	sound                      bool
	maxBytes                   int64
}

var stagePreviewFiles = [...]stagePreviewFile{
	{"theme-video", "theme", "theme.mp4", "video/mp4", true, stagePreviewVideoLimit},
	{"theme-audio", "theme", "theme.mp3", "audio/mpeg", true, stagePreviewAudioLimit},
	{"background", "background", "background.mp4", "video/mp4", false, stagePreviewVideoLimit},
	{"trailer", "trailer", "trailer.mp4", "video/mp4", true, stagePreviewVideoLimit},
}

func stagePreviewFilePath(itemID int64, source stagePreviewFile) string {
	return path.Join(storage.StagePreviewDir, strconv.FormatInt(itemID, 10), source.filename)
}

func stagePreviewRoutePrefix(itemID int64, source stagePreviewFile) string {
	return "/media/v1/stage-previews/" + strconv.FormatInt(itemID, 10) + "/" + source.slug + "/"
}

// SignedStagePreviews resolves only four fixed sidecars for an already authorized
// catalog item, without walking a library, probing media, or starting a session.
func (s *Service) SignedStagePreviews(ctx context.Context, itemID int64, claims ticket.Claims, ttl time.Duration) ([]StagePreviewSource, error) {
	sources := make([]StagePreviewSource, 0, len(stagePreviewFiles))
	resolver, ok := s.assets.(libraryBackendResolver)
	if !ok || itemID <= 0 || claims.LibraryID <= 0 {
		return sources, nil
	}
	backend, err := resolver.BackendForLibrary(ctx, claims.LibraryID)
	if err != nil {
		return nil, err
	}
	if backend == nil {
		return sources, nil
	}
	for _, source := range stagePreviewFiles {
		entry, err := backend.Stat(ctx, stagePreviewFilePath(itemID, source))
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if entry.IsDir || entry.Size <= 0 || entry.Size > source.maxBytes {
			continue
		}
		prefix := stagePreviewRoutePrefix(itemID, source)
		claims.AssetID = itemID // Catalog item identity within the stage-preview URL scope.
		claims.AllowedPrefix = prefix
		claims.FileSize = entry.Size
		token, _, err := s.MintAssetTicket(claims, ttl)
		if err != nil {
			return nil, err
		}
		sources = append(sources, StagePreviewSource{
			Kind: source.kind, MIME: source.mime, Sound: source.sound, URL: prefix + "content?" + ticket.QueryParam + "=" + token,
		})
	}
	return sources, nil
}

func (s *Service) handleStagePreview(w http.ResponseWriter, r *http.Request) {
	claims, err := s.AuthorizeRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	itemID, err := parseAssetID(r.PathValue("itemId"))
	if err != nil || itemID != claims.AssetID {
		writeError(w, ErrForbidden)
		return
	}
	for _, source := range stagePreviewFiles {
		if source.slug != r.PathValue("source") {
			continue
		}
		if stagePreviewRoutePrefix(itemID, source) != claims.AllowedPrefix {
			writeError(w, ErrForbidden)
			return
		}
		if err := s.serveStagePreview(w, r, claims, source); err != nil {
			writeError(w, err)
		}
		return
	}
	writeError(w, ErrAssetNotFound)
}

func (s *Service) serveStagePreview(w http.ResponseWriter, r *http.Request, claims ticket.Claims, source stagePreviewFile) error {
	resolver, ok := s.assets.(libraryBackendResolver)
	if !ok {
		return ErrAssetNotFound
	}
	backend, err := resolver.BackendForLibrary(r.Context(), claims.LibraryID)
	if err != nil {
		return mapStorageError(err)
	}
	if backend == nil {
		return ErrAssetNotFound
	}
	w, release, err := s.admitDownload(w, r, claims)
	if err != nil {
		return err
	}
	defer release()

	relPath := stagePreviewFilePath(claims.AssetID, source)
	var (
		rs     io.ReadSeeker
		closer io.Closer
		size   int64
	)
	if so, ok := backend.(storage.SeekableOpener); ok {
		rsc, sz, openErr := so.OpenSeekable(r.Context(), relPath)
		if openErr != nil {
			return mapStorageError(openErr)
		}
		rs, closer, size = rsc, rsc, sz
	} else if bc := s.ensureBlockCache(); bc != nil {
		st, statErr := backend.Stat(r.Context(), relPath)
		if statErr != nil {
			return mapStorageError(statErr)
		}
		size = st.Size
		if size != claims.FileSize || size <= 0 || size > source.maxBytes {
			return ErrAssetNotFound
		}
		rev := int32(st.MtimeNS ^ st.Size ^ claims.LibraryID)
		bcra := bc.WrapReaderAt(r.Context(), 0, rev, size, backend, relPath)
		closer = bcra
		applyDirectRangeHint(bcra, r, false)
		rs = io.NewSectionReader(bcra, 0, size)
	} else {
		ra, sz, openErr := backend.OpenReaderAt(r.Context(), relPath)
		if openErr != nil {
			return mapStorageError(openErr)
		}
		closer, size = ra, sz
		if seekable, ok := ra.(io.ReadSeeker); ok {
			rs = seekable
		} else {
			rs = io.NewSectionReader(ra, 0, size)
		}
	}
	defer func() { _ = closer.Close() }()
	if size != claims.FileSize || size <= 0 || size > source.maxBytes {
		return ErrAssetNotFound
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", source.mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, source.filename, time.Time{}, rs)
	return nil
}
