package s3client

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const (
	defaultRegion                = "us-east-1"
	defaultDialTimeout           = 10 * time.Second
	defaultTLSHandshakeTimeout   = 10 * time.Second
	defaultResponseHeaderTimeout = 30 * time.Second
	defaultIdleConnTimeout       = 90 * time.Second
	defaultMaxRetries            = 3
	defaultRetryBaseDelay        = 100 * time.Millisecond
	maxRetryDelay                = 5 * time.Second
	defaultListMaxKeys           = 1000
	maxDeleteObjectsBatch        = 1000
)

var (
	// ErrNotFound is returned when the requested S3 object or bucket key does not exist.
	ErrNotFound = errors.New("s3client: object not found")
	// ErrPreconditionFailed is returned when a conditional S3 operation (such as
	// DeleteObject with If-Match) fails with HTTP 412 Precondition Failed.
	ErrPreconditionFailed = errors.New("s3client: precondition failed")
	// ErrInvalidConfig is returned when mandatory S3 client configuration is missing.
	ErrInvalidConfig = errors.New("s3client: invalid configuration")
)

// Config configures an S3/MinIO client backed by aws-sdk-go-v2.
type Config struct {
	Endpoint         string        // e.g. "http://minio:9000" or "https://s3.us-east-1.amazonaws.com"
	Region           string        // defaults to "us-east-1"
	Bucket           string
	AccessKeyID      string        // optional; when both AccessKeyID and SecretAccessKey are omitted, default AWS credential chain (IAM/STS) is used
	SecretAccessKey  string
	SessionToken     string        // optional STS session token (signed via X-Amz-Security-Token)
	UsePathStyle     bool          // explicitly force path-style addressing
	VirtualHostStyle bool          // explicitly force virtual-hosted-style addressing (including non-amazonaws.com endpoints)
	Timeout          time.Duration // transport ResponseHeaderTimeout (defaults to 30s); streaming reads governed strictly by ctx
	MaxRetries       int           // retries on transient 429/5xx/network errors (defaults to 3; <0 disables retries)
	RetryBaseDelay   time.Duration // initial exponential backoff delay (defaults to 100ms)
	HTTPClient       *http.Client
	Now              func() time.Time
}

// ObjectInfo describes metadata for a single S3 object returned by HeadObject or ListObjectsV2.
type ObjectInfo struct {
	Key          string
	Size         int64
	LastModified time.Time
	ETag         string
}

// Client wraps the official AWS SDK v2 S3 client and transfer manager
// for S3, MinIO, Garage, R2, and Ceph RGW.
type Client struct {
	bucket       string
	usePathStyle bool
	httpClient   *http.Client
	s3Client     *s3.Client
	transfer     *transfermanager.Client
}

// New validates cfg and constructs a ready-to-use Client backed by aws-sdk-go-v2.
func New(cfg Config) (*Client, error) {
	rawEP := strings.TrimSpace(cfg.Endpoint)
	var parsedEP *url.URL
	if rawEP != "" {
		u, err := url.Parse(rawEP)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("%w: invalid endpoint %q", ErrInvalidConfig, rawEP)
		}
		parsedEP = u
	}

	bucket := strings.Trim(strings.TrimSpace(cfg.Bucket), "/")
	if bucket == "" {
		return nil, fmt.Errorf("%w: bucket is required", ErrInvalidConfig)
	}

	ak := strings.TrimSpace(cfg.AccessKeyID)
	sk := strings.TrimSpace(cfg.SecretAccessKey)
	tok := strings.TrimSpace(cfg.SessionToken)
	if (ak == "") != (sk == "") {
		return nil, fmt.Errorf("%w: access_key_id and secret_access_key must both be set or both omitted", ErrInvalidConfig)
	}
	if cfg.UsePathStyle && cfg.VirtualHostStyle {
		return nil, fmt.Errorf("%w: UsePathStyle and VirtualHostStyle are mutually exclusive", ErrInvalidConfig)
	}

	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = defaultRegion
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
		maxRetries = defaultMaxRetries
	} else if maxRetries < 0 {
		maxRetries = 0
	}
	retryBase := cfg.RetryBaseDelay
	if retryBase <= 0 {
		retryBase = defaultRetryBaseDelay
	}

	hc := cfg.HTTPClient
	if hc == nil {
		headerTimeout := cfg.Timeout
		if headerTimeout <= 0 {
			headerTimeout = defaultResponseHeaderTimeout
		}
		transport := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   defaultDialTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       defaultIdleConnTimeout,
			TLSHandshakeTimeout:   defaultTLSHandshakeTimeout,
			ResponseHeaderTimeout: headerTimeout,
			ExpectContinueTimeout: 1 * time.Second,
		}
		hc = &http.Client{
			Timeout:   0, // streaming GetObject bodies governed strictly by caller ctx
			Transport: transport,
		}
	}

	retryer := retry.NewStandard(func(o *retry.StandardOptions) {
		o.MaxAttempts = 1 + maxRetries
		o.MaxBackoff = maxRetryDelay
		o.Backoff = jitterBackoff{base: retryBase, max: maxRetryDelay}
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

	var s3Client *s3.Client
	if ak != "" && sk != "" {
		s3Client = s3.New(s3.Options{}, applyOpts)
	} else {
		awsCfg, err := awsconfig.LoadDefaultConfig(
			context.Background(),
			awsconfig.WithRegion(region),
			awsconfig.WithHTTPClient(hc),
		)
		if err != nil {
			return nil, fmt.Errorf("s3client: load default AWS config: %w", err)
		}
		s3Client = s3.NewFromConfig(awsCfg, applyOpts)
	}

	transfer := transfermanager.New(s3Client, func(o *transfermanager.Options) {
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})

	return &Client{
		bucket:       bucket,
		usePathStyle: usePathStyle,
		httpClient:   hc,
		s3Client:     s3Client,
		transfer:     transfer,
	}, nil
}

// PutObject uploads body to key using the AWS SDK v2 transfer manager,
// supporting both single-part uploads and automatic >5 GiB multipart uploads
// for seekable and non-seekable readers alike.
func (c *Client) PutObject(
	ctx context.Context,
	key string,
	body io.Reader,
	contentLength int64,
	contentType string,
	payloadSHA256Hex string,
) error {
	key = strings.TrimLeft(key, "/")
	if key == "" {
		return fmt.Errorf("%w: empty object key", ErrInvalidConfig)
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if body == nil {
		body = bytes.NewReader(nil)
	}

	input := &transfermanager.UploadObjectInput{
		Bucket:      aws.String(c.bucket),
		Key:         aws.String(key),
		Body:        body,
		ContentType: aws.String(contentType),
	}
	if contentLength > 0 {
		input.ContentLength = aws.Int64(contentLength)
	}
	if _, err := c.transfer.UploadObject(ctx, input); err != nil {
		return mapS3Error("PutObject", key, err)
	}
	return nil
}

// GetObject opens key for streaming reads and returns its reader and content length.
func (c *Client) GetObject(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	key = strings.TrimLeft(key, "/")
	if key == "" {
		return nil, 0, ErrNotFound
	}
	out, err := c.s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, 0, mapS3Error("GetObject", key, err)
	}
	size := int64(-1)
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	return out.Body, size, nil
}

// GetObjectRange opens a byte range of key for streaming reads. If end < 0, the
// range extends from start to the end of the object.
func (c *Client) GetObjectRange(ctx context.Context, key string, start, end int64) (io.ReadCloser, int64, error) {
	key = strings.TrimLeft(key, "/")
	if key == "" {
		return nil, 0, ErrNotFound
	}
	if start < 0 || (end >= 0 && end < start) {
		return nil, 0, fmt.Errorf("%w: invalid byte range [%d, %d]", ErrInvalidConfig, start, end)
	}
	var rangeHeader string
	if end >= 0 {
		rangeHeader = fmt.Sprintf("bytes=%d-%d", start, end)
	} else {
		rangeHeader = fmt.Sprintf("bytes=%d-", start)
	}
	out, err := c.s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(key),
		Range:  aws.String(rangeHeader),
	})
	if err != nil {
		return nil, 0, mapS3Error("GetObjectRange", key, err)
	}
	size := int64(-1)
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	return out.Body, size, nil
}

// HeadObject returns metadata for key without transferring its payload.
func (c *Client) HeadObject(ctx context.Context, key string) (ObjectInfo, error) {
	key = strings.TrimLeft(key, "/")
	if key == "" {
		return ObjectInfo{}, ErrNotFound
	}
	out, err := c.s3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return ObjectInfo{}, mapS3Error("HeadObject", key, err)
	}
	var modTime time.Time
	if out.LastModified != nil {
		modTime = out.LastModified.UTC()
	}
	return ObjectInfo{
		Key:          key,
		Size:         max(aws.ToInt64(out.ContentLength), 0),
		LastModified: modTime,
		ETag:         strings.Trim(aws.ToString(out.ETag), `"`),
	}, nil
}

// DeleteObject removes key. S3 treats deleting a missing key as idempotent success.
func (c *Client) DeleteObject(ctx context.Context, key string) error {
	return c.DeleteObjectIfMatch(ctx, key, "")
}

// DeleteObjectIfMatch removes key conditionally when etag is non-empty using
// S3's If-Match precondition. Returns ErrPreconditionFailed on HTTP 412 when
// another writer concurrently modified or refreshed the object, and nil on 404.
func (c *Client) DeleteObjectIfMatch(ctx context.Context, key, etag string) error {
	key = strings.TrimLeft(key, "/")
	if key == "" {
		return nil
	}
	input := &s3.DeleteObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(key),
	}
	if trimmedETag := strings.TrimSpace(etag); trimmedETag != "" {
		if !strings.HasPrefix(trimmedETag, `"`) {
			trimmedETag = `"` + trimmedETag + `"`
		}
		input.IfMatch = aws.String(trimmedETag)
	}
	_, err := c.s3Client.DeleteObject(ctx, input)
	if err != nil {
		mapped := mapS3Error("DeleteObject", key, err)
		if errors.Is(mapped, ErrNotFound) {
			return nil
		}
		return mapped
	}
	return nil
}

// DeleteObjects removes keys in batches of up to 1,000 using the S3 multi-object
// POST ?delete endpoint with Content-MD5 integrity verification.
func (c *Client) DeleteObjects(ctx context.Context, keys []string) error {
	clean := make([]string, 0, len(keys))
	for _, k := range keys {
		if trimmed := strings.TrimLeft(k, "/"); trimmed != "" {
			clean = append(clean, trimmed)
		}
	}
	if len(clean) == 0 {
		return nil
	}

	for start := 0; start < len(clean); start += maxDeleteObjectsBatch {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+maxDeleteObjectsBatch, len(clean))
		batch := clean[start:end]

		objs := make([]types.ObjectIdentifier, len(batch))
		for i, k := range batch {
			objs[i] = types.ObjectIdentifier{Key: aws.String(k)}
		}

		out, err := c.s3Client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(c.bucket),
			Delete: &types.Delete{
				Objects: objs,
				Quiet:   aws.Bool(true),
			},
		}, func(o *s3.Options) {
			o.APIOptions = append(o.APIOptions, addContentMD5Middleware)
		})
		if err != nil {
			return mapS3Error("DeleteObjects", "", err)
		}
		for _, itemErr := range out.Errors {
			code := aws.ToString(itemErr.Code)
			if strings.EqualFold(code, "NoSuchKey") {
				continue
			}
			return fmt.Errorf("s3client: DeleteObjects failed for %q (%s): %s",
				aws.ToString(itemErr.Key), code, aws.ToString(itemErr.Message))
		}
	}
	return nil
}

// ListObjectsV2 streams all objects under prefix using paginated S3 ListObjectsV2 calls
// with encoding-type=url for safe handling of XML-unsafe key characters.
func (c *Client) ListObjectsV2(ctx context.Context, prefix string, fn func(ObjectInfo) error) error {
	if fn == nil {
		return nil
	}
	input := &s3.ListObjectsV2Input{
		Bucket:       aws.String(c.bucket),
		EncodingType: types.EncodingTypeUrl,
		MaxKeys:      aws.Int32(defaultListMaxKeys),
	}
	if prefix != "" {
		input.Prefix = aws.String(strings.TrimLeft(prefix, "/"))
	}

	paginator := s3.NewListObjectsV2Paginator(c.s3Client, input)
	for paginator.HasMorePages() {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return mapS3Error("ListObjectsV2", prefix, err)
		}
		urlEncoded := page.EncodingType == types.EncodingTypeUrl
		for _, item := range page.Contents {
			objKey := aws.ToString(item.Key)
			if urlEncoded {
				decoded, unescapeErr := url.QueryUnescape(objKey)
				if unescapeErr != nil {
					return fmt.Errorf("s3client: decode ListObjectsV2 key %q: %w", objKey, unescapeErr)
				}
				objKey = decoded
			}
			var modTime time.Time
			if item.LastModified != nil {
				modTime = item.LastModified.UTC()
			}
			if err := fn(ObjectInfo{
				Key:          objKey,
				Size:         aws.ToInt64(item.Size),
				LastModified: modTime,
				ETag:         strings.Trim(aws.ToString(item.ETag), `"`),
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

type jitterBackoff struct {
	base time.Duration
	max  time.Duration
}

func (b jitterBackoff) BackoffDelay(attempt int, _ error) (time.Duration, error) {
	shift := max(attempt-1, 0)
	delay := b.base << shift
	if delay <= 0 || delay > b.max {
		delay = b.max
	}
	half := delay / 2
	if half <= 0 {
		return delay, nil
	}
	return half + time.Duration(rand.Int64N(int64(half)+1)), nil
}

// addContentMD5Middleware populates and signs Content-MD5 on multi-object
// DeleteObjects requests for compatibility with S3-compatible servers that
// require Content-MD5.
func addContentMD5Middleware(stack *middleware.Stack) error {
	return stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc(
		"AddContentMD5",
		func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
			if req, ok := in.Request.(*smithyhttp.Request); ok && req.Header.Get("Content-MD5") == "" {
				if stream := req.GetStream(); stream != nil {
					if seeker, ok := stream.(io.ReadSeeker); ok {
						if pos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
							h := md5.New()
							if _, copyErr := io.Copy(h, seeker); copyErr == nil {
								_, _ = seeker.Seek(pos, io.SeekStart)
								req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(h.Sum(nil)))
							}
						}
					}
				}
			}
			return next.HandleFinalize(ctx, in)
		},
	), "Signing", middleware.Before)
}

func mapS3Error(op, key string, err error) error {
	if err == nil {
		return nil
	}
	var noSuchKey *types.NoSuchKey
	if errors.As(err, &noSuchKey) {
		return fmt.Errorf("%w: %s %q", ErrNotFound, op, key)
	}
	var notFound *types.NotFound
	if errors.As(err, &notFound) {
		return fmt.Errorf("%w: %s %q", ErrNotFound, op, key)
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.HTTPStatusCode() {
		case http.StatusNotFound:
			return fmt.Errorf("%w: %s %q", ErrNotFound, op, key)
		case http.StatusPreconditionFailed:
			return fmt.Errorf("%w: %s %q", ErrPreconditionFailed, op, key)
		}
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return fmt.Errorf("%w: %s %q", ErrNotFound, op, key)
		case "PreconditionFailed", "412":
			return fmt.Errorf("%w: %s %q", ErrPreconditionFailed, op, key)
		}
	}
	return fmt.Errorf("s3client: %s %q: %w", op, key, err)
}
