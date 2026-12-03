package clirunner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// This is an actual configured CLI-runner/SQLite read over a fresh source-bound
// family. It needs real clean build metadata; it never rebinds another binary's
// capture or dispatches a provider turn. The fixture's runtime prerequisite is
// replaced only during preparation, before verification measurements begin.
func BenchmarkNativePlanConfiguredVerificationRead(b *testing.B) {
	for _, children := range []int{1, 24} {
		for _, structured := range []bool{false, true} {
			b.Run(fmt.Sprintf("children=%d/structured-outputs=%v", children, structured), func(b *testing.B) {
				family := actualEnvelopeFamilyFixture(b, children, 256<<10, func(request *PlanAdmissionRequest) {
					request.Workspace = "/native-plan-verification-benchmark"
					replacePlanSource(request, "workflows/reviewer.yaml", func(source string) string {
						return strings.Replace(source, "Inspect the proposal", strings.Repeat("Captured instructions. ", 4096), 1)
					})
					source := append([]PlanSource(nil), request.Sources...)
					sort.Slice(source, func(i, j int) bool { return source[i].Input.Path < source[j].Input.Path })
					raw, err := json.Marshal(source)
					if err != nil {
						b.Fatal(err)
					}
					b.Logf("workflow-config-role-source-sha256=%x", sha256.Sum256(raw))
				})
				if structured {
					rows := make([]any, 1024)
					for i := range rows {
						rows[i] = map[string]any{"index": json.Number(fmt.Sprint(i)), "status": "succeeded", "stdout": strings.Repeat("fixture ", 24), "exact": json.Number("9007199254740993")}
					}
					outputs := map[string]any{"retained_results": rows}
					raw, err := json.Marshal(outputs)
					if err != nil {
						b.Fatal(err)
					}
					b.Logf("output-bytes=%d output-sha256=%x", len(raw), sha256.Sum256(raw))
					for _, member := range family.members {
						run := member.run
						run.Outputs = outputs
						if err := family.store.Save(b.Context(), &run); err != nil {
							b.Fatal(err)
						}
					}
				}
				calls := 0
				family.executor.Agents = &verificationReadOnlyRunner{Runner: family.runner, calls: &calls}
				family.executor.Workers = &workflows.WorkerManager{Store: family.store, Factory: func(context.Context, string, string, []string) (workflows.SessionRunner, []string, map[string]string, error) {
					calls++
					return nil, nil, nil, fmt.Errorf("unexpected verification worker")
				}}
				family.executor.RoleRunner = func(json.RawMessage) (workflows.AgentRunner, error) {
					calls++
					return nil, fmt.Errorf("unexpected verification role factory")
				}
				b.Cleanup(func() {
					if calls != 0 {
						b.Fatalf("verification entered %d effects", calls)
					}
				})
				if err := family.executor.ConfigureNativePlanVerification(); err != nil {
					b.Fatal(err)
				}
				root := family.members[0]
				raw, err := json.Marshal(root.snap)
				if err != nil {
					b.Fatal(err)
				}
				b.Logf("family=%d snapshot=%d snapshot-sha256=%x", len(family.members), len(raw), sha256.Sum256(raw))
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					ctx, cancel := context.WithTimeout(b.Context(), 10*time.Second)
					run, snap, err := family.store.Load(ctx, root.run.ID)
					cancel()
					if err != nil {
						b.Fatal(err)
					}
					if run.ID != root.run.ID || run.NativePlanSHA != family.bound.ExpectedIdentity || snap.NativePlan == nil || snap.NativePlan.SHA256 != family.bound.ExpectedIdentity {
						b.Fatal("bound family changed")
					}
				}
			})
		}
	}
}

// Embed the actual runner without overriding identity, admission, projection or
// verification. Only effect and runtime discovery entry points are traps.
type verificationReadOnlyRunner struct {
	*Runner
	calls *int
}

func (r *verificationReadOnlyRunner) deny() error {
	*r.calls++
	return fmt.Errorf("unexpected verification effect")
}
func (r *verificationReadOnlyRunner) RunAgent(context.Context, workflows.AgentRequest) (map[string]any, error) {
	return nil, r.deny()
}
func (r *verificationReadOnlyRunner) RunTurn(context.Context, workflows.SessionRequest, func(workflows.ProviderEvent)) (workflows.SessionResult, error) {
	return workflows.SessionResult{}, r.deny()
}
func (r *verificationReadOnlyRunner) Capabilities(string) (workflows.ProviderCapabilities, error) {
	return workflows.ProviderCapabilities{}, r.deny()
}
func (r *verificationReadOnlyRunner) PinRoles(context.Context) (json.RawMessage, error) {
	return nil, r.deny()
}
func (r *verificationReadOnlyRunner) DiscoverRoles(context.Context) (json.RawMessage, error) {
	return nil, r.deny()
}
func (r *verificationReadOnlyRunner) Preflight(context.Context, []string) error { return r.deny() }
func (r *verificationReadOnlyRunner) RunnerForRoles(json.RawMessage) (workflows.AgentRunner, error) {
	return nil, r.deny()
}
