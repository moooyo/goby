//go:build linux

package transcode

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/moooyo/goby/internal/media"
)

const generatedAVSourceTimeout = 30 * time.Second

// MeasureGeneratedMP4AVSourceEndpoint returns only a metadata candidate. It
// borrows a regular source descriptor without changing its offset, fences its
// identity/ctime across metadata and fresh demux observation, and retains F
// independently of metadata-derived P. The trusted caller's foreground or
// background context controls global media process admission; request data
// must not choose that classification. Decoded coverage and actual effective
// AAC samples require additional evidence before any publication decision.
func MeasureGeneratedMP4AVSourceEndpoint(ctx context.Context, ffprobe string, source *os.File, videoIndex, audioIndex int) (GeneratedAVSourceCertificate, error) {
	var result GeneratedAVSourceCertificate
	if ctx == nil {
		return result, ErrInvalidOptions
	}
	err := media.RunSourceReadPhase(ctx, func(work context.Context) error {
		var err error
		result, err = measureGeneratedMP4AVSourceEndpoint(work, ffprobe, source, videoIndex, audioIndex)
		return err
	})
	return result, err
}

func measureGeneratedMP4AVSourceEndpoint(ctx context.Context, ffprobe string, source *os.File, videoIndex, audioIndex int) (_ GeneratedAVSourceCertificate, resultErr error) {
	var empty GeneratedAVSourceCertificate
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	file, err := DuplicateInput(source)
	if err != nil {
		return empty, err
	}
	defer func() { resultErr = errors.Join(resultErr, closeSourceReadInput(file)) }()
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 {
		return empty, ErrInvalidInput
	}
	identity, err := media.VideoSeekSourceIdentity(before)
	if err != nil {
		return empty, ErrInvalidInput
	}
	executable, err := resolveExecutable(ffprobe)
	if err != nil {
		return empty, err
	}
	proofCtx, cancel := context.WithTimeout(ctx, generatedAVSourceTimeout)
	defer cancel()
	candidate, parseErr := parseGeneratedMP4AVSourceMetadata(proofCtx, file, before.Size(), videoIndex, audioIndex)
	if !transcodeSourceUnchanged(file, before) {
		return empty, ErrInvalidInput
	}
	if parseErr != nil {
		return empty, parseErr
	}
	budget := &probeOutputBudget{limit: generatedAVSourceProjectionBytes, cancel: cancel}
	output := &generatedAVSourceProbeOutput{budget: budget}
	command := exec.CommandContext(proofCtx, executable,
		"-v", "error", "-threads", "1", "-fflags", "+nofillin-genpts", "-err_detect", "crccheck+bitstream+buffer+explode",
		"-max_alloc", strconv.Itoa(media.MaxVideoSeekAllocationBytes), "-max_pixels", strconv.FormatInt(media.MaxVideoSeekPixels, 10),
		"-protocol_whitelist", "file,pipe", "-format_whitelist", inputFormats,
		"-show_streams", "-show_format", "-show_entries",
		"stream=index,id,codec_type,codec_name,time_base,start_pts,sample_rate,channels:stream_tags=:stream_disposition=:stream_side_data=:format=start_time:format_tags=",
		"-of", "json", "-i", "/proc/self/fd/3")
	command.Dir = "/"
	command.Stdout = output
	command.Stderr = &probeFailOnStderr{budget: budget}
	command.ExtraFiles = []*os.File{file}
	command.Env = processEnvironment()
	runErr, _, _ := runRetiredProcessGroup(proofCtx, command)
	if !transcodeSourceUnchanged(file, before) {
		return empty, errors.Join(ErrInvalidInput, runErr)
	}
	if err := ctx.Err(); err != nil {
		return empty, errors.Join(err, runErr)
	}
	if err := budget.failure(); err != nil {
		return empty, errors.Join(err, runErr)
	}
	if err := proofCtx.Err(); err != nil {
		return empty, errors.Join(err, runErr)
	}
	if runErr != nil {
		if command.Process == nil {
			return empty, errors.Join(ErrStart, runErr)
		}
		return empty, errors.Join(ErrTimelineProbe, runErr)
	}
	result, err := bindGeneratedAVDemuxOrigin(candidate, output.buffer.Bytes())
	if err != nil {
		return empty, err
	}
	if !transcodeSourceUnchanged(file, before) {
		return empty, ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if err := proofCtx.Err(); err != nil {
		return empty, err
	}
	result.SourceIdentity = identity
	return result, nil
}

// ValidateGeneratedMP4AVSourceEndpointIdentity does not refresh or upgrade a
// candidate. Keep the same descriptor identity across all later evidence and
// recheck it immediately before a future publication decision.
func ValidateGeneratedMP4AVSourceEndpointIdentity(source *os.File, certificate GeneratedAVSourceCertificate) error {
	return validateSourceEndpointIdentity(source, certificate.SourceIdentity)
}

type generatedAVSourceProbeOutput struct {
	budget *probeOutputBudget
	buffer bytes.Buffer
}

func (output *generatedAVSourceProbeOutput) Write(data []byte) (int, error) {
	if err := output.budget.add(len(data)); err != nil {
		return 0, err
	}
	return output.buffer.Write(data)
}
