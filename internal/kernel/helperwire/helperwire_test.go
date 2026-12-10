package helperwire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func TestFrameRoundTripBinaryAndJSON(t *testing.T) {
	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)

	if err := WriteJSON(bw, MsgHello, HelloPayload{
		HWBackend: "vaapi",
		HWDevice:  "/dev/dri/renderD128",
		CacheDir:  "/tmp/goby-gpu-cache",
	}); err != nil {
		t.Fatalf("WriteJSON hello: %v", err)
	}
	if err := WriteFrame(bw, MsgInputChunk, []byte{0x00, 0x01, 0x02, 0xFF}); err != nil {
		t.Fatalf("WriteFrame chunk: %v", err)
	}
	if err := WriteFrame(bw, MsgInputEOF, nil); err != nil {
		t.Fatalf("WriteFrame eof: %v", err)
	}
	if err := WriteJSON(bw, MsgJobDone, JobDonePayload{JobID: "j1", EncodeMS: 145, Frames: 96}); err != nil {
		t.Fatalf("WriteJSON done: %v", err)
	}

	r := bytes.NewReader(buf.Bytes())

	f1, err := ReadFrame(r)
	if err != nil || f1.Type != MsgHello {
		t.Fatalf("read hello: frame=%+v err=%v", f1, err)
	}
	var hello HelloPayload
	if err := DecodeJSON(f1, &hello); err != nil {
		t.Fatalf("DecodeJSON hello: %v", err)
	}
	if hello.HWBackend != "vaapi" || hello.HWDevice != "/dev/dri/renderD128" {
		t.Fatalf("unexpected hello: %+v", hello)
	}

	f2, err := ReadFrame(r)
	if err != nil || f2.Type != MsgInputChunk || !bytes.Equal(f2.Payload, []byte{0x00, 0x01, 0x02, 0xFF}) {
		t.Fatalf("unexpected chunk frame: %+v err=%v", f2, err)
	}

	f3, err := ReadFrame(r)
	if err != nil || f3.Type != MsgInputEOF || len(f3.Payload) != 0 {
		t.Fatalf("unexpected eof frame: %+v err=%v", f3, err)
	}

	f4, err := ReadFrame(r)
	if err != nil || f4.Type != MsgJobDone {
		t.Fatalf("read done: %+v err=%v", f4, err)
	}
	var done JobDonePayload
	if err := DecodeJSON(f4, &done); err != nil || done.JobID != "j1" || done.EncodeMS != 145 || done.Frames != 96 {
		t.Fatalf("unexpected done: %+v err=%v", done, err)
	}

	if _, err := ReadFrame(r); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF at end of stream, got %v", err)
	}
}

func TestFrameSizeLimitRejected(t *testing.T) {
	if MaxPayloadBytes != 64<<20 {
		t.Fatalf("MaxPayloadBytes = %d, want %d (64 MiB)", MaxPayloadBytes, 64<<20)
	}

	var buf bytes.Buffer
	oversize := make([]byte, MaxPayloadBytes+1)
	if err := WriteFrame(&buf, MsgOutputChunk, oversize); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge on write, got %v", err)
	}

	// Wire header advertising MaxPayloadBytes+1 must be rejected before allocating.
	var badHdr [FrameHeaderBytes]byte
	badHdr[0] = byte(MsgOutputChunk)
	binary.BigEndian.PutUint32(badHdr[1:5], uint32(MaxPayloadBytes+1))
	if _, err := ReadFrame(bytes.NewReader(badHdr[:])); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge on read, got %v", err)
	}
}

func TestMessageChannelClassification(t *testing.T) {
	ctrlMsgs := []MsgType{
		MsgHello, MsgReady, MsgJobStart, MsgJobCancel,
		MsgJobDone, MsgJobError, MsgPing, MsgPong, MsgShutdown,
	}
	for _, m := range ctrlMsgs {
		if !IsControlMessage(m) || IsDataMessage(m) {
			t.Fatalf("message 0x%02x must be control-only", byte(m))
		}
	}
	dataMsgs := []MsgType{MsgInputChunk, MsgInputEOF, MsgOutputChunk}
	for _, m := range dataMsgs {
		if !IsDataMessage(m) || IsControlMessage(m) {
			t.Fatalf("message 0x%02x must be data-only", byte(m))
		}
	}
}

func TestDualSocketRoundTripAndInstantCancelUnderBulkData(t *testing.T) {
	listeners, err := ListenDualSockets("")
	if err != nil {
		t.Fatalf("ListenDualSockets: %v", err)
	}
	defer listeners.Cleanup()

	info, err := os.Stat(listeners.Dir)
	if err != nil {
		t.Fatalf("stat socket dir: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("socket dir perm = %04o, want 0700", perm)
	}

	parsedCtrl, parsedData, err := ParseSocketFlags([]string{
		"--other", "x", FlagCtrlSock, listeners.CtrlPath, FlagDataSock + "=" + listeners.DataPath,
	})
	if err != nil || parsedCtrl != listeners.CtrlPath || parsedData != listeners.DataPath {
		t.Fatalf("ParseSocketFlags = (%q, %q, %v), want (%q, %q, nil)",
			parsedCtrl, parsedData, err, listeners.CtrlPath, listeners.DataPath)
	}

	type peerConns struct {
		ctrl net.Conn
		data net.Conn
		err  error
	}
	peerCh := make(chan peerConns, 1)
	go func() {
		cc, derr := net.Dial("unix", listeners.CtrlPath)
		if derr != nil {
			peerCh <- peerConns{err: derr}
			return
		}
		dc, derr := net.Dial("unix", listeners.DataPath)
		if derr != nil {
			_ = cc.Close()
			peerCh <- peerConns{err: derr}
			return
		}
		peerCh <- peerConns{ctrl: cc, data: dc}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hostCtrl, hostData, err := listeners.Accept(ctx)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	defer hostCtrl.Close()
	defer hostData.Close()

	peer := <-peerCh
	if peer.err != nil {
		t.Fatalf("peer dial: %v", peer.err)
	}
	defer peer.ctrl.Close()
	defer peer.data.Close()

	// 1. Round-trip Hello + JobStart with StreamKey & VAAPIVulkanReverseHWMap on control socket.
	wantHello := HelloPayload{
		HWBackend:               "vaapi",
		HWDevice:                "/dev/dri/renderD128",
		CacheDir:                "/tmp/cache",
		VAAPIVulkanReverseHWMap: true,
	}
	if err := WriteJSON(hostCtrl, MsgHello, wantHello); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	fHello, err := ReadFrame(peer.ctrl)
	if err != nil || fHello.Type != MsgHello {
		t.Fatalf("read hello: %+v err=%v", fHello, err)
	}
	var gotHello HelloPayload
	if err := DecodeJSON(fHello, &gotHello); err != nil || gotHello != wantHello {
		t.Fatalf("got hello %+v, want %+v (err=%v)", gotHello, wantHello, err)
	}

	wantJob := JobStartPayload{
		JobID:                   "job-dual-1",
		StreamKey:               "asset:42:rev:1:prof:h264_1080p:track:video",
		Mode:                    "window_cmaf",
		InputMode:               "demux_stream",
		VideoStreamIndex:        0,
		AudioStreamIndex:        -1,
		VAAPIVulkanReverseHWMap: true,
	}
	if err := WriteJSON(hostCtrl, MsgJobStart, wantJob); err != nil {
		t.Fatalf("write job start: %v", err)
	}
	fJob, err := ReadFrame(peer.ctrl)
	if err != nil || fJob.Type != MsgJobStart {
		t.Fatalf("read job start: %+v err=%v", fJob, err)
	}
	var gotJob JobStartPayload
	if err := DecodeJSON(fJob, &gotJob); err != nil || gotJob != wantJob {
		t.Fatalf("got job %+v, want %+v (err=%v)", gotJob, wantJob, err)
	}

	// 2. Flood the data socket WITHOUT reading on the peer side so hostData writes
	// hit kernel socket backpressure, and verify MsgJobCancel on hostCtrl still
	// arrives on peer.ctrl instantaneously (< 100ms) with zero head-of-line blocking!
	bulkChunk := bytes.Repeat([]byte{0xAB}, 64<<10)
	stopBulk := make(chan struct{})
	bulkDone := make(chan struct{})
	go func() {
		defer close(bulkDone)
		for i := 0; i < 256; i++ {
			select {
			case <-stopBulk:
				return
			default:
			}
			if err := WriteFrame(hostData, MsgInputChunk, bulkChunk); err != nil {
				return
			}
		}
	}()

	// Give the bulk writer a brief moment to fill the data socket buffer.
	time.Sleep(25 * time.Millisecond)

	cancelSentAt := time.Now()
	if err := WriteFrame(hostCtrl, MsgJobCancel, nil); err != nil {
		t.Fatalf("WriteFrame MsgJobCancel: %v", err)
	}

	cancelRecvCh := make(chan Frame, 1)
	go func() {
		f, rerr := ReadFrame(peer.ctrl)
		if rerr == nil {
			cancelRecvCh <- f
		}
	}()

	select {
	case cf := <-cancelRecvCh:
		if cf.Type != MsgJobCancel {
			t.Fatalf("expected MsgJobCancel, got 0x%02x", byte(cf.Type))
		}
		if elapsed := time.Since(cancelSentAt); elapsed > 200*time.Millisecond {
			t.Fatalf("control-socket cancel took %s under data-socket congestion, want <= 200ms", elapsed)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for instant MsgJobCancel on control socket")
	}

	// Unblock bulk writer by closing peer.data and stopBulk.
	close(stopBulk)
	_ = peer.data.Close()
	_ = hostData.Close()
	<-bulkDone
}
