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
	var workspace string
	if s.Executor != nil {
		workspace = plugins.DispatchScope{Workspace: filepath.Clean(s.Executor.WorkspaceDir)}.Provenance().WorkspaceDigest
	}
	return s.Store.CheckDispatcherAdmissionRecovery(ctx, workspace)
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
