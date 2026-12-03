//go:build linux

package transcode

import (
	"context"
	"os"
	"syscall"
)

// MeasureGeneratedWindowSegment binds physical framing, every demuxed packet
// and the first independently restartable access unit to the same retained
// bytes. A single identity fence spans the entire sequence; separate helpers'
// individual fences cannot establish that bytes stayed unchanged between them.
// This evidence still needs normally completed source input association before
// the publisher can assign an exact source range to the segment.
func MeasureGeneratedWindowSegment(ctx context.Context, ffprobe string, plan Plan, initialization, segment *os.File) (GeneratedSegmentBounds, error) {
	if ValidatePlan(plan) != nil || !plan.HLS.Window.RequireInputEvidence || !GeneratedWindowClosureEligible(plan) {
		return GeneratedSegmentBounds{}, ErrInvalidPlan
	}
	return measureGeneratedWindowSegment(ctx, ffprobe, plan, initialization, segment)
}

// MeasureGeneratedAVWindowSegment verifies physical framing, full A/V packet
// envelopes, and first-frame video restartability for one NativeClockV3 segment.
func MeasureGeneratedAVWindowSegment(ctx context.Context, ffprobe string, plan Plan, initialization, segment *os.File) (GeneratedSegmentBounds, error) {
	if ValidatePlan(plan) != nil || plan.HLS.Window.NativeClockVersion != GeneratedWindowNativeClockV3 || !GeneratedWindowAVNativeClockEligible(plan) {
		return GeneratedSegmentBounds{}, ErrInvalidPlan
	}
	return measureGeneratedWindowSegment(ctx, ffprobe, plan, initialization, segment)
}

func measureGeneratedWindowSegment(ctx context.Context, ffprobe string, plan Plan, initialization, segment *os.File) (GeneratedSegmentBounds, error) {
	var empty GeneratedSegmentBounds
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	segType := GeneratedWindowSegmentType(plan)
	if segment == nil || segType == "fmp4" && initialization == nil || segType == "mpegts" && initialization != nil {
		return empty, ErrInvalidInput
	}
	borrowed := []*os.File{segment}
	if initialization != nil {
		borrowed = []*os.File{initialization, segment}
	}
	var owned []*os.File
	defer func() {
		for _, file := range owned {
			_ = file.Close()
		}
	}()
	var before []os.FileInfo
	var total int64
	for _, file := range borrowed {
		duplicate, err := DuplicateInput(file)
		if err != nil {
			return empty, err
		}
		owned = append(owned, duplicate)
		info, err := duplicate.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			return empty, ErrInvalidInput
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Nlink != 1 {
			return empty, ErrInvalidInput
		}
		if info.Size() > maxGeneratedBoundsInputBytes-total {
			return empty, ErrTimelineLimit
		}
		total += info.Size()
		before = append(before, info)
	}
	media := owned[len(owned)-1]
	var init *os.File
	if initialization != nil {
		init = owned[0]
	}
	if err := ValidateGeneratedWindowFraming(plan, init, media); err != nil {
		return empty, err
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	allowCopyAudioTSJitter := plan.HLS.Window.NativeClockVersion == GeneratedWindowNativeClockV3 &&
		plan.AudioCodec == "copy" && segType == "mpegts"
	bounds, err := measureGeneratedSegmentBounds(ctx, ffprobe, init, media, true, allowCopyAudioTSJitter)
	if err != nil {
		return empty, err
	}
	if err := ValidateLiveVideoRestart(ctx, ffprobe, init, media, VideoOutputCodec(plan)); err != nil {
		return empty, err
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	for index, file := range owned {
		if !transcodeSourceUnchanged(file, before[index]) {
			return empty, ErrInvalidInput
		}
	}
	return bounds, nil
}
