package obs

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"
)

func TestGovernorMediaAndRecovery(t *testing.T) {
	g := &Governor{}
	g.nextSample.Store(time.Now().Add(time.Minute).UnixNano())
	g.mediaRequests.Store(16*int64(runtime.GOMAXPROCS(0)) - 1)
	g.Media(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if g.Limit(12) != 1 {
			t.Fatal("failed to yield to direct traffic")
		}
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if g.mediaRequests.Load() != 16*int64(runtime.GOMAXPROCS(0))-1 {
		t.Fatal("leaked pressure")
	}
	g.mediaRequests.Store(0)
	g.constrained.Store(true)
	if g.Limit(12) != 1 {
		t.Fatal("expected bounded progress")
	}
	g.constrained.Store(false)
	if g.Limit(12) != 12 {
		t.Fatal("capacity not restored")
	}
}
