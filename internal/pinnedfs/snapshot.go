package pinnedfs

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

// Snapshot is a pinned immutable-size file reader bound to a context lifetime.
type Snapshot struct {
	Mu                sync.Mutex
	File              *os.File
	Release           func(error)
	Failure           func()
	ctx               context.Context
	name              string
	size              int64
	modTime           time.Time
	offset            int64
	closed            bool
	closeDone         chan struct{}
	closeErr          error
	stop              func() bool
	errUnavailable    error
	errInvalid        error
	errRead           error
	ctxErrOnReadError bool
}

// NewSnapshot constructs a pinned reader over an already-opened regular file.
func NewSnapshot(file *os.File, ctx context.Context, name string, size int64, modTime time.Time, errUnavailable, errInvalid, errRead error, ctxErrOnReadError bool, failure func()) *Snapshot {
	return &Snapshot{
		File:              file,
		Failure:           failure,
		ctx:               ctx,
		name:              name,
		size:              size,
		modTime:           modTime,
		errUnavailable:    errUnavailable,
		errInvalid:        errInvalid,
		errRead:           errRead,
		ctxErrOnReadError: ctxErrOnReadError,
	}
}

// Arm binds context cancellation to closing the snapshot.
func (s *Snapshot) Arm(ctx context.Context) {
	s.Mu.Lock()
	if !s.closed {
		s.stop = context.AfterFunc(ctx, func() { _ = s.Close() })
	}
	s.Mu.Unlock()
}

// Disarm cancels the context-cancellation hook without closing the file.
func (s *Snapshot) Disarm() {
	s.Mu.Lock()
	if s.stop != nil {
		s.stop()
	}
	s.Mu.Unlock()
}

// CloseDone returns the channel closed when Close has finished releasing.
func (s *Snapshot) CloseDone() <-chan struct{} {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.closeDone
}

func (s *Snapshot) Name() string       { return s.name }
func (s *Snapshot) Size() int64        { return s.size }
func (s *Snapshot) ModTime() time.Time { return s.modTime }

func (s *Snapshot) Read(p []byte) (int, error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if s.closed {
		return 0, s.errUnavailable
	}
	if len(p) == 0 {
		return 0, nil
	}
	if s.offset >= s.size {
		return 0, io.EOF
	}
	if int64(len(p)) > s.size-s.offset {
		p = p[:s.size-s.offset]
	}
	n, err := s.File.ReadAt(p, s.offset)
	s.offset += int64(n)
	if errors.Is(err, io.EOF) && s.offset == s.size {
		return n, nil
	}
	if err != nil {
		if s.ctxErrOnReadError && s.ctx.Err() != nil {
			return n, s.ctx.Err()
		}
		if s.Failure != nil {
			s.Failure()
		}
		return n, s.errRead
	}
	return n, nil
}

func (s *Snapshot) Seek(offset int64, whence int) (int64, error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if s.closed {
		return 0, s.errUnavailable
	}
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		if offset > s.size-s.offset || offset < -s.offset {
			return 0, s.errInvalid
		}
		next = s.offset + offset
	case io.SeekEnd:
		if offset > 0 || offset < -s.size {
			return 0, s.errInvalid
		}
		next = s.size + offset
	default:
		return 0, s.errInvalid
	}
	if next < 0 || next > s.size {
		return 0, s.errInvalid
	}
	s.offset = next
	return next, nil
}

func (s *Snapshot) Close() error {
	s.Mu.Lock()
	if s.closed {
		done := s.closeDone
		s.Mu.Unlock()
		<-done
		s.Mu.Lock()
		err := s.closeErr
		s.Mu.Unlock()
		return err
	}
	s.closed = true
	s.closeDone = make(chan struct{})
	if s.stop != nil {
		s.stop()
	}
	err := s.File.Close()
	s.Mu.Unlock()
	if err != nil {
		err = s.errUnavailable
	}
	if s.Release != nil {
		s.Release(err)
	}
	s.Mu.Lock()
	s.closeErr = err
	close(s.closeDone)
	s.Mu.Unlock()
	return err
}
