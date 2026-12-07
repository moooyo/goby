//go:build linux

package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const (
	generationThree = "33333333333333333333333333333333"
	generationFour  = "44444444444444444444444444444444"
	generationFive  = "55555555555555555555555555555555"
	generationSix   = "66666666666666666666666666666666"
	generationSeven = "77777777777777777777777777777777"
)

func activateAndFinish(t *testing.T, store *Store, id string, master MasterSource) {
	t.Helper()
	ctx := context.Background()
	plan := planLifecycle(t, store, id, master)
	if _, err := store.Activate(ctx, plan.ID); err != nil {
		t.Fatalf("Activate(%s): %v", id, err)
	}
	if err := store.Finish(ctx, plan.ID); err != nil {
		t.Fatalf("Finish(%s): %v", id, err)
	}
}

func generationIDs(t *testing.T, store *Store) []string {
	t.Helper()
	gens, err := store.Generations(context.Background())
	if err != nil {
		t.Fatalf("Generations: %v", err)
	}
	ids := make([]string, len(gens))
	for i, g := range gens {
		ids[i] = g.ID
	}
	return ids
}

func TestPruneGenerationsPreservesActivePreviousPendingIncompleteAndRecent(t *testing.T) {
	ctx := context.Background()
	dir := lifecycleDirectory(t)
	store := openLifecycle(t, dir)

	master := bytes.Repeat([]byte{0xab}, 32)
	stageLifecycle(t, store, generationOne, master)
	stageLifecycle(t, store, generationTwo, nil)

	// Create an incomplete (non-terminal) generationSeven by failing config fsync.
	store.syncFile = func(file *os.File) error {
		if file.Name() == configName {
			return errors.New("injected incomplete stage fsync error")
		}
		return file.Sync()
	}
	if _, err := store.StageGeneration(ctx, generationSeven, []byte(`{"v":7}`), nil); err == nil {
		t.Fatal("expected incomplete stage error")
	}
	store.syncFile = func(file *os.File) error { return file.Sync() }
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openLifecycle(t, dir)

	stageLifecycle(t, store, generationThree, master)
	stageLifecycle(t, store, generationFour, nil)
	stageLifecycle(t, store, generationFive, master)
	stageLifecycle(t, store, generationSix, nil)

	// Active = generationTwo (Previous = "")
	activateAndFinish(t, store, generationTwo, MasterDefault)
	// Active = generationFour, Previous = generationTwo
	activateAndFinish(t, store, generationFour, MasterDefault)

	// Plan generationFive so Pending references Before=generationFour and After=generationFive.
	pendingPlan := planLifecycle(t, store, generationFive, MasterGeneration)

	// Prunable retired complete generations in chronological order:
	//   [generationOne, generationThree, generationSix]
	// Protected: generationTwo (Previous), generationFour (Active/Before),
	//            generationFive (Pending After), generationSeven (Incomplete).
	pruned, err := store.PruneGenerations(ctx, 1)
	if err != nil {
		t.Fatalf("PruneGenerations(1): %v", err)
	}
	if pruned != 2 {
		t.Fatalf("pruned = %d, want 2", pruned)
	}
	got := generationIDs(t, store)
	want := []string{generationTwo, generationFour, generationFive, generationSix, generationSeven}
	if !slices.Equal(got, want) {
		t.Fatalf("Generations = %v, want %v", got, want)
	}
	for _, removed := range []string{generationOne, generationThree} {
		if _, err := os.Stat(filepath.Join(dir, generationName(removed))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("pruned generation %s directory still exists: %v", removed, err)
		}
	}

	// Prune with retain=0 removes generationSix, still preserving Active, Previous, Pending, and Incomplete.
	pruned, err = store.PruneGenerations(ctx, 0)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneGenerations(0) = (%d, %v), want (1, nil)", pruned, err)
	}
	want = []string{generationTwo, generationFour, generationFive, generationSeven}
	if got := generationIDs(t, store); !slices.Equal(got, want) {
		t.Fatalf("Generations after retain=0 = %v, want %v", got, want)
	}

	// Reopen verifies full integrity and preserved pending plan.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openLifecycle(t, dir)
	pending, err := store.Pending(ctx)
	if err != nil || pending == nil || pending.ID != pendingPlan.ID {
		t.Fatalf("Pending after prune+reopen = (%+v, %v)", pending, err)
	}

	// Activate & Finish generationFive -> Active=generationFive, Previous=generationFour.
	// generationTwo is no longer Previous and is now eligible for pruning!
	if _, err := store.Activate(ctx, pendingPlan.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, pendingPlan.ID); err != nil {
		t.Fatal(err)
	}
	pruned, err = store.PruneGenerations(ctx, 0)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneGenerations after advancing Previous = (%d, %v), want (1, nil)", pruned, err)
	}
	want = []string{generationFour, generationFive, generationSeven}
	if got := generationIDs(t, store); !slices.Equal(got, want) {
		t.Fatalf("Generations final = %v, want %v", got, want)
	}
}

func TestPruneGenerationsValidationAndCancellation(t *testing.T) {
	ctx := context.Background()
	dir := lifecycleDirectory(t)
	store := openLifecycle(t, dir)
	stageLifecycle(t, store, generationOne, nil)
	stageLifecycle(t, store, generationTwo, nil)

	if _, err := store.PruneGenerations(ctx, -1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative retain = %v, want ErrInvalid", err)
	}

	// Pre-cancelled context must not prune or degrade store.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if n, err := store.PruneGenerations(cancelled, 0); !errors.Is(err, context.Canceled) || n != 0 {
		t.Fatalf("pre-cancelled prune = (%d, %v)", n, err)
	}

	// Gate wait cancellation.
	<-store.gate
	waitCtx, waitCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer waitCancel()
	if _, err := store.PruneGenerations(waitCtx, 0); !errors.Is(err, context.DeadlineExceeded) {
		store.leave()
		t.Fatalf("gate wait prune = %v, want DeadlineExceeded", err)
	}
	store.leave()

	// Cancellation during Step 1 registry intent write before rename must revert
	// in-memory Deleting flag and keep store healthy.
	stepCtx, stepCancel := context.WithCancel(ctx)
	defer stepCancel()
	store.syncFile = func(file *os.File) error {
		if err := file.Sync(); err != nil {
			return err
		}
		stepCancel()
		return nil
	}
	if n, err := store.PruneGenerations(stepCtx, 0); !errors.Is(err, context.Canceled) || n != 0 {
		t.Fatalf("cancelled pre-rename prune = (%d, %v)", n, err)
	}
	store.syncFile = func(file *os.File) error { return file.Sync() }
	if got := generationIDs(t, store); !slices.Equal(got, []string{generationOne, generationTwo}) {
		t.Fatalf("cancelled pre-rename prune mutated generations: %v", got)
	}
}

func TestPruneGenerationsCrashRecoveryAndDeviceRebind(t *testing.T) {
	ctx := context.Background()
	for _, failAt := range []int{1, 2, 3} {
		name := map[int]string{
			1: "after deleting intent rename",
			2: "after generation dir file unlink sync",
			3: "after rmdir parent sync",
		}[failAt]
		t.Run(name, func(t *testing.T) {
			dir := lifecycleDirectory(t)
			store := openLifecycle(t, dir)
			stageLifecycle(t, store, generationOne, bytes.Repeat([]byte{0x11}, 32))
			stageLifecycle(t, store, generationTwo, nil)

			calls := 0
			store.syncDirectory = func(file *os.File) error {
				calls++
				if calls == failAt {
					return errors.New("injected prune fsync failure")
				}
				return file.Sync()
			}
			if _, err := store.PruneGenerations(ctx, 1); !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("injected failure %d returned %v, want ErrRecoveryRequired", failAt, err)
			}
			if _, err := store.CurrentContext(ctx); !errors.Is(err, ErrRecoveryRequired) {
				t.Fatalf("degraded store remained available: %v", err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			// Simulate host reboot dm/LVM device drift on the pending Deleting entry too!
			regPath := filepath.Join(dir, registryName)
			rawReg, err := os.ReadFile(regPath)
			if err != nil {
				t.Fatal(err)
			}
			var reg registry
			if err := json.Unmarshal(rawReg, &reg); err != nil {
				t.Fatal(err)
			}
			for i := range reg.Generations {
				reg.Generations[i].Directory.Device++
				reg.Generations[i].Config.Identity.Device++
				if reg.Generations[i].Master != nil {
					reg.Generations[i].Master.Identity.Device++
				}
			}
			encodedReg, _ := encode(reg)
			if err := os.WriteFile(regPath, encodedReg, 0600); err != nil {
				t.Fatal(err)
			}

			// Reopen must deterministically finish the pending deletion and rebind devices.
			reopened := openLifecycle(t, dir)
			if got := generationIDs(t, reopened); !slices.Equal(got, []string{generationTwo}) {
				t.Fatalf("Generations after crash recovery = %v, want [%s]", got, generationTwo)
			}
			if _, err := os.Stat(filepath.Join(dir, generationName(generationOne))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("deleting generation directory survived recovery: %v", err)
			}
		})
	}
}

func TestOpenRejectsTamperedDeletingActiveOrPreviousGeneration(t *testing.T) {
	ctx := context.Background()
	for _, target := range []string{"active", "previous"} {
		t.Run(target, func(t *testing.T) {
			dir := lifecycleDirectory(t)
			store := openLifecycle(t, dir)
			stageLifecycle(t, store, generationOne, nil)
			stageLifecycle(t, store, generationTwo, nil)
			activateAndFinish(t, store, generationOne, MasterDefault)
			activateAndFinish(t, store, generationTwo, MasterDefault)
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			regPath := filepath.Join(dir, registryName)
			raw, err := os.ReadFile(regPath)
			if err != nil {
				t.Fatal(err)
			}
			var reg registry
			if err := json.Unmarshal(raw, &reg); err != nil {
				t.Fatal(err)
			}
			targetID := generationTwo
			if target == "previous" {
				targetID = generationOne
			}
			for i := range reg.Generations {
				if reg.Generations[i].ID == targetID {
					reg.Generations[i].Deleting = true
				}
			}
			encoded, _ := encode(reg)
			if err := os.WriteFile(regPath, encoded, 0600); err != nil {
				t.Fatal(err)
			}

			if reopened, err := Open(ctx, dir); err == nil {
				_ = reopened.Close()
				t.Fatalf("Open accepted tampered Deleting flag on %s generation", target)
			}
			if _, err := os.Stat(filepath.Join(dir, generationName(targetID))); err != nil {
				t.Fatalf("tampered %s generation was deleted during rejected Open", target)
			}
		})
	}
}
