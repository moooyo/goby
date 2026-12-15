package apiv1_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestNativeLoginRateLimitReturns429WithRetryAfter(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	idSvc := identity.NewService(identity.NewPGRepository(pgtest.Open(t)),
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	defer idSvc.Close()

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "alice",
		Password: "correct-password",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	limiter := identity.NewLoginRateLimiter(identity.LoginRateLimiterConfig{
		MaxFailuresPerPair: 3,
		FailureWindow:      2 * time.Minute,
		MaxFailuresPerIP:   10,
		IPFailureWindow:    2 * time.Minute,
		Now:                nowFn,
	})
	routes := apiv1.NewHandler(apiv1.Config{
		Identity:         idSvc,
		LoginRateLimiter: limiter,
		Now:              nowFn,
	}).Routes()

	postLogin := func(remoteAddr, username, password string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"username": username, "password": password})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(raw))
		req.RemoteAddr = remoteAddr
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		return rec
	}

	// 3 failed logins return 401.
	for i := 0; i < 3; i++ {
		if rec := postLogin("198.51.100.10:1234", "alice", "wrong-password"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", i+1, rec.Code)
		}
	}

	// 4th attempt is rate-limited with 429 + positive Retry-After.
	rec429 := postLogin("198.51.100.10:5678", "alice", "correct-password")
	if rec429.Code != http.StatusTooManyRequests {
		t.Fatalf("4th attempt status = %d, want 429 (body=%s)", rec429.Code, rec429.Body.String())
	}
	retrySecs, err := strconv.Atoi(rec429.Header().Get("Retry-After"))
	if err != nil || retrySecs <= 0 {
		t.Fatalf("invalid Retry-After header: %q", rec429.Header().Get("Retry-After"))
	}

	// Different client IP can still authenticate cleanly.
	if recOK := postLogin("198.51.100.11:9000", "alice", "correct-password"); recOK.Code != http.StatusOK {
		t.Fatalf("other IP status = %d, want 200", recOK.Code)
	}

	// After window elapses, original IP can authenticate again.
	now = now.Add(3 * time.Minute)
	if recAfter := postLogin("198.51.100.10:9000", "alice", "correct-password"); recAfter.Code != http.StatusOK {
		t.Fatalf("after window status = %d, want 200", recAfter.Code)
	}
}
