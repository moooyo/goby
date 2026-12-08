//go:build linux

package transcode

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const (
	defaultPublishFallbackInterval = 250 * time.Millisecond
	legacyPublishPollInterval      = 25 * time.Millisecond
	dirWatchPollTimeoutMs          = 250
	dirWatchMask                   = unix.IN_MOVED_TO | unix.IN_CLOSE_WRITE | unix.IN_CREATE
)

// dirEventWatcher watches a single transcode output directory via Linux inotify
// and coalesces file creation, write-close, and atomic-rename notifications into
// non-blocking wakeups on Events.
type dirEventWatcher struct {
	fd        int
	wakeRead  int
	wakeWrite int
	events    chan struct{}
	done      chan struct{}
	closed    atomic.Bool
	closeOnce sync.Once
}

// newDirEventWatcher initializes an inotify watcher on dir. On any OS-level
// setup error (such as ENOSPC or EMFILE watch limits), it returns nil so callers
// can fall back transparently to timer-based polling.
func newDirEventWatcher(dir string) *dirEventWatcher {
	if dir == "" {
		return nil
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil
	}
	if _, err := unix.InotifyAddWatch(fd, dir, dirWatchMask); err != nil {
		_ = unix.Close(fd)
		return nil
	}
	var pipeFDs [2]int
	if err := unix.Pipe2(pipeFDs[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		_ = unix.Close(fd)
		return nil
	}
	w := &dirEventWatcher{
		fd:        fd,
		wakeRead:  pipeFDs[0],
		wakeWrite: pipeFDs[1],
		events:    make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
	go w.run()
	return w
}

// Events returns a coalesced wakeup channel. Calling Events on a nil watcher
// returns a nil channel so select blocks ignore it safely.
func (w *dirEventWatcher) Events() <-chan struct{} {
	if w == nil {
		return nil
	}
	return w.events
}

// Close stops the background watcher goroutine and releases all owned FDs.
// It is idempotent and safe to call on a nil receiver.
func (w *dirEventWatcher) Close() {
	if w == nil {
		return
	}
	w.closeOnce.Do(func() {
		w.closed.Store(true)
		var b [1]byte
		_, _ = unix.Write(w.wakeWrite, b[:])
		<-w.done
		_ = unix.Close(w.fd)
		_ = unix.Close(w.wakeRead)
		_ = unix.Close(w.wakeWrite)
	})
}

func (w *dirEventWatcher) run() {
	defer close(w.done)
	var buf [4096]byte
	for {
		if w.closed.Load() {
			return
		}
		fds := [2]unix.PollFd{
			{Fd: int32(w.fd), Events: unix.POLLIN},
			{Fd: int32(w.wakeRead), Events: unix.POLLIN},
		}
		n, err := unix.Poll(fds[:], dirWatchPollTimeoutMs)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		if w.closed.Load() || fds[1].Revents&(unix.POLLIN|unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return
		}
		if n == 0 {
			continue
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return
		}
		if fds[0].Revents&unix.POLLIN == 0 {
			continue
		}
		gotEvent := false
		for {
			if w.closed.Load() {
				return
			}
			readN, readErr := unix.Read(w.fd, buf[:])
			if readN > 0 {
				gotEvent = true
				continue
			}
			if readErr == nil {
				break
			}
			if errors.Is(readErr, unix.EINTR) {
				continue
			}
			if errors.Is(readErr, unix.EAGAIN) || errors.Is(readErr, unix.EWOULDBLOCK) {
				break
			}
			return
		}
		if gotEvent {
			select {
			case w.events <- struct{}{}:
			default:
			}
		}
	}
}

func publishTickerInterval(customPoll time.Duration, hasWatcher bool) time.Duration {
	if customPoll > 0 {
		return customPoll
	}
	if hasWatcher {
		return defaultPublishFallbackInterval
	}
	return legacyPublishPollInterval
}
