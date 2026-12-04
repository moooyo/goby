package media

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func previewStreamTestSetup(t *testing.T, duration, interval int64) (Info, Stream, analysisVisualPlan, AnalysisLimits) {
	t.Helper()
	info, stream := visualAnalysisTestInfo()
	info.DurationTicks, info.FormatStartTicks, info.FormatStartKnown = duration, 0, true
	limits := DefaultAnalysisLimits()
	plan, err := analysisPreviewOptions(info, stream, PreviewAnalysisOptions{Width: 240, IntervalTicks: interval}, limits)
	if err != nil {
		t.Fatal(err)
	}
	return info, stream, plan, limits
}

func previewStreamTestTranscript(ptsMillis []int64) string {
	var builder strings.Builder
	builder.WriteString("[Parsed_showinfo_1 @ 0x1] [info] config in time_base: 1/1000, frame_rate: 25/1\n")
	for index, pts := range ptsMillis {
		fmt.Fprintf(&builder, "[Parsed_showinfo_1 @ 0x1] [info] n:%d pts:%d pts_time:%d.%03d duration:40 fmt:yuv420p sar:1/1 s:1920x1080 i:P iskey:1 type:I\n",
			index, pts, pts/1000, pts%1000)
	}
	return builder.String()
}

func TestAnalysisPreviewSinglePassKeyFrameCommandShape(t *testing.T) {
	_, stream, plan, limits := previewStreamTestSetup(t, 8100*TicksPerSecond/1000, TicksPerSecond)
	args, err := buildAnalysisPreviewArgs(stream, plan, limits, true)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(args, " ")
	for _, required := range []string{"-skip_frame nokey", "showinfo@analysis_source=checksum=0", "scale=240:135:flags=area,setsar=1,format=rgb24", "-c:v rawvideo", "-f rawvideo"} {
		if !strings.Contains(text, required) {
			t.Errorf("single-pass preview command missing %q: %s", required, text)
		}
	}
	for _, forbidden := range []string{"-debug_ts", "select='eq(n,0)'", "trim=", "setpts", "fps=", "-frames", "-t ", "-ss "} {
		if strings.Contains(text, forbidden) {
			t.Errorf("single-pass preview command contains forbidden %q: %s", forbidden, text)
		}
	}

	fallback, err := buildAnalysisPreviewArgs(stream, plan, limits, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(fallback, " "), "-skip_frame") {
		t.Fatalf("non-keyframe fallback command still contained -skip_frame: %v", fallback)
	}
}

func TestAnalysisPreviewStreamLogParsesFramesAndRejectsErrors(t *testing.T) {
	info, stream, plan, limits := previewStreamTestSetup(t, 8100*TicksPerSecond/1000, TicksPerSecond)
	log, err := newAnalysisPreviewStreamLog(info, stream, plan, limits)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Write([]byte(previewStreamTestTranscript([]int64{0, 3000, 7000}))); err != nil {
		t.Fatal(err)
	}
	log.Close(nil)
	wantTicks := []int64{0, 3 * TicksPerSecond, 7 * TicksPerSecond}
	for i, want := range wantTicks {
		frame, ok, err := log.next(context.Background())
		if err != nil || !ok || frame.actual != want || !frame.inRange {
			t.Fatalf("frame %d = %+v, ok=%v, err=%v; want actual=%d", i, frame, ok, err, want)
		}
	}
	if _, ok, err := log.next(context.Background()); err != nil || ok {
		t.Fatalf("expected EOF after 3 frames: ok=%v, err=%v", ok, err)
	}
	if err := log.result(); err != nil {
		t.Fatalf("unexpected log result error: %v", err)
	}

	// Decoder error lines must fail closed.
	errLog, err := newAnalysisPreviewStreamLog(info, stream, plan, limits)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := errLog.Write([]byte("[h264 @ 0x1] [error] corrupted macroblock\n")); !errors.Is(err, ErrAnalysisUnproven) {
		t.Fatalf("decoder error returned %v, want ErrAnalysisUnproven", err)
	}

	// Context cancellation on next() must unblock promptly.
	waitLog, err := newAnalysisPreviewStreamLog(info, stream, plan, limits)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := waitLog.next(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait returned %v", err)
	}
}

func TestScaleAnalysisPreviewRGBPreservesSolidColorAndDimensions(t *testing.T) {
	srcW, srcH := 400, 224
	src := make([]byte, srcW*srcH*3)
	for i := 0; i < len(src); i += 3 {
		src[i], src[i+1], src[i+2] = 210, 45, 90
	}
	for _, dst := range [][2]int{{400, 224}, {320, 180}, {240, 136}} {
		out := scaleAnalysisPreviewRGB(src, srcW, srcH, dst[0], dst[1])
		if len(out) != dst[0]*dst[1]*3 {
			t.Fatalf("scaled size %dx%d = %d", dst[0], dst[1], len(out))
		}
		for i := 0; i < len(out); i += 3 {
			if out[i] != 210 || out[i+1] != 45 || out[i+2] != 90 {
				t.Fatalf("scaled solid pixel at %d = (%d,%d,%d)", i/3, out[i], out[i+1], out[i+2])
			}
		}
	}
}
