package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// MaxMultiTrackSubtitleExtractionTracks caps the number of subtitle tracks
	// extracted in a single FFmpeg pass, leaving FD 3 for the read-only source
	// descriptor within a 32-ExtraFiles budget.
	MaxMultiTrackSubtitleExtractionTracks = 31

	// MaxMultiTrackSubtitleExtractionTotalBytes caps total subtitle payload across
	// all tracks emitted by a single FFmpeg pass.
	MaxMultiTrackSubtitleExtractionTotalBytes = 32 << 20
)

// SubtitleExtractTarget selects one embedded text subtitle stream and its
// desired extracted representation for single-pass extraction.
type SubtitleExtractTarget struct {
	Stream Stream
	Format string
}

// ExtractedSubtitleTrack holds validated bytes emitted for one embedded track.
type ExtractedSubtitleTrack struct {
	Index  int
	Codec  string
	Format string
	Data   []byte
}

// ExtractBackgroundSubtitles reads an authorized source descriptor once and
// extracts up to MaxMultiTrackSubtitleExtractionTracks embedded text subtitle
// streams concurrently through bounded pipes. Single-target calls reuse the
// single-track pipe:1 path.
func ExtractBackgroundSubtitles(ctx context.Context, executable string, input *os.File, targets []SubtitleExtractTarget) ([]ExtractedSubtitleTrack, error) {
	return extractTextSubtitles(WithBackgroundProcess(ctx), executable, input, targets, BackgroundSubtitleExtractionTimeout)
}

func extractTextSubtitles(ctx context.Context, executable string, input *os.File, targets []SubtitleExtractTarget, timeout time.Duration) ([]ExtractedSubtitleTrack, error) {
	if len(targets) == 0 || len(targets) > MaxMultiTrackSubtitleExtractionTracks {
		return nil, ErrSubtitleExtraction
	}
	if len(targets) == 1 {
		target := targets[0]
		data, err := extractTextSubtitle(ctx, executable, input, target.Stream, target.Format, timeout)
		if err != nil {
			return nil, err
		}
		return []ExtractedSubtitleTrack{{
			Index:  target.Stream.Index,
			Codec:  target.Stream.Codec,
			Format: target.Format,
			Data:   data,
		}}, nil
	}
	if input == nil || strings.TrimSpace(executable) == "" || strings.ContainsAny(executable, "\x00\r\n") {
		return nil, ErrSubtitleExtraction
	}
	type preparedTarget struct {
		target SubtitleExtractTarget
		codec  string
		muxer  string
	}
	prepared := make([]preparedTarget, 0, len(targets))
	seen := make(map[int]struct{}, len(targets))
	for _, target := range targets {
		if target.Stream.Index < 0 || target.Stream.Index > 4095 {
			return nil, ErrSubtitleExtraction
		}
		if _, dup := seen[target.Stream.Index]; dup {
			return nil, ErrSubtitleExtraction
		}
		codec, muxer, ok := subtitleCodecAndMuxer(target.Stream, target.Format)
		if !ok {
			return nil, ErrSubtitleExtraction
		}
		seen[target.Stream.Index] = struct{}{}
		prepared = append(prepared, preparedTarget{target: target, codec: codec, muxer: muxer})
	}

	timing := subtitleExtractionTiming(ctx)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var started time.Time
	if timing != nil {
		started = time.Now()
	}
	select {
	case subtitleExtractionSlots <- struct{}{}:
		defer func() { <-subtitleExtractionSlots }()
	case <-ctx.Done():
		if timing != nil {
			timing.Slot.add(started)
		}
		return nil, ctx.Err()
	}
	if timing != nil {
		timing.Slot.add(started)
		started = time.Now()
	}
	before, err := input.Stat()
	if timing != nil {
		timing.DescriptorStat.add(started)
	}
	if err != nil || !before.Mode().IsRegular() {
		return nil, ErrSubtitleExtraction
	}

	args := make([]string, 0, 12+len(prepared)*10)
	args = append(args, "-hide_banner", "-nostdin", "-v", "error", "-threads", "1",
		"-protocol_whitelist", "file,pipe", "-format_whitelist", probeFormats,
		"-i", "/proc/self/fd/3")
	for i, item := range prepared {
		fd := 4 + i
		args = append(args,
			"-map", "0:"+strconv.Itoa(item.target.Stream.Index),
			"-vn", "-an", "-dn",
			"-c:s", item.codec,
			"-f", item.muxer,
			"pipe:"+strconv.Itoa(fd),
		)
	}

	if timing != nil {
		ctx = context.WithValue(ctx, subtitleProcessLaunchKey{}, timing)
	}
	outputs, err := runLimitedMultiPipe(ctx, timeout, MaxSubtitleExtractionBytes, MaxMultiTrackSubtitleExtractionTotalBytes, executable, input, len(prepared), args...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSubtitleExtraction, err)
	}

	if timing != nil {
		started = time.Now()
	}
	after, err := input.Stat()
	if timing != nil {
		timing.DescriptorStat.add(started)
	}
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || FileChangeTime(before) != FileChangeTime(after) {
		return nil, ErrSubtitleExtraction
	}

	result := make([]ExtractedSubtitleTrack, len(prepared))
	for i, item := range prepared {
		if len(outputs[i]) == 0 || len(outputs[i]) > MaxSubtitleExtractionBytes {
			return nil, ErrSubtitleExtraction
		}
		result[i] = ExtractedSubtitleTrack{
			Index:  item.target.Stream.Index,
			Codec:  item.target.Stream.Codec,
			Format: item.target.Format,
			Data:   outputs[i],
		}
	}
	return result, nil
}

func runLimitedMultiPipe(ctx context.Context, timeout time.Duration, maxPerPipe, maxTotal int, executable string, input *os.File, pipeCount int, args ...string) ([][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = defaultProcessTimeout
	}
	if maxPerPipe <= 0 || maxTotal <= 0 || pipeCount <= 0 {
		return nil, fmt.Errorf("multi-pipe output limits must be positive")
	}

	readers := make([]*os.File, 0, pipeCount)
	writers := make([]*os.File, 0, pipeCount)
	closePipes := func(files []*os.File) {
		for _, f := range files {
			if f != nil {
				_ = f.Close()
			}
		}
	}
	for i := 0; i < pipeCount; i++ {
		r, w, err := os.Pipe()
		if err != nil {
			closePipes(readers)
			closePipes(writers)
			return nil, err
		}
		readers = append(readers, r)
		writers = append(writers, w)
	}
	defer func() {
		closePipes(writers)
		closePipes(readers)
	}()

	processContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	stdout := &limitedOutput{limit: maxProcessStderr, cancel: cancel}
	stderr := &limitedOutput{limit: maxProcessStderr, cancel: cancel}
	extra := make([]*os.File, 0, 1+pipeCount)
	extra = append(extra, input)
	extra = append(extra, writers...)

	cmd := exec.CommandContext(processContext, executable, args...)
	cmd.ExtraFiles = extra
	cmd.Env = mediaProbeEnvironment()
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = time.Second

	process, err := startMediaProcess(processContext, cmd)
	// Close parent write ends immediately so reader goroutines observe EOF when
	// the child closes its inherited descriptors or fails to start.
	closePipes(writers)
	writers = nil

	if process == nil {
		if timing := subtitleProcessTiming(processContext); timing != nil && !timing.launch.IsZero() {
			timing.Process.add(timing.launch)
		}
		if processContext.Err() != nil {
			return nil, errors.Join(fmt.Errorf("%s: %w", filepath.Base(executable), processContext.Err()), err)
		}
		return nil, fmt.Errorf("execute %s: %w", filepath.Base(executable), err)
	}

	outputs := make([][]byte, pipeCount)
	readErrs := make([]error, pipeCount)
	var totalBytes atomic.Int64
	var exceeded atomic.Bool
	var wg sync.WaitGroup
	wg.Add(pipeCount)
	for i := 0; i < pipeCount; i++ {
		idx := i
		reader := readers[idx]
		go func() {
			defer wg.Done()
			defer reader.Close()
			var buf bytes.Buffer
			chunk := make([]byte, 32<<10)
			for {
				n, rerr := reader.Read(chunk)
				if n > 0 {
					if buf.Len()+n > maxPerPipe || totalBytes.Add(int64(n)) > int64(maxTotal) {
						exceeded.Store(true)
						cancel()
						return
					}
					_, _ = buf.Write(chunk[:n])
				}
				if rerr != nil {
					if errors.Is(rerr, io.EOF) {
						outputs[idx] = buf.Bytes()
					} else {
						readErrs[idx] = rerr
					}
					return
				}
			}
		}()
	}

	if err == nil {
		err = process.Wait()
	}
	err = errors.Join(err, process.Close())
	// Ensure all reader goroutines observe EOF/error after process retirement.
	wg.Wait()
	readers = nil

	if timing := subtitleProcessTiming(processContext); timing != nil && !timing.launch.IsZero() {
		timing.Process.add(timing.launch)
	}
	if exceeded.Load() || stdout.exceeded || stderr.exceeded {
		return nil, errors.Join(fmt.Errorf("%s: %w", filepath.Base(executable), ErrOutputLimit), err)
	}
	if processContext.Err() != nil {
		return nil, errors.Join(fmt.Errorf("%s: %w", filepath.Base(executable), processContext.Err()), err)
	}
	if err != nil {
		detail := stderr.buffer.String()
		if len(detail) > maxErrorDetail {
			detail = detail[:maxErrorDetail] + " [truncated]"
		}
		detail = strings.TrimSpace(detail)
		if detail != "" {
			return nil, fmt.Errorf("execute %s: %w: %s", filepath.Base(executable), err, detail)
		}
		return nil, fmt.Errorf("execute %s: %w", filepath.Base(executable), err)
	}
	for _, rerr := range readErrs {
		if rerr != nil {
			return nil, fmt.Errorf("read %s subtitle pipe: %w", filepath.Base(executable), rerr)
		}
	}
	return outputs, nil
}
