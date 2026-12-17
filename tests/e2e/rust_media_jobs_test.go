package e2e_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil"
)

const envWantRustMediaJobsMock = "GO_WANT_RUST_MEDIA_JOBS_MOCK"

func TestRustMediaJobsMockHelper(t *testing.T) {
	if os.Getenv(envWantRustMediaJobsMock) != "1" {
		return
	}
	os.Exit(runRustMediaJobsMockHelper())
}

func writeMockSubRecord(w io.Writer, streamIdx int, codec string, data []byte) error {
	var hdr [1 + 4 + 2]byte
	hdr[0] = media.RustSubRecordKindSubtitle
	binary.BigEndian.PutUint32(hdr[1:5], uint32(int32(streamIdx)))
	binary.BigEndian.PutUint16(hdr[5:7], uint16(len(codec)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := io.WriteString(w, codec); err != nil {
		return err
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

func writeMockFontRecord(w io.Writer, streamIdx int, filename, mime string, data []byte) error {
	var hdr [1 + 4 + 2]byte
	hdr[0] = media.RustSubRecordKindAttachment
	binary.BigEndian.PutUint32(hdr[1:5], uint32(int32(streamIdx)))
	binary.BigEndian.PutUint16(hdr[5:7], uint16(len(filename)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := io.WriteString(w, filename); err != nil {
		return err
	}
	var mimeLen [2]byte
	binary.BigEndian.PutUint16(mimeLen[:], uint16(len(mime)))
	if _, err := w.Write(mimeLen[:]); err != nil {
		return err
	}
	if _, err := io.WriteString(w, mime); err != nil {
		return err
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

func runRustMediaJobsMockHelper() int {
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		fmt.Fprintf(os.Stderr, "open inherited conn: %v\n", err)
		return 2
	}
	defer conn.Close()

	hello, fds, err := conn.RecvMessage()
	for _, f := range fds {
		_ = f.Close()
	}
	if err != nil || hello.Op != helperwire.OpHello {
		return 5
	}

	if err := conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     "software",
		HWContextWarm: true,
		LibavVersion:  "rust-media-jobs-mock/1.0",
		SupportedJobs: []string{
			helperwire.JobKindExtractSubs,
			helperwire.JobKindBuildBIF,
			helperwire.JobKindAnalyzeVideo,
			helperwire.JobKindDetectMarkers,
			helperwire.JobKindResizeImage,
			helperwire.JobKindSubsetFont,
		},
	}); err != nil {
		return 7
	}

	for {
		msg, rxFDs, rerr := conn.RecvMessage()
		if rerr != nil {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			return 0
		}

		switch msg.Op {
		case helperwire.OpShutdown:
			for _, f := range rxFDs {
				_ = f.Close()
			}
			return 0
		case helperwire.OpPing:
			for _, f := range rxFDs {
				_ = f.Close()
			}
			_ = conn.Send(helperwire.Message{Op: helperwire.OpPong})
		case helperwire.OpRun:
			var inFD, outFD *os.File
			for i, role := range msg.FDs {
				if i >= len(rxFDs) {
					break
				}
				switch role {
				case helperwire.FDRoleIn:
					inFD = rxFDs[i]
				case helperwire.FDRoleOut:
					outFD = rxFDs[i]
				default:
					_ = rxFDs[i].Close()
				}
			}

			closeAll := func() {
				if inFD != nil {
					_ = inFD.Close()
					inFD = nil
				}
				if outFD != nil {
					_ = outFD.Close()
					outFD = nil
				}
			}

			var inputMeta struct {
				InputMode string `json:"input_mode"`
				InputURL  string `json:"input_url"`
			}
			_ = json.Unmarshal(msg.Spec, &inputMeta)

			if (inFD == nil && inputMeta.InputURL == "") || (msg.Kind != helperwire.JobKindDetectMarkers && msg.Kind != helperwire.JobKindAnalyzeVideo && outFD == nil) {
				closeAll()
				_ = conn.Send(helperwire.Message{
					Op:      helperwire.OpErr,
					ID:      msg.ID,
					Code:    "missing_fd",
					Message: "required fds missing",
				})
				continue
			}

			// Read input bytes either from the attached SCM_RIGHTS fd or the ephemeral loopback range_url.
			var (
				inPayload []byte
				readErr   error
			)
			if inFD != nil {
				inPayload, readErr = io.ReadAll(inFD)
			} else {
				resp, herr := http.Get(inputMeta.InputURL)
				if herr != nil {
					readErr = herr
				} else {
					inPayload, readErr = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
				}
			}
			if readErr != nil || len(inPayload) == 0 {
				closeAll()
				_ = conn.Send(helperwire.Message{
					Op:      helperwire.OpErr,
					ID:      msg.ID,
					Code:    "input_read_failed",
					Message: fmt.Sprintf("failed reading input: %v", readErr),
				})
				continue
			}

			switch msg.Kind {
			case helperwire.JobKindExtractSubs:
				var spec media.RustExtractSubsSpec
				if err := json.Unmarshal(msg.Spec, &spec); err != nil {
					closeAll()
					_ = conn.Send(helperwire.Message{
						Op:      helperwire.OpErr,
						ID:      msg.ID,
						Code:    "invalid_request",
						Message: err.Error(),
					})
					continue
				}

				var count int64
				if spec.ExtractAttachments {
					if err := writeMockFontRecord(outFD, 9, "SampleFont.ttf", "font/ttf", []byte("OTTO-FAKE-FONT")); err != nil {
						closeAll()
						return 11
					}
					count++
				}
				for _, idx := range spec.StreamIndices {
					codec := "ass"
					payload := []byte(fmt.Sprintf("[Script Info]\n; src=%s\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Track %d\n", string(inPayload), idx))
					if idx%2 == 1 {
						codec = "subrip"
						payload = []byte(fmt.Sprintf("1\n00:00:01,000 --> 00:00:03,000\nTrack %d (%s)\n\n", idx, string(inPayload)))
					}
					if err := writeMockSubRecord(outFD, idx, codec, payload); err != nil {
						closeAll()
						return 12
					}
					count++
				}
				closeAll()
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     msg.ID,
					JobID:  spec.JobID,
					Frames: count,
				})

			case helperwire.JobKindBuildBIF:
				var spec media.RustBuildBIFSpec
				if err := json.Unmarshal(msg.Spec, &spec); err != nil {
					closeAll()
					_ = conn.Send(helperwire.Message{
						Op:      helperwire.OpErr,
						ID:      msg.ID,
						Code:    "invalid_request",
						Message: err.Error(),
					})
					continue
				}
				fakeFrames := [][]byte{
					{0xFF, 0xD8, 0xFF, 0xE0, byte(spec.Width & 0xFF), 0xFF, 0xD9},
					{0xFF, 0xD8, 0xFF, 0xE0, byte(len(inPayload) & 0xFF), 0xFF, 0xD9},
					{0xFF, 0xD8, 0xFF, 0xE0, 0x42, 0xFF, 0xD9},
				}
				if err := testutil.EncodeBIF(outFD, uint32(spec.IntervalMS), fakeFrames); err != nil {
					closeAll()
					_ = conn.Send(helperwire.Message{
						Op:      helperwire.OpErr,
						ID:      msg.ID,
						Code:    "encode_failed",
						Message: err.Error(),
					})
					continue
				}
				closeAll()
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     msg.ID,
					JobID:  spec.JobID,
					Frames: int64(len(fakeFrames)),
				})

			case helperwire.JobKindAnalyzeVideo:
				var spec media.RustAnalyzeVideoSpec
				if err := json.Unmarshal(msg.Spec, &spec); err != nil {
					closeAll()
					_ = conn.Send(helperwire.Message{
						Op:      helperwire.OpErr,
						ID:      msg.ID,
						Code:    "invalid_request",
						Message: err.Error(),
					})
					continue
				}
				bifFrames := 0
				if spec.GenerateBIF && outFD != nil {
					fakeFrames := [][]byte{
						{0xFF, 0xD8, 0xFF, 0xE0, byte(spec.Width & 0xFF), 0xFF, 0xD9},
						{0xFF, 0xD8, 0xFF, 0xE0, byte(len(inPayload) & 0xFF), 0xFF, 0xD9},
					}
					bifFrames = len(fakeFrames)
					_ = testutil.EncodeBIF(outFD, uint32(spec.IntervalMS), fakeFrames)
				}
				closeAll()
				resBytes, _ := json.Marshal(media.RustAnalyzeVideoOutput{
					BIFFrames:     bifFrames,
					BIFIntervalMS: uint32(spec.IntervalMS),
					Markers: []media.DetectedMarker{
						{Kind: "intro", StartMS: 60_000, EndMS: 145_000, Title: "Intro", Confidence: 0.92},
						{Kind: "credits", StartMS: 1_320_000, EndMS: 1_440_000, Title: "Credits", Confidence: 0.88},
					},
					FramesScanned: 48,
					DurationMS:    1_440_000,
				})
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     msg.ID,
					JobID:  spec.JobID,
					Frames: 48,
					Result: resBytes,
				})

			case helperwire.JobKindResizeImage:
				_, _ = outFD.Write(append([]byte("RESIZED:"), inPayload...))
				closeAll()
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     msg.ID,
					Frames: 1,
				})

			case helperwire.JobKindSubsetFont:
				_, _ = outFD.Write(append([]byte("SUBSET:"), inPayload...))
				closeAll()
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     msg.ID,
					Frames: 1,
					Result: json.RawMessage(`{"content_type":"font/woff2"}`),
				})

			case helperwire.JobKindDetectMarkers:
				var spec media.RustDetectMarkersSpec
				_ = json.Unmarshal(msg.Spec, &spec)
				if inFD != nil {
					_, _ = io.ReadAll(inFD)
				}
				closeAll()
				resBytes, _ := json.Marshal(media.RustDetectMarkersOutput{
					Markers: []media.DetectedMarker{
						{Kind: "intro", StartMS: 60_000, EndMS: 145_000, Title: "Intro", Confidence: 0.92},
						{Kind: "credits", StartMS: 1_320_000, EndMS: 1_440_000, Title: "Credits", Confidence: 0.88},
					},
					FramesScanned: 48,
					DurationMS:    1_440_000,
				})
				_ = conn.Send(helperwire.Message{
					Op:     helperwire.OpDone,
					ID:     msg.ID,
					JobID:  spec.JobID,
					Frames: 48,
					Result: resBytes,
				})

			default:
				closeAll()
				_ = conn.Send(helperwire.Message{
					Op:      helperwire.OpErr,
					ID:      msg.ID,
					Code:    "unsupported",
					Message: "unknown job kind",
				})
			}
		}
	}
}

func startMockRustMediaPool(t *testing.T) *gpupool.Pool {
	t.Helper()
	t.Setenv(envWantRustMediaJobsMock, "1")
	pool := gpupool.New(gpupool.Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestRustMediaJobsMockHelper$"},
		Lane:           helperwire.LaneBackground,
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		CacheDir:       t.TempDir(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("start mock background pool: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer closeCancel()
		_ = pool.Close(closeCtx)
	})
	return pool
}

func TestRustSubtitleExtract_BinaryParser(t *testing.T) {
	var buf bytes.Buffer
	if err := writeMockFontRecord(&buf, 7, "NotoSans.otf", "font/otf", []byte{1, 2, 3, 4}); err != nil {
		t.Fatalf("write font record: %v", err)
	}
	if err := writeMockSubRecord(&buf, 2, "ass", []byte("[Script Info]\n")); err != nil {
		t.Fatalf("write sub record: %v", err)
	}
	assManifest := []byte(`{"referenced_fonts":["noto sans"],"codepoints":[32,65]}`)
	buf.WriteByte(media.RustSubRecordKindASSFontsManifest)
	_ = binary.Write(&buf, binary.BigEndian, int32(2))
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(assManifest)))
	buf.Write(assManifest)

	if err := writeMockSubRecord(&buf, 3, "pgs", []byte("PG-RAW")); err != nil {
		t.Fatalf("write pgs record: %v", err)
	}
	pgsManifest := []byte(`{"version":1,"window_ms":60000,"duration_ms":60000,"total_bytes":6,"windows":[]}`)
	buf.WriteByte(media.RustSubRecordKindPGSManifest)
	_ = binary.Write(&buf, binary.BigEndian, int32(3))
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(pgsManifest)))
	buf.Write(pgsManifest)

	subs, fonts, err := media.ParseExtractedSubStream(&buf)
	if err != nil {
		t.Fatalf("parseRustExtractedSubStream: %v", err)
	}
	if len(fonts) != 1 {
		t.Fatalf("got %d fonts, want 1", len(fonts))
	}
	if fonts[0].StreamIndex != 7 || fonts[0].Filename != "NotoSans.otf" || fonts[0].MimeType != "font/otf" || !bytes.Equal(fonts[0].Data, []byte{1, 2, 3, 4}) {
		t.Fatalf("unexpected font: %+v", fonts[0])
	}
	if len(subs) != 2 {
		t.Fatalf("got %d subs, want 2", len(subs))
	}
	if subs[0].StreamIndex != 2 || subs[0].Codec != "ass" || string(subs[0].Data) != "[Script Info]\n" || !bytes.Equal(subs[0].ASSFontsJSON, assManifest) {
		t.Fatalf("unexpected sub[0]: %+v", subs[0])
	}
	if subs[1].StreamIndex != 3 || subs[1].Codec != "pgs" || string(subs[1].Data) != "PG-RAW" || !bytes.Equal(subs[1].PGSManifestJSON, pgsManifest) {
		t.Fatalf("unexpected sub[1]: %+v", subs[1])
	}

	// Reject unknown record kind.
	if _, _, err := media.ParseExtractedSubStream(bytes.NewReader([]byte{99, 0, 0, 0, 1})); err == nil {
		t.Fatal("expected error for unknown record kind")
	}
	// Reject truncated record.
	if _, _, err := media.ParseExtractedSubStream(bytes.NewReader([]byte{media.RustSubRecordKindSubtitle, 0, 0})); err == nil {
		t.Fatal("expected error for truncated record")
	}
}

func TestRustSubtitleExtract_EndToEnd(t *testing.T) {
	pool := startMockRustMediaPool(t)

	rootDir := t.TempDir()
	fixturePath := filepath.Join(rootDir, "episode01.mkv")
	if err := os.WriteFile(fixturePath, []byte("MKV-FIXTURE-BYTES"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer backend.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	subs, fonts, err := media.RunExtractSubtitles(ctx, pool, nil, backend, "episode01.mkv", []int{2, 3}, true)
	if err != nil {
		t.Fatalf("runRustSubtitleExtract: %v", err)
	}
	if len(fonts) != 1 {
		t.Fatalf("got %d fonts, want 1", len(fonts))
	}
	if fonts[0].Filename != "SampleFont.ttf" || fonts[0].MimeType != "font/ttf" || string(fonts[0].Data) != "OTTO-FAKE-FONT" {
		t.Fatalf("unexpected font: %+v", fonts[0])
	}
	if len(subs) != 2 {
		t.Fatalf("got %d subs, want 2", len(subs))
	}
	if subs[0].StreamIndex != 2 || subs[0].Codec != "ass" || !bytes.Contains(subs[0].Data, []byte("MKV-FIXTURE-BYTES")) {
		t.Fatalf("unexpected sub[0]: %+v", subs[0])
	}
	if subs[1].StreamIndex != 3 || subs[1].Codec != "subrip" || !bytes.Contains(subs[1].Data, []byte("Track 3")) {
		t.Fatalf("unexpected sub[1]: %+v", subs[1])
	}
}

func TestRustBuildBIF_EndToEnd(t *testing.T) {
	pool := startMockRustMediaPool(t)

	rootDir := t.TempDir()
	fixturePath := filepath.Join(rootDir, "movie.mp4")
	if err := os.WriteFile(fixturePath, []byte("MP4-FIXTURE-DATA-12345"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	posixBackend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer posixBackend.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Zero-copy POSIX file fd path.
	raw, err := media.RunBuildBIF(ctx, pool, nil, posixBackend, "movie.mp4", 5_000, 320)
	if err != nil {
		t.Fatalf("runRustBuildBIF (POSIX): %v", err)
	}
	arch, err := bif.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("bif.Decode (POSIX): %v", err)
	}
	if arch.IntervalMS != 5_000 || len(arch.Frames) != 3 {
		t.Fatalf("unexpected BIF archive: interval=%d frames=%d", arch.IntervalMS, len(arch.Frames))
	}
	if arch.Frames[1].Data[4] != byte(len("MP4-FIXTURE-DATA-12345")) {
		t.Fatalf("expected input length marker in frame[1], got 0x%02X", arch.Frames[1].Data[4])
	}

	// 2. Streaming pipe fallback path (in-memory backend).
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"stream.mkv": []byte("MEM-STREAM-BYTES"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	rawMem, err := media.RunBuildBIF(ctx, pool, nil, memBackend, "stream.mkv", 10_000, 320)
	if err != nil {
		t.Fatalf("runRustBuildBIF (MemoryBackend): %v", err)
	}
	archMem, err := bif.Decode(bytes.NewReader(rawMem))
	if err != nil {
		t.Fatalf("bif.Decode (MemoryBackend): %v", err)
	}
	if archMem.IntervalMS != 10_000 || len(archMem.Frames) != 3 {
		t.Fatalf("unexpected MemoryBackend BIF archive: interval=%d frames=%d", archMem.IntervalMS, len(archMem.Frames))
	}

	// 3. Disabled pool returns ErrHelperUnavailable.
	if _, err := media.RunBuildBIF(ctx, nil, nil, posixBackend, "movie.mp4", 10_000, 320); !errors.Is(err, gpupool.ErrHelperUnavailable) {
		t.Fatalf("expected ErrHelperUnavailable for nil pool, got %v", err)
	}
}

func TestRustDetectMarkers_EndToEnd(t *testing.T) {
	pool := startMockRustMediaPool(t)
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "ep01.mkv"), []byte("FAKE-EPISODE"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer backend.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	markers, err := media.RunDetectMarkers(ctx, pool, nil, backend, "ep01.mkv", 1_440_000)
	if err != nil {
		t.Fatalf("runRustDetectMarkers: %v", err)
	}
	if len(markers) != 2 {
		t.Fatalf("got %d markers, want 2: %+v", len(markers), markers)
	}
	if markers[0].Kind != "intro" || markers[0].StartMS != 60_000 || markers[0].EndMS != 145_000 {
		t.Fatalf("unexpected intro marker: %+v", markers[0])
	}
	if markers[1].Kind != "credits" || markers[1].StartMS != 1_320_000 || markers[1].EndMS != 1_440_000 {
		t.Fatalf("unexpected credits marker: %+v", markers[1])
	}
}

func TestRustAnalyzeVideoAndSCMRightsFileJobs_EndToEnd(t *testing.T) {
	pool := startMockRustMediaPool(t)
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "ep01.mkv"), []byte("FAKE-EPISODE"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer backend.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	bifRaw, out, err := media.RunAnalyzeVideo(ctx, pool, nil, backend, "ep01.mkv", 10_000, 320, 1_440_000, true, true)
	if err != nil {
		t.Fatalf("RunAnalyzeVideo: %v", err)
	}
	if len(bifRaw) == 0 || out.BIFFrames != 2 {
		t.Fatalf("unexpected BIF result: bytes=%d frames=%d", len(bifRaw), out.BIFFrames)
	}
	if len(out.Markers) != 2 || out.Markers[0].Kind != "intro" || out.Markers[1].Kind != "credits" {
		t.Fatalf("unexpected markers from analyze_video: %+v", out.Markers)
	}

	// Verify SCM_RIGHTS file FD passing for ResizeImageFile and SubsetFontFile.
	imgPath := filepath.Join(rootDir, "poster.jpg")
	if err := os.WriteFile(imgPath, []byte("IMG-BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}
	imgF, err := os.Open(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer imgF.Close()
	resized, ct, err := media.ResizeImageFile(ctx, pool, imgF, 320, 0, 85, "webp")
	if err != nil {
		t.Fatalf("ResizeImageFile: %v", err)
	}
	if string(resized) != "RESIZED:IMG-BYTES" || ct != "image/webp" {
		t.Fatalf("ResizeImageFile = (%q, %q)", string(resized), ct)
	}

	fontPath := filepath.Join(rootDir, "sub.ttf")
	if err := os.WriteFile(fontPath, []byte("TTF-BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}
	fontF, err := os.Open(fontPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fontF.Close()
	subset, fct, err := media.SubsetFontFile(ctx, pool, fontF, 0, []uint32{65, 66}, "woff2")
	if err != nil {
		t.Fatalf("SubsetFontFile: %v", err)
	}
	if string(subset) != "SUBSET:TTF-BYTES" || fct != "font/woff2" {
		t.Fatalf("SubsetFontFile = (%q, %q)", string(subset), fct)
	}
}
