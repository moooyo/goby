package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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
	claims, _ := requestClaimsFromContext(ctx)
	return s.serveOriginal(ctx, w, r, assetID, claims, false)
}

// ServeDownload serves the original asset bytes as an RFC 5987 attachment with
// zero-copy HTTP Range / sendfile(2) support.
func (s *Service) ServeDownload(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64) error {
	claims, _ := requestClaimsFromContext(ctx)
	return s.serveOriginal(ctx, w, r, assetID, claims, true)
}

type directResolver interface {
	storage.BackendOpener
	ResolveDirectMeta(context.Context, int64) (AssetMeta, error)
}

type libraryBackendResolver interface {
	BackendForLibrary(ctx context.Context, libraryID int64) (storage.Backend, error)
}

// Share only overlapping remote size probes. The backend instance is part of
// the key so a replaced mount never joins the previous instance's operation.
// Do not cache a completed Stat or share a seek cursor between responses.
type originSizeKey struct {
	backend  storage.Backend
	assetID  int64
	revision int32
	path     string
}

func (s *Service) originSize(ctx context.Context, backend storage.Backend, asset AssetMeta) (int64, error) {
	stat := func(work context.Context) (int64, error) {
		st, err := backend.Stat(work, asset.RelPath)
		return st.Size, err
	}
	switch backend.(type) {
	case *storage.WebDAVBackend, *storage.S3Backend:
		return s.originSizes.Do(ctx, originSizeKey{backend, asset.AssetID, asset.MediaRevision, asset.RelPath}, stat)
	default:
		return stat(ctx)
	}
}

// Direct and download routes serve directly from signed ticket route claims when
// available and the resolver supports O(1) BackendForLibrary, avoiding any
// per-Range-request AssetResolver or database lookup. Legacy tickets without
// embedded route facts fall back to resolving a fresh snapshot after admission.
func (s *Service) serveOriginal(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, claims ticket.Claims, download bool) error {
	if assetID <= 0 {
		return ErrInvalidRequest
	}
	var asset AssetMeta
	var backend storage.Backend
	var err error
	if libResolver, ok := s.assets.(libraryBackendResolver); ok && claims.HasDirectRoute(assetID) {
		cleanRel, cleanErr := storage.CleanRelPath(claims.RelPath)
		if cleanErr != nil {
			return mapStorageError(cleanErr)
		}
		backend, err = libResolver.BackendForLibrary(ctx, claims.LibraryID)
		if err != nil {
			return mapStorageError(err)
		}
		if backend == nil {
			return ErrAssetNotFound
		}
		asset = AssetMeta{
			AssetID:       claims.AssetID,
			LibraryID:     claims.LibraryID,
			RelPath:       cleanRel,
			FileSize:      claims.FileSize,
			Container:     claims.Container,
			MediaRevision: claims.MediaRevision,
		}
	} else {
		resolver, projected := s.assets.(directResolver)
		if projected {
			asset, err = resolver.ResolveDirectMeta(ctx, assetID)
		} else {
			asset, backend, err = s.resolveAsset(ctx, assetID)
		}
		if err != nil {
			return err
		}
		if asset.RelPath == "" || asset.AssetID != assetID {
			return ErrAssetNotFound
		}
		if err := validateTicketAssetRevision(claims, asset); err != nil {
			return err
		}
		if projected {
			backend, err = resolver.BackendForURI(asset.StorageURI)
			if err != nil {
				return mapStorageError(err)
			}
			if backend == nil {
				return ErrAssetNotFound
			}
		}
	}

	var (
		rs      io.ReadSeeker
		closer  io.Closer
		size    int64
		bcra    *BlockCachedReaderAt
		posixFd *os.File
	)
	if so, ok := backend.(storage.SeekableOpener); ok {
		rsc, sz, openErr := so.OpenSeekable(ctx, asset.RelPath)
		if openErr != nil {
			return mapStorageError(openErr)
		}
		rs, closer, size = rsc, rsc, sz
		if f, isFile := rsc.(*os.File); isFile {
			posixFd = f
		}
	} else if bc := s.ensureBlockCache(); bc != nil {
		var sz int64
		if r != nil && r.Method == http.MethodGet && claims.FileSize > 0 && (asset.FileSize <= 0 || asset.FileSize == claims.FileSize) {
			sz = claims.FileSize
		} else {
			var statErr error
			sz, statErr = s.originSize(ctx, backend, asset)
			if statErr != nil {
				return mapStorageError(statErr)
			}
		}
		bcra = bc.WrapReaderAt(ctx, asset.AssetID, asset.MediaRevision, sz, backend, asset.RelPath)
		closer, size = bcra, sz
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

	if download {
		name := path.Base(asset.RelPath)
		if name == "" || name == "." || name == "/" {
			name = fmt.Sprintf("media-%d", assetID)
		}
		w.Header().Set("Content-Disposition", formatAttachmentDisposition(name))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "private, no-store")
	}

	if ct := resolveAssetContentType(asset); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	etag := ticket.DirectETag(asset.AssetID, asset.MediaRevision, size)
	if isQuotedETag(claims.ETag) && (claims.FileSize <= 0 || claims.FileSize == size) {
		etag = claims.ETag
	}
	w.Header().Set("ETag", etag)

	var modTime time.Time
	if asset.MtimeNS > 0 {
		modTime = time.Unix(0, asset.MtimeNS).UTC()
	}
	if bcra != nil {
		applyDirectRangeHint(bcra, r, etag, modTime, download)
	} else if posixFd != nil {
		adviseDirectPOSIXFile(posixFd, size, r, etag, modTime, download)
	}
	name := path.Base(asset.RelPath)
	http.ServeContent(w, r, name, modTime, rs)
	return nil
}

func isQuotedETag(v string) bool {
	if strings.HasPrefix(v, "W/") {
		v = v[2:]
	}
	return len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"'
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

// ServeBlob serves immutable content-addressed custom blobs (curated artwork and
// user-uploaded subtitles) strictly from s.customBlobs with strong ETag,
// If-None-Match -> 304 Not Modified, and immutable Cache-Control headers.
func (s *Service) ServeBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, blobKey string) error {
	return s.serveBlobFrom(ctx, w, r, s.customBlobs, blobKey)
}

// ServeDerivedBlob serves immutable content-addressed derived blobs (extracted
// subtitles and embedded fonts) strictly from s.derivedBlobs with strong ETag,
// If-None-Match -> 304 Not Modified, and immutable Cache-Control headers.
func (s *Service) ServeDerivedBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, blobKey string) error {
	return s.serveBlobFrom(ctx, w, r, s.derivedBlobs, blobKey)
}

func readerModTime(rc io.ReadCloser) time.Time {
	if st, ok := rc.(interface{ Stat() (os.FileInfo, error) }); ok {
		if fi, err := st.Stat(); err == nil && fi != nil {
			return fi.ModTime()
		}
	}
	return time.Time{}
}

func (s *Service) serveBlobFrom(ctx context.Context, w http.ResponseWriter, r *http.Request, store blob.Store, blobKey string) error {
	if !blob.IsValidKey(blobKey) {
		return fmt.Errorf("%w: invalid blob key", ErrInvalidRequest)
	}
	if store == nil {
		return ErrBlobNotFound
	}

	etag := `"` + blobKey + `"`
	if r != nil && ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		info, err := store.Stat(ctx, blobKey)
		if err != nil {
			return mapBlobError(err)
		}
		setBlobSecurityHeaders(w)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControlImmutable)
		if !info.ModTime.IsZero() {
			w.Header().Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
		}
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	rc, size, err := store.Get(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}
	defer func() { _ = rc.Close() }()

	if f, ok := rc.(*os.File); ok && f != nil {
		return serveOpenBlobFile(w, r, f, size, blobKey)
	}

	modTime := readerModTime(rc)
	var sniffBuf [512]byte
	n, readErr := io.ReadFull(rc, sniffBuf[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return readErr
	}
	prefix := sniffBuf[:n]
	setBlobSecurityHeaders(w)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	if !modTime.IsZero() {
		w.Header().Set("Last-Modified", modTime.UTC().Format(http.TimeFormat))
	}
	w.Header().Set("Content-Type", detectBlobContentType(prefix))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	if len(prefix) > 0 {
		if _, err := w.Write(prefix); err != nil {
			return nil
		}
	}
	if int64(len(prefix)) < size {
		_, _ = io.Copy(w, rc)
	}
	return nil
}

// serveOpenBlobFile streams an already-opened content-addressed *os.File with
// immutable headers and kernel sendfile(2) zero-copy without reopening the blob.
func serveOpenBlobFile(w http.ResponseWriter, r *http.Request, f *os.File, size int64, blobKey string) error {
	var modTime time.Time
	if fi, err := f.Stat(); err == nil && fi != nil {
		modTime = fi.ModTime()
		if size <= 0 {
			size = fi.Size()
		}
	}
	var sniffBuf [512]byte
	n, readErr := f.ReadAt(sniffBuf[:], 0)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return readErr
	}
	prefix := sniffBuf[:n]
	etag := `"` + blobKey + `"`
	setBlobSecurityHeaders(w)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	if !modTime.IsZero() {
		w.Header().Set("Last-Modified", modTime.UTC().Format(http.TimeFormat))
	}
	w.Header().Set("Content-Type", detectBlobContentType(prefix))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	if size > 0 {
		_, _ = io.Copy(segmentTargetWriter(w, r), &io.LimitedReader{R: f, N: size})
	}
	return nil
}

// serveBlobBytes serves an already-read content-addressed blob payload with
// immutable headers without reopening the underlying blob store.
func serveBlobBytes(w http.ResponseWriter, r *http.Request, raw []byte, modTime time.Time, blobKey string) error {
	prefix := raw
	if len(prefix) > 512 {
		prefix = prefix[:512]
	}
	etag := `"` + blobKey + `"`
	setBlobSecurityHeaders(w)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	if !modTime.IsZero() {
		w.Header().Set("Last-Modified", modTime.UTC().Format(http.TimeFormat))
	}
	w.Header().Set("Content-Type", detectBlobContentType(prefix))
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	if len(raw) > 0 {
		_, _ = w.Write(raw)
	}
	return nil
}

// ReadSubtitleBlob reads a content-addressed subtitle blob into memory up to
// maxBytes through MediaPlane's explicit blob ownership boundary so in-process
// protocol adapters can perform on-the-fly subtitle conversion without directly
// depending on internal/platform/blob.
func (s *Service) ReadSubtitleBlob(ctx context.Context, blobKey string, isExternal bool, maxBytes int64) ([]byte, error) {
	if !blob.IsValidKey(blobKey) {
		return nil, fmt.Errorf("%w: invalid blob key", ErrInvalidRequest)
	}
	rc, _, err := s.openSubtitleBlob(ctx, blobKey, isExternal)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	if maxBytes > 0 {
		data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("%w: blob exceeds %d byte limit", ErrInvalidRequest, maxBytes)
		}
		return data, nil
	}
	return io.ReadAll(rc)
}

// ServeTrickplayBIF serves an asset's precomputed trickplay.bif attachment
// strictly from s.derivedBlobs with immutable caching and
// Content-Type: application/x-bif. Returns ErrBlobNotFound (HTTP 404) when
// trickplay thumbnails have not yet been generated.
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
	if blobKey == "" || s.derivedBlobs == nil {
		return ErrBlobNotFound
	}
	if !blob.IsValidKey(blobKey) {
		return ErrBlobNotFound
	}

	etag := `"` + blobKey + `"`
	if r != nil && ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		info, err := s.derivedBlobs.Stat(ctx, blobKey)
		if err != nil {
			return mapBlobError(err)
		}
		setBlobSecurityHeaders(w)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControlImmutable)
		if !info.ModTime.IsZero() {
			w.Header().Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
		}
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	rc, size, err := s.derivedBlobs.Get(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}
	defer func() { _ = rc.Close() }()

	modTime := readerModTime(rc)
	setBlobSecurityHeaders(w)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	if !modTime.IsZero() {
		w.Header().Set("Last-Modified", modTime.UTC().Format(http.TimeFormat))
	}
	w.Header().Set("Content-Type", ContentTypeBIF)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
	return nil
}
