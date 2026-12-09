package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/catalogindex"
	"github.com/moooyo/goby/internal/config"
)

func TestAdminObservabilityRuntimeUnauthorized(t *testing.T) {
	srv := &Server{
		log:           testDiscardLogger(),
		version:       "test-runtime",
		streamSlots:   make(chan struct{}, defaultStreamSlotLimit),
		subtitleSlots: make(chan struct{}, defaultSubtitleSlotLimit),
		observability: newObservabilityRuntime(),
	}
	handler := srv.Handler()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/v1/observability/runtime", nil)
	handler.ServeHTTP(rec, req)

	expectStatus(t, rec, http.StatusUnauthorized)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

func TestAdminObservabilityRuntimeRejectsQueryParameters(t *testing.T) {
	srv := &Server{
		log:           testDiscardLogger(),
		observability: newObservabilityRuntime(),
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/v1/observability/runtime?unexpected=1", nil)
	srv.adminObservabilityRuntime(rec, req)

	expectAPIError(t, rec, http.StatusBadRequest, "invalid_query", false)
}

func TestAdminObservabilityRuntimeRolesFieldsAndSecretRedaction(t *testing.T) {
	const (
		ticketSecret = "super-sensitive-media-ticket-secret-value-0123456789"
		workerSecret = "super-sensitive-remote-worker-secret-value-9876543210"
	)

	cases := []struct {
		name            string
		configuredRole  config.NodeRole
		wantRole        string
		wantControl     bool
		wantDataPlane   bool
		withSecrets     bool
		withSubsystems  bool
		disablePipeEnv  bool
		disableOffload  bool
		disableCQRS     bool
		wantPipeEnabled bool
		wantOffEnabled  bool
	}{
		{
			name:            "default all role with active subsystems and secrets configured",
			configuredRole:  "",
			wantRole:        "all",
			wantControl:     true,
			wantDataPlane:   true,
			withSecrets:     true,
			withSubsystems:  true,
			wantPipeEnabled: true,
			wantOffEnabled:  true,
		},
		{
			name:            "explicit all role with pipe and offload env disabled",
			configuredRole:  config.NodeRoleAll,
			wantRole:        "all",
			wantControl:     true,
			wantDataPlane:   true,
			withSecrets:     true,
			withSubsystems:  true,
			disablePipeEnv:  true,
			disableOffload:  true,
			disableCQRS:     true,
			wantPipeEnabled: false,
			wantOffEnabled:  false,
		},
		{
			name:            "control role without remote workers or shared media ticket secret",
			configuredRole:  config.NodeRoleControl,
			wantRole:        "control",
			wantControl:     true,
			wantDataPlane:   false,
			withSecrets:     false,
			withSubsystems:  true,
			wantPipeEnabled: true,
			wantOffEnabled:  false,
		},
		{
			name:            "dataplane role with shared secrets and metrics",
			configuredRole:  config.NodeRoleDataPlane,
			wantRole:        "dataplane",
			wantControl:     false,
			wantDataPlane:   true,
			withSecrets:     true,
			withSubsystems:  true,
			wantPipeEnabled: true,
			wantOffEnabled:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disablePipeEnv {
				t.Setenv(hlsPipeFMP4EnvVar, "0")
			} else {
				t.Setenv(hlsPipeFMP4EnvVar, "")
			}
			if tc.disableOffload {
				t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "off")
			} else {
				t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "")
			}
			t.Setenv(cqrsEnvIndexEnabled, "")

			cfg := config.Config{NodeRole: tc.configuredRole}
			var rw *remoteWorkerRuntime
			if tc.withSecrets {
				cfg.MediaTicketSecret = ticketSecret
				cfg.WorkerSharedSecret = workerSecret
				var err error
				rw, err = newRemoteWorkerRuntime(workerSecret)
				if err != nil {
					t.Fatalf("newRemoteWorkerRuntime: %v", err)
				}
			}

			var cqrs *cqrsRuntime
			var hls *hlsRuntime
			if tc.withSubsystems {
				cqrs = newCQRSRuntime(context.Background(), nil, nil, testDiscardLogger())
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					_ = cqrs.Close(ctx)
				})
				cqrs.Rebuild([]catalogindex.ItemRecord{
					{ID: "movie-1", LibraryID: "lib-1", ParentID: "lib-1", Type: "Movie", Name: "Blade Runner", Playable: true},
					{ID: "movie-2", LibraryID: "lib-1", ParentID: "lib-1", Type: "Movie", Name: "Arrival", Playable: true},
				}, 42)
				cqrs.hits.Store(19)
				cqrs.fallbacks.Store(3)
				cqrs.userSeeds.Store(5)
				cqrs.notifyReceived.Store(11)
				cqrs.notifyPublished.Store(7)
				cqrs.notifyErrors.Store(1)
				cqrs.engine.SeedUser("user-1", []catalogindex.UserItemState{
					{ItemID: "movie-1", Played: true},
				})
				if tc.disableCQRS {
					cqrs.SetDisabled(true)
				}

				pipe := newHLSPipeFMP4Runtime()
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					_ = pipe.Close(ctx)
				})
				pipe.sessionsStarted.Store(14)
				pipe.sessionsActive.Store(2)
				pipe.initServed.Store(18)
				pipe.segmentsServed.Store(240)
				pipe.fallbacks.Store(4)
				pipe.bytesServed.Store(98765432)

				remote := newHLSRemoteWorkerRuntime()
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					_ = remote.Close(ctx)
				})
				remote.dispatched.Store(9)
				remote.active.Store(1)
				remote.artifactsServed.Store(63)
				remote.fallbacks.Store(2)
				remote.errors.Store(1)

				hls = &hlsRuntime{
					pipeFMP4:     pipe,
					remoteWorker: remote,
				}
			}

			srv := &Server{
				cfg:           cfg,
				log:           testDiscardLogger(),
				cqrs:          cqrs,
				hls:           hls,
				remoteWorkers: rw,
				observability: newObservabilityRuntime(),
			}

			rec := httptest.NewRecorder()
			srv.writeAdminObservabilityRuntime(rec)
			expectStatus(t, rec, http.StatusOK)

			rawBody := rec.Body.String()
			for _, forbidden := range []string{ticketSecret, workerSecret, "super-sensitive"} {
				if strings.Contains(rawBody, forbidden) {
					t.Fatalf("runtime observability response leaked secret fragment %q: %s", forbidden, rawBody)
				}
			}

			var raw map[string]map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatalf("unmarshal raw JSON: %v", err)
			}
			wantTopKeys := map[string][]string{
				"Node":            {"Role", "ControlPlane", "DataPlane", "SharedMediaTicketSecretConfigured", "RemoteWorkersEnabled"},
				"CQRS":            {"Enabled", "Ready", "DocCount", "TrigramCount", "TrackedUsers", "CatalogEpoch", "Hits", "Fallbacks", "UserSeeds", "NotifyReceived", "NotifyPublished", "NotifyErrors", "Rebuilds"},
				"PipeFMP4":        {"Enabled", "SessionsStarted", "SessionsActive", "InitServed", "SegmentsServed", "Fallbacks", "BytesServed"},
				"RemoteTranscode": {"Enabled", "Dispatched", "Active", "ArtifactsServed", "Fallbacks", "Errors"},
			}
			if len(raw) != len(wantTopKeys) {
				t.Fatalf("top-level keys = %v, want %d sections", raw, len(wantTopKeys))
			}
			for section, keys := range wantTopKeys {
				obj, ok := raw[section]
				if !ok {
					t.Fatalf("missing section %q in JSON", section)
				}
				if len(obj) != len(keys) {
					t.Fatalf("section %q has %d keys (%v), want %d (%v)", section, len(obj), obj, len(keys), keys)
				}
				for _, k := range keys {
					if _, exists := obj[k]; !exists {
						t.Errorf("section %q missing key %q", section, k)
					}
				}
			}

			var got adminObservabilityRuntimeResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("unmarshal typed response: %v", err)
			}
			if got.Node.Role != tc.wantRole || got.Node.ControlPlane != tc.wantControl || got.Node.DataPlane != tc.wantDataPlane {
				t.Errorf("Node = %+v, want role=%q control=%t data=%t", got.Node, tc.wantRole, tc.wantControl, tc.wantDataPlane)
			}
			if got.Node.SharedMediaTicketSecretConfigured != tc.withSecrets || got.Node.RemoteWorkersEnabled != tc.withSecrets {
				t.Errorf("Node secret/worker flags = %+v, want %t", got.Node, tc.withSecrets)
			}

			wantCQRSEnabled := !tc.disableCQRS
			if got.CQRS.Enabled != wantCQRSEnabled || got.CQRS.Ready != wantCQRSEnabled {
				t.Errorf("CQRS Enabled/Ready = (%t, %t), want (%t, %t)", got.CQRS.Enabled, got.CQRS.Ready, wantCQRSEnabled, wantCQRSEnabled)
			}
			if got.CQRS.DocCount != 2 || got.CQRS.TrigramCount == 0 || got.CQRS.TrackedUsers != 1 || got.CQRS.CatalogEpoch != 42 ||
				got.CQRS.Hits != 19 || got.CQRS.Fallbacks != 3 || got.CQRS.UserSeeds != 5 ||
				got.CQRS.NotifyReceived != 11 || got.CQRS.NotifyPublished != 7 || got.CQRS.NotifyErrors != 1 || got.CQRS.Rebuilds != 1 {
				t.Errorf("unexpected CQRS metrics: %+v", got.CQRS)
			}

			if got.PipeFMP4.Enabled != tc.wantPipeEnabled ||
				got.PipeFMP4.SessionsStarted != 14 || got.PipeFMP4.SessionsActive != 2 ||
				got.PipeFMP4.InitServed != 18 || got.PipeFMP4.SegmentsServed != 240 ||
				got.PipeFMP4.Fallbacks != 4 || got.PipeFMP4.BytesServed != 98765432 {
				t.Errorf("unexpected PipeFMP4 metrics: %+v", got.PipeFMP4)
			}

			if got.RemoteTranscode.Enabled != tc.wantOffEnabled ||
				got.RemoteTranscode.Dispatched != 9 || got.RemoteTranscode.Active != 1 ||
				got.RemoteTranscode.ArtifactsServed != 63 || got.RemoteTranscode.Fallbacks != 2 ||
				got.RemoteTranscode.Errors != 1 {
				t.Errorf("unexpected RemoteTranscode metrics: %+v", got.RemoteTranscode)
			}
		})
	}
}
