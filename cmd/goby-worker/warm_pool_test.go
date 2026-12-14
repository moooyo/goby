package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const (
	envWantWarmHelper        = "GO_WANT_WARM_HELPER"
	envWarmHelperLog         = "GO_WARM_HELPER_LOG"
	envWarmHelperFailFile    = "GO_WARM_HELPER_FAIL_FILE"
	envWarmHelperAttemptFile = "GO_WARM_HELPER_ATTEMPT_FILE"
)

// TestWarmHelperSubprocess acts as a real helperwire-speaking resident GPU
// helper subprocess when invoked with GO_WANT_WARM_HELPER=1.
func TestWarmHelperSubprocess(t *testing.T) {
	if os.Getenv(envWantWarmHelper) != "1" {
		return
	}
	os.Exit(runTestWarmHelperProcess())
}

func runTestWarmHelperProcess() int {
	if failFile := os.Getenv(envWarmHelperFailFile); failFile != "" {
		if raw, rerr := os.ReadFile(failFile); rerr == nil {
			rem, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if perr == nil && rem > 0 {
				_ = os.WriteFile(failFile, []byte(strconv.Itoa(rem-1)), 0o600)
				if attFile := os.Getenv(envWarmHelperAttemptFile); attFile != "" {
					if f, oerr := os.OpenFile(attFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); oerr == nil {
						_, _ = fmt.Fprintf(f, "fail %d\n", rem)
						_ = f.Close()
					}
				}
				return 77
			}
			if perr == nil && rem == 0 {
				if attFile := os.Getenv(envWarmHelperAttemptFile); attFile != "" {
					if f, oerr := os.OpenFile(attFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); oerr == nil {
						_, _ = fmt.Fprintf(f, "ok %d\n", os.Getpid())
						_ = f.Close()
					}
				}
			}
		}
	}

	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		return 1
	}
	defer conn.Close()

	hello, initFDs, err := conn.RecvMessage()
	for _, f := range initFDs {
		_ = f.Close()
	}
	if err != nil || hello.Op != helperwire.OpHello {
		return 2
	}

	if err := conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     hello.HWBackend,
		HWDevice:      hello.HWDevice,
		HWContextWarm: true,
		LibavVersion:  "test-warm-helper/2.0",
		SupportedJobs: []string{helperwire.JobKindTranscode},
	}); err != nil {
		return 4
	}

	type inMsg struct {
		msg helperwire.Message
		fds []*os.File
		err error
	}
	ctrlCh := make(chan inMsg, 64)
	go func() {
		for {
			m, rxFDs, rerr := conn.RecvMessage()
			ctrlCh <- inMsg{msg: m, fds: rxFDs, err: rerr}
			if rerr != nil {
				close(ctrlCh)
				return
			}
		}
	}()

	logPath := os.Getenv(envWarmHelperLog)
	recordJob := func(jobID string) {
		if logPath == "" {
			return
		}
		f, oerr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if oerr != nil {
			return
		}
		_, _ = fmt.Fprintf(f, "%s %d\n", jobID, os.Getpid())
		_ = f.Close()
	}

	closeAll := func(fds []*os.File) {
		for _, f := range fds {
			if f != nil {
				_ = f.Close()
			}
		}
	}

	for item := range ctrlCh {
		if item.err != nil {
			closeAll(item.fds)
			return 0
		}
		switch item.msg.Op {
		case helperwire.OpShutdown:
			closeAll(item.fds)
			return 0
		case helperwire.OpPing:
			closeAll(item.fds)
			if err := conn.Send(helperwire.Message{Op: helperwire.OpPong}); err != nil {
				return 5
			}
		case helperwire.OpCancel:
			closeAll(item.fds)
			// Safe no-op if a stale frame arrives after a job already completed.
		case helperwire.OpRun:
			var inFD, outFD *os.File
			for i, role := range item.msg.FDs {
				if i >= len(item.fds) {
					break
				}
				switch role {
				case helperwire.FDRoleIn:
					inFD = item.fds[i]
				case helperwire.FDRoleOut:
					outFD = item.fds[i]
				}
			}
			closeJobFDs := func() {
				if inFD != nil {
					_ = inFD.Close()
					inFD = nil
				}
				if outFD != nil {
					_ = outFD.Close()
					outFD = nil
				}
			}

			var job helperwire.JobStartPayload
			if err := json.Unmarshal(item.msg.Spec, &job); err != nil {
				closeJobFDs()
				_ = conn.Send(helperwire.Message{
					Op:      helperwire.OpErr,
					ID:      item.msg.ID,
					Code:    "invalid_job",
					Message: err.Error(),
				})
				continue
			}
			recordJob(job.JobID)

			switch {
			case strings.HasPrefix(job.JobID, "unsupported-"):
				closeJobFDs()
				if err := conn.Send(helperwire.Message{
					Op:         helperwire.OpErr,
					ID:         item.msg.ID,
					JobID:      job.JobID,
					Code:       "unsupported",
					Message:    "requested pipeline not supported by helper",
					FallbackOK: true,
				}); err != nil {
					return 6
				}

			case strings.HasPrefix(job.JobID, "preemit-crash-always-"):
				// Crash abruptly before writing any mediaframe bytes.
				return 139

			case strings.HasPrefix(job.JobID, "preemit-crash-once-") && !strings.Contains(job.JobID, "-r"):
				// Crash on the initial attempt before emitting any output; retry (-rN) succeeds.
				return 139

			case strings.HasPrefix(job.JobID, "crash-"):
				// Emit an init chunk then crash abruptly mid-job.
				initSeg, _, err := buildTestHelperSyntheticCMAF(job.Mode == modeAudioCMAF, job.StartMS, 1, 4000)
				if err == nil && outFD != nil {
					fw := mediaframe.NewWriter(outFD)
					_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, initSeg)
				}
				// The control socket can close before the consumer reads the
				// data pipe. In the recovery test, crash only after the parent
				// confirms delivery, or a valid pre-output retry kills slot 2.
				if path := os.Getenv(envWarmHelperAttemptFile); path != "" {
					deadline := time.Now().Add(3 * time.Second)
					for {
						if _, err := os.Stat(path + ".init"); err == nil {
							break
						}
						if time.Now().After(deadline) {
							return 43
						}
						time.Sleep(time.Millisecond)
					}
				}
				closeJobFDs()
				return 42

			case strings.HasPrefix(job.JobID, "stall-stdin-"):
				// Emit init + frag[0] so ExecuteWindow enters streaming, then leave
				// inFD unread (filling OS pipe buffer) while flooding output and
				// ignoring ctrl cancels to simulate a wedged helper until SIGKILL.
				initSeg, frags, err := buildTestHelperSyntheticCMAF(job.Mode == modeAudioCMAF, job.StartMS, 2, 4000)
				if err != nil {
					closeJobFDs()
					return 15
				}
				var fw *mediaframe.Writer
				if outFD != nil {
					fw = mediaframe.NewWriter(outFD)
					if err := fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, initSeg); err != nil {
						return 16
					}
					if err := fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart, SegIndex: uint32(job.StartSegment), PartIndex: 0}, frags[0]); err != nil {
						return 17
					}
				}
				hbPayload := make([]byte, 16*1024)
				for {
					if fw != nil {
						_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeHeartbeat, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, hbPayload)
					}
					time.Sleep(5 * time.Millisecond)
				}

			case strings.HasPrefix(job.JobID, "flood-stdout-cancel-"):
				// Drain input concurrently and continuously flood output while still
				// observing ctrl cancel, verifying fast cancel keeps helper warm.
				if inFD != nil {
					inCopy := inFD
					inFD = nil
					go func() {
						_, _ = io.Copy(io.Discard, inCopy)
						_ = inCopy.Close()
					}()
				}
				initSeg, frags, err := buildTestHelperSyntheticCMAF(job.Mode == modeAudioCMAF, job.StartMS, 3, 4000)
				if err != nil {
					closeJobFDs()
					return 19
				}
				var fw *mediaframe.Writer
				if outFD != nil {
					fw = mediaframe.NewWriter(outFD)
					if err := fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, initSeg); err != nil {
						closeJobFDs()
						return 20
					}
					if err := fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart, SegIndex: uint32(job.StartSegment), PartIndex: 0}, frags[0]); err != nil {
						closeJobFDs()
						return 21
					}
				}
				canceled := false
				pipeBroken := false
				sent := int64(1)
				for !canceled {
					for !canceled {
						select {
						case m, ok := <-ctrlCh:
							closeAll(m.fds)
							if !ok || m.err != nil {
								closeJobFDs()
								return 0
							}
							switch m.msg.Op {
							case helperwire.OpCancel:
								canceled = true
							case helperwire.OpShutdown:
								closeJobFDs()
								return 0
							}
						default:
							goto emitMore
						}
					}
				emitMore:
					if canceled {
						break
					}
					if !pipeBroken && fw != nil {
						if err := fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart, SegIndex: uint32(job.StartSegment) + uint32(sent), PartIndex: 0}, frags[1]); err != nil {
							pipeBroken = true
						} else {
							sent++
						}
					}
					time.Sleep(2 * time.Millisecond)
				}
				closeJobFDs()
				if err := conn.Send(helperwire.Message{
					Op:       helperwire.OpDone,
					ID:       item.msg.ID,
					JobID:    job.JobID,
					Canceled: true,
					Frames:   sent,
				}); err != nil {
					return 23
				}

			case strings.HasPrefix(job.JobID, "stream-cancel-"):
				if inFD != nil {
					inCopy := inFD
					inFD = nil
					go func() {
						_, _ = io.Copy(io.Discard, inCopy)
						_ = inCopy.Close()
					}()
				}
				initSeg, frags, err := buildTestHelperSyntheticCMAF(job.Mode == modeAudioCMAF, job.StartMS, 20, 4000)
				if err != nil {
					closeJobFDs()
					_ = conn.Send(helperwire.Message{
						Op:      helperwire.OpErr,
						ID:      item.msg.ID,
						JobID:   job.JobID,
						Code:    "synth_error",
						Message: err.Error(),
					})
					continue
				}
				var fw *mediaframe.Writer
				if outFD != nil {
					fw = mediaframe.NewWriter(outFD)
					if err := fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, initSeg); err != nil {
						closeJobFDs()
						return 7
					}
					if err := fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart, SegIndex: uint32(job.StartSegment), PartIndex: 0}, frags[0]); err != nil {
						closeJobFDs()
						return 8
					}
				}

				canceled := false
				pipeBroken := false
				sent := int64(1)
				for i := 1; i < len(frags) && !canceled; i++ {
					timer := time.NewTimer(25 * time.Millisecond)
				waitTick:
					for {
						select {
						case m, ok := <-ctrlCh:
							closeAll(m.fds)
							if !ok || m.err != nil {
								timer.Stop()
								closeJobFDs()
								return 0
							}
							if m.msg.Op == helperwire.OpCancel {
								timer.Stop()
								canceled = true
								break waitTick
							}
							if m.msg.Op == helperwire.OpShutdown {
								timer.Stop()
								closeJobFDs()
								return 0
							}
						case <-timer.C:
							break waitTick
						}
					}
					if canceled {
						break
					}
					if !pipeBroken && fw != nil {
						if err := fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart, SegIndex: uint32(job.StartSegment + i), PartIndex: 0}, frags[i]); err != nil {
							pipeBroken = true
						} else {
							sent++
						}
					}
				}

				closeJobFDs()
				if err := conn.Send(helperwire.Message{
					Op:       helperwire.OpDone,
					ID:       item.msg.ID,
					JobID:    job.JobID,
					Canceled: canceled,
					Frames:   sent,
				}); err != nil {
					return 10
				}

			default:
				canceled := false
				if inFD != nil {
					inDone := make(chan struct{})
					inCopy := inFD
					inFD = nil
					go func() {
						_, _ = io.Copy(io.Discard, inCopy)
						_ = inCopy.Close()
						close(inDone)
					}()
					select {
					case <-inDone:
					case m, ok := <-ctrlCh:
						closeAll(m.fds)
						if !ok || m.err != nil || m.msg.Op == helperwire.OpShutdown {
							closeJobFDs()
							return 0
						}
						if m.msg.Op == helperwire.OpCancel {
							canceled = true
							<-inDone
						}
					}
				}
				if canceled {
					closeJobFDs()
					if err := conn.Send(helperwire.Message{
						Op:       helperwire.OpDone,
						ID:       item.msg.ID,
						JobID:    job.JobID,
						Canceled: true,
					}); err != nil {
						return 11
					}
					continue
				}

				initSeg, frags, err := buildTestHelperSyntheticCMAF(job.Mode == modeAudioCMAF, job.StartMS, 3, 4000)
				if err != nil {
					closeJobFDs()
					_ = conn.Send(helperwire.Message{
						Op:      helperwire.OpErr,
						ID:      item.msg.ID,
						JobID:   job.JobID,
						Code:    "synth_error",
						Message: err.Error(),
					})
					continue
				}
				if outFD != nil {
					fw := mediaframe.NewWriter(outFD)
					if err := fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, initSeg); err != nil {
						closeJobFDs()
						return 12
					}
					for i, frag := range frags {
						if err := fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart, SegIndex: uint32(job.StartSegment + i), PartIndex: 0}, frag); err != nil {
							closeJobFDs()
							return 13
						}
					}
					_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagVideo | mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
				}
				closeJobFDs()
				if err := conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     item.msg.ID,
					JobID:  job.JobID,
					Frames: int64(len(frags)),
				}); err != nil {
					return 14
				}
			}
		default:
			closeAll(item.fds)
		}
	}
	return 0
}

func buildTestHelperSyntheticCMAF(audioOnly bool, startBaseMS int64, fragCount int, fragDurMS int64) ([]byte, [][]byte, error) {
	var tracks []cmaf.TrackConfig
	if audioOnly {
		tracks = []cmaf.TrackConfig{
			{
				TrackID:     1,
				Codec:       cmaf.CodecAAC,
				Timescale:   48000,
				SampleRate:  48000,
				Channels:    2,
				CodecConfig: workerTestSampleAACASC(),
			},
		}
	} else {
		tracks = []cmaf.TrackConfig{
			{
				TrackID:     1,
				Codec:       cmaf.CodecH264,
				Timescale:   90000,
				Width:       1280,
				Height:      720,
				CodecConfig: workerTestSampleAVCC(),
			},
			{
				TrackID:     2,
				Codec:       cmaf.CodecAAC,
				Timescale:   48000,
				SampleRate:  48000,
				Channels:    2,
				CodecConfig: workerTestSampleAACASC(),
			},
		}
	}

	initBytes, err := cmaf.BuildInitSegment(tracks)
	if err != nil {
		return nil, nil, err
	}

	frags := make([][]byte, 0, fragCount)
	for i := 0; i < fragCount; i++ {
		fragStartMS := startBaseMS + int64(i)*fragDurMS
		var segTracks []cmaf.SegmentTrack
		if audioOnly {
			segTracks = []cmaf.SegmentTrack{
				{
					TrackID:             1,
					Codec:               cmaf.CodecAAC,
					BaseMediaDecodeTime: uint64(fragStartMS) * 48,
					Samples: []cmaf.Sample{
						{Data: []byte{0xde, 0xad, 0xbe, 0xef}, Duration: uint32(fragDurMS * 48), IsSync: true},
					},
				},
			}
		} else {
			segTracks = []cmaf.SegmentTrack{
				{
					TrackID:             1,
					Codec:               cmaf.CodecH264,
					BaseMediaDecodeTime: uint64(fragStartMS) * 90,
					Samples: []cmaf.Sample{
						{Data: []byte{0x00, 0x00, 0x00, 0x02, 0x65, byte(i)}, Duration: uint32(fragDurMS * 90), IsSync: true},
					},
				},
				{
					TrackID:             2,
					Codec:               cmaf.CodecAAC,
					BaseMediaDecodeTime: uint64(fragStartMS) * 48,
					Samples: []cmaf.Sample{
						{Data: []byte{0xca, 0xfe, 0xba, 0xbe}, Duration: uint32(fragDurMS * 48), IsSync: true},
					},
				},
			}
		}
		seg, err := cmaf.BuildMediaSegment(uint32(i+1), segTracks)
		if err != nil {
			return nil, nil, err
		}
		frags = append(frags, seg)
	}
	return initBytes, frags, nil
}

func newTestWarmPool(t *testing.T, poolSize, maxJobs int, fallback StreamExecutor) (*WarmPoolExecutor, string) {
	t.Helper()
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "helper-jobs.log")
	cacheDir := filepath.Join(tmpDir, "gpu-cache")

	t.Setenv(envWantWarmHelper, "1")
	t.Setenv(envWarmHelperLog, logPath)

	pool := NewWarmPoolExecutor(WarmPoolConfig{
		HelperBin:        os.Args[0],
		HelperArgs:       []string{"-test.run=^TestWarmHelperSubprocess$", "--"},
		PoolSize:         poolSize,
		MaxJobsPerHelper: maxJobs,
		StartupTimeout:   5 * time.Second,
		CancelTimeout:    1 * time.Second,
		CacheDir:         cacheDir,
		Hardware: ffmpeg.HardwareMatrix{
			Backend:    ffmpeg.BackendVAAPI,
			DevicePath: "/dev/dri/renderD128",
			Encode: []ffmpeg.CodecCap{
				{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}},
			},
			Decode: []ffmpeg.CodecCap{
				{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}},
			},
			Filters: ffmpeg.FilterCap{ScaleVAAPI: true},
		},
		Fallback: fallback,
		Logger:   testLogger(),
	})

	startCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.Start(startCtx); err != nil {
		t.Fatalf("WarmPoolExecutor.Start: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	})
	return pool, logPath
}

func readHelperPIDLog(t *testing.T, logPath string) map[string]int {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read helper PID log: %v", err)
	}
	out := make(map[string]int)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) != 2 {
			continue
		}
		pid, err := strconv.Atoi(parts[1])
		if err != nil {
			t.Fatalf("parse pid in %q: %v", line, err)
		}
		out[parts[0]] = pid
	}
	return out
}

func makeWindowJob(jobID, inputMode string, startSeg, windowSegs int) workerwire.WindowJobHeader {
	job := workerwire.WindowJobHeader{
		JobID:          jobID,
		Mode:           modeWindowCMAF,
		InputMode:      inputMode,
		StartSegment:   startSeg,
		WindowSegments: windowSegs,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			VideoCodec:       "h264",
			AudioCodec:       "aac",
			SourceCodec:      "h264",
			StartMS:          int64(startSeg) * 4000,
			GridDurationMS:   4000,
		},
	}
	if inputMode == inputModeRangeURL {
		job.SourceRangeURL = "http://127.0.0.1:8096/media/v1/range/test-ticket"
	}
	return job
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, desc)
}

func TestWarmPoolReusesResidentHelperPIDAcrossJobs(t *testing.T) {
	pool, logPath := newTestWarmPool(t, 1, 256, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var pids []int
	for i := 0; i < 3; i++ {
		jobID := fmt.Sprintf("reuse-job-%d", i)
		job := makeWindowJob(jobID, inputModeDemuxStream, i*3, 3)

		var frames []mediaframe.Frame
		err := pool.ExecuteWindowMediaFrames(ctx, job, bytes.NewReader([]byte("synthetic-demux-bytes")), func(hdr mediaframe.Header, payload []byte) error {
			frames = append(frames, mediaframe.Frame{
				Header:  hdr,
				Payload: append([]byte(nil), payload...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("job %d ExecuteWindowMediaFrames: %v", i, err)
		}
		if len(frames) != 4 {
			t.Fatalf("job %d got %d frames, want 4 (init + 3 media)", i, len(frames))
		}
		if frames[0].Header.Type != mediaframe.TypeInit {
			t.Fatalf("job %d frame[0].Header.Type = %d, want TypeInit", i, frames[0].Header.Type)
		}
		for seg := 0; seg < 3; seg++ {
			wantIdx := uint32(i*3 + seg)
			if frames[seg+1].Header.Type != mediaframe.TypePart || frames[seg+1].Header.SegIndex != wantIdx {
				t.Fatalf("job %d frame[%d] = %+v, want TypePart SegIndex=%d", i, seg+1, frames[seg+1].Header, wantIdx)
			}
			frag := parseWorkerEmittedFragment(t, frames[0].Payload, frames[seg+1].Payload)
			wantSeq := uint32(seg + 1)
			if frag.Sequence != wantSeq {
				t.Fatalf("job %d seg %d sequence = %d, want %d", i, seg, frag.Sequence, wantSeq)
			}
		}
		pids = append(pids, pool.LastHelperPID())
	}

	if pids[0] <= 0 || pids[0] != pids[1] || pids[1] != pids[2] {
		t.Fatalf("expected all 3 jobs to reuse identical helper PID, got %v", pids)
	}

	pidLog := readHelperPIDLog(t, logPath)
	for i := 0; i < 3; i++ {
		if got := pidLog[fmt.Sprintf("reuse-job-%d", i)]; got != pids[0] {
			t.Fatalf("helper subprocess log PID for job %d = %d, want %d", i, got, pids[0])
		}
	}

	st := pool.Stats()
	if !st.Enabled || st.PoolSize != 1 || st.WarmReady != 1 || st.Busy != 0 {
		t.Fatalf("unexpected warm pool state: %+v", st)
	}
	if st.JobsServed != 3 || st.Respawns != 0 || st.FallbackJobs != 0 {
		t.Fatalf("unexpected warm pool counters: %+v", st)
	}

	// Verify /healthz exposes WarmPoolStats when WorkerServer uses WarmPoolExecutor.
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	srv := NewWorkerServer(testConfig(1), auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendVAAPI}, pool, testLogger())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	var health HealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if health.WarmPool == nil || !health.WarmPool.Enabled || health.WarmPool.JobsServed != 3 || health.WarmPool.WarmReady != 1 {
		t.Fatalf("unexpected /healthz warm_pool payload: %+v", health.WarmPool)
	}
}

func TestWarmPoolFastSeekCancelKeepsHelperWarm(t *testing.T) {
	pool, logPath := newTestWarmPool(t, 1, 256, nil)

	jobCtx, jobCancel := context.WithCancel(context.Background())
	defer jobCancel()

	var (
		receivedSeg0 bool
		cancelAt     time.Time
	)
	job := makeWindowJob("stream-cancel-1", inputModeRangeURL, 0, 20)
	err := pool.ExecuteWindowMediaFrames(jobCtx, job, nil, func(hdr mediaframe.Header, _ []byte) error {
		if hdr.Type == mediaframe.TypePart && hdr.SegIndex == 0 {
			receivedSeg0 = true
			cancelAt = time.Now()
			jobCancel()
		}
		return nil
	})
	cancelElapsed := time.Since(cancelAt)

	if !receivedSeg0 {
		t.Fatal("expected to receive segment 0 before cancel")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecuteWindow error = %v, want context.Canceled", err)
	}
	if cancelElapsed >= 200*time.Millisecond {
		t.Fatalf("fast seek cancel took %s, want < 200ms", cancelElapsed)
	}

	firstPID := pool.LastHelperPID()
	st := pool.Stats()
	if st.FastCancels != 1 || st.Respawns != 0 || st.WarmReady != 1 {
		t.Fatalf("unexpected stats after fast seek cancel: %+v", st)
	}

	// Next job must reuse the exact same still-warm helper PID.
	nextCtx, nextCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer nextCancel()
	var nextFrames int
	err = pool.ExecuteWindowMediaFrames(nextCtx, makeWindowJob("after-cancel-1", inputModeRangeURL, 4, 3), nil, func(mediaframe.Header, []byte) error {
		nextFrames++
		return nil
	})
	if err != nil {
		t.Fatalf("follow-up job after cancel failed: %v", err)
	}
	if nextFrames != 4 {
		t.Fatalf("follow-up job emitted %d frames, want 4", nextFrames)
	}
	if got := pool.LastHelperPID(); got != firstPID {
		t.Fatalf("follow-up job PID = %d, want same warm PID %d", got, firstPID)
	}

	pidLog := readHelperPIDLog(t, logPath)
	if pidLog["stream-cancel-1"] != firstPID || pidLog["after-cancel-1"] != firstPID {
		t.Fatalf("expected identical PID in log, got %+v", pidLog)
	}
}

type trackingChunkReader struct {
	remaining int
	readCount atomic.Int64
}

func (r *trackingChunkReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.remaining {
		n = r.remaining
	}
	r.remaining -= n
	r.readCount.Add(1)
	return n, nil
}

func TestWarmPoolCancelDeadlockFullStdinKillsAndRespawns(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "helper-jobs.log")
	cacheDir := filepath.Join(tmpDir, "gpu-cache")

	t.Setenv(envWantWarmHelper, "1")
	t.Setenv(envWarmHelperLog, logPath)

	const cancelTimeout = 150 * time.Millisecond
	pool := NewWarmPoolExecutor(WarmPoolConfig{
		HelperBin:        os.Args[0],
		HelperArgs:       []string{"-test.run=^TestWarmHelperSubprocess$", "--"},
		PoolSize:         1,
		MaxJobsPerHelper: 256,
		StartupTimeout:   5 * time.Second,
		CancelTimeout:    cancelTimeout,
		CacheDir:         cacheDir,
		Hardware: ffmpeg.HardwareMatrix{
			Backend:    ffmpeg.BackendVAAPI,
			DevicePath: "/dev/dri/renderD128",
			Encode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
			Decode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
			Filters:    ffmpeg.FilterCap{ScaleVAAPI: true},
		},
		Logger: testLogger(),
	})

	startCtx, startCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer startCancel()
	if err := pool.Start(startCtx); err != nil {
		t.Fatalf("WarmPoolExecutor.Start: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	})

	initialPIDs := pool.ActiveHelperPIDs()
	if len(initialPIDs) != 1 {
		t.Fatalf("expected 1 active helper PID, got %v", initialPIDs)
	}
	wedgedPID := initialPIDs[0]

	// Record baseline goroutine count after pool startup has settled.
	runtime.GC()
	baselineGoroutines := runtime.NumGoroutine()

	// Feed 16 MiB via demux_stream while stall-stdin stops draining stdin,
	// filling the helper's channel + OS stdin pipe so inputPump blocks inside
	// write(h.stdin) while holding h.stdinMu.
	reader := &trackingChunkReader{remaining: 16 << 20}
	jobCtx, jobCancel := context.WithCancel(context.Background())
	defer jobCancel()

	gotSeg0 := make(chan struct{})
	var gotSeg0Once sync.Once
	execErrCh := make(chan error, 1)
	go func() {
		job := makeWindowJob("stall-stdin-deadlock-1", inputModeDemuxStream, 0, 10)
		execErrCh <- pool.ExecuteWindowMediaFrames(jobCtx, job, reader, func(hdr mediaframe.Header, _ []byte) error {
			if hdr.Type == mediaframe.TypePart && hdr.SegIndex == 0 {
				gotSeg0Once.Do(func() { close(gotSeg0) })
			}
			return nil
		})
	}()

	select {
	case <-gotSeg0:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for segment 0 from stall-stdin helper")
	}

	// Wait until inputPump has started writing and stalled on the full OS data socket buffer.
	waitForCondition(t, 5*time.Second, "inputPump stalled on full data socket", func() bool {
		c1 := reader.readCount.Load()
		if c1 < 1 {
			return false
		}
		time.Sleep(30 * time.Millisecond)
		return reader.readCount.Load() == c1
	})

	cancelAt := time.Now()
	jobCancel()

	var execErr error
	select {
	case execErr = <-execErrCh:
	case <-time.After(cancelTimeout + 2*time.Second):
		t.Fatalf("ExecuteWindow deadlocked past CancelTimeout (%s)", cancelTimeout)
	}
	cancelElapsed := time.Since(cancelAt)

	if !errors.Is(execErr, context.Canceled) {
		t.Fatalf("ExecuteWindow error = %v, want context.Canceled", execErr)
	}
	if cancelElapsed > cancelTimeout+750*time.Millisecond {
		t.Fatalf("ExecuteWindow took %s after cancel, want <= %s", cancelElapsed, cancelTimeout+750*time.Millisecond)
	}

	// Wedged helper must be retired, slot released (Busy==0), and fresh helper respawned.
	waitForCondition(t, 5*time.Second, "respawned helper after wedged cancel", func() bool {
		st := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		return st.Busy == 0 && st.WarmReady == 1 && st.Respawns >= 1 && len(pids) == 1 && pids[0] != wedgedPID
	})

	// Follow-up job must succeed cleanly on the freshly respawned helper.
	nextCtx, nextCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer nextCancel()
	var nextFrames int
	if err := pool.ExecuteWindowMediaFrames(nextCtx, makeWindowJob("post-deadlock-1", inputModeDemuxStream, 0, 3), bytes.NewReader([]byte("fresh-demux")), func(mediaframe.Header, []byte) error {
		nextFrames++
		return nil
	}); err != nil {
		t.Fatalf("follow-up job after wedged helper kill failed: %v", err)
	}
	if nextFrames != 4 {
		t.Fatalf("follow-up job emitted %d frames, want 4", nextFrames)
	}
	if got := pool.LastHelperPID(); got <= 0 || got == wedgedPID {
		t.Fatalf("follow-up job PID = %d, want freshly respawned PID != %d", got, wedgedPID)
	}

	// Verify zero leaked goroutines (inputPump, cancelSent, readLoop all exited).
	waitForCondition(t, 2*time.Second, "goroutine count returns to baseline", func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= baselineGoroutines+2
	})
}

func TestWarmPoolCancelDrainsStdoutFloodKeepsHelperWarm(t *testing.T) {
	pool, _ := newTestWarmPool(t, 1, 256, nil)
	initialPIDs := pool.ActiveHelperPIDs()
	if len(initialPIDs) != 1 {
		t.Fatalf("expected 1 active helper PID, got %v", initialPIDs)
	}
	initialPID := initialPIDs[0]

	jobCtx, jobCancel := context.WithCancel(context.Background())
	defer jobCancel()

	reader := &trackingChunkReader{remaining: 512 << 10}
	var cancelAt time.Time
	var cancelOnce sync.Once
	job := makeWindowJob("flood-stdout-cancel-1", inputModeDemuxStream, 0, 10)
	err := pool.ExecuteWindowMediaFrames(jobCtx, job, reader, func(hdr mediaframe.Header, _ []byte) error {
		if hdr.Type == mediaframe.TypePart && hdr.SegIndex == 0 {
			cancelOnce.Do(func() {
				cancelAt = time.Now()
				jobCancel()
			})
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecuteWindow error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(cancelAt); elapsed > 500*time.Millisecond {
		t.Fatalf("cancel under stdout flood took %s, want <= 500ms", elapsed)
	}

	st := pool.Stats()
	if st.FastCancels != 1 || st.Respawns != 0 || st.Busy != 0 || st.WarmReady != 1 {
		t.Fatalf("expected clean fast cancel keeping helper warm, got %+v", st)
	}
	if got := pool.LastHelperPID(); got != initialPID {
		t.Fatalf("LastHelperPID = %d, want %d", got, initialPID)
	}
}

func TestWarmPoolFallbackOnUnsupportedHelperError(t *testing.T) {
	var fallbackCalls atomic.Int32
	fallback := &mockStreamExecutor{
		fn: func(_ context.Context, _ workerwire.WindowJobHeader, _ io.Reader, emit MediaFrameEmitter) error {
			fallbackCalls.Add(1)
			if err := emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("fallback-init")); err != nil {
				return err
			}
			return emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: 0}, []byte("fallback-seg-0"))
		},
	}

	pool, _ := newTestWarmPool(t, 1, 256, fallback)
	initialPIDs := pool.ActiveHelperPIDs()
	if len(initialPIDs) != 1 {
		t.Fatalf("expected 1 active helper PID, got %v", initialPIDs)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var frames []mediaframe.Frame
	err := pool.ExecuteWindowMediaFrames(ctx, makeWindowJob("unsupported-range-1", inputModeRangeURL, 0, 2), nil, func(hdr mediaframe.Header, payload []byte) error {
		frames = append(frames, mediaframe.Frame{Header: hdr, Payload: append([]byte(nil), payload...)})
		return nil
	})
	if err != nil {
		t.Fatalf("ExecuteWindowMediaFrames with FallbackOK error failed: %v", err)
	}
	if fallbackCalls.Load() != 1 {
		t.Fatalf("fallback calls = %d, want 1", fallbackCalls.Load())
	}
	if len(frames) != 2 || string(frames[0].Payload) != "fallback-init" {
		t.Fatalf("unexpected fallback frames: %+v", frames)
	}

	st := pool.Stats()
	if st.FallbackJobs != 1 || st.Respawns != 0 || st.WarmReady != 1 {
		t.Fatalf("unexpected stats after fallback: %+v", st)
	}

	// Confirm the original helper remained warm and serves the next job.
	var nextCount int
	if err := pool.ExecuteWindowMediaFrames(ctx, makeWindowJob("supported-after-fallback", inputModeRangeURL, 0, 3), nil, func(mediaframe.Header, []byte) error {
		nextCount++
		return nil
	}); err != nil {
		t.Fatalf("follow-up job failed: %v", err)
	}
	if nextCount != 4 || pool.LastHelperPID() != initialPIDs[0] {
		t.Fatalf("expected warm helper PID %d to serve follow-up (frames=%d, pid=%d)", initialPIDs[0], nextCount, pool.LastHelperPID())
	}
}

func TestWarmPoolAutoHealsCrashedHelper(t *testing.T) {
	pool, logPath := newTestWarmPool(t, 1, 256, nil)
	initialPIDs := pool.ActiveHelperPIDs()
	if len(initialPIDs) != 1 {
		t.Fatalf("expected 1 active helper PID, got %v", initialPIDs)
	}
	initialPID := initialPIDs[0]

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := pool.ExecuteWindowMediaFrames(ctx, makeWindowJob("crash-mid-job", inputModeRangeURL, 0, 3), nil, func(mediaframe.Header, []byte) error {
		return nil
	})
	if err == nil {
		t.Fatal("expected error when helper crashes mid-job")
	}

	if st := pool.Stats(); st.Respawns < 1 {
		t.Fatalf("expected Respawns >= 1 after helper crash, got %+v", st)
	}

	// Wait for the async respawned replacement helper to be ready.
	waitForCondition(t, 5*time.Second, "respawned warm helper", func() bool {
		st := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		return st.WarmReady == 1 && len(pids) == 1 && pids[0] != initialPID
	})

	var frames int
	if err := pool.ExecuteWindowMediaFrames(ctx, makeWindowJob("post-crash-job", inputModeRangeURL, 0, 3), nil, func(mediaframe.Header, []byte) error {
		frames++
		return nil
	}); err != nil {
		t.Fatalf("post-crash job failed: %v", err)
	}
	if frames != 4 {
		t.Fatalf("post-crash job emitted %d frames, want 4", frames)
	}

	newPID := pool.LastHelperPID()
	if newPID <= 0 || newPID == initialPID {
		t.Fatalf("expected freshly respawned PID != %d, got %d", initialPID, newPID)
	}

	pidLog := readHelperPIDLog(t, logPath)
	if pidLog["crash-mid-job"] != initialPID || pidLog["post-crash-job"] != newPID {
		t.Fatalf("unexpected PID log across crash/respawn: %+v", pidLog)
	}
}

func TestWarmPoolRecyclesAfterMaxJobsPerHelper(t *testing.T) {
	pool, logPath := newTestWarmPool(t, 1, 2, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	runJob := func(id string) int {
		var count int
		if err := pool.ExecuteWindowMediaFrames(ctx, makeWindowJob(id, inputModeRangeURL, 0, 3), nil, func(mediaframe.Header, []byte) error {
			count++
			return nil
		}); err != nil {
			t.Fatalf("job %s failed: %v", id, err)
		}
		if count != 4 {
			t.Fatalf("job %s emitted %d frames, want 4", id, count)
		}
		return pool.LastHelperPID()
	}

	pid1 := runJob("recycle-job-1")
	pid2 := runJob("recycle-job-2")
	if pid1 != pid2 {
		t.Fatalf("jobs 1 and 2 should share PID before MaxJobsPerHelper=2, got %d vs %d", pid1, pid2)
	}

	// After job 2 hits MaxJobsPerHelper=2, pool recycles helper asynchronously.
	waitForCondition(t, 5*time.Second, "recycled helper respawn", func() bool {
		st := pool.Stats()
		pids := pool.ActiveHelperPIDs()
		return st.WarmReady == 1 && len(pids) == 1 && pids[0] != pid1
	})

	pid3 := runJob("recycle-job-3")
	if pid3 == pid1 {
		t.Fatalf("job 3 should run on recycled helper PID != %d, got %d", pid1, pid3)
	}

	st := pool.Stats()
	if st.JobsServed != 3 || st.Respawns < 1 {
		t.Fatalf("unexpected stats after recycle: %+v", st)
	}

	pidLog := readHelperPIDLog(t, logPath)
	if pidLog["recycle-job-1"] != pid1 || pidLog["recycle-job-2"] != pid1 || pidLog["recycle-job-3"] != pid3 {
		t.Fatalf("unexpected PID log across recycle: %+v", pidLog)
	}
}

func TestWarmupGPUCachesPreparesDirsAndEnv(t *testing.T) {
	cacheRoot := filepath.Join(t.TempDir(), "custom-gpu-cache")

	resolved, env, err := PrepareGPUCacheEnv(cacheRoot)
	if err != nil {
		t.Fatalf("PrepareGPUCacheEnv: %v", err)
	}
	if resolved != filepath.Clean(cacheRoot) {
		t.Fatalf("resolved = %q, want %q", resolved, cacheRoot)
	}

	expectedDirs := []string{
		filepath.Join(resolved, "mesa_shader_cache"),
		filepath.Join(resolved, "xdg_cache"),
		filepath.Join(resolved, "xdg_cache", "libplacebo"),
	}
	for _, dir := range expectedDirs {
		info, statErr := os.Stat(dir)
		if statErr != nil || !info.IsDir() {
			t.Fatalf("expected cache dir %s to exist: err=%v", dir, statErr)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("dir %s perm = %o, want 700", dir, perm)
		}
	}

	wantEnv := []string{
		"MESA_SHADER_CACHE_DIR=" + filepath.Join(resolved, "mesa_shader_cache"),
		"MESA_SHADER_CACHE_MAX_SIZE=512M",
		"MESA_SHADER_CACHE_DISABLE=false",
		"XDG_CACHE_HOME=" + filepath.Join(resolved, "xdg_cache"),
	}
	for _, want := range wantEnv {
		if !slices.Contains(env, want) {
			t.Fatalf("env missing %q; got %v", want, env)
		}
	}

	// Verify ApplyGPUCacheEnv sets process environment variables cleanly.
	t.Setenv("MESA_SHADER_CACHE_DIR", "")
	t.Setenv("MESA_SHADER_CACHE_MAX_SIZE", "")
	t.Setenv("MESA_SHADER_CACHE_DISABLE", "")
	t.Setenv("XDG_CACHE_HOME", "")

	appliedDir, _, err := ApplyGPUCacheEnv(cacheRoot)
	if err != nil {
		t.Fatalf("ApplyGPUCacheEnv: %v", err)
	}
	if appliedDir != resolved {
		t.Fatalf("appliedDir = %q, want %q", appliedDir, resolved)
	}
	if got := os.Getenv("MESA_SHADER_CACHE_DIR"); got != filepath.Join(resolved, "mesa_shader_cache") {
		t.Fatalf("MESA_SHADER_CACHE_DIR = %q", got)
	}
	if got := os.Getenv("XDG_CACHE_HOME"); got != filepath.Join(resolved, "xdg_cache") {
		t.Fatalf("XDG_CACHE_HOME = %q", got)
	}

	// Verify WarmupGPUCaches on software matrix prepares dirs with 0 shaders warmed.
	swRes := WarmupGPUCaches(context.Background(), "/nonexistent/goby-gpu-helper", ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, cacheRoot)
	if swRes.CacheDir != resolved || swRes.ShadersWarmed != 0 {
		t.Fatalf("unexpected software warmup result: %+v", swRes)
	}
}

func TestConfigWarmPoolEnvVars(t *testing.T) {
	env := map[string]string{
		"GOBY_WORKER_SHARED_SECRET":       testSharedSecret,
		"GOBY_WORKER_HELPER_BIN":          "/usr/local/bin/goby-gpu-helper",
		"GOBY_WORKER_GPU_CACHE_DIR":       "/tmp/custom-goby-gpu-cache",
		"GOBY_WORKER_MAX_JOBS_PER_HELPER": "128",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.HelperBin != "/usr/local/bin/goby-gpu-helper" ||
		cfg.GPUCacheDir != "/tmp/custom-goby-gpu-cache" ||
		cfg.MaxJobsPerHelper != 128 {
		t.Fatalf("unexpected warm pool config: %+v", cfg)
	}

	// Default values when unset.
	defCfg, err := LoadConfig(func(k string) string {
		if k == "GOBY_WORKER_SHARED_SECRET" {
			return testSharedSecret
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if defCfg.MaxJobsPerHelper != 256 || defCfg.GPUCacheDir != DefaultGPUCacheDir() {
		t.Fatalf("unexpected warm pool defaults: %+v", defCfg)
	}
}

// TestRealC11HelperBinaryEndToEnd drives the real compiled Rust goby-gpu-helper
// binary through WarmPoolExecutor against real FFmpeg-synthesized MP4 media when
// GOBY_TEST_REAL_HELPER_BIN is set (for example inside the hardened worker OCI image).
func TestRealC11HelperBinaryEndToEnd(t *testing.T) {
	helperBin := strings.TrimSpace(os.Getenv("GOBY_TEST_REAL_HELPER_BIN"))
	if helperBin == "" {
		t.Skip("set GOBY_TEST_REAL_HELPER_BIN to test real compiled goby-gpu-helper binary")
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("ffmpeg not found on PATH: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Synthesize a real 6s 320x180 H.264 + AAC MP4 clip locally.
	clipPath := filepath.Join(t.TempDir(), "real_helper_input.mp4")
	synth := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=6",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
		"-c:a", "aac", "-b:a", "96k", "-ac", "2",
		"-movflags", "+faststart",
		clipPath,
	)
	if out, err := synth.CombinedOutput(); err != nil {
		t.Fatalf("synth mp4 failed: %v\n%s", err, string(out))
	}
	clipBytes, err := os.ReadFile(clipPath)
	if err != nil {
		t.Fatalf("read clip: %v", err)
	}

	// Serve the synthetic MP4 over loopback HTTP with Range support for range_url mode.
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "clip.mp4", time.Unix(0, 0), bytes.NewReader(clipBytes))
	}))
	defer fileSrv.Close()

	hw := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	pool := NewWarmPoolExecutor(WarmPoolConfig{
		HelperBin:        helperBin,
		PoolSize:         1,
		MaxJobsPerHelper: 16,
		CacheDir:         t.TempDir(),
		Hardware:         hw,
	})
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("WarmPoolExecutor.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	pids := pool.ActiveHelperPIDs()
	if len(pids) != 1 || pids[0] <= 0 {
		t.Fatalf("expected 1 resident helper PID, got %v", pids)
	}
	residentPID := pids[0]

	// Job 1: Tier 3 window_cmaf over range_url on the resident helper.
	var j1Init []byte
	var j1Segs int
	job1 := workerwire.WindowJobHeader{
		JobID:          "real-c11-window-1",
		Mode:           modeWindowCMAF,
		InputMode:      inputModeRangeURL,
		SourceRangeURL: fileSrv.URL + "/clip.mp4",
		StartSegment:   0,
		WindowSegments: 2,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input:            fileSrv.URL + "/clip.mp4",
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			GridDurationMS:   2000,
			DurationMS:       4000,
			VideoCodec:       "h264",
			TargetWidth:      320,
			TargetHeight:     180,
			VideoBitrateBPS:  500_000,
			TargetBitDepth:   8,
			AudioCodec:       "aac",
			AudioChannels:    2,
			AudioBitrateBPS:  64_000,
			AudioSampleRate:  48000,
			Threads:          2,
		},
	}
	if err := pool.ExecuteWindowMediaFrames(ctx, job1, nil, func(hdr mediaframe.Header, payload []byte) error {
		if hdr.Type == mediaframe.TypeInit {
			j1Init = append([]byte(nil), payload...)
		} else if len(payload) > 0 {
			j1Segs++
		}
		return nil
	}); err != nil {
		t.Fatalf("Job 1 (window_cmaf) failed: %v", err)
	}
	if len(j1Init) == 0 || j1Segs == 0 {
		t.Fatalf("Job 1 expected valid CMAF init + media segments, got init=%dB segs=%d", len(j1Init), j1Segs)
	}
	if gotPID := pool.LastHelperPID(); gotPID != residentPID {
		t.Fatalf("Job 1 ran on PID %d, want resident PID %d", gotPID, residentPID)
	}

	// Job 2: Tier 2 audio_cmaf over demux_stream reusing the EXACT SAME resident helper PID.
	var j2Init []byte
	var j2Segs int
	job2 := workerwire.WindowJobHeader{
		JobID:          "real-c11-audio-2",
		Mode:           modeAudioCMAF,
		InputMode:      inputModeDemuxStream,
		StartSegment:   0,
		WindowSegments: 2,
		AudioSpec: &ffmpeg.AudioTranscodeSpec{
			Input:             "pipe:0",
			InputFormat:       "mp4",
			AudioStreamIndex:  1,
			AudioCodec:        "aac",
			Channels:          2,
			BitrateBPS:        64_000,
			SampleRate:        48000,
			SegmentDurationMS: 2000,
			DurationMS:        4000,
			Threads:           2,
		},
	}
	if err := pool.ExecuteWindowMediaFrames(ctx, job2, bytes.NewReader(clipBytes), func(hdr mediaframe.Header, payload []byte) error {
		if hdr.Type == mediaframe.TypeInit {
			j2Init = append([]byte(nil), payload...)
		} else if len(payload) > 0 {
			j2Segs++
		}
		return nil
	}); err != nil {
		t.Fatalf("Job 2 (audio_cmaf demux_stream) failed: %v", err)
	}
	if len(j2Init) == 0 || j2Segs == 0 {
		t.Fatalf("Job 2 expected valid CMAF audio init + segments, got init=%dB segs=%d", len(j2Init), j2Segs)
	}
	if gotPID := pool.LastHelperPID(); gotPID != residentPID {
		t.Fatalf("Job 2 ran on PID %d, want SAME resident PID %d", gotPID, residentPID)
	}

	st := pool.Stats()
	if st.JobsServed != 2 || st.FallbackJobs != 0 || st.Respawns != 0 {
		t.Fatalf("expected 2 resident helper jobs with 0 fallbacks and 0 respawns, got %+v", st)
	}
	t.Logf("Real Rust goby-gpu-helper E2E verified on resident PID %d: job1(init=%dB segs=%d) job2(init=%dB segs=%d) stats=%+v",
		residentPID, len(j1Init), j1Segs, len(j2Init), j2Segs, st)
	// Two independent callers request the same completed range window.
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewWorkerServer(testConfig(1), auth, hw, pool, testLogger())
	job1.DatasetGeneration, job1.StreamKey = "test-dataset", "video"
	job1.AssetID, job1.MediaRevision = 1, 1
	var first []byte
	for i, caller := range []string{"edge-a", "edge-b"} {
		job1.SessionID, job1.JobID = int64(i+1), caller
		job1.SourceRangeURL = fileSrv.URL + "/clip.mp4?edge=" + caller
		job1.WindowSpec.Input = job1.SourceRangeURL
		r := signedTranscodeRequest(t, auth, "http://worker/worker/v1/transcode/window", caller, job1, nil, time.Now().UTC())
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		if w.Code != 200 || len(readAllFrames(t, bytes.NewReader(w.Body.Bytes()))) < 3 {
			t.Fatalf("%s: bad window: %d", caller, w.Code)
		}
		if i == 0 {
			first = w.Body.Bytes()
		} else if !bytes.Equal(first, w.Body.Bytes()) {
			t.Fatal("reused window differed")
		}
	}
	if got := pool.Stats().JobsServed; got != 3 {
		t.Fatalf("expected one additional software encode for two callers, jobs=%d", got)
	}
	t.Logf("Shared worker window: two callers, one additional software encode, %d bytes each", len(first))

}

func TestWarmPoolDemuxStreamPreCheckPreservesInputBeforeFallback(t *testing.T) {
	expectedBody := bytes.Repeat([]byte("DEMUX-PAYLOAD-CHUNK-"), 4096)

	cases := []struct {
		name   string
		mutate func(*ffmpeg.WindowTranscodeSpec)
	}{
		{
			name: "Dolby Vision PreserveHDR without Vulkan",
			mutate: func(s *ffmpeg.WindowTranscodeSpec) {
				s.SourceHDR = ffmpeg.HDRDolbyVision
				s.PreserveHDR = true
				s.VideoCodec = "hevc"
			},
		},
		{
			name: "Dolby Vision tone-mapping without Vulkan",
			mutate: func(s *ffmpeg.WindowTranscodeSpec) {
				s.SourceHDR = ffmpeg.HDRDolbyVision
				s.PreserveHDR = false
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody []byte
			fallback := &mockStreamExecutor{
				fn: func(_ context.Context, _ workerwire.WindowJobHeader, input io.Reader, emit MediaFrameEmitter) error {
					var err error
					gotBody, err = io.ReadAll(input)
					if err != nil {
						return err
					}
					return emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("fb-init"))
				},
			}

			pool, _ := newTestWarmPool(t, 1, 256, fallback)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			job := makeWindowJob("demux-precheck-"+tc.name, inputModeDemuxStream, 0, 2)
			tc.mutate(job.WindowSpec)

			if err := pool.ExecuteWindowMediaFrames(ctx, job, bytes.NewReader(expectedBody), func(mediaframe.Header, []byte) error {
				return nil
			}); err != nil {
				t.Fatalf("ExecuteWindow fallback failed: %v", err)
			}
			if !bytes.Equal(gotBody, expectedBody) {
				t.Fatalf("fallback received %d bytes (expected %d untouched bytes)", len(gotBody), len(expectedBody))
			}
			st := pool.Stats()
			if st.FallbackJobs != 1 || st.JobsServed != 0 || st.Respawns != 0 {
				t.Fatalf("unexpected pool stats after pre-check fallback: %+v", st)
			}
		})
	}
}

func TestBuildHelperJobStartPayloadPropagatesPreserveHDR(t *testing.T) {
	hw := ffmpeg.HardwareMatrix{
		Backend:    ffmpeg.BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Decode:     []ffmpeg.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{ffmpeg.Chroma420}}},
		Encode:     []ffmpeg.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{ffmpeg.Chroma420}}},
		Filters:    ffmpeg.FilterCap{ScaleVAAPI: true, VulkanLibplacebo: false},
	}
	job := workerwire.WindowJobHeader{
		JobID:     "hdr-preserve-1",
		Mode:      modeWindowCMAF,
		InputMode: inputModeDemuxStream,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input:            "pipe:0",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "hevc",
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     ffmpeg.Chroma420,
			SourceHDR:        ffmpeg.HDR10,
			PreserveHDR:      true,
		},
	}

	if !helperSupportsJob(job, hw, &helperwire.ReadyPayload{HWBackend: ffmpeg.BackendVAAPI, HWContextWarm: true}) {
		t.Fatalf("expected helperSupportsJob to accept PreserveHDR HDR10 on VA-API without VulkanLibplacebo")
	}

	payload, err := buildHelperJobStartPayload(job, hw)
	if err != nil {
		t.Fatalf("buildHelperJobStartPayload failed: %v", err)
	}
	if !payload.PreserveHDR {
		t.Fatalf("expected payload.PreserveHDR = true")
	}
	if payload.DecodeBackend != ffmpeg.BackendVAAPI || payload.EncodeBackend != ffmpeg.BackendVAAPI || payload.FilterBackend != ffmpeg.BackendVAAPI {
		t.Fatalf("expected VA-API zero-copy backends for PreserveHDR, got decode=%q filter=%q encode=%q",
			payload.DecodeBackend, payload.FilterBackend, payload.EncodeBackend)
	}
}

func TestWarmPoolRecoversFullSlotsAfterFiveTransientStartupFailures(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "helper-jobs.log")
	cacheDir := filepath.Join(tmpDir, "gpu-cache")
	failFile := filepath.Join(tmpDir, "transient-fail-count")
	attemptFile := filepath.Join(tmpDir, "respawn-attempts.log")

	t.Setenv(envWantWarmHelper, "1")
	t.Setenv(envWarmHelperLog, logPath)
	t.Setenv(envWarmHelperFailFile, failFile)
	t.Setenv(envWarmHelperAttemptFile, attemptFile)

	pool := NewWarmPoolExecutor(WarmPoolConfig{
		HelperBin:          os.Args[0],
		HelperArgs:         []string{"-test.run=^TestWarmHelperSubprocess$", "--"},
		PoolSize:           2,
		MaxJobsPerHelper:   256,
		StartupTimeout:     5 * time.Second,
		CancelTimeout:      1 * time.Second,
		RespawnBaseBackoff: 5 * time.Millisecond,
		RespawnMaxBackoff:  20 * time.Millisecond,
		CacheDir:           cacheDir,
		Hardware: ffmpeg.HardwareMatrix{
			Backend:    ffmpeg.BackendVAAPI,
			DevicePath: "/dev/dri/renderD128",
			Encode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
			Decode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
			Filters:    ffmpeg.FilterCap{ScaleVAAPI: true},
		},
		Logger: testLogger(),
	})

	startCtx, startCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer startCancel()
	if err := pool.Start(startCtx); err != nil {
		t.Fatalf("WarmPoolExecutor.Start: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	})

	if st := pool.Stats(); st.PoolSize != 2 || st.WarmReady != 2 {
		t.Fatalf("expected initial 2/2 warm helpers, got %+v", st)
	}

	// Arm 5 consecutive transient startup failures (simulating a GPU reset) before
	// attempt 6 succeeds.
	if err := os.WriteFile(failFile, []byte("5"), 0o600); err != nil {
		t.Fatalf("write failFile: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.ExecuteWindowMediaFrames(ctx, makeWindowJob("crash-gpu-reset", inputModeRangeURL, 0, 2), nil, func(h mediaframe.Header, data []byte) error {
		if h.Type != mediaframe.TypeInit || len(data) == 0 {
			return errors.New("expected init from helper before crash")
		}
		return os.WriteFile(attemptFile+".init", nil, 0o600)
	}); err == nil {
		t.Fatal("expected error from crashed helper")
	}
	if _, err := os.Stat(attemptFile + ".init"); err != nil {
		t.Fatal("helper crashed before init delivery")
	}

	// Pool must keep retrying with exponential backoff past the old 3-retry limit
	// and recover all 2/2 warm slots once attempt 6 succeeds.
	waitForCondition(t, 10*time.Second, "full 2/2 warm pool slot recovery after 5 transient failures", func() bool {
		st := pool.Stats()
		return st.WarmReady == 2 && st.Busy == 0 && len(pool.ActiveHelperPIDs()) == 2
	})

	rawAttempts, err := os.ReadFile(attemptFile)
	if err != nil {
		t.Fatalf("read attemptFile: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawAttempts)), "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 respawn attempts (5 fail + 1 ok), got %d:\n%s", len(lines), string(rawAttempts))
	}
	for i := 0; i < 5; i++ {
		if !strings.HasPrefix(lines[i], "fail ") {
			t.Fatalf("attempt %d = %q, want fail", i+1, lines[i])
		}
	}
	if !strings.HasPrefix(lines[5], "ok ") {
		t.Fatalf("attempt 6 = %q, want ok", lines[5])
	}

	// Confirm the recovered pool serves follow-up jobs cleanly.
	var frames int
	if err := pool.ExecuteWindowMediaFrames(ctx, makeWindowJob("post-gpu-reset-recovery", inputModeRangeURL, 0, 3), nil, func(mediaframe.Header, []byte) error {
		frames++
		return nil
	}); err != nil {
		t.Fatalf("follow-up job after GPU reset recovery failed: %v", err)
	}
	if frames != 4 {
		t.Fatalf("follow-up job emitted %d frames, want 4", frames)
	}
}

func TestWarmPoolDedicatedCPUAudioPoolDoesNotConsumeGPUSlots(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "helper-jobs.log")
	t.Setenv(envWantWarmHelper, "1")
	t.Setenv(envWarmHelperLog, logPath)

	pool := NewWarmPoolExecutor(WarmPoolConfig{
		HelperBin:        os.Args[0],
		HelperArgs:       []string{"-test.run=^TestWarmHelperSubprocess$", "--"},
		CPUHelperBin:     os.Args[0],
		CPUHelperArgs:    []string{"-test.run=^TestWarmHelperSubprocess$", "--"},
		PoolSize:         1,
		AudioPoolSize:    2,
		MaxJobsPerHelper: 256,
		StartupTimeout:   5 * time.Second,
		CancelTimeout:    1 * time.Second,
		CacheDir:         filepath.Join(tmpDir, "gpu-cache"),
		Hardware:         ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		Logger:           testLogger(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	})

	if !pool.HasDedicatedAudioPool() {
		t.Fatal("expected HasDedicatedAudioPool() == true")
	}

	// Run one video job on the GPU pool and one audio job on the dedicated CPU AudioPool.
	if err := pool.ExecuteWindowMediaFrames(ctx, makeWindowJob("gpu-vid-1", inputModeRangeURL, 0, 2), nil, func(mediaframe.Header, []byte) error {
		return nil
	}); err != nil {
		t.Fatalf("video job failed: %v", err)
	}
	gpuPID := pool.LastHelperPID()

	audioJob := workerwire.WindowJobHeader{
		JobID:          "cpu-aud-1",
		Mode:           modeAudioCMAF,
		InputMode:      inputModeRangeURL,
		SourceRangeURL: "http://127.0.0.1:8096/media/v1/assets/1/direct?ticket=t",
		StartSegment:   0,
		WindowSegments: 2,
		AudioSpec: &ffmpeg.AudioTranscodeSpec{
			Input:             "http://127.0.0.1:8096/media/v1/assets/1/direct?ticket=t",
			AudioStreamIndex:  1,
			AudioCodec:        "aac",
			Channels:          2,
			BitrateBPS:        128_000,
			SegmentDurationMS: 2000,
		},
	}
	var audioFrames int
	if err := pool.ExecuteWindowMediaFrames(ctx, audioJob, nil, func(mediaframe.Header, []byte) error {
		audioFrames++
		return nil
	}); err != nil {
		t.Fatalf("audio job failed: %v", err)
	}
	if audioFrames == 0 {
		t.Fatal("expected audio job to emit frames")
	}

	audioPID := pool.LastAudioHelperPID()
	if audioPID == 0 || audioPID == gpuPID {
		t.Fatalf("expected dedicated CPU audio helper PID distinct from GPU PID %d, got %d", gpuPID, audioPID)
	}
	if got := pool.Stats().JobsServed; got != 1 {
		t.Fatalf("GPU pool JobsServed = %d, want 1 (audio job must not touch GPU pool)", got)
	}
	audStats := pool.AudioStats()
	if audStats == nil || audStats.JobsServed != 1 {
		t.Fatalf("CPU audio pool stats = %+v, want JobsServed=1", audStats)
	}

	// Verify WorkerServer isolates audio_cmaf slots from GPU EncodeSlots so audio
	// runs even when the single GPU video slot is occupied.
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	cfg := Config{
		WorkerID:          "worker-audio-iso",
		ListenAddr:        ":8098",
		SharedSecret:      testSharedSecret,
		EncodeSlots:       1,
		HeartbeatInterval: time.Second,
		DrainTimeout:      time.Second,
		HWBackend:         ffmpeg.BackendSoftware,
	}
	srv := NewWorkerServer(cfg, auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, pool, testLogger())

	// Saturate the single GPU video slot.
	relGPU, ok := srv.tryAcquireSlotWithGrace(ctx, modeWindowCMAF, 0)
	if !ok {
		t.Fatal("failed to acquire GPU slot")
	}
	defer relGPU()
	if srv.FreeSlots() != 0 {
		t.Fatalf("FreeSlots while GPU slot busy = %d, want 0", srv.FreeSlots())
	}

	// Audio job must still succeed via HTTP without being blocked by the busy GPU slot.
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	now := time.Now().UTC()
	req := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", audioJob, nil, now)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("audio request while GPU busy: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("audio status while GPU busy = %d, want 200", resp.StatusCode)
	}

	// /healthz must report AudioPool stats alongside WarmPool.
	hResp, err := ts.Client().Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer hResp.Body.Close()
	var health HealthResponse
	if err := json.NewDecoder(hResp.Body).Decode(&health); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if health.AudioPool == nil || !health.AudioPool.Enabled || health.AudioPool.JobsServed < 2 {
		t.Fatalf("unexpected /healthz audio_pool: %+v", health.AudioPool)
	}
}

func TestWarmPoolCrashRetryAndPoisonAssetCircuitBreaker(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "helper-jobs.log")
	t.Setenv(envWantWarmHelper, "1")
	t.Setenv(envWarmHelperLog, logPath)

	pool := NewWarmPoolExecutor(WarmPoolConfig{
		HelperBin:          os.Args[0],
		HelperArgs:         []string{"-test.run=^TestWarmHelperSubprocess$", "--"},
		PoolSize:           1,
		MaxJobsPerHelper:   256,
		StartupTimeout:     5 * time.Second,
		CancelTimeout:      1 * time.Second,
		RespawnBaseBackoff: 5 * time.Millisecond,
		RespawnMaxBackoff:  20 * time.Millisecond,
		CacheDir:           filepath.Join(tmpDir, "gpu-cache"),
		Hardware:           ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		Logger:             testLogger(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	})

	// 1. Pre-emission crash on range_url retries once transparently and succeeds.
	retryJob := makeWindowJob("preemit-crash-once-1", inputModeRangeURL, 0, 2)
	retryJob.AssetID = 7001
	retryJob.MediaRevision = 1
	var retryFrames int
	if err := pool.ExecuteWindowMediaFrames(ctx, retryJob, nil, func(mediaframe.Header, []byte) error {
		retryFrames++
		return nil
	}); err != nil {
		t.Fatalf("expected transparent retry after pre-emission crash, got err=%v", err)
	}
	if retryFrames == 0 {
		t.Fatal("expected frames after transparent crash retry")
	}

	// 2. Repeated crashes on the same (AssetID, MediaRevision) trip the 2-strike
	//    poison-asset circuit breaker and fast-fail subsequent requests.
	poisonJob := makeWindowJob("preemit-crash-always-1", inputModeRangeURL, 0, 2)
	poisonJob.AssetID = 9009
	poisonJob.MediaRevision = 3
	if err := pool.ExecuteWindowMediaFrames(ctx, poisonJob, nil, func(mediaframe.Header, []byte) error {
		return nil
	}); err == nil {
		t.Fatal("expected error from permanently crashing helper job")
	}
	respawnsBefore := pool.Stats().Respawns

	// Subsequent request for the same poisoned asset must be rejected immediately
	// with ErrUnsupportedInput without crashing another helper.
	nextErr := pool.ExecuteWindowMediaFrames(ctx, poisonJob, nil, func(mediaframe.Header, []byte) error {
		return nil
	})
	if !errors.Is(nextErr, compute.ErrUnsupportedInput) || !strings.Contains(nextErr.Error(), "poison-asset") {
		t.Fatalf("expected poison-asset ErrUnsupportedInput, got %v", nextErr)
	}
	if got := pool.Stats().Respawns; got != respawnsBefore {
		t.Fatalf("poisoned asset triggered extra helper respawn: before=%d after=%d", respawnsBefore, got)
	}
}

func TestBuildHelperJobStartPayloadPreservesCustomGridDuration(t *testing.T) {
	swHW := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}

	winJob := makeWindowJob("custom-grid-win", inputModeRangeURL, 2, 4)
	winJob.WindowSpec.GridDurationMS = 6000
	winPayload, err := buildHelperJobStartPayload(winJob, swHW)
	if err != nil {
		t.Fatalf("buildHelperJobStartPayload(win): %v", err)
	}
	if winPayload.GridDurationMS != 6000 {
		t.Fatalf("window GridDurationMS = %d, want 6000", winPayload.GridDurationMS)
	}

	audJob := workerwire.WindowJobHeader{
		JobID:          "custom-grid-aud",
		Mode:           modeAudioCMAF,
		InputMode:      inputModeRangeURL,
		SourceRangeURL: "http://127.0.0.1:8096/media/v1/assets/1/direct?ticket=t",
		StartSegment:   1,
		WindowSegments: 3,
		AudioSpec: &ffmpeg.AudioTranscodeSpec{
			Input:             "http://127.0.0.1:8096/media/v1/assets/1/direct?ticket=t",
			AudioStreamIndex:  1,
			AudioCodec:        "aac",
			Channels:          2,
			SegmentDurationMS: 2000,
		},
	}
	audPayload, err := buildHelperJobStartPayload(audJob, swHW)
	if err != nil {
		t.Fatalf("buildHelperJobStartPayload(aud): %v", err)
	}
	if audPayload.GridDurationMS != 2000 {
		t.Fatalf("audio GridDurationMS = %d, want 2000", audPayload.GridDurationMS)
	}
}
