//go:build linux

package media

import (
	"context"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestRunManagedProcessWithRetirementAllowsNestedAdmittedProbeWithoutDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Saturate all 8 mediaProcessAdmission slots except 1, then run a managed
	// process whose callback executes an admitted RunProcessWithRetirement.
	// Before decoupling managed transcodes from mediaProcessAdmission, 8 active
	// transcodes would starve or deadlock nested callbacks completely.
	releases := make([]func(), 0, mediaProcessOwnerLimit-1)
	for range mediaProcessOwnerLimit - 1 {
		rel, err := mediaProcessAdmission.acquire(ctx)
		if err != nil {
			t.Fatalf("acquire slot: %v", err)
		}
		releases = append(releases, rel)
	}
	defer func() {
		for _, rel := range releases {
			rel()
		}
	}()

	parent := exec.CommandContext(ctx, "/usr/bin/true")
	parent.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	nestedRan := false
	err := RunManagedProcessWithRetirement(ctx, parent, func() error {
		child := exec.CommandContext(ctx, "/usr/bin/true")
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := RunProcessWithRetirement(ctx, child, func() error { return nil }); err != nil {
			return err
		}
		nestedRan = true
		return nil
	})
	if err != nil {
		t.Fatalf("RunManagedProcessWithRetirement failed: %v", err)
	}
	if !nestedRan {
		t.Fatal("expected nested admitted probe to execute without deadlock")
	}
}

func TestRunManagedProcessWithRetirementExceedsHelperOwnerLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Run more concurrent managed processes than the 8-slot helper pool limit
	// (e.g., transcode remux/encode pools running >= 12 simultaneous FFmpeg jobs).
	const workers = mediaProcessOwnerLimit + 4
	started := make(chan struct{}, workers)
	release := make(chan struct{})
	errs := make(chan error, workers)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.CommandContext(ctx, "/bin/sleep", "0.2")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			errs <- RunManagedProcessWithRetirement(ctx, cmd, func() error {
				started <- struct{}{}
				<-release
				return nil
			})
		}()
	}

	for range workers {
		select {
		case <-started:
		case <-ctx.Done():
			close(release)
			t.Fatalf("timed out waiting for %d concurrent managed processes to start", workers)
		}
	}
	close(release)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent RunManagedProcessWithRetirement failed: %v", err)
		}
	}
}
