package transcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func TestIsRemuxPlan(t *testing.T) {
	for _, test := range []struct {
		name string
		plan Plan
		want bool
	}{
		{
			name: "video copy and audio copy",
			plan: Plan{VideoStreamIndex: 0, VideoCodec: "copy", AudioStreamIndex: 1, AudioCodec: "copy"},
			want: true,
		},
		{
			name: "video copy without audio",
			plan: Plan{VideoStreamIndex: 0, VideoCodec: "copy", AudioStreamIndex: -1},
			want: true,
		},
		{
			name: "audio copy only",
			plan: Plan{VideoStreamIndex: -1, AudioStreamIndex: 0, AudioCodec: "copy"},
			want: true,
		},
		{
			name: "video transcode with audio copy",
			plan: Plan{VideoStreamIndex: 0, VideoCodec: "h264", AudioStreamIndex: 1, AudioCodec: "copy"},
			want: false,
		},
		{
			name: "video copy with audio transcode",
			plan: Plan{VideoStreamIndex: 0, VideoCodec: "copy", AudioStreamIndex: 1, AudioCodec: "aac"},
			want: false,
		},
		{
			name: "video and audio transcode",
			plan: Plan{VideoStreamIndex: 0, VideoCodec: "hevc", AudioStreamIndex: 1, AudioCodec: "aac"},
			want: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := IsRemuxPlan(test.plan); got != test.want {
				t.Fatalf("IsRemuxPlan(%+v) = %v, want %v", test.plan, got, test.want)
			}
		})
	}
}

func remuxPoolEncodeSpec(userID, authID, playID string) Spec {
	return Spec{
		Scope: Scope{
			UserID: userID, AuthSessionID: authID, DeviceID: "device",
			PlaySessionID: playID, ItemID: "movie", SourceID: "source",
		},
		SourceStamp: "indexed-source-stamp",
		Plan: mustCaptureTestPlan(Plan{
			Container: "ts", VideoCodec: "h264", AudioCodec: "aac",
			VideoStreamIndex: 0, AudioStreamIndex: 1,
			Width: 1280, Height: 720, VideoBitrate: 2_000_000,
			AudioBitrate: 128_000, AudioChannels: 2, AudioSampleRate: 48_000,
			DurationTicks: 600 * ticksPerSecond, SegmentSeconds: 3,
		}, 2),
	}
}

func remuxPoolCopySpec(userID, authID, playID string) Spec {
	return Spec{
		Scope: Scope{
			UserID: userID, AuthSessionID: authID, DeviceID: "device",
			PlaySessionID: playID, ItemID: "movie", SourceID: "source",
		},
		SourceStamp: "indexed-source-stamp",
		Plan:        managerTestPlan(),
	}
}

func TestManagerSplitRemuxPoolRunsIndependentlyOfSaturatedTranscodePool(t *testing.T) {
	started := make(chan string, 8)
	releaseTranscode := make(chan struct{})
	releaseRemux := make(chan struct{})
	var mu sync.Mutex
	activeByPlay := map[string]bool{}

	o := managerTestOptions(t, func(ctx context.Context, _ string, dir string, _ *os.File, plan Plan, _ int, progress func(Progress)) (RunResult, error) {
		kind := "encode"
		gate := releaseTranscode
		if IsRemuxPlan(plan) {
			kind = "remux"
			gate = releaseRemux
		}
		mu.Lock()
		activeByPlay[kind] = true
		mu.Unlock()
		started <- kind
		select {
		case <-gate:
		case <-ctx.Done():
			return RunResult{}, ctx.Err()
		}
		if err := publishManagerTestOutput(dir, 128); err != nil {
			return RunResult{}, err
		}
		progress(Progress{OutputTicks: 3 * ticksPerSecond, Bytes: 128, Ended: true})
		return RunResult{}, nil
	})
	o.MaxJobs, o.MaxUserJobs, o.MaxSessionJobs = 1, 1, 1
	o.MaxRemuxJobs, o.MaxRemuxUserJobs, o.MaxRemuxSessionJobs = 3, 2, 2
	o.MaxQueueJobs, o.MaxUserQueueJobs, o.MaxSessionQueueJobs = 1, 1, 1
	o.MaxRetainedJobs = 16
	m := newTestManager(t, o)

	ctx := context.Background()
	// 1. Fill the sole transcode execution slot AND its entire queue.
	enc1, err := m.Ensure(ctx, remuxPoolEncodeSpec("u1", "a1", "enc-1"), managerTestInput(t))
	if err != nil {
		t.Fatalf("admit enc-1: %v", err)
	}
	select {
	case kind := <-started:
		if kind != "encode" {
			t.Fatalf("expected encode to start first, got %s", kind)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("enc-1 did not start")
	}
	enc2, err := m.Ensure(ctx, remuxPoolEncodeSpec("u2", "a2", "enc-2"), managerTestInput(t))
	if err != nil {
		t.Fatalf("admit queued enc-2: %v", err)
	}
	if _, err := m.Ensure(ctx, remuxPoolEncodeSpec("u3", "a3", "enc-3"), managerTestInput(t)); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy when transcode pool+queue is full, got %v", err)
	}

	// 2. While transcoding is completely saturated, 3 remux jobs (including 2 for
	// the SAME user/session as enc-1) must admit and start immediately.
	remuxSpecs := []Spec{
		remuxPoolCopySpec("u1", "a1", "remux-1"),
		remuxPoolCopySpec("u1", "a1", "remux-2"),
		remuxPoolCopySpec("u2", "a2", "remux-3"),
	}
	remuxRecords := make([]Record, 0, len(remuxSpecs))
	for i, spec := range remuxSpecs {
		rec, err := m.Ensure(ctx, spec, managerTestInput(t))
		if err != nil {
			t.Fatalf("admit remux-%d while transcode saturated: %v", i+1, err)
		}
		remuxRecords = append(remuxRecords, rec)
	}
	for i := range remuxSpecs {
		select {
		case kind := <-started:
			if kind != "remux" {
				t.Fatalf("expected remux #%d to start, got %s", i+1, kind)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("remux #%d was blocked by saturated transcode pool", i+1)
		}
	}

	// Verify pool-separated metrics while 1 encode + 3 remux are simultaneously running.
	metrics := m.Metrics()
	if metrics != (Metrics{Running: 1, Hardware: 0, Software: 1, MaxJobs: 1, RemuxRunning: 3, MaxRemuxJobs: 3}) {
		t.Fatalf("unexpected split-pool metrics: %+v", metrics)
	}

	// 4th remux job should queue (MaxRemuxJobs=3) without failing admission.
	remux4, err := m.Ensure(ctx, remuxPoolCopySpec("u3", "a3", "remux-4"), managerTestInput(t))
	if err != nil {
		t.Fatalf("admit queued remux-4: %v", err)
	}
	// 5th remux job exceeds MaxRemuxJobs(3) + MaxQueueJobs(1) = 4 -> ErrBusy.
	if _, err := m.Ensure(ctx, remuxPoolCopySpec("u4", "a4", "remux-5"), managerTestInput(t)); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy when remux pool+queue is full, got %v", err)
	}

	// 3. Release remux first, confirm queued remux-4 runs and completes while enc-1 is still running.
	close(releaseRemux)
	select {
	case kind := <-started:
		if kind != "remux" {
			t.Fatalf("expected queued remux-4 to launch, got %s", kind)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued remux-4 did not launch after remux slots freed")
	}
	for _, rec := range append(remuxRecords, remux4) {
		finished := managerTestWaitFinished(t, m, rec.ID)
		if finished.State != "completed" {
			t.Fatalf("remux job %s state = %s, want completed", rec.ID, finished.State)
		}
	}

	// Release transcode jobs and verify every pool counter drains back to zero.
	close(releaseTranscode)
	select {
	case kind := <-started:
		if kind != "encode" {
			t.Fatalf("expected queued enc-2 to launch, got %s", kind)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued enc-2 did not launch")
	}
	for _, rec := range []Record{enc1, enc2} {
		finished := managerTestWaitFinished(t, m, rec.ID)
		if finished.State != "completed" {
			t.Fatalf("encode job %s state = %s, want completed", rec.ID, finished.State)
		}
	}

	m.mu.Lock()
	clean := m.running == 0 && m.runningRemux == 0 &&
		len(m.runningUsers) == 0 && len(m.runningAuth) == 0 &&
		len(m.runningRemuxUsers) == 0 && len(m.runningRemuxAuth) == 0
	m.mu.Unlock()
	if !clean {
		t.Fatal("running pool counters did not drain cleanly to zero")
	}
	if got := m.Metrics(); got != (Metrics{MaxJobs: 1, MaxRemuxJobs: 3}) {
		t.Fatalf("unexpected drained metrics: %+v", got)
	}
}

func TestManagerSplitRemuxPoolNotBlockedByDiagnosticReservation(t *testing.T) {
	started := make(chan string, 4)
	release := make(chan struct{})
	o := managerTestOptions(t, func(ctx context.Context, _ string, dir string, _ *os.File, plan Plan, _ int, progress func(Progress)) (RunResult, error) {
		kind := "encode"
		if IsRemuxPlan(plan) {
			kind = "remux"
		}
		started <- kind
		select {
		case <-release:
		case <-ctx.Done():
			return RunResult{}, ctx.Err()
		}
		if err := publishManagerTestOutput(dir, 128); err != nil {
			return RunResult{}, err
		}
		progress(Progress{OutputTicks: 3 * ticksPerSecond, Bytes: 128, Ended: true})
		return RunResult{}, nil
	})
	o.MaxJobs, o.MaxUserJobs, o.MaxSessionJobs = 1, 1, 1
	o.MaxRemuxJobs, o.MaxRemuxUserJobs, o.MaxRemuxSessionJobs = 2, 2, 2
	m := newTestManager(t, o)

	releaseDiag, err := m.ReserveDiagnostic()
	if err != nil {
		t.Fatalf("ReserveDiagnostic: %v", err)
	}
	enc, err := m.Ensure(context.Background(), remuxPoolEncodeSpec("u1", "a1", "enc-diag"), managerTestInput(t))
	if err != nil {
		releaseDiag()
		t.Fatalf("admit enc-diag: %v", err)
	}
	remux, err := m.Ensure(context.Background(), remuxPoolCopySpec("u1", "a1", "remux-diag"), managerTestInput(t))
	if err != nil {
		releaseDiag()
		t.Fatalf("admit remux-diag: %v", err)
	}
	select {
	case kind := <-started:
		if kind != "remux" {
			releaseDiag()
			t.Fatalf("expected remux to bypass diagnostic reservation, got %s", kind)
		}
	case <-time.After(3 * time.Second):
		releaseDiag()
		t.Fatal("remux job was blocked by diagnostic reservation")
	}
	close(release)
	if finished := managerTestWaitFinished(t, m, remux.ID); finished.State != "completed" {
		releaseDiag()
		t.Fatalf("remux-diag state = %s, want completed", finished.State)
	}
	// Encode job must still be queued until diagnostic releases.
	if snap, err := m.Snapshot(enc.Spec.Scope, enc.ID); err != nil || snap.State != "queued" {
		releaseDiag()
		t.Fatalf("expected enc-diag to stay queued under diagnostic reservation, got state=%q err=%v", snap.State, err)
	}
	releaseDiag()
	if finished := managerTestWaitFinished(t, m, enc.ID); finished.State != "completed" {
		t.Fatalf("enc-diag state = %s, want completed", finished.State)
	}
}

func TestManagerCancelMatchingPlansStopsOnlyDisallowedJobs(t *testing.T) {
	started := make(chan string, 4)
	release := make(chan struct{})
	o := managerTestOptions(t, func(ctx context.Context, _ string, dir string, _ *os.File, plan Plan, _ int, progress func(Progress)) (RunResult, error) {
		kind := "video"
		if IsRemuxPlan(plan) {
			kind = "remux"
		}
		started <- kind
		select {
		case <-release:
		case <-ctx.Done():
			return RunResult{}, ctx.Err()
		}
		if err := publishManagerTestOutput(dir, 128); err != nil {
			return RunResult{}, err
		}
		progress(Progress{OutputTicks: 3 * ticksPerSecond, Bytes: 128, Ended: true})
		return RunResult{}, nil
	})
	o.MaxJobs, o.MaxUserJobs, o.MaxSessionJobs = 2, 2, 2
	o.MaxRemuxJobs, o.MaxRemuxUserJobs, o.MaxRemuxSessionJobs = 2, 2, 2
	m := newTestManager(t, o)

	enc, err := m.Ensure(context.Background(), remuxPoolEncodeSpec("u1", "a1", "enc-stop"), managerTestInput(t))
	if err != nil {
		t.Fatalf("admit video encode: %v", err)
	}
	remux, err := m.Ensure(context.Background(), remuxPoolCopySpec("u2", "a2", "remux-keep"), managerTestInput(t))
	if err != nil {
		t.Fatalf("admit remux: %v", err)
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("jobs did not start")
		}
	}

	// Cancel only video-encoding plans; remux must continue unaffected.
	m.CancelMatchingPlans(func(plan Plan) bool {
		return plan.VideoCodec != "" && plan.VideoCodec != "copy"
	})

	encFinished := managerTestWaitFinished(t, m, enc.ID)
	if encFinished.State != "cancelled" {
		t.Fatalf("video encode state = %s, want cancelled", encFinished.State)
	}
	if snap, err := m.Snapshot(remux.Spec.Scope, remux.ID); err != nil || snap.State != "running" {
		t.Fatalf("remux job was disturbed by video-only switch cancellation: state=%q err=%v", snap.State, err)
	}
	close(release)
	if remuxFinished := managerTestWaitFinished(t, m, remux.ID); remuxFinished.State != "completed" {
		t.Fatalf("remux state = %s, want completed", remuxFinished.State)
	}
}

func TestNormalizeManagerOptionsRemuxPoolValidation(t *testing.T) {
	base := func() Options {
		return Options{
			Root: "/tmp/goby-remux-opt-test", FFmpegPath: "/usr/bin/ffmpeg",
			Repository: &managerTestRepository{}, MaxJobs: 2, MaxRetainedJobs: 32,
		}
	}
	for _, tc := range []struct {
		name    string
		mutate  func(*Options)
		wantErr bool
		check   func(*testing.T, Options)
	}{
		{
			name:   "default zero shares MaxJobs pool",
			mutate: func(*Options) {},
			check: func(t *testing.T, o Options) {
				if o.MaxRemuxJobs != 0 || o.MaxRemuxUserJobs != 0 || o.MaxRemuxSessionJobs != 0 {
					t.Fatalf("unexpected shared-pool defaults: %+v", o)
				}
			},
		},
		{
			name:   "positive MaxRemuxJobs auto-populates user and session defaults",
			mutate: func(o *Options) { o.MaxRemuxJobs = 8 },
			check: func(t *testing.T, o Options) {
				if o.MaxRemuxUserJobs != 4 || o.MaxRemuxSessionJobs != 2 {
					t.Fatalf("unexpected remux defaults: user=%d session=%d", o.MaxRemuxUserJobs, o.MaxRemuxSessionJobs)
				}
			},
		},
		{
			name:   "small MaxRemuxJobs caps user and session defaults",
			mutate: func(o *Options) { o.MaxRemuxJobs = 1 },
			check: func(t *testing.T, o Options) {
				if o.MaxRemuxUserJobs != 1 || o.MaxRemuxSessionJobs != 1 {
					t.Fatalf("unexpected capped remux defaults: user=%d session=%d", o.MaxRemuxUserJobs, o.MaxRemuxSessionJobs)
				}
			},
		},
		{
			name:    "negative MaxRemuxJobs rejected",
			mutate:  func(o *Options) { o.MaxRemuxJobs = -1 },
			wantErr: true,
		},
		{
			name:    "MaxRemuxJobs above 64 rejected",
			mutate:  func(o *Options) { o.MaxRemuxJobs = 65 },
			wantErr: true,
		},
		{
			name:    "MaxRemuxUserJobs set when MaxRemuxJobs is 0 rejected",
			mutate:  func(o *Options) { o.MaxRemuxUserJobs = 1 },
			wantErr: true,
		},
		{
			name:    "MaxRemuxUserJobs exceeding MaxRemuxJobs rejected",
			mutate:  func(o *Options) { o.MaxRemuxJobs = 2; o.MaxRemuxUserJobs = 3 },
			wantErr: true,
		},
		{
			name:    "MaxRemuxSessionJobs exceeding MaxRemuxJobs rejected",
			mutate:  func(o *Options) { o.MaxRemuxJobs = 2; o.MaxRemuxSessionJobs = 3 },
			wantErr: true,
		},
		{
			name:    "MaxRetainedJobs smaller than MaxJobs+MaxRemuxJobs rejected",
			mutate:  func(o *Options) { o.MaxJobs = 2; o.MaxRemuxJobs = 8; o.MaxRetainedJobs = 9 },
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := base()
			tc.mutate(&o)
			got, err := normalizeManagerOptions(o)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidOptions) {
					t.Fatalf("expected ErrInvalidOptions, got %v (%s)", err, fmt.Sprintf("%+v", got))
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.check != nil {
				tc.check(t, got)
			}
		})
	}
}
