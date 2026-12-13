package compute

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	corecompute "github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/mediaplane"
)

// ServeProgressive streams a progressive transcoded container directly from the
// resident Rust media engine pool, guarded by compute.Scheduler direct slots.
func (a *Adapter) ServeProgressive(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	req mediaplane.ProgressiveRequest,
) error {
	if a.scheduler != nil {
		slotCtx := ctx
		if r != nil && r.Context() != nil {
			slotCtx = r.Context()
		}
		release, slotErr := a.scheduler.AcquireDirectSlot(slotCtx)
		if slotErr != nil {
			if errors.Is(slotErr, corecompute.ErrPoolBusy) {
				return poolBusyError{err: slotErr, retryAfterSec: 2}
			}
			return slotErr
		}
		defer release()
	}

	if a.warmPool == nil || !a.warmPool.Enabled() {
		return errors.New("transcode: resident Rust media engine pool is not configured for progressive streaming")
	}
	var (
		inputReader io.ReadCloser
		inputMode   string
		inputPath   string
	)
	if f, ok, err := openConfinedLocalFile(ctx, req.Backend, req.Asset.RelPath); err != nil {
		return err
	} else if ok {
		defer func() { _ = f.Close() }()
		inputReader = f
		inputMode = "fd"
	} else {
		if req.Backend == nil {
			return mediaplane.ErrAssetNotFound
		}
		rc, err := req.Backend.OpenRange(ctx, req.Asset.RelPath, 0, 0)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		inputReader = rc
		inputMode = corecompute.InputModeDemuxStream
	}

	container := strings.ToLower(strings.TrimSpace(req.Container))
	if container == "" {
		container = "mp4"
	}
	progSpec := a.BuildProgressiveSpec(inputPath, container, req)

	switch container {
	case "mkv":
		w.Header().Set("Content-Type", "video/x-matroska")
	case "webm":
		w.Header().Set("Content-Type", "video/webm")
	default:
		w.Header().Set("Content-Type", "video/mp4")
	}
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	hw := a.getLocalHardware()
	sel := hw.SelectBackend(ffmpeg.BackendRequest{
		SourceCodec:      progSpec.SourceCodec,
		SourceBitDepth:   progSpec.SourceBitDepth,
		SourceHDR:        progSpec.SourceHDR,
		DVProfile:        progSpec.DVProfile,
		DVBLCompatID:     progSpec.DVBLCompatID,
		SourceInterlaced: progSpec.SourceInterlaced,
		TargetCodec:      progSpec.VideoCodec,
		TargetBitDepth:   progSpec.TargetBitDepth,
	})
	payload := helperwire.JobStartPayload{
		JobID:                   fmt.Sprintf("prog-a%d-%d", req.Asset.AssetID, time.Now().UnixNano()),
		Mode:                    "progressive",
		InputMode:               inputMode,
		InputURL:                inputPath,
		OutputContainer:         container,
		OutputFraming:           helperwire.FramingRawFMP4,
		StartMS:                 progSpec.StartMS,
		VideoStreamIndex:        progSpec.VideoStreamIndex,
		AudioStreamIndex:        progSpec.AudioStreamIndex,
		VideoCodec:              progSpec.VideoCodec,
		AudioCodec:              progSpec.AudioCodec,
		TargetWidth:             progSpec.TargetWidth,
		TargetHeight:            progSpec.TargetHeight,
		VideoBitrateBPS:         progSpec.VideoBitrateBPS,
		TargetBitDepth:          progSpec.TargetBitDepth,
		AudioChannels:           progSpec.AudioChannels,
		AudioBitrateBPS:         progSpec.AudioBitrateBPS,
		SourceCodec:             progSpec.SourceCodec,
		SourceBitDepth:          progSpec.SourceBitDepth,
		SourceHDR:               progSpec.SourceHDR,
		SourceInterlaced:        progSpec.SourceInterlaced,
		VAAPIVulkanReverseHWMap: hw.Filters.VAAPIVulkanReverseHWMap,
		DecodeBackend:           sel.Decode,
		FilterBackend:           sel.Filter,
		EncodeBackend:           sel.Encode,
	}

	wroteHeader := false
	return a.warmPool.RunJob(ctx, payload, inputReader, func(outR io.Reader) (bool, error) {
		buf := make([]byte, 32<<10)
		for {
			n, rerr := outR.Read(buf)
			if n > 0 {
				if !wroteHeader {
					w.WriteHeader(http.StatusOK)
					wroteHeader = true
				}
				if _, werr := w.Write(buf[:n]); werr != nil {
					return true, werr
				}
			}
			if errors.Is(rerr, io.EOF) {
				return false, nil
			}
			if rerr != nil {
				return false, rerr
			}
		}
	})
}

// BuildProgressiveSpec constructs an ffmpeg.ProgressiveSpec from a progressive
// streaming request and the adapter's probed local hardware matrix.
func (a *Adapter) BuildProgressiveSpec(
	inputPath string,
	container string,
	req mediaplane.ProgressiveRequest,
) ffmpeg.ProgressiveSpec {
	vcodec, acodec, wPx, hPx, bps := inferTranscodeProfile(req.ProfileHash)
	targetBitDepth := 8
	audioChannels := 2
	audioIdx := req.AudioTrackIdx
	if decoded := resolveTranscodeSpec(nil, req.ProfileHash); decoded != nil {
		if decoded.VideoCodec != "" {
			vcodec = decoded.VideoCodec
		}
		if decoded.AudioCodec != "" {
			acodec = decoded.AudioCodec
		}
		if decoded.TargetWidth > 0 {
			wPx = decoded.TargetWidth
		}
		if decoded.TargetHeight > 0 {
			hPx = decoded.TargetHeight
		}
		if decoded.VideoBitrateBPS > 0 {
			bps = decoded.VideoBitrateBPS
		}
		if decoded.TargetBitDepth > 0 {
			targetBitDepth = decoded.TargetBitDepth
		}
		if decoded.AudioChannels > 0 {
			audioChannels = decoded.AudioChannels
		}
		if audioIdx < 0 && decoded.SelectedAudioIdx >= 0 {
			audioIdx = decoded.SelectedAudioIdx
		}
	}
	var audioBitrateBPS int64
	if audioIdx >= 0 && acodec != "" && !strings.EqualFold(acodec, "copy") {
		audioBitrateBPS = DefaultAudioBitrateBPS(acodec, audioChannels)
	}
	progSpec := ffmpeg.ProgressiveSpec{
		Input:            inputPath,
		Container:        container,
		VideoStreamIndex: 0,
		AudioStreamIndex: audioIdx,
		StartMS:          req.StartMS,
		VideoCodec:       vcodec,
		TargetWidth:      wPx,
		TargetHeight:     hPx,
		VideoBitrateBPS:  bps,
		TargetBitDepth:   targetBitDepth,
		AudioCodec:       acodec,
		AudioChannels:    audioChannels,
		AudioBitrateBPS:  audioBitrateBPS,
	}
	if hw := a.getLocalHardware(); hw.Backend != "" {
		progSpec.Hardware = hw
	}
	if v := req.Asset.Video; v != nil {
		progSpec.VideoStreamIndex = v.Index
		progSpec.SourceCodec = v.Codec
		progSpec.SourceBitDepth = v.BitDepth
		progSpec.SourceChroma = v.Chroma
		progSpec.SourceHDR = classifySourceHDR(v.ColorTransfer, v.DVProfile)
		progSpec.DVProfile = v.DVProfile
		progSpec.SourceInterlaced = v.Interlaced
	}
	return progSpec
}
