package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil"
)

// TestPG17RealEncodedSegmentTail uses real worker output and local synthetic
// media. A correct playlist and segment header do not prove the samples exist.
func TestPG17RealEncodedSegmentTail(t *testing.T) {
	requirePG17TestURL(t)
	videoWorker, cpuWorker := compute.ResolveWorkerBins("")
	if videoWorker == "" || cpuWorker == "" {
		t.Skip("install the Rust video and CPU workers to test encoded tails")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not found")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	mediaRoot, samplesDir := t.TempDir(), t.TempDir()

	const videoFrames = 197
	pulsePath := filepath.Join(samplesDir, "tail-pulse.s16le")
	if err := os.WriteFile(pulsePath, encodedTailPulseFixture(), 0o600); err != nil {
		t.Fatal(err)
	}
	// The video ends after five frames past 8s; the PCM stream makes the
	// container end exactly 1ms below, or at, the grid's 250ms threshold.
	const videoEnd = videoFrames * time.Second / 24
	type tailCase struct {
		title string
		endMS int
		seek  bool
	}
	var cases []tailCase
	for _, endMS := range []int{8249, 8250} {
		for _, mode := range []string{"Numbered", "Seek"} {
			title := fmt.Sprintf("Tail %d %s", endMS, mode)
			source := "testsrc2"
			if mode == "Seek" {
				source = "smptebars"
			}
			path := filepath.Join(mediaRoot, title+" (2026).mov")
			runEncodedTailTool(t, ctx, ffmpeg, "-nostdin", "-v", "error",
				"-f", "lavfi", "-i", source+"=size=192x128:rate=24:duration=9",
				"-f", "s16le", "-ar", "48000", "-ac", "1", "-i", pulsePath,
				"-vf", fmt.Sprintf("trim=end_frame=%d", videoFrames), "-af", fmt.Sprintf("atrim=end_sample=%d", endMS*encodedTailSampleRate/1000),
				"-c:v", "mpeg4", "-threads:v", "1", "-g", "48", "-c:a", "pcm_s16le", path)
			cases = append(cases, tailCase{title: title, endMS: endMS, seek: mode == "Seek"})
		}
	}

	db, dbURL := testutil.OpenCleanRoomDBURL(t)
	var libID int64
	if err := db.QueryRow(ctx, `INSERT INTO libraries(name, kind, storage_uri) VALUES('Tail Fixtures', 'movie', $1) RETURNING id`, mediaRoot).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	node, err := NewPGNode(ctx, Config{
		NodeID: "encoded-tail-e2e", DatabaseURL: dbURL, TicketSecret: strings.Repeat("t", 32),
		MediaRoot: mediaRoot, BlobDir: t.TempDir(), GPUCacheDir: t.TempDir(), SegCacheMaxMB: 32,
		HWBackend: hwspec.BackendSoftware, HelperBin: videoWorker, WarmPoolSize: 1, TranscodeGridMS: 4000,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := node.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if node.LocalHardware().Backend != hwspec.BackendSoftware || node.helperRuntime.VideoPool == nil || node.helperRuntime.CPUPool == nil {
		t.Fatal("expected actual software video and CPU worker pools")
	}
	node.helperRuntime.Start(ctx)
	allow := true
	if _, err := node.identity.CreateUser(ctx, identity.CreateUserInput{
		Username: "tail-viewer", Password: "tail-viewer-e2e", Role: identity.RoleUser,
		AllowTranscode: &allow, AllowedLibraries: []int64{libID},
	}); err != nil {
		t.Fatal(err)
	}
	backend, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	if _, err := node.scanner.ScanLibrary(ctx, ingest.LibraryTarget{LibraryID: libID, Kind: ingest.LibraryKindMovie, Backend: backend}); err != nil {
		t.Fatal(err)
	}
	if err := node.catalog.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(node.Handler())
	defer server.Close()
	client := server.Client()
	client.Timeout = 15 * time.Second
	token, _ := pgTestNativeLogin(t, server.URL, "tail-viewer", "tail-viewer-e2e")

	for _, tc := range cases {
		t.Run(tc.title, func(t *testing.T) {
			var itemID int64
			if err := db.QueryRow(ctx, `SELECT id FROM catalog_items WHERE library_id=$1 AND title=$2`, libID, tc.title).Scan(&itemID); err != nil {
				t.Fatal(err)
			}
			zero := int64(0)
			var session apiv1.PlaybackSessionResponse
			doJSON(t, client, http.MethodPost, server.URL+"/api/v1/playback/sessions", token, apiv1.CreatePlaybackSessionRequest{
				ItemID: itemID, StartPositionMS: &zero, ForceTranscode: true,
				Client: playback.ClientCapability{Containers: []string{"mp4", "cmaf"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, PreferCMAFHLS: true},
			}, http.StatusOK, &session)
			native := session.NativeStream
			if session.Tier != playback.TierWindowTranscode || native == nil || native.Video == nil || native.Audio == nil {
				t.Fatalf("expected split H.264/AAC window transcode, got tier=%q", session.Tier)
			}
			if native.DurationMS != int64(tc.endMS) || native.GridDurationMS != 4000 {
				t.Fatalf("expected duration %dms on a 4s grid, got %dms / %dms", tc.endMS, native.DurationMS, native.GridDurationMS)
			}
			masterURL := server.URL + session.StreamURL
			master := fetchBytes(t, client, masterURL, http.StatusOK)
			videoPlaylists, _ := tailPlaylistEntries(master)
			if len(videoPlaylists) == 0 {
				t.Fatal("HLS master has no video variant")
			}
			for _, lane := range []struct {
				codec, playlistURI string
				track              *apiv1.NativeStreamTrackDTO
			}{
				{"h264", videoPlaylists[0], native.Video},
				{"aac", tailPlaylistAttributeURI(t, master, "#EXT-X-MEDIA:TYPE=AUDIO,"), native.Audio},
			} {
				t.Run(lane.codec, func(t *testing.T) {
					playlistURL := resolveTailURI(t, masterURL, lane.playlistURI)
					playlist := fetchBytes(t, client, playlistURL, http.StatusOK)
					segments, durations := tailPlaylistEntries(playlist)
					want := []string{"4.000", "4.249"}
					if tc.endMS == 8250 {
						want = []string{"4.000", "4.000", "0.250"}
					}
					if !reflect.DeepEqual(durations, want) || len(segments) != len(want) {
						t.Fatalf("expected HLS durations %v, got %v across %d URIs", want, durations, len(segments))
					}
					index := len(want) - 1
					hlsTail := resolveTailURI(t, playlistURL, segments[index])
					nativeTail := server.URL + strings.ReplaceAll(lane.track.SegmentURLTemplate, "{index}", strconv.Itoa(index))
					nativeSeek := server.URL + strings.ReplaceAll(lane.track.SeekURLTemplate, "{ms}", "8100")
					initURL := resolveTailURI(t, playlistURL, tailPlaylistAttributeURI(t, playlist, "#EXT-X-MAP:"))
					var init []byte
					firstURL := hlsTail
					if tc.seek {
						firstURL = nativeSeek // a separate asset, with no preceding worker requests
					} else {
						init = fetchBytes(t, client, initURL, http.StatusOK)
						for _, seg := range segments[:index] {
							fetchBytes(t, client, resolveTailURI(t, playlistURL, seg), http.StatusOK)
						}
					}
					resp := mustDoReq(t, client, http.MethodGet, firstURL, "", nil)
					defer resp.Body.Close()
					assertStatus(t, resp, http.StatusOK)
					for key, expected := range map[string]int{"X-Goby-Seg-Index": index, "X-Goby-Seg-Count": len(want), "X-Goby-Seg-End-MS": tc.endMS} {
						if got := resp.Header.Get(key); got != strconv.Itoa(expected) {
							t.Errorf("%s = %q, want %d", key, got, expected)
						}
					}
					if tc.seek && resp.Header.Get("X-Goby-Cache") != "MISS" {
						t.Fatal("cold seek unexpectedly found a cached segment")
					}
					fragment, err := io.ReadAll(resp.Body)
					if err != nil {
						t.Fatal(err)
					}
					if tc.seek {
						init = fetchBytes(t, client, initURL, http.StatusOK)
					}
					for _, path := range []string{hlsTail, nativeTail, nativeSeek} {
						if path != firstURL && !bytes.Equal(fragment, fetchBytes(t, client, path, http.StatusOK)) {
							t.Error("numbered HLS/Native and Native time-seek return different segment bytes")
						}
					}
					afterEOF := server.URL + strings.ReplaceAll(lane.track.SegmentURLTemplate, "{index}", strconv.Itoa(index+1))
					fetchBytes(t, client, afterEOF, http.StatusNotFound)

					file := filepath.Join(samplesDir, tc.title+"-"+lane.codec+".mp4")
					if err := os.WriteFile(file, append(init, fragment...), 0o600); err != nil {
						t.Fatal(err)
					}
					end, frames := encodedTailEnd(t, ctx, ffprobe, file, lane.codec)
					t.Logf("HLS durations %v; %s decodes %d frames through %s", durations, lane.codec, frames, end)
					if lane.codec == "h264" {
						runEncodedTailTool(t, ctx, ffmpeg, "-nostdin", "-v", "error", "-xerror", "-i", file, "-f", "null", "-")
						wantFrames := videoFrames - index*4*24
						if frames != wantFrames || end < videoEnd-time.Millisecond || end > videoEnd+time.Millisecond {
							t.Errorf("encoded video has %d frames ending at %s, want %d frames ending at source video end %s", frames, end, wantFrames, videoEnd)
						}
					} else {
						wantEnd := time.Duration(tc.endMS) * time.Millisecond
						const aacFrame = 1024 * time.Second / encodedTailSampleRate
						// The worker timestamps AAC priming inside the output timeline.
						// Preserve source coverage, allowing one frame of priming and
						// millisecond rounding rather than dropping the final packet.
						if end < wantEnd-time.Millisecond || end > wantEnd+aacFrame+time.Millisecond {
							t.Errorf("encoded AAC ends at %s, want source coverage through %s with at most one frame of priming", end, wantEnd)
						}
						pcm := runEncodedTailTool(t, ctx, ffmpeg, "-nostdin", "-v", "error", "-xerror", "-i", file,
							"-map", "0:a:0", "-ac", "1", "-ar", "48000", "-f", "f32le", "pipe:1")
						assertEncodedTailPulse(t, pcm)
					}
				})
			}
		})
	}
}

const (
	encodedTailSampleRate     = 48000
	encodedTailPulseFrequency = 3550
	encodedTailMinAmplitude   = 0.25
)

func encodedTailPulseFixture() []byte {
	// Put the only audible signal after the last source video frame, but
	// entirely before the end of both audio fixtures. Keep each file's
	// duration independent of the pulse (the caller trims the silent PCM).
	const start = 8221 * encodedTailSampleRate / 1000
	const length = 23 * encodedTailSampleRate / 1000
	pcm := make([]byte, 2*9*encodedTailSampleRate)
	for i := range length {
		gain := min(1.0, float64(min(i, length-1-i))/90)
		tone := math.Sin(2 * math.Pi * encodedTailPulseFrequency * float64(i) / encodedTailSampleRate)
		binary.LittleEndian.PutUint16(pcm[2*(start+i):], uint16(int16(math.Round(12000*gain*tone))))
	}
	return pcm
}

func assertEncodedTailPulse(t *testing.T, pcm []byte) {
	t.Helper()
	if len(pcm)%4 != 0 {
		t.Fatalf("FFmpeg returned %d bytes, not complete float PCM samples", len(pcm))
	}
	peak := encodedTailPulseAmplitude(pcm)
	t.Logf("decoded AAC tail pulse at %d Hz: amplitude %.3f", encodedTailPulseFrequency, peak)
	if peak < encodedTailMinAmplitude {
		t.Errorf("decoded AAC lost the %d Hz tail pulse (amplitude %.3f < %.2f)", encodedTailPulseFrequency, peak, encodedTailMinAmplitude)
	}
}

func encodedTailPulseAmplitude(pcm []byte) float64 {
	// Search relative to the end of the decoded fragment so that AAC priming
	// and final packet padding do not make a surviving pulse fail by a few ms.
	const span = 85 * encodedTailSampleRate / 1000
	const width = 16 * encodedTailSampleRate / 1000
	const step = 2 * encodedTailSampleRate / 1000
	n := len(pcm) / 4
	var peak float64
	for start := max(0, n-span); start+width <= n; start += step {
		var real, imag float64
		for i := range width {
			v := float64(math.Float32frombits(binary.LittleEndian.Uint32(pcm[(start+i)*4:])))
			sin, cos := math.Sincos(2 * math.Pi * encodedTailPulseFrequency * float64(i) / encodedTailSampleRate)
			real += v * cos
			imag += v * sin
		}
		peak = max(peak, 2*math.Hypot(real, imag)/width)
	}
	return peak
}

func TestEncodedTailPulseRejectsSilencedTail(t *testing.T) {
	// Preserve the PCM length while removing the end of the signal; this is
	// intentionally not a duration regression.
	const start = 8200 * encodedTailSampleRate / 1000
	const end = 8275 * encodedTailSampleRate / 1000
	const cut = 8227 * encodedTailSampleRate / 1000
	fixture := encodedTailPulseFixture()
	pcm := make([]byte, 4*(end-start))
	for i := start; i < end; i++ {
		v := float32(int16(binary.LittleEndian.Uint16(fixture[i*2:]))) / 32768
		binary.LittleEndian.PutUint32(pcm[(i-start)*4:], math.Float32bits(v))
	}
	if got := encodedTailPulseAmplitude(pcm); got < encodedTailMinAmplitude {
		t.Fatalf("intact fixture amplitude %.3f, want >= %.2f", got, encodedTailMinAmplitude)
	}
	clear(pcm[(cut-start)*4:])
	if got := encodedTailPulseAmplitude(pcm); got >= encodedTailMinAmplitude {
		t.Fatalf("partially silenced fixture amplitude %.3f, want < %.2f", got, encodedTailMinAmplitude)
	}
}

func runEncodedTailTool(t *testing.T, ctx context.Context, bin string, args ...string) []byte {
	t.Helper()
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", filepath.Base(bin), err, out)
	}
	return out
}

func encodedTailEnd(t *testing.T, ctx context.Context, ffprobe, path, wantCodec string) (time.Duration, int) {
	t.Helper()
	// On a self-contained fragment FFmpeg reads this end from the MP4 time
	// scale, tfdt and trun. Packet duration alone may infer an entire AAC frame
	// for a last sample whose stored presentation duration is shorter.
	out := runEncodedTailTool(t, ctx, ffprobe, "-v", "error", "-count_frames", "-show_entries", "stream=codec_name,time_base,duration_ts,nb_read_frames", "-of", "json", path)
	var result struct {
		Streams []struct {
			Codec    string `json:"codec_name"`
			TimeBase string `json:"time_base"`
			End      int64  `json:"duration_ts"`
			Frames   int    `json:"nb_read_frames,string"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &result); err != nil || len(result.Streams) != 1 {
		t.Fatalf("ffprobe expected one stream: %v: %s", err, out)
	}
	stream := result.Streams[0]
	var num, den int64
	if _, err := fmt.Sscanf(stream.TimeBase, "%d/%d", &num, &den); err != nil || num <= 0 || den <= 0 || stream.End <= 0 || stream.Frames <= 0 || stream.Codec != wantCodec {
		t.Fatalf("invalid encoded stream: %+v", stream)
	}
	return time.Duration(num*stream.End) * time.Second / time.Duration(den), stream.Frames
}

func tailPlaylistEntries(body []byte) (uris, durations []string) {
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		if s, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			duration, _, _ := strings.Cut(s, ",")
			durations = append(durations, duration)
		} else if line != "" && line[0] != '#' {
			uris = append(uris, line)
		}
	}
	return uris, durations
}

func tailPlaylistAttributeURI(t *testing.T, body []byte, prefix string) string {
	t.Helper()
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, prefix) {
			_, tail, ok := strings.Cut(line, `URI="`)
			if uri, _, closed := strings.Cut(tail, `"`); ok && closed {
				return uri
			}
		}
	}
	t.Fatalf("playlist has no %s URI", prefix)
	return ""
}

func resolveTailURI(t *testing.T, base, uri string) string {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	child, err := u.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	return child.String()
}
