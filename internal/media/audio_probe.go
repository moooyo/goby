package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

const maxAudioProbeOutput int64 = 512 * 1024 * 1024

// Frames expose decoder-applied priming, edit and discard semantics; packet
// positions link those effective samples to the immutable copy boundaries.
// Output is decoded one record at a time and never accumulated in memory.
func runAudioTimingProbe(ctx context.Context, timeout time.Duration, executable string, file *os.File, info Info) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	processContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var ogg *oggAudioEvidence
	if strings.EqualFold(info.Container, "ogg") {
		var err error
		ogg, err = probeOggAudioEvidence(processContext, file, info.Streams)
		if err != nil {
			return Info{}, err
		}
	}
	command := exec.CommandContext(processContext, executable,
		"-v", "error", "-threads", "1", "-select_streams", "a", "-show_packets", "-show_frames",
		"-show_entries", "packet=stream_index,pts,duration,pos,flags:packet_side_data=side_data_type,skip_samples,discard_padding:"+
			"frame=stream_index,pts,best_effort_timestamp,nb_samples,pkt_pos,sample_rate",
		"-of", "json", "-protocol_whitelist", "file,pipe", "-format_whitelist", probeFormats,
		"-i", "/proc/self/fd/3")
	command.ExtraFiles = []*os.File{file}
	command.Env = mediaProbeEnvironment()
	command.WaitDelay = time.Second
	stderr := &limitedOutput{limit: maxProcessStderr, cancel: cancel}
	command.Stderr = stderr
	var accurate Info
	var bounded *io.LimitedReader
	var interrupted error
	parseErr, waitErr, startErr := runMediaStdout(processContext, command, func(reader io.Reader) error {
		bounded = &io.LimitedReader{R: reader, N: maxAudioProbeOutput + 1}
		var parseErr error
		accurate, parseErr = parseAudioTimingWithOgg(bounded, info, ogg)
		interrupted = processContext.Err()
		if parseErr != nil {
			cancel()
		}
		return parseErr
	})
	if startErr != nil {
		return Info{}, fmt.Errorf("start audio scan: %w", startErr)
	}
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	if bounded.N <= 0 || stderr.exceeded {
		return Info{}, &audioTimingUnproven{Reason: "scan_output_limit"}
	}
	if interrupted != nil {
		return Info{}, interrupted
	}
	if parseErr == nil && processContext.Err() != nil {
		return Info{}, processContext.Err()
	}
	// A nonzero decoder exit is an actual failure; cancellation caused by an
	// already classified unproven scan must not hide that useful classification.
	var exitErr *exec.ExitError
	if waitErr != nil && (parseErr == nil || errors.As(waitErr, &exitErr) && exitErr.ExitCode() >= 0) {
		detail := strings.TrimSpace(stderr.buffer.String())
		if len(detail) > maxErrorDetail {
			detail = detail[:maxErrorDetail]
		}
		return Info{}, fmt.Errorf("execute audio scan: %w: %s", waitErr, detail)
	}
	if parseErr != nil {
		return Info{}, parseErr
	}
	if stderr.buffer.Len() != 0 {
		return Info{}, &audioTimingUnproven{Reason: "decoder_error"}
	}
	return accurate, nil
}

// NeedsAudioTimingIngest reports whether a probed audio-only item deferred its
// exhaustive packet/frame timing scan and is eligible for background completion.
func NeedsAudioTimingIngest(info Info) bool {
	if info.ProbeVersion != CurrentProbeVersion || info.AudioDurationExact || info.AudioDurationReason != "deferred" {
		return false
	}
	audioOnly, reason := audioTimingSupport(info)
	return audioOnly && reason == ""
}

// AnalyzeAudioTiming completes a deferred packet/frame audio scan against a
// caller-owned regular file descriptor and verifies that the source did not
// mutate during execution. Unproven audio files record their classification
// without returning a hard error so background tasks do not retry indefinitely.
func AnalyzeAudioTiming(ctx context.Context, executable string, file *os.File, info Info) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	if file == nil {
		return Info{}, fmt.Errorf("media file is nil")
	}
	if strings.TrimSpace(executable) == "" {
		executable = "ffprobe"
	}
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return Info{}, fmt.Errorf("stat audio file before timing analysis: %w", err)
	}
	changeTime := FileChangeTime(before)
	if info.Size > 0 && before.Size() != info.Size || info.FileChangeTimeNs > 0 && changeTime != info.FileChangeTimeNs {
		return Info{}, fmt.Errorf("audio file changed before timing analysis")
	}
	accurate, scanErr := runAudioTimingProbe(WithBackgroundProcess(ctx), 2*time.Minute, executable, file, info)
	var unproven *audioTimingUnproven
	if errors.As(scanErr, &unproven) {
		info.AudioDurationExact = false
		info.AudioDurationReason = unproven.Reason
		accurate = info
	} else if scanErr != nil {
		return Info{}, fmt.Errorf("scan audio presentation: %w", scanErr)
	}
	after, err := file.Stat()
	if err != nil {
		return Info{}, fmt.Errorf("stat audio file after timing analysis: %w", err)
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() ||
		!before.ModTime().Equal(after.ModTime()) || changeTime != FileChangeTime(after) {
		return Info{}, fmt.Errorf("audio file changed during timing analysis")
	}
	accurate.Size = before.Size()
	accurate.FileChangeTimeNs = changeTime
	return accurate, nil
}
