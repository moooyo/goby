package helperwire

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const envTestHelperwireChild = "GO_WANT_HELPERWIRE_CHILD"

func TestHelperwireInheritedChildSubprocess(t *testing.T) {
	if os.Getenv(envTestHelperwireChild) != "1" {
		return
	}
	conn, err := OpenInheritedConn()
	if err != nil {
		os.Exit(10)
	}
	defer conn.Close()

	msg, fds, err := conn.RecvMessage()
	if err != nil || msg.Op != OpRun || len(fds) != 2 {
		os.Exit(11)
	}
	defer fds[0].Close()
	defer fds[1].Close()

	// Verify FD_CLOEXEC is set on received descriptors.
	for _, f := range fds {
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFD, 0)
		if errno != 0 || flags&syscall.FD_CLOEXEC == 0 {
			os.Exit(12)
		}
	}

	// Read via pread (ReadAt) on fd[0] and write transformed bytes to pipe fd[1].
	buf := make([]byte, 16)
	n, err := fds[0].ReadAt(buf, 6)
	if err != nil && !errors.Is(err, io.EOF) {
		os.Exit(13)
	}
	if _, err := fds[1].Write(append([]byte("ECHO:"), buf[:n]...)); err != nil {
		os.Exit(14)
	}
	_ = fds[1].Close()

	if err := conn.Send(Message{
		Op:     OpDone,
		ID:     msg.ID,
		JobID:  "child-job-1",
		Frames: 1,
		Result: json.RawMessage(`{"bytes":` + string(rune('0'+n)) + `}`),
	}); err != nil {
		os.Exit(15)
	}
	os.Exit(0)
}

func TestSocketPairTaggedEnvelopeRoundTrip(t *testing.T) {
	parent, childFile, err := NewSocketPair()
	if err != nil {
		t.Fatalf("NewSocketPair: %v", err)
	}
	defer parent.Close()
	childFD, err := syscall.Dup(int(childFile.Fd()))
	if err != nil {
		_ = childFile.Close()
		t.Fatalf("Dup: %v", err)
	}
	_ = childFile.Close()
	child, err := OpenFDConn(childFD)
	if err != nil {
		t.Fatalf("OpenFDConn(dup): %v", err)
	}
	defer child.Close()

	// 1. Hello
	wantHello := Message{
		Op:        OpHello,
		Lane:      LaneInteractive,
		HWBackend: "vaapi",
		HWDevice:  "/dev/dri/renderD128",
		CacheDir:  "/tmp/goby-gpu-cache",
	}
	if err := parent.Send(wantHello); err != nil {
		t.Fatalf("Send hello: %v", err)
	}
	rawHello, fds, err := child.Recv()
	if err != nil || len(fds) != 0 {
		t.Fatalf("Recv hello: fds=%d err=%v", len(fds), err)
	}
	if !strings.Contains(string(rawHello), `"op":"hello"`) || !strings.Contains(string(rawHello), `"lane":"interactive"`) {
		t.Fatalf("unexpected raw hello JSON: %s", string(rawHello))
	}
	var gotHello Message
	if err := json.Unmarshal(rawHello, &gotHello); err != nil {
		t.Fatalf("unmarshal hello: %v", err)
	}
	if gotHello.Op != OpHello || gotHello.Lane != LaneInteractive ||
		gotHello.HWBackend != "vaapi" || gotHello.HWDevice != "/dev/dri/renderD128" {
		t.Fatalf("got hello %+v, want %+v", gotHello, wantHello)
	}

	// 2. Ready
	wantReady := Message{
		Op:            OpReady,
		PID:           4242,
		HWBackend:     "vaapi",
		HWDevice:      "/dev/dri/renderD128",
		HWContextWarm: true,
		LibavVersion:  "libavcodec 61.19",
		SupportedJobs: []string{JobKindTranscode, JobKindProbe, JobKindBuildBIF},
	}
	if err := child.Send(wantReady); err != nil {
		t.Fatalf("Send ready: %v", err)
	}
	gotReadyMsg, fds, err := parent.RecvMessage()
	if err != nil || len(fds) != 0 {
		t.Fatalf("RecvMessage ready: fds=%d err=%v", len(fds), err)
	}
	gotReady := gotReadyMsg.ReadyPayload()
	if gotReady.PID != 4242 || !gotReady.HWContextWarm || len(gotReady.SupportedJobs) != 3 {
		t.Fatalf("unexpected ready payload: %+v", gotReady)
	}

	// 3. Run + Cancel + Done + Err + Ping/Pong + Shutdown
	specJSON, err := json.Marshal(JobStartPayload{
		JobID:            "j-1",
		StreamKey:        "a1:r1:h264:video",
		Mode:             "window_cmaf",
		InputMode:        "local_file",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		SourceHDR:        "dolbyvision",
		DVProfile:        8,
		DVBLCompatID:     1,
	})
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	if !strings.Contains(string(specJSON), `"dv_profile":8`) || !strings.Contains(string(specJSON), `"dv_bl_compat_id":1`) {
		t.Fatalf("expected dv_profile and dv_bl_compat_id in spec JSON, got: %s", string(specJSON))
	}
	if err := parent.Send(Message{
		Op:        OpRun,
		ID:        7,
		Kind:      JobKindTranscode,
		JobID:     "j-1",
		StreamKey: "a1:r1:h264:video",
		FDs:       []string{FDRoleIn, FDRoleOut},
		Spec:      specJSON,
	}); err != nil {
		t.Fatalf("Send run: %v", err)
	}
	gotRun, _, err := child.RecvMessage()
	if err != nil || gotRun.Op != OpRun || gotRun.ID != 7 || gotRun.Kind != JobKindTranscode ||
		gotRun.JobID != "j-1" || gotRun.StreamKey != "a1:r1:h264:video" || len(gotRun.FDs) != 2 {
		t.Fatalf("unexpected run msg: %+v err=%v", gotRun, err)
	}
	var decodedSpec JobStartPayload
	if err := json.Unmarshal(gotRun.Spec, &decodedSpec); err != nil || decodedSpec.JobID != "j-1" || decodedSpec.DVProfile != 8 || decodedSpec.DVBLCompatID != 1 {
		t.Fatalf("unexpected run spec: %+v err=%v", decodedSpec, err)
	}

	if err := parent.Send(Message{Op: OpCancel, ID: 7}); err != nil {
		t.Fatalf("Send cancel: %v", err)
	}
	gotCancel, _, err := child.RecvMessage()
	if err != nil || gotCancel.Op != OpCancel || gotCancel.ID != 7 {
		t.Fatalf("unexpected cancel: %+v err=%v", gotCancel, err)
	}

	seekSpecJSON, err := json.Marshal(SeekSpec{
		StartMS:         12000,
		StartSeg:        3,
		SegmentCount:    4,
		SeekEpoch:       2,
		SeekAnchorMS:    12000,
		TotalDurationMS: 60000,
		SegmentGridMS:   4000,
	})
	if err != nil {
		t.Fatalf("marshal seek spec: %v", err)
	}
	if err := parent.Send(Message{Op: OpSeek, ID: 7, Spec: seekSpecJSON}); err != nil {
		t.Fatalf("Send seek: %v", err)
	}
	gotSeek, _, err := child.RecvMessage()
	if err != nil || gotSeek.Op != OpSeek || gotSeek.ID != 7 {
		t.Fatalf("unexpected seek: %+v err=%v", gotSeek, err)
	}
	var decodedSeek SeekSpec
	if err := json.Unmarshal(gotSeek.Spec, &decodedSeek); err != nil || decodedSeek.StartMS != 12000 || decodedSeek.StartSeg != 3 || decodedSeek.SeekEpoch != 2 || decodedSeek.SegmentGridMS != 4000 {
		t.Fatalf("unexpected seek spec: %+v err=%v", decodedSeek, err)
	}

	if err := child.Send(Message{Op: OpDone, ID: 7, JobID: "j-1", Canceled: true, EncodeMS: 12, Frames: 5, Result: json.RawMessage(`{"ok":true}`)}); err != nil {
		t.Fatalf("Send done: %v", err)
	}
	gotDone, _, err := parent.RecvMessage()
	if err != nil || gotDone.Op != OpDone || !gotDone.Canceled || gotDone.Frames != 5 || string(gotDone.Result) != `{"ok":true}` {
		t.Fatalf("unexpected done: %+v err=%v", gotDone, err)
	}

	// Verify unknown fields from Rust (such as legacy fallback_ok) are ignored cleanly.
	if err := child.Send(json.RawMessage(`{"op":"err","id":8,"job_id":"j-2","code":"unsupported","message":"nope","fallback_ok":true}`)); err != nil {
		t.Fatalf("Send err: %v", err)
	}
	gotErr, _, err := parent.RecvMessage()
	if err != nil || gotErr.Op != OpErr || gotErr.ID != 8 || gotErr.Code != "unsupported" || gotErr.Message != "nope" {
		t.Fatalf("unexpected err msg: %+v err=%v", gotErr, err)
	}

	if err := parent.Send(Message{Op: OpPing}); err != nil {
		t.Fatalf("Send ping: %v", err)
	}
	gotPing, _, err := child.RecvMessage()
	if err != nil || gotPing.Op != OpPing {
		t.Fatalf("unexpected ping: %+v err=%v", gotPing, err)
	}
	if err := child.Send(Message{Op: OpPong}); err != nil {
		t.Fatalf("Send pong: %v", err)
	}
	gotPong, _, err := parent.RecvMessage()
	if err != nil || gotPong.Op != OpPong {
		t.Fatalf("unexpected pong: %+v err=%v", gotPong, err)
	}

	if err := parent.Send(Message{Op: OpShutdown}); err != nil {
		t.Fatalf("Send shutdown: %v", err)
	}
	gotShutdown, _, err := child.RecvMessage()
	if err != nil || gotShutdown.Op != OpShutdown {
		t.Fatalf("unexpected shutdown: %+v err=%v", gotShutdown, err)
	}
}

func TestSendRecvSCMRightsFileAndPipes(t *testing.T) {
	parent, childFile, err := NewSocketPair()
	if err != nil {
		t.Fatalf("NewSocketPair: %v", err)
	}
	defer parent.Close()
	childFD, err := syscall.Dup(int(childFile.Fd()))
	if err != nil {
		_ = childFile.Close()
		t.Fatalf("Dup: %v", err)
	}
	_ = childFile.Close()
	child, err := OpenFDConn(childFD)
	if err != nil {
		t.Fatalf("OpenFDConn: %v", err)
	}
	defer child.Close()

	// 1 FD: read-only file passed for pread.
	tmpFile := filepath.Join(t.TempDir(), "media.bin")
	content := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if err := os.WriteFile(tmpFile, content, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	roFile, err := os.Open(tmpFile)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer roFile.Close()

	if err := parent.Send(Message{Op: OpRun, ID: 1, Kind: JobKindProbe, FDs: []string{FDRoleIn}}, roFile); err != nil {
		t.Fatalf("Send 1 fd: %v", err)
	}
	msg1, fds1, err := child.RecvMessage()
	if err != nil || msg1.ID != 1 || len(fds1) != 1 {
		t.Fatalf("Recv 1 fd: msg=%+v fds=%d err=%v", msg1, len(fds1), err)
	}
	defer fds1[0].Close()

	assertFDCloseOnExec(t, fds1[0])
	buf := make([]byte, 10)
	n, err := fds1[0].ReadAt(buf, 10)
	if err != nil || n != 10 || string(buf) != "ABCDEFGHIJ" {
		t.Fatalf("ReadAt on received fd = (%q, %v), want ABCDEFGHIJ", string(buf[:n]), err)
	}

	// 2 FDs: os.Pipe streaming in + out.
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("in Pipe: %v", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		t.Fatalf("out Pipe: %v", err)
	}

	if err := parent.Send(Message{Op: OpRun, ID: 2, Kind: JobKindTranscode, FDs: []string{FDRoleIn, FDRoleOut}}, inR, outW); err != nil {
		t.Fatalf("Send 2 fds: %v", err)
	}
	_ = inR.Close()
	_ = outW.Close()

	msg2, fds2, err := child.RecvMessage()
	if err != nil || msg2.ID != 2 || len(fds2) != 2 {
		t.Fatalf("Recv 2 fds: msg=%+v fds=%d err=%v", msg2, len(fds2), err)
	}
	defer fds2[0].Close()
	defer fds2[1].Close()

	assertFDCloseOnExec(t, fds2[0])
	assertFDCloseOnExec(t, fds2[1])

	go func() {
		_, _ = inW.Write([]byte("stream-payload"))
		_ = inW.Close()
	}()
	inData, err := io.ReadAll(fds2[0])
	if err != nil || string(inData) != "stream-payload" {
		t.Fatalf("child read in pipe = (%q, %v)", string(inData), err)
	}
	if _, err := fds2[1].Write([]byte("encoded-cmaf")); err != nil {
		t.Fatalf("child write out pipe: %v", err)
	}
	_ = fds2[1].Close()

	outData, err := io.ReadAll(outR)
	_ = outR.Close()
	if err != nil || string(outData) != "encoded-cmaf" {
		t.Fatalf("parent read out pipe = (%q, %v)", string(outData), err)
	}
}

func TestOpenInheritedConnAcrossSubprocess(t *testing.T) {
	parent, childFile, err := NewSocketPair()
	if err != nil {
		t.Fatalf("NewSocketPair: %v", err)
	}
	defer parent.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperwireInheritedChildSubprocess$")
	cmd.Env = append(os.Environ(), envTestHelperwireChild+"=1")
	cmd.ExtraFiles = []*os.File{childFile}
	if err := cmd.Start(); err != nil {
		_ = childFile.Close()
		t.Fatalf("cmd.Start: %v", err)
	}
	_ = childFile.Close()

	tmpFile := filepath.Join(t.TempDir(), "input.mkv")
	if err := os.WriteFile(tmpFile, []byte("HEADERhello-fd"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	inFile, err := os.Open(tmpFile)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer inFile.Close()

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe: %v", err)
	}
	defer outR.Close()

	if err := parent.Send(Message{
		Op:   OpRun,
		ID:   99,
		Kind: JobKindProbe,
		FDs:  []string{FDRoleIn, FDRoleOut},
	}, inFile, outW); err != nil {
		_ = outW.Close()
		t.Fatalf("Send: %v", err)
	}
	_ = outW.Close()

	gotOut, err := io.ReadAll(outR)
	if err != nil {
		t.Fatalf("read out pipe: %v", err)
	}
	if string(gotOut) != "ECHO:hello-fd" {
		t.Fatalf("out pipe = %q, want ECHO:hello-fd", string(gotOut))
	}

	doneMsg, fds, err := parent.RecvMessage()
	if err != nil || len(fds) != 0 {
		t.Fatalf("RecvMessage done: fds=%d err=%v", len(fds), err)
	}
	if doneMsg.Op != OpDone || doneMsg.ID != 99 || doneMsg.JobID != "child-job-1" {
		t.Fatalf("unexpected doneMsg: %+v", doneMsg)
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("child exited with error: %v", err)
	}
}

func TestFrameAndFDLimitsRejected(t *testing.T) {
	if MaxControlFrameBytes != 1<<20 {
		t.Fatalf("MaxControlFrameBytes = %d, want %d", MaxControlFrameBytes, 1<<20)
	}
	if MaxControlFDs != 3 {
		t.Fatalf("MaxControlFDs = %d, want 3", MaxControlFDs)
	}

	parent, childFile, err := NewSocketPair()
	if err != nil {
		t.Fatalf("NewSocketPair: %v", err)
	}
	defer parent.Close()
	childFD, err := syscall.Dup(int(childFile.Fd()))
	if err != nil {
		_ = childFile.Close()
		t.Fatalf("Dup: %v", err)
	}
	_ = childFile.Close()
	child, err := OpenFDConn(childFD)
	if err != nil {
		t.Fatalf("OpenFDConn: %v", err)
	}
	defer child.Close()

	// Oversized Send must be rejected before writing.
	oversize := Message{Op: OpRun, Message: string(bytes.Repeat([]byte("a"), MaxControlFrameBytes))}
	if err := parent.Send(oversize); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversize Send err = %v, want ErrFrameTooLarge", err)
	}

	// 3 FDs ("in", "out", "arena") must succeed over SCM_RIGHTS.
	r1, w1, _ := os.Pipe()
	r2, w2, _ := os.Pipe()
	defer r1.Close()
	defer w1.Close()
	defer r2.Close()
	defer w2.Close()
	arenaFile, err := os.CreateTemp(t.TempDir(), "arena-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	defer arenaFile.Close()

	if err := parent.Send(Message{Op: OpRun, ID: 7, FDs: []string{FDRoleIn, FDRoleOut, FDRoleArena}}, r1, w2, arenaFile); err != nil {
		t.Fatalf("3-fd Send failed: %v", err)
	}
	rxMsg, rxFDs, err := child.RecvMessage()
	if err != nil {
		t.Fatalf("3-fd RecvMessage: %v", err)
	}
	for _, f := range rxFDs {
		assertFDCloseOnExec(t, f)
		_ = f.Close()
	}
	if len(rxFDs) != 3 || len(rxMsg.FDs) != 3 || rxMsg.FDs[2] != FDRoleArena {
		t.Fatalf("3-fd RecvMessage got fds=%d roles=%v", len(rxFDs), rxMsg.FDs)
	}

	// Too many FDs (> MaxControlFDs) on Send must be rejected.
	if err := parent.Send(Message{Op: OpRun}, r1, w1, r2, w2); !errors.Is(err, ErrTooManyFDs) {
		t.Fatalf("4-fd Send err = %v, want ErrTooManyFDs", err)
	}

	// Oversized header on wire must be rejected on Recv before allocating.
	var badHdr [FrameHeaderBytes]byte
	binary.BigEndian.PutUint32(badHdr[:], uint32(MaxControlFrameBytes+1))
	if _, err := parent.uc.Write(badHdr[:]); err != nil {
		t.Fatalf("write bad hdr: %v", err)
	}
	if _, _, err := child.Recv(); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversize Recv err = %v, want ErrFrameTooLarge", err)
	}
}

func assertFDCloseOnExec(t *testing.T, f *os.File) {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatalf("fcntl F_GETFD: %v", errno)
	}
	if flags&syscall.FD_CLOEXEC == 0 {
		t.Fatalf("expected FD_CLOEXEC set on received fd %d", f.Fd())
	}
}
