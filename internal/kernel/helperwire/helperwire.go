package helperwire

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Binary frame wire format shared between goby-worker (Go) and resident
// goby-gpu-helper subprocesses (Rust/libav):
//
//	[1 byte: MsgType][4 bytes: big-endian uint32 PayloadLen][PayloadLen bytes]
//
// Zero external dependencies; strictly stdin/stdout pipe framing safe under
// rootless read-only OCI containers and seccomp.amd.json.
const (
	FrameHeaderBytes = 5
	MaxPayloadBytes  = 64 << 20 // 64 MiB per frame (aligned with cmaf.DefaultMaxFragmentBytes and segcache.maxSegmentBytes)
)

// MsgType identifies one framed IPC message between worker and helper.
type MsgType uint8

const (
	// Host -> Helper messages
	MsgHello      MsgType = 0x01
	MsgJobStart   MsgType = 0x02
	MsgInputChunk MsgType = 0x03
	MsgInputEOF   MsgType = 0x04
	MsgJobCancel  MsgType = 0x05
	MsgPing       MsgType = 0x06
	MsgShutdown   MsgType = 0x07

	// Helper -> Host messages
	MsgReady       MsgType = 0x81
	MsgOutputChunk MsgType = 0x82
	MsgJobDone     MsgType = 0x83
	MsgJobError    MsgType = 0x84
	MsgPong        MsgType = 0x85
)

var (
	// ErrFrameTooLarge is returned when a frame declares a payload exceeding MaxPayloadBytes.
	ErrFrameTooLarge = errors.New("helperwire: frame payload exceeds limit")
	// ErrInvalidFrame is returned when a frame header or JSON payload is malformed.
	ErrInvalidFrame = errors.New("helperwire: invalid frame")
)

// HelloPayload initializes a resident helper's persistent GPU device context once at startup.
type HelloPayload struct {
	HWBackend string `json:"hw_backend"`
	HWDevice  string `json:"hw_device,omitempty"`
	CacheDir  string `json:"cache_dir,omitempty"`
}

// ReadyPayload is emitted by the helper once its persistent GPU/libav context is warm.
type ReadyPayload struct {
	PID           int    `json:"pid"`
	HWBackend     string `json:"hw_backend"`
	HWDevice      string `json:"hw_device,omitempty"`
	HWContextWarm bool   `json:"hw_context_warm"`
	LibavVersion  string `json:"libav_version,omitempty"`
}

// JobStartPayload describes one windowed CMAF transcode request executed on a warm helper.
type JobStartPayload struct {
	JobID            string `json:"job_id"`
	Mode             string `json:"mode"`       // "window_cmaf" | "audio_cmaf"
	InputMode        string `json:"input_mode"` // "demux_stream" | "range_url"
	InputURL         string `json:"input_url,omitempty"`
	InputFormat      string `json:"input_format,omitempty"`
	StartMS          int64  `json:"start_ms,omitempty"`
	PreRollMS        int64  `json:"pre_roll_ms,omitempty"`
	DurationMS       int64  `json:"duration_ms,omitempty"`
	GridDurationMS   int64  `json:"grid_duration_ms,omitempty"`
	ChunkDurationMS  int64  `json:"chunk_duration_ms,omitempty"`
	VideoStreamIndex int    `json:"video_stream_index"`
	AudioStreamIndex int    `json:"audio_stream_index"`
	VideoCodec       string `json:"video_codec,omitempty"`
	AudioCodec       string `json:"audio_codec,omitempty"`
	TargetWidth      int    `json:"target_width,omitempty"`
	TargetHeight     int    `json:"target_height,omitempty"`
	VideoBitrateBPS  int64  `json:"video_bitrate_bps,omitempty"`
	TargetBitDepth   int    `json:"target_bit_depth,omitempty"`
	AudioChannels    int    `json:"audio_channels,omitempty"`
	AudioBitrateBPS  int64  `json:"audio_bitrate_bps,omitempty"`
	AudioSampleRate  int    `json:"audio_sample_rate,omitempty"`
	SourceCodec      string `json:"source_codec,omitempty"`
	SourceBitDepth   int    `json:"source_bit_depth,omitempty"`
	SourceHDR        string `json:"source_hdr,omitempty"`
	SourceInterlaced bool   `json:"source_interlaced,omitempty"`
	PreserveHDR      bool   `json:"preserve_hdr,omitempty"`
	DecodeBackend    string `json:"decode_backend,omitempty"`
	FilterBackend    string `json:"filter_backend,omitempty"`
	EncodeBackend    string `json:"encode_backend,omitempty"`
	FilterGraph      string `json:"filter_graph,omitempty"`
	Threads          int    `json:"threads,omitempty"`
}

// JobDonePayload is sent by the helper when a job finishes cleanly or after MsgJobCancel.
type JobDonePayload struct {
	JobID    string `json:"job_id"`
	Canceled bool   `json:"canceled,omitempty"`
	EncodeMS int64  `json:"encode_ms,omitempty"`
	Frames   int64  `json:"frames,omitempty"`
}

// JobErrorPayload is sent by the helper when a job fails. When FallbackOK is true
// (for example an unsupported filter/codec combination), the worker should fall
// back to CLI FFmpeg without terminating the warm helper.
type JobErrorPayload struct {
	JobID      string `json:"job_id,omitempty"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	FallbackOK bool   `json:"fallback_ok,omitempty"`
}

// Frame is one decoded binary IPC frame.
type Frame struct {
	Type    MsgType
	Payload []byte
}

// WriteFrame writes a single length-prefixed binary frame to w.
func WriteFrame(w io.Writer, msgType MsgType, payload []byte) error {
	if len(payload) > MaxPayloadBytes {
		return fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, len(payload), MaxPayloadBytes)
	}
	var hdr [FrameHeaderBytes]byte
	hdr[0] = byte(msgType)
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))
	if err := writeAll(w, hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if err := writeAll(w, payload); err != nil {
			return err
		}
	}
	if flusher, ok := w.(*bufio.Writer); ok {
		return flusher.Flush()
	}
	return nil
}

// WriteJSON marshals v as JSON and writes it as a single frame.
func WriteJSON(w io.Writer, msgType MsgType, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("%w: marshal %v: %v", ErrInvalidFrame, msgType, err)
	}
	return WriteFrame(w, msgType, raw)
}

// ReadFrame reads one length-prefixed binary frame from r.
func ReadFrame(r io.Reader) (Frame, error) {
	var hdr [FrameHeaderBytes]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	length := binary.BigEndian.Uint32(hdr[1:5])
	if int(length) > MaxPayloadBytes {
		return Frame{}, fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, length, MaxPayloadBytes)
	}
	var payload []byte
	if length > 0 {
		payload = make([]byte, length)
		if _, err := io.ReadFull(r, payload); err != nil {
			return Frame{}, err
		}
	}
	return Frame{
		Type:    MsgType(hdr[0]),
		Payload: payload,
	}, nil
}

// DecodeJSON unmarshals frame.Payload into dst.
func DecodeJSON(frame Frame, dst any) error {
	if len(frame.Payload) == 0 {
		return fmt.Errorf("%w: empty JSON payload for frame type 0x%02x", ErrInvalidFrame, byte(frame.Type))
	}
	if err := json.Unmarshal(frame.Payload, dst); err != nil {
		return fmt.Errorf("%w: decode JSON for frame type 0x%02x: %v", ErrInvalidFrame, byte(frame.Type), err)
	}
	return nil
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
