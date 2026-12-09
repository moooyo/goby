package s3client

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultRegion          = "us-east-1"
	unsignedPayloadHash    = "UNSIGNED-PAYLOAD"
	emptyPayloadSHA256Hex  = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	maxErrorBodyReadBytes  = 4096
	defaultHTTPTimeout     = 30 * time.Second
	defaultListMaxKeys     = 1000
)

var (
	// ErrNotFound is returned when the requested S3 object or bucket key does not exist.
	ErrNotFound = errors.New("s3client: object not found")
	// ErrInvalidConfig is returned when mandatory S3 client configuration is missing.
	ErrInvalidConfig = errors.New("s3client: invalid configuration")
)

// Config configures a pure-stdlib AWS Signature Version 4 S3/MinIO client.
type Config struct {
	Endpoint        string // e.g. "http://minio:9000" or "https://s3.us-east-1.amazonaws.com"
	Region          string // defaults to "us-east-1"
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string // optional STS session token
	UsePathStyle    bool   // true for MinIO/Garage/R2 custom endpoints; auto-enabled for non-amazonaws endpoints
	HTTPClient      *http.Client
	Now             func() time.Time
}

// ObjectInfo describes metadata for a single S3 object returned by HeadObject or ListObjectsV2.
type ObjectInfo struct {
	Key          string
	Size         int64
	LastModified time.Time
	ETag         string
}

// Client is a minimal, zero-dependency AWS SigV4 HTTP client supporting S3,
// MinIO, Garage, R2, and Ceph RGW over stdlib net/http.
type Client struct {
	endpoint        *url.URL
	region          string
	bucket          string
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
	usePathStyle    bool
	httpClient      *http.Client
	now             func() time.Time
}

// New validates cfg and constructs a ready-to-use Client.
func New(cfg Config) (*Client, error) {
	rawEP := strings.TrimSpace(cfg.Endpoint)
	if rawEP == "" {
		return nil, fmt.Errorf("%w: endpoint is required", ErrInvalidConfig)
	}
	u, err := url.Parse(rawEP)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid endpoint %q", ErrInvalidConfig, rawEP)
	}
	bucket := strings.Trim(strings.TrimSpace(cfg.Bucket), "/")
	if bucket == "" {
		return nil, fmt.Errorf("%w: bucket is required", ErrInvalidConfig)
	}
	if strings.TrimSpace(cfg.AccessKeyID) == "" || strings.TrimSpace(cfg.SecretAccessKey) == "" {
		return nil, fmt.Errorf("%w: access_key_id and secret_access_key are required", ErrInvalidConfig)
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = defaultRegion
	}
	usePathStyle := cfg.UsePathStyle
	if !usePathStyle && !strings.HasSuffix(strings.ToLower(u.Hostname()), ".amazonaws.com") {
		usePathStyle = true
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Client{
		endpoint:        u,
		region:          region,
		bucket:          bucket,
		accessKeyID:     strings.TrimSpace(cfg.AccessKeyID),
		secretAccessKey: strings.TrimSpace(cfg.SecretAccessKey),
		sessionToken:    strings.TrimSpace(cfg.SessionToken),
		usePathStyle:    usePathStyle,
		httpClient:      hc,
		now:             nowFn,
	}, nil
}

// PutObject uploads body to key. If payloadSHA256Hex is empty, UNSIGNED-PAYLOAD is
// used when contentLength >= 0; passing the precomputed SHA-256 hex enables full
// SigV4 payload integrity verification.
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
	if payloadSHA256Hex == "" {
		if body == nil || contentLength == 0 {
			payloadSHA256Hex = emptyPayloadSHA256Hex
		} else {
			payloadSHA256Hex = unsignedPayloadHash
		}
	}
	reqURL, host := c.objectURL(key, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, reqURL, body)
	if err != nil {
		return err
	}
	req.Host = host
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", contentType)
	c.signRequest(req, payloadSHA256Hex)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil
	}
	return mapHTTPError("PutObject", key, resp)
}

// GetObject opens key for streaming reads and returns its reader and content length.
func (c *Client) GetObject(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	key = strings.TrimLeft(key, "/")
	if key == "" {
		return nil, 0, ErrNotFound
	}
	reqURL, host := c.objectURL(key, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Host = host
	c.signRequest(req, emptyPayloadSHA256Hex)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
		return resp.Body, resp.ContentLength, nil
	}
	defer func() { _ = resp.Body.Close() }()
	return nil, 0, mapHTTPError("GetObject", key, resp)
}

// HeadObject returns metadata for key without transferring its payload.
func (c *Client) HeadObject(ctx context.Context, key string) (ObjectInfo, error) {
	key = strings.TrimLeft(key, "/")
	if key == "" {
		return ObjectInfo{}, ErrNotFound
	}
	reqURL, host := c.objectURL(key, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, reqURL, nil)
	if err != nil {
		return ObjectInfo{}, err
	}
	req.Host = host
	c.signRequest(req, emptyPayloadSHA256Hex)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ObjectInfo{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		return ObjectInfo{}, mapHTTPError("HeadObject", key, resp)
	}
	var modTime time.Time
	if lm := strings.TrimSpace(resp.Header.Get("Last-Modified")); lm != "" {
		if t, parseErr := http.ParseTime(lm); parseErr == nil {
			modTime = t.UTC()
		} else if t, parseErr := time.Parse(time.RFC3339Nano, lm); parseErr == nil {
			modTime = t.UTC()
		}
	}
	size := resp.ContentLength
	if size < 0 {
		if cl := strings.TrimSpace(resp.Header.Get("Content-Length")); cl != "" {
			if parsed, parseErr := strconv.ParseInt(cl, 10, 64); parseErr == nil {
				size = parsed
			}
		}
	}
	return ObjectInfo{
		Key:          key,
		Size:         max(size, 0),
		LastModified: modTime,
		ETag:         strings.Trim(resp.Header.Get("ETag"), `"`),
	}, nil
}

// DeleteObject removes key. S3 treats deleting a missing key as idempotent success.
func (c *Client) DeleteObject(ctx context.Context, key string) error {
	key = strings.TrimLeft(key, "/")
	if key == "" {
		return nil
	}
	reqURL, host := c.objectURL(key, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return err
	}
	req.Host = host
	c.signRequest(req, emptyPayloadSHA256Hex)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return mapHTTPError("DeleteObject", key, resp)
}

type listBucketResultXML struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
	} `xml:"Contents"`
}

// ListObjectsV2 streams all objects under prefix using paginated S3 ListObjectsV2 calls.
func (c *Client) ListObjectsV2(ctx context.Context, prefix string, fn func(ObjectInfo) error) error {
	if fn == nil {
		return nil
	}
	token := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("max-keys", strconv.Itoa(defaultListMaxKeys))
		if prefix != "" {
			q.Set("prefix", strings.TrimLeft(prefix, "/"))
		}
		if token != "" {
			q.Set("continuation-token", token)
		}

		reqURL, host := c.objectURL("", q)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return err
		}
		req.Host = host
		c.signRequest(req, emptyPayloadSHA256Hex)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			resp.Body = io.NopCloser(bytes.NewReader(raw))
			return mapHTTPError("ListObjectsV2", prefix, resp)
		}
		if readErr != nil {
			return readErr
		}

		var page listBucketResultXML
		if err := xml.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("s3client: decode ListObjectsV2 XML: %w", err)
		}
		for _, item := range page.Contents {
			var modTime time.Time
			if item.LastModified != "" {
				if t, parseErr := time.Parse(time.RFC3339Nano, item.LastModified); parseErr == nil {
					modTime = t.UTC()
				}
			}
			if err := fn(ObjectInfo{
				Key:          item.Key,
				Size:         item.Size,
				LastModified: modTime,
				ETag:         strings.Trim(item.ETag, `"`),
			}); err != nil {
				return err
			}
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return nil
		}
		token = page.NextContinuationToken
	}
}

func (c *Client) objectURL(key string, query url.Values) (string, string) {
	basePath := strings.TrimRight(c.endpoint.Path, "/")
	var host, reqPath string
	if c.usePathStyle {
		host = c.endpoint.Host
		if key == "" {
			reqPath = basePath + "/" + awsURIEncode(c.bucket, true)
		} else {
			reqPath = basePath + "/" + awsURIEncode(c.bucket, true) + "/" + awsURIEncode(key, false)
		}
	} else {
		host = c.bucket + "." + c.endpoint.Host
		if key == "" {
			reqPath = basePath + "/"
		} else {
			reqPath = basePath + "/" + awsURIEncode(key, false)
		}
	}
	u := c.endpoint.Scheme + "://" + host + reqPath
	if len(query) > 0 {
		u += "?" + canonicalQueryString(query)
	}
	return u, host
}

// signRequest applies AWS Signature Version 4 headers to req.
func (c *Client) signRequest(req *http.Request, payloadHash string) {
	now := c.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if c.sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", c.sessionToken)
	}

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}

	signedHeaderMap := map[string]string{
		"host":                 strings.TrimSpace(host),
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if ct := strings.TrimSpace(req.Header.Get("Content-Type")); ct != "" {
		signedHeaderMap["content-type"] = ct
	}
	if rng := strings.TrimSpace(req.Header.Get("Range")); rng != "" {
		signedHeaderMap["range"] = rng
	}
	if c.sessionToken != "" {
		signedHeaderMap["x-amz-security-token"] = c.sessionToken
	}

	keys := make([]string, 0, len(signedHeaderMap))
	for k := range signedHeaderMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var canonHeaders strings.Builder
	for _, k := range keys {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(signedHeaderMap[k])
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(keys, ";")

	canonURI := req.URL.EscapedPath()
	if canonURI == "" {
		canonURI = "/"
	}
	canonQuery := canonicalQueryString(req.URL.Query())

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonURI,
		canonQuery,
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	crHash := sha256.Sum256([]byte(canonicalRequest))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, c.region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(crHash[:]),
	}, "\n")

	signingKey := deriveSigningKey(c.secretAccessKey, dateStamp, c.region, "s3")
	sig := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))

	auth := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.accessKeyID, scope, signedHeaders, sig)
	req.Header.Set("Authorization", auth)
}

func deriveSigningKey(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	return hmacSHA256(kService, "aws4_request")
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func canonicalQueryString(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	type kv struct{ k, v string }
	pairs := make([]kv, 0, len(q))
	for k, vals := range q {
		ek := awsURIEncode(k, true)
		if len(vals) == 0 {
			pairs = append(pairs, kv{k: ek, v: ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, kv{k: ek, v: awsURIEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

// awsURIEncode implements RFC 3986 percent-encoding required by AWS SigV4.
func awsURIEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	const hexChars = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		isUnreserved := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~'
		if isUnreserved || (!encodeSlash && c == '/') {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexChars[c>>4])
			b.WriteByte(hexChars[c&0x0F])
		}
	}
	return b.String()
}

func mapHTTPError(op, key string, resp *http.Response) error {
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %s %q", ErrNotFound, op, key)
	}
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyReadBytes))
	msg := strings.TrimSpace(string(snippet))
	if msg != "" {
		return fmt.Errorf("s3client: %s %q HTTP %d: %s", op, key, resp.StatusCode, msg)
	}
	return fmt.Errorf("s3client: %s %q HTTP %d", op, key, resp.StatusCode)
}
