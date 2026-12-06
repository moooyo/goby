package diagnostics

import (
	"bufio"
	"context"
	"errors"
	"io"

	"github.com/moooyo/goby/internal/pinnedfs"
)

// Snapshot is a descriptor pinned to a registered file with a fixed byte limit.
// Close releases a reader slot. A store shutdown also closes its snapshots.
type Snapshot struct {
	*pinnedfs.Snapshot
}

// Lines returns a bounded page, scanning at most MaxReadBytes and retaining at
// most 500 records in memory. Cancellation is checked between individual lines.
func (s *Store) Lines(ctx context.Context, name string, options LinesOptions) (LinesPage, error) {
	page := LinesPage{Items: []string{}, StartIndex: options.StartIndex, NextIndex: options.StartIndex}
	if options.StartIndex < 0 || options.Limit < 1 || options.Limit > 500 {
		return page, ErrInvalid
	}
	snapshot, err := s.Snapshot(ctx, name)
	if err != nil {
		return page, err
	}
	defer snapshot.Close()
	page.SnapshotSize = snapshot.Size()
	if page.SnapshotSize > MaxReadBytes {
		return LinesPage{}, ErrUnavailable
	}
	reader := bufio.NewReaderSize(snapshot, MaxRecordBytes+1)
	for {
		if err := ctx.Err(); err != nil {
			return LinesPage{}, err
		}
		line, readErr := reader.ReadSlice('\n')
		if len(line) != 0 {
			if len(line) > MaxRecordBytes || line[len(line)-1] != '\n' {
				s.markDegraded()
				return LinesPage{}, ErrUnavailable
			}
			index := page.TotalRecordCount
			page.TotalRecordCount++
			if index >= options.StartIndex && len(page.Items) < options.Limit {
				page.Items = append(page.Items, string(line[:len(line)-1]))
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return LinesPage{}, ctx.Err()
			}
			s.markDegraded()
			return LinesPage{}, ErrUnavailable
		}
	}
	page.NextIndex = options.StartIndex + len(page.Items)
	if err := snapshot.Close(); err != nil {
		return LinesPage{}, err
	}
	return page, nil
}
