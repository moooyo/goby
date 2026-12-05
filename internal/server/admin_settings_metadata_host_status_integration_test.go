//go:build linux

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/systemstatus"
)

type spyHostStatusCollector struct {
	mu             sync.Mutex
	enabled        bool
	includeStorage bool
	configureCalls int
	probes         atomic.Int32
	storageProbes  atomic.Int32
	inner          *systemstatus.Collector
}

func newSpyHostStatusCollector(roots []string, enabled, includeStorage bool) *spyHostStatusCollector {
	return &spyHostStatusCollector{
		enabled:        enabled,
		includeStorage: enabled && includeStorage,
		inner: systemstatus.NewWithOptions(roots, systemstatus.Options{
			Enabled:        enabled,
			IncludeStorage: includeStorage,
			Lazy:           true,
		}),
	}
}

func (s *spyHostStatusCollector) Configure(enabled, includeStorage bool) {
	s.mu.Lock()
	s.enabled = enabled
	s.includeStorage = enabled && includeStorage
	s.configureCalls++
	s.mu.Unlock()
	s.inner.Configure(enabled, includeStorage)
}

func (s *spyHostStatusCollector) Snapshot() systemstatus.Snapshot {
	s.mu.Lock()
	enabled := s.enabled
	includeStorage := s.includeStorage
	s.mu.Unlock()
	if enabled {
		s.probes.Add(1)
		if includeStorage {
			s.storageProbes.Add(1)
		}
	}
	return s.inner.Snapshot()
}

func (s *spyHostStatusCollector) Close() { s.inner.Close() }

func waitForSystemStatus(t *testing.T, f *serverFixture, cookie *http.Cookie, predicate func(adminSystemStatusDTO) bool) adminSystemStatusDTO {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp := f.request(t, http.MethodGet, "/admin/v1/system/status", nil, nil, cookie)
		expectStatus(t, resp, http.StatusOK)
		var dto adminSystemStatusDTO
		if err := json.Unmarshal(resp.Body.Bytes(), &dto); err != nil {
			t.Fatalf("decode system status: %v", err)
		}
		if predicate(dto) {
			return dto
		}
		if time.Now().After(deadline) {
			t.Fatalf("system status did not satisfy predicate before timeout; last=%+v", dto)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestAdminSettingsMetadataDirAndHostStatusLifecycle(t *testing.T) {
	f, cookie, csrf, _ := adminSettingsHTTPFixture(t)

	// Configure a fixture server with real media roots and sibling caches so overlap
	// validation and restart activation are exercised end-to-end.
	baseDir := t.TempDir()
	mediaRoot := filepath.Join(baseDir, "nas-media")
	transcodeDir := filepath.Join(baseDir, "transcode")
	subtitleCacheDir := filepath.Join(baseDir, "subtitles")
	metaDirDefault := ""
	metaDirOverride := filepath.Join(baseDir, "detached-meta")
	metaDirNext := filepath.Join(baseDir, "detached-meta-2")
	for _, dir := range []string{mediaRoot, transcodeDir, subtitleCacheDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	var currentApp *Server
	t.Cleanup(func() {
		if currentApp != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := currentApp.Close(closeCtx); err != nil {
				t.Errorf("close final restarted server: %v", err)
			}
		}
	})

	restartApp := func(cfg config.Config) {
		t.Helper()
		if f.app != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := f.app.Close(closeCtx); err != nil {
				t.Fatalf("close previous server: %v", err)
			}
			currentApp = nil
		}
		api, err := New(f.ctx, cfg, f.pool, f.users, f.log, "integration-version")
		if err != nil {
			t.Fatalf("start server: %v", err)
		}
		currentApp = api
		f.cfg = cfg
		f.app = api
		f.handler = api.Handler()
	}

	cfg := f.cfg
	cfg.MediaRoots = []string{mediaRoot}
	cfg.MetadataDir = metaDirDefault
	cfg.Transcoding.CacheDirectory = transcodeDir
	cfg.Transcoding.MaxBitrate = config.DefaultMaxBitrate
	cfg.Transcoding.MaxWidth = config.DefaultMaxWidth
	cfg.Transcoding.MaxHeight = config.DefaultMaxHeight
	cfg.Transcoding.MaxAudioChannels = config.DefaultMaxAudioChannels
	cfg.Transcoding.Threads = 2
	cfg.SubtitleCache.Directory = subtitleCacheDir
	cfg.HostStatusEnabled = false
	cfg.HostStatusMediaStorage = false
	restartApp(cfg)

	// Re-login after restart to ensure session cookie/CSRF are fresh.
	cookie, csrf = f.adminLogin(t)

	// Attach a spy wrapper around the real collector so we can assert zero probes when disabled.
	spy := newSpyHostStatusCollector(cfg.MediaRoots, false, false)
	t.Cleanup(spy.Close)
	f.app.hostStatus = spy

	// 1. Verify initial defaults & sources.
	current := adminSettingsHTTPObject(t, f.request(t, http.MethodGet, "/admin/v1/settings", nil, nil, cookie), http.StatusOK)
	runtimeDTO := objectValue(t, current, "Runtime")
	defaults := objectValue(t, runtimeDTO, "Defaults")
	overrides := objectValue(t, runtimeDTO, "Overrides")
	effective := objectValue(t, runtimeDTO, "Effective")
	sources := objectValue(t, runtimeDTO, "Sources")
	effects := objectValue(t, runtimeDTO, "Effects")
	applicability := objectValue(t, runtimeDTO, "Applicability")
	metaState := objectValue(t, runtimeDTO, "MetadataDir")

	if defaults["MetadataDir"] != "" || defaults["HostStatusEnabled"] != false || defaults["HostStatusMediaStorage"] != false {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
	if overrides["MetadataDir"] != nil || overrides["HostStatusEnabled"] != nil || overrides["HostStatusMediaStorage"] != nil {
		t.Fatalf("unexpected initial overrides: %+v", overrides)
	}
	if _, exists := effective["MetadataDir"]; exists {
		t.Fatal("MetadataDir must not be projected into Effective")
	}
	if effective["HostStatusEnabled"] != false || effective["HostStatusMediaStorage"] != false {
		t.Fatalf("unexpected initial effective host status: %+v", effective)
	}
	if sources["MetadataDir"] != "deployment" || sources["HostStatusEnabled"] != "deployment" || sources["HostStatusMediaStorage"] != "deployment" {
		t.Fatalf("unexpected initial sources: %+v", sources)
	}
	if effects["MetadataDir"] != "restart" || effects["HostStatusEnabled"] != "immediate" || effects["HostStatusMediaStorage"] != "immediate" {
		t.Fatalf("unexpected effects: %+v", effects)
	}
	if applicability["MetadataDir"] != "metadata_root_after_restart" ||
		applicability["HostStatusEnabled"] != "host_status_telemetry" ||
		applicability["HostStatusMediaStorage"] != "host_status_media_storage" {
		t.Fatalf("unexpected applicability: %+v", applicability)
	}
	if metaState["Desired"] != "" || metaState["Active"] != "" || metaState["RestartRequired"] != false {
		t.Fatalf("unexpected initial MetadataDir state: %+v", metaState)
	}

	// Detached metadata is currently disabled in library.
	detachedResp := f.request(t, http.MethodGet, "/admin/v1/detached-metadata/status", nil, nil, cookie)
	expectStatus(t, detachedResp, http.StatusOK)
	if objectValue(t, jsonObject(t, detachedResp), "Status")["Enabled"] != false {
		t.Fatal("detached metadata should initially be disabled")
	}

	// Host status disabled: /admin/v1/system/status returns nulls and zero probes.
	statusResp := f.request(t, http.MethodGet, "/admin/v1/system/status", nil, nil, cookie)
	expectStatus(t, statusResp, http.StatusOK)
	var statusDTO adminSystemStatusDTO
	if err := json.Unmarshal(statusResp.Body.Bytes(), &statusDTO); err != nil {
		t.Fatalf("decode system status: %v", err)
	}
	if statusDTO.Memory.TotalBytes != nil || statusDTO.Storage.Complete || len(statusDTO.Storage.Volumes) != 0 || spy.probes.Load() != 0 {
		t.Fatalf("disabled host status probed or fabricated metrics: probes=%d dto=%+v", spy.probes.Load(), statusDTO)
	}

	putRuntime := func(runtimePatch map[string]any, wantStatus int) map[string]any {
		t.Helper()
		body := adminSettingsHTTPUpdate(stringValue(t, current, "Revision"), nil, nil)
		body["Runtime"] = runtimePatch
		resp := adminSettingsHTTPWrite(t, f, cookie, csrf, http.MethodPut, "/admin/v1/settings", body)
		out := adminSettingsHTTPObject(t, resp, wantStatus)
		if wantStatus == http.StatusOK {
			current = out
		}
		return out
	}

	// 2. Reject invalid and overlapping MetadataDir paths.
	for _, badPath := range []string{
		"/",
		"relative/meta",
		"/var/lib/../meta",
		mediaRoot,
		filepath.Join(mediaRoot, "sub"),
		filepath.Dir(mediaRoot),
		transcodeDir,
		filepath.Join(transcodeDir, "meta"),
		subtitleCacheDir,
		cfg.WebDirectory,
	} {
		errObj := putRuntime(map[string]any{"MetadataDir": badPath}, http.StatusBadRequest)
		fields := objectValue(t, objectValue(t, errObj, "Error"), "Fields")
		if _, ok := fields["Runtime.MetadataDir"]; !ok {
			t.Fatalf("bad MetadataDir %q did not report Runtime.MetadataDir error: %+v", badPath, fields)
		}
	}

	// 3. Enable HostStatusEnabled=true (with HostStatusMediaStorage still false): immediate effect, zero NAS volume probes.
	putRuntime(map[string]any{"HostStatusEnabled": true}, http.StatusOK)
	runtimeDTO = objectValue(t, current, "Runtime")
	if objectValue(t, runtimeDTO, "Effective")["HostStatusEnabled"] != true ||
		objectValue(t, runtimeDTO, "Effective")["HostStatusMediaStorage"] != false ||
		objectValue(t, runtimeDTO, "Sources")["HostStatusEnabled"] != "database" {
		t.Fatalf("HostStatusEnabled override did not apply in DTO: %+v", runtimeDTO)
	}
	statusDTO = waitForSystemStatus(t, f, cookie, func(d adminSystemStatusDTO) bool {
		return d.Memory.TotalBytes != nil
	})
	if statusDTO.Storage.Complete || statusDTO.Storage.TotalBytes != nil || len(statusDTO.Storage.Volumes) != 0 || spy.storageProbes.Load() != 0 {
		t.Fatalf("host-only telemetry unexpectedly probed media storage: storageProbes=%d storage=%+v", spy.storageProbes.Load(), statusDTO.Storage)
	}

	// 4. Enable HostStatusMediaStorage=true: immediate volume sampling on MediaRoots.
	putRuntime(map[string]any{"HostStatusMediaStorage": true}, http.StatusOK)
	statusDTO = waitForSystemStatus(t, f, cookie, func(d adminSystemStatusDTO) bool {
		return d.Storage.Complete && d.Storage.TotalBytes != nil && len(d.Storage.Volumes) == 1 && d.Storage.Volumes[0].Available
	})
	if spy.storageProbes.Load() == 0 {
		t.Fatal("enabling HostStatusMediaStorage did not sample media volumes")
	}

	// 5. Disable HostStatusEnabled=false: immediately clears cached telemetry and performs zero probes.
	probesBefore := spy.probes.Load()
	storageBefore := spy.storageProbes.Load()
	putRuntime(map[string]any{"HostStatusEnabled": false}, http.StatusOK)
	statusResp = f.request(t, http.MethodGet, "/admin/v1/system/status", nil, nil, cookie)
	expectStatus(t, statusResp, http.StatusOK)
	if err := json.Unmarshal(statusResp.Body.Bytes(), &statusDTO); err != nil {
		t.Fatalf("decode disabled status: %v", err)
	}
	if statusDTO.Memory.TotalBytes != nil || statusDTO.Storage.Complete || len(statusDTO.Storage.Volumes) != 0 {
		t.Fatalf("disabling HostStatusEnabled did not clear cached observations: %+v", statusDTO)
	}
	if spy.probes.Load() != probesBefore || spy.storageProbes.Load() != storageBefore {
		t.Fatalf("disabled HostStatusEnabled still triggered probes: probes %d->%d storage %d->%d",
			probesBefore, spy.probes.Load(), storageBefore, spy.storageProbes.Load())
	}

	// 6. Save MetadataDir override -> RestartRequired=true, Active stays "" until restart.
	putRuntime(map[string]any{"MetadataDir": metaDirOverride}, http.StatusOK)
	runtimeDTO = objectValue(t, current, "Runtime")
	metaState = objectValue(t, runtimeDTO, "MetadataDir")
	if metaState["Desired"] != metaDirOverride || metaState["Active"] != "" || metaState["RestartRequired"] != true ||
		objectValue(t, runtimeDTO, "Sources")["MetadataDir"] != "database" {
		t.Fatalf("saving MetadataDir did not enter RestartRequired state: %+v", metaState)
	}
	// Reject TranscodingTempPath that overlaps the desired MetadataDir.
	errObj := putRuntime(map[string]any{"TranscodingTempPath": filepath.Join(metaDirOverride, "transcode")}, http.StatusBadRequest)
	if _, ok := objectValue(t, objectValue(t, errObj, "Error"), "Fields")["Runtime.TranscodingTempPath"]; !ok {
		t.Fatalf("overlapping TranscodingTempPath did not report Runtime.TranscodingTempPath error: %+v", errObj)
	}
	// Detached metadata is still disabled before restart.
	detachedResp = f.request(t, http.MethodGet, "/admin/v1/detached-metadata/status", nil, nil, cookie)
	expectStatus(t, detachedResp, http.StatusOK)
	if objectValue(t, jsonObject(t, detachedResp), "Status")["Enabled"] != false {
		t.Fatal("MetadataDir override took effect before restart")
	}

	// 7. Restart server with the same deployment config (GOBY_METADATA_DIR still empty):
	// DB override must take effect on startup and clear RestartRequired!
	restartApp(cfg)
	cookie, csrf = f.adminLogin(t)

	current = adminSettingsHTTPObject(t, f.request(t, http.MethodGet, "/admin/v1/settings", nil, nil, cookie), http.StatusOK)
	runtimeDTO = objectValue(t, current, "Runtime")
	metaState = objectValue(t, runtimeDTO, "MetadataDir")
	if metaState["Desired"] != metaDirOverride || metaState["Active"] != metaDirOverride || metaState["RestartRequired"] != false ||
		objectValue(t, runtimeDTO, "Sources")["MetadataDir"] != "database" {
		t.Fatalf("restarted server did not activate persisted MetadataDir override: %+v", metaState)
	}
	detachedResp = f.request(t, http.MethodGet, "/admin/v1/detached-metadata/status", nil, nil, cookie)
	expectStatus(t, detachedResp, http.StatusOK)
	if objectValue(t, jsonObject(t, detachedResp), "Status")["Enabled"] != true {
		t.Fatal("restarted server did not enable detached metadata store")
	}

	// 8. Change MetadataDir to a second directory, then reset all three fields via POST /admin/v1/settings/reset.
	putRuntime(map[string]any{"MetadataDir": metaDirNext}, http.StatusOK)
	metaState = objectValue(t, objectValue(t, current, "Runtime"), "MetadataDir")
	if metaState["Desired"] != metaDirNext || metaState["Active"] != metaDirOverride || metaState["RestartRequired"] != true {
		t.Fatalf("changing active MetadataDir did not mark RestartRequired: %+v", metaState)
	}

	resetResp := adminSettingsHTTPWrite(t, f, cookie, csrf, http.MethodPost, "/admin/v1/settings/reset", map[string]any{
		"Revision": stringValue(t, current, "Revision"),
		"Fields":   []string{"Runtime.MetadataDir", "Runtime.HostStatusEnabled", "Runtime.HostStatusMediaStorage"},
	})
	current = adminSettingsHTTPObject(t, resetResp, http.StatusOK)
	runtimeDTO = objectValue(t, current, "Runtime")
	sources = objectValue(t, runtimeDTO, "Sources")
	metaState = objectValue(t, runtimeDTO, "MetadataDir")
	if sources["MetadataDir"] != "deployment" || sources["HostStatusEnabled"] != "deployment" || sources["HostStatusMediaStorage"] != "deployment" {
		t.Fatalf("reset did not restore deployment sources: %+v", sources)
	}
	if metaState["Desired"] != "" || metaState["Active"] != metaDirOverride || metaState["RestartRequired"] != true {
		t.Fatalf("resetting MetadataDir to empty deployment default did not require restart: %+v", metaState)
	}

	// 9. Restart again: MetadataDir returns to empty deployment default and detached metadata is disabled.
	restartApp(cfg)
	cookie, csrf = f.adminLogin(t)
	current = adminSettingsHTTPObject(t, f.request(t, http.MethodGet, "/admin/v1/settings", nil, nil, cookie), http.StatusOK)
	metaState = objectValue(t, objectValue(t, current, "Runtime"), "MetadataDir")
	if metaState["Desired"] != "" || metaState["Active"] != "" || metaState["RestartRequired"] != false {
		t.Fatalf("restarted server after reset did not deactivate MetadataDir: %+v", metaState)
	}
	detachedResp = f.request(t, http.MethodGet, "/admin/v1/detached-metadata/status", nil, nil, cookie)
	expectStatus(t, detachedResp, http.StatusOK)
	if objectValue(t, jsonObject(t, detachedResp), "Status")["Enabled"] != false {
		t.Fatal("detached metadata remained enabled after reset and restart")
	}

	// 10. Verify startup also respects persisted HostStatusEnabled=true + HostStatusMediaStorage=false across restart.
	putRuntime(map[string]any{"HostStatusEnabled": true, "HostStatusMediaStorage": false}, http.StatusOK)
	restartApp(cfg)
	cookie, _ = f.adminLogin(t)
	statusDTO = waitForSystemStatus(t, f, cookie, func(d adminSystemStatusDTO) bool {
		return d.Memory.TotalBytes != nil
	})
	if statusDTO.Storage.Complete || len(statusDTO.Storage.Volumes) != 0 {
		t.Fatalf("restarted server with HostStatusEnabled=true, HostStatusMediaStorage=false unexpectedly probed storage: %+v", statusDTO.Storage)
	}
}
