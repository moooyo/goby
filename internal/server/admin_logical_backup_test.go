package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/logicalbackup"
)

type memLogicalBackupStore struct {
	mu                sync.Mutex
	users             map[string]logicalbackup.UserRecord
	watchStates       map[string]logicalbackup.WatchStateRecord
	metadataOverrides map[string]logicalbackup.MetadataOverrideRecord
	collections       map[string]logicalbackup.CollectionRecord
	settings          map[string]logicalbackup.SettingRecord

	// Ordered slices for deterministic streaming.
	userOrder       []string
	watchOrder      []string
	overrideOrder   []string
	collectionOrder []string
	settingOrder    []string

	// Transactional staging snapshot & counters.
	inTx          bool
	txSnapshot    *memLogicalBackupSnapshot
	beginCount    int
	commitCount   int
	rollbackCount int
	importCalls   int
	failOnSetting string
}

type memLogicalBackupSnapshot struct {
	users             map[string]logicalbackup.UserRecord
	watchStates       map[string]logicalbackup.WatchStateRecord
	metadataOverrides map[string]logicalbackup.MetadataOverrideRecord
	collections       map[string]logicalbackup.CollectionRecord
	settings          map[string]logicalbackup.SettingRecord
}

func newMemLogicalBackupStore() *memLogicalBackupStore {
	return &memLogicalBackupStore{
		users:             make(map[string]logicalbackup.UserRecord),
		watchStates:       make(map[string]logicalbackup.WatchStateRecord),
		metadataOverrides: make(map[string]logicalbackup.MetadataOverrideRecord),
		collections:       make(map[string]logicalbackup.CollectionRecord),
		settings:          make(map[string]logicalbackup.SettingRecord),
	}
}

func watchStateKey(r logicalbackup.WatchStateRecord) string {
	return strings.ToLower(r.Username) + "|" + r.LibraryName + "|" + r.RelativePath
}

func overrideKey(r logicalbackup.MetadataOverrideRecord) string {
	return r.LibraryName + "|" + r.RelativePath
}

func settingKey(r logicalbackup.SettingRecord) string {
	return r.Namespace + "|" + r.Key
}

func (m *memLogicalBackupStore) addUser(r logicalbackup.UserRecord) {
	k := strings.ToLower(r.Username)
	if _, ok := m.users[k]; !ok {
		m.userOrder = append(m.userOrder, k)
	}
	m.users[k] = r
}

func (m *memLogicalBackupStore) addWatchState(r logicalbackup.WatchStateRecord) {
	k := watchStateKey(r)
	if _, ok := m.watchStates[k]; !ok {
		m.watchOrder = append(m.watchOrder, k)
	}
	m.watchStates[k] = r
}

func (m *memLogicalBackupStore) addMetadataOverride(r logicalbackup.MetadataOverrideRecord) {
	k := overrideKey(r)
	if _, ok := m.metadataOverrides[k]; !ok {
		m.overrideOrder = append(m.overrideOrder, k)
	}
	m.metadataOverrides[k] = r
}

func (m *memLogicalBackupStore) addCollection(r logicalbackup.CollectionRecord) {
	k := strings.ToLower(r.Name)
	if _, ok := m.collections[k]; !ok {
		m.collectionOrder = append(m.collectionOrder, k)
	}
	m.collections[k] = r
}

func (m *memLogicalBackupStore) addSetting(r logicalbackup.SettingRecord) {
	k := settingKey(r)
	if _, ok := m.settings[k]; !ok {
		m.settingOrder = append(m.settingOrder, k)
	}
	m.settings[k] = r
}

func (m *memLogicalBackupStore) StreamUsers(ctx context.Context, emit func(logicalbackup.UserRecord) error) error {
	m.mu.Lock()
	order := append([]string(nil), m.userOrder...)
	items := make([]logicalbackup.UserRecord, 0, len(order))
	for _, k := range order {
		items = append(items, m.users[k])
	}
	m.mu.Unlock()
	for _, r := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(r); err != nil {
			return err
		}
	}
	return nil
}

func (m *memLogicalBackupStore) StreamWatchStates(ctx context.Context, emit func(logicalbackup.WatchStateRecord) error) error {
	m.mu.Lock()
	order := append([]string(nil), m.watchOrder...)
	items := make([]logicalbackup.WatchStateRecord, 0, len(order))
	for _, k := range order {
		items = append(items, m.watchStates[k])
	}
	m.mu.Unlock()
	for _, r := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(r); err != nil {
			return err
		}
	}
	return nil
}

func (m *memLogicalBackupStore) StreamMetadataOverrides(ctx context.Context, emit func(logicalbackup.MetadataOverrideRecord) error) error {
	m.mu.Lock()
	order := append([]string(nil), m.overrideOrder...)
	items := make([]logicalbackup.MetadataOverrideRecord, 0, len(order))
	for _, k := range order {
		items = append(items, m.metadataOverrides[k])
	}
	m.mu.Unlock()
	for _, r := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(r); err != nil {
			return err
		}
	}
	return nil
}

func (m *memLogicalBackupStore) StreamCollections(ctx context.Context, emit func(logicalbackup.CollectionRecord) error) error {
	m.mu.Lock()
	order := append([]string(nil), m.collectionOrder...)
	items := make([]logicalbackup.CollectionRecord, 0, len(order))
	for _, k := range order {
		items = append(items, m.collections[k])
	}
	m.mu.Unlock()
	for _, r := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(r); err != nil {
			return err
		}
	}
	return nil
}

func (m *memLogicalBackupStore) StreamSettings(ctx context.Context, emit func(logicalbackup.SettingRecord) error) error {
	m.mu.Lock()
	order := append([]string(nil), m.settingOrder...)
	items := make([]logicalbackup.SettingRecord, 0, len(order))
	for _, k := range order {
		items = append(items, m.settings[k])
	}
	m.mu.Unlock()
	for _, r := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(r); err != nil {
			return err
		}
	}
	return nil
}

func (m *memLogicalBackupStore) BeginImport(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.beginCount++
	m.inTx = true
	snap := &memLogicalBackupSnapshot{
		users:             make(map[string]logicalbackup.UserRecord, len(m.users)),
		watchStates:       make(map[string]logicalbackup.WatchStateRecord, len(m.watchStates)),
		metadataOverrides: make(map[string]logicalbackup.MetadataOverrideRecord, len(m.metadataOverrides)),
		collections:       make(map[string]logicalbackup.CollectionRecord, len(m.collections)),
		settings:          make(map[string]logicalbackup.SettingRecord, len(m.settings)),
	}
	for k, v := range m.users {
		snap.users[k] = v
	}
	for k, v := range m.watchStates {
		snap.watchStates[k] = v
	}
	for k, v := range m.metadataOverrides {
		snap.metadataOverrides[k] = v
	}
	for k, v := range m.collections {
		snap.collections[k] = v
	}
	for k, v := range m.settings {
		snap.settings[k] = v
	}
	m.txSnapshot = snap
	return nil
}

func (m *memLogicalBackupStore) CommitImport(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commitCount++
	m.inTx = false
	m.txSnapshot = nil
	return nil
}

func (m *memLogicalBackupStore) RollbackImport(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rollbackCount++
	m.inTx = false
	if m.txSnapshot != nil {
		m.users = m.txSnapshot.users
		m.watchStates = m.txSnapshot.watchStates
		m.metadataOverrides = m.txSnapshot.metadataOverrides
		m.collections = m.txSnapshot.collections
		m.settings = m.txSnapshot.settings
		m.txSnapshot = nil
	}
	return nil
}

func (m *memLogicalBackupStore) ImportUser(_ context.Context, r logicalbackup.UserRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.importCalls++
	k := strings.ToLower(r.Username)
	if _, exists := m.users[k]; !exists {
		m.addUser(r)
		return logicalbackup.ActionImported, nil
	}
	if strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}
	m.users[k] = r
	return logicalbackup.ActionUpdated, nil
}

func (m *memLogicalBackupStore) ImportWatchState(_ context.Context, r logicalbackup.WatchStateRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.importCalls++
	k := watchStateKey(r)
	existing, exists := m.watchStates[k]
	if !exists {
		m.addWatchState(r)
		return logicalbackup.ActionImported, nil
	}
	switch strategy {
	case logicalbackup.ConflictSkip:
		return logicalbackup.ActionSkipped, nil
	case logicalbackup.ConflictOverwrite:
		m.watchStates[k] = r
		return logicalbackup.ActionUpdated, nil
	default:
		merged := logicalbackup.MergeWatchState(existing, r)
		if merged.Played == existing.Played &&
			merged.IsFavorite == existing.IsFavorite &&
			merged.PlaybackPositionTicks == existing.PlaybackPositionTicks &&
			merged.PlayCount == existing.PlayCount &&
			merged.LastPlayedAt.Equal(existing.LastPlayedAt) {
			return logicalbackup.ActionSkipped, nil
		}
		m.watchStates[k] = merged
		return logicalbackup.ActionUpdated, nil
	}
}

func (m *memLogicalBackupStore) ImportMetadataOverride(_ context.Context, r logicalbackup.MetadataOverrideRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.importCalls++
	k := overrideKey(r)
	if _, exists := m.metadataOverrides[k]; !exists {
		m.addMetadataOverride(r)
		return logicalbackup.ActionImported, nil
	}
	if strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}
	m.metadataOverrides[k] = r
	return logicalbackup.ActionUpdated, nil
}

func (m *memLogicalBackupStore) ImportCollection(_ context.Context, r logicalbackup.CollectionRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.importCalls++
	k := strings.ToLower(r.Name)
	if _, exists := m.collections[k]; !exists {
		m.addCollection(r)
		return logicalbackup.ActionImported, nil
	}
	if strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}
	m.collections[k] = r
	return logicalbackup.ActionUpdated, nil
}

func (m *memLogicalBackupStore) ImportSetting(_ context.Context, r logicalbackup.SettingRecord, strategy logicalbackup.ConflictStrategy) (logicalbackup.ApplyAction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.importCalls++
	if m.failOnSetting != "" && r.Key == m.failOnSetting {
		return "", errors.New("injected sink failure on setting " + r.Key)
	}
	k := settingKey(r)
	if _, exists := m.settings[k]; !exists {
		m.addSetting(r)
		return logicalbackup.ActionImported, nil
	}
	if strategy == logicalbackup.ConflictSkip {
		return logicalbackup.ActionSkipped, nil
	}
	m.settings[k] = r
	return logicalbackup.ActionUpdated, nil
}

const (
	testLogicalAdminToken = "admin-session-token-123456"
	testLogicalUserToken  = "viewer-session-token-123456"
)

func testLogicalAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookie)
		if err != nil || cookie.Value == "" {
			apiError(w, r, http.StatusUnauthorized, "authentication_required", "Sign in as an administrator.")
			return
		}
		var principal identity.Principal
		switch cookie.Value {
		case testLogicalAdminToken:
			principal = identity.Principal{
				Kind:      "admin",
				SessionID: "sess-admin",
				User:      identity.User{ID: "u-admin", Name: "admin", IsAdministrator: true},
			}
		case testLogicalUserToken:
			principal = identity.Principal{
				Kind:      "admin",
				SessionID: "sess-viewer",
				User:      identity.User{ID: "u-viewer", Name: "viewer", IsAdministrator: false},
			}
		default:
			apiError(w, r, http.StatusUnauthorized, "authentication_required", "Sign in as an administrator.")
			return
		}
		if !principal.User.IsAdministrator {
			apiError(w, r, http.StatusForbidden, "administrator_required", "Administrator access is required.")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(csrfToken(cookie.Value))) != 1 {
				apiError(w, r, http.StatusForbidden, "csrf_invalid", "Refresh the session and try again.")
				return
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey, principal)))
	}
}

func newAdminLogicalRequest(method, target string, body io.Reader, token string, withCSRF bool) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req = req.WithContext(context.WithValue(req.Context(), requestIDKey, "logical-test-req"))
	if token != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		if withCSRF {
			req.Header.Set("X-CSRF-Token", csrfToken(token))
		}
	}
	return req
}

func sampleLogicalBackupSource() *memLogicalBackupStore {
	s := newMemLogicalBackupStore()
	s.addUser(logicalbackup.UserRecord{
		Username:        "Alice",
		NormalizedName:  "alice",
		IsAdmin:         true,
		PolicyJSON:      json.RawMessage(`{"EnableAllFolders":true}`),
		PreferencesJSON: json.RawMessage(`{"SubtitleMode":"Default"}`),
		PasswordHash:    "$2a$10$abcdefghijklmnopqrstuvABCDEFGHIJKLMNOPQRSTUVWXYZ01234",
		CreatedAt:       time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC),
	})
	s.addUser(logicalbackup.UserRecord{
		Username:       "Bob",
		NormalizedName: "bob",
		IsHidden:       true,
		PolicyJSON:     json.RawMessage(`{"IsHidden":true}`),
		CreatedAt:      time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC),
	})
	s.addWatchState(logicalbackup.WatchStateRecord{
		Username:              "Alice",
		MediaType:             "Movie",
		LibraryName:           "Movies",
		RelativePath:          "Inception (2010)/Inception.mkv",
		ProviderIDs:           map[string]string{"tmdb": "27205"},
		Played:                true,
		IsFavorite:            true,
		PlaybackPositionTicks: 1200000000,
		PlayCount:             2,
		LastPlayedAt:          time.Date(2026, 11, 20, 18, 30, 0, 0, time.UTC),
	})
	s.addMetadataOverride(logicalbackup.MetadataOverrideRecord{
		MediaType:      "Movie",
		LibraryName:    "Movies",
		RelativePath:   "Inception (2010)/Inception.mkv",
		ProviderIDs:    map[string]string{"tmdb": "27205"},
		LockedFields:   []string{"Name", "Overview"},
		Title:          "Inception (Director Cut)",
		Overview:       "Custom locked overview.",
		ProductionYear: 2010,
		Genres:         []string{"Sci-Fi", "Thriller"},
	})
	s.addCollection(logicalbackup.CollectionRecord{
		Name:     "Sci-Fi Favorites",
		SortName: "sci-fi favorites",
		Overview: "Curated sci-fi films",
		Items: []logicalbackup.PortableMediaRef{
			{
				MediaType:    "Movie",
				LibraryName:  "Movies",
				RelativePath: "Inception (2010)/Inception.mkv",
				ProviderIDs:  map[string]string{"tmdb": "27205"},
			},
		},
	})
	s.addSetting(logicalbackup.SettingRecord{
		Namespace: logicalSettingNSManaged,
		Key:       "max_width",
		ValueJSON: json.RawMessage(`3840`),
	})
	s.addSetting(logicalbackup.SettingRecord{
		Namespace: logicalSettingNSServerSettings,
		Key:       "tmdb_api_key",
		ValueJSON: json.RawMessage(`"super-secret-api-key"`),
		Secret:    true,
	})
	return s
}

func decodeAPIErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string `json:"Code"`
			Message string `json:"Message"`
		} `json:"Error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("failed to decode API error JSON (status=%d, body=%q): %v", rec.Code, rec.Body.String(), err)
	}
	return env.Error.Code, env.Error.Message
}

func TestAdminLogicalBackupAuthEnforcement(t *testing.T) {
	routes := []string{
		"/admin/v1/logical-backups/export",
		"/admin/v1/logical-backups/inspect",
		"/admin/v1/logical-backups/import",
	}

	t.Run("real requireAdmin rejects unauthenticated callers with 401", func(t *testing.T) {
		srv := &Server{serverID: "srv-1", version: "1.0.0"}
		mux := http.NewServeMux()
		srv.registerAdminLogicalBackupRoutes(mux)

		for _, route := range routes {
			req := newAdminLogicalRequest(http.MethodPost, route, nil, "", false)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s without cookie: status = %d, want 401 (body=%s)", route, rec.Code, rec.Body.String())
			}
			code, _ := decodeAPIErrorEnvelope(t, rec)
			if code != "authentication_required" {
				t.Fatalf("%s without cookie: code = %q, want authentication_required", route, code)
			}
		}
	})

	t.Run("non-admin user rejected with 403 and missing CSRF rejected with 403", func(t *testing.T) {
		src := sampleLogicalBackupSource()
		sink := newMemLogicalBackupStore()
		srv := &Server{serverID: "srv-1", version: "1.0.0"}
		mux := http.NewServeMux()
		srv.registerAdminLogicalBackupRoutesWithDeps(mux, logicalBackupDeps{
			newSource: func() logicalbackup.DataSource { return src },
			newSink:   func() logicalbackup.DataSink { return sink },
			adminAuth: testLogicalAdminAuth,
		})

		for _, route := range routes {
			// Non-admin user -> 403 administrator_required
			req := newAdminLogicalRequest(http.MethodPost, route, nil, testLogicalUserToken, true)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s non-admin: status = %d, want 403", route, rec.Code)
			}
			if code, _ := decodeAPIErrorEnvelope(t, rec); code != "administrator_required" {
				t.Fatalf("%s non-admin: code = %q, want administrator_required", route, code)
			}

			// Admin without CSRF -> 403 csrf_invalid
			req = newAdminLogicalRequest(http.MethodPost, route, nil, testLogicalAdminToken, false)
			rec = httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s missing CSRF: status = %d, want 403", route, rec.Code)
			}
			if code, _ := decodeAPIErrorEnvelope(t, rec); code != "csrf_invalid" {
				t.Fatalf("%s missing CSRF: code = %q, want csrf_invalid", route, code)
			}
		}
		if sink.importCalls != 0 {
			t.Fatalf("unauthorized requests mutated sink: importCalls = %d", sink.importCalls)
		}
	})
}

func TestAdminLogicalBackupDataPlaneReadOnly(t *testing.T) {
	fixedTime := time.Date(2026, 12, 9, 12, 34, 56, 0, time.UTC)
	src := sampleLogicalBackupSource()

	// Build one valid bundle to test inspect on dataplane.
	var validBundle bytes.Buffer
	if _, err := logicalbackup.Export(context.Background(), &validBundle, src, logicalbackup.ExportOptions{
		ServerID:      "srv-control",
		ServerVersion: "1.2.3",
		Now:           func() time.Time { return fixedTime },
	}); err != nil {
		t.Fatalf("seed export failed: %v", err)
	}

	sourceCalled := false
	sinkCalled := false
	dpServer := &Server{
		cfg:      config.Config{NodeRole: config.NodeRoleDataPlane},
		serverID: "srv-dp",
		version:  "1.2.3",
	}
	mux := http.NewServeMux()
	dpServer.registerAdminLogicalBackupRoutesWithDeps(mux, logicalBackupDeps{
		newSource: func() logicalbackup.DataSource {
			sourceCalled = true
			return src
		},
		newSink: func() logicalbackup.DataSink {
			sinkCalled = true
			return newMemLogicalBackupStore()
		},
		adminAuth: testLogicalAdminAuth,
		now:       func() time.Time { return fixedTime },
	})

	for _, tc := range []struct {
		name   string
		target string
		body   []byte
	}{
		{"export", "/admin/v1/logical-backups/export", []byte(`{}`)},
		{"import", "/admin/v1/logical-backups/import?dryRun=false&strategy=merge_latest", validBundle.Bytes()},
	} {
		t.Run(tc.name+" rejected with 503 dataplane_read_only", func(t *testing.T) {
			req := newAdminLogicalRequest(http.MethodPost, tc.target, bytes.NewReader(tc.body), testLogicalAdminToken, true)
			if tc.name == "export" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("X-Goby-Node-Role"); got != string(config.NodeRoleDataPlane) {
				t.Fatalf("X-Goby-Node-Role = %q, want %q", got, config.NodeRoleDataPlane)
			}
			if code, _ := decodeAPIErrorEnvelope(t, rec); code != dataPlaneReadOnlyErrorCode {
				t.Fatalf("code = %q, want %q", code, dataPlaneReadOnlyErrorCode)
			}
		})
	}

	if sourceCalled || sinkCalled {
		t.Fatalf("dataplane rejected routes should not instantiate source (%v) or sink (%v)", sourceCalled, sinkCalled)
	}

	t.Run("inspect remains allowed on dataplane replica", func(t *testing.T) {
		req := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/inspect", bytes.NewReader(validBundle.Bytes()), testLogicalAdminToken, true)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("inspect on dataplane: status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var manifest logicalbackup.Manifest
		if err := json.Unmarshal(rec.Body.Bytes(), &manifest); err != nil {
			t.Fatalf("decode inspect manifest: %v", err)
		}
		if manifest.FormatVersion != logicalbackup.FormatVersion {
			t.Fatalf("manifest format_version = %q, want %q", manifest.FormatVersion, logicalbackup.FormatVersion)
		}
	})
}

func TestAdminLogicalBackupExportSecretsRequireEncryption(t *testing.T) {
	src := sampleLogicalBackupSource()
	srv := &Server{serverID: "srv-1", version: "1.0.0"}
	mux := http.NewServeMux()
	srv.registerAdminLogicalBackupRoutesWithDeps(mux, logicalBackupDeps{
		newSource: func() logicalbackup.DataSource { return src },
		newSink:   func() logicalbackup.DataSink { return newMemLogicalBackupStore() },
		adminAuth: testLogicalAdminAuth,
	})

	for _, tc := range []struct {
		name        string
		body        string
		contentType string
		wantStatus  int
		wantCode    string
	}{
		{"includeSecrets without passphrase", `{"includeSecrets":true}`, "application/json", http.StatusBadRequest, "secrets_require_encryption"},
		{"includeCredentials without passphrase", `{"includeCredentials":true}`, "application/json", http.StatusBadRequest, "secrets_require_encryption"},
		{"both without passphrase", `{"includeSecrets":true,"includeCredentials":true}`, "application/json", http.StatusBadRequest, "secrets_require_encryption"},
		{"unknown JSON field", `{"includeSecrets":false,"bogus":true}`, "application/json", http.StatusBadRequest, "invalid_input"},
		{"trailing JSON", `{} {}`, "application/json", http.StatusBadRequest, "invalid_input"},
		{"unsupported media type", `{}`, "text/plain", http.StatusUnsupportedMediaType, "unsupported_media_type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/export", strings.NewReader(tc.body), testLogicalAdminToken, true)
			req.Header.Set("Content-Type", tc.contentType)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if code, _ := decodeAPIErrorEnvelope(t, rec); code != tc.wantCode {
				t.Fatalf("code = %q, want %q", code, tc.wantCode)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
		})
	}
}

func TestAdminLogicalBackupRoundTripPlaintextAndEncrypted(t *testing.T) {
	fixedTime := time.Date(2026, 12, 9, 12, 34, 56, 0, time.UTC)

	t.Run("plaintext export -> inspect -> dryRun -> real import", func(t *testing.T) {
		src := sampleLogicalBackupSource()
		dst := newMemLogicalBackupStore()
		srv := &Server{serverID: "srv-src", version: "2.4.0"}
		mux := http.NewServeMux()
		srv.registerAdminLogicalBackupRoutesWithDeps(mux, logicalBackupDeps{
			newSource: func() logicalbackup.DataSource { return src },
			newSink:   func() logicalbackup.DataSink { return dst },
			adminAuth: testLogicalAdminAuth,
			now:       func() time.Time { return fixedTime },
		})

		// 1. Export plaintext
		exportReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/export", strings.NewReader(`{}`), testLogicalAdminToken, true)
		exportReq.Header.Set("Content-Type", "application/json")
		exportRec := httptest.NewRecorder()
		mux.ServeHTTP(exportRec, exportReq)
		if exportRec.Code != http.StatusOK {
			t.Fatalf("export status = %d, want 200 (body=%s)", exportRec.Code, exportRec.Body.String())
		}
		if got := exportRec.Header().Get("Content-Type"); got != "application/gzip" {
			t.Fatalf("Content-Type = %q, want application/gzip", got)
		}
		wantDisp := `attachment; filename="goby-logical-backup-20261209-123456.tar.gz"`
		if got := exportRec.Header().Get("Content-Disposition"); got != wantDisp {
			t.Fatalf("Content-Disposition = %q, want %q", got, wantDisp)
		}
		if got := exportRec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		if got := exportRec.Header().Get(adminLogicalBackupVersionHdr); got != logicalbackup.FormatVersion {
			t.Fatalf("version header = %q, want %q", got, logicalbackup.FormatVersion)
		}
		bundle := append([]byte(nil), exportRec.Body.Bytes()...)

		// 2. Inspect
		inspectReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/inspect", bytes.NewReader(bundle), testLogicalAdminToken, true)
		inspectRec := httptest.NewRecorder()
		mux.ServeHTTP(inspectRec, inspectReq)
		if inspectRec.Code != http.StatusOK {
			t.Fatalf("inspect status = %d, want 200 (body=%s)", inspectRec.Code, inspectRec.Body.String())
		}
		var manifest logicalbackup.Manifest
		if err := json.Unmarshal(inspectRec.Body.Bytes(), &manifest); err != nil {
			t.Fatalf("decode manifest: %v", err)
		}
		if manifest.Encrypted || manifest.IncludesSecrets || manifest.IncludesCredentials {
			t.Fatalf("unexpected manifest flags: %+v", manifest)
		}
		if manifest.ServerID != "srv-src" || manifest.ServerVersion != "2.4.0" {
			t.Fatalf("manifest server identity = (%q, %q), want (srv-src, 2.4.0)", manifest.ServerID, manifest.ServerVersion)
		}
		if manifest.Streams[logicalbackup.UsersStream].RecordCount != 2 ||
			manifest.Streams[logicalbackup.WatchStateStream].RecordCount != 1 ||
			manifest.Streams[logicalbackup.MetadataOverridesStream].RecordCount != 1 ||
			manifest.Streams[logicalbackup.CollectionsStream].RecordCount != 1 ||
			manifest.Streams[logicalbackup.SettingsStream].RecordCount != 1 { // secret setting stripped
			t.Fatalf("unexpected stream counts: %+v", manifest.Streams)
		}

		// 3. DryRun import
		dryReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/import?dryRun=true&strategy=merge_latest", bytes.NewReader(bundle), testLogicalAdminToken, true)
		dryRec := httptest.NewRecorder()
		mux.ServeHTTP(dryRec, dryReq)
		if dryRec.Code != http.StatusOK {
			t.Fatalf("dryRun import status = %d, want 200 (body=%s)", dryRec.Code, dryRec.Body.String())
		}
		var dryReport logicalbackup.ImportReport
		if err := json.Unmarshal(dryRec.Body.Bytes(), &dryReport); err != nil {
			t.Fatalf("decode dryRun report: %v", err)
		}
		if !dryReport.DryRun || dryReport.Users.DryRun != 2 || dryReport.Settings.DryRun != 1 {
			t.Fatalf("unexpected dryRun report: %+v", dryReport)
		}
		if dst.beginCount != 0 || dst.importCalls != 0 || len(dst.users) != 0 {
			t.Fatalf("dryRun mutated sink: begin=%d calls=%d users=%d", dst.beginCount, dst.importCalls, len(dst.users))
		}

		// 4. Real import
		impReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/import?dryRun=false&strategy=merge_latest", bytes.NewReader(bundle), testLogicalAdminToken, true)
		impRec := httptest.NewRecorder()
		mux.ServeHTTP(impRec, impReq)
		if impRec.Code != http.StatusOK {
			t.Fatalf("real import status = %d, want 200 (body=%s)", impRec.Code, impRec.Body.String())
		}
		var report logicalbackup.ImportReport
		if err := json.Unmarshal(impRec.Body.Bytes(), &report); err != nil {
			t.Fatalf("decode import report: %v", err)
		}
		if report.DryRun || report.Strategy != logicalbackup.ConflictMergeLatest {
			t.Fatalf("unexpected report header: dryRun=%v strategy=%q", report.DryRun, report.Strategy)
		}
		if report.Users.Imported != 2 || report.WatchStates.Imported != 1 || report.MetadataOverrides.Imported != 1 ||
			report.Collections.Imported != 1 || report.Settings.Imported != 1 {
			t.Fatalf("unexpected import counts: %+v", report)
		}
		if dst.beginCount != 1 || dst.commitCount != 1 || dst.rollbackCount != 0 {
			t.Fatalf("tx counters = (begin=%d commit=%d rollback=%d), want (1,1,0)", dst.beginCount, dst.commitCount, dst.rollbackCount)
		}
		if dst.users["alice"].PasswordHash != "" {
			t.Fatalf("plaintext export leaked PasswordHash into destination")
		}
		if _, hasSecret := dst.settings[logicalSettingNSServerSettings+"|tmdb_api_key"]; hasSecret {
			t.Fatalf("plaintext export leaked secret setting into destination")
		}
	})

	t.Run("age passphrase-encrypted export with secrets & credentials -> inspect -> dryRun -> real import", func(t *testing.T) {
		const passphrase = "correct-horse-battery-staple-2026"
		src := sampleLogicalBackupSource()
		dst := newMemLogicalBackupStore()
		srv := &Server{serverID: "srv-enc", version: "2.4.0"}
		mux := http.NewServeMux()
		srv.registerAdminLogicalBackupRoutesWithDeps(mux, logicalBackupDeps{
			newSource: func() logicalbackup.DataSource { return src },
			newSink:   func() logicalbackup.DataSink { return dst },
			adminAuth: testLogicalAdminAuth,
			now:       func() time.Time { return fixedTime },
		})

		body := `{"includeSecrets":true,"includeCredentials":true,"passphrase":"` + passphrase + `"}`
		exportReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/export", strings.NewReader(body), testLogicalAdminToken, true)
		exportReq.Header.Set("Content-Type", "application/json")
		exportRec := httptest.NewRecorder()
		mux.ServeHTTP(exportRec, exportReq)
		if exportRec.Code != http.StatusOK {
			t.Fatalf("encrypted export status = %d, want 200 (body=%s)", exportRec.Code, exportRec.Body.String())
		}
		if got := exportRec.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Fatalf("Content-Type = %q, want application/octet-stream", got)
		}
		wantDisp := `attachment; filename="goby-logical-backup-20261209-123456.tar.gz.age"`
		if got := exportRec.Header().Get("Content-Disposition"); got != wantDisp {
			t.Fatalf("Content-Disposition = %q, want %q", got, wantDisp)
		}
		bundle := append([]byte(nil), exportRec.Body.Bytes()...)
		if !bytes.HasPrefix(bundle, []byte("age-encryption.org/v1\n")) {
			t.Fatalf("encrypted bundle does not start with age header")
		}

		// Inspect encrypted bundle
		inspectReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/inspect", bytes.NewReader(bundle), testLogicalAdminToken, true)
		inspectReq.Header.Set(adminLogicalBackupPassphraseHdr, passphrase)
		inspectRec := httptest.NewRecorder()
		mux.ServeHTTP(inspectRec, inspectReq)
		if inspectRec.Code != http.StatusOK {
			t.Fatalf("encrypted inspect status = %d, want 200 (body=%s)", inspectRec.Code, inspectRec.Body.String())
		}
		var manifest logicalbackup.Manifest
		if err := json.Unmarshal(inspectRec.Body.Bytes(), &manifest); err != nil {
			t.Fatalf("decode encrypted manifest: %v", err)
		}
		if !manifest.Encrypted || !manifest.IncludesSecrets || !manifest.IncludesCredentials {
			t.Fatalf("unexpected encrypted manifest flags: %+v", manifest)
		}
		if manifest.Streams[logicalbackup.SettingsStream].RecordCount != 2 {
			t.Fatalf("encrypted settings count = %d, want 2 (including secret)", manifest.Streams[logicalbackup.SettingsStream].RecordCount)
		}

		// DryRun encrypted import
		dryReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/import?dryRun=true", bytes.NewReader(bundle), testLogicalAdminToken, true)
		dryReq.Header.Set(adminLogicalBackupPassphraseHdr, passphrase)
		dryRec := httptest.NewRecorder()
		mux.ServeHTTP(dryRec, dryReq)
		if dryRec.Code != http.StatusOK {
			t.Fatalf("encrypted dryRun status = %d, want 200 (body=%s)", dryRec.Code, dryRec.Body.String())
		}
		if dst.importCalls != 0 {
			t.Fatalf("encrypted dryRun mutated sink")
		}

		// Real encrypted import
		impReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/import", bytes.NewReader(bundle), testLogicalAdminToken, true)
		impReq.Header.Set(adminLogicalBackupPassphraseHdr, passphrase)
		impRec := httptest.NewRecorder()
		mux.ServeHTTP(impRec, impReq)
		if impRec.Code != http.StatusOK {
			t.Fatalf("encrypted import status = %d, want 200 (body=%s)", impRec.Code, impRec.Body.String())
		}
		var report logicalbackup.ImportReport
		if err := json.Unmarshal(impRec.Body.Bytes(), &report); err != nil {
			t.Fatalf("decode encrypted report: %v", err)
		}
		if report.Settings.Imported != 2 || report.Users.Imported != 2 {
			t.Fatalf("unexpected encrypted import counts: %+v", report)
		}
		if dst.users["alice"].PasswordHash == "" {
			t.Fatalf("encrypted import did not preserve PasswordHash")
		}
		if _, hasSecret := dst.settings[logicalSettingNSServerSettings+"|tmdb_api_key"]; !hasSecret {
			t.Fatalf("encrypted import did not preserve secret setting")
		}
	})
}

func TestAdminLogicalBackupRejectsTamperedWrongPassphraseAndInvalidQuery(t *testing.T) {
	const passphrase = "vault-passphrase-for-tamper-test"
	src := sampleLogicalBackupSource()

	var plainBundle bytes.Buffer
	if _, err := logicalbackup.Export(context.Background(), &plainBundle, src, logicalbackup.ExportOptions{
		ServerID: "srv-1",
	}); err != nil {
		t.Fatalf("export plain: %v", err)
	}
	var encBundle bytes.Buffer
	if _, err := logicalbackup.Export(context.Background(), &encBundle, src, logicalbackup.ExportOptions{
		ServerID:       "srv-1",
		IncludeSecrets: true,
		AgePassphrase:  passphrase,
	}); err != nil {
		t.Fatalf("export enc: %v", err)
	}

	tamperedPlain := append([]byte(nil), plainBundle.Bytes()...)
	tamperedPlain[len(tamperedPlain)/2] ^= 0xff

	tamperedEnc := append([]byte(nil), encBundle.Bytes()...)
	tamperedEnc[len(tamperedEnc)-10] ^= 0xff

	dst := newMemLogicalBackupStore()
	srv := &Server{serverID: "srv-1", version: "1.0.0"}
	mux := http.NewServeMux()
	srv.registerAdminLogicalBackupRoutesWithDeps(mux, logicalBackupDeps{
		newSource: func() logicalbackup.DataSource { return src },
		newSink:   func() logicalbackup.DataSink { return dst },
		adminAuth: testLogicalAdminAuth,
	})

	cases := []struct {
		name       string
		target     string
		body       []byte
		passphrase string
		wantCode   string
	}{
		{"inspect tampered plaintext", "/admin/v1/logical-backups/inspect", tamperedPlain, "", "invalid_bundle"},
		{"import tampered plaintext", "/admin/v1/logical-backups/import", tamperedPlain, "", "invalid_bundle"},
		{"inspect tampered encrypted", "/admin/v1/logical-backups/inspect", tamperedEnc, passphrase, "decryption_failed"},
		{"import tampered encrypted", "/admin/v1/logical-backups/import", tamperedEnc, passphrase, "decryption_failed"},
		{"inspect wrong passphrase", "/admin/v1/logical-backups/inspect", encBundle.Bytes(), "wrong-passphrase", "decryption_failed"},
		{"import wrong passphrase", "/admin/v1/logical-backups/import", encBundle.Bytes(), "wrong-passphrase", "decryption_failed"},
		{"inspect missing passphrase", "/admin/v1/logical-backups/inspect", encBundle.Bytes(), "", "decryption_required"},
		{"import missing passphrase", "/admin/v1/logical-backups/import", encBundle.Bytes(), "", "decryption_required"},
		{"import invalid strategy", "/admin/v1/logical-backups/import?strategy=clobber", plainBundle.Bytes(), "", "invalid_input"},
		{"import invalid dryRun", "/admin/v1/logical-backups/import?dryRun=maybe", plainBundle.Bytes(), "", "invalid_input"},
		{"import unknown query param", "/admin/v1/logical-backups/import?foo=bar", plainBundle.Bytes(), "", "invalid_input"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newAdminLogicalRequest(http.MethodPost, tc.target, bytes.NewReader(tc.body), testLogicalAdminToken, true)
			if tc.passphrase != "" {
				req.Header.Set(adminLogicalBackupPassphraseHdr, tc.passphrase)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
			}
			if code, _ := decodeAPIErrorEnvelope(t, rec); code != tc.wantCode {
				t.Fatalf("code = %q, want %q", code, tc.wantCode)
			}
		})
	}

	if dst.beginCount != 0 || dst.importCalls != 0 || len(dst.users) != 0 {
		t.Fatalf("rejected requests mutated sink: begin=%d calls=%d users=%d", dst.beginCount, dst.importCalls, len(dst.users))
	}

	t.Run("mid-import sink error triggers transactional rollback", func(t *testing.T) {
		rollbackSink := newMemLogicalBackupStore()
		rollbackSink.failOnSetting = "max_width"
		rbMux := http.NewServeMux()
		srv.registerAdminLogicalBackupRoutesWithDeps(rbMux, logicalBackupDeps{
			newSource: func() logicalbackup.DataSource { return src },
			newSink:   func() logicalbackup.DataSink { return rollbackSink },
			adminAuth: testLogicalAdminAuth,
		})

		req := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/import", bytes.NewReader(plainBundle.Bytes()), testLogicalAdminToken, true)
		rec := httptest.NewRecorder()
		rbMux.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 (body=%s)", rec.Code, rec.Body.String())
		}
		if rollbackSink.beginCount != 1 || rollbackSink.rollbackCount != 1 || rollbackSink.commitCount != 0 {
			t.Fatalf("tx counts = (begin=%d commit=%d rollback=%d), want (1,0,1)", rollbackSink.beginCount, rollbackSink.commitCount, rollbackSink.rollbackCount)
		}
		if len(rollbackSink.users) != 0 {
			t.Fatalf("rollback failed to restore pre-import users: got %d", len(rollbackSink.users))
		}
	})
}

func TestAdminLogicalBackupMergeLatestDeterministicHTTP(t *testing.T) {
	tOlder := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	tNewer := time.Date(2026, 11, 15, 20, 0, 0, 0, time.UTC)

	src := newMemLogicalBackupStore()
	src.addUser(logicalbackup.UserRecord{Username: "Alice", NormalizedName: "alice", IsAdmin: true})
	// Case 1: Incoming is strictly newer -> takes incoming position & timestamp, merges Favorite/Played/PlayCount monotonically.
	src.addWatchState(logicalbackup.WatchStateRecord{
		Username:              "Alice",
		MediaType:             "Movie",
		LibraryName:           "Movies",
		RelativePath:          "Dune.mkv",
		Played:                true,
		IsFavorite:            false,
		PlaybackPositionTicks: 900_000,
		PlayCount:             3,
		LastPlayedAt:          tNewer,
	})
	// Case 2: Existing is strictly newer -> preserves existing position & timestamp, but OR-merges incoming IsFavorite=true.
	src.addWatchState(logicalbackup.WatchStateRecord{
		Username:              "Alice",
		MediaType:             "Movie",
		LibraryName:           "Movies",
		RelativePath:          "Arrival.mkv",
		Played:                false,
		IsFavorite:            true,
		PlaybackPositionTicks: 100_000,
		PlayCount:             1,
		LastPlayedAt:          tOlder,
	})

	dst := newMemLogicalBackupStore()
	dst.addUser(logicalbackup.UserRecord{Username: "Alice", NormalizedName: "alice", IsAdmin: true})
	dst.addWatchState(logicalbackup.WatchStateRecord{
		Username:              "Alice",
		MediaType:             "Movie",
		LibraryName:           "Movies",
		RelativePath:          "Dune.mkv",
		Played:                false,
		IsFavorite:            true,
		PlaybackPositionTicks: 300_000,
		PlayCount:             1,
		LastPlayedAt:          tOlder,
	})
	dst.addWatchState(logicalbackup.WatchStateRecord{
		Username:              "Alice",
		MediaType:             "Movie",
		LibraryName:           "Movies",
		RelativePath:          "Arrival.mkv",
		Played:                true,
		IsFavorite:            false,
		PlaybackPositionTicks: 500_000,
		PlayCount:             2,
		LastPlayedAt:          tNewer,
	})

	srv := &Server{serverID: "srv-merge", version: "1.0.0"}
	mux := http.NewServeMux()
	srv.registerAdminLogicalBackupRoutesWithDeps(mux, logicalBackupDeps{
		newSource: func() logicalbackup.DataSource { return src },
		newSink:   func() logicalbackup.DataSink { return dst },
		adminAuth: testLogicalAdminAuth,
	})

	// Export from source over HTTP
	expReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/export", nil, testLogicalAdminToken, true)
	expRec := httptest.NewRecorder()
	mux.ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusOK {
		t.Fatalf("export status = %d, want 200", expRec.Code)
	}
	bundle := append([]byte(nil), expRec.Body.Bytes()...)

	// Import with omitted strategy (defaults to merge_latest)
	impReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/import", bytes.NewReader(bundle), testLogicalAdminToken, true)
	impRec := httptest.NewRecorder()
	mux.ServeHTTP(impRec, impReq)
	if impRec.Code != http.StatusOK {
		t.Fatalf("import status = %d, want 200 (body=%s)", impRec.Code, impRec.Body.String())
	}
	var report logicalbackup.ImportReport
	if err := json.Unmarshal(impRec.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.Strategy != logicalbackup.ConflictMergeLatest {
		t.Fatalf("default strategy = %q, want %q", report.Strategy, logicalbackup.ConflictMergeLatest)
	}
	if report.WatchStates.Updated != 2 {
		t.Fatalf("watch_states.updated = %d, want 2 (report=%+v)", report.WatchStates.Updated, report)
	}

	dune := dst.watchStates["alice|Movies|Dune.mkv"]
	if !dune.Played || !dune.IsFavorite || dune.PlayCount != 3 || dune.PlaybackPositionTicks != 900_000 || !dune.LastPlayedAt.Equal(tNewer) {
		t.Fatalf("unexpected merged Dune state: %+v", dune)
	}

	arrival := dst.watchStates["alice|Movies|Arrival.mkv"]
	if !arrival.Played || !arrival.IsFavorite || arrival.PlayCount != 2 || arrival.PlaybackPositionTicks != 500_000 || !arrival.LastPlayedAt.Equal(tNewer) {
		t.Fatalf("unexpected merged Arrival state: %+v", arrival)
	}

	// Re-importing the exact same bundle under merge_latest should be idempotent (0 updates, 2 skipped).
	reimpReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/import?strategy=merge_latest", bytes.NewReader(bundle), testLogicalAdminToken, true)
	reimpRec := httptest.NewRecorder()
	mux.ServeHTTP(reimpRec, reimpReq)
	if reimpRec.Code != http.StatusOK {
		t.Fatalf("re-import status = %d, want 200", reimpRec.Code)
	}
	var reReport logicalbackup.ImportReport
	if err := json.Unmarshal(reimpRec.Body.Bytes(), &reReport); err != nil {
		t.Fatalf("decode re-import report: %v", err)
	}
	if reReport.WatchStates.Skipped != 2 || reReport.WatchStates.Updated != 0 {
		t.Fatalf("idempotent re-import watch_states = %+v, want Skipped=2 Updated=0", reReport.WatchStates)
	}

	// Verify strategy=skip leaves existing untouched even if incoming differs.
	dstSkip := newMemLogicalBackupStore()
	dstSkip.addWatchState(logicalbackup.WatchStateRecord{
		Username:              "Alice",
		MediaType:             "Movie",
		LibraryName:           "Movies",
		RelativePath:          "Dune.mkv",
		Played:                false,
		PlaybackPositionTicks: 42,
		PlayCount:             0,
		LastPlayedAt:          tOlder,
	})
	skipMux := http.NewServeMux()
	srv.registerAdminLogicalBackupRoutesWithDeps(skipMux, logicalBackupDeps{
		newSource: func() logicalbackup.DataSource { return src },
		newSink:   func() logicalbackup.DataSink { return dstSkip },
		adminAuth: testLogicalAdminAuth,
	})
	skipReq := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/import?strategy=skip", bytes.NewReader(bundle), testLogicalAdminToken, true)
	skipRec := httptest.NewRecorder()
	skipMux.ServeHTTP(skipRec, skipReq)
	if skipRec.Code != http.StatusOK {
		t.Fatalf("skip import status = %d, want 200", skipRec.Code)
	}
	if dstSkip.watchStates["alice|Movies|Dune.mkv"].PlaybackPositionTicks != 42 {
		t.Fatalf("strategy=skip overwrote existing watch state: %+v", dstSkip.watchStates["alice|Movies|Dune.mkv"])
	}
}

func TestAdminLogicalBackupConcurrentRequestsRace(t *testing.T) {
	src := sampleLogicalBackupSource()
	srv := &Server{serverID: "srv-race", version: "1.0.0"}
	mux := http.NewServeMux()
	srv.registerAdminLogicalBackupRoutesWithDeps(mux, logicalBackupDeps{
		newSource: func() logicalbackup.DataSource { return src },
		newSink:   func() logicalbackup.DataSink { return newMemLogicalBackupStore() },
		adminAuth: testLogicalAdminAuth,
	})

	var seedBundle bytes.Buffer
	if _, err := logicalbackup.Export(context.Background(), &seedBundle, src, logicalbackup.ExportOptions{ServerID: "srv-race"}); err != nil {
		t.Fatalf("seed export: %v", err)
	}
	bundleBytes := seedBundle.Bytes()

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 4; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			req := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/export", nil, testLogicalAdminToken, true)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errs <- errors.New("export failed: " + rec.Body.String())
			}
		}()
		go func() {
			defer wg.Done()
			req := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/inspect", bytes.NewReader(bundleBytes), testLogicalAdminToken, true)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errs <- errors.New("inspect failed: " + rec.Body.String())
			}
		}()
		go func() {
			defer wg.Done()
			req := newAdminLogicalRequest(http.MethodPost, "/admin/v1/logical-backups/import?strategy=merge_latest", bytes.NewReader(bundleBytes), testLogicalAdminToken, true)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errs <- errors.New("import failed: " + rec.Body.String())
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestAdminLogicalBackupStoreHelpers(t *testing.T) {
	t.Run("isSecretSettingKey detects sensitive keys", func(t *testing.T) {
		for _, k := range []string{"tmdb_api_key", "jwt_signing_key", "worker_secret", "smtp_password", "oauth_token", "configuration_ciphertext"} {
			if !isSecretSettingKey(k) {
				t.Errorf("isSecretSettingKey(%q) = false, want true", k)
			}
		}
		for _, k := range []string{"max_width", "ui_culture", "server_name", "sort_remove_words"} {
			if isSecretSettingKey(k) {
				t.Errorf("isSecretSettingKey(%q) = true, want false", k)
			}
		}
	})

	t.Run("policy IsHidden round-trip", func(t *testing.T) {
		if extractPolicyIsHidden([]byte(`{"IsHidden":true}`)) != true {
			t.Fatal("expected IsHidden=true")
		}
		if extractPolicyIsHidden([]byte(`{}`)) != false {
			t.Fatal("expected IsHidden=false")
		}
		updated := ensurePolicyIsHidden(json.RawMessage(`{"EnableAllFolders":true}`), true)
		if !extractPolicyIsHidden(updated) {
			t.Fatalf("ensurePolicyIsHidden did not set IsHidden: %s", string(updated))
		}
	})

	t.Run("metadata override record and patch round-trip", func(t *testing.T) {
		overridesRaw := []byte(`{"Name":"Custom Title","SortName":"custom title","OriginalTitle":"Orig","Overview":"Desc","ProductionYear":2024,"Genres":["Drama"],"Tags":["4K"],"OfficialRating":"PG-13"}`)
		lockedRaw := []byte(`{"Name":"Custom Title","Overview":"Desc"}`)

		rec, err := buildMetadataOverrideRecord("Movie", "Movies", "Film/film.mkv", map[string]string{"tmdb": "123"}, overridesRaw, lockedRaw)
		if err != nil {
			t.Fatalf("buildMetadataOverrideRecord: %v", err)
		}
		if rec.Title != "Custom Title" || rec.ProductionYear != 2024 || !reflect.DeepEqual(rec.LockedFields, []string{"Name", "Overview"}) {
			t.Fatalf("unexpected override record: %+v", rec)
		}

		outOverrides, outLocked, err := buildMetadataOverridePatch(rec)
		if err != nil {
			t.Fatalf("buildMetadataOverridePatch: %v", err)
		}
		if _, ok := outOverrides["OfficialRating"]; !ok {
			t.Fatalf("custom override key OfficialRating was lost: %+v", outOverrides)
		}
		if len(outLocked) != 2 {
			t.Fatalf("expected 2 locked fields, got %+v", outLocked)
		}
	})
}
