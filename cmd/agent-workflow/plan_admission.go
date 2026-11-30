package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
)

const (
	maxPlanRequestBytes = 64 << 20
	maxPlanJSONTokens   = 1 << 20
	maxPlanJSONDepth    = 80
)

var (
	errPlanRequestRejected = errors.New("plan-admission request rejected")
	errPlanUnadmitted      = errors.New("plan-admission request is unadmitted")
	errPlanOutput          = errors.New("plan-admission output unavailable")
)

// planAdmissionCommand is dispatched before workspace/configuration/controller
// startup. The sole file read is the explicitly supplied request document.
func planAdmissionCommand(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	fail := func(code string) error {
		// Reuse the public report envelope and actual engine-owned metadata.
		// An empty request cannot produce source, role or occurrence bindings.
		report := clirunner.InspectPlan(ctx, clirunner.PlanAdmissionRequest{})
		report.Diagnostics = []string{code}
		if err := json.NewEncoder(stdout).Encode(report); err != nil {
			return errPlanOutput
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errPlanRequestRejected
	}
	fs := flag.NewFlagSet("plan-admission", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // Flag errors can contain supplied values or paths.
	var requestPath string
	var seen bool
	fs.Func("request", "captured schema-v1 JSON request; - reads stdin", func(value string) error {
		if seen {
			return errPlanRequestRejected
		}
		seen, requestPath = true, value
		return nil
	})
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if _, err := fmt.Fprintln(stdout, "Usage: agent-workflow plan-admission --request FILE|-\n\nInspect classified captured inputs without starting a workflow, provider or controller."); err != nil {
				return errPlanOutput
			}
			return nil
		}
		return fail("invalid_arguments")
	}
	if fs.NArg() != 0 || !seen || requestPath == "" {
		return fail("invalid_arguments")
	}
	if ctx.Err() != nil {
		return fail("canceled")
	}
	request, code := openPlanAdmissionRequest(ctx, requestPath, stdin)
	if code != "" {
		return fail(code)
	}
	report := clirunner.InspectPlan(ctx, request)
	if err := json.NewEncoder(stdout).Encode(report); err != nil {
		return errPlanOutput
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !report.Admitted {
		return errPlanUnadmitted
	}
	return nil
}

func openPlanAdmissionRequest(ctx context.Context, requestPath string, stdin io.Reader) (clirunner.PlanAdmissionRequest, string) {
	input := stdin
	if requestPath != "-" {
		file, err := os.OpenFile(requestPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return clirunner.PlanAdmissionRequest{}, "request_unreadable"
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return clirunner.PlanAdmissionRequest{}, "request_unreadable"
		}
		input = file
	}
	if input == nil {
		return clirunner.PlanAdmissionRequest{}, "request_unreadable"
	}
	// Close the active CLI request descriptor on cancellation so a pipe waiting
	// for EOF cannot keep the command alive. Join an already-started callback
	// before returning; it must not close a descriptor reused by another command.
	if file, ok := input.(*os.File); ok {
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { _ = file.Close(); close(done) })
		defer func() {
			if !stop() {
				<-done
			}
		}()
	}
	return readPlanAdmissionRequest(ctx, input)
}

type planRequestReader struct {
	context context.Context
	reader  io.Reader
}

func (reader planRequestReader) Read(data []byte) (int, error) {
	if err := reader.context.Err(); err != nil {
		return 0, err
	}
	return reader.reader.Read(data)
}

func readPlanAdmissionRequest(ctx context.Context, input io.Reader) (clirunner.PlanAdmissionRequest, string) {
	var request clirunner.PlanAdmissionRequest
	raw, err := io.ReadAll(io.LimitReader(planRequestReader{ctx, input}, maxPlanRequestBytes+1))
	if ctx.Err() != nil {
		return request, "canceled"
	}
	if err != nil {
		return request, "request_unreadable"
	}
	if len(raw) > maxPlanRequestBytes {
		return request, "request_limit"
	}
	if !utf8.Valid(raw) {
		return request, "invalid_json"
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	budget := maxPlanJSONTokens
	if code := planJSONValue(decoder, reflect.TypeOf(request), 0, &budget); code != "" {
		return request, code
	}
	if _, err := decoder.Token(); err != io.EOF {
		return request, "invalid_json"
	}
	decoder = json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return clirunner.PlanAdmissionRequest{}, "invalid_request"
	}
	return request, ""
}

// Use the standard JSON tokenizer to reject duplicates before typed decoding
// can discard them. Known object fields come from the actual Go transport types;
// there is no second workflow/configuration parser or handwritten wire schema.
func planJSONValue(decoder *json.Decoder, shape reflect.Type, depth int, budget *int) string {
	if depth > maxPlanJSONDepth {
		return "request_limit"
	}
	token, code := planJSONToken(decoder, budget)
	if code != "" {
		return code
	}
	if shape != nil && shape.Kind() == reflect.Struct && token != json.Delim('{') {
		return "invalid_request"
	}
	if shape != nil && shape.Kind() == reflect.Slice && shape.Elem().Kind() == reflect.Uint8 && token != nil {
		if _, ok := token.(string); !ok {
			return "invalid_request"
		}
	}
	switch token {
	case json.Delim('{'):
		seen := map[string]bool{}
		for decoder.More() {
			token, code := planJSONToken(decoder, budget)
			if code != "" {
				return code
			}
			name, ok := token.(string)
			if !ok {
				return "invalid_json"
			}
			if seen[name] {
				return "duplicate_field"
			}
			seen[name] = true
			var child reflect.Type
			if shape != nil && shape.Kind() == reflect.Struct {
				child, ok = planJSONField(shape, name)
				if !ok {
					return "unknown_field"
				}
			} else if shape != nil && shape.Kind() == reflect.Map {
				child = shape.Elem()
			}
			if code := planJSONValue(decoder, child, depth+1, budget); code != "" {
				return code
			}
		}
		token, code = planJSONToken(decoder, budget)
		if code != "" {
			return code
		}
		if token != json.Delim('}') {
			return "invalid_json"
		}
	case json.Delim('['):
		var child reflect.Type
		if shape != nil && (shape.Kind() == reflect.Slice || shape.Kind() == reflect.Array) {
			child = shape.Elem()
		}
		for decoder.More() {
			if code := planJSONValue(decoder, child, depth+1, budget); code != "" {
				return code
			}
		}
		token, code = planJSONToken(decoder, budget)
		if code != "" {
			return code
		}
		if token != json.Delim(']') {
			return "invalid_json"
		}
	}
	return ""
}

func planJSONToken(decoder *json.Decoder, budget *int) (json.Token, string) {
	*budget--
	if *budget < 0 {
		return nil, "request_limit"
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, "invalid_json"
	}
	return token, ""
}

func planJSONField(shape reflect.Type, name string) (reflect.Type, bool) {
	for i := 0; i < shape.NumField(); i++ {
		field := shape.Field(i)
		if field.PkgPath != "" {
			continue
		}
		key := strings.Split(field.Tag.Get("json"), ",")[0]
		if key == "" {
			key = field.Name
		}
		if key == name && key != "-" {
			return field.Type, true
		}
	}
	return nil, false
}
