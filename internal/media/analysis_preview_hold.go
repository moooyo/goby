package media

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"strconv"
	"strings"
)

const previewDecodeBaseWidth = 400

// finalizeAnalysisPreview ensures final source I/O and the shared deadline
// decision remain inside the admitted operation.
func finalizeAnalysisPreview(ctx context.Context, checkSource func() error, release func()) error {
	if release != nil {
		defer release()
	}
	sourceErr := checkSource()
	return errors.Join(sourceErr, ctx.Err())
}

type analysisPreviewDecodedFrame struct {
	actual    int64
	timestamp *big.Rat
	inRange   bool
}

type analysisPreviewHeldJPEG struct {
	bytes  []byte
	digest [sha256.Size]byte
	hashed bool
}

func (held *analysisPreviewHeldJPEG) sha256() [sha256.Size]byte {
	if !held.hashed {
		held.digest = sha256.Sum256(held.bytes)
		held.hashed = true
	}
	return held.digest
}

type analysisPreviewCachedSlot struct {
	nominal int64
	actual  int64
	jpeg    *analysisPreviewHeldJPEG
}

type analysisPreviewCachedVariant struct {
	width, height int
	jpegBytes     int64
	slots         []analysisPreviewCachedSlot
}

// buildAnalysisPreviewArgs constructs the single-pass FFmpeg command for
// preview thumbnail extraction. Using -skip_frame nokey mirrors Emby/Jellyfin's
// keyframe-only thumbnailer, skipping ~95%+ of non-reference frames in one pass
// without -debug_ts packet logging.
func buildAnalysisPreviewArgs(stream Stream, plan analysisVisualPlan, limits AnalysisLimits, keyFramesOnly bool, options ...ImageExtractionThreads) ([]string, error) {
	if len(options) > 1 {
		return nil, ErrInvalidImageExtractionThreads
	}
	var selected ImageExtractionThreads
	if len(options) == 1 {
		selected = options[0]
	}
	threads, err := selected.decoderThreads()
	if err != nil {
		return nil, err
	}
	filter := plan.geometry.filter() +
		"sidedata=mode=delete,showinfo@analysis_source=checksum=0," +
		"scale=" + strconv.Itoa(plan.width) + ":" + strconv.Itoa(plan.height) + ":flags=area,setsar=1,format=rgb24"
	args := []string{
		"-hide_banner", "-nostdin", "-nostats", "-loglevel", "repeat+level+info", "-xerror",
		"-max_alloc", "268435456", "-copyts", "-fflags", "+nofillin-genpts",
	}
	if keyFramesOnly {
		args = append(args, "-skip_frame", "nokey")
	}
	if threads != 0 {
		args = append(args, "-threads", strconv.Itoa(threads))
	}
	args = append(args,
		"-max_pixels", strconv.FormatInt(limits.MaxSourcePixels, 10),
		"-filter_threads", "1", "-filter_complex_threads", "1", "-noautorotate", "-reinit_filter", "0",
		"-protocol_whitelist", "file,pipe", "-format_whitelist", "matroska,webm,mov,mp4,m4a,3gp,3g2,mj2,mpegts,avi",
		"-i", "/proc/self/fd/3",
		"-map", "0:"+strconv.Itoa(stream.Index), "-an", "-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1",
		"-vf", filter, "-fps_mode:v", "passthrough", "-enc_time_base:v", "filter", "-threads:v", "1",
		"-c:v", "rawvideo", "-pix_fmt", "rgb24", "-f", "rawvideo", "-flush_packets", "1", "pipe:1",
	)
	return args, nil
}

// scaleAnalysisPreviewRGB downscales an RGB24 raster using exact box/area
// averaging so 320px and 240px variants can be produced from a single 400px
// keyframe decode without rereading the source file over network storage.
func scaleAnalysisPreviewRGB(src []byte, srcW, srcH, dstW, dstH int) []byte {
	if srcW == dstW && srcH == dstH {
		return src
	}
	dst := make([]byte, dstW*dstH*3)
	for dy := 0; dy < dstH; dy++ {
		sy0 := dy * srcH / dstH
		sy1 := (dy + 1) * srcH / dstH
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		if sy1 > srcH {
			sy1 = srcH
		}
		for dx := 0; dx < dstW; dx++ {
			sx0 := dx * srcW / dstW
			sx1 := (dx + 1) * srcW / dstW
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}
			if sx1 > srcW {
				sx1 = srcW
			}
			var rSum, gSum, bSum, count int
			for sy := sy0; sy < sy1; sy++ {
				rowOff := sy * srcW * 3
				for sx := sx0; sx < sx1; sx++ {
					off := rowOff + sx*3
					rSum += int(src[off])
					gSum += int(src[off+1])
					bSum += int(src[off+2])
					count++
				}
			}
			dstOff := (dy*dstW + dx) * 3
			half := count / 2
			dst[dstOff] = byte((rSum + half) / count)
			dst[dstOff+1] = byte((gSum + half) / count)
			dst[dstOff+2] = byte((bSum + half) / count)
		}
	}
	return dst
}

// previewSlotSink receives each selected keyframe's RGB24 raster once per slot
// group [firstSlot, firstSlot+slotCount) and either emits it immediately or
// encodes multiple target widths into variant caches.
type previewSlotSink struct {
	targetWidth  int
	targetHeight int
	decodeWidth  int
	decodeHeight int
	interval     int64
	quality      int
	limits       AnalysisLimits
	emit         func(PreviewFrame) error
	summary      *PreviewAnalysisSummary
	extraWidths  map[int]*analysisPreviewCachedVariant
}

func (sink *previewSlotSink) accept(ctx context.Context, actualTicks int64, firstSlot, slotCount int, decodePixels []byte) error {
	if slotCount <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	targetPixels := scaleAnalysisPreviewRGB(decodePixels, sink.decodeWidth, sink.decodeHeight, sink.targetWidth, sink.targetHeight)
	frameLimit := min(sink.limits.MaxJPEGBytes, sink.limits.MaxOutputBytes-sink.summary.JPEGBytes)
	jpegBytes, err := analysisEncodePreviewJPEG(targetPixels, sink.targetWidth, sink.targetHeight, sink.quality, frameLimit)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(jpegBytes)
	for offset := 0; offset < slotCount; offset++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if int64(len(jpegBytes)) > sink.limits.MaxOutputBytes-sink.summary.JPEGBytes {
			return fmt.Errorf("%w: held preview JPEG bytes", ErrAnalysisBudget)
		}
		nominal := int64(firstSlot+offset) * sink.interval
		frame := PreviewFrame{
			NominalTicks: nominal,
			ActualTicks:  actualTicks,
			Width:        sink.targetWidth,
			Height:       sink.targetHeight,
			SHA256:       digest,
			JPEG:         jpegBytes,
		}
		if err := sink.emit(frame); err != nil {
			return err
		}
		sink.summary.FrameCount++
		sink.summary.JPEGBytes += int64(len(jpegBytes))
	}
	for width, variant := range sink.extraWidths {
		scaled := scaleAnalysisPreviewRGB(decodePixels, sink.decodeWidth, sink.decodeHeight, width, variant.height)
		vLimit := min(sink.limits.MaxJPEGBytes, sink.limits.MaxOutputBytes-variant.jpegBytes)
		encoded, err := analysisEncodePreviewJPEG(scaled, width, variant.height, sink.quality, vLimit)
		if err != nil {
			return err
		}
		held := &analysisPreviewHeldJPEG{bytes: encoded}
		for offset := 0; offset < slotCount; offset++ {
			if int64(len(encoded)) > sink.limits.MaxOutputBytes-variant.jpegBytes {
				return fmt.Errorf("%w: held preview JPEG bytes", ErrAnalysisBudget)
			}
			variant.slots = append(variant.slots, analysisPreviewCachedSlot{
				nominal: int64(firstSlot+offset) * sink.interval,
				actual:  actualTicks,
				jpeg:    held,
			})
			variant.jpegBytes += int64(len(encoded))
		}
	}
	return nil
}

// runAnalysisPreviewSinglePass decodes keyframes in one streaming pass and
// applies preceding-hold slot assignment. Remaining tail slots after the last
// decoded keyframe are withheld until process exit, stderr audit, source file
// identity, and tool identity have all succeeded.
func runAnalysisPreviewSinglePass(
	ctx context.Context,
	tool *analysisTool,
	file *os.File,
	before os.FileInfo,
	info Info,
	stream Stream,
	decodePlan analysisVisualPlan,
	limits AnalysisLimits,
	keyFramesOnly bool,
	threads ImageExtractionThreads,
	sink *previewSlotSink,
) (int, error) {
	log, err := newAnalysisPreviewStreamLog(info, stream, decodePlan, limits)
	if err != nil {
		return 0, err
	}
	args, err := buildAnalysisPreviewArgs(stream, decodePlan, limits, keyFramesOnly, threads)
	if err != nil {
		return 0, err
	}
	frameBytes := int64(decodePlan.width) * int64(decodePlan.height) * 3
	stdoutLimit := int64(limits.MaxSourceFrames) * frameBytes
	if stdoutLimit <= 0 || stdoutLimit > 4<<30 {
		stdoutLimit = 4 << 30
	}

	prevBuf := make([]byte, frameBytes)
	curBuf := make([]byte, frameBytes)
	hasPrev := false
	var prevActual int64
	nextSlot := 0

	processErr := runAnalysisStream(ctx, "/proc/self/fd/4", file, args, limits.Timeout, stdoutLimit, log,
		func(reader io.Reader) error {
			defer log.stopWaiting()
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				decoded, ok, err := log.next(ctx)
				if err != nil {
					return err
				}
				if !ok {
					var trailing [1]byte
					n, readErr := reader.Read(trailing[:])
					if n != 0 || (readErr != nil && !errors.Is(readErr, io.EOF)) {
						return fmt.Errorf("%w: unexpected trailing preview bytes", ErrAnalysisUnproven)
					}
					return nil
				}
				if _, err := io.ReadFull(reader, curBuf); err != nil {
					return fmt.Errorf("%w: truncated preview raster: %w", ErrAnalysisUnproven, err)
				}
				if !decoded.inRange {
					continue
				}
				if hasPrev {
					firstSlot := nextSlot
					for nextSlot < decodePlan.frames {
						nominal := new(big.Int).Add(
							big.NewInt(info.FormatStartTicks),
							big.NewInt(int64(nextSlot)*decodePlan.interval),
						)
						requested := new(big.Rat).SetFrac(nominal, big.NewInt(TicksPerSecond))
						if requested.Cmp(decoded.timestamp) >= 0 {
							break
						}
						nextSlot++
					}
					if count := nextSlot - firstSlot; count > 0 {
						if err := sink.accept(ctx, prevActual, firstSlot, count, prevBuf); err != nil {
							return err
						}
					}
				}
				prevBuf, curBuf = curBuf, prevBuf
				prevActual = decoded.actual
				hasPrev = true
			}
		}, tool.file)

	decodedCount := log.decodedCount()
	if processErr != nil {
		return decodedCount, processErr
	}
	if err := log.result(); err != nil {
		return decodedCount, err
	}
	if err := ctx.Err(); err != nil {
		return decodedCount, err
	}
	if err := videoSeekCheckSource(file, before); err != nil {
		return decodedCount, err
	}
	if err := tool.check(); err != nil {
		return decodedCount, err
	}
	if !hasPrev {
		return decodedCount, fmt.Errorf("%w: preview source has no pictures", ErrAnalysisUnproven)
	}
	if nextSlot < decodePlan.frames {
		if err := sink.accept(ctx, prevActual, nextSlot, decodePlan.frames-nextSlot, prevBuf); err != nil {
			return decodedCount, err
		}
	}
	return decodedCount, nil
}

// Keep a small test/diagnostic helper so callers checking filter syntax can inspect arguments.
func isPreviewKeyFrameCommand(args []string) bool {
	return strings.Contains(strings.Join(args, " "), "-skip_frame nokey")
}
