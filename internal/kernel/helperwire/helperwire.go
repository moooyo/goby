package helperwire

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Binary frame wire format shared between goby / goby-worker (Go) and resident
// goby-gpu-helper subprocesses (Rust/libav) over dual Unix Domain Sockets:
//
//	[1 byte: MsgType][4 bytes: big-endian uint32 PayloadLen][PayloadLen bytes]
//
// Control socket (--ctrl-sock) exclusively carries lifecycle, job control, and
// instant cancellation frames (MsgHello, MsgReady, MsgJobStart, MsgJobCancel,
// MsgJobDone, MsgJobError, MsgPing, MsgPong, MsgShutdown).
//
// Data socket (--data-sock) exclusively carries bulk media frames
// (MsgInputChunk, MsgInputEOF host->helper; MsgOutputChunk helper->host, with a
// zero-length MsgOutputChunk marking end-of-output for the active job).
//
// Zero external dependencies; strictly stdlib Unix socket framing safe under
// rootless read-only OCI containers and seccomp.amd.json.
const (
	FrameHeaderBytes = 5
	MaxPayloadBytes  = 64 << 20 // 64 MiB per frame (aligned with cmaf.DefaultMaxFragmentBytes and segcache.maxSegmentBytes)

	// CLI flags passed to goby-gpu-helper specifying the dual Unix socket paths.
	FlagCtrlSock = "--ctrl-sock"
	FlagDataSock = "--data-sock"

	maxUnixSockPathBytes = 100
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

// IsControlMessage reports whether t belongs exclusively on the control socket.
func IsControlMessage(t MsgType) bool {
	switch t {
	case MsgHello, MsgReady, MsgJobStart, MsgJobCancel, MsgJobDone, MsgJobError, MsgPing, MsgPong, MsgShutdown:
		return true
	default:
		return false
	}
}

// IsDataMessage reports whether t belongs exclusively on the bulk data socket.
func IsDataMessage(t MsgType) bool {
	switch t {
	case MsgInputChunk, MsgInputEOF, MsgOutputChunk:
		return true
	default:
		return false
	}
}

// HelloPayload initializes a resident helper's persistent GPU device context once at startup.
type HelloPayload struct {
	HWBackend               string `json:"hw_backend"`
	HWDevice                string `json:"hw_device,omitempty"`
	CacheDir                string `json:"cache_dir,omitempty"`
	VAAPIVulkanReverseHWMap bool   `json:"vaapi_vulkan_reverse_hwmap,omitempty"`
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
	JobID                   string `json:"job_id"`
	StreamKey               string `json:"stream_key,omitempty"`
	Mode                    string `json:"mode"`       // "window_cmaf" | "audio_cmaf"
	InputMode               string `json:"input_mode"` // "demux_stream" | "range_url" | "local_file"
	InputURL                string `json:"input_url,omitempty"`
	InputFormat             string `json:"input_format,omitempty"`
	StartMS                 int64  `json:"start_ms,omitempty"`
	PreRollMS               int64  `json:"pre_roll_ms,omitempty"`
	DurationMS              int64  `json:"duration_ms,omitempty"`
	GridDurationMS          int64  `json:"grid_duration_ms,omitempty"`
	ChunkDurationMS         int64  `json:"chunk_duration_ms,omitempty"`
	VideoStreamIndex        int    `json:"video_stream_index"`
	AudioStreamIndex        int    `json:"audio_stream_index"`
	VideoCodec              string `json:"video_codec,omitempty"`
	AudioCodec              string `json:"audio_codec,omitempty"`
	TargetWidth             int    `json:"target_width,omitempty"`
	TargetHeight            int    `json:"target_height,omitempty"`
	VideoBitrateBPS         int64  `json:"video_bitrate_bps,omitempty"`
	TargetBitDepth          int    `json:"target_bit_depth,omitempty"`
	AudioChannels           int    `json:"audio_channels,omitempty"`
	AudioBitrateBPS         int64  `json:"audio_bitrate_bps,omitempty"`
	AudioSampleRate         int    `json:"audio_sample_rate,omitempty"`
	SourceCodec             string `json:"source_codec,omitempty"`
	SourceBitDepth          int    `json:"source_bit_depth,omitempty"`
	SourceHDR               string `json:"source_hdr,omitempty"`
	SourceInterlaced        bool   `json:"source_interlaced,omitempty"`
	PreserveHDR             bool   `json:"preserve_hdr,omitempty"`
	VAAPIVulkanReverseHWMap bool   `json:"vaapi_vulkan_reverse_hwmap,omitempty"`
	DecodeBackend           string `json:"decode_backend,omitempty"`
	FilterBackend           string `json:"filter_backend,omitempty"`
	EncodeBackend           string `json:"encode_backend,omitempty"`
	FilterGraph             string `json:"filter_graph,omitempty"`
	Threads                 int    `json:"threads,omitempty"`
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

// DualSocketListeners holds the per-helper private 0700 directory and bound
// control + data Unix domain socket listeners awaiting the helper subprocess.
type DualSocketListeners struct {
	Dir      string
	CtrlPath string
	DataPath string
	CtrlLn   net.Listener
	DataLn   net.Listener

	closeOnce sync.Once
}

// ListenDualSockets creates a private 0700 directory (preferring baseDir, then
// XDG_RUNTIME_DIR, then os.TempDir(), falling back to /tmp when Unix socket
// sun_path length limits would otherwise be exceeded) and binds separate
// control (c.sock) and data (d.sock) Unix domain stream listeners.
func ListenDualSockets(baseDir string) (*DualSocketListeners, error) {
	dir, err := createSocketDir(baseDir)
	if err != nil {
		return nil, err
	}
	ctrlPath := filepath.Join(dir, "c.sock")
	dataPath := filepath.Join(dir, "d.sock")

	ctrlLn, err := net.Listen("unix", ctrlPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("helperwire: listen ctrl unix socket %q: %w", ctrlPath, err)
	}
	_ = os.Chmod(ctrlPath, 0o600)

	dataLn, err := net.Listen("unix", dataPath)
	if err != nil {
		_ = ctrlLn.Close()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("helperwire: listen data unix socket %q: %w", dataPath, err)
	}
	_ = os.Chmod(dataPath, 0o600)

	return &DualSocketListeners{
		Dir:      dir,
		CtrlPath: ctrlPath,
		DataPath: dataPath,
		CtrlLn:   ctrlLn,
		DataLn:   dataLn,
	}, nil
}

func createSocketDir(baseDir string) (string, error) {
	candidates := make([]string, 0, 4)
	if b := strings.TrimSpace(baseDir); b != "" {
		candidates = append(candidates, b)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		candidates = append(candidates, xdg)
	}
	if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
		candidates = append(candidates, tmp)
	}
	candidates = append(candidates, "/tmp")

	var lastErr error
	for _, base := range candidates {
		if err := os.MkdirAll(base, 0o700); err != nil {
			lastErr = err
			continue
		}
		dir, err := os.MkdirTemp(base, "goby-gpu-*")
		if err != nil {
			lastErr = err
			continue
		}
		if len(filepath.Join(dir, "c.sock")) >= maxUnixSockPathBytes {
			_ = os.RemoveAll(dir)
			lastErr = fmt.Errorf("helperwire: unix socket path under %q exceeds %d bytes", base, maxUnixSockPathBytes)
			continue
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			lastErr = err
			continue
		}
		return dir, nil
	}
	if lastErr == nil {
		lastErr = errors.New("helperwire: no writable directory for unix sockets")
	}
	return "", lastErr
}

// Accept waits for the helper subprocess to connect to both the control and
// data Unix sockets, respecting ctx cancellation, and closes both listeners
// immediately once both connections are accepted (or on error/cancellation).
func (l *DualSocketListeners) Accept(ctx context.Context) (ctrlConn, dataConn net.Conn, err error) {
	if ctx == nil {
		ctx = context.Background()
	}

	type acceptRes struct {
		conn net.Conn
		err  error
	}
	ctrlCh := make(chan acceptRes, 1)
	dataCh := make(chan acceptRes, 1)

	go func() {
		c, aerr := l.CtrlLn.Accept()
		ctrlCh <- acceptRes{conn: c, err: aerr}
	}()
	go func() {
		c, aerr := l.DataLn.Accept()
		dataCh <- acceptRes{conn: c, err: aerr}
	}()

	var (
		gotCtrl bool
		gotData bool
		firstErr error
	)
	for !gotCtrl || !gotData {
		var cCh <-chan acceptRes
		var dCh <-chan acceptRes
		if !gotCtrl {
			cCh = ctrlCh
		}
		if !gotData {
			dCh = dataCh
		}
		select {
		case res := <-cCh:
			gotCtrl = true
			if res.err != nil {
				if firstErr == nil {
					firstErr = res.err
				}
				l.Close()
			} else {
				ctrlConn = res.conn
			}
		case res := <-dCh:
			gotData = true
			if res.err != nil {
				if firstErr == nil {
					firstErr = res.err
				}
				l.Close()
			} else {
				dataConn = res.conn
			}
		case <-ctx.Done():
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			l.Close()
			// Drain both accept goroutines so none leak after closing listeners.
			if !gotCtrl {
				if res := <-ctrlCh; res.conn != nil {
					_ = res.conn.Close()
				}
				gotCtrl = true
			}
			if !gotData {
				if res := <-dataCh; res.conn != nil {
					_ = res.conn.Close()
				}
				gotData = true
			}
		}
	}

	l.Close()

	if firstErr != nil {
		if ctrlConn != nil {
			_ = ctrlConn.Close()
		}
		if dataConn != nil {
			_ = dataConn.Close()
		}
		return nil, nil, firstErr
	}
	return ctrlConn, dataConn, nil
}

// Close closes both Unix domain socket listeners without removing Dir.
func (l *DualSocketListeners) Close() {
	l.closeOnce.Do(func() {
		if l.CtrlLn != nil {
			_ = l.CtrlLn.Close()
		}
		if l.DataLn != nil {
			_ = l.DataLn.Close()
		}
	})
}

// Cleanup closes both listeners and removes the private socket directory.
func (l *DualSocketListeners) Cleanup() {
	l.Close()
	if l.Dir != "" {
		_ = os.RemoveAll(l.Dir)
	}
}

// ParseSocketFlags extracts --ctrl-sock and --data-sock paths from argv.
func ParseSocketFlags(args []string) (ctrlPath, dataPath string, err error) {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == FlagCtrlSock && i+1 < len(args):
			ctrlPath = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(args[i], FlagCtrlSock+"="):
			ctrlPath = strings.TrimSpace(strings.TrimPrefix(args[i], FlagCtrlSock+"="))
		case args[i] == FlagDataSock && i+1 < len(args):
			dataPath = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(args[i], FlagDataSock+"="):
			dataPath = strings.TrimSpace(strings.TrimPrefix(args[i], FlagDataSock+"="))
		}
	}
	if ctrlPath == "" || dataPath == "" {
		return "", "", fmt.Errorf("helperwire: both %s and %s are required", FlagCtrlSock, FlagDataSock)
	}
	return ctrlPath, dataPath, nil
}
