//go:build linux

package recoverycontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"os"

	"github.com/moooyo/goby/internal/pinnedfs"
	"golang.org/x/sys/unix"
)

// Store holds a directory lock and a registered mutex-file lock until Close.
// Callers must keep it open for the coordinator's complete operation lifetime.
type Store struct {
	base          *pinnedfs.DirStore
	gate          chan struct{}
	marker        ownerMarker
	currentFile   pinnedfs.TrackedFile
	parsedCurrent *parsedRecord
	proof         publicationProof
	proofFile     pinnedfs.TrackedFile
	syncFile      func(*os.File) error
	syncDirectory func(*os.File) error
	rename        func(int, string, int, string, uint) error
}

// A parsed record owns immutable payload bytes from a fully verified read or
// a normalized candidate whose exact encoding was durably published.
// Its file and current publication authority must still be checked on each use.
type parsedRecord struct {
	file  pinnedfs.TrackedFile
	value record
}

func temporaryName(name string) bool { return pinnedfs.TemporaryName(name) }

func Open(ctx context.Context, directory, deploymentID string) (*Store, error) {
	if directory == "" {
		directory = DefaultDirectory
	}
	if !pinnedfs.ValidDirectory(directory) || !validHex(deploymentID, 32) {
		return nil, ErrInvalid
	}
	s := &Store{
		syncFile:      func(f *os.File) error { return f.Sync() },
		syncDirectory: func(f *os.File) error { return f.Sync() },
		rename:        unix.Renameat2,
	}
	cfg := pinnedfs.DirStoreConfig{
		DirLabel:            "recovery control directory",
		ListingLabel:        "recovery control directory listing",
		MarkerName:          markerName,
		LockName:            lockName,
		MaxMetadataBytes:    maxMetadataBytes,
		MaxCheckBytes:       maxRecordBytes,
		MaxDirEntries:       maxDirectoryEntries,
		ErrInvalid:          ErrInvalid,
		ErrBusy:             ErrBusy,
		ErrUnavailable:      ErrUnavailable,
		ErrRecoveryRequired: ErrRecoveryRequired,
		ErrTooManyEntries:   ErrRecoveryRequired,
	}
	hooks := pinnedfs.DirStoreOpenHooks{
		ParseMarker: func(data []byte) (pinnedfs.Identity, error) {
			if err := decode(data, &s.marker); err != nil || s.marker.Version != 1 || !validHex(s.marker.DeploymentID, 32) || !validHex(s.marker.StoreID, 32) || s.marker.Lock.Device == 0 || s.marker.Lock.Inode == 0 {
				return pinnedfs.Identity{}, ErrUnavailable
			}
			if s.marker.DeploymentID != deploymentID {
				return pinnedfs.Identity{}, ErrConflict
			}
			return s.marker.Lock, nil
		},
		RebindMarker: func(newLock pinnedfs.Identity) ([]byte, error) {
			s.marker.Lock = newLock
			return encode(s.marker)
		},
		InitNew: func(ctx context.Context, ds *pinnedfs.DirStore, trackCreated func(string, pinnedfs.TrackedFile)) ([]byte, error) {
			storeID, err := pinnedfs.RandomHex16(ErrUnavailable)
			if err != nil {
				return nil, err
			}
			s.marker = ownerMarker{Version: 1, DeploymentID: deploymentID, StoreID: storeID, Lock: ds.LockID}
			initial := record{Version: 1, DeploymentID: deploymentID, StoreID: storeID}
			data, _ := encode(initial)
			file, err := ds.Replace(ctx, currentName, data, pinnedfs.TrackedFile{})
			trackCreated(currentName, file)
			if err != nil {
				return nil, err
			}
			s.currentFile = file
			s.proof = publicationProof{
				Version:      1,
				DeploymentID: deploymentID,
				StoreID:      storeID,
				Candidate:    recordReference{Digest: file.Digest, Identity: file.Identity},
			}
			data, _ = encode(s.proof)
			file, err = ds.Replace(ctx, proofName, data, pinnedfs.TrackedFile{})
			trackCreated(proofName, file)
			if err != nil {
				return nil, err
			}
			s.proofFile = file
			return encode(s.marker)
		},
	}
	ds, err := pinnedfs.OpenDirStore(ctx, directory, cfg, hooks)
	if err != nil {
		return nil, err
	}
	s.base = ds
	s.gate = ds.Gate
	ds.SyncFile = func(f *os.File) error { return s.syncFile(f) }
	ds.SyncDirectory = func(f *os.File) error { return s.syncDirectory(f) }
	ds.Rename = func(oldFD int, oldName string, newFD int, newName string, flags uint) error {
		return s.rename(oldFD, oldName, newFD, newName, flags)
	}
	if err := s.load(ctx); err != nil {
		_ = ds.CloseDescriptors()
		return nil, err
	}
	return s, nil
}

func (s *Store) enter(ctx context.Context) error { return s.base.Enter(ctx) }
func (s *Store) leave()                          { s.base.Leave() }
func (s *Store) replace(ctx context.Context, name string, data []byte, expected pinnedfs.TrackedFile) (pinnedfs.TrackedFile, error) {
	return s.base.Replace(ctx, name, data, expected)
}

func (s *Store) load(ctx context.Context) error {
	data, file, err := pinnedfs.ReadRegular(ctx, s.base.Directory, proofName, maxMetadataBytes, ErrUnavailable)
	if err != nil {
		return err
	}
	if !file.Present {
		return ErrRecoveryRequired
	}
	if err := decode(data, &s.proof); err != nil {
		return err
	}
	s.proofFile = file
	currentData, file, err := pinnedfs.ReadRegular(ctx, s.base.Directory, currentName, maxRecordBytes, ErrUnavailable)
	if err != nil {
		return err
	}
	if !file.Present {
		return ErrRecoveryRequired
	}
	s.currentFile = file
	if err := s.rebindProofDevicesOnOpen(ctx, currentData, file); err != nil {
		return err
	}
	_, _, err = s.readCurrent(ctx)
	return err
}

func (s *Store) rebindProofDevicesOnOpen(ctx context.Context, currentData []byte, currentFile pinnedfs.TrackedFile) error {
	rootDev := s.base.DirectoryID.Device
	needCandidate := s.proof.Candidate.Identity.Device != rootDev
	needBefore := s.proof.Before != nil && s.proof.Before.Identity.Device != rootDev
	if !needCandidate && !needBefore {
		return nil
	}
	if err := s.validateProof(); err != nil {
		return err
	}
	if s.proof.Candidate.Identity.Device == 0 || s.proof.Candidate.Identity.Inode == 0 {
		return ErrRecoveryRequired
	}
	if s.proof.Before != nil && (s.proof.Before.Identity.Device == 0 || s.proof.Before.Identity.Inode == 0 || s.proof.Before.Identity.Inode == s.proof.Candidate.Identity.Inode) {
		return ErrRecoveryRequired
	}
	if currentFile.Identity.Device != rootDev {
		return ErrRecoveryRequired
	}
	var current record
	if err := decode(currentData, &current); err != nil {
		return err
	}
	if current.Version != 1 || current.DeploymentID != s.marker.DeploymentID || current.StoreID != s.marker.StoreID {
		return ErrRecoveryRequired
	}
	matches := func(ref recordReference) bool {
		return ref.Revision == current.Revision && ref.Digest == currentFile.Digest &&
			ref.PreviousDigest == current.PreviousDigest && ref.Identity.Inode == currentFile.Identity.Inode
	}
	if !matches(s.proof.Candidate) && (s.proof.Before == nil || !matches(*s.proof.Before)) {
		return ErrRecoveryRequired
	}
	s.proof.Candidate.Identity.Device = rootDev
	if s.proof.Before != nil {
		s.proof.Before.Identity.Device = rootDev
	}
	proofData, err := encode(s.proof)
	if err != nil {
		return err
	}
	proofFile, err := s.base.Replace(ctx, proofName, proofData, s.proofFile)
	if err != nil {
		return err
	}
	s.proofFile = proofFile
	return nil
}

func (s *Store) validateProof() error {
	p := s.proof
	if p.Version != 1 || p.DeploymentID != s.marker.DeploymentID || p.StoreID != s.marker.StoreID || !validReference(p.Candidate) {
		return ErrRecoveryRequired
	}
	if p.Before == nil {
		if p.Candidate.Revision != 0 {
			return ErrRecoveryRequired
		}
		return nil
	}
	if !validReference(*p.Before) || p.Before.Revision == ^uint64(0) || p.Candidate.Revision != p.Before.Revision+1 || p.Candidate.PreviousDigest != p.Before.Digest || p.Before.Identity == p.Candidate.Identity {
		return ErrRecoveryRequired
	}
	return nil
}

// readCurrent retains private payload storage. Public callers must construct a
// snapshot only after all current-record and publication checks succeed.
func (s *Store) readCurrent(ctx context.Context) (record, recordReference, error) {
	if err := s.base.CheckRoot(ctx); err != nil {
		return record{}, recordReference{}, err
	}
	if err := s.base.CheckTracked(ctx, proofName, s.proofFile); err != nil {
		return record{}, recordReference{}, err
	}
	if err := s.validateProof(); err != nil {
		return record{}, recordReference{}, err
	}
	data, file, err := pinnedfs.ReadRegular(ctx, s.base.Directory, currentName, maxRecordBytes, ErrUnavailable)
	if err != nil {
		return record{}, recordReference{}, err
	}
	if !file.Present || file != s.currentFile {
		return record{}, recordReference{}, ErrUnavailable
	}
	parsed := s.parsedCurrent
	if parsed == nil || parsed.file != file {
		var current record
		if err := decode(data, &current); err != nil {
			return record{}, recordReference{}, err
		}
		if current.Version != 1 || current.DeploymentID != s.marker.DeploymentID || current.StoreID != s.marker.StoreID {
			return record{}, recordReference{}, ErrRecoveryRequired
		}
		if current.Revision == 0 {
			if current.PreviousDigest != "" || !bytes.Equal(current.Payload, []byte("null")) {
				return record{}, recordReference{}, ErrRecoveryRequired
			}
		} else {
			if !validHex(current.PreviousDigest, 64) {
				return record{}, recordReference{}, ErrRecoveryRequired
			}
			normalized, err := normalizePayload(current.Payload)
			if err != nil || !bytes.Equal(normalized, current.Payload) {
				return record{}, recordReference{}, ErrRecoveryRequired
			}
		}
		parsed = &parsedRecord{file: file, value: current}
	}
	current := parsed.value
	actual := recordReference{Revision: current.Revision, Digest: file.Digest, PreviousDigest: current.PreviousDigest, Identity: file.Identity}
	if actual != s.proof.Candidate && (s.proof.Before == nil || actual != *s.proof.Before) {
		return record{}, recordReference{}, ErrRecoveryRequired
	}
	names, err := s.base.ListNames()
	if err != nil {
		return record{}, recordReference{}, err
	}
	for _, name := range names {
		if name == markerName || name == lockName || name == currentName || name == proofName {
			continue
		}
		if !pinnedfs.TemporaryName(name) {
			return record{}, recordReference{}, ErrRecoveryRequired
		}
		// Temporary files from a crashed process are inert. They must be safe
		// regular files but are never read into a record or deleted by name.
		present, err := pinnedfs.InspectInertRegular(ctx, s.base.Directory, name, maxRecordBytes, ErrUnavailable)
		if err != nil {
			return record{}, recordReference{}, err
		}
		if !present {
			return record{}, recordReference{}, ErrUnavailable
		}
	}
	if err := s.base.CheckRoot(ctx); err != nil {
		return record{}, recordReference{}, err
	}
	s.parsedCurrent = parsed
	return current, actual, nil
}

func (s *Store) Read(ctx context.Context) (Snapshot, error) {
	if err := s.enter(ctx); err != nil {
		return Snapshot{}, err
	}
	defer s.leave()
	current, reference, err := s.readCurrent(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	return recordSnapshot(current, reference.Digest), nil
}

// CompareAndSwap replaces the record only when expectedDigest identifies the
// actual current record. Every successful write advances the revision, even
// for identical payloads. ErrRecoveryRequired may mean the candidate is already
// published: close, reopen and Read instead of blindly repeating the mutation.
func (s *Store) CompareAndSwap(ctx context.Context, expectedDigest string, payload []byte) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if !validHex(expectedDigest, 64) {
		return Snapshot{}, ErrInvalid
	}
	normalized, err := normalizePayload(payload)
	if err != nil {
		return Snapshot{}, err
	}
	if err := s.enter(ctx); err != nil {
		return Snapshot{}, err
	}
	defer s.leave()
	_, before, err := s.readCurrent(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	if before.Digest != expectedDigest || before.Revision == ^uint64(0) {
		return Snapshot{}, ErrConflict
	}
	candidate := record{Version: 1, DeploymentID: s.marker.DeploymentID, StoreID: s.marker.StoreID, Revision: before.Revision + 1, PreviousDigest: before.Digest, Payload: normalized}
	data, err := encode(candidate)
	if err != nil || len(data) > maxRecordBytes {
		return Snapshot{}, ErrInvalid
	}
	// The encoder can escape characters inside RawMessage. Reuse the payload
	// representation that a fresh read decodes, while preserving the CAS result.
	var parsedCandidate record
	if err := json.Unmarshal(data, &parsedCandidate); err != nil {
		return Snapshot{}, ErrInvalid
	}
	temporary, candidateFile, err := s.base.CreateTemporary(ctx, data)
	if err != nil {
		return Snapshot{}, err
	}
	defer s.base.RemoveOwnedTemporary(temporary, candidateFile)
	proof := publicationProof{Version: 1, DeploymentID: s.marker.DeploymentID, StoreID: s.marker.StoreID, Before: &before, Candidate: recordReference{Revision: candidate.Revision, Digest: candidateFile.Digest, PreviousDigest: before.Digest, Identity: candidateFile.Identity}}
	proofData, _ := encode(proof)
	proofFile, err := s.base.Replace(ctx, proofName, proofData, s.proofFile)
	if err != nil {
		return Snapshot{}, err
	}
	s.proof = proof
	s.proofFile = proofFile
	if err := s.base.CheckTracked(ctx, proofName, s.proofFile); err != nil {
		return Snapshot{}, err
	}
	// A cancelled or failed pre-rename call can leave a newer proof with the
	// old current record. The next CAS must use this actual before-reference.
	file, err := s.base.Publish(ctx, temporary, candidateFile, currentName, s.currentFile)
	if err != nil {
		return Snapshot{}, err
	}
	s.currentFile = file
	s.parsedCurrent = nil
	// Escaping can expand an accepted payload beyond the read limit. Keep
	// those records on the existing full-validation path.
	if len(parsedCandidate.Payload) <= MaxPayloadBytes {
		s.parsedCurrent = &parsedRecord{file: file, value: parsedCandidate}
	}
	return recordSnapshot(candidate, file.Digest), nil
}

// Close waits for the current bounded operation and then releases both locks.
// It is safe concurrently and idempotent. Contexts cannot interrupt a kernel
// filesystem call, including an fsync, that is already in progress.
func (s *Store) Close() error {
	if err := s.base.Close(); err != nil {
		return ErrUnavailable
	}
	return nil
}
