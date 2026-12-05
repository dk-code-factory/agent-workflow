package clirunner

import (
	"io"
	"os"
	"os/exec"
)

// Own both ends even when preparation fails before Start can close child pipes.
func codexSessionPipes(cmd *exec.Cmd) (io.ReadCloser, io.WriteCloser, func(), error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	output := cmd.Stdout.(*os.File)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stdout.Close()
		output.Close()
		return nil, nil, nil, err
	}
	input := cmd.Stdin.(*os.File)
	return stdout, stdin, func() {
		stdout.Close()
		output.Close()
		stdin.Close()
		input.Close()
	}, nil
}
