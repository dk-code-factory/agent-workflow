package clirunner

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestClaudeSelectedInitRefusalUsesActualTypedSecretRedactor(t *testing.T) {
	raw := `{"version":1,"kind":"claude-selected-init-refusal-v1","raw":"{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"original-session\",\"untrusted\":\"synthetic-owned-secret-271\"}","sha256":"original_unredacted_identity"}`
	result := workflows.SessionResult{Status: workflows.RunStatusFailed, Outputs: map[string]any{"native_selected_init_refusal_diagnostic": raw}}
	redacted, ok := workflows.RedactValue(result, map[string]string{"FIXTURE_SECRET": "synthetic-owned-secret-271"}).(map[string]any)
	if !ok {
		t.Fatal("typed native result redactor unavailable")
	}
	outputs, ok := redacted["outputs"].(map[string]any)
	if !ok {
		t.Fatal("typed outputs missing")
	}
	text, ok := outputs["native_selected_init_refusal_diagnostic"].(string)
	if !ok || strings.Contains(text, "synthetic-owned-secret-271") || !strings.Contains(text, "[REDACTED]") {
		t.Fatal("ordinary diagnostic escaped real redactor")
	}
	if !json.Valid([]byte(text)) {
		t.Fatal("redacted ordinary output lost JSON shape")
	}
	if result.Outputs["native_selected_init_refusal_diagnostic"] != raw {
		t.Fatal("redaction mutated original evidence")
	}
}
