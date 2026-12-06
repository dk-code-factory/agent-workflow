package plugins

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

// Developer Python is trusted, not sandboxed. Only the bootstrap-verified engine
// exposes the captured loader through its closed typed dispatcher interface.
//
//go:embed dispatcher_runner.py
var dispatcherRunner string

const dispatcherFrameLimit = 1 << 20

// dispatcherCall is transport only; the later engine bridge must independently
// decode each operation's typed payload and verify package/provenance identities.
type dispatcherCall struct {
	Version   int             `json:"version"`
	Operation string          `json:"operation"`
	Payload   json.RawMessage `json:"payload"`
}

type dispatcherFrame struct {
	Kind   string          `json:"kind"`
	Call   *dispatcherCall `json:"call,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

func decodeDispatcherJSON(data []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(out); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("dispatcher JSON must contain exactly one value")
	}
	return nil
}

// dispatcherPayload retains only manifest-selected captured bytes. The expected
// manifest is supplied by the generated package record, never by host Python.
func (p *CapturedPackage) dispatcherPayload(skill string, expected HostDispatcherManifest, request json.RawMessage, scopes ...DispatchScope) ([]byte, error) {
	return p.dispatcherPayloadWithDeadline(skill, expected, request, nil, scopes...)
}

func (p *CapturedPackage) dispatcherPayloadWithDeadline(skill string, expected HostDispatcherManifest, request json.RawMessage, deadline *dispatcherCallerDeadline, scopes ...DispatchScope) ([]byte, error) {
	manifest, err := p.DispatcherManifest(skill)
	if err != nil {
		return nil, err
	}
	if manifest == nil || manifest.Digest() != expected.Digest() {
		return nil, fmt.Errorf("host dispatcher manifest mismatch for %s", skill)
	}
	if len(request) > dispatcherFrameLimit || !json.Valid(request) {
		return nil, fmt.Errorf("dispatcher request must be valid JSON no larger than 1 MiB")
	}
	files := map[string][]byte{}
	for _, entry := range manifest.Entries {
		if entry.Kind == "file" {
			files[entry.Path], err = p.ReadFile(entry.Path)
			if err != nil {
				return nil, err
			}
		}
	}
	var scope *DispatchScope
	if len(scopes) == 1 {
		scope = &scopes[0]
	}
	return json.Marshal(struct {
		Scope          *DispatchScope            `json:"scope,omitempty"`
		CallerDeadline *dispatcherCallerDeadline `json:"caller_deadline,omitempty"`
		Manifest       *HostDispatcherManifest   `json:"manifest"`
		Files          map[string][]byte         `json:"files"`
		PackageDigest  string                    `json:"package_digest"`
		HostDigest     string                    `json:"host_digest"`
		Request        json.RawMessage           `json:"request"`
	}{scope, deadline, manifest, files, p.Digest(), manifest.Digest(), request})
}

// runDispatcher starts an explicitly selected trusted interpreter. Neither the
// installation nor target directory is an import path. Handler is an internal
// seam for the closed, typed engine bridge; nil rejects every engine operation.
func (p *CapturedPackage) runDispatcher(ctx context.Context, python, skill string, expected HostDispatcherManifest, request json.RawMessage, stderr io.Writer, handler func(context.Context, dispatcherCall) (json.RawMessage, error), scopes ...DispatchScope) (result json.RawMessage, err error) {
	deadline, err := dispatcherDeadline(ctx, scopes)
	if err != nil {
		return nil, err
	}
	payload, err := p.dispatcherPayloadWithDeadline(skill, expected, request, deadline, scopes...)
	if err != nil {
		return nil, err
	}
	owned, cancel := context.WithCancel(ctx)
	defer cancel()
	// Bound the read by the actual JSON envelope, including escaped paths and
	// request strings, per-file base64 padding and all manifest metadata.
	cmd := exec.CommandContext(owned, python, "-I", "-S", "-B", "-c", dispatcherRunner, strconv.Itoa(len(payload)))
	cmd.Stderr = stderr
	// Reuse the existing guardian: ordinary developer staging can spawn children
	// that inherit protocol/diagnostic pipes. It terminates the owned group on
	// cancellation and leader exit, and reaps adopted descendants on Linux.
	cleanup, err := process.Supervise(cmd)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	cmd.WaitDelay = 3 * time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err = owned.Err(); err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	waited := false
	wait := func() error {
		waited = true
		waitErr := cmd.Wait()
		if waitErr != nil && (cmd.ProcessState == nil || cmd.ProcessState.ExitCode() == 125 || cmd.ProcessState.ExitCode() < 0 || errors.Is(waitErr, exec.ErrWaitDelay)) {
			return fmt.Errorf("%w: %v", process.ErrCleanup, waitErr)
		}
		return waitErr
	}
	defer func() {
		// Cancel the owned lifetime before waiting, including malformed frames.
		// Killing the guardian directly would strand its still-owned descendants.
		cancel()
		in.Close()
		out.Close()
		if !waited {
			err = errors.Join(err, wait())
		}
	}()
	if _, err = in.Write(append(payload, '\n')); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 4096), dispatcherFrameLimit+1)
	completed := false
	for scanner.Scan() {
		if len(scanner.Bytes()) > dispatcherFrameLimit || completed {
			return nil, fmt.Errorf("dispatcher frame exceeds limit or follows completion")
		}
		var frame dispatcherFrame
		if err = decodeDispatcherJSON(scanner.Bytes(), &frame); err != nil {
			return nil, err
		}
		if frame.Kind == "result" && frame.Call == nil && len(frame.Result) > 0 {
			result, completed = bytes.Clone(frame.Result), true
			in.Close()
			continue
		}
		if frame.Kind != "call" || frame.Call == nil || len(frame.Result) > 0 || frame.Call.Version != 1 || len(frame.Call.Payload) == 0 {
			return nil, fmt.Errorf("invalid dispatcher protocol frame")
		}
		switch frame.Call.Operation {
		case "inspect_identity_capture_pure_v1", "inspect_identity_capture", "lookup_identity_capture", "start_identity_capture", "read_identity_capture_result", "inspect_component_controls_v1", "inspect_entry_plan_pure_v1", "inspect_workflow_reuse_v1", "inspect_workflow_pure_v1", "inspect_workflow", "lookup_workflow", "start_workflow", "workflow_status", "wait_workflow_status", "read_workflow_gates", "read_workflow_result", "package_identity", "lookup_request", "start", "inspect_run", "inspect_plan_reuse_v1", "inspect_plan_pure_v1", "inspect_plan", "lookup_session", "start_session", "session_result", "read_gates":
		default:
			return nil, fmt.Errorf("unsupported dispatcher operation %q", frame.Call.Operation)
		}
		var value json.RawMessage
		var callErr error
		if handler == nil {
			callErr = errors.New("dispatcher engine bridge unavailable")
		} else {
			value, callErr = handler(owned, *frame.Call)
		}
		if err = owned.Err(); err != nil {
			// Never resume Python with a result after an authenticated budget
			// ended during its read. The independent result endpoint remains
			// observable; the supervised continuation must stop and reap now.
			return nil, err
		}
		response := struct {
			Result json.RawMessage `json:"result,omitempty"`
			Error  string          `json:"error,omitempty"`
		}{Result: value}
		if callErr != nil {
			response.Result, response.Error = nil, callErr.Error()
		} else if len(value) == 0 {
			response.Result = json.RawMessage("null")
		}
		encoded, encodeErr := json.Marshal(response)
		if encodeErr != nil || len(encoded) > dispatcherFrameLimit {
			return nil, fmt.Errorf("invalid or oversized dispatcher engine response")
		}
		if _, err = in.Write(append(encoded, '\n')); err != nil {
			return nil, err
		}
	}
	if err = scanner.Err(); err != nil {
		return nil, err
	}
	err = wait()
	if err != nil {
		return nil, fmt.Errorf("host dispatcher: %w", err)
	}
	if !completed {
		return nil, fmt.Errorf("dispatcher exited without completion")
	}
	return result, nil
}

// DispatcherOperations exposes only the closed, typed verified-engine bridge.
type DispatcherOperations = dispatcherOperations

// ReadDispatcherRequest reuses nonblocking, no-follow source opening and the
// existing race identity check. A substituted FIFO cannot block the CLI.
func ReadDispatcherRequest(name string) (json.RawMessage, error) {
	name, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(filepath.Dir(name))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	base := filepath.Base(name)
	before, err := root.Lstat(base)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() > dispatcherFrameLimit {
		return nil, fmt.Errorf("dispatcher request requires a regular file at most 1 MiB")
	}
	f, err := openSourceFile(root, base)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !sameSourceFile(before, info) {
		return nil, fmt.Errorf("dispatcher request changed before reading")
	}
	raw, err := io.ReadAll(io.LimitReader(f, dispatcherFrameLimit+1))
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !sameSourceFile(before, opened) {
		return nil, fmt.Errorf("dispatcher request changed while reading")
	}
	after, err := root.Lstat(base)
	if err != nil || !sameSourceFile(before, after) || len(raw) > dispatcherFrameLimit || !json.Valid(raw) {
		return nil, fmt.Errorf("dispatcher request changed or contains invalid/oversized JSON")
	}
	return raw, nil
}

// Dispatch runs the declared trusted host procedure with engine-derived scope.
// python is supplied internally by the isolated bootstrap, never a CLI option.
func Dispatch(ctx context.Context, python, root, workspace, requestID, skill string, request json.RawMessage, stderr io.Writer, ops DispatcherOperations) (json.RawMessage, error) {
	info, err := os.Stat(python)
	if err != nil || !filepath.IsAbs(python) || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("dispatcher requires the isolated bootstrap's exact Python interpreter")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := Capture(root)
	if err != nil {
		return nil, err
	}
	identity, err := dispatcherIdentity(p, skill)
	if err != nil {
		return nil, err
	}
	if identity.EngineVersion != buildinfo.Version {
		return nil, fmt.Errorf("dispatcher requires a different exact engine")
	}
	hash := sha256.Sum256(request)
	scope := DispatchScope{Version: 1, RequestID: requestID, RequestDigest: hex.EncodeToString(hash[:]), Skill: skill, Workspace: workspace, OriginalRoot: root, OriginalDigest: p.Digest(), HostDigest: identity.HostDigest}
	bridge, err := newDispatcherBridge(scope, request, ops)
	if err != nil {
		return nil, err
	}
	owned, cancel := context.WithCancel(ctx)
	bridge.ownIdentityClipRuntime(owned, cancel)
	defer cancel()
	defer bridge.closeIdentityClip()
	manifest, _ := p.DispatcherManifest(skill)
	return p.runDispatcher(owned, python, skill, *manifest, request, stderr, bridge.handle, scope)
}
