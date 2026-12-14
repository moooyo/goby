package storage

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestRootTimerTracksLastRelease(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		b, err := NewPOSIXBackend(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		b.SetIdleTTL(time.Second)
		acquire := func() *rootHandle {
			h, err := b.acquireRoot()
			if err != nil {
				t.Fatal(err)
			}
			return h
		}
		b.releaseRoot(acquire(), nil)
		time.Sleep(800 * time.Millisecond)
		b.releaseRoot(acquire(), nil)
		time.Sleep(400 * time.Millisecond)
		if !b.IsRootOpen() {
			t.Fatal("first deadline closed the reused root")
		}
		held := acquire()
		time.Sleep(2 * time.Second)
		if !b.IsRootOpen() {
			t.Fatal("closed an active root")
		}
		b.releaseRoot(held, nil)
		time.Sleep(1100 * time.Millisecond)
		synctest.Wait()
		if b.IsRootOpen() || b.RootOpenCount() != 1 {
			t.Fatal("root not retired after final release")
		}
		b.releaseRoot(acquire(), nil)
		b.SetIdleTTL(time.Millisecond)
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		if b.IsRootOpen() {
			t.Fatal("new idle limit not applied")
		}
	})
}
