//go:build linux

package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/moooyo/goby/internal/pinnedfs"
	"golang.org/x/sys/unix"
)

func (s *Store) openGeneration(entry registeredGeneration) (*os.File, error) {
	if entry.Directory == (identity{}) {
		return nil, ErrIncomplete
	}
	fd, err := unix.Openat(int(s.base.Directory.Fd()), generationName(entry.ID), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, ErrUnavailable
	}
	file := os.NewFile(uintptr(fd), "lifecycle generation")
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || !pinnedfs.OwnedDirectory(stat) || pinnedfs.StatIdentity(stat) != entry.Directory {
		file.Close()
		return nil, ErrUnavailable
	}
	if err := pinnedfs.CheckNamed(s.base.Directory, generationName(entry.ID), entry.Directory, true, ErrUnavailable); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (s *Store) verifyGenerationCapture(ctx context.Context, entry registeredGeneration, capture bool) (*GenerationFiles, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if entry.Directory == (identity{}) {
		var stat unix.Stat_t
		err := unix.Fstatat(int(s.base.Directory.Fd()), generationName(entry.ID), &stat, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		// A crash between mkdir and durable identity registration is not
		// permission to claim an existing directory, even when it is empty.
		return nil, ErrRecoveryRequired
	}
	directory, err := s.openGeneration(entry)
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	names, err := pinnedfs.ListNames(directory, "lifecycle generation listing", MaxGenerations+127, ErrUnavailable, ErrUnavailable)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if name != configName && (entry.Master == nil || name != masterName) {
			return nil, ErrRecoveryRequired
		}
	}
	var result *GenerationFiles
	if capture {
		result = &GenerationFiles{Generation: publicGeneration(entry)}
	}
	clearResult := func() {
		if result != nil {
			clear(result.Config)
			clear(result.Master)
		}
	}
	files := []registeredFile{entry.Config}
	if entry.Master != nil {
		files = append(files, *entry.Master)
	}
	for _, expected := range files {
		if expected.Identity == (identity{}) {
			file, stat, err := pinnedfs.OpenRegular(directory, expected.Name, unix.O_RDONLY, ErrUnavailable)
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			if err != nil {
				clearResult()
				return nil, ErrUnavailable
			}
			file.Close()
			if stat.Size < 0 || stat.Size > expected.Size {
				clearResult()
				return nil, ErrUnavailable
			}
			// Incomplete files remain inert. Their current inode or contents
			// are never imported into the registry, exposed, or activated.
			continue
		}
		data, actual, err := pinnedfs.ReadRegular(ctx, directory, expected.Name, expected.Size, ErrUnavailable)
		if err != nil {
			clear(data)
			clearResult()
			return nil, err
		}
		if !actual.Present || actual.Identity != expected.Identity || actual.Digest != expected.SHA256 {
			clear(data)
			clearResult()
			return nil, ErrUnavailable
		}
		if capture {
			if expected.Name == configName {
				result.Config = data
			} else if expected.Name == masterName {
				result.Master = data
			} else {
				clear(data)
			}
		} else {
			clear(data)
		}
	}
	if err := pinnedfs.CheckNamed(s.base.Directory, generationName(entry.ID), entry.Directory, true, ErrUnavailable); err != nil {
		clearResult()
		return nil, err
	}
	return result, nil
}

// StageGeneration registers intention before creating files. A partial stage
// is retained as incomplete and cannot be retried under the same ID or used by
// Plan. Complete equal-content retries are idempotent. Config is opaque; its
// application schema and any credential exclusion are the caller's contract.
func (s *Store) StageGeneration(ctx context.Context, id string, config, master []byte) (Generation, error) {
	if !validHex(id, 32) || len(config) == 0 || len(config) > MaxConfigBytes || master != nil && len(master) != 32 {
		return Generation{}, ErrInvalid
	}
	if err := s.enter(ctx); err != nil {
		return Generation{}, err
	}
	defer s.leave()
	if err := s.verify(ctx); err != nil {
		return Generation{}, err
	}
	if s.journal != nil {
		return Generation{}, ErrConflict
	}
	entry := registeredGeneration{ID: id, Config: registeredFile{FileDescriptor: FileDescriptor{Name: configName, Size: int64(len(config)), SHA256: digest(config)}}}
	if master != nil {
		entry.Master = &registeredFile{FileDescriptor: FileDescriptor{Name: masterName, Size: 32, SHA256: digest(master)}}
	}
	if existing, ok := s.findGeneration(id); ok {
		if !existing.Complete {
			return publicGeneration(existing), ErrIncomplete
		}
		if existing.Config.FileDescriptor != entry.Config.FileDescriptor || (existing.Master == nil) != (entry.Master == nil) || existing.Master != nil && existing.Master.FileDescriptor != entry.Master.FileDescriptor {
			return Generation{}, ErrConflict
		}
		return publicGeneration(existing), nil
	}
	if len(s.registry.Generations) >= MaxGenerations {
		return Generation{}, ErrInvalid
	}
	index := len(s.registry.Generations)
	if err := s.registerStageIntent(ctx, entry); err != nil {
		return Generation{}, err
	}
	if err := ctx.Err(); err != nil {
		return publicGeneration(entry), err
	}
	if err := unix.Mkdirat(int(s.base.Directory.Fd()), generationName(id), 0700); err != nil {
		return publicGeneration(entry), ErrRecoveryRequired
	}
	fd, err := unix.Openat(int(s.base.Directory.Fd()), generationName(id), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return publicGeneration(entry), ErrRecoveryRequired
	}
	directory := os.NewFile(uintptr(fd), "staging lifecycle generation")
	defer directory.Close()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || !pinnedfs.OwnedDirectory(stat) {
		return publicGeneration(entry), ErrRecoveryRequired
	}
	entry.Directory = pinnedfs.StatIdentity(stat)
	if err := s.syncDirectory(s.base.Directory); err != nil {
		s.base.Degraded = true
		return publicGeneration(entry), ErrRecoveryRequired
	}
	s.registry.Generations[index] = entry
	if err := s.persistRegistry(ctx); err != nil {
		return publicGeneration(entry), err
	}
	configFile, err := s.writeGenerationFile(ctx, directory, entry, entry.Config, config)
	if err != nil {
		return publicGeneration(entry), err
	}
	entry.Config = configFile
	s.registry.Generations[index] = entry
	if err := s.persistRegistry(ctx); err != nil {
		return publicGeneration(entry), err
	}
	if entry.Master != nil {
		masterFile, err := s.writeGenerationFile(ctx, directory, entry, *entry.Master, master)
		if err != nil {
			return publicGeneration(entry), err
		}
		entry.Master = &masterFile
		s.registry.Generations[index] = entry
		if err := s.persistRegistry(ctx); err != nil {
			return publicGeneration(entry), err
		}
	}
	if _, err := s.verifyGenerationCapture(ctx, entry, false); err != nil {
		return publicGeneration(entry), err
	}
	entry.Complete = true
	s.registry.Generations[index] = entry
	if err := s.persistRegistry(ctx); err != nil {
		return publicGeneration(entry), err
	}
	return publicGeneration(entry), nil
}

// registerStageIntent is only the first stage write, before any generation
// directory exists. A cancelled write with no rename leaves the old registry
// authoritative, so its uncommitted in-memory entry can safely be discarded.
// Later registry writes follow filesystem mutations and retain their barriers.
func (s *Store) registerStageIntent(ctx context.Context, entry registeredGeneration) error {
	previous := s.registry.Generations
	s.registry.Generations = append(s.registry.Generations, entry)
	data, err := encode(s.registry)
	if err != nil {
		s.registry.Generations = previous
		return err
	}
	file, err := s.base.Replace(ctx, registryName, data, s.registryFile)
	if err != nil {
		if !file.Present && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			s.registry.Generations = previous
		} else {
			s.base.Degraded = true
		}
		return err
	}
	s.registryFile = file
	return nil
}

func (s *Store) writeGenerationFile(ctx context.Context, directory *os.File, entry registeredGeneration, descriptor registeredFile, data []byte) (registeredFile, error) {
	if err := s.base.CheckRoot(ctx); err != nil {
		return descriptor, err
	}
	if err := pinnedfs.CheckNamed(s.base.Directory, generationName(entry.ID), entry.Directory, true, ErrUnavailable); err != nil {
		return descriptor, err
	}
	file, stat, err := pinnedfs.OpenRegular(directory, descriptor.Name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, ErrUnavailable)
	if err != nil {
		return descriptor, ErrUnavailable
	}
	defer file.Close()
	if err := pinnedfs.WriteBytes(ctx, file, data, s.syncFile, ErrUnavailable); err != nil {
		return descriptor, err
	}
	if err := s.syncDirectory(directory); err != nil {
		s.base.Degraded = true
		return descriptor, ErrRecoveryRequired
	}
	descriptor.Identity = pinnedfs.StatIdentity(stat)
	if err := pinnedfs.CheckNamed(directory, descriptor.Name, descriptor.Identity, false, ErrUnavailable); err != nil {
		return descriptor, err
	}
	return descriptor, nil
}

func (s *Store) ReadGeneration(ctx context.Context, id string) (GenerationFiles, error) {
	if !validHex(id, 32) {
		return GenerationFiles{}, ErrInvalid
	}
	if err := s.enter(ctx); err != nil {
		return GenerationFiles{}, err
	}
	defer s.leave()
	_, files, err := s.verifyCapture(ctx, id, false)
	if err != nil {
		return GenerationFiles{}, err
	}
	if files != nil {
		return *files, nil
	}
	entry, ok := s.findGeneration(id)
	if !ok {
		return GenerationFiles{}, ErrNotFound
	}
	if !entry.Complete {
		return GenerationFiles{}, ErrIncomplete
	}
	return GenerationFiles{}, ErrUnavailable
}

// MasterKeyPath is a compatibility adapter for the existing vault loader.
// The returned fixed path is not an authority token: the loader must perform
// its own no-follow ownership checks, while this Store stays open and locked.
func (s *Store) MasterKeyPath(ctx context.Context, id string) (string, error) {
	if !validHex(id, 32) {
		return "", ErrInvalid
	}
	if err := s.enter(ctx); err != nil {
		return "", err
	}
	defer s.leave()
	if err := s.verify(ctx); err != nil {
		return "", err
	}
	return s.masterKeyPathLocked(id)
}

// masterKeyPathLocked requires the gate and a successful full verification.
func (s *Store) masterKeyPathLocked(id string) (string, error) {
	entry, ok := s.findGeneration(id)
	if !ok {
		return "", ErrNotFound
	}
	if !entry.Complete {
		return "", ErrIncomplete
	}
	if entry.Master == nil {
		return "", ErrNotFound
	}
	return filepath.Join(s.base.Path, generationName(id), masterName), nil
}

func (s *Store) protectedGenerations() map[string]bool {
	protected := make(map[string]bool, 4)
	if s.active != nil && s.active.GenerationID != "" {
		protected[s.active.GenerationID] = true
	}
	if s.registry.PreviousGenerationID != "" {
		protected[s.registry.PreviousGenerationID] = true
	}
	if s.journal != nil {
		if s.journal.Before != nil && s.journal.Before.GenerationID != "" {
			protected[s.journal.Before.GenerationID] = true
		}
		if s.journal.After.GenerationID != "" {
			protected[s.journal.After.GenerationID] = true
		}
	}
	return protected
}

// PruneGenerations removes the oldest complete, retired generation directories
// not referenced by Active, Previous, or Pending journal state, retaining at
// least the most recent retain retired generations. Incomplete (non-terminal)
// generations are never pruned. Each deletion is durably journaled in the
// registry before unlinking files so crashes recover deterministically on reopen.
func (s *Store) PruneGenerations(ctx context.Context, retain int) (int, error) {
	if retain < 0 {
		return 0, ErrInvalid
	}
	if err := s.enter(ctx); err != nil {
		return 0, err
	}
	defer s.leave()
	if err := s.verify(ctx); err != nil {
		return 0, err
	}
	protected := s.protectedGenerations()
	var candidates []string
	for _, entry := range s.registry.Generations {
		if !entry.Complete || entry.Deleting || entry.Directory == (identity{}) || protected[entry.ID] {
			continue
		}
		candidates = append(candidates, entry.ID)
	}
	if len(candidates) <= retain {
		return 0, nil
	}
	toPrune := candidates[:len(candidates)-retain]
	pruned := 0
	for _, id := range toPrune {
		if err := ctx.Err(); err != nil {
			return pruned, err
		}
		idx := s.findGenerationIndex(id)
		if idx < 0 {
			continue
		}
		s.registry.Generations[idx].Deleting = true
		data, err := encode(s.registry)
		if err != nil {
			s.registry.Generations[idx].Deleting = false
			return pruned, err
		}
		file, err := s.base.Replace(ctx, registryName, data, s.registryFile)
		if err != nil {
			if !file.Present && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				s.registry.Generations[idx].Deleting = false
			} else {
				s.base.Degraded = true
			}
			return pruned, err
		}
		s.registryFile = file
		entry := s.registry.Generations[idx]
		if err := s.deleteGenerationOnDisk(entry); err != nil {
			s.base.Degraded = true
			return pruned, err
		}
		s.registry.Generations = append(s.registry.Generations[:idx], s.registry.Generations[idx+1:]...)
		if err := s.persistRegistry(ctx); err != nil {
			return pruned, err
		}
		pruned++
	}
	return pruned, nil
}

func (s *Store) completePendingDeletions(ctx context.Context) error {
	checkedRoot := false
	for idx := 0; idx < len(s.registry.Generations); {
		entry := s.registry.Generations[idx]
		if !entry.Deleting {
			idx++
			continue
		}
		if !checkedRoot {
			if err := s.base.CheckRoot(ctx); err != nil {
				return err
			}
			checkedRoot = true
		}
		if err := s.deleteGenerationOnDisk(entry); err != nil {
			return err
		}
		s.registry.Generations = append(s.registry.Generations[:idx], s.registry.Generations[idx+1:]...)
		if err := s.persistRegistry(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) deleteGenerationOnDisk(entry registeredGeneration) error {
	dirName := generationName(entry.ID)
	fd, err := unix.Openat(int(s.base.Directory.Fd()), dirName, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return ErrUnavailable
	}
	dir := os.NewFile(uintptr(fd), "pruning lifecycle generation")
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || !pinnedfs.OwnedDirectory(stat) || pinnedfs.StatIdentity(stat) != entry.Directory {
		dir.Close()
		return ErrUnavailable
	}
	if err := pinnedfs.CheckNamed(s.base.Directory, dirName, entry.Directory, true, ErrUnavailable); err != nil {
		dir.Close()
		return err
	}
	names, err := pinnedfs.ListNames(dir, "lifecycle generation listing", 8, ErrUnavailable, ErrRecoveryRequired)
	if err != nil {
		dir.Close()
		return err
	}
	for _, name := range names {
		if name != configName && (entry.Master == nil || name != masterName) {
			dir.Close()
			return ErrRecoveryRequired
		}
	}
	if err := pinnedfs.UnlinkExact(dir, configName, entry.Config.Identity, true, ErrUnavailable); err != nil {
		dir.Close()
		return err
	}
	if entry.Master != nil {
		if err := pinnedfs.UnlinkExact(dir, masterName, entry.Master.Identity, true, ErrUnavailable); err != nil {
			dir.Close()
			return err
		}
	}
	if err := s.syncDirectory(dir); err != nil {
		dir.Close()
		s.base.Degraded = true
		return ErrRecoveryRequired
	}
	if err := dir.Close(); err != nil {
		s.base.Degraded = true
		return ErrRecoveryRequired
	}
	if err := pinnedfs.CheckNamed(s.base.Directory, dirName, entry.Directory, true, ErrUnavailable); err != nil {
		s.base.Degraded = true
		return ErrRecoveryRequired
	}
	if err := unix.Unlinkat(int(s.base.Directory.Fd()), dirName, unix.AT_REMOVEDIR); err != nil {
		s.base.Degraded = true
		return ErrRecoveryRequired
	}
	if err := s.syncDirectory(s.base.Directory); err != nil {
		s.base.Degraded = true
		return ErrRecoveryRequired
	}
	return nil
}
