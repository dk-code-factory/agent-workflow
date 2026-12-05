//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func answerDescriptorFlags(file *os.File) (int, error) {
	connection, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var flags int
	var flagErr error
	err = connection.Control(func(fd uintptr) { flags, flagErr = unix.FcntlInt(fd, unix.F_GETFL, 0) })
	return flags, errors.Join(err, flagErr)
}

func TestAnswerInheritedStdinStopsOnInterrupt(t *testing.T) {
	const arg = "-test.run=^TestAnswerInheritedStdinStopsOnInterrupt$"
	if len(os.Args) == 4 && os.Args[1] == arg && os.Args[2] == "--" && os.Args[3] == "owned-input-child" {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
		defer cancel()
		before, err := answerDescriptorFlags(os.Stdin)
		if err != nil {
			t.Fatal(err)
		}
		_, err = readAnswer(ctx, "-", os.Stdin)
		after, flagErr := answerDescriptorFlags(os.Stdin)
		if !errors.Is(err, context.Canceled) || flagErr != nil || before != after {
			t.Fatal("interrupt or inherited flags lost", err, flagErr, before, after)
		}
		return
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	// Pass the blocking descriptor shape inherited by a normal CLI process.
	if err = unix.SetNonblock(int(reader.Fd()), false); err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Write([]byte(`{"partial":`)); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, arg, "--", "owned-input-child")
	cmd.Stdin = reader
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		flags, err := answerDescriptorFlags(reader)
		if err != nil {
			t.Fatal(err)
		}
		if flags&unix.O_NONBLOCK != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("owned child did not enter cancellable read")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err = cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err = cmd.Wait(); err != nil {
		t.Fatal("stdin held command after interrupt", err, output.String())
	}
}

func TestAnswerFIFOWithoutWriterHonorsCancellation(t *testing.T) {
	const arg = "-test.run=^TestAnswerFIFOWithoutWriterHonorsCancellation$"
	if len(os.Args) == 4 && os.Args[1] == arg && os.Args[2] == "--" {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := readAnswer(ctx, os.Args[3], nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("FIFO ignored cancellation", err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "answer-fifo")
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, arg, "--", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal("writerless FIFO blocked command", err, string(out))
	}
}

func TestAnswerPipeKeepsExactJSONAndDescriptorOwnership(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	const raw = `{"exact":9007199254740993}`
	if _, err = writer.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	before, err := answerDescriptorFlags(reader)
	if err != nil {
		t.Fatal(err)
	}
	got, err := readAnswer(t.Context(), "-", reader)
	if err != nil || string(got) != raw {
		t.Fatal(string(got), err)
	}
	after, err := answerDescriptorFlags(reader)
	if err != nil || after != before {
		t.Fatal("borrowed descriptor was closed or changed", err, before, after)
	}
}
