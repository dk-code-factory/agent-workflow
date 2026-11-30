//go:build linux

package clirunner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	for _, scenario := range []string{"absent", "no-invocation", "missing-owner", "foreign-logical", "foreign-run", "foreign-generation", "missing-id", "foreign-token", "uncleaned", "still-present", "inspection-error", "historical-cleaned", "historical-only", "historical-uncleaned", "historical-zero", "historical-foreign-run", "historical-wrong-kind", "current-wrong-owner-with-history"} {
		t.Run(scenario, func(t *testing.T) {
			binding := runtimeexec.Binding{RunID: "original-run", LogicalID: "original-message", Generation: 7}
			token := strings.Repeat("c", 32)
			owner := containerapi.Owner{ID: strings.Repeat("d", 64), Name: "agent-workflow-original-container", Identity: "runtime", Labels: map[string]string{"agent-workflow.managed": "true", "agent-workflow.run": binding.RunID, "agent-workflow.invocation": "original-container", "agent-workflow.generation": "7", "agent-workflow.token": token}}
			record := runtimeexec.Record{ID: "original-container", RunID: binding.RunID, Generation: binding.Generation, LogicalID: binding.LogicalID, Kind: "container", State: "cleaned", Token: token, Container: &owner}
			historical := record
			historical.ID = "historical-container"
			historical.Generation--
			historicalOwner := owner
			historicalOwner.ID = strings.Repeat("a", 64)
			historicalOwner.Name = "agent-workflow-" + historical.ID
			historicalOwner.Labels = map[string]string{}
			for key, value := range owner.Labels {
				historicalOwner.Labels[key] = value
			}
			historicalOwner.Labels["agent-workflow.invocation"] = historical.ID
			historicalOwner.Labels["agent-workflow.generation"] = "6"
			historical.Container = &historicalOwner
			records := []runtimeexec.Record{record}
			if strings.HasPrefix(scenario, "historical-") || scenario == "current-wrong-owner-with-history" {
				records = []runtimeexec.Record{historical, record}
			}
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
			case "historical-only":
				records = records[:1]
			case "historical-uncleaned":
				records[0].State = "uncertain"
			case "historical-zero":
				records[0].Generation = 0
			case "historical-foreign-run":
				records[0].RunID = "another-run"
			case "historical-wrong-kind":
				records[0].Kind = "local"
			case "current-wrong-owner-with-history":
				owner.Name = "agent-workflow-another-container"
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
			accepted := scenario == "absent" || scenario == "historical-cleaned"
			if (err == nil) != accepted || err == nil && (len(owned) != 1 || owned[0].Generation != binding.Generation || inspections != 1) {
				t.Fatal("missing invocation or unproved absence accepted", scenario, owned, inspections, err)
			}
			if !accepted && scenario != "still-present" && scenario != "inspection-error" && inspections != 0 {
				t.Fatal("unowned record reached runtime inspection")
			}
		})
	}
}

func TestManagedContainerLossRequiresFreshAbsence(t *testing.T) {
	for _, scenario := range []string{"absent-after-check", "unknown", "foreign", "still-present"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			write := func(name string, data []byte) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			runtime := filepath.Join(root, "podman")
			script := `#!/bin/sh
set -eu
cd "$(dirname "$0")"
printf '%s\n' "$1 $2 ${3-}" >> calls
case "$1 $2" in
 "info --format") printf '{"host":{"hostname":"fixture"},"store":{"graphRoot":"/fixture"}}' ;;
 "system connection") printf '[]' ;;
 "container inspect")
  if test "$3" = --format; then
   case "$(cat scenario)" in
    absent-after-check|unknown) rm inspect.json; : > listing ;;
    foreign) mv foreign.json inspect.json ;;
   esac
   : > state-query-failed
   exit 125
  fi
  cat inspect.json ;;
 "ps --all") test "$(cat scenario)" != unknown; cat listing ;;
 *) exit 99 ;;
esac
`
			if err := os.WriteFile(runtime, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			owner := containerapi.Owner{Runtime: runtime, Name: "agent-workflow-fixture", ID: strings.Repeat("b", 64), Labels: map[string]string{"agent-workflow.token": "original"}}
			identity, err := containerapi.Identity(t.Context(), runtime)
			if err != nil {
				t.Fatal(err)
			}
			owner.Identity = identity
			object := []map[string]any{{"Id": owner.ID, "Name": owner.Name, "Config": map[string]any{"Labels": owner.Labels}, "State": map[string]any{"Running": false}}}
			data, err := json.Marshal(object)
			if err != nil {
				t.Fatal(err)
			}
			write("inspect.json", data)
			write("foreign.json", []byte(strings.ReplaceAll(string(data), "original", "foreign")))
			write("scenario", []byte(scenario))
			write("listing", []byte(owner.ID+" "+owner.Name+"\n"))
			check, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			running, err := managedFixtureContainerRunning(check, owner)
			if running || (err == nil) != (scenario == "absent-after-check") {
				t.Fatalf("failed state query resolved without fresh owned absence: running=%v err=%v", running, err)
			}
			calls, err := os.ReadFile(filepath.Join(root, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(calls), "container inspect --format") != 1 || strings.Count(string(calls), "container inspect "+owner.Name) != 2 {
				t.Fatalf("missing failed state query or fresh exact-owner inspection: %s", calls)
			}
		})
	}
}
