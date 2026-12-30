package mediaplane

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
)

// StagePreviewSource points to a short, operator-provided browser-ready clip or
// theme song. Preview tickets cannot be used on original-file or playback routes.
type StagePreviewSource struct {
	Kind  string `json:"kind"`
	MIME  string `json:"mime"`
	Sound bool   `json:"sound"`
	URL   string `json:"url"`
}

// StagePreviewBlobRef identifies one scan-indexed preview clip stored in DerivedBlobs.
type StagePreviewBlobRef struct {
	Slug    string
	BlobKey string
	Size    int64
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

func stagePreviewRoutePrefix(itemID int64, source stagePreviewFile) string {
	return "/media/v1/stage-previews/" + strconv.FormatInt(itemID, 10) + "/" + source.slug + "/"
}

// SignedStagePreviews signs URLs for scan-indexed stage preview blobs cached in
// DerivedBlobs. It operates strictly on the Hot Plane with zero cold-origin I/O.
func (s *Service) SignedStagePreviews(ctx context.Context, itemID int64, refs []StagePreviewBlobRef, claims ticket.Claims, ttl time.Duration) ([]StagePreviewSource, error) {
	sources := make([]StagePreviewSource, 0, len(refs))
	if itemID <= 0 || len(refs) == 0 || s.derivedBlobs == nil {
		return sources, nil
	}
	bySlug := make(map[string]StagePreviewBlobRef, len(refs))
	for _, ref := range refs {
		if ref.Slug != "" && blob.IsValidKey(ref.BlobKey) {
			bySlug[ref.Slug] = ref
		}
	}
	for _, source := range stagePreviewFiles {
		ref, ok := bySlug[source.slug]
		if !ok {
			continue
		}
		size := ref.Size
		if size <= 0 {
			info, err := s.derivedBlobs.Stat(ctx, ref.BlobKey)
			if err != nil {
				continue
			}
			size = info.Size
		}
		if size <= 0 || size > source.maxBytes {
			continue
		}
		prefix := stagePreviewRoutePrefix(itemID, source)
		c := claims
		c.AssetID = itemID // Catalog item identity within the stage-preview URL scope.
		c.AllowedPrefix = prefix
		c.BlobKey = ref.BlobKey
		c.FileSize = size
		token, _, err := s.MintAssetTicket(c, ttl)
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
	if s.derivedBlobs == nil || !blob.IsValidKey(claims.BlobKey) {
		return ErrAssetNotFound
	}
	etag := `"` + claims.BlobKey + `"`
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControlImmutable)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	w, release, err := s.admitDownload(w, r, claims)
	if err != nil {
		return err
	}
	defer release()

	rc, size, err := s.derivedBlobs.Get(r.Context(), claims.BlobKey)
	if err != nil {
		return mapBlobError(err)
	}
	defer func() { _ = rc.Close() }()

	if size != claims.FileSize || size <= 0 || size > source.maxBytes {
		return ErrAssetNotFound
	}

	modTime := readerModTime(rc)
	var rs io.ReadSeeker
	if seekable, ok := rc.(io.ReadSeeker); ok {
		rs = seekable
	} else {
		raw, readErr := io.ReadAll(io.LimitReader(rc, source.maxBytes+1))
		if readErr != nil {
			return readErr
		}
		if int64(len(raw)) != size {
			return ErrAssetNotFound
		}
		rs = bytes.NewReader(raw)
	}

	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	w.Header().Set("Content-Type", source.mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, source.filename, modTime, rs)
	return nil
}
