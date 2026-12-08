//go:build linux

package containerapi

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/podmanidentity"
	"golang.org/x/sys/unix"
)

var errIdentityAssociation = errors.New("Podman identity probe association changed")

// probeIdentity changes no authority boundary: every call starts the retained
// local Podman with its original selection/environment. It avoids only Info's
// unrelated diagnostic inventory. Source/owner uncertainty never falls back.
func (r *podmanRuntime) probeIdentity(ctx context.Context) (identity string, used bool, resultErr error) {
	_, bounded := ctx.Deadline()
	if r.selection.Endpoint != "" || os.Geteuid() == 0 || !bounded {
		return "", false, nil
	}
	return r.freshLocalProbeIdentity(ctx)
}

// Kept separate so deterministic fake-runtime tests exercise ownership even
// when the test host is root. Production reaches it only through eligibility.
func (r *podmanRuntime) freshLocalProbeIdentity(ctx context.Context) (identity string, used bool, resultErr error) {
	end, bounded := ctx.Deadline()
	if !bounded || r.selection.Endpoint != "" {
		return "", false, nil
	}
	if err := ctx.Err(); err != nil {
		return "", true, err
	}
	startNS, err := podmanidentity.MonotonicNS()
	if err != nil {
		return "", false, nil
	}
	// Sample kernel time before remaining time so rounding/delivery can only
	// shorten the original end, never renew it.
	probeEnd := startNS + time.Until(end).Nanoseconds()
	image, err := os.Open("/proc/self/exe")
	if err != nil {
		return "", false, nil
	}
	defer image.Close()
	imageInfo, err := image.Stat()
	if err != nil || !imageInfo.Mode().IsRegular() {
		return "", false, nil
	}
	nonceBytes := make([]byte, 32)
	if _, err = rand.Read(nonceBytes); err != nil {
		return "", true, err
	}
	nonce := hex.EncodeToString(nonceBytes)
	cmd := r.command(ctx, "unshare", "--", "/proc/self/fd/0", podmanidentity.Mode)
	// Do not let exec.CommandContext reap/cancel independently of the owned
	// group. Only our fixed lifecycle below signals, observes WNOWAIT, then Waits.
	cmd.Cancel = func() error { return nil }
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	control, childControl, err := identityControlSocket(end)
	if err != nil {
		return "", false, nil
	}
	defer control.Close()
	defer childControl.Close()
	// Podman's rootless re-exec preserves the standard descriptors. FD0 is
	// only the held image; FD2 is the private duplex authorization/lifetime
	// socket, also drained as a bounded, non-authoritative diagnostic channel.
	cmd.Stdin = image
	cmd.Stderr = childControl
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", false, nil
	}
	defer stdout.Close()
	if err = cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return "", true, ctx.Err()
		}
		return "", false, nil
	}
	_ = childControl.Close()
	diagnostics := make(chan error, 1)
	diagnosticFailure := make(chan error, 1)
	go func() {
		err := identityDrainDiagnostics(control)
		diagnostics <- err // Retain the original result for final cleanup.
		if err != nil {
			diagnosticFailure <- err
		}
	}()
	// The direct child cannot be reaped before every group signal is disabled.
	// Its reserved PID therefore cannot name an unrelated process group.
	leader := cmd.Process.Pid
	exited := make(chan error, 1)
	go func() {
		var info unix.Siginfo
		for {
			err := unix.Waitid(unix.P_PID, leader, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if err != unix.EINTR {
				exited <- err
				return
			}
		}
	}()
	var probeFD = -1
	defer func() {
		// Only normal completion half-closes. Failures close both directions
		// to interrupt protocol and diagnostic reads at the original end.
		interrupted := resultErr != nil || !used
		if interrupted {
			_ = control.Close()
		}
		if resultErr != nil || !used {
			_ = unix.Kill(-leader, unix.SIGKILL)
		}
		waitErr, observed := identityObserveExit(ctx, exited)
		// Even on normal exit kill a leftover fixed same-group child BEFORE
		// reaping the leader; no numeric descendant PID is ever signaled.
		_ = unix.Kill(-leader, unix.SIGKILL)
		cleanErr := identityGroupStopped(leader, end)
		if probeFD >= 0 {
			var poll = []unix.PollFd{{Fd: int32(probeFD), Events: unix.POLLIN}}
			if _, e := unix.Poll(poll, 0); e != nil || poll[0].Revents&unix.POLLIN == 0 {
				cleanErr = fmt.Errorf("identity probe exit unproven")
			}
			_ = unix.Close(probeFD)
		}
		// This is the LAST numeric group signal above. If WNOWAIT has not
		// completed, retain the sole child for a signal-free eventual reap;
		// never wait past the caller end or claim that cleanup has joined.
		commandErr := identityReapCommand(cmd, exited, observed, waitErr)
		if !observed {
			_ = control.Close()
		}
		drainErr := identityJoinDiagnostics(ctx, diagnostics, control, interrupted)
		_ = control.Close()
		if waitErr != nil || cleanErr != nil || drainErr != nil {
			identity, used, resultErr = "", true, errors.Join(resultErr, fmt.Errorf("Podman identity cleanup/diagnostics unproven: %v %v %v", waitErr, cleanErr, drainErr))
		} else if used && resultErr == nil && commandErr != nil {
			identity, used, resultErr = "", false, nil
		}
		if ctx.Err() != nil {
			identity, used, resultErr = "", true, errors.Join(ctx.Err(), resultErr)
		}
	}()
	limited := &io.LimitedReader{R: stdout, N: podmanidentity.MaxBytes + 1}
	reader := bufio.NewReaderSize(limited, podmanidentity.MaxBytes+1)
	write := func(value any) error { return podmanidentity.Write(control, value) }
	read := func(value any) error {
		readDone := make(chan error, 1)
		go func() { readDone <- podmanidentity.Read(reader, value) }()
		select {
		case err := <-readDone:
			return err
		case err := <-diagnosticFailure:
			_ = stdout.Close()
			<-readDone
			return fmt.Errorf("identity diagnostics failed: %w", err)
		case <-ctx.Done():
			_ = stdout.Close()
			<-readDone
			return ctx.Err()
		}
	}
	var opening podmanidentity.Opening
	if read(&opening) != nil || opening.Version != 1 || opening.Kind != "opening" {
		return "", false, nil
	}
	if opening.PID <= 0 || opening.PID == leader {
		return "", true, errIdentityAssociation
	}
	probeFD, err = unix.PidfdOpen(opening.PID, 0)
	if err != nil {
		return "", true, errIdentityAssociation
	}
	verify := func() error {
		birth, err := podmanidentity.Birth(opening.PID)
		if err != nil || birth != opening.Birth {
			return errIdentityAssociation
		}
		group, err := unix.Getpgid(opening.PID)
		if err != nil || group != leader {
			return errIdentityAssociation
		}
		actual, err := os.Open(fmt.Sprintf("/proc/%d/exe", opening.PID))
		if err != nil {
			return errIdentityAssociation
		}
		defer actual.Close()
		info, err := actual.Stat()
		if err != nil || !os.SameFile(imageInfo, info) {
			return errIdentityAssociation
		}
		return identityProbeAncestry(opening.PID, leader)
	}
	if err = verify(); err != nil {
		return "", true, err
	}
	if write(podmanidentity.Hello{Version: 1, Kind: "hello", Nonce: nonce, End: probeEnd}) != nil {
		return "", false, nil
	}
	var ready podmanidentity.Ready
	if read(&ready) != nil || ready.Version != 1 || ready.Kind != "ready" || ready.Nonce != nonce || ready.PID != opening.PID || ready.Birth != opening.Birth {
		return "", true, errIdentityAssociation
	}
	if err = verify(); err != nil {
		return "", true, err
	}
	if write(podmanidentity.Ack{Version: 1, Kind: "read", Nonce: nonce}) != nil {
		return "", false, nil
	}
	var value podmanidentity.Result
	if read(&value) != nil || value.Version != 1 || value.Kind != "identity" || value.Nonce != nonce || value.Hostname == "" || value.GraphRoot == "" || !filepath.IsAbs(value.GraphRoot) || filepath.Clean(value.GraphRoot) != value.GraphRoot {
		return "", false, nil
	}
	if err = verify(); err != nil {
		return "", true, err
	}
	if err = ctx.Err(); err != nil {
		return "", true, err
	}
	if write(podmanidentity.Ack{Version: 1, Kind: "finish", Nonce: nonce}) != nil {
		return "", false, nil
	}
	if err = control.CloseWrite(); err != nil {
		return "", true, err
	}
	// Consume EOF fully; a trailing frame can never be accepted as identity.
	endRead := make(chan error, 1)
	go func() {
		_, e := reader.ReadByte()
		endRead <- e
	}()
	select {
	case err = <-endRead:
		if err != io.EOF || limited.N <= 0 {
			return "", false, nil
		}
	case err = <-diagnosticFailure:
		_ = stdout.Close()
		<-endRead
		return "", true, fmt.Errorf("identity diagnostics failed: %w", err)
	case <-ctx.Done():
		_ = stdout.Close()
		<-endRead
		return "", true, ctx.Err()
	}
	var result struct {
		Host struct {
			Hostname string `json:"hostname"`
		} `json:"host"`
		Store struct {
			GraphRoot string `json:"graphRoot"`
		} `json:"store"`
	}
	result.Host.Hostname, result.Store.GraphRoot = value.Hostname, value.GraphRoot
	raw, err := json.Marshal(result)
	return string(raw), true, err
}

func identityControlSocket(end time.Time) (*net.UnixConn, *os.File, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	parent := os.NewFile(uintptr(fds[0]), "identity-control")
	child := os.NewFile(uintptr(fds[1]), "identity-child-control")
	connection, err := net.FileConn(parent)
	_ = parent.Close()
	if err != nil {
		_ = child.Close()
		return nil, nil, err
	}
	control := connection.(*net.UnixConn)
	if err = control.SetDeadline(end); err != nil {
		_ = control.Close()
		_ = child.Close()
		return nil, nil, err
	}
	return control, child, nil
}

// Diagnostic contents never become authority or appear in returned errors.
func identityDrainDiagnostics(reader io.Reader) error {
	const maximum = 64 * 1024
	n, err := io.Copy(io.Discard, io.LimitReader(reader, maximum+1))
	if n > maximum {
		return fmt.Errorf("identity diagnostics exceeded bound")
	}
	return err
}

func identityJoinDiagnostics(ctx context.Context, done <-chan error, control io.Closer, interrupted bool) error {
	select {
	case err := <-done:
		// Only the known local close interrupt is expected. Overflow and
		// unrelated I/O errors remain errors even during failure cleanup.
		if interrupted && errors.Is(err, net.ErrClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		_ = control.Close()
		return fmt.Errorf("identity diagnostic drain not joined: %w", ctx.Err())
	}
}

func identityObserveExit(ctx context.Context, exited <-chan error) (error, bool) {
	select {
	case err := <-exited:
		return err, true
	default:
	}
	select {
	case err := <-exited:
		return err, true
	case <-ctx.Done():
		return fmt.Errorf("identity child exit outstanding: %w", ctx.Err()), false
	}
}

func identityReapCommand(cmd *exec.Cmd, exited <-chan error, observed bool, observationErr error) error {
	if observed && observationErr == nil {
		return cmd.Wait()
	}
	go func() {
		// No signal, timer, new child, or authority observation is allowed.
		if !observed {
			<-exited
		}
		_ = cmd.Wait()
	}()
	return fmt.Errorf("identity child reap outstanding")
}

func identityProbeAncestry(pid, leader int) error {
	for count := 0; count < 16; count++ {
		if pid == leader {
			return nil
		}
		fields, err := identityProcessFields(pid)
		if err != nil || len(fields) < 3 {
			return errIdentityAssociation
		}
		pid, err = strconv.Atoi(fields[1])
		if err != nil || pid <= 1 {
			return errIdentityAssociation
		}
	}
	return errIdentityAssociation
}

func identityProcessFields(pid int) ([]string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return nil, err
	}
	index := strings.LastIndexByte(string(raw), ')')
	if index < 0 {
		return nil, errIdentityAssociation
	}
	return strings.Fields(string(raw[index+1:])), nil
}

func identityGroupStopped(leader int, end time.Time) error {
	for {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return err
		}
		active := false
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil {
				continue
			}
			fields, err := identityProcessFields(pid)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if len(fields) < 3 {
				return errIdentityAssociation
			}
			group, err := strconv.Atoi(fields[2])
			if err != nil {
				return err
			}
			if group == leader && fields[0] != "Z" && fields[0] != "X" {
				active = true
			}
		}
		if !active {
			return nil
		}
		if !time.Now().Before(end) {
			return fmt.Errorf("identity group exit unproven")
		}
		_ = unix.Kill(-leader, unix.SIGKILL)
		time.Sleep(time.Millisecond)
	}
}
