package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

func readAnswer(ctx context.Context, path string, stdin io.Reader) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	input := stdin
	if path != "-" {
		f, err := openAnswerFile(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		input = f
	}
	if input == nil {
		return nil, fmt.Errorf("answer input is unavailable")
	}
	var raw []byte
	var err error
	if file, ok := input.(*os.File); ok {
		raw, err = readAnswerFile(ctx, file)
	} else {
		raw, err = io.ReadAll(io.LimitReader(input, (1<<20)+1))
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > 1<<20 {
		return nil, fmt.Errorf("answer exceeds 1 MiB")
	}
	if !json.Valid(raw) || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, fmt.Errorf("answer must be one non-null JSON value")
	}
	return json.RawMessage(raw), nil
}
