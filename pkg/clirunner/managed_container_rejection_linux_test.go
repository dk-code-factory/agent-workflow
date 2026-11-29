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
