package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/moooyo/goby/internal/platform/netguard"
)

var (
	_ Backend              = (*S3Backend)(nil)
	_ StreamWalker         = (*S3Backend)(nil)
	_ FilteredStreamWalker = (*S3Backend)(nil)
	_ DirReader            = (*S3Backend)(nil)
	_ SizedReaderAtOpener  = (*S3Backend)(nil)
)

const (
	defaultS3Region                = "us-east-1"
	defaultS3ResponseHeaderTimeout = 30 * time.Second
	defaultS3MaxRetries            = 3
	defaultS3ListMaxKeys           = 1000
	minS3PresignExpiry             = time.Second
	maxS3PresignExpiry             = 7 * 24 * time.Hour
)

// S3Config configures a read-only S3-compatible storage.Backend (AWS S3, MinIO,
// Cloudflare R2, Garage, Ceph RGW).
type S3Config struct {
	Bucket           string
	Prefix           string // optional key prefix inside bucket (without leading/trailing slash)
	Endpoint         string // optional custom HTTP(S) endpoint URL
	Region           string // defaults to "us-east-1"
	AccessKeyID      string // optional; when both AK and SK are empty, uses default AWS credential chain
	SecretAccessKey  string
	SessionToken     string
	UsePathStyle     bool
	VirtualHostStyle bool
	Timeout          time.Duration // ResponseHeaderTimeout; streaming reads governed by caller ctx
	MaxRetries       int           // retries on transient errors (0 uses default 3; <0 disables)
	HTTPClient       *http.Client
	NetguardOpts     *netguard.Options // optional SSRF policy (dialer when HTTPClient is nil, and PresignGetURL)
}

// S3Backend implements storage.Backend and storage.StreamWalker over an
// S3-compatible object store using github.com/aws/aws-sdk-go-v2/service/s3.
// All operations are strictly read-only.
type S3Backend struct {
	bucket     string
	prefix     string
	endpoint   string
	ngOpts     netguard.Options
	client     *s3.Client
	presigner  *s3.PresignClient
	httpClient *http.Client
	ownsHTTP   bool
	closeOnce  sync.Once
}

// ParseS3URI parses an s3://bucket[/prefix] URI into bucket, clean prefix, and
// optional query overrides (endpoint, region, path_style).
func ParseS3URI(rawURI string) (bucket, prefix string, opts map[string]string, err error) {
	raw := strings.TrimSpace(rawURI)
	if raw == "" {
		return "", "", nil, fmt.Errorf("%w: empty s3 URI", ErrInvalidPath)
	}
	if strings.ContainsRune(raw, 0) {
		return "", "", nil, fmt.Errorf("%w: s3 URI contains NUL byte", ErrInvalidPath)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", nil, fmt.Errorf("%w: invalid s3 URI: %v", ErrInvalidPath, err)
	}
	if !strings.EqualFold(u.Scheme, "s3") {
		return "", "", nil, fmt.Errorf("%w: unsupported s3 URI scheme %q", ErrInvalidPath, u.Scheme)
	}
	bucket = strings.TrimSpace(u.Host)
	if bucket == "" {
		return "", "", nil, fmt.Errorf("%w: s3 URI missing bucket name", ErrInvalidPath)
	}

	rawPrefix := strings.Trim(u.Path, "/")
	if rawPrefix != "" {
		cleanPrefix, cleanErr := CleanRelPath(rawPrefix)
		if cleanErr != nil {
			return "", "", nil, fmt.Errorf("%w: invalid s3 prefix %q: %v", ErrInvalidPath, rawPrefix, cleanErr)
		}
		prefix = cleanPrefix
	}

	if q := u.Query(); len(q) > 0 {
		opts = make(map[string]string, len(q))
		for k, vals := range q {
			if len(vals) > 0 {
				opts[strings.ToLower(k)] = strings.TrimSpace(vals[0])
			}
		}
	}
	return bucket, prefix, opts, nil
}

// NewS3BackendFromURI parses rawURI (s3://bucket[/prefix]) and merges it with
// defaults to construct an S3Backend.
func NewS3BackendFromURI(rawURI string, defaults S3Config) (*S3Backend, error) {
	bucket, prefix, opts, err := ParseS3URI(rawURI)
	if err != nil {
		return nil, err
	}
	cfg := defaults
	cfg.Bucket = bucket
	cfg.Prefix = prefix
	if ep := opts["endpoint"]; ep != "" && cfg.Endpoint == "" {
		cfg.Endpoint = ep
	}
	if region := opts["region"]; region != "" && cfg.Region == "" {
		cfg.Region = region
	}
	if ps := opts["path_style"]; ps != "" && !cfg.UsePathStyle && !cfg.VirtualHostStyle {
		cfg.UsePathStyle = strings.EqualFold(ps, "true") || ps == "1"
	}
	return NewS3Backend(cfg)
}

// NewS3Backend validates cfg and constructs a read-only S3Backend.
func NewS3Backend(cfg S3Config) (*S3Backend, error) {
	bucket := strings.Trim(strings.TrimSpace(cfg.Bucket), "/")
	if bucket == "" {
		return nil, fmt.Errorf("%w: s3 bucket is required", ErrInvalidPath)
	}

	prefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	if prefix != "" {
		cleanPrefix, err := CleanRelPath(prefix)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid s3 prefix: %v", ErrInvalidPath, err)
		}
		prefix = cleanPrefix
	}

	rawEP := strings.TrimSpace(cfg.Endpoint)
	var parsedEP *url.URL
	if rawEP != "" {
		u, err := url.Parse(rawEP)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("%w: invalid s3 endpoint %q", ErrInvalidPath, rawEP)
		}
		parsedEP = u
	}

	ak := strings.TrimSpace(cfg.AccessKeyID)
	sk := strings.TrimSpace(cfg.SecretAccessKey)
	tok := strings.TrimSpace(cfg.SessionToken)
	if (ak == "") != (sk == "") {
		return nil, fmt.Errorf("%w: s3 access_key_id and secret_access_key must both be set or both omitted", ErrInvalidPath)
	}
	if cfg.UsePathStyle && cfg.VirtualHostStyle {
		return nil, fmt.Errorf("%w: UsePathStyle and VirtualHostStyle are mutually exclusive", ErrInvalidPath)
	}

	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = defaultS3Region
	}

	var usePathStyle bool
	switch {
	case cfg.VirtualHostStyle:
		usePathStyle = false
	case cfg.UsePathStyle:
		usePathStyle = true
	default:
		if parsedEP != nil {
			usePathStyle = !strings.HasSuffix(strings.ToLower(parsedEP.Hostname()), ".amazonaws.com")
		}
	}

	maxRetries := cfg.MaxRetries
	if maxRetries == 0 {
		maxRetries = defaultS3MaxRetries
	} else if maxRetries < 0 {
		maxRetries = 0
	}

	ngOpts := netguard.Options{AllowPrivate: true}
	if cfg.NetguardOpts != nil {
		ngOpts = *cfg.NetguardOpts
	}

	hc := cfg.HTTPClient
	ownsHTTP := false
	if hc == nil {
		headerTimeout := cfg.Timeout
		if headerTimeout <= 0 {
			headerTimeout = defaultS3ResponseHeaderTimeout
		}
		baseTransport := &http.Transport{
			Proxy:                 nil,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: headerTimeout,
			ExpectContinueTimeout: 1 * time.Second,
		}
		baseTransport.DialContext = netguard.NewSafeDialContext(&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}, ngOpts)
		hc = &http.Client{
			Timeout:       0, // streaming range GETs governed by caller ctx
			Transport:     baseTransport,
			CheckRedirect: netguard.DisableRedirects,
		}
		ownsHTTP = true
	}

	retryer := retry.NewStandard(func(o *retry.StandardOptions) {
		o.MaxAttempts = 1 + maxRetries
	})

	applyOpts := func(o *s3.Options) {
		o.Region = region
		o.HTTPClient = hc
		o.Retryer = retryer
		o.UsePathStyle = usePathStyle
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		if rawEP != "" {
			o.BaseEndpoint = aws.String(rawEP)
		}
		if ak != "" && sk != "" {
			o.Credentials = credentials.NewStaticCredentialsProvider(ak, sk, tok)
		}
	}

	var client *s3.Client
	if ak != "" && sk != "" {
		client = s3.New(s3.Options{}, applyOpts)
	} else {
		awsCfg, err := awsconfig.LoadDefaultConfig(
			context.Background(),
			awsconfig.WithRegion(region),
			awsconfig.WithHTTPClient(hc),
		)
		if err != nil {
			return nil, fmt.Errorf("storage/s3: load default AWS config: %w", err)
		}
		client = s3.NewFromConfig(awsCfg, applyOpts)
	}

	return &S3Backend{
		bucket:     bucket,
		prefix:     prefix,
		endpoint:   rawEP,
		ngOpts:     ngOpts,
		client:     client,
		presigner:  s3.NewPresignClient(client),
		httpClient: hc,
		ownsHTTP:   ownsHTTP,
	}, nil
}

func (b *S3Backend) objectKey(cleanRel string) string {
	if b.prefix == "" {
		return cleanRel
	}
	return b.prefix + "/" + cleanRel
}

func (b *S3Backend) listPrefix(cleanPrefix string) string {
	switch {
	case b.prefix != "" && cleanPrefix != "":
		return b.prefix + "/" + cleanPrefix
	case b.prefix != "":
		return b.prefix + "/"
	default:
		return cleanPrefix
	}
}

func (b *S3Backend) stripPrefix(objKey string) (string, bool) {
	if b.prefix == "" {
		return objKey, objKey != ""
	}
	pfx := b.prefix + "/"
	if !strings.HasPrefix(objKey, pfx) {
		return "", false
	}
	rel := strings.TrimPrefix(objKey, pfx)
	return rel, rel != ""
}

// Walk enumerates regular objects in deterministic UTF-8 lexical order using
// paginated S3 ListObjectsV2 requests.
func (b *S3Backend) Walk(ctx context.Context, prefix, cursor string, pageSize int) (WalkPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return WalkPage{}, err
	}
	cleanPrefix, err := cleanWalkPrefix(prefix)
	if err != nil {
		return WalkPage{}, err
	}
	limit := normalizePageSize(pageSize)

	input := &s3.ListObjectsV2Input{
		Bucket:       aws.String(b.bucket),
		EncodingType: types.EncodingTypeUrl,
		MaxKeys:      aws.Int32(int32(min(limit+1, defaultS3ListMaxKeys))),
	}
	if lp := b.listPrefix(cleanPrefix); lp != "" {
		input.Prefix = aws.String(lp)
	}
	if cursor != "" {
		input.StartAfter = aws.String(b.objectKey(cursor))
	}

	entries := make([]FileEntry, 0, min(limit, 128))
	hasMore := false

	paginator := s3.NewListObjectsV2Paginator(b.client, input)
	for paginator.HasMorePages() {
		if err := ctx.Err(); err != nil {
			return WalkPage{}, err
		}
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return WalkPage{}, mapS3StorageError("ListObjectsV2", cleanPrefix, err)
		}
		urlEncoded := page.EncodingType == types.EncodingTypeUrl
		for _, item := range page.Contents {
			entry, ok, decErr := b.decodeListItem(item, urlEncoded, cleanPrefix)
			if decErr != nil {
				return WalkPage{}, decErr
			}
			if !ok {
				continue
			}
			if cursor != "" && entry.RelPath <= cursor {
				continue
			}
			if len(entries) >= limit {
				hasMore = true
				break
			}
			entries = append(entries, entry)
		}
		if hasMore {
			break
		}
	}

	var nextCursor string
	if hasMore && len(entries) > 0 {
		nextCursor = entries[len(entries)-1].RelPath
	}
	return WalkPage{
		Entries:    entries,
		NextCursor: nextCursor,
		Done:       !hasMore,
	}, nil
}

// WalkStream streams all matching regular objects in deterministic UTF-8
// lexical order across paginated ListObjectsV2 responses.
func (b *S3Backend) WalkStream(ctx context.Context, prefix string, fn func(FileEntry) error) error {
	return b.WalkStreamFiltered(ctx, prefix, WalkOptions{}, fn)
}

// WalkStreamFiltered streams regular objects in deterministic UTF-8 lexical
// order, skipping any object whose basename fails opts.NameFilter or whose
// directory segments fail opts.DirFilter.
func (b *S3Backend) WalkStreamFiltered(ctx context.Context, prefix string, opts WalkOptions, fn func(FileEntry) error) error {
	if fn == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return err
	}
	cleanPrefix, err := cleanWalkPrefix(prefix)
	if err != nil {
		return err
	}

	input := &s3.ListObjectsV2Input{
		Bucket:       aws.String(b.bucket),
		EncodingType: types.EncodingTypeUrl,
		MaxKeys:      aws.Int32(defaultS3ListMaxKeys),
	}
	if lp := b.listPrefix(cleanPrefix); lp != "" {
		input.Prefix = aws.String(lp)
	}

	paginator := s3.NewListObjectsV2Paginator(b.client, input)
	for paginator.HasMorePages() {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return mapS3StorageError("ListObjectsV2", cleanPrefix, err)
		}
		urlEncoded := page.EncodingType == types.EncodingTypeUrl
		for _, item := range page.Contents {
			entry, ok, decErr := b.decodeListItem(item, urlEncoded, cleanPrefix)
			if decErr != nil {
				return decErr
			}
			if !ok || !matchesWalkFilters(entry.RelPath, opts) {
				continue
			}
			if err := fn(entry); err != nil {
				return err
			}
		}
	}
	return nil
}

func matchesWalkFilters(relPath string, opts WalkOptions) bool {
	if opts.NameFilter == nil && opts.DirFilter == nil {
		return true
	}
	slash := strings.LastIndexByte(relPath, '/')
	if opts.NameFilter != nil {
		base := relPath
		if slash >= 0 {
			base = relPath[slash+1:]
		}
		if !opts.NameFilter(base) {
			return false
		}
	}
	if opts.DirFilter != nil && slash > 0 {
		for seg := range strings.SplitSeq(relPath[:slash], "/") {
			if !opts.DirFilter(seg) {
				return false
			}
		}
	}
	return true
}

// ReadDir lists immediate non-directory objects under relDir ("" or "." for the
// storage root) using a single delimiter-bounded "/" ListObjectsV2 prefix query.
func (b *S3Backend) ReadDir(ctx context.Context, relDir string) ([]FileEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanDir, err := cleanDirArg(relDir)
	if err != nil {
		return nil, err
	}

	dirPrefix := b.listPrefix(cleanDir)
	if dirPrefix != "" && !strings.HasSuffix(dirPrefix, "/") {
		dirPrefix += "/"
	}

	input := &s3.ListObjectsV2Input{
		Bucket:       aws.String(b.bucket),
		Delimiter:    aws.String("/"),
		EncodingType: types.EncodingTypeUrl,
		MaxKeys:      aws.Int32(defaultS3ListMaxKeys),
	}
	if dirPrefix != "" {
		input.Prefix = aws.String(dirPrefix)
	}

	var entries []FileEntry
	paginator := s3.NewListObjectsV2Paginator(b.client, input)
	for paginator.HasMorePages() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, mapS3StorageError("ListObjectsV2", cleanDir, err)
		}
		urlEncoded := page.EncodingType == types.EncodingTypeUrl
		for _, item := range page.Contents {
			entry, ok, decErr := b.decodeListItem(item, urlEncoded, cleanDir)
			if decErr != nil {
				return nil, decErr
			}
			if !ok || !isImmediateChild(entry.RelPath, cleanDir) {
				continue
			}
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

func (b *S3Backend) decodeListItem(item types.Object, urlEncoded bool, cleanPrefix string) (FileEntry, bool, error) {
	objKey := aws.ToString(item.Key)
	if urlEncoded {
		decoded, err := url.QueryUnescape(objKey)
		if err != nil {
			return FileEntry{}, false, fmt.Errorf("storage/s3: decode ListObjectsV2 key %q: %w", objKey, err)
		}
		objKey = decoded
	}
	rel, ok := b.stripPrefix(objKey)
	if !ok || strings.HasSuffix(rel, "/") {
		return FileEntry{}, false, nil
	}
	cleanRel, err := CleanRelPath(rel)
	if err != nil {
		return FileEntry{}, false, nil
	}
	if !matchesPrefix(cleanRel, cleanPrefix) {
		return FileEntry{}, false, nil
	}
	var mtimeNS int64
	if item.LastModified != nil {
		mtimeNS = item.LastModified.UTC().UnixNano()
	}
	return FileEntry{
		RelPath: cleanRel,
		Size:    max(aws.ToInt64(item.Size), 0),
		MtimeNS: mtimeNS,
		ETag:    strings.Trim(aws.ToString(item.ETag), `"`),
	}, true, nil
}

// Stat returns object metadata via S3 HeadObject.
func (b *S3Backend) Stat(ctx context.Context, relPath string) (FileEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return FileEntry{}, err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return FileEntry{}, err
	}
	key := b.objectKey(clean)
	out, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return FileEntry{}, mapS3StorageError("HeadObject", clean, err)
	}
	var mtimeNS int64
	if out.LastModified != nil {
		mtimeNS = out.LastModified.UTC().UnixNano()
	}
	return FileEntry{
		RelPath: clean,
		Size:    max(aws.ToInt64(out.ContentLength), 0),
		MtimeNS: mtimeNS,
		ETag:    strings.Trim(aws.ToString(out.ETag), `"`),
	}, nil
}

// OpenRange opens a bounded or open-ended byte range via S3 GetObject with an
// exact HTTP Range header.
func (b *S3Backend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return nil, err
	}
	if offset < 0 {
		return nil, fmt.Errorf("%w: negative offset %d", ErrInvalidPath, offset)
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}

	key := b.objectKey(clean)
	input := &s3.GetObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(key),
	}
	if length > 0 {
		end := offset + length - 1
		input.Range = aws.String(fmt.Sprintf("bytes=%d-%d", offset, end))
	} else if offset > 0 {
		input.Range = aws.String(fmt.Sprintf("bytes=%d-", offset))
	}

	out, err := b.client.GetObject(ctx, input)
	if err != nil {
		if isS3InvalidRangeError(err) {
			if st, statErr := b.Stat(ctx, clean); statErr == nil && offset >= st.Size {
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
		}
		return nil, mapS3StorageError("GetObject", clean, err)
	}
	if length > 0 {
		return &boundedReadCloser{
			r: io.LimitReader(out.Body, length),
			c: out.Body,
		}, nil
	}
	return out.Body, nil
}

// OpenReaderAtWithSize returns a ReaderAtCloser backed by bounded S3 Range GETs
// using a caller-known object size without issuing an extra HeadObject request.
func (b *S3Backend) OpenReaderAtWithSize(ctx context.Context, relPath string, size int64) (ReaderAtCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if size < 0 {
		return nil, fmt.Errorf("%w: negative object size %d", ErrInvalidPath, size)
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}
	return &rangeReaderAt{
		ctx:     ctx,
		backend: b,
		relPath: clean,
		size:    size,
	}, nil
}

// OpenReaderAt returns a ReaderAtCloser backed by bounded S3 Range GETs along
// with the object size, reusing KnownSizeFromContext when provided to avoid an
// extra HeadObject round-trip.
func (b *S3Backend) OpenReaderAt(ctx context.Context, relPath string) (ReaderAtCloser, int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if size, ok := KnownSizeFromContext(ctx); ok {
		ra, err := b.OpenReaderAtWithSize(ctx, relPath, size)
		if err != nil {
			return nil, 0, err
		}
		return ra, size, nil
	}
	if err := CheckOriginContext(ctx); err != nil {
		return nil, 0, err
	}
	st, err := b.Stat(ctx, relPath)
	if err != nil {
		return nil, 0, err
	}
	return &rangeReaderAt{
		ctx:     ctx,
		backend: b,
		relPath: st.RelPath,
		size:    st.Size,
	}, st.Size, nil
}

// PresignGetURL generates an AWS SigV4 query-string presigned GET URL for
// relPath valid for expiry (clamped to [1s, 7d]), validating the endpoint and
// resulting URL against the backend's netguard SSRF policy.
func (b *S3Backend) PresignGetURL(ctx context.Context, relPath string, expiry time.Duration) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return "", err
	}
	if b.endpoint != "" {
		if err := netguard.ValidateURL(b.endpoint, b.ngOpts); err != nil {
			return "", fmt.Errorf("storage/s3: presign endpoint blocked: %w", err)
		}
	}
	ttl := expiry
	if ttl < minS3PresignExpiry {
		ttl = minS3PresignExpiry
	} else if ttl > maxS3PresignExpiry {
		ttl = maxS3PresignExpiry
	}
	key := b.objectKey(clean)
	req, err := b.presigner.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(key),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", mapS3StorageError("PresignGetObject", clean, err)
	}
	if err := netguard.ValidateURL(req.URL, b.ngOpts); err != nil {
		return "", fmt.Errorf("storage/s3: presigned URL blocked: %w", err)
	}
	return req.URL, nil
}

// Close releases idle HTTP connections owned by the S3Backend.
func (b *S3Backend) Close() error {
	b.closeOnce.Do(func() {
		if b.ownsHTTP && b.httpClient != nil {
			b.httpClient.CloseIdleConnections()
		}
	})
	return nil
}

type boundedReadCloser struct {
	r io.Reader
	c io.Closer
}

func (l *boundedReadCloser) Read(p []byte) (int, error) {
	return l.r.Read(p)
}

func (l *boundedReadCloser) Close() error {
	return l.c.Close()
}

type rangeReaderAt struct {
	ctx     context.Context
	backend Backend
	relPath string
	size    int64
}

func (r *rangeReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrInvalidPath, off)
	}
	if off >= r.size {
		return 0, io.EOF
	}
	want := int64(len(p))
	if off+want > r.size {
		want = r.size - off
	}
	rc, err := r.backend.OpenRange(r.ctx, r.relPath, off, want)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rc.Close() }()

	n, readErr := io.ReadFull(rc, p[:want])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return n, readErr
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *rangeReaderAt) Close() error {
	return nil
}

func isS3InvalidRangeError(err error) bool {
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusRequestedRangeNotSatisfiable {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		return code == "InvalidRange" || code == "416"
	}
	return false
}

func mapS3StorageError(op, relPath string, err error) error {
	if err == nil {
		return nil
	}
	var noSuchKey *types.NoSuchKey
	if errors.As(err, &noSuchKey) {
		return fmt.Errorf("%w: s3 %s %q", ErrNotFound, op, relPath)
	}
	var notFound *types.NotFound
	if errors.As(err, &notFound) {
		return fmt.Errorf("%w: s3 %s %q", ErrNotFound, op, relPath)
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound {
		return fmt.Errorf("%w: s3 %s %q", ErrNotFound, op, relPath)
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return fmt.Errorf("%w: s3 %s %q", ErrNotFound, op, relPath)
		}
	}
	return fmt.Errorf("storage/s3: %s %q: %w", op, relPath, err)
}
