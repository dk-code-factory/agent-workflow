package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/controller"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Explicit bound execution has its own narrow envelope. It does not fall back
// to ordinary config/source loading when the expected capture does not match.
func executeNativePlanCLI(ctx context.Context, verb string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	seen := map[string]bool{}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		name := strings.SplitN(strings.TrimLeft(arg, "-"), "=", 2)[0]
		if seen[name] {
			return fmt.Errorf("invalid_native_plan_execution_request")
		}
		seen[name] = true
	}
	flags := flag.NewFlagSet(verb, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	requestPath := flags.String("request", "", "explicit captured request file, or - for stdin")
	expected := flags.String("identity", "", "expected structural plan identity")
	state := flags.String("state", "", "explicit durable state directory")
	retry := flags.Bool("retry-uncertain", false, "acknowledge uncertain prior effects")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err := fmt.Fprintln(stdout, "Usage: agent-workflow run-plan --request FILE|- --identity SHA256 --state DIR\n       agent-workflow resume-plan --identity SHA256 --state DIR [--retry-uncertain] RUN_ID")
			return err
		}
		return fmt.Errorf("invalid_native_plan_execution_request")
	}
	if (verb != "run-plan" && verb != "resume-plan") || *state == "" || len(*expected) != 64 || strings.Trim(*expected, "0123456789abcdef") != "" || verb == "resume-plan" && (len(flags.Arg(0)) != 32 || strings.Trim(flags.Arg(0), "0123456789abcdef") != "") || verb == "run-plan" && (flags.NArg() != 0 || *requestPath == "" || *retry) || verb == "resume-plan" && (flags.NArg() != 1 || *requestPath != "") {
		return fmt.Errorf("invalid_native_plan_execution_request")
	}
	var bound *workflows.NativePlanExecution
	var runner *clirunner.Runner
	var err error
	if verb == "run-plan" {
		request, code := openPlanAdmissionRequest(ctx, *requestPath, stdin)
		if code != "" {
			return fmt.Errorf("invalid_native_plan_execution_request")
		}
		bound, err = clirunner.BindNativePlan(ctx, request, *expected)
		if err != nil {
			return err
		}
		runner, err = clirunner.NativePlanRunner(ctx, bound)
		if err != nil {
			return err
		}
		// Refuse unsupported execution envelopes and compact materialization
		// before opening state or recovering workers. Run repeats these checks
		// with its actual root identity before pinning or admission.
		controls, _, _, controlErr := runner.NativePlanControls(ctx, bound.Capture, bound.Engine)
		if controlErr != nil {
			return controlErr
		}
		if _, err = bound.Capture.PrepareSnapshotVerification(ctx, bound.Entry, strings.Repeat("0", 32), true, controls); err != nil {
			return err
		}
	}
	store, err := workflows.OpenSQLite(*state)
	if err != nil {
		return err
	}
	defer store.Close()
	if verb == "resume-plan" {
		bound, err = store.ReadNativePlanExecution(ctx, flags.Arg(0), *expected)
		if err != nil {
			return err
		}
		runner, err = clirunner.NativePlanRunner(ctx, bound)
		if err != nil {
			return err
		}
	}
	parallel, err := bound.Capture.ExecutionCapacity()
	if err != nil {
		return err
	}
	lock, err := controller.Own(*state)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = store.Migrate(ctx, lock); err != nil {
		return err
	}
	workers := workerManager(store, runner.Workspace)
	slots := make(chan struct{}, parallel)
	capacity := &workflows.Capacity{Slots: slots}
	workers.Slots, workers.Capacity = slots, capacity
	executor := &workflows.Executor{WorkspaceDir: runner.Workspace, Store: store, Agents: runner, Workers: workers, Slots: slots, Capacity: capacity, MaxParallel: parallel, CommandExecution: runner.Config.CommandExecutionPolicy()}
	binder := toolBinder(store, workers, runner.Workspace)
	executor.BindTools, workers.BindTools = binder, binder
	executor.BeforeFinalize = func(ctx context.Context, id string) error {
		return errors.Join(workers.StopRun(ctx, id), store.CheckToolEffects(ctx, id), store.ReconcileInvocations(ctx, id), store.CheckInvocationCleanup(ctx, id))
	}
	if err = executor.ConfigureNativePlanVerification(); err != nil {
		return err
	}
	if verb == "resume-plan" {
		if err = executor.VerifyNativePlan(ctx, flags.Arg(0)); err != nil {
			return err
		}
	}
	if err = store.Recover(ctx); err != nil {
		return err
	}
	if err = workers.Init(ctx); err != nil {
		return err
	}
	workerCtx, cancel := context.WithCancel(ctx)
	joined := make(chan struct{})
	go func() { defer close(joined); workers.Serve(workerCtx) }()
	defer func() { cancel(); <-joined }()
	selection := bound.Capture.Record().Selection
	var refs map[string]string
	var requestID string
	if selection.Envelope != nil {
		refs = selection.Envelope.SecretRefs
		requestID = selection.Envelope.RequestID
	}
	secrets, err := controller.ResolveSecrets(refs)
	if err != nil {
		return err
	}
	var run *workflows.Run
	if verb == "resume-plan" {
		run, err = executor.Resume(ctx, flags.Arg(0), secrets, *retry)
	} else {
		run, err = executor.Run(ctx, workflows.RunRequest{Ref: bound.Entry, Inputs: selection.Inputs, RequestID: requestID, SecretRefs: refs, Secrets: secrets, NativePlan: bound})
	}
	if run != nil {
		if encodeErr := json.NewEncoder(stdout).Encode(run); encodeErr != nil {
			return errors.Join(err, encodeErr)
		}
	}
	return err
}
