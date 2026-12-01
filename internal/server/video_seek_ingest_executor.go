package server

import (
	"context"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/tasks"
)

type videoSeekIngestExecutor struct{ server *Server }

func (e videoSeekIngestExecutor) Available() bool {
	s := e.server
	return s != nil && s.cfg.FastLibraryIngest && (s.cfg.FFmpegPath != "" || s.cfg.FFprobePath != "") && s.library != nil && s.library.Available()
}

func (e videoSeekIngestExecutor) Execute(ctx context.Context, work tasks.Work, report func(tasks.Progress) error) error {
	if !e.Available() || work.TaskKey != library.TaskVideoSeekIngestKey || report == nil {
		return tasks.ErrUnavailable
	}
	work = work.WithContext(ctx)
	var processed, updated int64
	if e.server.cfg.FFmpegPath != "" {
		if err := e.server.library.BuildIngestedVideoSeekIndexes(ctx, work.ChildID, work.LibraryID, e.server.cfg.FFmpegPath, work.Fence,
			func(p library.ProviderProgress) error {
				processed, updated = p.Processed, p.Updated
				return report(tasks.Progress{Processed: processed, Updated: updated})
			}); err != nil {
			return err
		}
	}
	if e.server.cfg.FFprobePath != "" {
		if err := e.server.library.BuildIngestedAudioTiming(ctx, work.ChildID, work.LibraryID, e.server.cfg.FFprobePath, work.Fence,
			func(p library.ProviderProgress) error {
				return report(tasks.Progress{Processed: processed + p.Processed, Updated: updated + p.Updated})
			}); err != nil {
			return err
		}
	}
	return nil
}
