package helperwire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"
)

// Control channel wire format shared between goby (Go) and resident
// goby-media-worker subprocesses (Rust/libav) over an inherited
// anonymous AF_UNIX socketpair (SOCK_SEQPACKET on Linux, SOCK_STREAM on other
// platforms; fd 3 in child):
//
//	[4 bytes: big-endian uint32 json_len][json_len bytes: UTF-8 JSON]
//
// Bulk media inputs and outputs are transferred via per-job file descriptors
// attached to the 4-byte length header using SCM_RIGHTS ancillary messages
// (read-only file fds for zero-copy pread/mmap, or os.Pipe fds for streaming).
//
// Zero external dependencies; strictly Go stdlib safe under rootless read-only
// OCI containers and seccomp.
const (
	// ControlFD is the inherited file descriptor number in the helper child
	// process (first entry in exec.Cmd.ExtraFiles).
	ControlFD = 3

	FrameHeaderBytes     = 4
	MaxControlFrameBytes = 1 << 20 // 1 MiB max JSON control message
	MaxControlFDs        = 3       // at most "in", "out", and "arena" per job
	seqpacketChunkBytes  = 64 << 10
)

var (
	// ErrFrameTooLarge is returned when a control frame exceeds MaxControlFrameBytes.
	ErrFrameTooLarge = errors.New("helperwire: control frame payload exceeds limit")
	// ErrInvalidFrame is returned when a frame header or JSON payload is malformed.
	ErrInvalidFrame = errors.New("helperwire: invalid control frame")
	// ErrTooManyFDs is returned when more than MaxControlFDs descriptors are attached.
	ErrTooManyFDs = errors.New("helperwire: control frame exceeds max fd count")
	// ErrControlTruncated is returned when the kernel reports MSG_CTRUNC on recvmsg.
	ErrControlTruncated = errors.New("helperwire: control message truncated (MSG_CTRUNC)")
)

// Conn wraps an unbuffered *net.UnixConn for length-prefixed JSON control
// messages with SCM_RIGHTS file descriptor passing. It intentionally uses no
// bufio.Reader so ancillary control messages stay aligned with frame headers.
type Conn struct {
	uc        *net.UnixConn
	seqpacket bool
	writeMu   sync.Mutex
}

// NewSocketPair creates an anonymous AF_UNIX socketpair (SOCK_SEQPACKET on Linux,
// SOCK_STREAM on other platforms) with FD_CLOEXEC set on both ends. The caller
// passes childFile as the sole entry in exec.Cmd.ExtraFiles (inheriting it as
// fd 3 = ControlFD in the child) and closes childFile in the parent immediately
// after cmd.Start().
func NewSocketPair() (parent *Conn, childFile *os.File, err error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, controlSocketType, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("helperwire: socketpair: %w", err)
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	seqpacket := isSeqPacketFD(fds[0])

	parentFile := os.NewFile(uintptr(fds[0]), "helperwire-parent")
	fc, err := net.FileConn(parentFile)
	_ = parentFile.Close()
	if err != nil {
		_ = syscall.Close(fds[1])
		return nil, nil, fmt.Errorf("helperwire: wrap parent socketpair fd: %w", err)
	}
	uc, ok := fc.(*net.UnixConn)
	if !ok {
		_ = fc.Close()
		_ = syscall.Close(fds[1])
		return nil, nil, fmt.Errorf("helperwire: unexpected conn type %T", fc)
	}

	childFile = os.NewFile(uintptr(fds[1]), "helperwire-child")
	return &Conn{uc: uc, seqpacket: seqpacket}, childFile, nil
}

// OpenInheritedConn wraps the inherited control socketpair on ControlFD (fd 3)
// inside a helper child process.
func OpenInheritedConn() (*Conn, error) {
	return OpenFDConn(ControlFD)
}

// OpenFDConn wraps an existing Unix socket file descriptor as a Conn.
func OpenFDConn(fd int) (*Conn, error) {
	syscall.CloseOnExec(fd)
	seqpacket := isSeqPacketFD(fd)
	f := os.NewFile(uintptr(fd), "helperwire-ctrl")
	if f == nil {
		return nil, fmt.Errorf("helperwire: invalid fd %d", fd)
	}
	fc, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("helperwire: wrap inherited fd %d: %w", fd, err)
	}
	uc, ok := fc.(*net.UnixConn)
	if !ok {
		_ = fc.Close()
		return nil, fmt.Errorf("helperwire: inherited fd %d is %T, want *net.UnixConn", fd, fc)
	}
	return &Conn{uc: uc, seqpacket: seqpacket}, nil
}

// Close closes the underlying Unix domain socket.
func (c *Conn) Close() error {
	if c == nil || c.uc == nil {
		return nil
	}
	return c.uc.Close()
}

var seqpacketRecvPool = sync.Pool{
	New: func() any {
		b := make([]byte, seqpacketChunkBytes)
		return &b
	},
}

// Send marshals msg to JSON and writes a framed control message with optional
// SCM_RIGHTS file descriptors attached atomically. Frames whose combined header
// and JSON payload fit in <= 64 KiB are emitted in a single write/sendmsg
// syscall; larger frames split into a 4-byte header followed by <= 64 KiB chunks.
func (c *Conn) Send(msg any, fds ...*os.File) error {
	if len(fds) > MaxControlFDs {
		return fmt.Errorf("%w: %d > %d", ErrTooManyFDs, len(fds), MaxControlFDs)
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("%w: marshal: %v", ErrInvalidFrame, err)
	}
	if len(raw) == 0 {
		return fmt.Errorf("%w: empty JSON payload", ErrInvalidFrame)
	}
	if len(raw) > MaxControlFrameBytes {
		return fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, len(raw), MaxControlFrameBytes)
	}

	var oob []byte
	if len(fds) > 0 {
		rawFDs := make([]int, len(fds))
		for i, f := range fds {
			if f == nil {
				return fmt.Errorf("%w: nil fd at index %d", ErrInvalidFrame, i)
			}
			rawFDs[i] = int(f.Fd())
		}
		oob = syscall.UnixRights(rawFDs...)
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if FrameHeaderBytes+len(raw) <= seqpacketChunkBytes {
		frame := make([]byte, FrameHeaderBytes+len(raw))
		binary.BigEndian.PutUint32(frame[:FrameHeaderBytes], uint32(len(raw)))
		copy(frame[FrameHeaderBytes:], raw)
		if len(oob) > 0 {
			n, oobn, werr := c.uc.WriteMsgUnix(frame, oob, nil)
			runtime.KeepAlive(fds)
			if werr != nil {
				return werr
			}
			if oobn != len(oob) {
				return io.ErrShortWrite
			}
			if n < len(frame) {
				return writeAll(c.uc, frame[n:])
			}
			return nil
		}
		return writeAll(c.uc, frame)
	}

	var hdr [FrameHeaderBytes]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))

	if len(oob) > 0 {
		n, oobn, werr := c.uc.WriteMsgUnix(hdr[:], oob, nil)
		runtime.KeepAlive(fds)
		if werr != nil {
			return werr
		}
		if oobn != len(oob) {
			return io.ErrShortWrite
		}
		if n < len(hdr) {
			if werr := writeAll(c.uc, hdr[n:]); werr != nil {
				return werr
			}
		}
	} else {
		if werr := writeAll(c.uc, hdr[:]); werr != nil {
			return werr
		}
	}

	if c.seqpacket && len(raw) > seqpacketChunkBytes {
		for off := 0; off < len(raw); off += seqpacketChunkBytes {
			end := off + seqpacketChunkBytes
			if end > len(raw) {
				end = len(raw)
			}
			if werr := writeAll(c.uc, raw[off:end]); werr != nil {
				return werr
			}
		}
		return nil
	}

	return writeAll(c.uc, raw)
}

// Recv reads one framed JSON control message and any attached SCM_RIGHTS file
// descriptors. All received fds have FD_CLOEXEC set immediately and are closed
// automatically if any framing or truncation error occurs.
func (c *Conn) Recv() ([]byte, []*os.File, error) {
	var (
		hdrArr  [FrameHeaderBytes]byte
		readBuf []byte
		poolPtr *[]byte
	)
	if c.seqpacket {
		poolPtr = seqpacketRecvPool.Get().(*[]byte)
		readBuf = *poolPtr
		defer seqpacketRecvPool.Put(poolPtr)
	} else {
		readBuf = hdrArr[:]
	}

	oob := make([]byte, syscall.CmsgSpace(MaxControlFDs*4))
	n, oobn, flags, _, err := c.uc.ReadMsgUnix(readBuf, oob)

	var fds []*os.File
	closeFDs := func() {
		for _, f := range fds {
			if f != nil {
				_ = f.Close()
			}
		}
		fds = nil
	}

	if oobn > 0 {
		cmsgs, perr := syscall.ParseSocketControlMessage(oob[:oobn])
		if perr != nil {
			if err != nil {
				return nil, nil, err
			}
			return nil, nil, fmt.Errorf("%w: parse cmsg: %v", ErrInvalidFrame, perr)
		}
		for _, cm := range cmsgs {
			if cm.Header.Level == syscall.SOL_SOCKET && cm.Header.Type == syscall.SCM_RIGHTS {
				parsed, uerr := syscall.ParseUnixRights(&cm)
				if uerr != nil {
					closeFDs()
					if err != nil {
						return nil, nil, err
					}
					return nil, nil, fmt.Errorf("%w: parse unix rights: %v", ErrInvalidFrame, uerr)
				}
				for _, fd := range parsed {
					syscall.CloseOnExec(fd)
					fds = append(fds, os.NewFile(uintptr(fd), "helperwire-rx-fd"))
				}
			}
		}
	}

	if err != nil {
		closeFDs()
		return nil, nil, err
	}
	if n == 0 {
		closeFDs()
		return nil, nil, io.EOF
	}
	if flags&syscall.MSG_CTRUNC != 0 {
		closeFDs()
		return nil, nil, ErrControlTruncated
	}
	if flags&syscall.MSG_TRUNC != 0 {
		closeFDs()
		return nil, nil, fmt.Errorf("%w: control header truncated (MSG_TRUNC)", ErrInvalidFrame)
	}
	if len(fds) > MaxControlFDs {
		closeFDs()
		return nil, nil, fmt.Errorf("%w: %d > %d", ErrTooManyFDs, len(fds), MaxControlFDs)
	}

	if n < FrameHeaderBytes {
		if _, rerr := io.ReadFull(c.uc, readBuf[n:FrameHeaderBytes]); rerr != nil {
			closeFDs()
			return nil, nil, rerr
		}
		n = FrameHeaderBytes
	}

	length := binary.BigEndian.Uint32(readBuf[:FrameHeaderBytes])
	if length == 0 {
		closeFDs()
		return nil, nil, fmt.Errorf("%w: zero-length control frame", ErrInvalidFrame)
	}
	if int(length) > MaxControlFrameBytes {
		closeFDs()
		return nil, nil, fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, length, MaxControlFrameBytes)
	}

	gotPayload := n - FrameHeaderBytes
	if gotPayload > int(length) {
		closeFDs()
		return nil, nil, fmt.Errorf("%w: control packet payload %d exceeds declared length %d", ErrInvalidFrame, gotPayload, length)
	}

	raw := make([]byte, length)
	if gotPayload > 0 {
		copy(raw, readBuf[FrameHeaderBytes:n])
	}
	if gotPayload < int(length) {
		if _, rerr := io.ReadFull(c.uc, raw[gotPayload:]); rerr != nil {
			closeFDs()
			return nil, nil, rerr
		}
	}
	return raw, fds, nil
}

// RecvMessage reads one framed control message and unmarshals it into a Message.
// Any received file descriptors are closed automatically if unmarshaling fails.
func (c *Conn) RecvMessage() (Message, []*os.File, error) {
	raw, fds, err := c.Recv()
	if err != nil {
		return Message{}, nil, err
	}
	var msg Message
	if err := json.Unmarshal(raw, &msg); err != nil {
		for _, f := range fds {
			if f != nil {
				_ = f.Close()
			}
		}
		return Message{}, nil, fmt.Errorf("%w: decode JSON: %v", ErrInvalidFrame, err)
	}
	return msg, fds, nil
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
