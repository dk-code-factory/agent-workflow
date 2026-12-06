package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	workflowassets "github.com/dk-code-factory/agent-workflow"
	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/controller"
	"github.com/dk-code-factory/agent-workflow/pkg/development"
	"github.com/dk-code-factory/agent-workflow/pkg/operational"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

var errInputWaiting = errors.New("run suspended awaiting external input")

type values []string

func (v *values) String() string     { return strings.Join(*v, ",") }
func (v *values) Set(s string) error { *v = append(*v, s); return nil }
func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := command(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, errInputWaiting) {
			os.Exit(2)
		}
		if errors.Is(err, context.Canceled) {
			os.Exit(130)
		}
		os.Exit(1)
	}
}
func command(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && (args[0] == "version" || args[0] == "--version") {
		return json.NewEncoder(stdout).Encode(buildinfo.Metadata())
	}
	if len(args) > 0 && (args[0] == "run-plan" || args[0] == "resume-plan") {
		return executeNativePlanCLI(ctx, args[0], args[1:], os.Stdin, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "plan-admission" {
		return planAdmissionCommand(ctx, args[1:], os.Stdin, stdout)
	}
	if len(args) > 0 && args[0] == "agent" {
		return agentCommand(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "plugin" {
		return pluginCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "bridge" {
		return bridgeSetup(ctx, args[1:], stdout, stderr)
	}

	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Fprintln(stdout, "Usage: agent-workflow <agent|plugin|plan-admission|run-plan|resume-plan|run|validate|status|list|logs|attempts|cancel|resume|inputs|answer|interrupt|task-state|controller|mcp|doctor|init|export|cleanup> [flags] [workflow|run-id]\n\nFlags precede positional arguments. Use <command> --help for details.")
		return nil
	}
	verb := args[0]
	switch verb {
	case "task-state", "inputs", "answer", "interrupt", "run", "validate", "status", "list", "logs", "attempts", "cancel", "resume", "controller", "doctor", "init", "export", "cleanup", "mcp", "stop", "worker", "tool-calls", "invocations", "usage", "backup", "restore", "bundle", "cleanup-status":
	default:
		return fmt.Errorf("unknown command %q", verb)
	}
	fs := flag.NewFlagSet(verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	packaged := fs.Bool("packaged", false, "select a skill from --plugin-root")
	pluginRoot := fs.String("plugin-root", "", "immutable package root; positional argument selects its skill")
	dispatchProvenance := fs.Bool("dispatch-provenance", false, "status only: safe retained dispatcher/package identities")
	admittedRun := fs.String("admitted-run", "", "controller recovery bootstrap from an existing admission; fresh launches are disabled")
	workspace := fs.String("workspace", ".", "workspace containing workflows/")
	configPath := fs.String("config", "agents.yml", "role configuration relative to workspace")
	parallel := fs.Int("parallel", 4, "maximum active executions across jobs and runs")
	timeout := fs.Duration("timeout", 30*time.Minute, "client wait/foreground timeout; 0 disables")
	controllerRunTimeout := fs.Duration("controller-run-timeout", 0, "controller command only: override run deadline without changing admitted role configuration; 0 uses configuration")
	detach := fs.Bool("detach", false, "return the durable run handle immediately")
	foreground := fs.Bool("foreground", false, "execute in this process with exclusive workspace ownership")
	retry := fs.Bool("retry-uncertain", false, "acknowledge that failed/interrupted effects may be repeated on resume")
	follow := fs.Bool("follow", false, "follow run events until terminal")
	workerOperation := fs.String("operation", "status", "worker operation: spawn, send, status, messages, interrupt, close, resume, list")
	workerRun := fs.String("run", "", "originating run ID")
	workerID := fs.String("worker", "", "worker ID")
	workerRole := fs.String("role", "", "configured worker role")
	workerParent := fs.String("parent", "", "parent worker ID")
	workerTurns := fs.Int("turns", 0, "worker turn budget (default 32)")
	workerRequest := fs.String("request-id", "", "durable start, resume, or mailbox request ID")
	taskGroup := fs.String("task-group", "", "explicit durable logical task group for a new run")
	workerPrompt := fs.String("message", "", "mailbox message")
	gateID := fs.String("gate", "", "durable external-input gate ID")
	evidenceID := fs.String("evidence-id", "", "pinned evidence identity")
	answerID := fs.String("answer-id", "", "unique answer delivery identity")
	answerFile := fs.String("answer-file", "", "JSON value file; - reads stdin")
	artifact := fs.String("artifact", "", "export the named stdout/stderr artifact as bytes")
	limit := fs.Int("limit", 100, "inspection page size (1–1000)")
	cursor := fs.String("cursor", "", "opaque inspection continuation cursor")
	after := fs.Int64("after", 0, "return events after sequence")
	var inputFlags, secretFlags values
	fs.Var(&inputFlags, "input", "NAME=VALUE (JSON or string), repeatable")
	fs.Var(&secretFlags, "secret-env", "NAME=ENVIRONMENT_VARIABLE, repeatable")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	requestStatus := verb == "status" && *workerRequest != ""
	if *dispatchProvenance && verb != "status" {
		return fmt.Errorf("dispatch-provenance is only valid for status")
	}
	noArg := requestStatus || verb == "list" || verb == "controller" || verb == "doctor" || verb == "init" || verb == "mcp" || verb == "stop" || verb == "worker"
	if (noArg && fs.NArg() != 0) || (!noArg && fs.NArg() != 1) {
		return fmt.Errorf("%s: incorrect argument count; flags must precede arguments", verb)
	}
	if *parallel < 1 || *parallel > 128 {
		return fmt.Errorf("parallel must be between 1 and 128")
	}
	if *timeout < 0 {
		return fmt.Errorf("timeout must not be negative")
	}
	if *controllerRunTimeout < 0 {
		return fmt.Errorf("controller-run-timeout must not be negative")
	}
	if *controllerRunTimeout != 0 && verb != "controller" {
		return fmt.Errorf("--controller-run-timeout is only valid for controller")
	}
	if *taskGroup != "" {
		if verb != "run" {
			return fmt.Errorf("--task-group is only valid for run; resume retains its admitted group")
		}
		if err := workflows.ValidateTaskGroup(*taskGroup); err != nil {
			return err
		}
	}
	if *packaged && *pluginRoot == "" {
		return fmt.Errorf("plugin run requires --plugin-root")
	}
	if *admittedRun != "" && verb != "controller" {
		return fmt.Errorf("admitted-run is only valid for controller recovery bootstrap")
	}
	if (*pluginRoot != "" || *packaged) && (verb != "run" || *foreground || *workerRequest == "") {
		return fmt.Errorf("plugin run requires --request-id and durable controller execution")
	}
	root, err := filepath.Abs(*workspace)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, ".agent-workflow")
	id := fs.Arg(0)
	encode := func(v any) error { enc := json.NewEncoder(stdout); enc.SetIndent("", "  "); return enc.Encode(v) }
	if verb == "worker" {
		client := controller.NewClient(dir)
		method := "GET"
		path := "/runs/" + *workerRun + "/workers"
		var input any
		switch *workerOperation {
		case "spawn":
			method = "POST"
			input = workflows.WorkerSpec{RunID: *workerRun, ParentID: *workerParent, Role: *workerRole, Turns: *workerTurns}
		case "list":
			path += "?limit=" + strconv.Itoa(*limit) + "&cursor=" + url.QueryEscape(*cursor)
		case "status":
			path += "/" + *workerID
		case "messages":
			path += "/" + *workerID + "/messages?limit=" + strconv.Itoa(*limit) + "&cursor=" + url.QueryEscape(*cursor)
		case "send":
			path += "/" + *workerID + "/send"
			method = "POST"
			input = controller.SendRequest{RequestID: *workerRequest, Prompt: *workerPrompt}
		case "interrupt", "close":
			path += "/" + *workerID + "/" + *workerOperation
			method = "POST"
		case "resume":
			if !*retry {
				return fmt.Errorf("worker resume requires --retry-uncertain acknowledgement; the interrupted turn is retained without replay")
			}
			path += "/" + *workerID + "/resume?acknowledge=true"
			method = "POST"
		default:
			return fmt.Errorf("unknown worker operation")
		}
		var out any
		if err := client.Call(ctx, method, path, input, &out); err != nil {
			return err
		}
		return encode(out)
	}
	if verb == "stop" {
		client := controller.NewClient(dir)
		var result any
		if err := client.Call(ctx, "POST", "/shutdown", nil, &result); err != nil {
			return err
		}
		return encode(result)
	}
	if verb == "backup" || verb == "restore" || verb == "bundle" {
		result, err := databaseMaintenance(ctx, dir, verb, id, *configPath)
		if err != nil {
			return err
		}
		return encode(result)
	}
	if verb == "init" {
		return initialize(root, stdout)
	}
	if verb == "task-state" || verb == "inputs" || verb == "status" || verb == "export" || verb == "list" || verb == "logs" || verb == "attempts" || verb == "cleanup" || verb == "tool-calls" || verb == "invocations" || verb == "usage" || verb == "cleanup-status" {
		var store *workflows.SQLiteStore
		var err error
		if verb == "cleanup" {
			store, err = workflows.OpenSQLite(dir)
		} else {
			store, err = workflows.OpenSQLiteInspection(dir)
		}
		if err != nil {
			if verb == "status" && !*dispatchProvenance && len(id) == 32 && strings.Trim(id, "0123456789abcdef") == "" {
				if _, databaseErr := os.Stat(filepath.Join(dir, "state.db")); os.IsNotExist(databaseErr) {
					if b, legacyErr := os.ReadFile(filepath.Join(dir, "runs", id+".json")); legacyErr == nil {
						_, err = stdout.Write(b)
						return err
					}
				}
			}
			return err
		}
		defer store.Close()
		if verb == "status" {
			// Native status needs the current configured pure verifier, just as
			// database maintenance does. This starts no worker or controller.
			if err := configureMaintenanceStore(store, root, *configPath); err != nil {
				return err
			}
		}
		if *dispatchProvenance {
			var p *workflows.DispatchProjection
			if requestStatus {
				p, err = store.DispatchRequest(ctx, *workerRequest)
			} else {
				p, err = store.DispatchRun(ctx, id)
			}
			if err != nil {
				return err
			}
			return encode(p)
		}
		if requestStatus {
			if len(*workerRequest) > 128 {
				return fmt.Errorf("request-id exceeds 128 bytes")
			}
			run, _, err := store.AdmissionRequest(ctx, *workerRequest)
			if err != nil {
				return fmt.Errorf("admission request %q unavailable: %w", *workerRequest, err)
			}
			return encode(run)
		}
		switch verb {
		case "task-state":
			v, err := store.InspectTaskState(ctx, id)
			if err != nil {
				return err
			}
			return encode(v)
		case "inputs":
			v, err := store.Inputs(ctx, id)
			if err != nil {
				return err
			}
			return encode(v)
		case "list":
			v, err := store.ListPage(ctx, *limit, *cursor)
			if err != nil {
				return err
			}
			return encode(v)
		case "logs":
			return writeRunLogs(ctx, store, id, *after, *follow, stdout)
		case "cleanup-status":
			record, err := store.Retention(ctx, id)
			if err != nil {
				return err
			}
			return encode(record)
		case "usage":
			usage, err := store.Usage(ctx, id)
			if err != nil {
				return err
			}
			return encode(usage)
		case "invocations":
			records, err := store.Invocations(ctx, id, true)
			if err != nil {
				return err
			}
			return encode(records)
		case "tool-calls":
			records, err := store.ToolCalls(ctx, id, true)
			if err != nil {
				return err
			}
			return encode(records)
		case "attempts":
			v, err := store.Attempts(ctx, id)
			if err != nil {
				return err
			}
			return encode(v)
		case "cleanup":
			if err := configureMaintenanceStore(store, root, *configPath); err != nil {
				return err
			}
			lock, err := controller.Own(dir)
			if err != nil {
				return err
			}
			defer lock.Close()
			if err = store.Migrate(ctx, lock); err != nil {
				return err
			}
			return (&development.Runtime{Root: root, Store: store}).CleanupOwned(ctx, id, lock)
		default:
			if verb == "export" {
				if *artifact != "" {
					b, err := store.Artifact(ctx, id, *artifact)
					if err != nil {
						return err
					}
					_, err = stdout.Write(b)
					return err
				}
				v, err := store.Artifacts(ctx, id)
				if err != nil {
					return err
				}
				return encode(v)
			}
			run, _, err := store.Load(ctx, id)
			if err == nil {
				owner := run.OriginID
				if owner == "" {
					owner = run.ID
				}
				usage, usageErr := store.Usage(ctx, owner)
				if usageErr != nil {
					return usageErr
				}
				run.Usage = &usage.Summary
				return encode(run)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
				return fmt.Errorf("invalid run id")
			}
			// Legacy records remain inspectable, but never acquire resume semantics.
			b, legacyErr := os.ReadFile(filepath.Join(dir, "runs", id+".json"))
			if legacyErr != nil {
				return err
			}
			_, err = stdout.Write(b)
			return err
		}
	}
	path := *configPath
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	retainedRun := *admittedRun
	if verb == "resume" {
		retainedRun = id
	}
	var cfg clirunner.Config
	if retainedRun != "" {
		// A healthy controller owns retained verification. In particular, a
		// resume must not require an unconfigured inspection Load first.
		if verb != "resume" || controller.NewClient(dir).Call(ctx, "GET", "/health", nil, nil) != nil {
			cfg, err = retainedControllerConfig(ctx, dir, root, path, retainedRun)
		}
	} else {
		cfg, err = clirunner.LoadConfig(path)
	}
	if err != nil && (retainedRun != "" || !os.IsNotExist(err)) {
		return err
	}
	roles, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	executor := &workflows.Executor{CommandExecution: cfg.CommandExecutionPolicy(), WorkspaceDir: root, Agents: &clirunner.Runner{Config: cfg, Workspace: root}, MaxParallel: *parallel, Roles: roles}
	executor.RoleRunner = func(raw json.RawMessage) (workflows.AgentRunner, error) {
		var pinned clirunner.Config
		if err := json.Unmarshal(raw, &pinned); err != nil {
			return nil, err
		}
		return &clirunner.Runner{Config: pinned, Workspace: root}, nil
	}
	if verb == "validate" {
		if _, err = executor.Load(id); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "Valid:", id)
		return nil
	}
	if verb == "doctor" {
		return doctor(ctx, root, cfg, stdout)
	}
	if verb == "controller" {
		store, err := workflows.OpenSQLite(dir)
		if err != nil {
			return err
		}
		defer store.Close()
		executor.Store = store
		executor.Actions = &development.Runtime{Root: root, Store: store, Policy: cfg.Publication}
		executor.ActionFactory = func(raw json.RawMessage) (workflows.ActionRunner, error) {
			var pinned clirunner.Config
			if err := json.Unmarshal(raw, &pinned); err != nil {
				return nil, err
			}
			return &development.Runtime{Root: root, Store: store, Policy: pinned.Publication}, nil
		}
		fmt.Fprintln(stderr, "Controller listening in", dir)
		workers := workerManager(store, root)
		executor.Workers = workers
		binder := toolBinder(store, workers, root)
		executor.BindTools = binder
		workers.BindTools = binder
		logs := &operational.RotatingLog{Path: filepath.Join(dir, "controller.log")}
		defer logs.Close()
		logger := slog.New(slog.NewJSONHandler(logs, nil))
		previous := slog.Default()
		slog.SetDefault(logger)
		defer slog.SetDefault(previous)
		runTimeout := cfg.Controller.Timeout()
		if *controllerRunTimeout > 0 {
			runTimeout = *controllerRunTimeout
		}
		return (&controller.Server{RecoveryOnly: retainedRun != "", Executor: executor, Store: store, Dir: dir, Workers: workers, Operational: cfg.Controller, Logger: logger, MaxQueued: cfg.Controller.MaxQueued, MaxRuns: cfg.Controller.MaxRuns, RunTimeout: runTimeout}).Serve(ctx)
	}
	if verb == "mcp" {
		if err = ensureController(ctx, controller.NewClient(dir), root, path, *parallel, stderr); err != nil {
			return err
		}
		return serveMCP(ctx, dir, stdout, path)
	}
	if verb == "run" && *foreground {
		store, err := workflows.OpenSQLite(dir)
		if err != nil {
			return err
		}
		defer store.Close()
		lock, err := controller.Own(dir)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err = store.Migrate(ctx, lock); err != nil {
			return err
		}
		executor.Ready = func(ctx context.Context) error {
			if _, err := cfg.Controller.Check(dir); err != nil {
				return fmt.Errorf("%w: state filesystem: %v", operational.ErrUnavailable, err)
			}
			if _, err := cfg.Controller.Check(cfg.Controller.TemporaryDirectory()); err != nil {
				return fmt.Errorf("%w: temporary filesystem: %v", operational.ErrUnavailable, err)
			}
			return store.ProbeStorage(ctx)
		}
		executor.Store = store
		executor.Actions = &development.Runtime{Root: root, Store: store, Policy: cfg.Publication}
		executor.ActionFactory = func(raw json.RawMessage) (workflows.ActionRunner, error) {
			var pinned clirunner.Config
			if err := json.Unmarshal(raw, &pinned); err != nil {
				return nil, err
			}
			return &development.Runtime{Root: root, Store: store, Policy: pinned.Publication}, nil
		}
		if err = store.Recover(ctx); err != nil {
			return err
		}
		workers := workerManager(store, root)
		executor.Workers = workers
		if executor.Slots == nil {
			executor.Slots = make(chan struct{}, *parallel)
		}
		executor.Capacity = &workflows.Capacity{Slots: executor.Slots}
		workers.Slots = executor.Slots
		workers.Capacity = executor.Capacity
		binder := toolBinder(store, workers, root)
		executor.BindTools = binder
		workers.BindTools = binder
		executor.BeforeFinalize = func(ctx context.Context, id string) error {
			return errors.Join(workers.StopRun(ctx, id), store.CheckToolEffects(ctx, id), store.ReconcileInvocations(ctx, id), store.CheckInvocationCleanup(ctx, id))
		}
		if err = workers.Init(ctx); err != nil {
			return err
		}
		workerCtx, stopWorkers := context.WithCancel(ctx)
		workersDone := make(chan struct{})
		go func() { defer close(workersDone); workers.Serve(workerCtx) }()
		defer func() { stopWorkers(); <-workersDone }()

		req, err := parseStart(id, inputFlags, secretFlags)
		if err != nil {
			return err
		}
		secrets, err := controller.ResolveSecrets(req.SecretRefs)
		if err != nil {
			return err
		}
		if *timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, *timeout)
			defer cancel()
		}
		run, runErr := executor.Run(ctx, workflows.RunRequest{TaskGroup: *taskGroup, Ref: req.Ref, Inputs: req.Inputs, SecretRefs: req.SecretRefs, Secrets: secrets})
		if run != nil {
			if err = encode(run); err != nil {
				return errors.Join(runErr, err)
			}
		}
		if runErr == nil && run != nil && (run.Status == workflows.RunStatusWaiting || run.Status == workflows.RunStatusInterrupted) {
			return fmt.Errorf("%w: %s", errInputWaiting, run.ID)
		}
		return runErr
	}
	client := controller.NewClient(dir)
	if verb == "run" || verb == "resume" {
		if err = ensureController(ctx, client, root, path, *parallel, stderr, retainedRun); err != nil {
			return err
		}
	}
	if verb == "answer" {
		if *gateID == "" || *evidenceID == "" || *answerID == "" || *answerFile == "" {
			return fmt.Errorf("answer requires --gate, --evidence-id, --answer-id, and --answer-file")
		}
		value, err := readAnswer(ctx, *answerFile, os.Stdin)
		if err != nil {
			return err
		}
		var gate workflows.ExternalInputGate
		if err = client.Call(ctx, "POST", "/runs/"+id+"/inputs/"+url.PathEscape(*gateID)+"/answer", workflows.ExternalInputAnswer{AnswerID: *answerID, EvidenceID: *evidenceID, Value: value}, &gate); err != nil {
			return err
		}
		return encode(gate)
	}
	if verb == "interrupt" {
		var v any
		if err = client.Call(ctx, "POST", "/runs/"+id+"/interrupt", nil, &v); err != nil {
			return err
		}
		return encode(v)
	}
	if verb == "cancel" {
		var v any
		if err = client.Call(ctx, "POST", "/runs/"+id+"/cancel", nil, &v); err != nil {
			return err
		}
		return encode(v)
	}
	if verb == "resume" {
		var v any
		suffix := "?retry_uncertain=" + strconv.FormatBool(*retry) + "&request_id=" + url.QueryEscape(*workerRequest)
		if err = client.Call(ctx, "POST", "/runs/"+id+"/resume"+suffix, nil, &v); err != nil {
			return err
		}
		if *detach {
			return encode(v)
		}
	}
	if verb == "run" {
		req, err := parseStart(id, inputFlags, secretFlags)
		if err != nil {
			return err
		}
		if *pluginRoot != "" {
			packagePath, err := filepath.Abs(*pluginRoot)
			if err != nil {
				return err
			}
			req.Package = &controller.PackageRequest{Root: packagePath, Skill: id}
			req.Ref = ""
		}
		req.RequestID = *workerRequest
		req.TaskGroup = *taskGroup
		var run workflows.Run
		if err = client.Call(ctx, "POST", "/runs", req, &run); err != nil {
			return err
		}
		id = run.ID
		fmt.Fprintln(stderr, "Admitted run", id)
		if *detach {
			return encode(run)
		}
	}
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	previous := ""
	var progressAfter int64
	for {
		var run workflows.Run
		if err = client.Call(ctx, "GET", "/runs/"+id, nil, &run); err != nil {
			return err
		}
		if run.Status != previous {
			fmt.Fprintf(stderr, "%s run %s %s\n", time.Now().UTC().Format(time.RFC3339), id, run.Status)
			previous = run.Status
		}
		var progress []workflows.Event
		if eventErr := client.Call(ctx, "GET", fmt.Sprintf("/runs/%s/events?after=%d", id, progressAfter), nil, &progress); eventErr == nil {
			for _, event := range progress {
				progressAfter = event.Sequence
				if strings.HasPrefix(event.Type, "step.") {
					var attempt workflows.Attempt
					if json.Unmarshal(event.Data, &attempt) == nil {
						fmt.Fprintf(stderr, "%s %s job=%s step=%s attempt=%s\n", event.Time.Format(time.RFC3339Nano), event.Type, attempt.JobID, attempt.StepID, attempt.ID)
					}
				}
			}
		}
		if run.Status != workflows.RunStatusQueued && run.Status != workflows.RunStatusRunning {
			if err = encode(run); err != nil {
				return err
			}
			if run.Status == workflows.RunStatusWaiting || run.Status == workflows.RunStatusInterrupted {
				return fmt.Errorf("%w: %s", errInputWaiting, id)
			}
			if run.Status != workflows.RunStatusSucceeded {
				return fmt.Errorf("run %s: %s", id, run.Error)
			}
			return nil
		}
		if err = pause(ctx, 200*time.Millisecond); err != nil {
			return fmt.Errorf("client stopped waiting; run %s remains admitted: %w", id, err)
		}
	}
}
func parseStart(ref string, inputs, secrets values) (controller.StartRequest, error) {
	req := controller.StartRequest{Ref: ref, Inputs: map[string]any{}, SecretRefs: map[string]string{}}
	for _, a := range inputs {
		k, v, ok := strings.Cut(a, "=")
		if !ok || k == "" {
			return req, fmt.Errorf("input must be NAME=VALUE")
		}
		var x any
		decoder := json.NewDecoder(strings.NewReader(v))
		decoder.UseNumber()
		var extra any
		if err := decoder.Decode(&x); err != nil || decoder.Decode(&extra) != io.EOF {
			x = v
		}
		req.Inputs[k] = x
	}
	for _, a := range secrets {
		k, v, ok := strings.Cut(a, "=")
		if !ok || k == "" || v == "" {
			return req, fmt.Errorf("secret-env must be NAME=ENVIRONMENT_VARIABLE")
		}
		req.SecretRefs[k] = v
	}
	return req, nil
}
func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func retainedControllerConfig(ctx context.Context, dir, root, path, run string) (clirunner.Config, error) {
	var cfg clirunner.Config
	if len(run) != 32 || strings.Trim(run, "0123456789abcdef") != "" {
		return cfg, fmt.Errorf("invalid admitted run id")
	}
	store, err := workflows.OpenSQLiteInspection(dir)
	if err != nil {
		return cfg, err
	}
	defer store.Close()
	_, snapshot, err := store.Load(ctx, run)
	if errors.Is(err, workflows.ErrNativePlanExecutionDisabled) {
		// Bootstrap only the actual configured engine, without starting workers
		// or resolving credentials. Retained Roles become usable only after its
		// complete owned-family verification succeeds. Legacy recovery does not
		// require the current configuration and keeps the original Load path.
		current, configErr := clirunner.LoadConfig(path)
		if configErr != nil {
			return cfg, configErr
		}
		executor := &workflows.Executor{Store: store, WorkspaceDir: root,
			Agents:           &clirunner.Runner{Config: current, Workspace: root},
			CommandExecution: current.CommandExecutionPolicy(),
			Workers:          &workflows.WorkerManager{Store: store},
		}
		if err = executor.ConfigureNativePlanVerification(); err != nil {
			return cfg, err
		}
		_, snapshot, err = store.Load(ctx, run)
	}
	if err != nil {
		return cfg, err
	}
	if len(snapshot.Roles) == 0 {
		return cfg, fmt.Errorf("admitted runtime settings unavailable")
	}
	err = json.Unmarshal(snapshot.Roles, &cfg)
	return cfg, err
}

type controllerHealth struct {
	RolesHash string `json:"roles_hash"`
	Parallel  int    `json:"parallel"`
}

func checkControllerConfiguration(health controllerHealth, path string, parallel int, retained ...string) error {
	// Retained runs restore their own roles and may use a different current config.
	if len(retained) > 0 && retained[0] != "" {
		return nil
	}
	cfg, err := clirunner.LoadConfig(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(raw)
	if health.RolesHash != hex.EncodeToString(hash[:]) || health.Parallel != parallel {
		return fmt.Errorf("running controller has different roles or parallel limit; stop it before changing controller configuration")
	}
	return nil
}

func waitForController(ctx context.Context, c *controller.Client, path string, parallel int, retained ...string) error {
	for i := 0; i < 50; i++ {
		var health controllerHealth
		if c.Call(ctx, "GET", "/health", nil, &health) == nil {
			return checkControllerConfiguration(health, path, parallel, retained...)
		}
		if err := pause(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("controller did not start; inspect %s", filepath.Join(c.Dir, "controller.log"))
}

func ensureController(ctx context.Context, c *controller.Client, root, path string, parallel int, stderr io.Writer, retained ...string) error {
	var health controllerHealth
	if c.Call(ctx, "GET", "/health", nil, &health) == nil {
		return checkControllerConfiguration(health, path, parallel, retained...)
	}
	dir := filepath.Join(root, ".agent-workflow")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(dir, "controller.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"controller", "--workspace", root, "--config", path, "--parallel", fmt.Sprint(parallel)}
	if len(retained) > 0 && retained[0] != "" {
		args = append(args, "--admitted-run", retained[0])
	}
	cmd := exec.Command(executable, args...)
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.Stdin = nil
	detachController(cmd)
	if err = cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	fmt.Fprintln(stderr, "Starting workspace controller")
	return waitForController(ctx, c, path, parallel, retained...)
}
func initialize(root string, out io.Writer) error {
	if err := os.MkdirAll(filepath.Join(root, "workflows"), 0755); err != nil {
		return err
	}
	config, err := workflowassets.Examples.ReadFile("agents.yml")
	if err != nil {
		return err
	}
	path := filepath.Join(root, "agents.yml")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = file.Write(config); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	entries, err := workflowassets.Examples.ReadDir("workflows")
	if err != nil {
		return err
	}
	created, preserved := 0, 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := workflowassets.Examples.ReadFile("workflows/" + entry.Name())
		if err != nil {
			return err
		}
		file, err := os.OpenFile(filepath.Join(root, "workflows", entry.Name()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if os.IsExist(err) {
			preserved++
			continue
		}
		if err != nil {
			return err
		}
		if _, err = file.Write(data); err != nil {
			_ = file.Close()
			return err
		}
		if err = file.Close(); err != nil {
			return err
		}
		created++
	}
	definitions, err := workflowassets.Examples.ReadDir("workflows/agents")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Join(root, "workflows", "agents"), 0700); err != nil {
		return err
	}
	for _, entry := range definitions {
		data, err := workflowassets.Examples.ReadFile("workflows/agents/" + entry.Name())
		if err != nil {
			return err
		}
		file, err := os.OpenFile(filepath.Join(root, "workflows", "agents", entry.Name()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		_, writeErr := file.Write(data)
		if err = errors.Join(writeErr, file.Close()); err != nil {
			return err
		}
	}

	return json.NewEncoder(out).Encode(map[string]any{"workspace": root, "config_created": true, "workflows_created": created, "workflows_preserved": preserved})
}
