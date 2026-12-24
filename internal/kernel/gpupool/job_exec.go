package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/helperwire"
)

// KeyedSpec wraps a typed helperwire job spec with a stateless worker affinity
// StreamKey (for example "asset:42:r1") carried in the outer OpRun envelope
// without altering the inner Message.Spec JSON schema.
type KeyedSpec struct {
	Spec      any
	StreamKey string
}

const maxArenaResultBytes int64 = 64 << 20

type arenaResultEnvelope struct {
	ArenaBytes int64 `json:"arena_bytes"`
}

func resolveArenaResult(rawRes json.RawMessage, arenaFile *os.File) (json.RawMessage, error) {
	if len(rawRes) == 0 || arenaFile == nil {
		return rawRes, nil
	}
	if !bytes.Contains(rawRes, []byte(`"arena_bytes"`)) {
		return rawRes, nil
	}
	var env arenaResultEnvelope
	if err := json.Unmarshal(rawRes, &env); err != nil || env.ArenaBytes <= 0 {
		return rawRes, nil
	}
	if env.ArenaBytes > maxArenaResultBytes {
		return nil, fmt.Errorf("gpupool: arena_bytes %d exceeds limit %d", env.ArenaBytes, maxArenaResultBytes)
	}
	buf := make([]byte, env.ArenaBytes)
	var done int
	for done < len(buf) {
		n, rerr := arenaFile.ReadAt(buf[done:], int64(done))
		done += n
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && done == len(buf) {
				break
			}
			return nil, fmt.Errorf("gpupool: read arena result (%d/%d bytes): %w", done, len(buf), rerr)
		}
		if n == 0 {
			return nil, fmt.Errorf("gpupool: read arena result: %w", io.ErrUnexpectedEOF)
		}
	}
	return json.RawMessage(buf), nil
}

// DefaultLaneForJobKind returns the default priority lane for a media job kind
// on a lane-multiplexed CPU pool.
func DefaultLaneForJobKind(kind string) string {
	switch kind {
	case helperwire.JobKindTranscode,
		helperwire.JobKindResizeImage,
		helperwire.JobKindSubsetFont,
		helperwire.JobKindScanFontNames,
		helperwire.JobKindBuildIndex,
		helperwire.JobKindRemuxInit,
		helperwire.JobKindRemuxSegment,
		helperwire.JobKindRemuxRawAudio,
		helperwire.JobKindExtractTextSubs,
		helperwire.JobKindExtractPGSWindow:
		return helperwire.LaneInteractive
	default:
		return helperwire.LaneBackground
	}
}

// RunJob executes one transcode job on a pre-warmed resident helper subprocess.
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
	if consumeOutput == nil {
		return errors.New("gpupool: consumeOutput callback is required")
	}
	handle, err := p.Checkout(ctx, payload.StreamKey)
	if err != nil {
		return err
	}
	defer handle.Release()
	return handle.RunTranscode(ctx, payload, input, arenaFile, consumeOutput)
}

// RunJobWithFDs dispatches a generic media job of the given kind over the
// control socketpair. On lane-multiplexed pools (BackgroundMaxConcurrent > 0),
// the priority lane defaults to DefaultLaneForJobKind(kind); otherwise it uses
// the pool's configured lane.
func (p *Pool) RunJobWithFDs(
	ctx context.Context,
	kind string,
	spec any,
	inFile *os.File,
	input io.Reader,
	wantOutput bool,
	consumeOutput func(io.Reader) (bool, error),
) (json.RawMessage, error) {
	lane := p.cfg.Lane
	if p.cfg.BackgroundMaxConcurrent > 0 {
		lane = DefaultLaneForJobKind(kind)
	}
	return p.RunJobWithFDsInLane(ctx, lane, kind, spec, inFile, input, wantOutput, consumeOutput)
}

// RunJobWithFDsInLane dispatches a generic media job in an explicit priority
// lane (`helperwire.LaneInteractive` or `helperwire.LaneBackground`). Small
// stateless inputs and bounded outputs (`resize_image`, `subset_font`)
// automatically use the helper's resident shared `memfd` slab when negotiated,
// eliminating per-job `os.Pipe()` creation and `SCM_RIGHTS` FD passing.
func (p *Pool) RunJobWithFDsInLane(
	ctx context.Context,
	lane string,
	kind string,
	spec any,
	inFile *os.File,
	input io.Reader,
	wantOutput bool,
	consumeOutput func(io.Reader) (bool, error),
) (json.RawMessage, error) {
	return p.RunJobWithFDsAndArenaInLane(ctx, lane, kind, spec, inFile, input, nil, wantOutput, consumeOutput)
}

// RunJobWithFDsAndArenaInLane dispatches a generic stateless media job in an
// explicit priority lane, optionally attaching a caller-owned shared Arena
// *os.File under the "arena" SCM_RIGHTS role for zero-copy multi-MiB segment
// output without creating an output os.Pipe() or copying into the Go heap.
// RunJobWithFDsAndArenaInLane never closes arenaFile; the caller owns it.
func (p *Pool) RunJobWithFDsAndArenaInLane(
	ctx context.Context,
	lane string,
	kind string,
	spec any,
	inFile *os.File,
	input io.Reader,
	arenaFile *os.File,
	wantOutput bool,
	consumeOutput func(io.Reader) (bool, error),
) (json.RawMessage, error) {
	if lane == "" {
		lane = p.cfg.Lane
	}
	return p.runJobWithFDs(ctx, lane, kind, spec, inFile, input, arenaFile, wantOutput, consumeOutput, nil, true)
}

type jobPipes struct {
	fdRoles []string
	sendFDs []*os.File
	inR     *os.File
	inW     *os.File
	outR    *os.File
	outW    *os.File
}

func openJobPipes(inFile *os.File, input io.Reader, arenaFile *os.File, wantOutput bool) (jp jobPipes, err error) {
	if inFile != nil {
		jp.fdRoles = append(jp.fdRoles, helperwire.FDRoleIn)
		jp.sendFDs = append(jp.sendFDs, inFile)
	} else if input != nil {
		jp.inR, jp.inW, err = os.Pipe()
		if err != nil {
			return jobPipes{}, fmt.Errorf("gpupool: create input pipe: %w", err)
		}
		jp.fdRoles = append(jp.fdRoles, helperwire.FDRoleIn)
		jp.sendFDs = append(jp.sendFDs, jp.inR)
	}
	if wantOutput {
		jp.outR, jp.outW, err = os.Pipe()
		if err != nil {
			jp.closeAll()
			return jobPipes{}, fmt.Errorf("gpupool: create output pipe: %w", err)
		}
		jp.fdRoles = append(jp.fdRoles, helperwire.FDRoleOut)
		jp.sendFDs = append(jp.sendFDs, jp.outW)
	}
	if arenaFile != nil {
		jp.fdRoles = append(jp.fdRoles, helperwire.FDRoleArena)
		jp.sendFDs = append(jp.sendFDs, arenaFile)
	}
	return jp, nil
}

func (jp *jobPipes) closeChildEnds() {
	closeFiles([]*os.File{jp.inR, jp.outW})
	jp.inR, jp.outW = nil, nil
}

func (jp *jobPipes) closeAll() {
	closeFiles([]*os.File{jp.inR, jp.inW, jp.outR, jp.outW})
	jp.inR, jp.inW, jp.outR, jp.outW = nil, nil, nil, nil
}

func kindAllowsSlabOutput(kind string) bool {
	switch kind {
	case helperwire.JobKindResizeImage,
		helperwire.JobKindSubsetFont,
		helperwire.JobKindRemuxInit,
		helperwire.JobKindExtractTextSubs,
		helperwire.JobKindExtractPGSWindow:
		return true
	default:
		return false
	}
}

// stageSlabInput tries to read input directly into dst (a resident slab slot's
// input slice). If input fits within len(dst), returns (n, true, nil, nil). If
// input exceeds len(dst), returns (0, false, stitchedReader, nil) so the caller
// falls back seamlessly to os.Pipe without losing already-read bytes.
func stageSlabInput(input io.Reader, dst []byte) (int, bool, io.Reader, error) {
	if input == nil || len(dst) == 0 {
		return 0, false, input, nil
	}
	if br, ok := input.(*bytes.Reader); ok {
		rem := br.Len()
		if rem == 0 || rem > len(dst) {
			return 0, false, input, nil
		}
		n, err := io.ReadFull(br, dst[:rem])
		if err != nil {
			return 0, false, nil, err
		}
		return n, true, nil, nil
	}

	var total int
	for total < len(dst) {
		n, err := input.Read(dst[total:])
		total += n
		if errors.Is(err, io.EOF) {
			if total == 0 {
				return 0, false, bytes.NewReader(nil), nil
			}
			return total, true, nil, nil
		}
		if err != nil {
			return 0, false, nil, err
		}
	}

	// Filled dst exactly; probe 1 more byte to see whether input ended right at len(dst).
	var extra [1]byte
	n, err := input.Read(extra[:])
	if n == 0 && errors.Is(err, io.EOF) {
		return total, true, nil, nil
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, false, nil, err
	}
	prefix := make([]byte, total+n)
	copy(prefix, dst[:total])
	if n > 0 {
		prefix[total] = extra[0]
	}
	if errors.Is(err, io.EOF) {
		return 0, false, bytes.NewReader(prefix), nil
	}
	return 0, false, io.MultiReader(bytes.NewReader(prefix), input), nil
}

type ctrlOutcome uint8

const (
	ctrlMsgIgnore ctrlOutcome = iota
	ctrlMsgDone
	ctrlMsgErr
	ctrlMsgInvalid
)

func classifyCtrlMessage(msg helperwire.Message, seq uint64) ctrlOutcome {
	switch msg.Op {
	case helperwire.OpPong:
		return ctrlMsgIgnore
	case helperwire.OpDone:
		if msg.ID != 0 && msg.ID != seq {
			return ctrlMsgIgnore
		}
		return ctrlMsgDone
	case helperwire.OpErr:
		if msg.ID != 0 && msg.ID != seq {
			return ctrlMsgIgnore
		}
		return ctrlMsgErr
	default:
		return ctrlMsgInvalid
	}
}

func (p *Pool) runJobWithFDs(
	ctx context.Context,
	lane string,
	kind string,
	spec any,
	inFile *os.File,
	input io.Reader,
	arenaFile *os.File,
	wantOutput bool,
	consumeOutput func(io.Reader) (bool, error),
	validateReady func(*helperwire.ReadyPayload) bool,
	allowSlabOut bool,
) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if wantOutput && consumeOutput == nil {
		return nil, errors.New("gpupool: consumeOutput callback is required when wantOutput is true")
	}
	if p.cfg.HelperBin == "" {
		return nil, fmt.Errorf("%w: helper disabled", ErrHelperUnavailable)
	}

	stateful := kind == helperwire.JobKindTranscode
	lease := slotLease{lane: lane, stateful: stateful}
	_, streamKey := extractJobMetaFromSpec(spec)

	var h *warmHelper
	maxDeadRetries := max(2, p.cfg.PoolSize+1)
	deadSeen := 0
	for {
		acquired, err := p.acquireHelper(ctx, lease, streamKey)
		if err != nil {
			return nil, err
		}
		if !acquired.isDead() {
			if deadSeen > 0 {
				p.ensureMinWarmRespawn()
			}
			h = acquired
			break
		}
		p.retireDeadHelperForReplacement(acquired, lease)
		deadSeen++
		if deadSeen > maxDeadRetries {
			return nil, fmt.Errorf("%w: idle helper exited unexpectedly", ErrHelperUnavailable)
		}
	}

	var tempArena *os.File
	if kind == helperwire.JobKindBuildIndex && arenaFile == nil {
		if f, terr := os.CreateTemp("", "goby-build-index-arena-*"); terr == nil {
			_ = os.Remove(f.Name())
			tempArena = f
			arenaFile = f
			defer func() { _ = tempArena.Close() }()
		}
	}

	res, _, _, err := p.execOnHelper(
		ctx,
		h,
		lease,
		kind,
		spec,
		inFile,
		input,
		arenaFile,
		wantOutput,
		consumeOutput,
		validateReady,
		allowSlabOut,
		false,
	)
	if err != nil {
		return nil, err
	}
	if kind == helperwire.JobKindBuildIndex && arenaFile != nil {
		return resolveArenaResult(res, arenaFile)
	}
	return res, nil
}

func (p *Pool) finishHelperJob(h *warmHelper, lease slotLease, streamKey string, countJob bool, keepCheckedOut bool) (needsRetire bool) {
	if !keepCheckedOut {
		p.releaseHelper(h, lease, streamKey, countJob, false)
		return false
	}
	closed := p.isClosed()
	h.stateMu.Lock()
	if countJob {
		h.jobsServed++
	}
	h.lastUsedAt = time.Now()
	needsRetire = closed || h.retired || h.jobsServed >= p.cfg.MaxJobsPerHelper
	h.stateMu.Unlock()
	return needsRetire
}

func (p *Pool) execOnHelper(
	ctx context.Context,
	h *warmHelper,
	lease slotLease,
	kind string,
	spec any,
	inFile *os.File,
	input io.Reader,
	arenaFile *os.File,
	wantOutput bool,
	consumeOutput func(io.Reader) (bool, error),
	validateReady func(*helperwire.ReadyPayload) bool,
	allowSlabOut bool,
	keepCheckedOut bool,
) (res json.RawMessage, needsRetire bool, retired bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	jobID, streamKey := extractJobMetaFromSpec(spec)
	specJSON, err := marshalJobSpec(spec)
	if err != nil {
		nr := p.finishHelperJob(h, lease, streamKey, false, keepCheckedOut)
		return nil, nr, false, err
	}

	select {
	case <-h.waitDone:
		p.retireHelperAndRespawn(h, lease, "")
		return nil, true, true, fmt.Errorf("%w: helper exited unexpectedly", ErrHelperUnavailable)
	default:
	}

	if validateReady != nil && !validateReady(&h.ready) {
		nr := p.finishHelperJob(h, lease, streamKey, false, keepCheckedOut)
		return nil, nr, false, fmt.Errorf("%w: warm helper hardware context mismatch", ErrHelperUnavailable)
	}

	// Attempt zero-pipe resident memfd slab IPC for small stateless jobs.
	var (
		slabSlot       slabSlotLease
		hasSlabSlot    bool
		useSlabIn      bool
		slabInLen      int
		useSlabOut     bool
		pipeInput      = input
		pipeWantOutput = wantOutput
	)
	if !lease.stateful && arenaFile == nil && h.slab != nil {
		trySlabIn := inFile == nil && input != nil
		trySlabOut := allowSlabOut && wantOutput && kindAllowsSlabOutput(kind)
		if trySlabIn || trySlabOut {
			if sl, ok := h.slab.acquireSlot(); ok {
				slabSlot = sl
				hasSlabSlot = true
				if trySlabIn {
					n, fits, fallbackR, rerr := stageSlabInput(input, slabSlot.inSlice())
					if rerr != nil {
						slabSlot.release()
						nr := p.finishHelperJob(h, lease, streamKey, false, keepCheckedOut)
						return nil, nr, false, rerr
					}
					if fits {
						useSlabIn = true
						slabInLen = n
						pipeInput = nil
					} else {
						pipeInput = fallbackR
					}
				}
				if trySlabOut && (input == nil || useSlabIn) {
					useSlabOut = true
					pipeWantOutput = false
				}
				if !useSlabIn && !useSlabOut {
					slabSlot.release()
					hasSlabSlot = false
				}
			}
		}
	}

	jp, err := openJobPipes(inFile, pipeInput, arenaFile, pipeWantOutput)
	if err != nil {
		if hasSlabSlot {
			slabSlot.release()
		}
		nr := p.finishHelperJob(h, lease, streamKey, false, keepCheckedOut)
		return nil, nr, false, err
	}

	seq := p.jobSeq.Add(1)
	respCh, regErr := h.registerJob(seq)
	if regErr != nil {
		jp.closeAll()
		if hasSlabSlot {
			slabSlot.release()
		}
		p.retireHelperAndRespawn(h, lease, "")
		return nil, true, true, fmt.Errorf("%w: helper closed before dispatch: %v", ErrHelperUnavailable, regErr)
	}
	defer h.unregisterJob(seq)

	if jobID == "" {
		jobID = strconv.FormatUint(seq, 10)
	}
	runMsg := helperwire.Message{
		Op:        helperwire.OpRun,
		ID:        seq,
		Kind:      kind,
		JobID:     jobID,
		StreamKey: streamKey,
		FDs:       jp.fdRoles,
		Spec:      specJSON,
	}
	if useSlabIn {
		runMsg.SlabInOffset = slabSlot.inOffset
		runMsg.SlabInLen = slabInLen
	}
	if useSlabOut {
		runMsg.SlabOutOffset = slabSlot.outOffset
		runMsg.SlabOutCap = slabSlot.outCap
	}

	sendErr := h.conn.Send(runMsg, jp.sendFDs...)
	// Immediately close child-side pipe ends in the parent so EOF and EPIPE
	// propagate cleanly as soon as the child closes its descriptors.
	jp.closeChildEnds()
	if sendErr != nil {
		jp.closeAll()
		if hasSlabSlot {
			slabSlot.release()
		}
		p.retireHelperAndRespawn(h, lease, "")
		return nil, true, true, fmt.Errorf("%w: send run failed: %v", ErrHelperUnavailable, sendErr)
	}

	if lease.stateful {
		h.activeJobSeq.Store(seq)
		defer h.activeJobSeq.Store(0)
	}
	p.lastHelperPID.Store(int64(h.pid))

	// Zero-goroutine fast path when neither input nor output uses os.Pipe!
	if jp.inW == nil && jp.outR == nil {
		return p.awaitNoPipeJob(ctx, h, lease, streamKey, kind, spec, inFile, input == nil, wantOutput, consumeOutput, respCh, seq, &slabSlot, hasSlabSlot, useSlabIn, slabInLen, useSlabOut, keepCheckedOut)
	}

	var (
		emittedAny    atomic.Bool
		outputHitEOF  atomic.Bool
		inputConsumed atomic.Bool
		stopInputOnce sync.Once
		closeInWOnce  sync.Once
		closeOutROnce sync.Once
	)
	inputStop := make(chan struct{})
	closeInW := func() {
		if jp.inW != nil {
			closeInWOnce.Do(func() { _ = jp.inW.Close() })
		}
	}
	closeOutR := func() {
		if jp.outR != nil {
			closeOutROnce.Do(func() { _ = jp.outR.Close() })
		}
	}
	stopIO := func() {
		stopInputOnce.Do(func() { close(inputStop) })
		closeInW()
		closeOutR()
	}

	type consumeResult struct {
		earlyStop bool
		err       error
	}
	var (
		consumeDone        chan consumeResult
		consumeRes         consumeResult
		consumeResReceived = !pipeWantOutput
	)
	if pipeWantOutput {
		consumeDone = make(chan consumeResult, 1)
		go func() {
			tr := &trackingOutputReader{r: jp.outR, emitted: &emittedAny, hitEOF: &outputHitEOF}
			early, cerr := consumeOutput(tr)
			closeOutR()
			consumeDone <- consumeResult{earlyStop: early, err: cerr}
		}()
	}

	jobFinished := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			stopIO()
		case <-jobFinished:
		}
	}()
	defer close(jobFinished)

	var (
		inputPumpDone     chan error
		inputPumpFinished = jp.inW == nil
	)
	if jp.inW != nil {
		inputPumpDone = startInputPump(pipeInput, jp.inW, inputStop, &inputConsumed, closeInW)
	}
	drainInputPump := func() {
		if !inputPumpFinished && drainInputPumpBounded(inputPumpDone, min(defaultInputPumpDrainWait, p.cfg.CancelTimeout)) {
			inputPumpFinished = true
		}
	}

	var (
		ctrlDone   bool
		helperDone helperwire.Message
		helperErr  *helperwire.Message
		ipcErr     error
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
			switch classifyCtrlMessage(ctrlRes.msg, seq) {
			case ctrlMsgDone:
				helperDone = ctrlRes.msg
				ctrlDone = true
			case ctrlMsgErr:
				m := ctrlRes.msg
				helperErr = &m
				ctrlDone = true
			case ctrlMsgIgnore:
			case ctrlMsgInvalid:
				ipcErr = fmt.Errorf("unexpected helper control op %q", ctrlRes.msg.Op)
				goto handleIPCError
			}
		}
	}

	// Normal helper completion.
	stopIO()
	drainInputPump()

	if helperErr != nil {
		var retryIn []byte
		if useSlabOut && helperErr.Code == "slab_overflow" {
			if useSlabIn {
				retryIn = append([]byte(nil), slabSlot.inSlice()[:slabInLen]...)
			}
		}
		if hasSlabSlot {
			slabSlot.release()
		}
		nr := p.finishHelperJob(h, lease, streamKey, false, keepCheckedOut)
		if !keepCheckedOut && useSlabOut && helperErr.Code == "slab_overflow" {
			// Transparently retry over os.Pipe if output exceeded 1 MiB slab slot capacity.
			var retryReader io.Reader
			if len(retryIn) > 0 {
				retryReader = bytes.NewReader(retryIn)
			}
			if inFile != nil || retryReader != nil {
				r, rerr := p.runJobWithFDs(ctx, lease.lane, kind, spec, inFile, retryReader, nil, wantOutput, consumeOutput, validateReady, false)
				return r, false, false, rerr
			}
		}
		return nil, nr, false, JobError{Code: helperErr.Code, Message: helperErr.Message}
	}

	if useSlabOut {
		if helperDone.SlabOutOffset != slabSlot.outOffset {
			slabSlot.release()
			nr := p.finishHelperJob(h, lease, streamKey, false, keepCheckedOut)
			return nil, nr, false, fmt.Errorf("gpupool: slab output offset mismatch (%d != %d)", helperDone.SlabOutOffset, slabSlot.outOffset)
		}
		outBytes, ok := slabSlot.outSlice(helperDone.SlabOutLen)
		if !ok {
			slabSlot.release()
			nr := p.finishHelperJob(h, lease, streamKey, false, keepCheckedOut)
			return nil, nr, false, fmt.Errorf("gpupool: slab output length %d exceeds cap %d", helperDone.SlabOutLen, slabSlot.outCap)
		}
		_, cerr := consumeOutput(bytes.NewReader(outBytes))
		consumeRes.err = cerr
	}

	if hasSlabSlot {
		slabSlot.release()
		p.slabJobsServed.Add(1)
	}
	p.jobsServed.Add(1)
	needsRetire = p.finishHelperJob(h, lease, streamKey, true, keepCheckedOut)
	if consumeRes.err != nil && !consumeRes.earlyStop {
		return helperDone.Result, needsRetire, false, consumeRes.err
	}
	return helperDone.Result, needsRetire, false, nil

handleCancel:
	{
		stopIO()
		if !consumeResReceived {
			consumeRes = <-consumeDone
			consumeResReceived = true
		}
		if lease.stateful {
			h.activeJobSeq.Store(0)
		}

		cancelTimer := time.NewTimer(p.cfg.CancelTimeout)
		defer cancelTimer.Stop()

		if !ctrlDone && consumeRes.earlyStop && ctx.Err() == nil {
			ctrlDone = drainCtrlDoneNonBlocking(respCh, seq, &helperDone)
		}

		var cancelSent chan error
		cancelSendDone := ctrlDone
		if !ctrlDone {
			cancelSent = make(chan error, 1)
			go func() {
				cancelSent <- h.conn.Send(helperwire.Message{Op: helperwire.OpCancel, ID: seq})
			}()
		}

		cancelOK := true
		cancelTimedOut := false
		for cancelOK && (!cancelSendDone || !ctrlDone) {
			var (
				ctrlCh <-chan helperReadResult
				pumpCh <-chan error
			)
			if !ctrlDone {
				ctrlCh = respCh
			}
			if !inputPumpFinished {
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
					break
				}
				switch classifyCtrlMessage(res.msg, seq) {
				case ctrlMsgDone:
					helperDone = res.msg
					ctrlDone = true
				case ctrlMsgErr:
					ctrlDone = true
				case ctrlMsgIgnore:
				case ctrlMsgInvalid:
					cancelOK = false
				}
			case <-pumpCh:
				inputPumpFinished = true
			case <-cancelTimer.C:
				cancelOK = false
				cancelTimedOut = true
			}
		}

		drainInputPump()

		if !cancelOK {
			if cancelTimedOut && cancelSendDone && h.slotLimit() > 1 {
				p.retireHelperOnCancelTimeout(h, lease)
				if hasSlabSlot {
					slabSlot.release()
				}
				return nil, true, true, cancelReturnError(consumeRes.earlyStop, consumeRes.err, ctx.Err(), errors.New("gpu helper cancel timed out"))
			}
			h.kill()
			if cancelSent != nil {
				<-cancelSent
			}
			drainInputPump()
			if hasSlabSlot {
				slabSlot.release()
			}
			p.retireHelperAndRespawn(h, lease, "")
			return nil, true, true, cancelReturnError(consumeRes.earlyStop, consumeRes.err, ctx.Err(), errors.New("gpu helper cancel timed out"))
		}

		if hasSlabSlot {
			slabSlot.release()
		}
		if consumeRes.earlyStop && ctx.Err() == nil {
			p.jobsServed.Add(1)
		} else {
			p.fastCancels.Add(1)
		}
		nr := p.finishHelperJob(h, lease, streamKey, true, keepCheckedOut)

		if consumeRes.earlyStop && ctx.Err() == nil {
			return helperDone.Result, nr, false, nil
		}
		if ctx.Err() != nil {
			return nil, nr, false, ctx.Err()
		}
		return nil, nr, false, consumeRes.err
	}

handleIPCError:
	if lease.stateful {
		h.activeJobSeq.Store(0)
	}
	stopIO()
	if !consumeResReceived {
		consumeRes = <-consumeDone
	}
	stderrMsg := strings.TrimSpace(h.stderr.String())
	h.kill()
	drainInputPump()
	if hasSlabSlot {
		slabSlot.release()
	}
	p.retireHelperAndRespawn(h, lease, "")
	if stderrMsg != "" {
		return nil, true, true, fmt.Errorf("gpu helper IPC failed: %w (stderr: %s)", ipcErr, stderrMsg)
	}
	return nil, true, true, fmt.Errorf("gpu helper IPC failed: %w", ipcErr)
}

// awaitNoPipeJob handles the hot zero-goroutine execution path (no input pipe,
// no output pipe — e.g. resident slab resize_image/subset_font or file-backed probe).
func (p *Pool) awaitNoPipeJob(
	ctx context.Context,
	h *warmHelper,
	lease slotLease,
	streamKey string,
	kind string,
	spec any,
	inFile *os.File,
	inputWasNil bool,
	wantOutput bool,
	consumeOutput func(io.Reader) (bool, error),
	respCh <-chan helperReadResult,
	seq uint64,
	slabSlot *slabSlotLease,
	hasSlabSlot bool,
	useSlabIn bool,
	slabInLen int,
	useSlabOut bool,
	keepCheckedOut bool,
) (json.RawMessage, bool, bool, error) {
	for {
		select {
		case <-ctx.Done():
			cancelTimer := time.NewTimer(p.cfg.CancelTimeout)
			defer cancelTimer.Stop()
			cancelSent := make(chan error, 1)
			go func() {
				cancelSent <- h.conn.Send(helperwire.Message{Op: helperwire.OpCancel, ID: seq})
			}()
			cancelSendDone := false
			ctrlDone := false
			cancelOK := true
			cancelTimedOut := false
			for cancelOK && (!cancelSendDone || !ctrlDone) {
				var ctrlCh <-chan helperReadResult
				if !ctrlDone {
					ctrlCh = respCh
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
						break
					}
					switch classifyCtrlMessage(res.msg, seq) {
					case ctrlMsgDone, ctrlMsgErr:
						ctrlDone = true
					case ctrlMsgIgnore:
					case ctrlMsgInvalid:
						cancelOK = false
					}
				case <-cancelTimer.C:
					cancelOK = false
					cancelTimedOut = true
				}
			}
			if !cancelOK {
				if cancelTimedOut && cancelSendDone && h.slotLimit() > 1 {
					p.retireHelperOnCancelTimeout(h, lease)
					if hasSlabSlot {
						slabSlot.release()
					}
					return nil, true, true, ctx.Err()
				}
				h.kill()
				if cancelSent != nil {
					<-cancelSent
				}
				if hasSlabSlot {
					slabSlot.release()
				}
				p.retireHelperAndRespawn(h, lease, "")
				return nil, true, true, ctx.Err()
			}
			if hasSlabSlot {
				slabSlot.release()
			}
			p.fastCancels.Add(1)
			nr := p.finishHelperJob(h, lease, streamKey, true, keepCheckedOut)
			return nil, nr, false, ctx.Err()

		case ctrlRes, ok := <-respCh:
			closeFiles(ctrlRes.fds)
			if !ok || ctrlRes.err != nil {
				ipcErr := ctrlRes.err
				if ipcErr == nil {
					ipcErr = io.ErrUnexpectedEOF
				}
				stderrMsg := strings.TrimSpace(h.stderr.String())
				h.kill()
				if hasSlabSlot {
					slabSlot.release()
				}
				p.retireHelperAndRespawn(h, lease, "")
				if stderrMsg != "" {
					return nil, true, true, fmt.Errorf("gpu helper IPC failed: %w (stderr: %s)", ipcErr, stderrMsg)
				}
				return nil, true, true, fmt.Errorf("gpu helper IPC failed: %w", ipcErr)
			}
			switch classifyCtrlMessage(ctrlRes.msg, seq) {
			case ctrlMsgIgnore:
				continue
			case ctrlMsgInvalid:
				ipcErr := fmt.Errorf("unexpected helper control op %q", ctrlRes.msg.Op)
				stderrMsg := strings.TrimSpace(h.stderr.String())
				h.kill()
				if hasSlabSlot {
					slabSlot.release()
				}
				p.retireHelperAndRespawn(h, lease, "")
				if stderrMsg != "" {
					return nil, true, true, fmt.Errorf("gpu helper IPC failed: %w (stderr: %s)", ipcErr, stderrMsg)
				}
				return nil, true, true, fmt.Errorf("gpu helper IPC failed: %w", ipcErr)
			case ctrlMsgErr:
				helperErr := ctrlRes.msg
				var retryIn []byte
				if useSlabOut && helperErr.Code == "slab_overflow" && useSlabIn {
					retryIn = append([]byte(nil), slabSlot.inSlice()[:slabInLen]...)
				}
				if hasSlabSlot {
					slabSlot.release()
				}
				nr := p.finishHelperJob(h, lease, streamKey, false, keepCheckedOut)
				if !keepCheckedOut && useSlabOut && helperErr.Code == "slab_overflow" {
					var retryReader io.Reader
					if len(retryIn) > 0 {
						retryReader = bytes.NewReader(retryIn)
					}
					if inFile != nil || retryReader != nil || inputWasNil {
						r, rerr := p.runJobWithFDs(ctx, lease.lane, kind, spec, inFile, retryReader, nil, wantOutput, consumeOutput, nil, false)
						return r, false, false, rerr
					}
				}
				return nil, nr, false, JobError{Code: helperErr.Code, Message: helperErr.Message}
			case ctrlMsgDone:
				helperDone := ctrlRes.msg
				var consumeErr error
				if useSlabOut {
					if helperDone.SlabOutOffset != slabSlot.outOffset {
						slabSlot.release()
						nr := p.finishHelperJob(h, lease, streamKey, false, keepCheckedOut)
						return nil, nr, false, fmt.Errorf("gpupool: slab output offset mismatch (%d != %d)", helperDone.SlabOutOffset, slabSlot.outOffset)
					}
					outBytes, ok := slabSlot.outSlice(helperDone.SlabOutLen)
					if !ok {
						slabSlot.release()
						nr := p.finishHelperJob(h, lease, streamKey, false, keepCheckedOut)
						return nil, nr, false, fmt.Errorf("gpupool: slab output length %d exceeds cap %d", helperDone.SlabOutLen, slabSlot.outCap)
					}
					_, consumeErr = consumeOutput(bytes.NewReader(outBytes))
				}
				if hasSlabSlot {
					slabSlot.release()
					p.slabJobsServed.Add(1)
				}
				p.jobsServed.Add(1)
				nr := p.finishHelperJob(h, lease, streamKey, true, keepCheckedOut)
				if consumeErr != nil {
					return helperDone.Result, nr, false, consumeErr
				}
				return helperDone.Result, nr, false, nil
			}
		}
	}
}

func startInputPump(
	input io.Reader,
	inW *os.File,
	stop <-chan struct{},
	consumed *atomic.Bool,
	closeInW func(),
) chan error {
	done := make(chan error, 1)
	go func() {
		defer closeInW()
		var pumpErr error
		buf := make([]byte, inputChunkBytes)
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			n, rerr := input.Read(buf)
			if n > 0 {
				select {
				case <-stop:
					done <- nil
					return
				default:
				}
				consumed.Store(true)
				if werr := writeAllPipe(inW, buf[:n]); werr != nil {
					done <- werr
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
		done <- pumpErr
	}()
	return done
}

func (h *warmHelper) sendSeek(jobID uint64, spec helperwire.SeekSpec, arenaFD *os.File) error {
	if h == nil || h.conn == nil {
		return fmt.Errorf("%w: nil helper connection", ErrHelperUnavailable)
	}
	select {
	case <-h.waitDone:
		return fmt.Errorf("%w: helper exited", ErrHelperUnavailable)
	default:
	}
	specJSON, err := marshalJobSpec(spec)
	if err != nil {
		return err
	}
	msg := helperwire.Message{
		Op:   helperwire.OpSeek,
		ID:   jobID,
		Spec: specJSON,
	}
	var fds []*os.File
	if arenaFD != nil {
		msg.FDs = []string{helperwire.FDRoleArena}
		fds = []*os.File{arenaFD}
	}
	return h.conn.Send(msg, fds...)
}

func marshalJobSpec(spec any) (json.RawMessage, error) {
	if ks, ok := spec.(KeyedSpec); ok {
		spec = ks.Spec
	} else if ks, ok := spec.(*KeyedSpec); ok && ks != nil {
		spec = ks.Spec
	}
	if spec == nil {
		return nil, nil
	}
	if raw, ok := spec.(json.RawMessage); ok {
		return raw, nil
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("gpupool: marshal job spec: %w", err)
	}
	return b, nil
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
			switch classifyCtrlMessage(res.msg, seq) {
			case ctrlMsgIgnore:
				continue
			case ctrlMsgDone:
				*doneMsg = res.msg
				return true
			case ctrlMsgErr:
				return true
			default:
				return false
			}
		default:
			return false
		}
	}
}

// extractJobMetaFromSpec extracts (jobID, streamKey) from any typed helperwire
// spec (or test map) with zero reflection and zero JSON re-parsing so Go can
// populate the outer helperwire.Message envelope on every OpRun frame.
func extractJobMetaFromSpec(spec any) (jobID, streamKey string) {
	switch v := spec.(type) {
	case KeyedSpec:
		jid, sk := extractJobMetaFromSpec(v.Spec)
		if sk == "" {
			sk = strings.TrimSpace(v.StreamKey)
		}
		return jid, sk
	case *KeyedSpec:
		if v != nil {
			jid, sk := extractJobMetaFromSpec(v.Spec)
			if sk == "" {
				sk = strings.TrimSpace(v.StreamKey)
			}
			return jid, sk
		}
	case helperwire.JobStartPayload:
		return strings.TrimSpace(v.JobID), strings.TrimSpace(v.StreamKey)
	case *helperwire.JobStartPayload:
		if v != nil {
			return strings.TrimSpace(v.JobID), strings.TrimSpace(v.StreamKey)
		}
	case helperwire.ProbeSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.ProbeSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.ExtractSubsSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.ExtractSubsSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.BuildBIFSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.BuildBIFSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.DetectMarkersSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.DetectMarkersSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.AnalyzeVideoSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.AnalyzeVideoSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.ResizeImageSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.ResizeImageSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.SubsetFontSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.SubsetFontSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.ScanFontNamesSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.ScanFontNamesSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.BuildIndexSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.BuildIndexSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.RemuxInitSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.RemuxInitSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.RemuxSegmentSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.RemuxSegmentSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.RemuxRawAudioSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.RemuxRawAudioSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.ExtractTextSubsSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.ExtractTextSubsSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case helperwire.ExtractPGSWindowSpec:
		return strings.TrimSpace(v.JobID), ""
	case *helperwire.ExtractPGSWindowSpec:
		if v != nil {
			return strings.TrimSpace(v.JobID), ""
		}
	case map[string]any:
		if s, ok := v["job_id"].(string); ok {
			jobID = strings.TrimSpace(s)
		}
		if s, ok := v["stream_key"].(string); ok {
			streamKey = strings.TrimSpace(s)
		}
	case map[string]string:
		jobID = strings.TrimSpace(v["job_id"])
		streamKey = strings.TrimSpace(v["stream_key"])
	}
	return jobID, streamKey
}
