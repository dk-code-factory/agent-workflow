package containerapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type failedInput struct{ err error }

func (r failedInput) Read([]byte) (int, error) { return 0, r.err }

func TestDockerCompletedOutputDoesNotFailForUnconsumedInput(t *testing.T) {
	sourceError := errors.New("fixture input read failure")
	for _, failSource := range []bool{false, true} {
		t.Run(fmt.Sprint(failSource), func(t *testing.T) {
			selection := fakeDocker(t, func(w http.ResponseWriter, r *http.Request) {
				conn, buffer, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				fmt.Fprint(buffer, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
				buffer.Flush()
				_, _ = conn.Write([]byte{1, 0, 0, 0, 0, 0, 0, 4})
				_, _ = conn.Write([]byte("done"))
			})
			runtime, err := Open(selection)
			if err != nil {
				t.Fatal(err)
			}
			defer runtime.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			attachment, err := runtime.Attach(ctx, "container-a")
			if err != nil {
				t.Fatal(err)
			}
			defer attachment.Close()
			var input io.Reader = bytes.NewReader(make([]byte, 8<<20))
			if failSource {
				input = failedInput{sourceError}
			}
			var output bytes.Buffer
			done := make(chan error, 1)
			go func() { done <- attachment.Copy(Streams{Stdin: input, Stdout: &output}) }()
			select {
			case err = <-done:
			case <-ctx.Done():
				attachment.Close()
				t.Fatal("completed attachment failed to join input copy", ctx.Err())
			}
			if output.String() != "done" {
				t.Fatalf("completed output lost: %q", output.String())
			}
			if failSource && !errors.Is(err, sourceError) || !failSource && err != nil {
				t.Fatal("stdin completion error classification changed", err)
			}
		})
	}
}

func TestSelectedCleanupRequiresRetainedIDAbsence(t *testing.T) {
	for _, backend := range []string{"docker", "podman"} {
		for _, scenario := range []string{"absent", "absent-renamed", "absent-foreign-id", "absent-foreign-owner", "absent-id-error"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				id := strings.Repeat("a", 64)
				raw := fmt.Sprintf(`{"Id":%q,"Name":"/renamed","Config":{"Labels":{"token":"ours"}},"State":{"Running":true}}`, id)
				selection := selectedRunningFixture(t, backend, scenario, raw)
				owner := Owner{Selection: &selection, Name: "owned", ID: id, Labels: map[string]string{"token": "ours"}}
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				err := Remove(ctx, owner)
				if (err == nil) != (scenario == "absent") {
					t.Fatalf("retained object cleanup in %s: %v", scenario, err)
				}
			})
		}
	}
}
