package server

import (
	"testing"

	"github.com/moooyo/goby/internal/identity"
)

func TestClassifyVideoOriginalRequest(t *testing.T) {
	cases := []struct {
		name      string
		values    map[string]string
		suffix    string
		wantOK    bool
		wantForce bool
		wantCont  string
		wantErr   bool
	}{
		{
			name:      "explicit static mp4",
			values:    map[string]string{"static": "true", "mediasourceid": "src-1"},
			suffix:    "mp4",
			wantOK:    true,
			wantForce: true,
			wantCont:  "mp4",
		},
		{
			name:      "unconstrained stream",
			values:    map[string]string{"mediasourceid": "src-1"},
			suffix:    "",
			wantOK:    true,
			wantForce: true,
			wantCont:  "",
		},
		{
			name:      "unconstrained stream with container",
			values:    map[string]string{},
			suffix:    "mp4",
			wantOK:    true,
			wantForce: false,
			wantCont:  "mp4",
		},
		{
			name:      "static false conversion",
			values:    map[string]string{"static": "false", "videocodec": "h264"},
			suffix:    "mp4",
			wantOK:    false,
			wantForce: false,
			wantCont:  "",
		},
		{
			name:      "explicit codec without static",
			values:    map[string]string{"videocodec": "h264"},
			suffix:    "mp4",
			wantOK:    false,
			wantForce: false,
			wantCont:  "",
		},
		{
			name:    "conflicting container query",
			values:  map[string]string{"static": "true", "container": "mkv"},
			suffix:  "mp4",
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := classifyVideoOriginalRequest(tc.values, tc.suffix)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.eligible != tc.wantOK || got.forced != tc.wantForce || got.container != tc.wantCont {
				t.Fatalf("got %+v, want eligible=%t forced=%t container=%q", got, tc.wantOK, tc.wantForce, tc.wantCont)
			}
		})
	}
}

func TestOriginalStreamPreRegisteredLeaseRetiresEmptySourceAndBumpsAuthEpoch(t *testing.T) {
	runtime := newOriginalStreamRuntime()
	t.Cleanup(func() {
		runtime.stop()
		runtime.wait()
	})
	principal := identity.Principal{
		User:      identity.User{ID: "user-1"},
		SessionID: "sess-1",
	}

	epoch0 := runtime.currentAuthEpoch()
	lease, err := runtime.enterSourcePreRegistered(principal, "item-1", "", epoch0)
	if err != nil {
		t.Fatalf("enterSourcePreRegistered: %v", err)
	}
	// Empty sourceID must match any publication targeting item-1 before bindSource runs.
	pending := runtime.retireSource("item-1", "src-resolved")
	if len(pending) != 1 {
		t.Fatalf("retireSource matched %d leases, want 1", len(pending))
	}
	if lease.lifetime.Err() == nil {
		t.Fatal("pre-registered lease with empty sourceID was not cancelled by retireSource")
	}
	lease.leave()
	<-pending[0]

	lease2, err := runtime.enterSourcePreRegistered(principal, "item-2", "", runtime.currentAuthEpoch())
	if err != nil {
		t.Fatalf("enterSourcePreRegistered(2): %v", err)
	}
	lease2.bindSource("item-2", "src-2")
	if unmatched := runtime.retireSource("item-2", "src-other"); len(unmatched) != 0 {
		t.Fatalf("bound lease should not match different sourceID, got %d", len(unmatched))
	}
	if lease2.lifetime.Err() != nil {
		t.Fatal("bound lease cancelled by unrelated sourceID")
	}
	lease2.leave()

	e1 := runtime.currentAuthEpoch()
	runtime.recheckUser("user-1")
	e2 := runtime.currentAuthEpoch()
	runtime.recheckAll()
	e3 := runtime.currentAuthEpoch()
	runtime.retireSession("sess-1")
	e4 := runtime.currentAuthEpoch()
	if !(e1 < e2 && e2 < e3 && e3 < e4) {
		t.Fatalf("authEpoch did not monotonically increase: %d, %d, %d, %d", e1, e2, e3, e4)
	}
}
