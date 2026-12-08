package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/workerproto"
	"github.com/moooyo/goby/internal/workerruntime"
)

type mockRemoteJobExecutor struct {
	fn func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error
}

func (m *mockRemoteJobExecutor) Execute(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
	return m.fn(ctx, req, artifactDir, progress)
}

type testRemoteWorkerNode struct {
	id        string
	server    *workerruntime.Server
	httpSrv   *httptest.Server
	caps      workerproto.HardwareCapabilities
}

func newTestRemoteDispatchServer(t *testing.T, secret string) (*Server, *workerproto.Signer) {
	t.Helper()
	srv, signer := newRemoteWorkerTestServer(t, secret, 30*time.Second, nil)
	tickets, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner: %v", err)
	}
	srv.mediaTickets = tickets
	return srv, signer
}

func startTestRemoteWorkerNode(
	t *testing.T,
	srv *Server,
	signer *workerproto.Signer,
	workerID string,
	caps workerproto.HardwareCapabilities,
	execFn func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error,
) *testRemoteWorkerNode {
	t.Helper()

	workerSrv, err := workerruntime.NewServer(workerruntime.ServerConfig{
		WorkerID:     workerID,
		Signer:       signer,
		Executor:     &mockRemoteJobExecutor{fn: execFn},
		Capabilities: caps,
		WorkDir:      t.TempDir(),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("workerruntime.NewServer(%s): %v", workerID, err)
	}

	ts := httptest.NewServer(workerSrv)
	t.Cleanup(func() {
		workerSrv.CleanupAllLeases()
		ts.Close()
	})

	if srv != nil && srv.remoteWorkers != nil && srv.remoteWorkers.registry != nil {
		err := srv.remoteWorkers.registry.Register(workerproto.WorkerRegistration{
			ProtocolVersion: workerproto.ProtocolVersion,
			WorkerID:        workerID,
			BaseURL:         ts.URL,
			Capabilities:    caps,
			RegisteredAt:    time.Now().UTC(),
		})
		if err != nil {
			t.Fatalf("registry.Register(%s): %v", workerID, err)
		}
	}

	return &testRemoteWorkerNode{
		id:      workerID,
		server:  workerSrv,
		httpSrv: ts,
		caps:    caps,
	}
}

func workerSnapshotByID(t *testing.T, srv *Server, workerID string) workerproto.WorkerSnapshot {
	t.Helper()
	for _, snap := range srv.remoteWorkers.registry.Snapshot() {
		if snap.WorkerID == workerID {
			return snap
		}
	}
	t.Fatalf("worker %q not found in registry", workerID)
	return workerproto.WorkerSnapshot{}
}

func TestRemoteWorkerDispatchEndToEnd(t *testing.T) {
	srv, signer := newTestRemoteDispatchServer(t, testWorkerSharedSecret)

	expectedBytes := []byte("fmp4-remote-transcode-artifact-payload-0123456789")
	progressGate := make(chan struct{})
	progressReached := make(chan struct{})

	var (
		capturedMu  sync.Mutex
		capturedReq workerproto.JobDispatchRequest
	)

	caps := workerproto.HardwareCapabilities{
		Backends:         []string{workerproto.BackendVAAPI, workerproto.BackendSoftware},
		Encoders:         []string{"h264_vaapi", "libx264"},
		Decoders:         []string{"h264", "hevc"},
		MaxEncodeSlots:   2,
		MaxAnalysisSlots: 2,
	}

	node := startTestRemoteWorkerNode(t, srv, signer, "worker-vaapi-1", caps, func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
		capturedMu.Lock()
		capturedReq = req
		capturedMu.Unlock()

		progress(42.5)
		close(progressReached)

		select {
		case <-progressGate:
		case <-ctx.Done():
			return ctx.Err()
		}

		if err := os.WriteFile(filepath.Join(artifactDir, "output.mp4"), expectedBytes, 0600); err != nil {
			return err
		}
		progress(100)
		return nil
	})

	if !srv.HasEligibleRemoteWorker(workerproto.DispatchRequirements{
		Kind:            workerproto.JobKindTranscode,
		RequiredBackend: workerproto.BackendVAAPI,
		RequiredEncoder: "h264_vaapi",
	}) {
		t.Fatal("HasEligibleRemoteWorker() = false, want true for matching VA-API worker")
	}
	if srv.HasEligibleRemoteWorker(workerproto.DispatchRequirements{
		Kind:            workerproto.JobKindTranscode,
		RequiredBackend: workerproto.BackendNVENC,
	}) {
		t.Fatal("HasEligibleRemoteWorker() = true, want false for unavailable NVENC backend")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	handle, err := srv.DispatchRemoteJob(ctx, RemoteJobRequest{
		JobKind:          workerproto.JobKindTranscode,
		ItemID:           "item-42",
		MediaSourcePath:  "/emby/Videos/item-42/stream?Static=true&api_key=secret-user-key&X-Emby-Token=secret-bearer",
		SourceBaseURL:    "http://goby-dataplane.internal:8096",
		SessionID:        "sess-e2e-1",
		UserID:           "user-e2e-1",
		RequiredBackends: []string{workerproto.BackendVAAPI},
		RequiredEncoders: []string{"h264_vaapi"},
		RequiredDecoders: []string{"hevc"},
		PlanJSON:         json.RawMessage(`{"container":"fmp4","video_codec":"h264","output_filename":"output.mp4"}`),
		TicketTTL:        5 * time.Minute,
		PollInterval:     15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("DispatchRemoteJob: %v", err)
	}
	if handle.WorkerID != node.id {
		t.Fatalf("handle.WorkerID = %q, want %q", handle.WorkerID, node.id)
	}
	if handle.LeaseID == "" {
		t.Fatal("handle.LeaseID is empty")
	}

	// Slot must be reserved while job is in flight.
	if snap := workerSnapshotByID(t, srv, node.id); snap.ReservedEncode != 1 {
		t.Fatalf("ReservedEncode in-flight = %d, want 1", snap.ReservedEncode)
	}

	var (
		progressMu       sync.Mutex
		observedStates   []workerproto.JobState
		sawIntermediate  bool
		gateReleasedOnce sync.Once
	)

	waitDone := make(chan struct{})
	var (
		finalStatus workerproto.JobStatusResponse
		waitErr     error
	)
	go func() {
		defer close(waitDone)
		finalStatus, waitErr = handle.Wait(ctx, func(st workerproto.JobStatusResponse) {
			progressMu.Lock()
			observedStates = append(observedStates, st.State)
			if st.State == workerproto.JobStateRunning && st.ProgressPercent >= 40 && st.ProgressPercent < 100 {
				sawIntermediate = true
				gateReleasedOnce.Do(func() { close(progressGate) })
			}
			progressMu.Unlock()
		})
	}()

	select {
	case <-progressReached:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for worker executor to report progress: %v", ctx.Err())
	}

	<-waitDone
	if waitErr != nil {
		t.Fatalf("handle.Wait: %v", waitErr)
	}
	if finalStatus.State != workerproto.JobStateCompleted {
		t.Fatalf("final status state = %q, want %q", finalStatus.State, workerproto.JobStateCompleted)
	}
	if finalStatus.ProgressPercent != 100 {
		t.Fatalf("final progress = %v, want 100", finalStatus.ProgressPercent)
	}

	progressMu.Lock()
	if !sawIntermediate {
		t.Fatalf("expected intermediate progress callback, observed states = %v", observedStates)
	}
	progressMu.Unlock()

	// Verify signed SourceURL and ?goby_ticket claims received by the worker.
	capturedMu.Lock()
	gotReq := capturedReq
	capturedMu.Unlock()

	if strings.Contains(strings.ToLower(gotReq.SourceURL), "api_key") ||
		strings.Contains(strings.ToLower(gotReq.SourceURL), "x-emby-token") ||
		strings.Contains(gotReq.SourceURL, "secret-user-key") ||
		strings.Contains(gotReq.SourceURL, "secret-bearer") {
		t.Fatalf("SourceURL leaked credential query parameter: %q", gotReq.SourceURL)
	}

	parsedSource, err := url.Parse(gotReq.SourceURL)
	if err != nil {
		t.Fatalf("url.Parse(SourceURL): %v", err)
	}
	if parsedSource.Path != "/emby/Videos/item-42/stream" {
		t.Fatalf("SourceURL path = %q, want /emby/Videos/item-42/stream", parsedSource.Path)
	}
	if parsedSource.Query().Get("Static") != "true" {
		t.Fatalf("SourceURL query lost Static=true: %q", parsedSource.RawQuery)
	}
	ticket := parsedSource.Query().Get(MediaTicketQueryParam)
	if ticket == "" {
		t.Fatalf("SourceURL missing %s query parameter: %q", MediaTicketQueryParam, gotReq.SourceURL)
	}
	if gotReq.SourceTicket != ticket {
		t.Fatalf("SourceTicket = %q, want same ticket as query param %q", gotReq.SourceTicket, ticket)
	}
	claims, err := srv.mediaTickets.VerifyPath(ticket, parsedSource.Path, time.Now().UTC())
	if err != nil {
		t.Fatalf("mediaTickets.VerifyPath failed: %v", err)
	}
	if claims.ItemID != "item-42" || claims.SessionID != "sess-e2e-1" || claims.UserID != "user-e2e-1" {
		t.Fatalf("unexpected media ticket claims: %+v", claims)
	}

	// Verify artifact discovery and exact byte download.
	artifacts := handle.Artifacts()
	if len(artifacts) != 1 || artifacts[0] != "output.mp4" {
		t.Fatalf("handle.Artifacts() = %v, want [output.mp4]", artifacts)
	}
	if res := handle.Result(); res.WorkerID != node.id || res.LeaseID != handle.LeaseID || len(res.Artifacts) != 1 {
		t.Fatalf("unexpected handle.Result(): %+v", res)
	}

	var buf bytes.Buffer
	n, err := handle.FetchArtifact(ctx, "output.mp4", &buf)
	if err != nil {
		t.Fatalf("FetchArtifact: %v", err)
	}
	if n != int64(len(expectedBytes)) || !bytes.Equal(buf.Bytes(), expectedBytes) {
		t.Fatalf("FetchArtifact wrote %d bytes %q, want %d bytes %q", n, buf.Bytes(), len(expectedBytes), expectedBytes)
	}

	if _, err := handle.FetchArtifact(ctx, "../escape.mp4", &buf); !errors.Is(err, ErrRemoteArtifactInvalidName) {
		t.Fatalf("FetchArtifact traversal err = %v, want ErrRemoteArtifactInvalidName", err)
	}

	// Cleanup must delete remote lease and keep slot count strictly at 0.
	if err := handle.Cleanup(ctx); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	// Second Cleanup call is idempotent.
	if err := handle.Cleanup(ctx); err != nil {
		t.Fatalf("second Cleanup: %v", err)
	}

	snap := workerSnapshotByID(t, srv, node.id)
	if snap.ReservedEncode != 0 || snap.ReservedAnalysis != 0 {
		t.Fatalf("registry reserved slots after cleanup = (%d, %d), want (0, 0)", snap.ReservedEncode, snap.ReservedAnalysis)
	}

	// Confirm remote worker deleted the lease.
	_, pollErr := handle.Client.PollJob(ctx, snap, handle.LeaseID)
	var httpErr *workerproto.HTTPError
	if !errors.As(pollErr, &httpErr) || httpErr.StatusCode != http.StatusNotFound {
		t.Fatalf("PollJob after Cleanup = %v, want HTTP 404", pollErr)
	}
}

func TestRemoteWorkerDispatchMidFlightCancel(t *testing.T) {
	srv, signer := newTestRemoteDispatchServer(t, testWorkerSharedSecret)

	started := make(chan struct{})
	execCanceled := make(chan struct{})

	caps := workerproto.HardwareCapabilities{
		Backends:         []string{workerproto.BackendSoftware},
		Encoders:         []string{"libx264"},
		MaxEncodeSlots:   2,
		MaxAnalysisSlots: 1,
	}

	node := startTestRemoteWorkerNode(t, srv, signer, "worker-cancel-1", caps, func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
		progress(15)
		close(started)
		<-ctx.Done()
		close(execCanceled)
		return ctx.Err()
	})

	dispatchCtx, dispatchCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dispatchCancel()

	handle, err := srv.DispatchRemoteJob(dispatchCtx, RemoteJobRequest{
		JobKind:         workerproto.JobKindTranscode,
		ItemID:          "item-cancel",
		MediaSourcePath: "/emby/Videos/item-cancel/stream",
		SourceBaseURL:   "http://goby-dataplane.internal:8096",
		SessionID:       "sess-cancel",
		UserID:          "user-cancel",
		PollInterval:    15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("DispatchRemoteJob: %v", err)
	}

	if snap := workerSnapshotByID(t, srv, node.id); snap.ReservedEncode != 1 {
		t.Fatalf("ReservedEncode in-flight = %d, want 1", snap.ReservedEncode)
	}

	waitCtx, cancelWait := context.WithCancel(context.Background())
	waitDone := make(chan error, 1)
	go func() {
		_, err := handle.Wait(waitCtx, nil)
		waitDone <- err
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker job to start")
	}

	cancelWait()

	select {
	case err := <-waitDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Wait to return after cancellation")
	}

	select {
	case <-execCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("remote worker executor did not receive cancellation")
	}

	// Registry slot count must have returned to 0 immediately.
	snap := workerSnapshotByID(t, srv, node.id)
	if snap.ReservedEncode != 0 {
		t.Fatalf("ReservedEncode after cancel = %d, want 0", snap.ReservedEncode)
	}

	// Verify remote worker reports canceled state before cleanup.
	remoteStatus, err := handle.Client.PollJob(dispatchCtx, snap, handle.LeaseID)
	if err != nil {
		t.Fatalf("PollJob after cancel: %v", err)
	}
	if remoteStatus.State != workerproto.JobStateCanceled {
		t.Fatalf("remote lease state = %q, want %q", remoteStatus.State, workerproto.JobStateCanceled)
	}

	if err := handle.Cleanup(dispatchCtx); err != nil {
		t.Fatalf("Cleanup after cancel: %v", err)
	}
}

func TestRemoteWorkerDispatchCapabilityMismatchAndSaturation(t *testing.T) {
	srv, signer := newTestRemoteDispatchServer(t, testWorkerSharedSecret)

	releaseEncode := make(chan struct{})
	encodeStarted := make(chan struct{})

	caps := workerproto.HardwareCapabilities{
		Backends:         []string{workerproto.BackendVAAPI, workerproto.BackendSoftware},
		Encoders:         []string{"h264_vaapi"},
		Decoders:         []string{"h264"},
		MaxEncodeSlots:   1,
		MaxAnalysisSlots: 1,
	}

	node := startTestRemoteWorkerNode(t, srv, signer, "worker-cap-1", caps, func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
		if req.Kind == workerproto.JobKindAnalysis {
			return os.WriteFile(filepath.Join(artifactDir, "analysis.json"), []byte(`{"ok":true}`), 0600)
		}
		select {
		case <-encodeStarted:
		default:
			close(encodeStarted)
		}
		select {
		case <-releaseEncode:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Backend mismatch.
	_, err := srv.DispatchRemoteJob(ctx, RemoteJobRequest{
		JobKind:          workerproto.JobKindTranscode,
		ItemID:           "item-mismatch-1",
		MediaSourcePath:  "/emby/Videos/item-mismatch-1/stream",
		SourceBaseURL:    "http://goby-dataplane.internal:8096",
		RequiredBackends: []string{workerproto.BackendNVENC},
	})
	if !errors.Is(err, ErrNoRemoteWorkerAvailable) || !errors.Is(err, workerproto.ErrNoEligibleWorker) {
		t.Fatalf("backend mismatch err = %v, want ErrNoRemoteWorkerAvailable wrapping ErrNoEligibleWorker", err)
	}

	// 2. Encoder mismatch.
	_, err = srv.DispatchRemoteJob(ctx, RemoteJobRequest{
		JobKind:          workerproto.JobKindTranscode,
		ItemID:           "item-mismatch-2",
		MediaSourcePath:  "/emby/Videos/item-mismatch-2/stream",
		SourceBaseURL:    "http://goby-dataplane.internal:8096",
		RequiredEncoders: []string{"av1_vaapi"},
	})
	if !errors.Is(err, ErrNoRemoteWorkerAvailable) || !errors.Is(err, workerproto.ErrNoEligibleWorker) {
		t.Fatalf("encoder mismatch err = %v, want ErrNoRemoteWorkerAvailable", err)
	}

	// 3. Decoder mismatch.
	_, err = srv.DispatchRemoteJob(ctx, RemoteJobRequest{
		JobKind:          workerproto.JobKindTranscode,
		ItemID:           "item-mismatch-3",
		MediaSourcePath:  "/emby/Videos/item-mismatch-3/stream",
		SourceBaseURL:    "http://goby-dataplane.internal:8096",
		RequiredDecoders: []string{"av1"},
	})
	if !errors.Is(err, ErrNoRemoteWorkerAvailable) || !errors.Is(err, workerproto.ErrNoEligibleWorker) {
		t.Fatalf("decoder mismatch err = %v, want ErrNoRemoteWorkerAvailable", err)
	}

	if snap := workerSnapshotByID(t, srv, node.id); snap.ReservedEncode != 0 || snap.ReservedAnalysis != 0 {
		t.Fatalf("mismatched dispatches leaked slots: (%d, %d)", snap.ReservedEncode, snap.ReservedAnalysis)
	}

	// 4. Fill the single transcode slot.
	h1, err := srv.DispatchRemoteJob(ctx, RemoteJobRequest{
		JobKind:          workerproto.JobKindTranscode,
		ItemID:           "item-slot-1",
		MediaSourcePath:  "/emby/Videos/item-slot-1/stream",
		SourceBaseURL:    "http://goby-dataplane.internal:8096",
		RequiredBackends: []string{workerproto.BackendVAAPI},
		RequiredEncoders: []string{"h264_vaapi"},
		RequiredDecoders: []string{"h264"},
		PollInterval:     15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("first DispatchRemoteJob: %v", err)
	}
	<-encodeStarted

	if srv.HasEligibleRemoteWorker(workerproto.DispatchRequirements{Kind: workerproto.JobKindTranscode}) {
		t.Fatal("HasEligibleRemoteWorker(transcode) = true while saturated, want false")
	}
	if !srv.HasEligibleRemoteWorker(workerproto.DispatchRequirements{Kind: workerproto.JobKindAnalysis}) {
		t.Fatal("HasEligibleRemoteWorker(analysis) = false while analysis slot is free, want true")
	}

	// 5. Second transcode job must fail cleanly with ErrNoRemoteWorkerAvailable.
	_, err = srv.DispatchRemoteJob(ctx, RemoteJobRequest{
		JobKind:         workerproto.JobKindTranscode,
		ItemID:          "item-slot-2",
		MediaSourcePath: "/emby/Videos/item-slot-2/stream",
		SourceBaseURL:   "http://goby-dataplane.internal:8096",
	})
	if !errors.Is(err, ErrNoRemoteWorkerAvailable) {
		t.Fatalf("saturated DispatchRemoteJob err = %v, want ErrNoRemoteWorkerAvailable", err)
	}

	// 6. Analysis job uses the independent analysis slot pool and releases cleanly.
	hAna, err := srv.DispatchRemoteJob(ctx, RemoteJobRequest{
		JobKind:         workerproto.JobKindAnalysis,
		ItemID:          "item-analysis-1",
		MediaSourcePath: "/emby/Videos/item-analysis-1/stream",
		SourceBaseURL:   "http://goby-dataplane.internal:8096",
		PollInterval:    15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("analysis DispatchRemoteJob: %v", err)
	}
	stAna, err := hAna.Wait(ctx, nil)
	if err != nil || stAna.State != workerproto.JobStateCompleted {
		t.Fatalf("analysis Wait = (%+v, %v), want completed", stAna, err)
	}
	if err := hAna.Cleanup(ctx); err != nil {
		t.Fatalf("analysis Cleanup: %v", err)
	}
	if snap := workerSnapshotByID(t, srv, node.id); snap.ReservedAnalysis != 0 || snap.ReservedEncode != 1 {
		t.Fatalf("slots after analysis cleanup = (enc=%d, ana=%d), want (1, 0)", snap.ReservedEncode, snap.ReservedAnalysis)
	}

	// 7. Release first transcode job and confirm slot count returns to 0.
	close(releaseEncode)
	st1, err := h1.Wait(ctx, nil)
	if err != nil || st1.State != workerproto.JobStateCompleted {
		t.Fatalf("h1.Wait = (%+v, %v), want completed", st1, err)
	}
	if err := h1.Cleanup(ctx); err != nil {
		t.Fatalf("h1.Cleanup: %v", err)
	}
	if snap := workerSnapshotByID(t, srv, node.id); snap.ReservedEncode != 0 || snap.ReservedAnalysis != 0 {
		t.Fatalf("slots after h1 cleanup = (%d, %d), want (0, 0)", snap.ReservedEncode, snap.ReservedAnalysis)
	}
}

func TestRemoteWorkerDispatchDisabledMode(t *testing.T) {
	srv, _ := newTestRemoteDispatchServer(t, "")
	if srv.HasEligibleRemoteWorker(workerproto.DispatchRequirements{Kind: workerproto.JobKindTranscode}) {
		t.Fatal("HasEligibleRemoteWorker() = true in disabled mode, want false")
	}
	_, err := srv.DispatchRemoteJob(context.Background(), RemoteJobRequest{
		JobKind:         workerproto.JobKindTranscode,
		ItemID:          "item-1",
		MediaSourcePath: "/emby/Videos/item-1/stream",
		SourceBaseURL:   "http://goby-dataplane.internal:8096",
	})
	if !errors.Is(err, ErrRemoteWorkersDisabled) {
		t.Fatalf("disabled DispatchRemoteJob err = %v, want ErrRemoteWorkersDisabled", err)
	}
}

func TestRemoteWorkerDispatchErrorAndJobFailureReleaseSlots(t *testing.T) {
	srv, signer := newTestRemoteDispatchServer(t, testWorkerSharedSecret)

	caps := workerproto.HardwareCapabilities{
		Backends:         []string{workerproto.BackendSoftware},
		Encoders:         []string{"libx264"},
		MaxEncodeSlots:   2,
		MaxAnalysisSlots: 1,
	}

	node := startTestRemoteWorkerNode(t, srv, signer, "worker-err-1", caps, func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
		return workerruntime.ErrExecutionFailed
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Draining worker rejects SubmitJob with 503 -> slot must be released immediately.
	node.server.SetDraining(true)
	_, err := srv.DispatchRemoteJob(ctx, RemoteJobRequest{
		JobKind:         workerproto.JobKindTranscode,
		ItemID:          "item-draining",
		MediaSourcePath: "/emby/Videos/item-draining/stream",
		SourceBaseURL:   "http://goby-dataplane.internal:8096",
	})
	var httpErr *workerproto.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("draining SubmitJob err = %v, want HTTP 503", err)
	}
	if snap := workerSnapshotByID(t, srv, node.id); snap.ReservedEncode != 0 {
		t.Fatalf("ReservedEncode after failed SubmitJob = %d, want 0", snap.ReservedEncode)
	}

	// Re-enable worker and verify failed execution releases slot cleanly.
	node.server.SetDraining(false)
	handle, err := srv.DispatchRemoteJob(ctx, RemoteJobRequest{
		JobKind:         workerproto.JobKindTranscode,
		ItemID:          "item-fail",
		MediaSourcePath: "/emby/Videos/item-fail/stream",
		SourceBaseURL:   "http://goby-dataplane.internal:8096",
		PollInterval:    15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("DispatchRemoteJob: %v", err)
	}
	status, err := handle.Wait(ctx, nil)
	if err != nil {
		t.Fatalf("Wait on failing job: %v", err)
	}
	if status.State != workerproto.JobStateFailed || status.ErrorCode != "execution_failed" {
		t.Fatalf("failed job status = %+v, want state=failed error_code=execution_failed", status)
	}
	if snap := workerSnapshotByID(t, srv, node.id); snap.ReservedEncode != 0 {
		t.Fatalf("ReservedEncode after failed job = %d, want 0", snap.ReservedEncode)
	}
	if err := handle.Cleanup(ctx); err != nil {
		t.Fatalf("Cleanup after failed job: %v", err)
	}
}

func TestRemoteWorkerDispatchConcurrentLoadBalancing(t *testing.T) {
	srv, signer := newTestRemoteDispatchServer(t, testWorkerSharedSecret)

	const (
		slotsPerWorker = 4
		totalJobs      = 8
	)

	var (
		w1Count atomic.Int64
		w2Count atomic.Int64
	)

	caps := workerproto.HardwareCapabilities{
		Backends:         []string{workerproto.BackendVAAPI, workerproto.BackendSoftware},
		Encoders:         []string{"h264_vaapi", "libx264"},
		Decoders:         []string{"h264"},
		MaxEncodeSlots:   slotsPerWorker,
		MaxAnalysisSlots: 2,
	}

	makeExec := func(workerID string, counter *atomic.Int64) func(context.Context, workerproto.JobDispatchRequest, string, func(float64)) error {
		return func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
			counter.Add(1)
			progress(50)
			select {
			case <-time.After(35 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
			payload := []byte(workerID + ":" + req.ItemID + ":" + req.LeaseID)
			if err := os.WriteFile(filepath.Join(artifactDir, "result.bin"), payload, 0600); err != nil {
				return err
			}
			progress(100)
			return nil
		}
	}

	node1 := startTestRemoteWorkerNode(t, srv, signer, "worker-pool-1", caps, makeExec("worker-pool-1", &w1Count))
	node2 := startTestRemoteWorkerNode(t, srv, signer, "worker-pool-2", caps, makeExec("worker-pool-2", &w2Count))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var (
		wg   sync.WaitGroup
		errs = make(chan error, totalJobs)
	)

	for i := 0; i < totalJobs; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			itemID := fmt.Sprintf("item-concurrent-%d", idx)
			handle, err := srv.DispatchRemoteJob(ctx, RemoteJobRequest{
				JobKind:          workerproto.JobKindTranscode,
				ItemID:           itemID,
				MediaSourcePath:  "/emby/Videos/" + itemID + "/stream",
				SourceBaseURL:    "http://goby-dataplane.internal:8096",
				SessionID:        fmt.Sprintf("sess-%d", idx),
				UserID:           "user-concurrent",
				RequiredBackends: []string{workerproto.BackendVAAPI},
				RequiredEncoders: []string{"h264_vaapi"},
				PollInterval:     15 * time.Millisecond,
			})
			if err != nil {
				errs <- fmt.Errorf("job %d dispatch: %w", idx, err)
				return
			}
			defer func() {
				if cleanErr := handle.Cleanup(ctx); cleanErr != nil {
					errs <- fmt.Errorf("job %d cleanup: %w", idx, cleanErr)
				}
			}()

			status, err := handle.Wait(ctx, nil)
			if err != nil {
				errs <- fmt.Errorf("job %d wait: %w", idx, err)
				return
			}
			if status.State != workerproto.JobStateCompleted {
				errs <- fmt.Errorf("job %d state = %q, want completed", idx, status.State)
				return
			}

			var out bytes.Buffer
			if _, err := handle.FetchArtifact(ctx, "result.bin", &out); err != nil {
				errs <- fmt.Errorf("job %d fetch artifact: %w", idx, err)
				return
			}
			want := handle.WorkerID + ":" + itemID + ":" + handle.LeaseID
			if out.String() != want {
				errs <- fmt.Errorf("job %d artifact = %q, want %q", idx, out.String(), want)
				return
			}
		}(i)
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}

	c1, c2 := w1Count.Load(), w2Count.Load()
	if c1 == 0 || c2 == 0 || c1+c2 != totalJobs {
		t.Fatalf("expected balanced concurrent execution across both workers, got worker-1=%d worker-2=%d", c1, c2)
	}

	for _, node := range []*testRemoteWorkerNode{node1, node2} {
		snap := workerSnapshotByID(t, srv, node.id)
		if snap.ReservedEncode != 0 || snap.ReservedAnalysis != 0 {
			t.Fatalf("worker %s leaked registry slots: enc=%d ana=%d", node.id, snap.ReservedEncode, snap.ReservedAnalysis)
		}
		enc, ana := node.server.ActiveSlots()
		if enc != 0 || ana != 0 {
			t.Fatalf("worker %s leaked runtime slots: enc=%d ana=%d", node.id, enc, ana)
		}
	}
}
