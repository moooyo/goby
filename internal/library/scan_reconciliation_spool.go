package library

import (
	"context"
	"os"
	"strings"

	"github.com/moooyo/goby/internal/library/spool"
	"github.com/moooyo/goby/internal/primaryio"
)

const (
	scanSpoolEntrySize           = spool.EntrySize
	scanSpoolWriteBatchEntries   = spool.WriteBatchEntries
	scanSpoolReadBlockEntries    = spool.ReadBlockEntries
	scanSpoolReadCacheBlocks     = spool.ReadCacheBlocks
	scanSpoolReadBlockBytes      = spool.ReadBlockBytes
	scanSpoolReadCacheMinEntries = spool.ReadCacheMinEntries
	scanSpoolReadCacheMaxEntries = spool.ReadCacheMaxEntries
)

type (
	scanReconciliationSpoolOptions = spool.Options
	scanSpoolIdentityReader        = spool.IdentityReader
	scanSpoolChangeTracker         = spool.ChangeTracker
	scanSpoolIdentity              = spool.Identity
	scanReconciliationSpoolStats   = spool.Stats
	scanReconciliationSpoolCleanup = spool.Cleanup
	scanReconciliationSpool        = spool.Spool
	scanSpoolVersion               = spool.Version
	scanSpoolDirectory             = spool.DirectoryRecord
	scanSpoolEntry                 = spool.Entry
	scanSpoolEntryBatchWriter      = spool.EntryBatchWriter
	scanSpoolEntryBlockReader      = spool.EntryBlockReader
	scanSpoolDirectoryChanges      = spool.DirectoryChanges
)

var (
	scanSpoolFileName                    = spool.FileName
	scanSpoolEncodeHeader                = spool.EncodeHeader
	scanSpoolWriteHeader                 = spool.WriteHeader
	scanSpoolEncodeEntry                 = spool.EncodeEntry
	scanSpoolDecodeEntry                 = spool.DecodeEntry
	scanSpoolLookup                      = spool.Lookup
	scanSpoolEntryCacheEligible          = spool.EntryCacheEligible
	scanSpoolDirectoryIdentity           = spool.DirectoryIdentity
	newScanSpoolChangeTracker            = spool.NewChangeTracker
	scanSpoolLocalNotificationFilesystem = spool.LocalNotificationFilesystem
)

func newScanReconciliationSpoolEvidence(ctx context.Context, options scanReconciliationSpoolOptions) *scanReconciliationEvidence {
	evidence := &scanReconciliationEvidence{roots: make(map[string]*scanReconciliationRootEvidence)}
	sp, err := spool.New(ctx, options)
	if sp == nil && err != nil {
		evidence.err = err
		evidence.closed = true
		return evidence
	}
	evidence.spool = sp
	if err != nil {
		evidence.Disable(err)
	}
	return evidence
}

func (evidence *scanReconciliationEvidence) spoolRootLookup() spool.RootLookup {
	return func(rootID string) (spool.RootAnchor, bool) {
		root := evidence.roots[rootID]
		if root == nil {
			return spool.RootAnchor{}, false
		}
		return spool.RootAnchor{Anchor: root.anchor, Info: root.info}, true
	}
}

func (evidence *scanReconciliationEvidence) CleanupDone() <-chan struct{} {
	if evidence != nil && evidence.spool != nil {
		return evidence.spool.Done()
	}
	done := make(chan struct{})
	close(done)
	return done
}

func (evidence *scanReconciliationEvidence) CleanupStatus() (bool, scanReconciliationSpoolCleanup) {
	if evidence == nil || evidence.spool == nil {
		return true, scanReconciliationSpoolCleanup{}
	}
	return evidence.spool.CleanupStatus()
}

func (evidence *scanReconciliationEvidence) SpoolStats() scanReconciliationSpoolStats {
	if evidence == nil || evidence.spool == nil {
		return scanReconciliationSpoolStats{}
	}
	return evidence.spool.Stats()
}

func (evidence *scanReconciliationEvidence) attachSpoolRoot(rootID string, borrowed *os.Root) error {
	anchor, err := evidence.spool.AttachRoot(rootID, borrowed, len(evidence.roots))
	if err != nil {
		return evidence.Disable(err)
	}
	evidence.roots[strings.Clone(rootID)] = &scanReconciliationRootEvidence{anchor: anchor.Anchor, info: anchor.Info}
	return nil
}

// BeginDirectoryObservation starts the history witness before the scanner's
// first ReadDir. There is at most one pending directory because a scan records
// its raw membership before descending. A caller cannot reconstruct this
// missing pre-read boundary after receiving a possibly stale raw listing.
func (evidence *scanReconciliationEvidence) BeginDirectoryObservation(rootID, relative string, directory *os.File, before os.FileInfo) error {
	return evidence.BeginDirectoryObservationFor(evidence.directoryObservationContext(), rootID, relative, directory, before)
}

func (evidence *scanReconciliationEvidence) BeginDirectoryObservationFor(ctx context.Context, rootID, relative string, directory *os.File, before os.FileInfo) error {
	return evidence.runDirectoryObservation(ctx, func() error {
		return evidence.beginDirectoryObservationObserved(ctx, rootID, relative, directory, before)
	})
}

func (evidence *scanReconciliationEvidence) beginDirectoryObservationObserved(ctx context.Context, rootID, relative string, directory *os.File, before os.FileInfo) error {
	if ctx == nil {
		return ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return evidence.Disable(err)
	}
	if err := evidence.Err(); err != nil {
		return err
	}
	if evidence.spool == nil {
		return nil
	}
	if !evidence.observation.retain() {
		return errScanReconciliationEvidenceUnavailable
	}
	defer evidence.observation.release()
	if err := evidence.spool.BeginDirectoryObservation(ctx, rootID, relative, directory, before, evidence.roots[rootID] != nil); err != nil {
		return evidence.Disable(err)
	}
	return nil
}

func (evidence *scanReconciliationEvidence) recordSpoolDirectory(ctx context.Context, rootID, relative string, before os.FileInfo, raw []os.DirEntry) error {
	if err := evidence.Err(); err != nil {
		return err
	}
	if !evidence.observation.retain() {
		return errScanReconciliationEvidenceUnavailable
	}
	defer evidence.observation.release()
	charged, err := evidence.spool.RecordDirectory(ctx, rootID, relative, before, raw, evidence.spoolRootLookup())
	if charged {
		evidence.incompleteDirectories++
	}
	if err != nil {
		return evidence.Disable(err)
	}
	return nil
}

func (evidence *scanReconciliationEvidence) completeSpoolDirectory(ctx context.Context, rootID, relative string) error {
	if err := evidence.Err(); err != nil {
		return err
	}
	if !evidence.observation.retain() {
		return errScanReconciliationEvidenceUnavailable
	}
	defer evidence.observation.release()
	newlyCompleted, err := evidence.spool.CompleteDirectory(ctx, rootID, relative, evidence.spoolRootLookup())
	if err != nil {
		return evidence.Disable(err)
	}
	if newlyCompleted {
		evidence.incompleteDirectories--
		if relative == "." {
			evidence.completeRoots++
		}
	}
	return nil
}

func (evidence *scanReconciliationEvidence) verifySpoolDirectory(ctx context.Context, record *scanSpoolDirectory, held *os.Root) error {
	return evidence.spool.VerifyDirectory(ctx, record, held, evidence.spoolRootLookup())
}

func (evidence *scanReconciliationEvidence) revalidateSpool(ctx context.Context) error {
	if !evidence.observation.retain() {
		return errScanReconciliationEvidenceUnavailable
	}
	defer evidence.observation.release()
	err := evidence.spool.Revalidate(ctx, evidence.spoolRootLookup(), func(phaseCtx context.Context, rootID string, fn func(context.Context) error) error {
		return runDirectoryPrimaryPhase(phaseCtx, rootID, primaryio.Background, fn)
	})
	if err != nil {
		if primaryDirectoryBusy(err) {
			return err
		}
		return evidence.Disable(err)
	}
	return nil
}

func (evidence *scanReconciliationEvidence) spoolPathAbsent(ctx context.Context, rootID, relative string) (bool, error) {
	if !evidence.observation.retain() {
		return false, errScanReconciliationEvidenceUnavailable
	}
	defer evidence.observation.release()
	absent, err := evidence.spool.PathAbsent(ctx, rootID, relative, evidence.spoolRootLookup())
	if err != nil {
		return false, evidence.Disable(err)
	}
	return absent, nil
}
