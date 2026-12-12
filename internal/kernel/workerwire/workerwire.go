package workerwire

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
)

const (
	HeaderWorkerID        = "X-Goby-Worker-Id"
	HeaderTimestamp       = "X-Goby-Timestamp"
	HeaderNonce           = "X-Goby-Nonce"
	HeaderSignature       = "X-Goby-Signature"
	HeaderKeyEpoch        = "X-Goby-Key-Epoch"
	HeaderContentSHA256   = "X-Goby-Content-SHA256"
	HeaderWorkerReason    = "X-Goby-Worker-Reason"
	HeaderWorkerFreeSlots = "X-Goby-Worker-Free-Slots"

	WorkerReasonDraining  = "draining"
	WorkerReasonSlotsBusy = "slots_busy"

	MaxClockSkew      = 30 * time.Second
	maxFrameSize      = 64 << 20 // 64 MiB per CMAF segment frame
	frameLengthMask   = uint32(0x0FFF_FFFF)
	frameFlagsShift   = 28
	maxFrameFlags     = uint8(0x0F)
	minSecretLen      = 32
	nonceShards       = 32
	nonceShardCap     = 2048

	// FlagPartialChunk marks a SegmentFrame as a non-final progressive moof+mdat
	// chunk belonging to SegmentFrame.Index. Frames without FlagPartialChunk set
	// mark the completion of SegmentFrame.Index (with optional trailing payload).
	FlagPartialChunk uint8 = 1 << 0
	// FlagStreamEndOK marks an explicit clean end-of-stream terminal control frame.
	// Receivers treat io.EOF without FlagStreamEndOK as a truncated stream error.
	FlagStreamEndOK uint8 = 1 << 1
	// FlagStreamError marks an explicit mid-stream failure terminal control frame
	// carrying an error description in SegmentFrame.Data.
	FlagStreamError uint8 = 1 << 2
	// FlagMediaFrame marks a SegmentFrame whose Data begins with a 32-byte
	// big-endian mediaframe.v1 Header immediately followed by raw fMP4 payload bytes.
	FlagMediaFrame uint8 = 1 << 3
)

var (
	ErrUnauthorized         = errors.New("workerwire: unauthorized")
	ErrClockSkew            = errors.New("workerwire: timestamp outside skew window")
	ErrReplayDetected       = errors.New("workerwire: nonce replay detected")
	ErrFrameTooLarge        = errors.New("workerwire: frame exceeds max size")
	ErrWeakSecret           = errors.New("workerwire: shared secret must be at least 32 bytes")
	ErrBurnSubtitleTooLarge = errors.New("workerwire: burn subtitle preamble exceeds max size")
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
// When BurnSubtitleInBody is true, the HTTP request body begins with a
// length-prefixed binary burn-in subtitle preamble (EncodeBurnSubtitlePreamble)
// followed immediately by the demux stream bytes (if InputMode == "demux_stream").
type WindowJobHeader struct {
	JobID              string                      `json:"job_id"`
	SessionID          int64                       `json:"session_id,omitempty"`
	StreamKey          string                      `json:"stream_key,omitempty"`
	Mode               string                      `json:"mode"`       // "window_cmaf" | "audio_cmaf"
	InputMode          string                      `json:"input_mode"` // "demux_stream" | "range_url"
	DemuxInputFormat   string                      `json:"demux_input_format,omitempty"`
	SourceRangeURL     string                      `json:"source_range_url,omitempty"`
	StartSegment       int                         `json:"start_segment"`
	WindowSegments     int                         `json:"window_segments"`
	WindowSpec         *ffmpeg.WindowTranscodeSpec `json:"window_spec,omitempty"`
	AudioSpec          *ffmpeg.AudioTranscodeSpec  `json:"audio_spec,omitempty"`
	SegmentSchedule    []SegmentWindow             `json:"segment_schedule,omitempty"`
	BurnSubtitleInBody bool                        `json:"burn_subtitle_in_body,omitempty"`
	BurnSubtitleSHA256 string                      `json:"burn_subtitle_sha256,omitempty"`
}

// KeyRing holds one active HMAC signing secret and optional previous verification
// secrets for zero-downtime rolling key rotation across goby and goby-worker.
type KeyRing struct {
	ActiveEpoch uint32
	Keys        map[uint32][]byte
}

// ParseKeyRing parses a comma-separated "<epoch>:<secret>" multi-epoch key ring
// (for example "2:<new32B>,1:<old32B>"), selecting the highest epoch as
// ActiveEpoch. When rawKeys is empty or whitespace-only, it falls back to
// epoch 1 using fallbackSecret.
func ParseKeyRing(rawKeys string, fallbackSecret string) (KeyRing, error) {
	trimmed := strings.TrimSpace(rawKeys)
	if trimmed == "" {
		if len(fallbackSecret) < minSecretLen {
			return KeyRing{}, ErrWeakSecret
		}
		return KeyRing{
			ActiveEpoch: 1,
			Keys: map[uint32][]byte{
				1: []byte(fallbackSecret),
			},
		}, nil
	}

	keys := make(map[uint32][]byte)
	var maxEpoch uint32
	for part := range strings.SplitSeq(trimmed, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		epochStr, secret, ok := strings.Cut(entry, ":")
		if !ok {
			return KeyRing{}, errors.New("workerwire: invalid key ring entry (expected <epoch>:<secret>)")
		}
		epoch64, err := strconv.ParseUint(strings.TrimSpace(epochStr), 10, 32)
		if err != nil || epoch64 == 0 {
			return KeyRing{}, fmt.Errorf("workerwire: invalid key epoch %q", strings.TrimSpace(epochStr))
		}
		epoch := uint32(epoch64)
		if _, dup := keys[epoch]; dup {
			return KeyRing{}, fmt.Errorf("workerwire: duplicate key epoch %d", epoch)
		}
		if len(secret) < minSecretLen {
			return KeyRing{}, fmt.Errorf("%w: epoch %d", ErrWeakSecret, epoch)
		}
		keys[epoch] = []byte(secret)
		if epoch > maxEpoch {
			maxEpoch = epoch
		}
	}
	if len(keys) == 0 {
		return KeyRing{}, ErrWeakSecret
	}
	return KeyRing{
		ActiveEpoch: maxEpoch,
		Keys:        keys,
	}, nil
}

type nonceEntry struct {
	nonce string
	exp   time.Time
}

type nonceShard struct {
	mu      sync.Mutex
	entries map[string]time.Time
	ring    []nonceEntry
	head    int
}

// Authenticator enforces mutual HMAC-SHA256 signing with +-30s clock skew,
// multi-epoch key rotation, and O(1) bounded sharded nonce replay protection.
type Authenticator struct {
	keyMu       sync.RWMutex
	activeEpoch uint32
	keys        map[uint32][]byte

	shards [nonceShards]nonceShard
}

// NewAuthenticator creates a mutual HMAC authenticator requiring a >=32-byte secret
// configured as key epoch 1.
func NewAuthenticator(secret []byte) (*Authenticator, error) {
	return NewAuthenticatorWithKeyRing(KeyRing{
		ActiveEpoch: 1,
		Keys: map[uint32][]byte{
			1: secret,
		},
	})
}

// NewAuthenticatorWithKeyRing creates a mutual HMAC authenticator initialized
// with a multi-epoch key ring.
func NewAuthenticatorWithKeyRing(ring KeyRing) (*Authenticator, error) {
	a := &Authenticator{}
	for i := range a.shards {
		a.shards[i].entries = make(map[string]time.Time, 64)
		a.shards[i].ring = make([]nonceEntry, nonceShardCap)
	}
	if err := a.Rotate(ring); err != nil {
		return nil, err
	}
	return a, nil
}

// Rotate atomically swaps the active signing key and accepted verification keys.
func (a *Authenticator) Rotate(ring KeyRing) error {
	if len(ring.Keys) == 0 {
		return ErrWeakSecret
	}
	activeKey, ok := ring.Keys[ring.ActiveEpoch]
	if !ok || len(activeKey) < minSecretLen {
		return ErrWeakSecret
	}
	copied := make(map[uint32][]byte, len(ring.Keys))
	for ep, key := range ring.Keys {
		if len(key) < minSecretLen {
			return ErrWeakSecret
		}
		cp := make([]byte, len(key))
		copy(cp, key)
		copied[ep] = cp
	}
	a.keyMu.Lock()
	a.activeEpoch = ring.ActiveEpoch
	a.keys = copied
	a.keyMu.Unlock()
	return nil
}

// SetKeyRing atomically replaces the active signing key and accepted
// verification keys without interrupting in-flight requests.
func (a *Authenticator) SetKeyRing(ring KeyRing) error {
	return a.Rotate(ring)
}

// KeyRingStats returns the currently active signing epoch and total number of
// accepted verification keys without exposing any secret material.
func (a *Authenticator) KeyRingStats() (activeEpoch uint32, keyCount int) {
	if a == nil {
		return 0, 0
	}
	a.keyMu.RLock()
	activeEpoch = a.activeEpoch
	keyCount = len(a.keys)
	a.keyMu.RUnlock()
	return activeEpoch, keyCount
}

// SignRequest attaches mutual HMAC-SHA256 authentication headers to req using
// the currently active key epoch.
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

	a.keyMu.RLock()
	epoch := a.activeEpoch
	secret := a.keys[epoch]
	a.keyMu.RUnlock()
	if len(secret) < minSecretLen {
		return ErrWeakSecret
	}

	sig := computeSignature(secret, req.Method, req.URL.Path, workerID, ts, nonce, bodyHashHex)

	req.Header.Set(HeaderWorkerID, workerID)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderSignature, sig)
	req.Header.Set(HeaderKeyEpoch, strconv.FormatUint(uint64(epoch), 10))
	if bodyHashHex != "" {
		req.Header.Set(HeaderContentSHA256, bodyHashHex)
	} else {
		req.Header.Del(HeaderContentSHA256)
	}
	return nil
}

// VerifyRequestHeaders validates the mutual HMAC-SHA256 signature, clock skew,
// and nonce uniqueness against the caller-declared X-Goby-Content-SHA256 header
// BEFORE reading any request body bytes. Callers reading a request body MUST
// verify that the actual body SHA-256 hex digest matches declaredHash.
func (a *Authenticator) VerifyRequestHeaders(req *http.Request, now time.Time) (workerID string, declaredHash string, err error) {
	declaredHash = strings.TrimSpace(req.Header.Get(HeaderContentSHA256))
	workerID, err = a.VerifyRequest(req, declaredHash, now)
	if err != nil {
		return "", "", err
	}
	return workerID, declaredHash, nil
}

// VerifyRequest validates HMAC signature (honoring X-Goby-Key-Epoch when present
// or trying active then all ring keys when absent), timestamp skew, and nonce uniqueness.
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

	a.keyMu.RLock()
	activeEpoch := a.activeEpoch
	keys := a.keys
	a.keyMu.RUnlock()

	epochRaw := strings.TrimSpace(req.Header.Get(HeaderKeyEpoch))
	matched := false
	if epochRaw != "" {
		ep64, parseErr := strconv.ParseUint(epochRaw, 10, 32)
		if parseErr != nil || ep64 == 0 {
			return "", ErrUnauthorized
		}
		secret, ok := keys[uint32(ep64)]
		if !ok {
			return "", ErrUnauthorized
		}
		expected := computeSignature(secret, req.Method, req.URL.Path, workerID, tsRaw, nonce, bodyHashHex)
		matched = hmac.Equal([]byte(sig), []byte(expected))
	} else {
		if activeSecret, ok := keys[activeEpoch]; ok {
			expected := computeSignature(activeSecret, req.Method, req.URL.Path, workerID, tsRaw, nonce, bodyHashHex)
			matched = hmac.Equal([]byte(sig), []byte(expected))
		}
		if !matched {
			for ep, secret := range keys {
				if ep == activeEpoch {
					continue
				}
				expected := computeSignature(secret, req.Method, req.URL.Path, workerID, tsRaw, nonce, bodyHashHex)
				if hmac.Equal([]byte(sig), []byte(expected)) {
					matched = true
					break
				}
			}
		}
	}
	if !matched {
		return "", ErrUnauthorized
	}

	if err := a.recordNonce(nonce, now); err != nil {
		return "", err
	}
	return workerID, nil
}

func (a *Authenticator) recordNonce(nonce string, now time.Time) error {
	h := fnv.New32a()
	_, _ = h.Write([]byte(nonce))
	sh := &a.shards[h.Sum32()&(nonceShards-1)]

	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.entries == nil {
		sh.entries = make(map[string]time.Time, 64)
		sh.ring = make([]nonceEntry, nonceShardCap)
	}
	if exp, seen := sh.entries[nonce]; seen && exp.After(now) {
		return ErrReplayDetected
	}
	if old := sh.ring[sh.head]; old.nonce != "" {
		if curExp, ok := sh.entries[old.nonce]; ok && curExp.Equal(old.exp) {
			delete(sh.entries, old.nonce)
		}
	}
	exp := now.Add(MaxClockSkew * 2)
	sh.ring[sh.head] = nonceEntry{nonce: nonce, exp: exp}
	sh.head++
	if sh.head >= len(sh.ring) {
		sh.head = 0
	}
	sh.entries[nonce] = exp
	return nil
}

func computeSignature(secret []byte, method, path, workerID, ts, nonce, bodyHashHex string) string {
	mac := hmac.New(sha256.New, secret)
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
// (or progressive sub-segment chunk when FlagPartialChunk is set) streamed back
// from a remote worker.
type SegmentFrame struct {
	Index int32
	Flags uint8
	Data  []byte
}

// IsFinal reports whether this frame completes Index (either a single-frame
// complete segment or the final chunk/marker of a progressively streamed segment).
func (f SegmentFrame) IsFinal() bool {
	return f.Flags&FlagPartialChunk == 0
}

// IsStreamEndOK reports whether this frame is an explicit clean end-of-stream marker.
func (f SegmentFrame) IsStreamEndOK() bool {
	return f.Flags&FlagStreamEndOK != 0
}

// IsStreamError reports whether this frame is an explicit mid-stream error marker.
func (f SegmentFrame) IsStreamError() bool {
	return f.Flags&FlagStreamError != 0
}

// IsMediaFrame reports whether SegmentFrame.Data carries a 32-byte mediaframe.v1
// header prefix followed by raw payload bytes.
func (f SegmentFrame) IsMediaFrame() bool {
	return f.Flags&FlagMediaFrame != 0
}

// WriteSegmentFrame writes [4-byte signed index][4-byte flags|length][payload].
func WriteSegmentFrame(w io.Writer, frame SegmentFrame) error {
	if len(frame.Data) > maxFrameSize {
		return ErrFrameTooLarge
	}
	if frame.Flags > maxFrameFlags {
		return fmt.Errorf("workerwire: invalid frame flags 0x%x", frame.Flags)
	}
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(frame.Index))
	word := (uint32(frame.Flags) << frameFlagsShift) | (uint32(len(frame.Data)) & frameLengthMask)
	binary.BigEndian.PutUint32(hdr[4:8], word)
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(frame.Data) == 0 {
		return nil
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
	word := binary.BigEndian.Uint32(hdr[4:8])
	flags := uint8(word >> frameFlagsShift)
	length := word & frameLengthMask
	if length > maxFrameSize {
		return SegmentFrame{}, fmt.Errorf("%w: %d", ErrFrameTooLarge, length)
	}
	var buf []byte
	if length > 0 {
		buf = make([]byte, length)
		if _, err := io.ReadFull(r, buf); err != nil {
			return SegmentFrame{}, err
		}
	}
	return SegmentFrame{Index: idx, Flags: flags, Data: buf}, nil
}

// EncodeBurnSubtitlePreamble encodes raw inline burn-in subtitle bytes into a
// length-prefixed binary body preamble: [4-byte big-endian uint32 length][bytes].
// Payloads larger than ffmpeg.MaxInlineBurnSubtitleBytes (4 MiB) are rejected.
func EncodeBurnSubtitlePreamble(data []byte) ([]byte, error) {
	if len(data) > ffmpeg.MaxInlineBurnSubtitleBytes {
		return nil, fmt.Errorf("%w: %d > %d", ErrBurnSubtitleTooLarge, len(data), ffmpeg.MaxInlineBurnSubtitleBytes)
	}
	out := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(data)))
	copy(out[4:], data)
	return out, nil
}

// WriteBurnSubtitlePreamble writes a length-prefixed inline burn-in subtitle
// preamble [4-byte big-endian uint32 length][bytes] to w.
func WriteBurnSubtitlePreamble(w io.Writer, data []byte) error {
	if len(data) > ffmpeg.MaxInlineBurnSubtitleBytes {
		return fmt.Errorf("%w: %d > %d", ErrBurnSubtitleTooLarge, len(data), ffmpeg.MaxInlineBurnSubtitleBytes)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	_, err := w.Write(data)
	return err
}

// ReadBurnSubtitlePreamble reads a length-prefixed inline burn-in subtitle
// preamble [4-byte big-endian uint32 length][bytes] from r, enforcing the
// ffmpeg.MaxInlineBurnSubtitleBytes (4 MiB) cap and leaving r positioned at the
// first byte following the subtitle payload.
func ReadBurnSubtitlePreamble(r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, io.ErrUnexpectedEOF
	}
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(hdr[:])
	if length > ffmpeg.MaxInlineBurnSubtitleBytes {
		return nil, fmt.Errorf("%w: %d > %d", ErrBurnSubtitleTooLarge, length, ffmpeg.MaxInlineBurnSubtitleBytes)
	}
	if length == 0 {
		return nil, nil
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
