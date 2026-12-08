//go:build linux

package avdiag

import (
	"bytes"
	"context"
	"errors"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	maxProgressLine = 4096
	maxStderrTail   = 64 * 1024
)

type generatedBoundsInputPart struct {
	reader *io.SectionReader
	sum    hash.Hash
}

type generatedBoundsInput struct {
	ctx   context.Context
	parts []generatedBoundsInputPart
	part  int
	bytes int64
	eof   bool
}

func (r *generatedBoundsInput) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(data) == 0 {
		return 0, nil
	}
	for r.part < len(r.parts) {
		part := &r.parts[r.part]
		n, err := part.reader.Read(data)
		if n != 0 {
			if part.sum != nil {
				_, _ = part.sum.Write(data[:n])
			}
			r.bytes += int64(n)
		}
		if err == io.EOF {
			r.part++
			if n != 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
	r.eof = true
	return 0, io.EOF
}

func transcodeSourceUnchanged(input *os.File, before os.FileInfo) bool {
	after, err := input.Stat()
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return false
	}
	a, ok := before.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	b, ok := after.Sys().(*syscall.Stat_t)
	return ok && a.Ctim == b.Ctim
}

func resolveExecutable(path string) (string, error) {
	if path == "" || strings.ContainsAny(path, "\x00\r\n") {
		return "", transcode.ErrStart
	}
	executable, err := exec.LookPath(path)
	if err != nil || !filepath.IsAbs(executable) {
		return "", transcode.ErrStart
	}
	return executable, nil
}

func emptyOutputDirectory(directory string) bool {
	if !filepath.IsAbs(directory) || strings.ContainsAny(directory, "\x00\r\n") {
		return false
	}
	before, err := os.Lstat(directory)
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return false
	}
	dir, err := os.Open(directory)
	if err != nil {
		return false
	}
	defer dir.Close()
	after, err := dir.Stat()
	if err != nil || !os.SameFile(before, after) {
		return false
	}
	_, err = dir.Readdirnames(1)
	return errors.Is(err, io.EOF)
}

func processEnvironment() []string {
	env := os.Environ()
	filtered := make([]string, 0, len(env)+1)
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "PATH", "LANG", "LANGUAGE", "TZ", "TMPDIR", "TMP", "TEMP", "LD_LIBRARY_PATH",
			"LC_ALL", "LC_ADDRESS", "LC_COLLATE", "LC_CTYPE", "LC_IDENTIFICATION", "LC_MEASUREMENT",
			"LC_MESSAGES", "LC_MONETARY", "LC_NAME", "LC_NUMERIC", "LC_PAPER", "LC_TELEPHONE", "LC_TIME",
			"LIBVA_DRIVER_NAME", "LIBVA_DRIVERS_PATH", "LIBVA_MESSAGING_LEVEL",
			"ONEVPL_SEARCH_PATH", "MFX_HOME", "MFX_LOAD_PLUGINS",
			"CUDA_VISIBLE_DEVICES", "CUDA_DEVICE_ORDER", "CUDA_CACHE_DISABLE", "CUDA_CACHE_MAXSIZE", "CUDA_CACHE_PATH",
			"NVIDIA_VISIBLE_DEVICES", "NVIDIA_DRIVER_CAPABILITIES", "XDG_RUNTIME_DIR", "XDG_CACHE_HOME":
			filtered = append(filtered, entry)
		}
	}
	return append(filtered, "AV_LOG_FORCE_NOCOLOR=1")
}

func waitWithoutReaping(pid int) error {
	var info [16]uint64
	const pPID = 1
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&info[0])),
			syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
	}
}

func runRetiredProcessGroup(ctx context.Context, cmd *exec.Cmd) (runErr, waitErr, signalErr error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	var groupMu sync.Mutex
	retired := false
	cmd.Cancel = func() error {
		groupMu.Lock()
		defer groupMu.Unlock()
		if retired {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	runErr = media.RunProcessWithRetirement(ctx, cmd, func() error {
		waitErr = waitWithoutReaping(cmd.Process.Pid)
		groupMu.Lock()
		defer groupMu.Unlock()
		if !errors.Is(waitErr, syscall.ECHILD) {
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				signalErr = err
			}
		}
		retired = true
		return errors.Join(waitErr, signalErr)
	})
	return runErr, waitErr, signalErr
}

type progressWriter struct {
	line   [maxProgressLine]byte
	length int
	cancel context.CancelFunc
	err    error
}

func (w *progressWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	for i, char := range p {
		if char == '\n' {
			if !w.consumeLine() {
				w.fail()
				return i + 1, w.err
			}
			w.length = 0
			continue
		}
		if w.length == len(w.line) {
			w.fail()
			return i, w.err
		}
		w.line[w.length] = char
		w.length++
	}
	return len(p), nil
}

func (w *progressWriter) fail() {
	w.err = transcode.ErrProgress
	if w.cancel != nil {
		w.cancel()
	}
}

func (w *progressWriter) finish() {
	if w.err == nil && w.length > 0 && !w.consumeLine() {
		w.fail()
	}
	w.length = 0
}

func (w *progressWriter) consumeLine() bool {
	line := strings.TrimSuffix(string(w.line[:w.length]), "\r")
	if line == "" {
		return true
	}
	key, value, ok := strings.Cut(line, "=")
	if !ok {
		return false
	}
	switch key {
	case "out_time_us":
		if value == "N/A" {
			return true
		}
		microseconds, err := strconv.ParseInt(value, 10, 64)
		limit := int64(maxDurationTicks/10 + 10_000_000)
		if err != nil || microseconds > limit {
			return false
		}
	case "total_size":
		if value == "N/A" {
			return true
		}
		bytesVal, err := strconv.ParseInt(value, 10, 64)
		if err != nil || bytesVal < 0 {
			return false
		}
	case "progress":
		if value != "continue" && value != "end" {
			return false
		}
	}
	return true
}

type stderrTail struct {
	buffer []byte
	failed bool
	cancel context.CancelFunc
}

func (w *stderrTail) Write(p []byte) (int, error) {
	n := len(p)
	prefix := w.buffer
	if len(prefix) > 128 {
		prefix = prefix[len(prefix)-128:]
	}
	scan := append(append([]byte(nil), prefix...), p...)
	if bytes.Contains(scan, []byte("[fatal]")) ||
		bytes.Contains(scan, []byte("No space left on device")) || bytes.Contains(scan, []byte("Input/output error")) ||
		bytes.Contains(scan, []byte("Error writing trailer")) || bytes.Contains(scan, []byte("Error muxing")) ||
		bytes.Contains(scan, []byte("Error writing packet")) || bytes.Contains(scan, []byte("Error closing file")) {
		w.failed = true
		if w.cancel != nil {
			w.cancel()
		}
	}
	if n >= maxStderrTail {
		w.buffer = append(w.buffer[:0], p[n-maxStderrTail:]...)
		return n, nil
	}
	if len(w.buffer)+n > maxStderrTail {
		keep := maxStderrTail - n
		copy(w.buffer, w.buffer[len(w.buffer)-keep:])
		w.buffer = w.buffer[:keep]
	}
	w.buffer = append(w.buffer, p...)
	return n, nil
}
