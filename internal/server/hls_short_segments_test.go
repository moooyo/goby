package server

import (
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func TestNativeHLS3SPilotManifestBudgetUsesEscapedBoundURLs(t *testing.T) {
	play := library.PlaySession{
		ID: "play_" + strings.Repeat("a", 32), ItemID: strings.Repeat("b", 32),
		MediaSourceID: "src_" + strings.Repeat("b", 32), DeviceID: "bounded-device",
	}
	plan := transcode.Plan{DurationTicks: nativeHLSPilotMaxDuration, VideoCodec: "h264"}
	token := strings.Repeat("c", 43)
	if !nativeHLSPilotManifestFits(play, plan, token) {
		t.Fatal("an ordinary ninety-minute output did not fit the pilot budget")
	}
	play.DeviceID = strings.Repeat("界", 40) // URL escaping expands this to 360 bytes.
	if nativeHLSPilotManifestFits(play, plan, token) {
		t.Fatal("the estimate ignored escaped device metadata in each segment URL")
	}
	plan.DurationTicks = 3 * media.TicksPerSecond
	if !nativeHLSPilotManifestFits(play, plan, token) {
		t.Fatal("a short presentation with the same valid URL was excluded")
	}
}
