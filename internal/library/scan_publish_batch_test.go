package library

import (
	"context"
	"errors"
	"testing"
)

func TestScanProbeBatchCleanupRetiresAllRemainingInputsOnError(t *testing.T) {
	dirA := &scannedDirectoryLease{relative: "a", pendingFiles: 2}
	dirB := &scannedDirectoryLease{relative: "b", pendingFiles: 1}

	newWork := func(name string, dir *scannedDirectoryLease) readyProbeWork {
		return readyProbeWork{
			work: &scanProbePending{
				path:  name,
				kind:  "video",
				dir:   dir,
				input: &scannedMediaInput{},
			},
			result: scanProbeResult{err: errors.New("probe failed")},
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	window := &scanProbeWindow{
		ctx:    ctx,
		cancel: cancel,
		state: &scanState{
			task: &scanTask{ctx: ctx},
		},
	}

	// Trigger error on the first single via cancelled context after pop, and verify
	// all 3 popped items decrement their directory lease pendingFiles counts.
	cancel()
	ready := []readyProbeWork{
		newWork("a/1.mkv", dirA),
		newWork("a/2.mkv", dirA),
		newWork("b/1.mkv", dirB),
	}
	if err := window.acceptWorkBatch(ready); err == nil {
		t.Fatal("expected cancelled context error from acceptWorkBatch")
	}
	if dirA.pendingFiles != 0 || dirB.pendingFiles != 0 {
		t.Fatalf("acceptWorkBatch leaked directory lease refcounts on error: dirA=%d dirB=%d", dirA.pendingFiles, dirB.pendingFiles)
	}
}
