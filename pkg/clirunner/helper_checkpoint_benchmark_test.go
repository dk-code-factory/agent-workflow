package clirunner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
)

// The helper scope correction removes this second public storage read after a
// fresh checkpoint/family check. Measure that removed operation on a real
// configured ten-member family; this is not a whole-helper timing or workflow
// acceptance result. No exported measurement hook is added to the engine.
func BenchmarkNativePlanHelperRemovedMetadataLoad(b *testing.B) {
	family := actualEnvelopeFamilyFixture(b, 9, 256<<10, func(request *PlanAdmissionRequest) {
		request.Workspace = "/native-plan-helper-checkpoint-benchmark"
		replacePlanSource(request, "workflows/reviewer.yaml", func(source string) string {
			return strings.Replace(source, "Inspect the proposal", strings.Repeat("Captured instructions. ", 10240), 1)
		})
	})
	root := family.members[0]
	raw, err := json.Marshal(root.snap)
	if err != nil {
		b.Fatal(err)
	}
	calls := 0
	family.executor.Agents = &verificationReadOnlyRunner{Runner: family.runner, calls: &calls}
	if err = family.executor.ConfigureNativePlanVerification(); err != nil {
		b.Fatal(err)
	}
	b.Logf("measurement-build=%v family=%d snapshot-bytes=%d snapshot-sha256=%x source-identity=%s", buildinfo.Metadata(), len(family.members), len(raw), sha256.Sum256(raw), family.bound.Capture.Record().Identity)
	b.Cleanup(func() {
		if calls != 0 {
			b.Fatal("removed-read measurement entered effects", calls)
		}
	})
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx, cancel := context.WithTimeout(b.Context(), 3*time.Second)
		run, snap, err := family.store.Load(ctx, root.run.ID)
		cancel()
		if err != nil || run.ID != root.run.ID || snap.NativePlan == nil || run.NativePlanSHA != family.bound.ExpectedIdentity {
			b.Fatal("retained observation changed", run, err)
		}
	}
}
