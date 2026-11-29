package controller

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func (s *Server) validateDispatcherAdmissions(ctx context.Context) error {
	runs, err := s.Store.List(ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		_, snap, err := s.Store.Load(ctx, run.ID)
		if err != nil {
			return err
		}
		_, sealed := snap.Hashes[workflows.DispatchSnapshotHashKey]
		if sealed || snap.Package != nil && snap.Package.Dispatch != nil {
			p, err := s.Store.DispatchRun(ctx, run.ID)
			if err != nil {
				return err
			}
			if s.Executor == nil || p.Provenance.WorkspaceDigest != (plugins.DispatchScope{Workspace: filepath.Clean(s.Executor.WorkspaceDir)}).Provenance().WorkspaceDigest {
				return fmt.Errorf("retained dispatcher workspace differs")
			}
		}
	}
	return nil
}

// prepareDispatcher independently captures sources at the controller boundary.
// The typed HTTP admission calls it before request lookup or preparation.
func (s *Server) prepareDispatcher(intent plugins.DispatchIntent) (*workflows.PackageSource, error) {
	if s.Executor == nil || filepath.Clean(s.Executor.WorkspaceDir) != intent.Scope.Workspace {
		return nil, fmt.Errorf("dispatcher workspace differs from controller workspace")
	}
	source, err := plugins.CaptureDispatchAdmission(intent)
	if err != nil {
		return nil, err
	}
	if source.Binding.EngineVersion != buildinfo.Version {
		return nil, fmt.Errorf("dispatcher package requires a different exact engine")
	}
	return source, nil
}
