package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestInstalledDispatcherRejectsDuplicateRequestKeysBeforeEffects(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"codex", "claude"} {
		t.Run(target, func(t *testing.T) {
			workspace := t.TempDir()
			marker := filepath.Join(workspace, "developer-executed")
			quotedMarker, err := json.Marshal(marker)
			if err != nil {
				t.Fatal(err)
			}
			// A top-level write detects execution even before dispatch or an engine
			// callback. This must remain absent for every malformed request.
			source := "from pathlib import Path\nPath(" + string(quotedMarker) + ").write_text('executed')\n" + `def dispatch(context, engine):
    engine.lookup_request(request_id=context['scope']['request_id'], derived_digest=context['package_digest'])
    request = context['request']
    return {'request': request, 'digest': context['scope']['request_digest'],
            'keys': list(request) if isinstance(request, dict) else []}
`
			root := builtDispatcher(t, source, []string{target})
			for _, test := range []struct {
				name, request string
				duplicate     bool
				keys          []string
			}{
				{name: "root", request: `{"mode":"change","mode":"explain"}`, duplicate: true},
				{name: "nested", request: `{"inputs":{"input":{"schema_version":2,"schema_version":1}}}`, duplicate: true},
				{name: "array object", request: `{"inputs":[{"schema_version":2,"schema_version":1}]}`, duplicate: true},
				{name: "escaped root", request: `{"mode":"change","\u006dode":"explain"}`, duplicate: true},
				{name: "escaped nested", request: `{"inputs":{"input":{"schema_version":2,"schema\u005fversion":1}}}`, duplicate: true},
				{name: "unicode escape", request: `{"é":1,"\u00e9":2}`, duplicate: true},
				{name: "surrogate pair escape", request: `{"😀":1,"\ud83d\ude00":2}`, duplicate: true},
				{name: "whitespace order and escapes", request: " \n { \"z\": [1,{\"mode\":\"explain\"}], \"\\u006dode\": \"explain\", \"inputs\": {\"input\":{\"schema_version\":1}} }\t\n", keys: []string{"z", "mode", "inputs"}},
				{name: "repeated names in separate objects", request: `{"a":{"mode":1},"b":{"mode":2}}`, keys: []string{"a", "b"}},
				{name: "distinct unicode names", request: `{"é":1,"e\u0301":2}`, keys: []string{"é", "é"}},
				{name: "key text in values", request: `{"mode":"\"mode\":1,\"mode\":2"}`, keys: []string{"mode"}},
				{name: "array request", request: `[{"mode":1},{"mode":2}]`, keys: []string{}},
			} {
				t.Run(test.name, func(t *testing.T) {
					requestFile := filepath.Join(workspace, "REQUEST.json")
					if err := os.WriteFile(requestFile, []byte(test.request), 0600); err != nil {
						t.Fatal(err)
					}
					request, err := ReadDispatcherRequest(requestFile)
					if err != nil || !bytes.Equal(request, []byte(test.request)) {
						t.Fatalf("request capture changed bytes: %q %v", request, err)
					}
					calls := 0
					ops := DispatcherOperations{Lookup: func(context.Context, string) (*workflows.DispatchProjection, error) {
						calls++
						return nil, sql.ErrNoRows
					}}
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					var diagnostic bytes.Buffer
					result, err := Dispatch(ctx, python, root, workspace, "original", "demo", request, &diagnostic, ops)
					if test.duplicate {
						_, markerErr := os.Stat(marker)
						if err == nil || len(result) != 0 || calls != 0 || !os.IsNotExist(markerErr) || !strings.Contains(diagnostic.String(), "duplicate dispatcher JSON key") {
							t.Fatalf("duplicate request reached developer/engine effects: result=%s calls=%d marker=%v err=%v diagnostic=%s", result, calls, markerErr, err, &diagnostic)
						}
						return
					}
					var got struct {
						Request any      `json:"request"`
						Digest  string   `json:"digest"`
						Keys    []string `json:"keys"`
					}
					var expected any
					hash := sha256.Sum256(request)
					markerBytes, markerErr := os.ReadFile(marker)
					if err != nil || json.Unmarshal(result, &got) != nil || json.Unmarshal(request, &expected) != nil || !reflect.DeepEqual(got.Request, expected) || got.Digest != hex.EncodeToString(hash[:]) || !reflect.DeepEqual(got.Keys, test.keys) || calls != 1 || markerErr != nil || string(markerBytes) != "executed" {
						t.Fatalf("valid request changed semantics, order, digest or effects: result=%s calls=%d marker=%q/%v err=%v diagnostic=%s", result, calls, markerBytes, markerErr, err, &diagnostic)
					}
					if err := os.Remove(marker); err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}
