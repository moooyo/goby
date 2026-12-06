//go:build linux

package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

type generatedWindowSlotRepository struct{}

func (*generatedWindowSlotRepository) Recover(context.Context) error                  { return nil }
func (*generatedWindowSlotRepository) Create(context.Context, transcode.Record) error { return nil }
func (*generatedWindowSlotRepository) Update(context.Context, transcode.Record) error { return nil }

type generatedWindowSlotJobs struct {
	mu                sync.Mutex
	backend           *transcode.Manager
	calls             int
	cancels           []string
	started           chan *os.File
	unblock           chan struct{}
	unblockOnce       sync.Once
	cancelStarted     chan struct{}
	cancelRelease     chan struct{}
	cancelStartedOnce sync.Once
	cancelReleaseOnce sync.Once
	forceCacheMiss    bool
	forceMissingName  string
}

func (jobs *generatedWindowSlotJobs) releaseInput() {
	jobs.unblockOnce.Do(func() {
		if jobs.unblock != nil {
			close(jobs.unblock)
		}
	})
}

func (jobs *generatedWindowSlotJobs) releaseCancel() {
	jobs.cancelReleaseOnce.Do(func() {
		if jobs.cancelRelease != nil {
			close(jobs.cancelRelease)
		}
	})
}

func (jobs *generatedWindowSlotJobs) release() { jobs.releaseInput(); jobs.releaseCancel() }

func (jobs *generatedWindowSlotJobs) Ensure(ctx context.Context, spec transcode.Spec, input *os.File) (transcode.Record, error) {
	jobs.mu.Lock()
	jobs.calls++
	first := jobs.calls == 1 && jobs.started != nil
	jobs.mu.Unlock()
	if first {
		jobs.started <- input
		<-jobs.unblock
		_ = input.Close()
		return transcode.Record{ID: "abandoned-private-window", Spec: spec, State: "queued"}, nil
	}
	if jobs.backend == nil {
		_ = input.Close()
		return transcode.Record{}, transcode.ErrBusy
	}
	return jobs.backend.Ensure(ctx, spec, input)
}

func (jobs *generatedWindowSlotJobs) Snapshot(scope transcode.Scope, id string) (transcode.Record, error) {
	if jobs.backend != nil {
		return jobs.backend.Snapshot(scope, id)
	}
	return transcode.Record{}, transcode.ErrJobNotFound
}

func (jobs *generatedWindowSlotJobs) TryOpen(scope transcode.Scope, id, name string) (*transcode.ReadHandle, error) {
	if jobs.forceCacheMiss || jobs.forceMissingName == name {
		return nil, transcode.ErrOutputUnavailable
	}
	if jobs.backend != nil {
		return jobs.backend.TryOpen(scope, id, name)
	}
	return nil, transcode.ErrOutputUnavailable
}

func (jobs *generatedWindowSlotJobs) Open(ctx context.Context, scope transcode.Scope, id, name string) (*transcode.ReadHandle, error) {
	if jobs.backend != nil {
		return jobs.backend.Open(ctx, scope, id, name)
	}
	return nil, transcode.ErrOutputUnavailable
}

func (jobs *generatedWindowSlotJobs) CancelJob(id string, scope transcode.Scope) error {
	jobs.mu.Lock()
	jobs.cancels = append(jobs.cancels, id)
	jobs.mu.Unlock()
	if id == "abandoned-private-window" && jobs.cancelStarted != nil {
		jobs.cancelStartedOnce.Do(func() { close(jobs.cancelStarted) })
		<-jobs.cancelRelease
	}
	if jobs.backend != nil {
		return jobs.backend.CancelJob(id, scope)
	}
	return nil
}

func (jobs *generatedWindowSlotJobs) Close(ctx context.Context) error {
	if jobs.backend != nil {
		return jobs.backend.Close(ctx)
	}
	return nil
}

func (jobs *generatedWindowSlotJobs) GeneratedWindowInputEvidence(ctx context.Context, scope transcode.Scope, id string) ([transcode.MaxHLSRenditions]transcode.GeneratedInputEvidence, error) {
	if err := ctx.Err(); err != nil {
		return [transcode.MaxHLSRenditions]transcode.GeneratedInputEvidence{}, err
	}
	if jobs.backend != nil {
		return jobs.backend.GeneratedWindowInputEvidence(ctx, scope, id)
	}
	return [transcode.MaxHLSRenditions]transcode.GeneratedInputEvidence{}, transcode.ErrOutputUnavailable
}

func (jobs *generatedWindowSlotJobs) HLSClock(ctx context.Context, scope transcode.Scope, id string, rendition int) (transcode.HLSMuxClock, error) {
	if jobs.backend != nil {
		return jobs.backend.HLSClock(ctx, scope, id, rendition)
	}
	return transcode.HLSMuxClock{}, transcode.ErrOutputUnavailable
}

func generatedWindowSlotFixture(t *testing.T, jobs *generatedWindowSlotJobs, source *os.File) (*hlsRuntime, *hlsSession, media.Info) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h := &hlsRuntime{manager: jobs, ctx: ctx, cancel: cancel, probes: make(chan struct{}, 2),
		sessions: make(map[string]*hlsSession), byKey: make(map[hlsKey]*hlsSession)}
	session := hlsRuntimeTestSession(t, h, "window-slot", false)
	plan, info, certificate := generatedWindowGraphPlanFixture()
	session.key.plan = plan
	stat, err := source.Stat()
	if err != nil {
		t.Fatal(err)
	}
	certificate.SourceIdentity, err = media.VideoSeekSourceIdentity(stat)
	if err != nil {
		t.Fatal(err)
	}
	timeline, err := hlsGeneratedWindowTimeline(plan, info, certificate)
	if err != nil {
		t.Fatal(err)
	}
	session.windowGraph = &hlsGeneratedWindowGraph{endpoint: certificate, timeline: timeline, basePlan: plan, published: true, slots: make(map[int]hlsGeneratedWindowBinding)}
	t.Cleanup(func() {
		cancel()
		jobs.release()
		h.workers.Wait()
	})
	return h, session, info
}

func TestGeneratedWindowSlotRejectsUnpublishedForeignAndPausedColdDemand(t *testing.T) {
	for _, condition := range []string{"foreign_graph", "unpublished", "paused", "foreign_slot", "negative_variant", "foreign_variant"} {
		t.Run(condition, func(t *testing.T) {
			jobs := &generatedWindowSlotJobs{}
			source := hlsRuntimeInput(t)
			h, session, info := generatedWindowSlotFixture(t, jobs, source)
			graphID, number, variant, want := session.id, 0, 0, transcode.ErrJobNotFound
			switch condition {
			case "foreign_graph":
				graphID = "another-graph"
			case "unpublished":
				session.windowGraph.published = false
			case "paused":
				session.demand.paused, want = true, transcode.ErrOutputUnavailable
			case "foreign_slot":
				number, want = len(session.windowGraph.timeline.Segments), errHLSRequestInvalid
			case "negative_variant":
				variant, want = -1, errHLSRequestInvalid
			case "foreign_variant":
				variant, want = max(1, session.windowGraph.basePlan.HLS.RenditionCount), errHLSRequestInvalid
			}
			if _, pin, err := h.generatedWindowSlot(context.Background(), session, source, info, graphID, number, variant); pin != nil || !errors.Is(err, want) {
				t.Fatalf("invalid cold demand reached a producer: pin=%v, error=%v", pin, err)
			}
			if jobs.calls != 0 || len(jobs.cancels) != 0 || session.admission != nil {
				t.Fatal("rejected demand changed admission or producer ownership")
			}
		})
	}
}

func TestGeneratedWindowSlotUnrelatedGETCannotCancelPrivateDemand(t *testing.T) {
	jobs := &generatedWindowSlotJobs{}
	source := hlsRuntimeInput(t)
	h, session, info := generatedWindowSlotFixture(t, jobs, source)
	plan, err := hlsGeneratedWindowSlotPlan(session.key.plan, session.windowGraph.timeline, 15)
	if err != nil {
		t.Fatal(err)
	}
	pending := newHLSAdmission(context.Background(), session, transcode.Spec{Scope: session.key.scope, SourceStamp: session.key.stamp, Plan: plan}, 15, 15)
	defer pending.stopSession()
	defer pending.cancel()
	session.admission = pending
	if _, _, err := h.generatedWindowSlot(context.Background(), session, source, info, session.id, 0, 0); !errors.Is(err, transcode.ErrBusy) {
		t.Fatalf("unrelated GET displaced active private work: %v", err)
	}
	if pending.ctx.Err() != nil || session.admission != pending || session.admissionRevision != pending.revision || jobs.calls != 0 || len(jobs.cancels) != 0 {
		t.Fatal("an unsequenced GET changed a newer admission's cancellation fence")
	}
}

func TestGeneratedWindowSlotCancellationKeepsBorrowerAndFencesOrphan(t *testing.T) {
	jobs := &generatedWindowSlotJobs{started: make(chan *os.File, 1), unblock: make(chan struct{})}
	source := hlsRuntimeInput(t)
	h, session, info := generatedWindowSlotFixture(t, jobs, source)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := h.generatedWindowSlot(ctx, session, source, info, session.id, 0, 0)
		done <- err
	}()
	var owned *os.File
	select {
	case owned = <-jobs.started:
	case <-time.After(5 * time.Second):
		t.Fatal("private admission did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("request cancellation was lost: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not leave cancelled admission")
	}
	if _, err := source.Stat(); err != nil || owned == source {
		t.Fatal("private admission consumed the borrowed HTTP source")
	}
	jobs.release()
	h.workers.Wait()
	if _, err := owned.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Ensure input escaped cancellation cleanup: %v", err)
	}
	if session.admission != nil || len(session.producers) != 0 || len(session.windowGraph.slots) != 0 || len(jobs.cancels) != 1 {
		t.Fatal("late private completion published a lease or escaped scoped orphan cancellation")
	}
}

func generatedWindowSlotActualFixture(t *testing.T) (*hlsRuntime, *hlsSession, *generatedWindowSlotJobs, *os.File, media.Info) {
	t.Helper()
	ffmpeg, ffprobe := os.Getenv("GOBY_FFMPEG"), os.Getenv("GOBY_FFPROBE")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("GOBY_FFMPEG and GOBY_FFPROBE are required for actual private-slot and reader-pin verification")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	path := filepath.Join(t.TempDir(), "source.mp4")
	command := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=160x96:r=24:d=12",
		"-an", "-c:v", "libx264", "-threads:v", "1", "-bf", "0", "-g", "24", "-use_editlist", "0", "-movflags", "+faststart", path)
	if data, err := command.CombinedOutput(); err != nil || len(data) != 0 {
		t.Fatalf("source fixture generation failed: %v: %s", err, data)
	}
	source, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	manager, err := transcode.NewManager(ctx, transcode.Options{Root: filepath.Join(t.TempDir(), "cache"), FFmpegPath: ffmpeg,
		Repository: &generatedWindowSlotRepository{}, Threads: 1, MinFreeBytes: 1, MaxJobs: 1, MaxUserJobs: 1, MaxSessionJobs: 1,
		MaxBytes: 32 << 20, MaxJobBytes: 8 << 20, MaxReaders: 16, MaxJobReaders: 16})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if err := manager.Close(closeCtx); err != nil {
			t.Errorf("private-window cache closure failed: %v", err)
		}
	})
	jobs := &generatedWindowSlotJobs{backend: manager}
	h, session, _ := generatedWindowSlotFixture(t, jobs, source)
	h.server = &Server{cfg: config.Config{FFprobePath: ffprobe}}
	plan, _, _ := generatedWindowGraphPlanFixture()
	plan.DurationTicks = 12 * media.TicksPerSecond
	plan.HLS.RenditionCount = 2
	plan.HLS.Renditions[0] = transcode.HLSRendition{Width: plan.Width, Height: plan.Height, VideoBitrate: plan.VideoBitrate}
	plan.HLS.Renditions[1] = transcode.HLSRendition{Width: 80, Height: 48, VideoBitrate: 96000}
	session.key.plan = plan
	info := media.Info{FormatStartKnown: true, DurationTicks: plan.DurationTicks,
		Streams: []media.Stream{{Index: 0, CodecType: "video", Codec: "h264"}}}
	certificate, err := transcode.MeasureGeneratedMP4SourceEndpoint(ctx, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	timeline, err := hlsGeneratedWindowTimeline(plan, info, certificate)
	if err != nil {
		t.Fatal(err)
	}
	session.windowGraph = &hlsGeneratedWindowGraph{endpoint: certificate, timeline: timeline, basePlan: hlsGeneratedWindowProductionBase(plan, certificate), published: true, slots: make(map[int]hlsGeneratedWindowBinding)}
	return h, session, jobs, source, info
}

func TestGeneratedWindowCoalescedRetryReturnsCompletedReplacement(t *testing.T) {
	h, session, jobs, source, info := generatedWindowSlotActualFixture(t)
	jobs.started, jobs.unblock = make(chan *os.File, 1), make(chan struct{})
	jobs.cancelStarted, jobs.cancelRelease = make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	initiator, abandon := context.WithCancel(ctx)
	first := make(chan error, 1)
	go func() {
		_, pin, err := h.generatedWindowSlot(initiator, session, source, info, session.id, 0, 0)
		if pin != nil {
			_ = pin.Close()
		}
		first <- err
	}()
	select {
	case <-jobs.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	type result struct {
		binding hlsGeneratedWindowBinding
		pin     *transcode.ReadHandle
		err     error
	}
	second := make(chan result, 1)
	secondDone := make(chan struct{})
	coalesced := hlsAdmissionObserve(ctx)
	go func() {
		defer close(secondDone)
		binding, pin, err := h.generatedWindowSlot(coalesced, session, source, info, session.id, 0, 0)
		second <- result{binding: binding, pin: pin, err: err}
	}()
	t.Cleanup(func() {
		cancel()
		jobs.release()
		h.workers.Wait()
		select {
		case <-secondDone:
		case <-time.After(5 * time.Second):
			t.Error("coalesced request did not leave after cancellation")
			return
		}
		select {
		case got := <-second:
			if got.pin != nil {
				_ = got.pin.Close()
			}
		default:
		}
	})
	hlsAdmissionJoined(t, coalesced)
	abandon()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("initiator did not abandon its private work: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	jobs.releaseInput()
	select {
	case <-jobs.cancelStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	jobs.mu.Lock()
	callsBeforeFence := jobs.calls
	jobs.mu.Unlock()
	if callsBeforeFence != 1 {
		t.Fatal("replacement started before the orphan cancellation fence")
	}
	select {
	case got := <-second:
		if got.pin != nil {
			_ = got.pin.Close()
		}
		t.Fatalf("coalesced demand left before orphan cleanup: %v", got.err)
	default:
	}
	jobs.releaseCancel()
	select {
	case got := <-second:
		if got.pin != nil {
			defer got.pin.Close()
		}
		if got.err != nil || got.pin == nil || got.binding.producer.id == "abandoned-private-window" {
			t.Fatalf("active coalesced demand did not receive its completed replacement: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	h.workers.Wait()
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	if jobs.calls != 2 || len(jobs.cancels) != 1 || jobs.cancels[0] != "abandoned-private-window" {
		t.Fatalf("replacement crossed the orphan fence or retried without a bound: calls=%d, cancels=%v", jobs.calls, jobs.cancels)
	}
}

func TestGeneratedWindowCacheMissClassificationKeepsFailuresClosed(t *testing.T) {
	for _, err := range []error{transcode.ErrJobNotFound, transcode.ErrOutputUnavailable, transcode.ErrJobCancelled} {
		if !generatedWindowCacheMiss(err) {
			t.Fatalf("known cache miss was not eligible for bounded admission: %v", err)
		}
	}
	for _, err := range []error{transcode.ErrBusy, transcode.ErrQuota, transcode.ErrInvalidInput, transcode.ErrPersistence, context.Canceled, fmt.Errorf("different failure"),
		errors.Join(transcode.ErrOutputUnavailable, transcode.ErrQuota), errors.Join(transcode.ErrJobNotFound, context.Canceled),
		errors.Join(transcode.ErrJobCancelled, media.ErrProcessRetirementUnknown)} {
		if generatedWindowCacheMiss(err) {
			t.Fatalf("an operational or identity failure became new production: %v", err)
		}
	}
}

func TestGeneratedWindowSlotRepeatedCacheMissHasOneReplacementBound(t *testing.T) {
	h, session, jobs, source, info := generatedWindowSlotActualFixture(t)
	jobs.forceCacheMiss = true
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, pin, err := h.generatedWindowSlot(ctx, session, source, info, session.id, 0, 0)
	if pin != nil {
		defer pin.Close()
	}
	if !errors.Is(err, transcode.ErrOutputUnavailable) {
		t.Fatalf("repeated cache unavailability lost its bounded failure: %v", err)
	}
	h.workers.Wait()
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	if jobs.calls != 2 {
		t.Fatalf("one request admitted an unbounded sequence of completed replacements: %d", jobs.calls)
	}
	if len(session.windowGraph.slots) != 0 || len(session.producers) != 0 {
		t.Fatal("unreadable completed replacements retained publication leases")
	}
}
