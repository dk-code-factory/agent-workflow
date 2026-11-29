//go:build linux

package clirunner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

func TestManagedContainerRejectionRequiresOwnedWait(t *testing.T) {
	token := "0123456789abcdef0123456789abcdef"
	ownerDigest := sha256.Sum256([]byte(token))
	imageDigest := strings.Repeat("a", 64)
	// This protocol fixture tests the transport's Wait/cancellation/ownership
	// seam. The process test separately drives the real image verifier producer.
	frame := fmt.Sprintf("container lifetime or cleanup could not be confirmed\nagent-workflow-managed-image-rejection-v1={\"reason\":\"symlink\",\"owner_sha256\":\"%s\",\"image_sha256\":\"%s\",\"image_bytes\":17}\n", hex.EncodeToString(ownerDigest[:]), imageDigest)
	for _, scenario := range []string{"owned-wait", "executed-alias-EOF", "setup-EOF", "cancelled-turn", "cancelled-parent", "missing-owner", "foreign-owner", "overflow", "signal"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			parent, stop := context.WithCancel(t.Context())
			defer stop()
			owner := containerapi.Owner{ID: strings.Repeat("b", 64), Name: "owned", Identity: "runtime", Labels: map[string]string{"agent-workflow.token": token}}
			identity := &ManagedCodexBuildIdentity{BinarySHA256: imageDigest, BinaryBytes: 17}
			var stderr boundedBuffer
			stderr.Write([]byte(frame))
			code := 125
			switch scenario {
			case "executed-alias-EOF":
				code = 0
			case "setup-EOF":
				stderr.Reset()
				stderr.Write([]byte("container lifetime or cleanup could not be confirmed\n"))
			case "cancelled-turn":
				cancel()
			case "cancelled-parent":
				stop()
			case "missing-owner":
				owner.ID = ""
			case "foreign-owner":
				owner.Labels["agent-workflow.token"] = strings.Repeat("f", 32)
			case "overflow":
				stderr.overflow = true
			case "signal":
				code = -1
			}
			err := managedContainerRejectionAfterWait(ctx, parent, owner, identity, &stderr, code)
			if errors.Is(err, process.ErrManagedContainerAlias) != (scenario == "owned-wait") {
				t.Fatal("unowned or unrelated completion became identity rejection", scenario, err)
			}
		})
	}
}

func TestManagedContainerCleanupRequiresOwnedInvocationAndAbsence(t *testing.T) {
	for _, scenario := range []string{"absent", "no-invocation", "missing-owner", "foreign-logical", "foreign-run", "foreign-generation", "missing-id", "foreign-token", "uncleaned", "still-present", "inspection-error"} {
		t.Run(scenario, func(t *testing.T) {
			binding := runtimeexec.Binding{RunID: "original-run", LogicalID: "original-message", Generation: 7}
			token := strings.Repeat("c", 32)
			owner := containerapi.Owner{ID: strings.Repeat("d", 64), Name: "agent-workflow-original-container", Identity: "runtime", Labels: map[string]string{"agent-workflow.managed": "true", "agent-workflow.run": binding.RunID, "agent-workflow.invocation": "original-container", "agent-workflow.generation": "7", "agent-workflow.token": token}}
			record := runtimeexec.Record{ID: "original-container", RunID: binding.RunID, Generation: binding.Generation, LogicalID: binding.LogicalID, Kind: "container", State: "cleaned", Token: token, Container: &owner}
			records := []runtimeexec.Record{record}
			switch scenario {
			case "no-invocation":
				records = nil
			case "missing-owner":
				records[0].Container = nil
			case "foreign-logical":
				records[0].LogicalID = "another-message"
			case "foreign-run":
				records[0].RunID = "another-run"
			case "foreign-generation":
				records[0].Generation++
			case "missing-id":
				owner.ID = ""
			case "foreign-token":
				owner.Labels["agent-workflow.token"] = strings.Repeat("e", 32)
			case "uncleaned":
				records[0].State = "uncertain"
			}
			inspections := 0
			owned, err := managedFixtureOwnedContainers(t.Context(), binding, records, func(_ context.Context, observed containerapi.Owner) (string, bool, error) {
				inspections++
				if observed.ID != owner.ID || observed.Name != owner.Name {
					t.Fatal("absence inspected another container")
				}
				if scenario == "inspection-error" {
					return "", false, fmt.Errorf("runtime inspection unavailable")
				}
				return observed.ID, scenario == "still-present", nil
			})
			if (err == nil) != (scenario == "absent") || err == nil && (len(owned) != 1 || inspections != 1) {
				t.Fatal("missing invocation or unproved absence accepted", scenario, owned, inspections, err)
			}
			if scenario != "absent" && scenario != "still-present" && scenario != "inspection-error" && inspections != 0 {
				t.Fatal("unowned record reached runtime inspection")
			}
		})
	}
}
