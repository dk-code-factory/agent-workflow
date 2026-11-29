package clirunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRoleInstructionExpansionPreflightsBeforeAllocation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int64
		bad    bool
	}{
		{"exact", 8, false},
		{"over", 7, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := Agent{Instructions: []string{"same", "same"}, InstructionText: "p\n"}
			calls := 0
			budget := tc.budget
			got, err := loadRoleInstructions(t.Context(), original, func(string) ([]byte, error) {
				calls++
				return []byte("ab"), nil
			}, &budget)
			if calls != 2 || (err != nil) != tc.bad {
				t.Fatal("preflight did not count repeated references", calls, err)
			}
			if tc.bad {
				if !reflect.DeepEqual(got, original) || budget != tc.budget {
					t.Fatal("failed preflight materialized partial text or spent budget", got, budget)
				}
			} else if got.InstructionText != "p\nab\nab\n" || budget != 0 {
				t.Fatal("exact expansion or newline semantics changed", got, budget)
			}
		})
	}
	// No large data: a two-byte resource and five-byte budget reject on the
	// second read, before the one builder allocation following the entire loop.
	budget := int64(5)
	calls := 0
	original := Agent{Instructions: make([]string, 4096)}
	got, err := loadRoleInstructions(t.Context(), original, func(string) ([]byte, error) { calls++; return []byte("ab"), nil }, &budget)
	if err == nil || calls != 2 || got.InstructionText != "" || budget != 5 {
		t.Fatal("repeated references bypassed preallocation bound", got, calls, budget, err)
	}
}

func TestRoleInstructionExpansionSharesBudgetAndCancellation(t *testing.T) {
	budget := int64(3)
	read := func(string) ([]byte, error) { return []byte("ab"), nil }
	role := Agent{Instructions: []string{"same"}}
	first, err := loadRoleInstructions(t.Context(), role, read, &budget)
	if err != nil || first.InstructionText != "ab\n" || budget != 0 {
		t.Fatal(first, budget, err)
	}
	if _, err := loadRoleInstructions(t.Context(), role, read, &budget); err == nil {
		t.Fatal("next role escaped the shared expansion budget")
	}
	for _, count := range []int{1, 2} {
		ctx, cancel := context.WithCancel(t.Context())
		budget = 6
		calls := 0
		role.Instructions = make([]string, count)
		got, err := loadRoleInstructions(ctx, role, func(string) ([]byte, error) { calls++; cancel(); return []byte("ab"), nil }, &budget)
		cancel()
		if !errors.Is(err, context.Canceled) || calls != 1 || got.InstructionText != "" || budget != 6 {
			t.Fatal("cancellation reached expansion or mutated state", got, calls, budget, err)
		}
	}
}

func TestLoadConfigRetainsBoundedInstructionExpansion(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "role.md"), []byte("ab"), 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "agents.yml")
	if err := os.WriteFile(file, []byte("agents: {reader: {provider: claude-sdk, bridge: bridge.mjs, authentication: {mode: native}, instructions: [role.md, role.md]}}"), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := LoadConfig(file)
	if err != nil || config.Agents["reader"].InstructionText != "ab\nab\n" {
		t.Fatal("file loader changed bounded duplicate-reference semantics", config, err)
	}
	budget := int64(32 << 20)
	if _, err := loadRoleInstructions(t.Context(), Agent{Instructions: []string{"large"}}, func(string) ([]byte, error) { return []byte(strings.Repeat("x", (1<<20)+1)), nil }, &budget); err == nil || !strings.Contains(err.Error(), "resource exceeds 1 MiB") {
		t.Fatal("individual resource bound changed", err)
	}
}
