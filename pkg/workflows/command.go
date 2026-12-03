package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

type commandEnvKey struct{}
type commandInputKey struct{}

const MaxCommandOutput = 16 << 20

type cappedOutput struct {
	// A named buffer keeps io.Copy from bypassing Write through ReadFrom.
	buffer   bytes.Buffer
	overflow bool
}

func (b *cappedOutput) String() string { return b.buffer.String() }

func (b *cappedOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := MaxCommandOutput - b.buffer.Len()
	if len(p) > remaining {
		p = p[:remaining]
		b.overflow = true
	}
	_, _ = b.buffer.Write(p)
	return n, nil
}

func (e *Executor) executeCommand(ctx context.Context, step Step, ec expressionContext, slots chan struct{}) (map[string]any, error) {
	env, err := renderCommandEnv(step.Env, ec)
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, commandEnvKey{}, env)
	if ec.Hook && step.Run != "" {
		scriptContext := ec
		scriptContext.NoShellEvent = true
		for _, match := range expressionPattern.FindAllStringSubmatch(step.Run, -1) {
			value, err := renderString(match[0], scriptContext)
			if err != nil {
				return nil, err
			}
			_, object := value.(map[string]any)
			_, array := value.([]any)
			if object || array {
				return nil, fmt.Errorf("script hooks receive event JSON on stdin; event interpolation into shell scripts is unsupported")
			}
		}
	}
	argv := make([]string, 0, len(step.Argv))
	for _, a := range step.Argv {
		v, err := renderString(a, ec)
		if err != nil {
			return nil, err
		}
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("argv values must render to strings")
		}
		argv = append(argv, s)
	}
	if step.Run != "" {
		v, err := renderString(step.Run, ec)
		if err != nil {
			return nil, err
		}
		script, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("run must render to a string")
		}
		shell := step.Shell
		if shell == "" && ctx.Value(jobContainerKey{}) != nil {
			shell = "sh"
		}
		argv = []string{shell, "-c", script}
	}
	if !isDockerStep(step) && (len(argv) == 0 || argv[0] == "") {
		return nil, fmt.Errorf("command requires executable")
	}
	if step.Timeout != "" {
		d, err := time.ParseDuration(step.Timeout)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("command timeout must be a positive duration")
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	if step.WorkingDirectory != "" {
		v, err := renderString(step.WorkingDirectory, ec)
		if err != nil {
			return nil, err
		}
		var ok bool
		step.WorkingDirectory, ok = v.(string)
		if !ok {
			return nil, fmt.Errorf("working-directory must render to a string")
		}
	}
	input, err := renderValue(step.With["input"], ec)
	if err != nil {
		return nil, err
	}
	if ec.Hook {
		input = ec.Event
	}
	var inputJSON []byte
	if input != nil {
		inputJSON, err = json.Marshal(input)
		if err != nil {
			return nil, err
		}
		inputJSON = append(inputJSON, '\n')
	}
	if e.Boundary != nil {
		dir := step.WorkingDirectory
		if dir == "" {
			dir = e.WorkspaceDir
		} else if !filepath.IsAbs(dir) {
			dir = filepath.Join(e.WorkspaceDir, dir)
		}
		out, err := e.Boundary.RunCommand(ctx, CommandRequest{RunID: ec.RunID, JobID: ec.JobID, StepID: step.ID, Uses: step.Uses, Iteration: ec.IterationNumber, Argv: argv, Environment: env, Directory: dir, Input: inputJSON})
		if err != nil {
			return out, err
		}
		return validateCommandOutput(out, step, ec)
	}
	if isDockerStep(step) || ctx.Value(jobContainerKey{}) != nil {
		ctx = context.WithValue(ctx, commandInputKey{}, inputJSON)
		out, err := e.executeContainerCommand(ctx, step, argv, slots)
		if err != nil {
			return out, err
		}
		return validateCommandOutput(out, step, ec)
	}
	queued := time.Now()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-slots }()
	queueTime := time.Since(queued).Milliseconds()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if inputJSON != nil {
		cmd.Stdin = bytes.NewReader(inputJSON)
	}
	if len(env) > 0 && e.CommandExecution.Mode != "container" {
		cmd.Env = append(os.Environ(), env...)
	}

	dir := step.WorkingDirectory
	if dir == "" {
		dir = e.WorkspaceDir
	} else if !filepath.IsAbs(dir) {
		dir = filepath.Join(e.WorkspaceDir, dir)
	}
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	var cleanup func()
	var superviseErr error
	if e.CommandExecution.Mode == "container" {
		binding, ok := runtimeexec.BindingFrom(ctx)
		if !ok {
			return nil, fmt.Errorf("container commands require durable invocation ownership")
		}
		state := filepath.Join(binding.Dir, "providers", "commands", binding.RunID, binding.LogicalID)
		if err := os.MkdirAll(filepath.Join(state, "home"), 0700); err != nil {
			return nil, err
		}
		cleanup, superviseErr = runtimeexec.PrepareContainer(ctx, cmd, e.CommandExecution, runtimeexec.ContainerOptions{Workspace: dir, State: state, Root: e.WorkspaceDir, Environment: env})
	} else {
		cleanup, superviseErr = runtimeexec.SupervisePolicy(ctx, cmd, e.CommandExecution)
	}
	if superviseErr != nil {
		return nil, superviseErr
	}
	defer cleanup()
	var stdout, stderr cappedOutput
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if ec.Ordered {
		if err := e.iterationEvidence(ctx, RunRequest{runID: ec.RunID, Metadata: ec.Metadata}); err != nil {
			return nil, err
		}
	}
	err = cmd.Run()
	code := -1
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	out := map[string]any{"stdout": stdout.String(), "stderr": stderr.String(), "exit_code": code, "queue_time_ms": queueTime}
	if code == 125 || code < 0 && cmd.ProcessState != nil {
		return out, fmt.Errorf("%w: %v", process.ErrCleanup, err)
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if stdout.overflow || stderr.overflow {
		return out, fmt.Errorf("command output exceeds 16 MiB")
	}
	if err != nil {
		return out, fmt.Errorf("command failed: %w", err)
	}
	return validateCommandOutput(out, step, ec)
}

func validateCommandOutput(out map[string]any, step Step, ec expressionContext) (map[string]any, error) {
	output, err := renderValue(step.With["output"], ec)
	if err != nil {
		return out, err
	}
	contract, err := parseRuntimeAgentOutputContract(output)
	if err != nil {
		return out, err
	}
	if contract != nil {
		validated := ValidateAgentStructuredOutput(out["stdout"].(string), contract)
		if !validated.Valid {
			return out, structuredOutputFailure(fmt.Sprintf("invalid command structured output: %s", validated.Error))
		}
		out["structured"] = validated.Structured
	}
	return out, nil
}
