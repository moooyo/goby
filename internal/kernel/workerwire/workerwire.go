package workerwire

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
)

const (
	HeaderWorkerID  = "X-Goby-Worker-Id"
	HeaderTimestamp = "X-Goby-Timestamp"
	HeaderNonce     = "X-Goby-Nonce"
	HeaderSignature = "X-Goby-Signature"

	MaxClockSkew = 30 * time.Second
	maxFrameSize = 32 << 20 // 32 MiB per CMAF segment frame
)

var (
	ErrUnauthorized   = errors.New("workerwire: unauthorized")
	ErrClockSkew      = errors.New("workerwire: timestamp outside skew window")
	ErrReplayDetected = errors.New("workerwire: nonce replay detected")
	ErrFrameTooLarge  = errors.New("workerwire: frame exceeds max size")
)

// RegisterRequest advertises a stateless goby-worker node and its real probed
// hardware capability matrix to any homogeneous goby node.
type RegisterRequest struct {
	WorkerID     string                `json:"worker_id"`
	AdvertiseURL string                `json:"advertise_url"`
	Capabilities ffmpeg.HardwareMatrix `json:"capabilities"`
	EncodeSlots  int                   `json:"encode_slots"`
	FreeSlots    int                   `json:"free_slots"`
	EWMALoad     float32               `json:"ewma_load"`
	Draining     bool                  `json:"draining"`
}

// SegmentWindow defines a single CMAF segment's presentation time range [StartMS, EndMS).
type SegmentWindow struct {
	StartMS int64 `json:"start_ms"`
	EndMS   int64 `json:"end_ms"`
}

// WindowJobHeader is JSON-encoded into the X-Goby-Job-Spec header when
// streaming a Demux-at-Edge chunk (or fallback Range URL) to a remote worker.
type WindowJobHeader struct {
	JobID           string                      `json:"job_id"`
	Mode            string                      `json:"mode"`       // "window_cmaf" | "audio_cmaf"
	InputMode       string                      `json:"input_mode"` // "demux_stream" | "range_url"
	SourceRangeURL  string                      `json:"source_range_url,omitempty"`
	StartSegment    int                         `json:"start_segment"`
	WindowSegments  int                         `json:"window_segments"`
	WindowSpec      *ffmpeg.WindowTranscodeSpec `json:"window_spec,omitempty"`
	AudioSpec       *ffmpeg.AudioTranscodeSpec  `json:"audio_spec,omitempty"`
	SegmentSchedule []SegmentWindow             `json:"segment_schedule,omitempty"`
}

// Authenticator enforces mutual HMAC-SHA256 signing with +-30s clock skew and
// single-use nonce replay protection.
type Authenticator struct {
	secret []byte
	mu     sync.Mutex
	nonces map[string]time.Time
}

// NewAuthenticator creates a mutual HMAC authenticator requiring a >=32-byte secret.
func NewAuthenticator(secret []byte) (*Authenticator, error) {
	if len(secret) < 32 {
		return nil, errors.New("workerwire: shared secret must be at least 32 bytes")
	}
	cp := append([]byte(nil), secret...)
	return &Authenticator{
		secret: cp,
		nonces: make(map[string]time.Time),
	}, nil
}

// SignRequest attaches mutual HMAC-SHA256 authentication headers to req.
func (a *Authenticator) SignRequest(req *http.Request, workerID string, bodyHashHex string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var rnd [12]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	nonce := hex.EncodeToString(rnd[:])
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := a.computeSignature(req.Method, req.URL.Path, workerID, ts, nonce, bodyHashHex)

	req.Header.Set(HeaderWorkerID, workerID)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderSignature, sig)
	return nil
}

// VerifyRequest validates HMAC signature, timestamp skew, and nonce uniqueness.
func (a *Authenticator) VerifyRequest(req *http.Request, bodyHashHex string, now time.Time) (string, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	workerID := req.Header.Get(HeaderWorkerID)
	tsRaw := req.Header.Get(HeaderTimestamp)
	nonce := req.Header.Get(HeaderNonce)
	sig := req.Header.Get(HeaderSignature)
	if workerID == "" || tsRaw == "" || nonce == "" || sig == "" {
		return "", ErrUnauthorized
	}
	tsInt, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return "", ErrUnauthorized
	}
	diff := now.Sub(time.Unix(tsInt, 0).UTC())
	if diff < -MaxClockSkew || diff > MaxClockSkew {
		return "", ErrClockSkew
	}
	expected := a.computeSignature(req.Method, req.URL.Path, workerID, tsRaw, nonce, bodyHashHex)
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return "", ErrUnauthorized
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if exp, seen := a.nonces[nonce]; seen && exp.After(now) {
		return "", ErrReplayDetected
	}
	if len(a.nonces) > 4096 {
		for k, exp := range a.nonces {
			if !exp.After(now) {
				delete(a.nonces, k)
			}
		}
	}
	a.nonces[nonce] = now.Add(MaxClockSkew * 2)
	return workerID, nil
}

func (a *Authenticator) computeSignature(method, path, workerID, ts, nonce, bodyHashHex string) string {
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte("goby.worker.v2\n"))
	mac.Write([]byte(method))
	mac.Write([]byte("\n"))
	mac.Write([]byte(path))
	mac.Write([]byte("\n"))
	mac.Write([]byte(workerID))
	mac.Write([]byte("\n"))
	mac.Write([]byte(ts))
	mac.Write([]byte("\n"))
	mac.Write([]byte(nonce))
	mac.Write([]byte("\n"))
	mac.Write([]byte(bodyHashHex))
	return hex.EncodeToString(mac.Sum(nil))
}

// SegmentFrame is one length-prefixed CMAF init (-1) or media (>=0) segment
// streamed back from a remote worker.
type SegmentFrame struct {
	Index int32
	Data  []byte
}

// WriteSegmentFrame writes [4-byte signed index][4-byte uint32 length][payload].
func WriteSegmentFrame(w io.Writer, frame SegmentFrame) error {
	if len(frame.Data) > maxFrameSize {
		return ErrFrameTooLarge
	}
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(frame.Index))
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(frame.Data)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(frame.Data)
	return err
}

// ReadSegmentFrame reads the next length-prefixed SegmentFrame or returns io.EOF.
func ReadSegmentFrame(r io.Reader) (SegmentFrame, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return SegmentFrame{}, err
	}
	idx := int32(binary.BigEndian.Uint32(hdr[0:4]))
	length := binary.BigEndian.Uint32(hdr[4:8])
	if length > maxFrameSize {
		return SegmentFrame{}, fmt.Errorf("%w: %d", ErrFrameTooLarge, length)
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return SegmentFrame{}, err
	}
	return SegmentFrame{Index: idx, Data: buf}, nil
}
