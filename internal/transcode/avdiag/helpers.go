// Package avdiag holds test-only generated-window AV diagnostic helpers,
// parsers, and process runners. It must never be imported by production
// packages or linked into cmd/goby.
package avdiag

import (
	"bytes"
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/transcode"
)

const (
	ticksPerSecond                = int64(10_000_000)
	maxDurationTicks              = 30 * 24 * 60 * 60 * ticksPerSecond
	generatedInputMaxBase         = int64(1_000_000_000)
	generatedAudioInputMaxSamples = int64(12_288_000)
	inputFormats                  = "matroska,webm,mov,mp4,m4a,3gp,3g2,mj2,avi,asf,flv,ogg," +
		"mp3,flac,wav,aiff,aac,ac3,eac3,dts,truehd,ape,wv,tta,tak,mpc,mpc8,dsf,iff,amr," +
		"mpeg,mpegts,mpegvideo,h264,hevc,av1,ivf,mjpeg"
)

func generatedUniqueJSON(data []byte) error {
	return transcode.ValidateGeneratedUniqueJSON(data)
}

func hardwareSelection(h transcode.Hardware) (decode, encode string) {
	decode, encode = h.Decode, h.Encode
	if decode == "" {
		decode = "software"
	}
	if encode == "" {
		encode = "software"
	}
	return
}

func generatedClockSeconds(value, numerator, denominator int64) *big.Rat {
	return new(big.Rat).SetFrac(new(big.Int).Mul(big.NewInt(value), big.NewInt(numerator)), big.NewInt(denominator))
}

func generatedSourceRangeRational(value *big.Rat) (transcode.GeneratedRational, error) {
	if !value.Num().IsInt64() || !value.Denom().IsInt64() {
		return transcode.GeneratedRational{}, transcode.ErrTimelineLimit
	}
	return transcode.GeneratedRational{Num: value.Num().Int64(), Den: value.Denom().Int64()}, nil
}

func generatedBoundsDecodeRecord(data []byte, result any, allowed ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return transcode.ErrTimelineProbe
	}
	for field := range fields {
		found := false
		for _, key := range allowed {
			found = found || field == key
		}
		if !found {
			return transcode.ErrTimelineProbe
		}
	}
	if err := json.Unmarshal(data, result); err != nil {
		return transcode.ErrTimelineProbe
	}
	return nil
}

func generatedBoundsTimeBase(value string) (transcode.GeneratedRational, error) {
	numerator, denominator, ok := strings.Cut(value, "/")
	num, numErr := strconv.ParseInt(numerator, 10, 64)
	den, denErr := strconv.ParseInt(denominator, 10, 64)
	if !ok || numErr != nil || denErr != nil || num <= 0 || den <= 0 || num > math.MaxInt32 || den > math.MaxInt32 ||
		strconv.FormatInt(num, 10) != numerator || strconv.FormatInt(den, 10) != denominator {
		return transcode.GeneratedRational{}, transcode.ErrTimelineProbe
	}
	return transcode.GeneratedRational{Num: num, Den: den}, nil
}

func generatedInputTimeBase(value []byte) (int64, int64, error) {
	separator := bytes.IndexByte(value, '/')
	if separator <= 0 || separator >= len(value)-1 {
		return 0, 0, transcode.ErrProgress
	}
	numerator, err := strconv.ParseInt(string(value[:separator]), 10, 64)
	if err != nil || numerator <= 0 || numerator > generatedInputMaxBase {
		return 0, 0, transcode.ErrProgress
	}
	denominator, err := strconv.ParseInt(string(value[separator+1:]), 10, 64)
	if err != nil || denominator <= 0 || denominator > generatedInputMaxBase {
		return 0, 0, transcode.ErrProgress
	}
	gcd := generatedInputGCD(numerator, denominator)
	return numerator / gcd, denominator / gcd, nil
}

func generatedInputGCD(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func generatedInputClockBounded(pts, numerator, denominator int64) bool {
	if numerator <= 0 || numerator > generatedInputMaxBase || denominator <= 0 || denominator > generatedInputMaxBase {
		return false
	}
	limit := (maxDurationTicks / ticksPerSecond) * denominator / numerator
	return pts >= -limit && pts <= limit
}
