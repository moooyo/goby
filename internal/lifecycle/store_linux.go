//go:build linux

package lifecycle

import (
	"context"
	"errors"
	"os"
	"sort"

	"github.com/moooyo/goby/internal/pinnedfs"
	"golang.org/x/sys/unix"
)

// Store keeps both directory and named-file exclusive locks until Close.
// Operations are serialized through a context-aware gate. Cancellation is
// checked between bounded filesystem operations; it cannot interrupt a kernel
// fsync already in progress. A cancelled operation never rolls back a rename.
type Store struct {
	base          *pinnedfs.DirStore
	gate          chan struct{}
	marker        marker
	registry      registry
	registryFile  pinnedfs.TrackedFile
	active        *activeManifest
	activeFile    pinnedfs.TrackedFile
	journal       *activationJournal
	journalFile   pinnedfs.TrackedFile
	syncFile      func(*os.File) error
	syncDirectory func(*os.File) error
}

func Open(ctx context.Context, directory string) (*Store, error) {
	if directory == "" {
		directory = DefaultDirectory
	}
	if !pinnedfs.ValidDirectory(directory) {
		return nil, ErrInvalid
	}
	s := &Store{
		syncFile:      func(file *os.File) error { return file.Sync() },
		syncDirectory: func(file *os.File) error { return file.Sync() },
	}
	cfg := pinnedfs.DirStoreConfig{
		DirLabel:            "lifecycle directory",
		ListingLabel:        "lifecycle directory listing",
		MarkerName:          markerName,
		LockName:            lockName,
		MaxMetadataBytes:    maxMetadataBytes,
		MaxCheckBytes:       maxMetadataBytes,
		MaxDirEntries:       MaxGenerations + 127,
		ErrInvalid:          ErrInvalid,
		ErrBusy:             ErrBusy,
		ErrUnavailable:      ErrUnavailable,
		ErrRecoveryRequired: ErrRecoveryRequired,
		ErrTooManyEntries:   ErrUnavailable,
	}
	hooks := pinnedfs.DirStoreOpenHooks{
		ParseMarker: func(data []byte) (pinnedfs.Identity, error) {
			if err := decode(data, &s.marker); err != nil || s.marker.Version != 1 || !validHex(s.marker.DeploymentID, 32) || s.marker.Lock.Device == 0 || s.marker.Lock.Inode == 0 {
				return pinnedfs.Identity{}, ErrUnavailable
			}
			return s.marker.Lock, nil
		},
		RebindMarker: func(newLock pinnedfs.Identity) ([]byte, error) {
			s.marker.Lock = newLock
			return encode(s.marker)
		},
		InitNew: func(_ context.Context, ds *pinnedfs.DirStore, _ func(string, pinnedfs.TrackedFile)) ([]byte, error) {
			token, err := pinnedfs.RandomHex16(ErrUnavailable)
			if err != nil {
				return nil, err
			}
			s.marker = marker{Version: 1, DeploymentID: token, Lock: ds.LockID}
			return encode(s.marker)
		},
	}
	ds, err := pinnedfs.OpenDirStore(ctx, directory, cfg, hooks)
	if err != nil {
		return nil, err
	}
	s.base = ds
	s.gate = ds.Gate
	ds.SyncFile = func(file *os.File) error { return s.syncFile(file) }
	ds.SyncDirectory = func(file *os.File) error { return s.syncDirectory(file) }
	if err := s.load(ctx); err != nil {
		_ = ds.CloseDescriptors()
		return nil, err
	}
	return s, nil
}

func (s *Store) enter(ctx context.Context) error { return s.base.Enter(ctx) }
func (s *Store) leave()                          { s.base.Leave() }

func (s *Store) load(ctx context.Context) error {
	data, file, err := pinnedfs.ReadRegular(ctx, s.base.Directory, registryName, maxMetadataBytes, ErrUnavailable)
	if err != nil {
		return err
	}
	if !file.Present {
		names, err := s.base.ListNames()
		if err != nil {
			return err
		}
		for _, name := range names {
			if name != markerName && name != lockName && !pinnedfs.TemporaryName(name) {
				return ErrRecoveryRequired
			}
		}
		s.registry = registry{Version: 1, DeploymentID: s.marker.DeploymentID, BaselineDigest: digest(nil), Generations: []registeredGeneration{}}
		if err := s.persistRegistry(ctx); err != nil {
			return err
		}
	} else {
		if err := decode(data, &s.registry); err != nil {
			return err
		}
		s.registryFile = file
	}
	if err := s.validateRegistry(); err != nil {
		return err
	}
	data, file, err = pinnedfs.ReadRegular(ctx, s.base.Directory, activeName, maxMetadataBytes, ErrUnavailable)
	if err != nil {
		return err
	}
	if file.Present {
		var value activeManifest
		if err := decode(data, &value); err != nil {
			return err
		}
		s.active = &value
	}
	s.activeFile = file
	data, file, err = pinnedfs.ReadRegular(ctx, s.base.Directory, journalName, maxMetadataBytes, ErrUnavailable)
	if err != nil {
		return err
	}
	if file.Present {
		var value activationJournal
		if err := decode(data, &value); err != nil {
			return err
		}
		s.journal = &value
	}
	s.journalFile = file
	if err := s.validateManifest(s.active); err != nil {
		return err
	}
	if _, err := s.validateJournal(); err != nil {
		return err
	}
	if err := s.rebindRegistryDevicesOnOpen(ctx); err != nil {
		return err
	}
	if err := s.completePendingDeletions(ctx); err != nil {
		return err
	}
	return s.verify(ctx)
}

func (s *Store) rebindRegistryDevicesOnOpen(ctx context.Context) error {
	rootDev := s.base.DirectoryID.Device
	changed := false
	for index := range s.registry.Generations {
		entry := &s.registry.Generations[index]
		if entry.Directory == (identity{}) {
			continue
		}
		needDir := entry.Directory.Device != rootDev
		needCfg := entry.Config.Identity != (identity{}) && entry.Config.Identity.Device != rootDev
		needMaster := entry.Master != nil && entry.Master.Identity != (identity{}) && entry.Master.Identity.Device != rootDev
		if !needDir && !needCfg && !needMaster {
			continue
		}
		if entry.Directory.Device == 0 || entry.Directory.Inode == 0 {
			return ErrUnavailable
		}
		fd, err := unix.Openat(int(s.base.Directory.Fd()), generationName(entry.ID), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if errors.Is(err, unix.ENOENT) && entry.Deleting {
			continue
		}
		if err != nil {
			return ErrUnavailable
		}
		dir := os.NewFile(uintptr(fd), "lifecycle generation")
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil || !pinnedfs.OwnedDirectory(stat) {
			dir.Close()
			return ErrUnavailable
		}
		reboundDir, ok := pinnedfs.RebindDevice(&entry.Directory, pinnedfs.StatIdentity(stat), rootDev)
		if !ok {
			dir.Close()
			return ErrUnavailable
		}
		if reboundDir {
			changed = true
		}
		rebindFile := func(expected *registeredFile) error {
			if expected == nil || expected.Identity == (identity{}) || expected.Identity.Device == rootDev {
				return nil
			}
			_, actual, err := pinnedfs.ReadRegular(ctx, dir, expected.Name, expected.Size, ErrUnavailable)
			if err != nil {
				return err
			}
			if !actual.Present {
				if entry.Deleting {
					return nil
				}
				return ErrUnavailable
			}
			reboundFile, ok := pinnedfs.RebindDevice(&expected.Identity, actual.Identity, rootDev)
			if !ok || actual.Digest != expected.SHA256 {
				return ErrUnavailable
			}
			if reboundFile {
				changed = true
			}
			return nil
		}
		cfgErr := rebindFile(&entry.Config)
		var masterErr error
		if cfgErr == nil {
			masterErr = rebindFile(entry.Master)
		}
		dir.Close()
		if cfgErr != nil {
			return cfgErr
		}
		if masterErr != nil {
			return masterErr
		}
	}
	if changed {
		return s.persistRegistry(ctx)
	}
	return nil
}

func (s *Store) validateRegistry() error {
	if s.registry.Version != 1 || s.registry.DeploymentID != s.marker.DeploymentID || !validHex(s.registry.BaselineDigest, 64) || len(s.registry.Generations) > MaxGenerations || s.registry.Generations == nil {
		return ErrUnavailable
	}
	seen := make(map[string]registeredGeneration, len(s.registry.Generations))
	for _, entry := range s.registry.Generations {
		if !validHex(entry.ID, 32) || !validDescriptor(entry.Config.FileDescriptor, false) {
			return ErrUnavailable
		}
		if _, dup := seen[entry.ID]; dup {
			return ErrUnavailable
		}
		if entry.Master != nil && !validDescriptor(entry.Master.FileDescriptor, true) {
			return ErrUnavailable
		}
		if entry.Deleting && !entry.Complete {
			return ErrUnavailable
		}
		if entry.Complete && (entry.Directory == (identity{}) || entry.Config.Identity == (identity{}) || entry.Master != nil && entry.Master.Identity == (identity{})) {
			return ErrUnavailable
		}
		seen[entry.ID] = entry
	}
	if s.registry.PreviousGenerationID != "" {
		if !validHex(s.registry.PreviousGenerationID, 32) {
			return ErrUnavailable
		}
		prev, ok := seen[s.registry.PreviousGenerationID]
		if !ok || !prev.Complete || prev.Deleting {
			return ErrUnavailable
		}
	}
	return nil
}

func (s *Store) persistRegistry(ctx context.Context) error {
	data, err := encode(s.registry)
	if err != nil {
		return err
	}
	file, err := s.base.Replace(ctx, registryName, data, s.registryFile)
	if err != nil {
		s.base.Degraded = true
		return err
	}
	s.registryFile = file
	return nil
}

type verifiedLifecycle struct {
	current State
	plan    *Plan
}

func (s *Store) verify(ctx context.Context) error {
	_, err := s.verifyLifecycle(ctx)
	return err
}

func (s *Store) verifyState(ctx context.Context) (State, error) {
	verified, err := s.verifyLifecycle(ctx)
	return verified.current, err
}

func (s *Store) verifyLifecycle(ctx context.Context) (verifiedLifecycle, error) {
	verified, _, err := s.verifyCapture(ctx, "", false)
	return verified, err
}

func (s *Store) verifyCapture(ctx context.Context, captureID string, captureActive bool) (verifiedLifecycle, *GenerationFiles, error) {
	if err := s.base.CheckRoot(ctx); err != nil {
		return verifiedLifecycle{}, nil, err
	}
	for name, expected := range map[string]pinnedfs.TrackedFile{registryName: s.registryFile, activeName: s.activeFile, journalName: s.journalFile} {
		if err := s.base.CheckTracked(ctx, name, expected); err != nil {
			return verifiedLifecycle{}, nil, err
		}
	}
	if err := s.validateRegistry(); err != nil {
		return verifiedLifecycle{}, nil, err
	}
	if err := s.validateManifest(s.active); err != nil {
		return verifiedLifecycle{}, nil, err
	}
	verified, err := s.validateJournal()
	if err != nil {
		return verifiedLifecycle{}, nil, err
	}
	names, err := s.base.ListNames()
	if err != nil {
		return verifiedLifecycle{}, nil, err
	}
	allowed := map[string]bool{markerName: true, lockName: true, registryName: true, activeName: s.activeFile.Present, journalName: s.journalFile.Present}
	for _, entry := range s.registry.Generations {
		allowed[generationName(entry.ID)] = true
	}
	for _, name := range names {
		if allowed[name] {
			continue
		}
		if pinnedfs.TemporaryName(name) {
			present, err := pinnedfs.InspectInertRegular(ctx, s.base.Directory, name, maxMetadataBytes, ErrUnavailable)
			if err != nil {
				return verifiedLifecycle{}, nil, err
			}
			if !present {
				return verifiedLifecycle{}, nil, ErrUnavailable
			}
			continue
		}
		return verifiedLifecycle{}, nil, ErrRecoveryRequired
	}
	targetID := captureID
	if captureActive {
		targetID = verified.current.GenerationID
	}
	var captured *GenerationFiles
	var capturedEntry registeredGeneration
	clearCaptured := func() {
		if captured != nil {
			clear(captured.Config)
			clear(captured.Master)
			captured = nil
		}
	}
	for _, entry := range s.registry.Generations {
		if entry.Deleting {
			clearCaptured()
			return verifiedLifecycle{}, nil, ErrRecoveryRequired
		}
		wantCapture := targetID != "" && entry.ID == targetID && entry.Complete
		files, err := s.verifyGenerationCapture(ctx, entry, wantCapture)
		if err != nil {
			clearCaptured()
			return verifiedLifecycle{}, nil, err
		}
		if wantCapture {
			captured = files
			capturedEntry = entry
		}
	}
	if captured != nil {
		if err := s.base.CheckRoot(ctx); err != nil {
			clearCaptured()
			return verifiedLifecycle{}, nil, err
		}
		if err := pinnedfs.CheckNamed(s.base.Directory, generationName(capturedEntry.ID), capturedEntry.Directory, true, ErrUnavailable); err != nil {
			clearCaptured()
			return verifiedLifecycle{}, nil, err
		}
	}
	return verified, captured, nil
}

func generationName(id string) string { return "generation-" + id }

func (s *Store) validateManifest(manifest *activeManifest) error {
	if manifest == nil {
		return nil
	}
	if manifest.Version != 1 || manifest.DeploymentID != s.marker.DeploymentID || manifest.Revision == 0 || !validHex(manifest.GenerationID, 32) || manifest.DatabaseSlot != DatabasePrimary && manifest.DatabaseSlot != DatabaseRecovery || manifest.Master != MasterDefault && manifest.Master != MasterGeneration {
		return ErrUnavailable
	}
	entry, ok := s.findGeneration(manifest.GenerationID)
	if !ok || !entry.Complete || entry.Deleting || manifest.Config != entry.Config.FileDescriptor {
		return ErrUnavailable
	}
	if manifest.Master == MasterGeneration {
		if entry.Master == nil || manifest.MasterKey == nil || *manifest.MasterKey != entry.Master.FileDescriptor {
			return ErrUnavailable
		}
	} else if manifest.MasterKey != nil {
		return ErrUnavailable
	}
	return nil
}

func (s *Store) validateJournal() (verifiedLifecycle, error) {
	current := s.stateOf(s.active)
	if s.journal == nil {
		if s.registry.BaselineDigest != current.Digest {
			return verifiedLifecycle{}, ErrRecoveryRequired
		}
		return verifiedLifecycle{current: current}, nil
	}
	j := s.journal
	if j.Version != 1 || j.DeploymentID != s.marker.DeploymentID || !validHex(j.ID, 32) {
		return verifiedLifecycle{}, ErrRecoveryRequired
	}
	if s.validateManifest(j.Before) != nil || s.validateManifest(&j.After) != nil {
		return verifiedLifecycle{}, ErrRecoveryRequired
	}
	before, after := s.stateOf(j.Before), s.stateOf(&j.After)
	if before.Digest != j.BeforeDigest || after.Digest != j.AfterDigest || before.Revision == ^uint64(0) || after.Revision != before.Revision+1 {
		return verifiedLifecycle{}, ErrRecoveryRequired
	}
	if current != before && current != after {
		return verifiedLifecycle{}, ErrRecoveryRequired
	}
	if s.registry.BaselineDigest != before.Digest && (current != after || s.registry.BaselineDigest != after.Digest) {
		return verifiedLifecycle{}, ErrRecoveryRequired
	}
	status := PlanPrepared
	if current == after {
		status = PlanActivated
	}
	return verifiedLifecycle{
		current: current,
		plan:    &Plan{ID: j.ID, Before: before, After: after, Status: status},
	}, nil
}

func (s *Store) findGeneration(id string) (registeredGeneration, bool) {
	for _, entry := range s.registry.Generations {
		if entry.ID == id {
			return entry, true
		}
	}
	return registeredGeneration{}, false
}

func (s *Store) findGenerationIndex(id string) int {
	for index, entry := range s.registry.Generations {
		if entry.ID == id {
			return index
		}
	}
	return -1
}

func (s *Store) Current() (State, error) {
	return s.CurrentContext(context.Background())
}

// CurrentContext verifies all lifecycle authority and retained generations,
// returning only the current state without exposing generation contents.
func (s *Store) CurrentContext(ctx context.Context) (State, error) {
	if err := s.enter(ctx); err != nil {
		return State{}, err
	}
	defer s.leave()
	return s.verifyState(ctx)
}

func (s *Store) stateOf(manifest *activeManifest) State {
	state := stateOf(manifest)
	state.DeploymentID = s.marker.DeploymentID
	return state
}

func (s *Store) Generations(ctx context.Context) ([]Generation, error) {
	if err := s.enter(ctx); err != nil {
		return nil, err
	}
	defer s.leave()
	if err := s.verify(ctx); err != nil {
		return nil, err
	}
	result := make([]Generation, 0, len(s.registry.Generations))
	for _, entry := range s.registry.Generations {
		result = append(result, publicGeneration(entry))
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, nil
}

// Close waits for an already running bounded operation before releasing both
// process locks. It is safe to call concurrently or more than once.
func (s *Store) Close() error {
	return s.base.Close()
}
