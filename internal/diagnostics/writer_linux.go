//go:build linux

package diagnostics

import (
	"bytes"
	"context"
	"time"

	"golang.org/x/sys/unix"
)

const (
	maxQueuedRecords       = 64
	maxQueuedBytes         = maxQueuedRecords * MaxRecordBytes
	maxBatchRecords        = 32
	maxBatchBytes          = 128 << 10
	asyncAccessBatchLinger = 25 * time.Millisecond
)

type diagnosticWrite struct {
	ctx       context.Context
	line      []byte
	done      chan error
	started   bool
	completed bool
}

// Only the writer completes requests. Keeping completion explicit also lets
// panic cleanup fail the unfinished suffix without changing an earlier result.
func (request *diagnosticWrite) complete(err error) {
	if !request.completed {
		request.completed = true
		if request.done != nil {
			request.done <- err
		}
	}
}

func (s *Store) startWriter() {
	s.queueChanged = make(chan struct{})
	s.writeStop = make(chan struct{})
	s.writerDone = make(chan struct{})
	go s.runWriter()
}

func (s *Store) stoppingWrites() bool {
	select {
	case <-s.writeStop:
		return true
	default:
		return false
	}
}

func (s *Store) notifyWriterLocked() {
	close(s.queueChanged)
	s.queueChanged = make(chan struct{})
}

func (s *Store) stopWriter() {
	s.writerMu.Lock()
	if s.writerDone == nil {
		s.writerMu.Unlock()
		return
	}
	if !s.stoppingWrites() {
		close(s.writeStop)
		s.notifyWriterLocked()
	}
	done := s.writerDone
	s.writerMu.Unlock()
	// The writer needs Store.mu to drain accepted records. Never wait while
	// holding that mutex or the admission mutex.
	<-done
}

func validDiagnosticLine(line []byte) bool {
	return len(line) > 0 && len(line) <= MaxRecordBytes && line[len(line)-1] == '\n'
}

// Only the private diagnostic encoder may supply lines. The caller holds
// writerMu and has already checked shutdown and both queue limits.
func (s *Store) queueRecordLocked(ctx context.Context, line []byte, done chan error) {
	s.writeQueue = append(s.writeQueue, &diagnosticWrite{ctx: ctx, line: bytes.Clone(line), done: done})
	s.queuedBytes += len(line)
	s.notifyWriterLocked()
}

func (s *Store) canQueueRecordLocked(line []byte) bool {
	return len(s.writeQueue) < maxQueuedRecords && s.queuedBytes+len(line) <= maxQueuedBytes
}

// enqueueAsyncRecord appends a best-effort async access log record without
// waiting on disk I/O or dropping records on brief writerMu handoffs.
func (s *Store) enqueueAsyncRecord(line []byte) bool {
	if s == nil || !validDiagnosticLine(line) {
		return false
	}
	s.writerMu.Lock()
	defer s.writerMu.Unlock()
	if s.writerDone == nil || s.stoppingWrites() || !s.canQueueRecordLocked(line) {
		return false
	}
	s.queueRecordLocked(context.Background(), line, nil)
	return true
}

// tryAppendRecord adds a best-effort record to the same bounded writer, with
// no mutex wait, acknowledgement, fallback write, or new goroutine.
func (s *Store) tryAppendRecord(line []byte) bool {
	if s == nil || !validDiagnosticLine(line) || !s.writerMu.TryLock() {
		return false
	}
	defer s.writerMu.Unlock()
	if s.writerDone == nil || s.stoppingWrites() || !s.canQueueRecordLocked(line) {
		return false
	}
	s.queueRecordLocked(context.Background(), line, nil)
	return true
}

// appendRecord accepts one complete JSONL record from diagnosticHandler's
// private JSON encoder. Raw external bytes must not enter this boundary.
func (s *Store) appendRecord(ctx context.Context, line []byte) error {
	if !validDiagnosticLine(line) {
		return ErrInvalid
	}
	for {
		s.writerMu.Lock()
		if err := ctx.Err(); err != nil {
			s.writerMu.Unlock()
			return err
		}
		if s.writerDone == nil || s.stoppingWrites() {
			s.writerMu.Unlock()
			return ErrUnavailable
		}
		if s.canQueueRecordLocked(line) {
			done := make(chan error, 1)
			s.queueRecordLocked(ctx, line, done)
			s.writerMu.Unlock()
			// Accepted callers wait for the actual write outcome. Cancellation is
			// checked before writing, but cannot retract a write already started.
			return <-done
		}
		changed := s.queueChanged
		s.writerMu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *Store) hasSyncQueuedLocked() bool {
	for _, req := range s.writeQueue {
		if req.done != nil {
			return true
		}
	}
	return false
}

func (s *Store) nextWriteBatch() []*diagnosticWrite {
	var lingerTimer *time.Timer
	defer func() {
		if lingerTimer != nil {
			lingerTimer.Stop()
		}
	}()
	for {
		s.writerMu.Lock()
		if len(s.writeQueue) != 0 {
			// When only non-blocking records (done == nil, e.g. 2xx request access
			// logs) are queued below a full batch and the store is not stopping,
			// coalesce up to maxBatchRecords over a short window so fsync/open/fstat
			// overhead amortizes across ~20-32 requests. Synchronous callers and
			// shutdown flush immediately with 0 ms wait.
			if len(s.writeQueue) < maxBatchRecords && s.queuedBytes < maxBatchBytes &&
				!s.stoppingWrites() && !s.hasSyncQueuedLocked() {
				if lingerTimer == nil {
					lingerTimer = time.NewTimer(asyncAccessBatchLinger)
				}
				changed := s.queueChanged
				s.writerMu.Unlock()
				select {
				case <-changed:
					continue
				case <-lingerTimer.C:
					lingerTimer = nil
					s.writerMu.Lock()
					if len(s.writeQueue) == 0 {
						s.writerMu.Unlock()
						continue
					}
				}
			}
			if lingerTimer != nil {
				lingerTimer.Stop()
				lingerTimer = nil
			}
			count, size := 0, 0
			for _, request := range s.writeQueue {
				if count == maxBatchRecords || size+len(request.line) > maxBatchBytes {
					break
				}
				count++
				size += len(request.line)
			}
			batch := append([]*diagnosticWrite(nil), s.writeQueue[:count]...)
			copy(s.writeQueue, s.writeQueue[count:])
			clear(s.writeQueue[len(s.writeQueue)-count:])
			s.writeQueue = s.writeQueue[:len(s.writeQueue)-count]
			s.queuedBytes -= size
			s.notifyWriterLocked()
			s.writerMu.Unlock()
			return batch
		}
		if s.stoppingWrites() {
			s.writerMu.Unlock()
			return nil
		}
		changed := s.queueChanged
		s.writerMu.Unlock()
		<-changed
	}
}

func completeDiagnosticWrites(requests []*diagnosticWrite, err error) {
	for _, request := range requests {
		request.complete(err)
	}
}

func failDiagnosticWrites(requests []*diagnosticWrite) {
	for _, request := range requests {
		err := ErrUnavailable
		if !request.started && request.ctx.Err() != nil {
			err = request.ctx.Err()
		}
		request.complete(err)
	}
}

func (s *Store) runWriter() {
	var batch []*diagnosticWrite
	defer func() {
		if recover() != nil {
			// A failed writer must not strand synchronous callers or let Close
			// release the process lock while accepted work remains unaccounted for.
			s.markDegraded()
			s.writerMu.Lock()
			if !s.stoppingWrites() {
				close(s.writeStop)
			}
			failDiagnosticWrites(batch)
			failDiagnosticWrites(s.writeQueue)
			s.writeQueue = nil
			s.queuedBytes = 0
			s.notifyWriterLocked()
			s.writerMu.Unlock()
		}
		close(s.writerDone)
	}()
	for {
		batch = s.nextWriteBatch()
		if len(batch) == 0 {
			return
		}
		s.writeBatch(batch)
		batch = nil
	}
}

func (s *Store) writeBatch(batch []*diagnosticWrite) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pending []*diagnosticWrite
	fail := func() {
		s.degraded = true
		failDiagnosticWrites(batch)
	}
	verifiedHealth := false
	verifiedActiveFile := false
	var lastPrunedDay string
	var remainingBatchBytes int64
	for _, r := range batch {
		remainingBatchBytes += int64(len(r.line))
	}
	for _, request := range batch {
		lineLen := int64(len(request.line))
		request.started = true
		if err := request.ctx.Err(); err != nil {
			request.complete(err)
			remainingBatchBytes -= lineLen
			continue
		}
		if !verifiedHealth {
			if err := s.healthyWriteLocked(request.ctx); err != nil {
				if err == context.Canceled || err == context.DeadlineExceeded {
					request.complete(err)
					remainingBatchBytes -= lineLen
					continue
				}
				fail()
				return
			}
			verifiedHealth = true
		}
		now := s.now().UTC()
		day := now.Format("2006-01-02")
		if s.active == nil || s.activeSize+lineLen > s.cfg.MaxFileBytes || s.activeDay != day {
			// finishActiveLocked syncs this file before closing it and publishing
			// its final registry size. No later-file failure can undo these acks.
			if err := s.finishActiveLocked(); err != nil {
				fail()
				return
			}
			completeDiagnosticWrites(pending, nil)
			pending = pending[:0]
			if err := s.pruneLocked(now, true); err != nil {
				fail()
				return
			}
			if err := s.createActiveLocked(now); err != nil {
				fail()
				return
			}
			lastPrunedDay = day
			verifiedActiveFile = false
		} else if lastPrunedDay != day {
			if err := s.pruneLocked(now, false); err != nil {
				fail()
				return
			}
			lastPrunedDay = day
		}
		if !verifiedActiveFile {
			// Check space for the remaining batch if it fits in the current file,
			// falling back to the single-line check if rotation will split the batch.
			need := lineLen
			if s.activeSize+remainingBatchBytes <= s.cfg.MaxFileBytes {
				need = remainingBatchBytes
			}
			if err := s.ensureSpaceLocked(need); err != nil {
				fail()
				return
			}
			var current *entry
			for index := range s.registry.Files {
				if s.registry.Files[index].Name == s.activeName {
					current = &s.registry.Files[index]
					break
				}
			}
			if current == nil {
				fail()
				return
			}
			check, stat, err := s.registeredFile(*current, unix.O_RDONLY)
			if err != nil {
				fail()
				return
			}
			if err := check.Close(); err != nil || stat.Size != s.activeSize {
				fail()
				return
			}
			verifiedActiveFile = true
		}
		before := s.activeSize
		if err := s.writeAll(s.active, request.line); err != nil {
			// Only the current incomplete line is rolled back. Earlier batches
			// and files may already be acknowledged and must never be truncated.
			_ = s.active.Truncate(before)
			_ = s.syncFile(s.active)
			fail()
			return
		}
		s.activeSize += lineLen
		remainingBatchBytes -= lineLen
		pending = append(pending, request)
	}
	if len(pending) != 0 {
		if err := s.syncFile(s.active); err != nil {
			fail()
			return
		}
		completeDiagnosticWrites(pending, nil)
	}
}
