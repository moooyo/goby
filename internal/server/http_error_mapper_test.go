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

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/notificationjournal"
	"github.com/moooyo/goby/internal/notifications"
	"github.com/moooyo/goby/internal/providerconfig"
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
			name:       "audio waveform conflict",
			path:       "/admin/v1/audio-waveforms",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.audioWaveformError(w, r, fmt.Errorf("wrap: %w", library.ErrAudioWaveformStorageConflict)) },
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
			name:       "subtitle timeline stale",
			path:       "/admin/v1/subtitle-timelines",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.subtitleTimelineError(w, r, library.ErrSubtitleTimelineStale) },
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
			name:       "local backdrop rejected",
			path:       "/admin/v1/local-backdrop",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.localBackdropError(w, r, library.ErrLocalBackdropRejected) },
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "local_backdrop_rejected",
		},
		{
			name:       "provider config conflict",
			path:       "/admin/v1/providers/tmdb/configuration",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.providerConfigurationError(w, r, providerconfig.ErrConflict) },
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
			name:       "admin destination inactive",
			path:       "/admin/v1/notification-destinations/1/test",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.adminDestinationError(w, r, notifications.ErrDestinationInactive) },
			wantStatus: http.StatusConflict,
			wantCode:   "notification_destination_inactive",
		},
		{
			name:       "media operation recovery required",
			path:       "/admin/v1/media-operations",
			invoke:     func(w http.ResponseWriter, r *http.Request) { s.mediaOperationError(w, r, library.ErrMediaOperationRecovery) },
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
