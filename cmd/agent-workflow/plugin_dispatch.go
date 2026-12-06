package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dk-code-factory/agent-workflow/pkg/controller"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func pluginDispatch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("plugin dispatch", flag.ContinueOnError)
	f.SetOutput(stderr)
	root := f.String("plugin-root", "", "immutable installed package")
	workspace := f.String("workspace", "", "target repository")
	requestID := f.String("request-id", "", "original durable consumer request ID")
	requestFile := f.String("request-file", "", "consumer request JSON file (at most 1 MiB)")
	callerEnd := f.String("caller-end-monotonic-ns", "", "invoker-owned absolute Linux CLOCK_MONOTONIC end; no new allowance")
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if f.NArg() != 1 || *root == "" || *workspace == "" || *requestID == "" || *requestFile == "" {
		return fmt.Errorf("plugin dispatch requires plugin-root, workspace, request-id, request-file and one SKILL")
	}
	if *callerEnd != "" {
		owned, cancel, err := plugins.WithDispatcherCallerEnd(ctx, *callerEnd)
		if err != nil {
			return err
		}
		defer cancel()
		ctx = owned
	}
	var err error
	*root, err = filepath.Abs(*root)
	if err != nil {
		return err
	}
	*root, err = filepath.EvalSymlinks(*root)
	if err != nil {
		return err
	}
	*workspace, err = filepath.Abs(*workspace)
	if err != nil {
		return err
	}
	*workspace, err = filepath.EvalSymlinks(*workspace)
	if err != nil {
		return err
	}
	request, err := plugins.ReadDispatcherRequest(*requestFile)
	if err != nil {
		return err
	}
	dir := filepath.Join(*workspace, ".agent-workflow")
	inspect := func(ctx context.Context, id string, byRequest bool) (*workflows.DispatchProjection, error) {
		if _, err := os.Stat(filepath.Join(dir, "state.db")); err != nil {
			if os.IsNotExist(err) {
				return nil, sql.ErrNoRows
			}
			return nil, err
		}
		store, err := workflows.OpenSQLiteInspection(dir)
		if err != nil {
			return nil, err
		}
		defer store.Close()
		if byRequest {
			return store.DispatchRequest(ctx, id)
		}
		return store.DispatchRun(ctx, id)
	}
	ops := controller.DispatcherSessionOperations(dir, *workspace, func(ctx context.Context) error {
		return ensureController(ctx, controller.NewClient(dir), *workspace, filepath.Join(*workspace, "agents.yml"), 4, stderr)
	})
	ops.Lookup = func(ctx context.Context, id string) (*workflows.DispatchProjection, error) {
		return inspect(ctx, id, true)
	}
	ops.Inspect = func(ctx context.Context, id string) (*workflows.DispatchProjection, error) {
		return inspect(ctx, id, false)
	}
	ops.Start = func(ctx context.Context, intent plugins.DispatchIntent) (*workflows.DispatchProjection, error) {
		client := controller.NewClient(dir)
		if err := ensureController(ctx, client, *workspace, filepath.Join(*workspace, "agents.yml"), 4, stderr); err != nil {
			return nil, err
		}
		var run workflows.Run
		if err := client.CallDispatcher(ctx, "POST", "/runs", controller.StartRequest{Dispatcher: &intent}, &run, intent.Scope); err != nil {
			return nil, err
		}
		return inspect(ctx, intent.Scope.RequestID, true)
	}

	result, err := plugins.Dispatch(ctx, os.Getenv("AGENT_WORKFLOW_DISPATCH_PYTHON"), *root, *workspace, *requestID, f.Arg(0), request, stderr, ops)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(result))
	return err
}
