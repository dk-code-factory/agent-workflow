package runtimeexec

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
)

// This exercises only the sealed local handle/owner comparison and SCRIPTED
// runtime inspection. Actual mount RO is separately proved by the kernel tests.
func TestCapturedSourceSessionCheckRejectsForeignClosedOrUnsealedOwner(t *testing.T) {
	for _, injury := range []string{"unchanged", "unsealed", "different-handle", "changed-owner", "closed", "foreign-binding", "canceled-owner"} {
		t.Run(injury, func(t *testing.T) {
			ctx, source := capturedSourceFixture(t)
			owner := containerapi.Owner{ID: strings.Repeat("a", 64), Name: "original", Labels: map[string]string{"token": "retained"}, Selection: &containerapi.Selection{Identity: "runtime"}}
			r := &execResultRuntime{owner: owner}
			sealed, err := json.Marshal(owner)
			if err != nil {
				t.Fatal(err)
			}
			s := &ContainerSession{Runtime: r, Owner: owner, capturedSource: source, capturedOwner: sealed}
			expected := source
			switch injury {
			case "unsealed":
				s.capturedOwner = nil
			case "different-handle":
				_, expected = capturedSourceFixture(t)
			case "changed-owner":
				s.Owner.Name = "foreign"
			case "closed":
				s.sourceClosed.Store(true)
			case "foreign-binding":
				b, _ := BindingFrom(ctx)
				b.Owner = "foreign"
				ctx = WithBinding(ctx, b)
			case "canceled-owner":
				original, cancel := context.WithCancel(ctx)
				bound, err := OpenCapturedSource(ctx, original, source.path)
				if err != nil {
					t.Fatal(err)
				}
				defer bound.Close()
				s.capturedSource, expected = bound, bound
				cancel()
			}
			err = s.CheckCapturedSource(ctx, expected)
			if injury == "unchanged" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("foreign/closed source session accepted")
			}
		})
	}
}
