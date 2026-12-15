package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/helperwire"
)

// RunJob executes one transcode job on a pre-warmed resident helper subprocess.
// Bulk output bytes from the per-job output pipe are fed into consumeOutput(r).
// If consumeOutput returns early (earlyStop=true, err=nil) or ctx is canceled,
// RunJob closes the per-job pipes and sends an instant op:"cancel" over the
// control socketpair, returning the helper warm to the pool.
func (p *Pool) RunJob(
	ctx context.Context,
	payload helperwire.JobStartPayload,
	input io.Reader,
	consumeOutput func(r io.Reader) (earlyStop bool, err error),
) error {
	return p.RunJobWithArena(ctx, payload, input, nil, consumeOutput)
}

// RunJobWithArena executes one transcode job on a pre-warmed resident helper
// subprocess, optionally attaching a caller-owned shared Arena *os.File under
// the "arena" SCM_RIGHTS role for zero-copy mediaframe.v1 payload output.
// RunJobWithArena never closes arenaFile; the caller owns its lifecycle.
func (p *Pool) RunJobWithArena(
	ctx context.Context,
	payload helperwire.JobStartPayload,
	input io.Reader,
	arenaFile *os.File,
	consumeOutput func(r io.Reader) (earlyStop bool, err error),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if consumeOutput == nil {
		return errors.New("gpupool: consumeOutput callback is required")
	}

	if p.cfg.HelperBin == "" || !HelperSupportsJob(payload, p.cfg.Hardware, nil) {
		p.fallbackJobs.Add(1)
		return FallbackError{Reason: "helper disabled or job unsupported"}
	}

	var inFile *os.File
	if f, ok := input.(*os.File); ok && f != nil && (payload.InputMode == "fd" || payload.InputMode == "local_file") {
		// Pass caller-owned confined *os.File directly via SCM_RIGHTS without
		// spawning an input pipe or reopening by path (eliminates symlink TOCTOU).
		inFile = f
		input = nil
	} else if payload.InputMode == "local_file" && input == nil && payload.InputURL != "" {
		if f, err := os.Open(payload.InputURL); err == nil {
			inFile = f
			defer inFile.Close()
		}
	}
	if payload.InputMode == "demux_stream" && input == nil && inFile == nil {
		input = bytes.NewReader(nil)
	}

	_, err := p.runJobWithFDs(
		ctx,
		helperwire.JobKindTranscode,
		payload,
		inFile,
		input,
		arenaFile,
		true,
		consumeOutput,
		func(ready *helperwire.ReadyPayload) bool {
			return HelperSupportsJob(payload, p.cfg.Hardware, ready)
		},
	)
	return err
}

// RunJobWithFDs dispatches a generic media job of the given kind over the
// control socketpair, passing optional input (either a read-only *os.File for
// zero-copy pread/mmap or a streaming io.Reader via os.Pipe) and optional
// streaming output (os.Pipe consumed by consumeOutput) using SCM_RIGHTS.
func (p *Pool) RunJobWithFDs(
	ctx context.Context,
	kind string,
	spec any,
	inFile *os.File,
	input io.Reader,
	wantOutput bool,
	consumeOutput func(io.Reader) (bool, error),
) (json.RawMessage, error) {
	return p.runJobWithFDs(ctx, kind, spec, inFile, input, nil, wantOutput, consumeOutput, nil)
}

func (p *Pool) runJobWithFDs(
	ctx context.Context,
	kind string,
	spec any,
	inFile *os.File,
	input io.Reader,
	arenaFile *os.File,
	wantOutput bool,
	consumeOutput func(io.Reader) (bool, error),
	validateReady func(*helperwire.ReadyPayload) bool,
) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if wantOutput && consumeOutput == nil {
		return nil, errors.New("gpupool: consumeOutput callback is required when wantOutput is true")
	}
	if p.cfg.HelperBin == "" {
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: "helper disabled"}
	}

	var specJSON json.RawMessage
	if spec != nil {
		if raw, ok := spec.(json.RawMessage); ok {
			specJSON = raw
		} else {
			b, err := json.Marshal(spec)
			if err != nil {
				return nil, fmt.Errorf("gpupool: marshal job spec: %w", err)
			}
			specJSON = b
		}
	}

	streamKey := extractStreamKeyFromSpec(spec)
	slot, ok := p.acquireSlotForStream(ctx, streamKey)
	if !ok {
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: "no idle warm helper available"}
	}
	h := slot.helper

	// Guard against helpers that exited while sitting idle in the pool.
	select {
	case <-h.waitDone:
		p.retireSlotAndRespawn(slot, true)
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: "idle helper exited unexpectedly"}
	default:
	}

	if validateReady != nil && !validateReady(&h.ready) {
		p.releaseSlot(slot, false, false)
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: "warm helper hardware context mismatch"}
	}

	var (
		fdRoles []string
		sendFDs []*os.File
		inR     *os.File
		inW     *os.File
		outR    *os.File
		outW    *os.File
		err     error
	)

	if inFile != nil {
		fdRoles = append(fdRoles, helperwire.FDRoleIn)
		sendFDs = append(sendFDs, inFile)
	} else if input != nil {
		inR, inW, err = os.Pipe()
		if err != nil {
			p.releaseSlot(slot, false, false)
			return nil, fmt.Errorf("gpupool: create input pipe: %w", err)
		}
		fdRoles = append(fdRoles, helperwire.FDRoleIn)
		sendFDs = append(sendFDs, inR)
	}

	if wantOutput {
		outR, outW, err = os.Pipe()
		if err != nil {
			if inR != nil {
				_ = inR.Close()
			}
			if inW != nil {
				_ = inW.Close()
			}
			p.releaseSlot(slot, false, false)
			return nil, fmt.Errorf("gpupool: create output pipe: %w", err)
		}
		fdRoles = append(fdRoles, helperwire.FDRoleOut)
		sendFDs = append(sendFDs, outW)
	}

	if arenaFile != nil {
		fdRoles = append(fdRoles, helperwire.FDRoleArena)
		sendFDs = append(sendFDs, arenaFile)
	}

	seq := p.jobSeq.Add(1)
	respCh, regErr := h.registerJob(seq)
	if regErr != nil {
		if inR != nil {
			_ = inR.Close()
		}
		if inW != nil {
			_ = inW.Close()
		}
		if outR != nil {
			_ = outR.Close()
		}
		if outW != nil {
			_ = outW.Close()
		}
		p.retireSlotAndRespawn(slot, true)
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: fmt.Sprintf("helper closed before dispatch: %v", regErr)}
	}
	defer h.unregisterJob(seq)

	sendErr := h.conn.Send(helperwire.Message{
		Op:   helperwire.OpRun,
		ID:   seq,
		Kind: kind,
		FDs:  fdRoles,
		Spec: specJSON,
	}, sendFDs...)

	// Immediately close child-side pipe ends in the parent process so EOF and
	// EPIPE propagate cleanly as soon as the child closes its descriptors.
	if inR != nil {
		_ = inR.Close()
		inR = nil
	}
	if outW != nil {
		_ = outW.Close()
		outW = nil
	}

	if sendErr != nil {
		if inW != nil {
			_ = inW.Close()
		}
		if outR != nil {
			_ = outR.Close()
		}
		p.retireSlotAndRespawn(slot, true)
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: fmt.Sprintf("send run failed: %v", sendErr)}
	}

	p.lastHelperPID.Store(int64(h.pid))

	var (
		emittedAny    atomic.Bool
		outputHitEOF  atomic.Bool
		inputConsumed atomic.Bool
		stopInputOnce sync.Once
		closeInWOnce  sync.Once
		closeOutROnce sync.Once
	)
	inputStop := make(chan struct{})
	signalInputStop := func() {
		stopInputOnce.Do(func() {
			close(inputStop)
		})
	}
	closeInW := func() {
		if inW != nil {
			closeInWOnce.Do(func() {
				_ = inW.Close()
			})
		}
	}
	closeOutR := func() {
		if outR != nil {
			closeOutROnce.Do(func() {
				_ = outR.Close()
			})
		}
	}

	type consumeResult struct {
		earlyStop bool
		err       error
	}
	var (
		consumeDone        chan consumeResult
		consumeRes         consumeResult
		consumeResReceived bool
	)
	if wantOutput {
		consumeDone = make(chan consumeResult, 1)
		go func() {
			tr := &trackingOutputReader{r: outR, emitted: &emittedAny, hitEOF: &outputHitEOF}
			early, cerr := consumeOutput(tr)
			closeOutR()
			consumeDone <- consumeResult{earlyStop: early, err: cerr}
		}()
	} else {
		consumeResReceived = true
	}

	jobFinished := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			signalInputStop()
			closeInW()
			closeOutR()
		case <-jobFinished:
		}
	}()
	defer close(jobFinished)

	var (
		inputPumpStarted  bool
		inputPumpFinished bool
		inputPumpDone     chan error
	)
	if inW != nil {
		inputPumpStarted = true
		inputPumpDone = make(chan error, 1)
		go func() {
			defer closeInW()
			var pumpErr error
			buf := make([]byte, inputChunkBytes)
			for {
				select {
				case <-inputStop:
					inputPumpDone <- nil
					return
				default:
				}
				n, rerr := input.Read(buf)
				if n > 0 {
					select {
					case <-inputStop:
						inputPumpDone <- nil
						return
					default:
					}
					inputConsumed.Store(true)
					if werr := writeAllPipe(inW, buf[:n]); werr != nil {
						pumpErr = werr
						inputPumpDone <- pumpErr
						return
					}
				}
				if rerr != nil {
					if !errors.Is(rerr, io.EOF) {
						pumpErr = rerr
					}
					break
				}
			}
			inputPumpDone <- pumpErr
		}()
	}

	var (
		ctrlDone     bool
		helperDone   helperwire.Message
		helperErrPay *helperwire.JobErrorPayload
		ipcErr       error
	)

	for !ctrlDone || !consumeResReceived {
		var (
			ctrlCh    <-chan helperReadResult
			consumeCh <-chan consumeResult
		)
		if !ctrlDone {
			ctrlCh = respCh
		}
		if !consumeResReceived {
			consumeCh = consumeDone
		}

		select {
		case <-ctx.Done():
			goto handleCancel

		case res := <-consumeCh:
			consumeRes = res
			consumeResReceived = true
			closeOutR()
			if res.earlyStop {
				goto handleCancel
			}
			if res.err != nil {
				// If the helper already delivered its terminal control frame
				// (OpErr/OpDone), or closed outW cleanly with EOF before emitting
				// any bytes (e.g. right before sending OpErr{FallbackOK: true}),
				// stay in the loop so normal completion returns helperErrPay
				// (including FallbackError) without misrouting into handleCancel.
				if ctrlDone || (outputHitEOF.Load() && !emittedAny.Load()) {
					continue
				}
				goto handleCancel
			}

		case ctrlRes, ok := <-ctrlCh:
			closeFiles(ctrlRes.fds)
			if !ok || ctrlRes.err != nil {
				if ctrlRes.err != nil {
					ipcErr = ctrlRes.err
				} else {
					ipcErr = io.ErrUnexpectedEOF
				}
				goto handleIPCError
			}
			switch ctrlRes.msg.Op {
			case helperwire.OpDone:
				if ctrlRes.msg.ID != 0 && ctrlRes.msg.ID != seq {
					continue
				}
				helperDone = ctrlRes.msg
				ctrlDone = true
			case helperwire.OpErr:
				if ctrlRes.msg.ID != 0 && ctrlRes.msg.ID != seq {
					continue
				}
				ep := ctrlRes.msg.ErrorPayload()
				helperErrPay = &ep
				ctrlDone = true
			case helperwire.OpPong:
				// Ignore keepalive pong frames.
			default:
				ipcErr = fmt.Errorf("unexpected helper control op %q", ctrlRes.msg.Op)
				goto handleIPCError
			}
		}
	}

	// Normal helper completion (both control terminal message and output EOF seen).
	signalInputStop()
	closeInW()
	closeOutR()
	if inputPumpStarted && !inputPumpFinished {
		drainWait := min(defaultInputPumpDrainWait, p.cfg.CancelTimeout)
		if drainInputPumpBounded(inputPumpDone, drainWait) {
			inputPumpFinished = true
		}
	}

	if helperErrPay != nil {
		p.releaseSlot(slot, false, false)
		canFallback := helperErrPay.FallbackOK &&
			!emittedAny.Load() &&
			(inW == nil || !inputConsumed.Load())
		if canFallback {
			p.fallbackJobs.Add(1)
			return nil, FallbackError{Reason: fmt.Sprintf("%s: %s", helperErrPay.Code, helperErrPay.Message)}
		}
		return nil, JobError{Code: helperErrPay.Code, Message: helperErrPay.Message}
	}

	p.jobsServed.Add(1)
	p.releaseSlot(slot, true, false)

	if consumeRes.err != nil && !consumeRes.earlyStop {
		return helperDone.Result, consumeRes.err
	}
	return helperDone.Result, nil

handleCancel:
	{
		signalInputStop()
		closeInW()
		closeOutR()
		if !consumeResReceived {
			consumeRes = <-consumeDone
			consumeResReceived = true
		}

		cancelTimer := time.NewTimer(p.cfg.CancelTimeout)
		defer cancelTimer.Stop()

		if !ctrlDone && consumeRes.earlyStop && ctx.Err() == nil {
			ctrlDone = drainCtrlDoneNonBlocking(respCh, seq, &helperDone)
		}

		var cancelSent chan error
		cancelSendDone := true
		if !ctrlDone {
			cancelSendDone = false
			cancelSent = make(chan error, 1)
			go func() {
				cancelSent <- h.conn.Send(helperwire.Message{
					Op: helperwire.OpCancel,
					ID: seq,
				})
			}()
		}

		cancelOK := true
		for !cancelSendDone || !ctrlDone {
			var (
				ctrlCh <-chan helperReadResult
				pumpCh <-chan error
			)
			if !ctrlDone {
				ctrlCh = respCh
			}
			if inputPumpStarted && !inputPumpFinished {
				pumpCh = inputPumpDone
			}

			select {
			case sendErr := <-cancelSent:
				cancelSent = nil
				if sendErr != nil {
					cancelOK = false
				} else {
					cancelSendDone = true
				}
			case res, ok := <-ctrlCh:
				closeFiles(res.fds)
				if !ok || res.err != nil {
					cancelOK = false
				} else {
					switch res.msg.Op {
					case helperwire.OpPong:
					case helperwire.OpDone:
						if res.msg.ID == 0 || res.msg.ID == seq {
							helperDone = res.msg
							ctrlDone = true
						}
					case helperwire.OpErr:
						if res.msg.ID == 0 || res.msg.ID == seq {
							ctrlDone = true
						}
					default:
						cancelOK = false
					}
				}
			case <-pumpCh:
				// Closing inW intentionally interrupts the input pump with EPIPE/ErrClosed.
				inputPumpFinished = true
			case <-cancelTimer.C:
				cancelOK = false
			}
			if !cancelOK {
				break
			}
		}

		if inputPumpStarted && !inputPumpFinished {
			drainWait := min(defaultInputPumpDrainWait, p.cfg.CancelTimeout)
			if drainInputPumpBounded(inputPumpDone, drainWait) {
				inputPumpFinished = true
			}
		}

		if !cancelOK {
			h.kill()
			if cancelSent != nil {
				<-cancelSent
			}
			if inputPumpStarted && !inputPumpFinished {
				_ = drainInputPumpBounded(inputPumpDone, min(defaultInputPumpDrainWait, p.cfg.CancelTimeout))
			}
			p.retireSlotAndRespawn(slot, true)
			return nil, cancelReturnError(consumeRes.earlyStop, consumeRes.err, ctx.Err(), errors.New("gpu helper cancel timed out"))
		}

		if consumeRes.earlyStop && ctx.Err() == nil {
			p.jobsServed.Add(1)
		} else {
			p.fastCancels.Add(1)
		}
		p.releaseSlot(slot, true, false)

		if consumeRes.earlyStop && ctx.Err() == nil {
			return helperDone.Result, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, consumeRes.err
	}

handleIPCError:
	signalInputStop()
	closeInW()
	closeOutR()
	if !consumeResReceived {
		consumeRes = <-consumeDone
	}
	stderrMsg := strings.TrimSpace(h.stderr.String())
	h.kill()
	if inputPumpStarted && !inputPumpFinished {
		_ = drainInputPumpBounded(inputPumpDone, min(defaultInputPumpDrainWait, p.cfg.CancelTimeout))
	}
	p.retireSlotAndRespawn(slot, true)
	if stderrMsg != "" {
		return nil, fmt.Errorf("gpu helper IPC failed: %w (stderr: %s)", ipcErr, stderrMsg)
	}
	return nil, fmt.Errorf("gpu helper IPC failed: %w", ipcErr)
}

// drainInputPumpBounded waits briefly for the inputPump goroutine to exit after
// inputStop and inW have been closed without blocking forever if input.Read is
// stuck waiting for the caller's deferred Close().
func drainInputPumpBounded(done <-chan error, wait time.Duration) bool {
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	default:
	}
	if wait <= 0 {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func writeAllPipe(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func closeFiles(fds []*os.File) {
	for _, f := range fds {
		if f != nil {
			_ = f.Close()
		}
	}
}

func cancelReturnError(earlyStop bool, consumeErr, ctxErr, fallbackErr error) error {
	if earlyStop && ctxErr == nil {
		return nil
	}
	if ctxErr != nil {
		return ctxErr
	}
	if consumeErr != nil {
		return consumeErr
	}
	return fallbackErr
}

func drainCtrlDoneNonBlocking(msgs <-chan helperReadResult, seq uint64, doneMsg *helperwire.Message) bool {
	for {
		select {
		case res, ok := <-msgs:
			closeFiles(res.fds)
			if !ok || res.err != nil {
				return false
			}
			switch res.msg.Op {
			case helperwire.OpPong:
				continue
			case helperwire.OpDone:
				if res.msg.ID == 0 || res.msg.ID == seq {
					*doneMsg = res.msg
					return true
				}
			case helperwire.OpErr:
				if res.msg.ID == 0 || res.msg.ID == seq {
					return true
				}
			default:
				return false
			}
		default:
			return false
		}
	}
}

func extractStreamKeyFromSpec(spec any) string {
	switch v := spec.(type) {
	case helperwire.JobStartPayload:
		return strings.TrimSpace(v.StreamKey)
	case *helperwire.JobStartPayload:
		if v != nil {
			return strings.TrimSpace(v.StreamKey)
		}
	}
	return ""
}
