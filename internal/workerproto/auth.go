package workerproto

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// HeaderSignature carries the hex-encoded HMAC-SHA256 request signature.
	HeaderSignature = "X-Goby-Worker-Signature"
	// HeaderTimestamp carries the Unix timestamp (seconds) bound into the signature.
	HeaderTimestamp = "X-Goby-Worker-Timestamp"
	// HeaderWorkerID carries the worker identifier bound into the signature.
	HeaderWorkerID = "X-Goby-Worker-Id"

	// MinSecretBytes is the minimum required length for the shared HMAC secret.
	MinSecretBytes = 32
	// MaxClockSkew is the maximum allowed difference between a signed request
	// timestamp and the verifier's clock (±30 seconds).
	MaxClockSkew = 30 * time.Second

	maxMethodLength = 32
)

var (
	// ErrInvalidSecret is returned when a Signer is initialized with a secret
	// shorter than MinSecretBytes or used with a nil/uninitialized Signer.
	ErrInvalidSecret = errors.New("workerproto: shared secret must be at least 32 bytes")
	// ErrMissingAuthHeader is returned when a required authentication header is
	// absent or duplicated.
	ErrMissingAuthHeader = errors.New("workerproto: missing or duplicate auth header")
	// ErrTimestampOutOfWindow is returned when a request timestamp is malformed
	// or falls outside the ±MaxClockSkew replay window.
	ErrTimestampOutOfWindow = errors.New("workerproto: request timestamp outside allowed window")
	// ErrInvalidSignature is returned when the HMAC-SHA256 signature does not match.
	ErrInvalidSignature = errors.New("workerproto: invalid request signature")
)

// Signer performs mutual HMAC-SHA256 signing and verification for worker
// protocol HTTP requests.
type Signer struct {
	secret []byte
}

// NewSigner creates a Signer backed by an independent copy of secret.
// Secrets shorter than MinSecretBytes (32 bytes) are rejected.
func NewSigner(secret []byte) (*Signer, error) {
	if len(secret) < MinSecretBytes {
		return nil, ErrInvalidSecret
	}
	copied := make([]byte, len(secret))
	copy(copied, secret)
	return &Signer{secret: copied}, nil
}

// SignHeaders produces authenticated HTTP headers for a request with the given
// HTTP method, request path, body payload, workerID, and timestamp.
//
// The canonical MAC input is:
//
//	method + "\n" + path + "\n" + timestamp + "\n" + workerID + "\n" + hex(SHA256(body))
func (s *Signer) SignHeaders(method, path string, body []byte, workerID string, now time.Time) (http.Header, error) {
	if s == nil || len(s.secret) < MinSecretBytes {
		return nil, ErrInvalidSecret
	}
	if err := validateAuthInputs(method, path, workerID); err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tsStr := strconv.FormatInt(now.UTC().Unix(), 10)
	sig := s.computeMAC(method, path, tsStr, workerID, body)

	h := make(http.Header, 3)
	h.Set(HeaderSignature, hex.EncodeToString(sig))
	h.Set(HeaderTimestamp, tsStr)
	h.Set(HeaderWorkerID, workerID)
	return h, nil
}

// VerifyRequest authenticates an incoming request's headers against method,
// path, body, and now. It enforces the ±MaxClockSkew replay window and
// constant-time HMAC-SHA256 verification via hmac.Equal.
func (s *Signer) VerifyRequest(method, path string, headers http.Header, body []byte, now time.Time) (string, error) {
	if s == nil || len(s.secret) < MinSecretBytes {
		return "", ErrInvalidSecret
	}
	if headers == nil {
		return "", ErrMissingAuthHeader
	}
	if err := validateMethodAndPath(method, path); err != nil {
		return "", err
	}

	sigHex, err := singleHeaderValue(headers, HeaderSignature)
	if err != nil {
		return "", err
	}
	tsRaw, err := singleHeaderValue(headers, HeaderTimestamp)
	if err != nil {
		return "", err
	}
	workerID, err := singleHeaderValue(headers, HeaderWorkerID)
	if err != nil {
		return "", err
	}
	if err := validateIdentifier("worker_id", workerID); err != nil {
		return "", err
	}

	ts, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil || strconv.FormatInt(ts, 10) != tsRaw {
		return "", fmt.Errorf("%w: malformed timestamp", ErrTimestampOutOfWindow)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	skew := now.UTC().Sub(time.Unix(ts, 0).UTC())
	if skew < -MaxClockSkew || skew > MaxClockSkew {
		return "", ErrTimestampOutOfWindow
	}

	if len(sigHex) != sha256.Size*2 {
		return "", ErrInvalidSignature
	}
	gotSig, err := hex.DecodeString(sigHex)
	if err != nil || len(gotSig) != sha256.Size {
		return "", ErrInvalidSignature
	}

	expectedSig := s.computeMAC(method, path, tsRaw, workerID, body)
	if !hmac.Equal(gotSig, expectedSig) {
		return "", ErrInvalidSignature
	}
	return workerID, nil
}

func (s *Signer) computeMAC(method, path, timestamp, workerID string, body []byte) []byte {
	bodySum := sha256.Sum256(body)
	bodySHA256 := hex.EncodeToString(bodySum[:])

	mac := hmac.New(sha256.New, s.secret)
	_, _ = mac.Write([]byte(method))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(path))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(timestamp))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(workerID))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(bodySHA256))
	return mac.Sum(nil)
}

func singleHeaderValue(h http.Header, key string) (string, error) {
	vals := h.Values(key)
	if len(vals) != 1 {
		return "", fmt.Errorf("%w: %s", ErrMissingAuthHeader, key)
	}
	v := vals[0]
	if v == "" {
		return "", fmt.Errorf("%w: %s is empty", ErrMissingAuthHeader, key)
	}
	return v, nil
}

func validateAuthInputs(method, path, workerID string) error {
	if err := validateMethodAndPath(method, path); err != nil {
		return err
	}
	return validateIdentifier("worker_id", workerID)
}

func validateMethodAndPath(method, path string) error {
	if method == "" || len(method) > maxMethodLength {
		return fmt.Errorf("%w: invalid HTTP method", ErrInvalidField)
	}
	for i := 0; i < len(method); i++ {
		c := method[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '-') {
			return fmt.Errorf("%w: invalid HTTP method character %q", ErrInvalidField, c)
		}
	}
	if !strings.HasPrefix(path, "/") || len(path) > MaxURLLength || hasControlOrSpace(path) {
		return fmt.Errorf("%w: invalid request path", ErrInvalidField)
	}
	return nil
}
