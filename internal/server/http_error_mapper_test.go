package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/activity"
	"github.com/moooyo/goby/internal/artwork"
	"github.com/moooyo/goby/internal/backupstore"
	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/dynamicsource"
	"github.com/moooyo/goby/internal/events"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/notificationjournal"
	"github.com/moooyo/goby/internal/notifications"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/providerconfig"
	"github.com/moooyo/goby/internal/providers"
	"github.com/moooyo/goby/internal/recovery"
	"github.com/moooyo/goby/internal/settings"
	"github.com/moooyo/goby/internal/subtitle"
	"github.com/moooyo/goby/internal/subtitlecache"
	"github.com/moooyo/goby/internal/tasks"
	"github.com/moooyo/goby/internal/timeshift"
	"github.com/moooyo/goby/internal/transcode"
	"github.com/moooyo/goby/internal/updates"
)

func TestDomainErrorMapperPrecedenceAndFallback(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	cases := []struct {
		name       string
		path       string
		invoke     func(w http.ResponseWriter, r *http.Request)
		wantStatus int
		wantCode   string
	}{
		{
			name: "audio waveform conflict",
			path: "/admin/v1/audio-waveforms",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.audioWaveformError(w, r, fmt.Errorf("wrap: %w", library.ErrAudioWaveformStorageConflict))
			},
			wantStatus: http.StatusConflict,
			wantCode:   "audio_waveform_conflict",
		},
		{
			name:       "audio waveform falls back to library error",
			path:       "/admin/v1/audio-waveforms",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.audioWaveformError(w, r, library.ErrNotFound) },
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name: "subtitle timeline stale",
			path: "/admin/v1/subtitle-timelines",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.subtitleTimelineError(w, r, library.ErrSubtitleTimelineStale)
			},
			wantStatus: http.StatusNotFound,
			wantCode:   "subtitle_timeline_stale",
		},
		{
			name:       "intro conflict",
			path:       "/admin/v1/items/1/intro",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.introError(w, r, library.ErrIntroRevisionConflict) },
			wantStatus: http.StatusConflict,
			wantCode:   "intro_revision_conflict",
		},
		{
			name:       "credits conflict",
			path:       "/admin/v1/items/1/credits",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.creditsError(w, r, library.ErrCreditsRevisionConflict) },
			wantStatus: http.StatusConflict,
			wantCode:   "credits_revision_conflict",
		},
		{
			name:       "root binding conflict",
			path:       "/admin/v1/libraries/1/roots/2/binding",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.rootBindingError(w, r, library.ErrRootBindingConflict) },
			wantStatus: http.StatusConflict,
			wantCode:   "root_binding_conflict",
		},
		{
			name: "local backdrop rejected",
			path: "/admin/v1/local-backdrop",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.localBackdropError(w, r, library.ErrLocalBackdropRejected)
			},
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "local_backdrop_rejected",
		},
		{
			name: "provider config conflict",
			path: "/admin/v1/providers/tmdb/configuration",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.providerConfigurationError(w, r, providerconfig.ErrConflict)
			},
			wantStatus: http.StatusConflict,
			wantCode:   "revision_conflict",
		},
		{
			name:       "core update busy",
			path:       "/admin/v1/updates",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.coreUpdateError(w, r, updates.ErrBusy) },
			wantStatus: http.StatusConflict,
			wantCode:   "update_check_busy",
		},
		{
			name: "admin destination inactive",
			path: "/admin/v1/notification-destinations/1/test",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.adminDestinationError(w, r, notifications.ErrDestinationInactive)
			},
			wantStatus: http.StatusConflict,
			wantCode:   "notification_destination_inactive",
		},
		{
			name: "media operation recovery required",
			path: "/admin/v1/media-operations",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.mediaOperationError(w, r, library.ErrMediaOperationRecovery)
			},
			wantStatus: http.StatusConflict,
			wantCode:   "recovery_required",
		},
		{
			name:       "identity journal capacity",
			path:       "/admin/v1/users",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.identityError(w, r, notificationjournal.ErrCapacity) },
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "notification_capacity",
		},
		{
			name:       "identity unauthorized on admin path",
			path:       "/admin/v1/users",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.identityError(w, r, identity.ErrUnauthorized) },
			wantStatus: http.StatusUnauthorized,
			wantCode:   "invalid_credentials",
		},
		{
			name:       "library unknown falls back to 500",
			path:       "/admin/v1/libraries",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.libraryError(w, r, errors.New("boom")) },
			wantStatus: http.StatusInternalServerError,
			wantCode:   "internal_error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			tc.invoke(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			var payload struct {
				Error struct {
					Code    string `json:"Code"`
					Message string `json:"Message"`
				} `json:"Error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if payload.Error.Code != tc.wantCode || payload.Error.Message == "" {
				t.Fatalf("got code=%q message=%q, want code=%q non-empty message", payload.Error.Code, payload.Error.Message, tc.wantCode)
			}
		})
	}
}

func TestConsolidatedDomainErrorMappers(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	cases := []struct {
		name           string
		path           string
		invoke         func(w http.ResponseWriter, r *http.Request)
		wantStatus     int
		wantCode       string
		wantRetryAfter string
	}{
		{
			name:       "adminBackup timeout",
			path:       "/admin/v1/backups",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.adminBackupError(w, r, context.DeadlineExceeded) },
			wantStatus: http.StatusRequestTimeout,
			wantCode:   "request_timeout",
		},
		{
			name:       "adminBackup fallback unavailable",
			path:       "/admin/v1/backups",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.adminBackupError(w, r, errors.New("storage down")) },
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "backup_unavailable",
		},
		{
			name: "adminBackup precedence conflict over busy",
			path: "/admin/v1/backups",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.adminBackupError(w, r, errors.Join(recovery.ErrConflict, backupstore.ErrBusy))
			},
			wantStatus: http.StatusConflict,
			wantCode:   "conflict",
		},
		{
			name:       "device native projection limit",
			path:       "/admin/v1/devices",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.deviceError(w, r, identity.ErrDeviceEligibilityLimit) },
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "device_projection_limit",
		},
		{
			name:       "device native invalid input field error",
			path:       "/admin/v1/devices",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.deviceError(w, r, identity.ErrInvalidInput) },
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_input",
		},
		{
			name: "mediaAnalysis suppressed",
			path: "/admin/v1/media-analysis",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.mediaAnalysisError(w, r, library.ErrAnalysisSuppressed)
			},
			wantStatus: http.StatusConflict,
			wantCode:   "analysis_suppressed",
		},
		{
			name: "mediaAnalysis invalid input takes precedence over not found",
			path: "/admin/v1/media-analysis",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.mediaAnalysisError(w, r, errors.Join(library.ErrInvalidInput, library.ErrNotFound))
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_input",
		},
		{
			name:       "adminMetadata revision conflict",
			path:       "/admin/v1/items/1/metadata",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.adminMetadataError(w, r, library.ErrRevisionConflict) },
			wantStatus: http.StatusConflict,
			wantCode:   "revision_conflict",
		},
		{
			name:       "adminPlayback client offline",
			path:       "/admin/v1/playback",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.adminPlaybackError(w, r, errAdminPlaybackOffline) },
			wantStatus: http.StatusConflict,
			wantCode:   "playback_client_offline",
		},
		{
			name: "adminPlayback delegates session forbidden",
			path: "/admin/v1/playback",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.adminPlaybackError(w, r, identity.ErrClientSessionForbidden)
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "session_access_denied",
		},
		{
			name:       "adminPlayback fallback to remoteCommandError",
			path:       "/admin/v1/playback",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.adminPlaybackError(w, r, events.ErrMessageTooLarge) },
			wantStatus: http.StatusRequestEntityTooLarge,
			wantCode:   "remote_command_limit",
		},
		{
			name: "serverPolicy remote access disabled",
			path: "/admin/v1/server-policy",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.serverPolicyError(w, r, settings.ErrServerPolicyDenied)
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "remote_access_disabled",
		},
		{
			name:       "serverPolicy falls back to settingsError",
			path:       "/admin/v1/server-policy",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.serverPolicyError(w, r, settings.ErrRevisionConflict) },
			wantStatus: http.StatusConflict,
			wantCode:   "revision_conflict",
		},
		{
			name: "adminSession not found",
			path: "/admin/v1/sessions/1",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.adminSessionError(w, r, identity.ErrManagedSessionNotFound)
			},
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:       "settings unavailable",
			path:       "/admin/v1/settings",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.settingsError(w, r, settings.ErrStoredSettings) },
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "settings_unavailable",
		},
		{
			name:       "task active run conflict",
			path:       "/admin/v1/tasks/1/runs",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.taskError(w, r, tasks.ErrActiveRunConflict) },
			wantStatus: http.StatusConflict,
			wantCode:   "active_run_conflict",
		},
		{
			name:       "task fallback 500",
			path:       "/admin/v1/tasks/1/runs",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.taskError(w, r, errors.New("unexpected")) },
			wantStatus: http.StatusInternalServerError,
			wantCode:   "internal_error",
		},
		{
			name:       "managedUser last administrator",
			path:       "/admin/v1/users/1",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.managedUserError(w, r, identity.ErrLastAdministrator) },
			wantStatus: http.StatusConflict,
			wantCode:   "last_administrator",
		},
		{
			name:           "analysisPreview busy sets Retry-After",
			path:           "/admin/v1/items/1/previews",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.analysisPreviewError(w, r, artwork.ErrLimitExceeded) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "preview_limit",
			wantRetryAfter: "2",
		},
		{
			name: "applicationKey vault unavailable",
			path: "/admin/v1/api-keys",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.applicationKeyError(w, r, identity.ErrApplicationKeyVaultMissing)
			},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "key_vault_unavailable",
		},
		{
			name: "artworkManagement conflict precedes unauthorized",
			path: "/admin/v1/items/1/images",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.artworkManagementError(w, r, errors.Join(artwork.ErrManagedConflict, identity.ErrUnauthorized))
			},
			wantStatus: http.StatusConflict,
			wantCode:   "artwork_conflict",
		},
		{
			name:           "artworkManagement limit sets Retry-After",
			path:           "/admin/v1/items/1/images",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.artworkManagementError(w, r, artwork.ErrManagedLimit) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "artwork_limit",
			wantRetryAfter: "2",
		},
		{
			name:           "audio busy sets Retry-After",
			path:           "/api/audio/1",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.audioError(w, r, transcode.ErrQuota) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "RateLimitExceeded",
			wantRetryAfter: "2",
		},
		{
			name:       "audio cancelled with live request context",
			path:       "/api/audio/1",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.audioError(w, r, context.Canceled) },
			wantStatus: http.StatusNotFound,
			wantCode:   "audio_cancelled",
		},
		{
			name:       "clientSessionSnapshot library not found",
			path:       "/api/sessions",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.clientSessionSnapshotError(w, r, library.ErrNotFound) },
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:       "clientSession invalid input",
			path:       "/api/sessions",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.clientSessionError(w, r, identity.ErrInvalidInput) },
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_session_request",
		},
		{
			name:           "dynamicSubtitle not ready sets Retry-After 1",
			path:           "/api/subtitles/dynamic",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.dynamicSubtitleError(w, r, subtitle.ErrLiveNotReady) },
			wantStatus:     http.StatusServiceUnavailable,
			wantCode:       "subtitles_not_ready",
			wantRetryAfter: "1",
		},
		{
			name:       "dynamicSubtitle delegates timeshift window expired",
			path:       "/api/subtitles/dynamic",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.dynamicSubtitleError(w, r, timeshift.ErrWindowExpired) },
			wantStatus: http.StatusGone,
			wantCode:   "window_expired",
		},
		{
			name:           "dynamicWindow snapshot changed sets Retry-After 1",
			path:           "/api/timeshift",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.dynamicWindowError(w, r, timeshift.ErrSnapshotChanged) },
			wantStatus:     http.StatusServiceUnavailable,
			wantCode:       "window_changed",
			wantRetryAfter: "1",
		},
		{
			name:           "dynamicWindow quota sets Retry-After 2",
			path:           "/api/timeshift",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.dynamicWindowError(w, r, timeshift.ErrQuota) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "timeshift_limit",
			wantRetryAfter: "2",
		},
		{
			name: "episodeRoster source revision conflict",
			path: "/admin/v1/series/1/episode-roster",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.episodeRosterError(w, r, library.ErrEpisodeRosterSourceRevision)
			},
			wantStatus: http.StatusConflict,
			wantCode:   "source_revision_conflict",
		},
		{
			name:           "hls busy sets Retry-After 2",
			path:           "/api/hls/1/master.m3u8",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.hlsError(w, r, transcode.ErrBusy) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "RateLimitExceeded",
			wantRetryAfter: "2",
		},
		{
			name:       "hls cancelled with live request context",
			path:       "/api/hls/1/master.m3u8",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.hlsError(w, r, context.Canceled) },
			wantStatus: http.StatusNotFound,
			wantCode:   "hls_not_found",
		},
		{
			name:           "image busy sets Retry-After 2",
			path:           "/api/items/1/images/Primary",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.imageError(w, r, library.ErrBusy) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "image_read_limit",
			wantRetryAfter: "2",
		},
		{
			name:           "liveStream delegates transcode busy to hlsError",
			path:           "/api/livestreams",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.liveStreamError(w, r, transcode.ErrBusy) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "RateLimitExceeded",
			wantRetryAfter: "2",
		},
		{
			name:           "liveStream dynamic source busy sets Retry-After 2",
			path:           "/api/livestreams",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.liveStreamError(w, r, dynamicsource.ErrBusy) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "live_stream_limit",
			wantRetryAfter: "2",
		},
		{
			name:           "downloadMedia busy sets Retry-After 2",
			path:           "/api/items/1/download",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.downloadMediaError(w, r, library.ErrBusy) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "stream_limit",
			wantRetryAfter: "2",
		},
		{
			name:       "downloadMedia source changed maps to library unavailable",
			path:       "/api/items/1/download",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.downloadMediaError(w, r, library.ErrSourceChanged) },
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "library_unavailable",
		},
		{
			name:           "mediaManagement busy sets Retry-After 2",
			path:           "/api/items/1",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.mediaManagementError(w, r, library.ErrBusy) },
			wantStatus:     http.StatusConflict,
			wantCode:       "library_busy",
			wantRetryAfter: "2",
		},
		{
			name:       "observability diagnostic unavailable",
			path:       "/admin/v1/diagnostics",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.observabilityError(w, r, diagnostics.ErrBusy, true) },
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "diagnostics_unavailable",
		},
		{
			name: "observability activity unavailable",
			path: "/admin/v1/activity",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.observabilityError(w, r, activity.ErrUnavailable, false)
			},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "activity_unavailable",
		},
		{
			name:           "playback busy sets Retry-After 2",
			path:           "/api/items/1/playbackinfo",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.playbackError(w, r, library.ErrBusy) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "RateLimitExceeded",
			wantRetryAfter: "2",
		},
		{
			name:       "provider quota has no Retry-After",
			path:       "/admin/v1/providers/search",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.providerError(w, r, providers.ErrQuota) },
			wantStatus: http.StatusTooManyRequests,
			wantCode:   "provider_quota",
		},
		{
			name:           "provider artwork limit delegates with Retry-After",
			path:           "/admin/v1/providers/search",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.providerError(w, r, artwork.ErrManagedLimit) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "artwork_limit",
			wantRetryAfter: "2",
		},
		{
			name:       "remoteCommand fallback unavailable",
			path:       "/api/sessions/1/command",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.remoteCommandError(w, r, errors.New("transport down")) },
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "remote_command_unavailable",
		},
		{
			name:           "subtitle preparing sets Retry-After and preparing header",
			path:           "/api/subtitles/1",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.subtitleError(w, r, subtitlecache.ErrPreparing) },
			wantStatus:     http.StatusServiceUnavailable,
			wantCode:       "subtitle_preparing",
			wantRetryAfter: "2",
		},
		{
			name:       "subtitle limit exceeded",
			path:       "/api/subtitles/1",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.subtitleError(w, r, media.ErrOutputLimit) },
			wantStatus: http.StatusRequestEntityTooLarge,
			wantCode:   "subtitle_limit",
		},
		{
			name:       "preference limit exceeded",
			path:       "/admin/v1/users/1/preferences",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.preferenceError(w, r, identity.ErrUserSettingsLimit) },
			wantStatus: http.StatusRequestEntityTooLarge,
			wantCode:   "preferences_limit",
		},
		{
			name:       "preference falls back to managedUserError",
			path:       "/admin/v1/users/1/preferences",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.preferenceError(w, r, identity.ErrRevisionConflict) },
			wantStatus: http.StatusConflict,
			wantCode:   "revision_conflict",
		},
		{
			name:       "video library not found delegates to libraryError",
			path:       "/api/videos/1/stream",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.videoError(w, r, library.ErrNotFound) },
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:       "video job not found maps to video_not_found",
			path:       "/api/videos/1/stream",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.videoError(w, r, transcode.ErrJobNotFound) },
			wantStatus: http.StatusNotFound,
			wantCode:   "video_not_found",
		},
		{
			name:           "video busy sets Retry-After 2",
			path:           "/api/videos/1/stream",
			invoke:         func(w http.ResponseWriter, r *http.Request) { s.videoError(w, r, transcode.ErrBusy) },
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "RateLimitExceeded",
			wantRetryAfter: "2",
		},
		{
			name:       "video invalid playback request",
			path:       "/api/videos/1/stream",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.videoError(w, r, playback.ErrInvalidRequest) },
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_video_request",
		},
		{
			name:       "scheduledTask unsupported trigger returns JSON apiError",
			path:       "/api/ScheduledTasks/1/Triggers",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.scheduledTaskError(w, r, errUnsupportedTaskTrigger) },
			wantStatus: http.StatusBadRequest,
			wantCode:   "unsupported_trigger",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			tc.invoke(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := rec.Header().Get("Retry-After"); got != tc.wantRetryAfter {
				t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetryAfter)
			}
			var payload struct {
				Error struct {
					Code    string `json:"Code"`
					Message string `json:"Message"`
				} `json:"Error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("unmarshal response: %v (body=%s)", err, rec.Body.String())
			}
			if payload.Error.Code != tc.wantCode || payload.Error.Message == "" {
				t.Fatalf("got code=%q message=%q, want code=%q non-empty message", payload.Error.Code, payload.Error.Message, tc.wantCode)
			}
		})
	}
}

func TestEmbyTextErrorMappers(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	actor := identity.Principal{User: identity.User{Name: "alice"}}

	cases := []struct {
		name       string
		path       string
		invoke     func(w http.ResponseWriter, r *http.Request)
		wantStatus int
		wantBody   string
	}{
		{
			name: "configuration forbidden includes feature name",
			path: "/emby/System/Configuration",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.configurationError(w, r, identity.ErrClientSessionForbidden, "ManageServer")
			},
			wantStatus: http.StatusForbidden,
			wantBody:   "User alice does not have access to ManageServer feature.",
		},
		{
			name: "configuration invalid input",
			path: "/emby/System/Configuration",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.configurationError(w, r, settings.ErrInvalidInput, "ManageServer")
			},
			wantStatus: http.StatusBadRequest,
			wantBody:   "Supply valid supported configuration fields.",
		},
		{
			name: "embyObservability diagnostic unavailable",
			path: "/emby/System/Logs",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.embyObservabilityError(w, r, diagnostics.ErrUnavailable, true)
			},
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   "Diagnostic logs are currently unavailable.",
		},
		{
			name: "embyObservability forbidden",
			path: "/emby/System/Logs",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.embyObservabilityError(w, r, identity.ErrClientSessionForbidden, true)
			},
			wantStatus: http.StatusForbidden,
			wantBody:   "User alice does not have access to ManageServer feature.",
		},
		{
			name:       "scheduledTask not found plain text",
			path:       "/emby/ScheduledTasks/1",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.scheduledTaskError(w, r, tasks.ErrNotFound) },
			wantStatus: http.StatusNotFound,
			wantBody:   "Task not found",
		},
		{
			name:       "scheduledTask not running plain text",
			path:       "/emby/ScheduledTasks/Running/1",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.scheduledTaskError(w, r, tasks.ErrNotRunning) },
			wantStatus: http.StatusInternalServerError,
			wantBody:   "Cannot cancel a Task unless it is in the Running state.",
		},
		{
			name: "userSettings forbidden plain text",
			path: "/emby/UserSettings/1",
			invoke: func(w http.ResponseWriter, r *http.Request) {
				s.userSettingsError(w, r, identity.ErrClientSessionForbidden)
			},
			wantStatus: http.StatusForbidden,
			wantBody:   "The requested user settings are not accessible.",
		},
		{
			name:       "userSettings invalid input plain text",
			path:       "/emby/UserSettings/1",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.userSettingsError(w, r, identity.ErrInvalidInput) },
			wantStatus: http.StatusBadRequest,
			wantBody:   "Supply a valid user settings object.",
		},
		{
			name:       "device compatibility not found plain text",
			path:       "/emby/Devices/Info",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.deviceError(w, r, identity.ErrDeviceNotFound) },
			wantStatus: http.StatusNotFound,
			wantBody:   "Exception of type 'MediaBrowser.Common.Extensions.ResourceNotFoundException' was thrown.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req = req.WithContext(context.WithValue(req.Context(), principalKey, actor))
			tc.invoke(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "text/plain" {
				t.Fatalf("Content-Type = %q, want text/plain", ct)
			}
			if rec.Body.String() != tc.wantBody {
				t.Fatalf("body = %q, want %q", rec.Body.String(), tc.wantBody)
			}
		})
	}
}

func TestServerCloseUnifiedNilSafeAndIdempotent(t *testing.T) {
	// Zero-value Server with sockets == nil must still execute the single unified
	// shutdown pipeline cleanly and idempotently.
	s := &Server{}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	select {
	case <-s.shutdownDone:
	default:
		t.Fatal("shutdownDone channel was not closed")
	}
}
