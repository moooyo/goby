package media

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"testing"
)

func visualAnalysisTestInfo() (Info, Stream) {
	stream := Stream{Index: 2, CodecType: "video", Codec: "h264", Width: 1920, Height: 1080, TimeBase: "1/1000"}
	return Info{FormatStartKnown: true, FormatStartTicks: TicksPerSecond, DurationTicks: 15 * TicksPerSecond / 10, Streams: []Stream{stream}}, stream
}

func visualAnalysisPacket(index int, pts string) string {
	return fmt.Sprintf("[vist#0:%d/h264 @ 0x1] [info] demuxer -> ist_index:0:%d type:video pkt_pts:%s pkt_pts_time:0 pkt_dts:0 pkt_dts_time:0 duration:40 duration_time:0.04\n", index, index, pts)
}

func TestAnalysisPTSUsesExactRationalsAndRejectsUnknownValues(t *testing.T) {
	base := big.NewRat(1, 90000)
	if ticks, err := analysisVisualTicks(90001, base, TicksPerSecond); err != nil || ticks != 111 {
		t.Fatalf("fractional timestamp = %d, %v", ticks, err)
	}
	if _, err := analysisVisualTicks(math.MaxInt64, big.NewRat(1, 1), math.MinInt64); err == nil {
		t.Fatal("overflowed timestamp was accepted")
	}
	for _, value := range []string{"NOPTS", "N/A", "-9223372036854775808", "9223372036854775808"} {
		if _, err := analysisPTSInteger(value); err == nil {
			t.Errorf("unknown PTS %q was accepted", value)
		}
	}
	for _, value := range []string{"0/1", "1/0", "-1/90", "1/2147483648", "1", "1/2/3"} {
		if _, err := analysisTimeBase(value); err == nil {
			t.Errorf("invalid time base %q was accepted", value)
		}
	}
}

func TestAnalysisPacketPTSBoundsReorderingAndAuditOnly(t *testing.T) {
	_, stream := visualAnalysisTestInfo()
	audit, err := newAnalysisPacketPTS(stream, 10000)
	if err != nil {
		t.Fatal(err)
	}
	for _, pts := range []string{"3000", "1000", "2000"} {
		if _, err := audit.line(visualAnalysisPacket(2, pts)); err != nil {
			t.Fatal(err)
		}
	}
	if err := audit.match(90000, big.NewRat(1, 90000)); err != nil {
		t.Fatalf("exact rescale failed: %v", err)
	}
	if err := audit.match(90000, big.NewRat(1, 90000)); err == nil {
		t.Fatal("a consumed packet PTS was reused")
	}
	for index := 0; index < maxAnalysisPendingPTS; index++ {
		_, err = audit.line(visualAnalysisPacket(2, fmt.Sprint(100000+index)))
		if err != nil {
			break
		}
	}
	if !errors.Is(err, ErrAnalysisBudget) {
		t.Fatalf("pending budget returned %v", err)
	}
	observer, err := newAnalysisPacketPTSAudit(stream, maxAnalysisPendingPTS+2)
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < maxAnalysisPendingPTS+1; index++ {
		if _, err := observer.line(visualAnalysisPacket(2, fmt.Sprint(index))); err != nil {
			t.Fatalf("audit-only retained pending timestamps: %v", err)
		}
	}
	if len(observer.pending) != 0 {
		t.Fatal("audit-only retained timestamp data")
	}
}
