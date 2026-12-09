package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/config"
)

func TestNodeRolePredicatesAndMetadata(t *testing.T) {
	tests := []struct {
		name             string
		srv              *Server
		wantDataPlane    bool
		wantControlPlane bool
		wantRoleMeta     string
		wantControlMeta  bool
		wantDataMeta     bool
	}{
		{
			name:             "nil server defaults to all",
			srv:              nil,
			wantDataPlane:    false,
			wantControlPlane: true,
			wantRoleMeta:     "all",
			wantControlMeta:  true,
			wantDataMeta:     true,
		},
		{
			name:             "empty node role defaults to all",
			srv:              &Server{cfg: config.Config{}},
			wantDataPlane:    false,
			wantControlPlane: true,
			wantRoleMeta:     "all",
			wantControlMeta:  true,
			wantDataMeta:     true,
		},
		{
			name:             "explicit all role",
			srv:              &Server{cfg: config.Config{NodeRole: config.NodeRoleAll}},
			wantDataPlane:    false,
			wantControlPlane: true,
			wantRoleMeta:     "all",
			wantControlMeta:  true,
			wantDataMeta:     true,
		},
		{
			name:             "control role",
			srv:              &Server{cfg: config.Config{NodeRole: config.NodeRoleControl}},
			wantDataPlane:    false,
			wantControlPlane: true,
			wantRoleMeta:     "control",
			wantControlMeta:  true,
			wantDataMeta:     false,
		},
		{
			name:             "dataplane role",
			srv:              &Server{cfg: config.Config{NodeRole: config.NodeRoleDataPlane}},
			wantDataPlane:    true,
			wantControlPlane: false,
			wantRoleMeta:     "dataplane",
			wantControlMeta:  false,
			wantDataMeta:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.srv.isDataPlaneOnly(); got != tc.wantDataPlane {
				t.Fatalf("isDataPlaneOnly() = %v, want %v", got, tc.wantDataPlane)
			}
			if got := tc.srv.runsControlPlane(); got != tc.wantControlPlane {
				t.Fatalf("runsControlPlane() = %v, want %v", got, tc.wantControlPlane)
			}
			meta := tc.srv.dataPlaneNodeRoleMetadata()
			if meta["node_role"] != tc.wantRoleMeta || meta["control_plane"] != tc.wantControlMeta || meta["data_plane"] != tc.wantDataMeta {
				t.Fatalf("dataPlaneNodeRoleMetadata() = %#v, want node_role=%q control_plane=%v data_plane=%v",
					meta, tc.wantRoleMeta, tc.wantControlMeta, tc.wantDataMeta)
			}
		})
	}
}

func TestNodeRoleRequireControlPlaneRejectsDataPlaneWith503(t *testing.T) {
	srv := &Server{cfg: config.Config{NodeRole: config.NodeRoleDataPlane}}

	t.Run("admin endpoint returns structured 503 JSON and does not invoke next", func(t *testing.T) {
		called := false
		handler := srv.requireControlPlane(func(w http.ResponseWriter, _ *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodPost, "/admin/v1/libraries/scan", nil)
		req = req.WithContext(context.WithValue(req.Context(), requestIDKey, "req-dp-1"))
		rec := httptest.NewRecorder()
		handler(rec, req)

		if called {
			t.Fatal("next handler was invoked on a dataplane-only node")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		if roleHeader := rec.Header().Get("X-Goby-Node-Role"); roleHeader != "dataplane" {
			t.Fatalf("X-Goby-Node-Role = %q, want %q", roleHeader, "dataplane")
		}

		var body struct {
			Error struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"Error"`
			RequestId string `json:"RequestId"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode JSON response: %v (body=%q)", err, rec.Body.String())
		}
		if body.Error.Code != dataPlaneReadOnlyErrorCode {
			t.Fatalf("Error.Code = %q, want %q", body.Error.Code, dataPlaneReadOnlyErrorCode)
		}
		if body.Error.Message != dataPlaneReadOnlyErrorMessage {
			t.Fatalf("Error.Message = %q, want %q", body.Error.Message, dataPlaneReadOnlyErrorMessage)
		}
		if body.RequestId != "req-dp-1" {
			t.Fatalf("RequestId = %q, want %q", body.RequestId, "req-dp-1")
		}
	})

	t.Run("emby endpoint returns Emby-shaped 503 JSON and does not invoke next", func(t *testing.T) {
		called := false
		handler := srv.requireControlPlane(func(w http.ResponseWriter, _ *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodPost, "/emby/Library/Refresh", nil)
		rec := httptest.NewRecorder()
		handler(rec, req)

		if called {
			t.Fatal("next handler was invoked on a dataplane-only node")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
		}
		if roleHeader := rec.Header().Get("X-Goby-Node-Role"); roleHeader != "dataplane" {
			t.Fatalf("X-Goby-Node-Role = %q, want %q", roleHeader, "dataplane")
		}

		var body struct {
			ResponseStatus struct {
				ErrorCode string `json:"ErrorCode"`
				Message   string `json:"Message"`
			} `json:"ResponseStatus"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode Emby JSON response: %v (body=%q)", err, rec.Body.String())
		}
		if body.ResponseStatus.ErrorCode != dataPlaneReadOnlyErrorCode {
			t.Fatalf("ResponseStatus.ErrorCode = %q, want %q", body.ResponseStatus.ErrorCode, dataPlaneReadOnlyErrorCode)
		}
		if body.ResponseStatus.Message != dataPlaneReadOnlyErrorMessage {
			t.Fatalf("ResponseStatus.Message = %q, want %q", body.ResponseStatus.Message, dataPlaneReadOnlyErrorMessage)
		}
	})
}

func TestNodeRoleRequireControlPlanePassesThroughForAllAndControl(t *testing.T) {
	cases := []struct {
		name string
		srv  *Server
	}{
		{name: "nil server", srv: nil},
		{name: "default empty role", srv: &Server{cfg: config.Config{}}},
		{name: "all role", srv: &Server{cfg: config.Config{NodeRole: config.NodeRoleAll}}},
		{name: "control role", srv: &Server{cfg: config.Config{NodeRole: config.NodeRoleControl}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			next := func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte("ok"))
			}
			wrapped := tc.srv.requireControlPlane(next)
			if reflect.ValueOf(wrapped).Pointer() != reflect.ValueOf(next).Pointer() {
				t.Fatal("requireControlPlane should return next directly without wrapper overhead on control-plane roles")
			}

			req := httptest.NewRequest(http.MethodPost, "/admin/v1/libraries/scan", nil)
			rec := httptest.NewRecorder()
			wrapped(rec, req)

			if !called {
				t.Fatal("next handler was not invoked")
			}
			if rec.Code != http.StatusAccepted || rec.Body.String() != "ok" {
				t.Fatalf("unexpected response: status=%d body=%q", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("X-Goby-Node-Role") != "" {
				t.Fatalf("unexpected X-Goby-Node-Role header %q on pass-through", rec.Header().Get("X-Goby-Node-Role"))
			}
		})
	}
}
