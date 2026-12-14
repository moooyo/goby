package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

// ServeDirect implements Tier 0 Direct Play, streaming the original asset from
// storage.Backend with HTTP Range (206 Partial Content) support via http.ServeContent.
// When the backend implements storage.SeekableOpener (such as POSIXBackend returning
// a confined *os.File), http.ServeContent receives *os.File directly so net/http
// preserves kernel sendfile(2) zero-copy for both full and bounded HTTP 206 ranges.
func (s *Service) ServeDirect(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}

	var (
		rs     io.ReadSeeker
		closer io.Closer
		size   int64
	)
	if so, ok := backend.(storage.SeekableOpener); ok {
		rsc, sz, openErr := so.OpenSeekable(ctx, asset.RelPath)
		if openErr != nil {
			return mapStorageError(openErr)
		}
		rs, closer, size = rsc, rsc, sz
	} else if s.blockCache != nil {
		st, statErr := backend.Stat(ctx, asset.RelPath)
		if statErr != nil {
			return mapStorageError(statErr)
		}
		bcra := s.blockCache.WrapReaderAt(ctx, asset.AssetID, asset.MediaRevision, st.Size, backend, asset.RelPath)
		closer, size = bcra, st.Size
		rs = io.NewSectionReader(bcra, 0, size)
	} else {
		ra, sz, openErr := backend.OpenReaderAt(ctx, asset.RelPath)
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

	if ct := resolveAssetContentType(asset); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", fmt.Sprintf("\"a%d-r%d-%x\"", asset.AssetID, asset.MediaRevision, size))

	var modTime time.Time
	if asset.MtimeNS > 0 {
		modTime = time.Unix(0, asset.MtimeNS).UTC()
	}
	name := path.Base(asset.RelPath)
	http.ServeContent(w, r, name, modTime, rs)
	return nil
}

// ServeDownload serves the original asset bytes as an RFC 5987 attachment with
// zero-copy HTTP Range / sendfile(2) support.
func (s *Service) ServeDownload(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64) error {
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	name := path.Base(asset.RelPath)
	if name == "" || name == "." || name == "/" {
		name = fmt.Sprintf("media-%d", assetID)
	}
	w.Header().Set("Content-Disposition", formatAttachmentDisposition(name))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	return s.ServeDirect(ctx, w, r, assetID)
}

func formatAttachmentDisposition(filename string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, filename)
	if cleaned == "" {
		cleaned = "download"
	}
	var ascii strings.Builder
	for _, r := range cleaned {
		switch {
		case r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' && r != ';':
			ascii.WriteRune(r)
		default:
			ascii.WriteByte('_')
		}
	}
	fallback := strings.TrimSpace(ascii.String())
	if fallback == "" {
		fallback = "download"
	}
	encoded := url.PathEscape(cleaned)
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, fallback, encoded)
}

// ServeProgressive delegates a protocol-neutral progressive transcode fallback
// stream (with millisecond StartMS) to the configured TranscodeProvider.
func (s *Service) ServeProgressive(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	req ProgressiveRequest,
) error {
	if s.transcoder == nil {
		return ErrNoTranscoder
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	req.Asset = asset
	req.Backend = backend
	req.Claims = claims
	return s.transcoder.ServeProgressive(ctx, w, r, req)
}

// ServeBlob serves immutable content-addressed blobs (artwork, extracted
// subtitles, deduplicated ASS fonts) from blob.Store with strong ETag,
// If-None-Match -> 304 Not Modified, and immutable Cache-Control headers.
func (s *Service) ServeBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, blobKey string) error {
	if !blob.IsValidKey(blobKey) {
		return fmt.Errorf("%w: invalid blob key", ErrInvalidRequest)
	}
	if s.blobs == nil {
		return ErrBlobNotFound
	}
	info, err := s.blobs.Stat(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}

	etag := `"` + blobKey + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	if !info.ModTime.IsZero() {
		w.Header().Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
	}
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	rc, size, err := s.blobs.Get(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}
	defer func() { _ = rc.Close() }()

	var sniffBuf [512]byte
	n, readErr := io.ReadFull(rc, sniffBuf[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return readErr
	}
	prefix := sniffBuf[:n]
	w.Header().Set("Content-Type", detectBlobContentType(prefix))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	if len(prefix) > 0 {
		if _, err := w.Write(prefix); err != nil {
			return err
		}
	}
	if int64(len(prefix)) < size {
		if _, err := io.Copy(w, rc); err != nil {
			return err
		}
	}
	return nil
}

// ServeTrickplayBIF serves an asset's precomputed trickplay.bif attachment from
// BlobStore with immutable caching and Content-Type: application/x-bif. Returns
// ErrBlobNotFound (HTTP 404) when trickplay thumbnails have not yet been generated.
func (s *Service) ServeTrickplayBIF(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64) error {
	asset, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return err
	}
	var blobKey string
	for _, att := range asset.Attachments {
		if strings.EqualFold(strings.TrimSpace(att.Filename), TrickplayBIFFilename) && strings.TrimSpace(att.BlobKey) != "" {
			blobKey = strings.TrimSpace(att.BlobKey)
			break
		}
	}
	if blobKey == "" || s.blobs == nil {
		return ErrBlobNotFound
	}
	if !blob.IsValidKey(blobKey) {
		return ErrBlobNotFound
	}

	info, err := s.blobs.Stat(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}

	etag := `"` + blobKey + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	if !info.ModTime.IsZero() {
		w.Header().Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
	}
	if r != nil && ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	rc, size, err := s.blobs.Get(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}
	defer func() { _ = rc.Close() }()

	w.Header().Set("Content-Type", ContentTypeBIF)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	_, err = io.Copy(w, rc)
	return err
}
