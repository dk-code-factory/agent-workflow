package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const helperOriginalRootQuery = `{"operation":"get_current_original_root_source_v1"}`

func TestHelperOriginalRootSourceReadsOnlyAdmittedEntry(t *testing.T) {
	s, store, root, ctx, ac, capture := sourceClosureEndpoint(t, true)
	want, ok := capture.ReadFile("workflows/main.yml")
	if !ok {
		t.Fatal("original root absent")
	}
	var before int
	if err := store.db.QueryRow("SELECT count(*) FROM events").Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"bindings", "execute", "validate_checkpoint", "reconcile"} {
		d, revoke, err := s.capability(ctx, phase, ac)
		if err != nil {
			t.Fatal(err)
		}
		code, raw := taskStateRPC(t, s, d.Token, helperOriginalRootQuery)
		revoke()
		var got HelperOriginalRootSourceEvidence
		if code != http.StatusOK || json.Unmarshal(raw, &got) != nil {
			t.Fatalf("%s: %d %s", phase, code, raw)
		}
		if got.Version != 1 || got.Kind != "helper-original-root-source-v1" || got.ExecutionAuthority != "none" || got.CaptureIdentity != capture.Identity() || got.CurrentRun.RootRunID != root.ID || got.CurrentRun.Phase != phase || got.CurrentRun.OriginalAction.Workflow != "workflows/helper.yml" || got.Root.Workflow != "workflows/main.yml" || got.Root.Mode != 0644 || got.Root.Size != int64(len(want)) || got.Root.SHA256 != digestBytes(want) || !bytes.Equal(got.Root.Data, want) {
			t.Fatal("original root/physical helper association differs", got)
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || len(fields) != 6 {
			t.Fatal("unexpected source fields", string(raw))
		}
	}
	var after int
	if err := store.db.QueryRow("SELECT count(*) FROM events").Scan(&after); err != nil || after != before {
		t.Fatal("source read mutated journal", before, after, err)
	}
}

func TestHelperOriginalRootSourceNeedsNoHelperBundle(t *testing.T) {
	source := `jobs:
  accept:
    container: ubuntu:24.04
    steps:
    - id: accept
      argv: [captured-helper]
      protocol: action-v1
      effect: read_only
      input-schema: {type: object}
      output-schema: {type: object}
      input: {}
`
	var ac ActionContext
	e, store, _, boundary, req := nativeDependencyFixture(t, source, func(_ context.Context, _ *taskStateService, original ActionContext) error { ac = original; return nil })
	req.runID = randomID()
	e.bundleOrigin, e.nativePlan = req.runID, req.NativePlan
	run, err := e.Run(t.Context(), req)
	if err != nil || boundary.calls != 1 || ac.AttemptID == "" {
		t.Fatal("original helper journal missing", boundary.calls, err)
	}
	run.Status = RunStatusInterrupted
	if err = store.Save(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	run, err = store.QueueResume(t.Context(), run.ID, "original-root-bundle-free", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = RunStatusRunning
	if err = store.Claim(t.Context(), run, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	ctx := fenceContext(t.Context(), run)
	s, err := e.newTaskStateService(ctx)
	if err != nil || s == nil {
		t.Fatal(s, err)
	}
	defer s.close()
	_, snap, err := store.Load(ctx, ac.RunID)
	if err != nil {
		t.Fatal(err)
	}
	implementation := snap.Definitions["workflows/main.yml"].Jobs["accept"].Container.Implementation
	if implementation != nil && implementation.Bundle != nil {
		t.Fatal("fixture unexpectedly has a structured helper bundle")
	}
	d, revoke, err := s.capability(ctx, "bindings", ac)
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	code, raw := taskStateRPC(t, s, d.Token, helperOriginalRootQuery)
	var got HelperOriginalRootSourceEvidence
	if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.Root.Workflow != "workflows/main.yml" || string(got.Root.Data) != source {
		t.Fatalf("bundle-free original root: %d %s", code, raw)
	}

}

func TestHelperOriginalRootSourceRejectsSelectorsAndInactiveAuthority(t *testing.T) {
	for _, injury := range []string{"selectors", "stale-owner", "cancel", "revoked", "missing-action", "source", "executor", "admission", "engine", "finalizing"} {
		t.Run(injury, func(t *testing.T) {
			s, store, root, ctx, ac, _ := sourceClosureEndpoint(t, true)
			d, revoke, err := s.capability(ctx, "bindings", ac)
			if err != nil {
				t.Fatal(err)
			}
			defer revoke()
			query := helperOriginalRootQuery
			want := http.StatusConflict
			switch injury {
			case "selectors":
				for _, bad := range []string{
					`{"operation":"get_current_original_root_source_v1","workflow":"workflows/helper.yml"}`,
					`{"operation":"get_current_original_root_source_v1","root":"foreign"}`,
					`{"operation":"get_current_original_root_source_v1","run_id":"foreign"}`,
					`{"operation":"get_current_original_root_source_v1","operation":"get_current_original_root_source_v1"}`,
					`{"Operation":"get_current_original_root_source_v1"}`,
				} {
					if code, body := taskStateRPC(t, s, d.Token, bad); code != http.StatusBadRequest {
						t.Fatalf("selector accepted: %d %s", code, body)
					}
				}
				return
			case "stale-owner":
				_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", root.ID)
			case "cancel":
				_, err = store.db.Exec("INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", root.ID)
			case "revoked":
				revoke()
				want = http.StatusUnauthorized
			case "missing-action":
				d, revoke, err = s.capability(ctx, "bindings")
				if err == nil {
					defer revoke()
				}
			case "source":
				_, snap, loadErr := store.Load(ctx, root.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				dir, pathErr := store.AssetBundlePath(snap.NativePlan.Source)
				if pathErr != nil {
					t.Fatal(pathErr)
				}
				name := filepath.Join(dir, "workflows/main.yml")
				if err = os.Chmod(name, 0600); err == nil {
					err = os.WriteFile(name, []byte("foreign root"), 0600)
				}
			case "executor":
				s.executor = nil
			case "admission":
				_, err = store.db.Exec("DELETE FROM admission_requests WHERE request_id=?", "native-dependency-request")
			case "engine":
				s.executor.Agents.(*envelopeExecutionEngine).denied = true
			case "finalizing":
				_, err = store.db.Exec("UPDATE executions SET finalizing=1 WHERE run_id=?", root.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if code, raw := taskStateRPC(t, s, d.Token, query); code != want {
				t.Fatalf("%s: %d %s", injury, code, raw)
			}
		})
	}
}

func TestHelperOriginalRootSourceBoundsAndCompleteClosureIndependence(t *testing.T) {
	s, store, root, ctx, ac, capture := sourceClosureEndpoint(t, true)
	current, err := store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "bindings"})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := store.ReadNativePlanExecution(ctx, root.ID, root.NativePlanSHA)
	if err != nil {
		t.Fatal(err)
	}
	for _, injury := range []string{"large-complement", "oversized-root", "empty-root", "missing-root", "foreign-identity", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			copy := *bound
			record := capture.Record()
			local := ctx
			switch injury {
			case "large-complement":
				record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "unmounted-large-source.txt", Mode: 0644, Data: []byte(strings.Repeat("x", 2<<20))}})
			case "oversized-root", "empty-root":
				for i := range record.Sources {
					if record.Sources[i].Input.Path == copy.Entry {
						record.Sources[i].Input.Data = []byte{}
						if injury == "oversized-root" {
							record.Sources[i].Input.Data = []byte(strings.Repeat("x", maxHelperOriginalRootBytes+1))
						}
					}
				}
			case "missing-root":
				copy.Entry = "workflows/foreign.yml"
			case "foreign-identity":
				copy.ExpectedIdentity = strings.Repeat("f", 64)
			case "canceled":
				var cancel context.CancelFunc
				local, cancel = context.WithCancel(ctx)
				cancel()
			}
			copy.Capture, err = CaptureNativePlan(t.Context(), record.Sources, record.Selection)
			if err != nil {
				t.Fatal(err)
			}
			got, readErr := helperOriginalRootSource(local, current, &copy)
			if injury != "large-complement" {
				if readErr == nil {
					t.Fatal("invalid root returned", injury)
				}
				return
			}
			if readErr != nil || got.Root.Size > maxHelperOriginalRootBytes || got.CaptureIdentity != copy.Capture.Identity() {
				t.Fatal(got, readErr)
			}
			_, snap, loadErr := store.Load(ctx, ac.RunID)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if _, fullErr := helperSourceClosure(ctx, current, copy.Capture, snap); fullErr == nil {
				t.Fatal("oversized whole complement unexpectedly fit")
			}
			if s.executor == nil {
				t.Fatal("actual endpoint missing")
			}
		})
	}
}

func TestHelperOriginalRootSourcePreservesCurrentPolicyAndFinalFence(t *testing.T) {
	for _, injury := range []string{"unchanged-current", "current", "stale-during", "cancel-during", "finalizing-during", "admission-during"} {
		t.Run(injury, func(t *testing.T) {
			s, store, root, ctx, ac, _ := sourceClosureEndpoint(t, true)
			current := &helperSourceCurrentEngine{AgentRunner: s.executor.Agents, NativePlanEngine: s.executor.Agents.(NativePlanEngine), deny: injury == "current"}
			s.executor.Agents = current
			if injury != "current" && injury != "unchanged-current" {
				current.during = func() error {
					var err error
					switch injury {
					case "stale-during":
						_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", root.ID)
					case "cancel-during":
						_, err = store.db.Exec("INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", root.ID)
					case "finalizing-during":
						_, err = store.db.Exec("UPDATE executions SET finalizing=1 WHERE run_id=?", root.ID)
					case "admission-during":
						_, err = store.db.Exec("DELETE FROM admission_requests WHERE request_id=?", "native-dependency-request")
					}
					return err
				}
			}
			got, err := s.readHelperOriginalRootSource(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"})
			if current.calls == 0 || injury == "unchanged-current" && (err != nil || got == nil) || injury != "unchanged-current" && (err == nil || got != nil) {
				t.Fatalf("current engine/final fence lost: calls=%d proof=%v error=%v", current.calls, got != nil, err)
			}
		})
	}
}
