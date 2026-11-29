package controller

import (
	"fmt"
	"path/filepath"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// prepareDispatcher independently captures sources at the controller boundary.
// P4 must call this before admission; no HTTP/CLI route invokes it in P3.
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
