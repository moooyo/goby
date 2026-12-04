package media

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"sync"
)

const analysisPreviewFrameChannelBuffer = 1024

type analysisPreviewStreamLog struct {
	mu               sync.Mutex
	plan             analysisVisualPlan
	limits           AnalysisLimits
	origin           int64
	sarNumerator     int64
	sarDenominator   int64
	sourceSARUnknown bool
	timeBase         *big.Rat
	lastPTS          int64
	lastTick         int64
	bytes            int64
	decoded          int
	frames           chan analysisPreviewDecodedFrame
	stop             chan struct{}
	stopMu           sync.Once
	done             chan struct{}
	lineBuf          []byte
	err              error
	closed           bool
}

func newAnalysisPreviewStreamLog(info Info, stream Stream, plan analysisVisualPlan, limits AnalysisLimits) (*analysisPreviewStreamLog, error) {
	if !info.FormatStartKnown {
		return nil, fmt.Errorf("%w: unknown source start timestamp", ErrAnalysisUnproven)
	}
	geometry := plan.geometry
	if geometry.width <= 0 || geometry.height <= 0 {
		geometry = analysisSquareGeometry(stream)
	}
	return &analysisPreviewStreamLog{
		plan:             plan,
		limits:           limits,
		origin:           info.FormatStartTicks,
		sarNumerator:     geometry.sarNumerator,
		sarDenominator:   geometry.sarDenominator,
		sourceSARUnknown: geometry.sourceSARUnknown,
		frames:           make(chan analysisPreviewDecodedFrame, analysisPreviewFrameChannelBuffer),
		stop:             make(chan struct{}),
		done:             make(chan struct{}),
	}, nil
}

func (log *analysisPreviewStreamLog) stopWaiting() {
	log.stopMu.Do(func() { close(log.stop) })
}

func (log *analysisPreviewStreamLog) Write(data []byte) (int, error) {
	log.mu.Lock()
	if log.err != nil {
		err := log.err
		log.mu.Unlock()
		return 0, err
	}
	if log.closed {
		log.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if int64(len(data)) > log.limits.MaxStderrBytes-log.bytes {
		log.err = fmt.Errorf("%w: preview operation diagnostics", ErrAnalysisBudget)
		err := log.err
		log.mu.Unlock()
		return 0, err
	}
	log.bytes += int64(len(data))

	var pending []analysisPreviewDecodedFrame
	consumed := 0
	for len(data) > 0 {
		end := bytes.IndexByte(data, '\n')
		complete := end >= 0
		if !complete {
			end = len(data)
		}
		if len(log.lineBuf)+end > maxAnalysisVisualLogLine {
			log.err = fmt.Errorf("%w: preview diagnostic line", ErrAnalysisBudget)
			err := log.err
			log.mu.Unlock()
			return consumed, err
		}
		log.lineBuf = append(log.lineBuf, data[:end]...)
		consumed += end
		data = data[end:]
		if !complete {
			break
		}
		consumed++
		data = data[1:]
		frame, emitted, err := log.lineLocked(string(log.lineBuf))
		log.lineBuf = log.lineBuf[:0]
		if err != nil {
			log.err = err
			log.mu.Unlock()
			return consumed, err
		}
		if emitted {
			pending = append(pending, frame)
		}
	}
	log.mu.Unlock()

	for _, frame := range pending {
		select {
		case log.frames <- frame:
		case <-log.stop:
			return consumed, io.ErrClosedPipe
		}
	}
	return consumed, nil
}

func (log *analysisPreviewStreamLog) lineLocked(line string) (analysisPreviewDecodedFrame, bool, error) {
	if strings.Contains(line, "[error]") || strings.Contains(line, "[fatal]") || strings.Contains(line, "[panic]") {
		return analysisPreviewDecodedFrame{}, false, fmt.Errorf("%w: preview decoder reported an error", ErrAnalysisUnproven)
	}
	if strings.Contains(line, "config in time_base:") {
		fields := analysisShowInfoConfig.FindStringSubmatch(line)
		if fields == nil || log.timeBase != nil {
			return analysisPreviewDecodedFrame{}, false, fmt.Errorf("%w: preview source filter was reconfigured", ErrAnalysisUnproven)
		}
		base, err := analysisTimeBase(fields[1])
		if err != nil {
			return analysisPreviewDecodedFrame{}, false, fmt.Errorf("%w: invalid preview source time base", ErrAnalysisUnproven)
		}
		log.timeBase = base
	}
	if analysisShowInfoStart.MatchString(line) {
		fields := analysisShowInfoFrame.FindStringSubmatch(line)
		if fields == nil || log.timeBase == nil {
			return analysisPreviewDecodedFrame{}, false, fmt.Errorf("%w: unknown visual frame metadata", ErrAnalysisUnproven)
		}
		number, numberErr := strconv.Atoi(fields[1])
		pts, ptsErr := analysisPTSInteger(fields[2])
		sarNum, sarNumErr := strconv.ParseInt(fields[4], 10, 32)
		sarDen, sarDenErr := strconv.ParseInt(fields[5], 10, 32)
		width, widthErr := strconv.Atoi(fields[6])
		height, heightErr := strconv.Atoi(fields[7])
		if numberErr != nil || ptsErr != nil || widthErr != nil || heightErr != nil ||
			number != log.decoded || width <= 0 || height <= 0 ||
			log.decoded > 0 && pts <= log.lastPTS {
			return analysisPreviewDecodedFrame{}, false, fmt.Errorf("%w: missing, duplicate, or unordered preview PTS", ErrAnalysisUnproven)
		}
		matchedSAR := sarNumErr == nil && sarDenErr == nil && sarNum > 0 && sarDen > 0 &&
			sarNum*log.sarDenominator == sarDen*log.sarNumerator
		if log.sourceSARUnknown {
			matchedSAR = fields[4] == "0" && fields[5] == "1"
		}
		if !matchedSAR {
			return analysisPreviewDecodedFrame{}, false, fmt.Errorf("%w: source display pixel ratio differs from its geometry proof", ErrAnalysisUnproven)
		}
		ticks, err := analysisVisualTicks(pts, log.timeBase, log.origin)
		if err != nil {
			return analysisPreviewDecodedFrame{}, false, fmt.Errorf("%w: visual PTS is outside the tick grid", ErrAnalysisUnproven)
		}
		if log.decoded >= log.limits.MaxSourceFrames {
			return analysisPreviewDecodedFrame{}, false, fmt.Errorf("%w: preview operation source records", ErrAnalysisBudget)
		}
		if log.decoded > 0 && ticks < log.lastTick {
			ticks = log.lastTick
		}
		log.decoded++
		log.lastPTS, log.lastTick = pts, ticks
		ts := new(big.Rat).Mul(new(big.Rat).SetInt64(pts), log.timeBase)
		inRange := ticks >= 0 && ticks < log.plan.end
		return analysisPreviewDecodedFrame{
			actual:    ticks,
			timestamp: ts,
			inRange:   inRange,
		}, true, nil
	}
	return analysisPreviewDecodedFrame{}, false, nil
}

func (log *analysisPreviewStreamLog) Close(processErr error) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.closed = true
	if log.err == nil {
		log.err = processErr
	}
	if log.err == nil && len(log.lineBuf) != 0 {
		log.err = fmt.Errorf("%w: truncated preview diagnostics", ErrAnalysisUnproven)
	}
	close(log.done)
}

func (log *analysisPreviewStreamLog) next(ctx context.Context) (analysisPreviewDecodedFrame, bool, error) {
	select {
	case frame := <-log.frames:
		return frame, true, nil
	case <-ctx.Done():
		return analysisPreviewDecodedFrame{}, false, ctx.Err()
	case <-log.done:
		select {
		case frame := <-log.frames:
			return frame, true, nil
		default:
			log.mu.Lock()
			err := log.err
			log.mu.Unlock()
			return analysisPreviewDecodedFrame{}, false, err
		}
	}
}

func (log *analysisPreviewStreamLog) decodedCount() int {
	log.mu.Lock()
	defer log.mu.Unlock()
	return log.decoded
}

func (log *analysisPreviewStreamLog) result() error {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.err != nil {
		return log.err
	}
	if !log.closed || len(log.frames) != 0 {
		return fmt.Errorf("%w: unconsumed preview metadata", ErrAnalysisUnproven)
	}
	return nil
}
