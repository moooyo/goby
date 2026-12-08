//go:build linux

package transcode

import (
	"context"
	"io"
	"os"
	"sync"
)

type generatedPipeParser interface {
	io.Writer
	finish() error
	fail(error) error
}

type generatedPipe struct {
	read, write *os.File
	parser      generatedPipeParser
	err         error
}

// GeneratedPipeObserver drains private FFmpeg stats pipes into bounded per-rendition snapshots.
type GeneratedPipeObserver[T any] struct {
	ctx         context.Context
	pipes       []*generatedPipe
	done        chan struct{}
	mu          sync.Mutex
	latest      [MaxHLSRenditions]T
	err         error
	startOnce   sync.Once
	closeOnce   sync.Once
	stopContext func() bool
}

type generatedInputObserver = GeneratedPipeObserver[GeneratedInputEvidence]

func newGeneratedPipeObserver[T any](
	ctx context.Context,
	count int,
	cancel func(),
	makeParser func(index int, onEvidence func(rendition int, value T), onFail func(error)) (generatedPipeParser, error),
) (*GeneratedPipeObserver[T], error) {
	if ctx == nil || count < 1 || count > MaxHLSRenditions {
		return nil, ErrInvalidOptions
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	observer := &GeneratedPipeObserver[T]{ctx: ctx, done: make(chan struct{})}
	fail := func(err error) {
		// Preserve the originating fault before closing siblings so a lower-indexed
		// reader cannot mask the actual report or parser failure with ErrClosed.
		if err != nil {
			observer.mu.Lock()
			if observer.err == nil {
				observer.err = err
			}
			observer.mu.Unlock()
		}
		// Close every reader even when the caller supplied no cancellation callback
		// or that callback panics / ends this goroutine with Goexit.
		observer.closePipes()
		if cancel != nil {
			cancel()
		}
	}
	onEvidence := func(rendition int, value T) {
		observer.mu.Lock()
		observer.latest[rendition] = value
		observer.mu.Unlock()
	}
	for index := 0; index < count; index++ {
		parser, err := makeParser(index, onEvidence, fail)
		if err != nil {
			observer.close()
			return nil, err
		}
		read, write, err := os.Pipe()
		if err != nil {
			observer.close()
			return nil, err
		}
		// Every output has a private stats path so FFmpeg's AVIO buffers never interleave.
		observer.pipes = append(observer.pipes, &generatedPipe{read: read, write: write, parser: parser})
	}
	observer.stopContext = context.AfterFunc(ctx, observer.closePipes)
	return observer, nil
}

func newGeneratedInputObserver(ctx context.Context, plan Plan, report func(GeneratedInputEvidence), cancel func()) (*generatedInputObserver, error) {
	if ctx == nil {
		return nil, ErrInvalidOptions
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	count := max(1, plan.HLS.RenditionCount)
	if count > MaxHLSRenditions {
		return nil, ErrInvalidPlan
	}
	return newGeneratedPipeObserver(ctx, count, cancel, func(index int, onEvidence func(int, GeneratedInputEvidence), onFail func(error)) (generatedPipeParser, error) {
		return newGeneratedInputWriter(plan, index, func(evidence GeneratedInputEvidence) {
			onEvidence(evidence.Rendition, evidence)
			if report != nil {
				report(evidence)
			}
		}, func() { onFail(nil) })
	})
}

// NewGeneratedInputObserver creates a bounded pipe observer for per-rendition video input stats.
func NewGeneratedInputObserver(ctx context.Context, plan Plan, report func(GeneratedInputEvidence), cancel func()) (*GeneratedPipeObserver[GeneratedInputEvidence], error) {
	return newGeneratedInputObserver(ctx, plan, report, cancel)
}

// start releases the parent's write ends after the child inherited them and
// drains each private pipe until actual EOF. A bounded line buffer and one
// snapshot per output keep memory independent of job duration or frame count.
func (observer *GeneratedPipeObserver[T]) start() {
	observer.startOnce.Do(func() {
		var readers sync.WaitGroup
		for _, pipe := range observer.pipes {
			_ = pipe.write.Close()
			readers.Add(1)
			go func(pipe *generatedPipe) {
				defer readers.Done()
				defer pipe.read.Close()
				completed := false
				defer func() {
					_ = recover()
					if !completed {
						// Set the pipe fault before invoking cancellation: external
						// cancellation can itself end this goroutine with Goexit.
						pipe.err = ErrProgress
						_ = pipe.parser.fail(pipe.err)
					}
				}()
				_, pipe.err = io.Copy(pipe.parser, pipe.read)
				if pipe.err == nil {
					pipe.err = pipe.parser.finish()
				} else {
					pipe.err = pipe.parser.fail(pipe.err)
				}
				completed = true
			}(pipe)
		}
		go func() {
			readers.Wait()
			observer.mu.Lock()
			if observer.err == nil {
				for _, pipe := range observer.pipes {
					if pipe.err != nil {
						observer.err = pipe.err
						break
					}
				}
			}
			observer.mu.Unlock()
			close(observer.done)
		}()
	})
}

func (observer *GeneratedPipeObserver[T]) closePipes() {
	for _, pipe := range observer.pipes {
		_ = pipe.write.Close()
		_ = pipe.read.Close()
	}
}

func (observer *GeneratedPipeObserver[T]) close() {
	observer.closeOnce.Do(func() {
		if observer.stopContext != nil {
			observer.stopContext()
		}
		observer.closePipes()
	})
}

// finish follows start. A caller whose child failed to Start must close the
// observer without waiting for readers that were never started.
func (observer *GeneratedPipeObserver[T]) finish() error {
	<-observer.done
	observer.mu.Lock()
	err := observer.err
	observer.mu.Unlock()
	if err != nil {
		return err
	}
	return observer.ctx.Err()
}

// snapshot is progress evidence only. The caller must wait for finish and
// successful process reaping before treating these snapshots as complete.
func (observer *GeneratedPipeObserver[T]) snapshot() [MaxHLSRenditions]T {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	return observer.latest
}

// WriteEnds returns the child-inheritable write ends of each observer pipe.
func (observer *GeneratedPipeObserver[T]) WriteEnds() []*os.File {
	ends := make([]*os.File, len(observer.pipes))
	for i, pipe := range observer.pipes {
		ends[i] = pipe.write
	}
	return ends
}

// Start closes parent write ends and begins draining all observer pipes.
func (observer *GeneratedPipeObserver[T]) Start() { observer.start() }

// ClosePipes closes all pipe descriptors without waiting for background readers.
func (observer *GeneratedPipeObserver[T]) ClosePipes() { observer.closePipes() }

// Close cancels context observation and closes all pipe descriptors.
func (observer *GeneratedPipeObserver[T]) Close() { observer.close() }

// Finish waits for all pipe readers to drain after Start and returns any error.
func (observer *GeneratedPipeObserver[T]) Finish() error { return observer.finish() }

// Snapshot returns the latest bounded per-rendition evidence.
func (observer *GeneratedPipeObserver[T]) Snapshot() [MaxHLSRenditions]T { return observer.snapshot() }
