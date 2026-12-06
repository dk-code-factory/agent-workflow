//go:build linux || darwin

package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestContainerStartupRequiresSecondActualObservation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ticks, expired := make(chan time.Time), make(chan time.Time)
	observed := make(chan uint64)
	result := make(chan error)
	sequence := make(chan uint64)
	restored := 0
	go func() {
		last, err := awaitContainerLifetime(ctx, 91, func() (uint64, error) { value := <-sequence; observed <- value; return value, nil }, ticks, expired, func() { restored++ })
		if err == nil && last != 92 {
			err = errors.New("wrong final observation")
		}
		result <- err
	}()
	for _, value := range []uint64{91, 91, 92} {
		ticks <- time.Time{}
		sequence <- value
		<-observed
		if value == 91 {
			select {
			case err := <-result:
				t.Fatal("frozen record admitted", err)
			default:
			}
		}
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if restored != 1 {
		t.Fatal("running cadence not restored once", restored)
	}
}

func TestContainerStartupReadFailureExpiryAndCancellationRefuse(t *testing.T) {
	for _, mode := range []string{"read-error", "expired", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ticks, expired := make(chan time.Time, 1), make(chan time.Time, 1)
			expected := errors.New("fixture lease read failure")
			if mode == "expired" {
				expired <- time.Time{}
			} else if mode == "canceled" {
				cancel()
			} else {
				ticks <- time.Time{}
			}
			_, err := awaitContainerLifetime(ctx, 77, func() (uint64, error) { return 0, expected }, ticks, expired, func() { t.Error("restored cadence without ownership proof") })
			if err == nil || mode == "read-error" && !errors.Is(err, expected) || mode == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

func TestContainerStartupInvalidAndFrozenLeaseCannotLaunch(t *testing.T) {
	for _, mode := range []string{"frozen-high", "wrong-token", "missing", "corrupt", "oversize", "directory", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			lease := filepath.Join(root, "lease")
			marker := filepath.Join(root, "must-not-run")
			raw := `{"token":"original","sequence":121}`
			switch mode {
			case "wrong-token":
				raw = `{"token":"other","sequence":121}`
			case "corrupt":
				raw = "{"
			case "oversize":
				raw = strings.Repeat("x", 4097)
			}
			if mode == "directory" {
				if err := os.Mkdir(lease, 0700); err != nil {
					t.Fatal(err)
				}
			} else if mode != "missing" {
				if err := os.WriteFile(lease, []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if mode == "canceled" {
				cancel()
			}
			_, err := runContainerWorkload(ctx, lease, "original", []string{"sh", "-c", `touch "$1"`, "sh", marker}, 50*time.Millisecond, 100*time.Millisecond)
			if err == nil {
				t.Fatal("invalid/frozen original lease admitted")
			}
			if _, err = os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("child effect occurred", err)
			}
		})
	}
}

func TestContainerLateStartupStillRequiresLiveLease(t *testing.T) {
	root := t.TempDir()
	lease := filepath.Join(root, "lease")
	marker := filepath.Join(root, "started")
	if err := os.WriteFile(lease, []byte(`{"token":"original","sequence":121}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	// Already-high original sequence grants nothing. This late owner continues at
	// the unchanged steady250ms cadence and must still advance an actual file.
	writer := make(chan struct{})
	go func() {
		defer close(writer)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		sequence := uint64(122)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if err := os.WriteFile(lease+".partial", []byte(fmt.Sprintf(`{"token":"original","sequence":%d}`, sequence)), 0600); err != nil {
				t.Error(err)
				return
			}
			if err := os.Rename(lease+".partial", lease); err != nil {
				t.Error(err)
				return
			}
			sequence++
		}
	}()
	code, err := runContainerWorkload(ctx, lease, "original", []string{"sh", "-c", `echo ready > "$1"`, "sh", marker}, time.Second, 100*time.Millisecond)
	cancel()
	<-writer
	if err != nil || code != 0 {
		t.Fatal(code, err)
	}
	if _, err = os.Stat(marker); err != nil {
		t.Fatal(err)
	}
}

func TestContainerRunningReadFailureAndCancellationJoin(t *testing.T) {
	for _, mode := range []string{"wrong-token", "removed", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			lease := filepath.Join(root, "lease")
			marker := filepath.Join(root, "started")
			write := func(raw string) error {
				if err := os.WriteFile(lease+".partial", []byte(raw), 0600); err != nil {
					return err
				}
				return os.Rename(lease+".partial", lease)
			}
			if err := write(`{"token":"original","sequence":1}`); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			writerDone := make(chan struct{})
			go func() {
				defer close(writerDone)
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				sequence := uint64(2)
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
					}
					if _, err := os.Stat(marker); err == nil {
						return
					}
					if err := write(fmt.Sprintf(`{"token":"original","sequence":%d}`, sequence)); err != nil {
						t.Error(err)
						return
					}
					sequence++
				}
			}()
			done := make(chan error, 1)
			go func() {
				_, err := runContainerWorkload(ctx, lease, "original", []string{"sh", "-c", `echo ready > "$1"; sleep 30`, "sh", marker}, 150*time.Millisecond, 20*time.Millisecond)
				done <- err
			}()
			poll := time.NewTicker(time.Millisecond)
			defer poll.Stop()
			for {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatal("work never started", err)
				case <-ctx.Done():
					t.Fatal("missing startup marker")
				case <-poll.C:
				}
			}
			<-writerDone
			switch mode {
			case "wrong-token":
				if err := write(`{"token":"other","sequence":900}`); err != nil {
					t.Fatal(err)
				}
			case "removed":
				if err := os.Remove(lease); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				cancel()
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("lost lifetime succeeded")
				}
			case <-time.After(time.Second):
				t.Fatal("child/Wait survived lifetime loss")
			}
		})
	}
}

func TestContainerStartupExpiredReadCannotRestoreRunningCadence(t *testing.T) {
	ticks, expired := make(chan time.Time, 1), make(chan time.Time, 1)
	ticks <- time.Time{}
	_, err := awaitContainerLifetime(t.Context(), 1, func() (uint64, error) { expired <- time.Time{}; return 2, nil }, ticks, expired, func() { t.Error("expired observation restored running cadence") })
	if err == nil {
		t.Fatal("late change granted renewed startup time")
	}
}
