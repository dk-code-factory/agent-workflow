package plugins

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

// This primitive is deliberately unreachable from public commands and Build.
// The controller provenance bridge and generated route must land together before
// host-bound packages become usable. Developer Python is trusted, not sandboxed.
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
func (p *CapturedPackage) dispatcherPayload(skill string, expected HostDispatcherManifest, request json.RawMessage) ([]byte, error) {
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
	return json.Marshal(struct {
		Manifest      *HostDispatcherManifest `json:"manifest"`
		Files         map[string][]byte       `json:"files"`
		PackageDigest string                  `json:"package_digest"`
		HostDigest    string                  `json:"host_digest"`
		Request       json.RawMessage         `json:"request"`
	}{manifest, files, p.Digest(), manifest.Digest(), request})
}

// runDispatcher starts an explicitly selected trusted interpreter. Neither the
// installation nor target directory is an import path. Handler is an internal
// seam for the closed, typed engine bridge; nil rejects every engine operation.
func (p *CapturedPackage) runDispatcher(ctx context.Context, python, skill string, expected HostDispatcherManifest, request json.RawMessage, stderr io.Writer, handler func(context.Context, dispatcherCall) (json.RawMessage, error)) (result json.RawMessage, err error) {
	payload, err := p.dispatcherPayload(skill, expected, request)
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
		case "package_identity", "lookup_request", "start", "inspect_run":
		default:
			return nil, fmt.Errorf("unsupported dispatcher operation %q", frame.Call.Operation)
		}
		var value json.RawMessage
		var callErr error
		if handler == nil {
			callErr = errors.New("dispatcher engine bridge unavailable")
		} else {
			value, callErr = handler(ctx, *frame.Call)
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
