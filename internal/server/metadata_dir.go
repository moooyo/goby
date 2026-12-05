package server

import (
	"context"
	"errors"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/library"
)

// MetadataDirState separates the requested restart metadata directory from the
// detached metadata directory captured when this server process started.
type MetadataDirState struct {
	Desired         string
	Active          *string
	RestartRequired bool
}

func (s *Server) ManagedMetadataDirState(desired string) MetadataDirState {
	state := MetadataDirState{Desired: desired}
	if s.activeMetadataDirKnown || s.activeMetadataDir != "" {
		active := s.activeMetadataDir
		state.Active = &active
		state.RestartRequired = desired != active
	}
	return state
}

// validateStartupMetadataDir validates the startup-selected detached metadata
// directory against deployment roots and the desired transcoding cache without
// creating any directory on disk.
func validateStartupMetadataDir(ctx context.Context, cfg config.Config, selected, desiredTranscodeTempPath string) error {
	if selected == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	roots := cfg.MetadataDirExclusions()
	if desiredTranscodeTempPath != "" {
		roots = append(roots, desiredTranscodeTempPath)
	}
	if err := config.ValidateMetadataDir(selected, roots); err != nil {
		return err
	}
	selectedResolved, err := transcodingReservedRoot(selected)
	if err != nil {
		return err
	}
	selectedRoot, err := transcodingExistingRootFor(selectedResolved)
	if err != nil {
		return err
	}
	resolvedRoots := make([]string, 0, len(roots))
	for _, root := range roots {
		resolved, err := transcodingReservedRoot(root)
		if err != nil {
			return err
		}
		if err := config.ValidateMetadataDir(selected, []string{resolved}); err != nil {
			return err
		}
		reservedRoot, err := transcodingExistingRootFor(resolved)
		if err != nil {
			return err
		}
		overlap, err := transcodingExistingRootsOverlap(selectedRoot, reservedRoot)
		if err != nil {
			return err
		}
		if overlap {
			return errors.New("detached metadata directory must use a dedicated directory separate from other deployment roots")
		}
		resolvedRoots = append(resolvedRoots, resolved)
	}
	return library.CheckTranscodingTempPathMountIsolation(ctx, selectedResolved, resolvedRoots)
}
