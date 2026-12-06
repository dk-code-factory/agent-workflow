package clirunner

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestCodexSkillRefusalPreservesExactNativeNotification(t *testing.T) {
	req := codexSkillFixture(t)
	frame := codexSkillFrame(t, req)
	frame["item"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] = "different original native fragment"
	raw, err := json.MarshalIndent(frame, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n') // Whitespace is part of the exact received Params bytes.
	original := append([]byte(nil), raw...)
	baseline, baselineErr := codexSkillObservation(req, "original-session", "original-turn", raw)
	if baseline != nil || baselineErr == nil || baselineErr.Error() != "native skill fragment differs from admitted identity or bytes" {
		t.Fatal("original guard no longer rejects", baseline, baselineErr)
	}
	result := workflows.SessionResult{SessionID: "original-session", Outputs: map[string]any{"text": "", "sentinel": "retained"}}
	observation, actualErr := codexSkillObservationWithDiagnostics(req, "original-session", "original-turn", raw, &result)
	if observation != nil || actualErr == nil || actualErr.Error() != baselineErr.Error() || result.Status != "" || result.Outputs["sentinel"] != "retained" {
		t.Fatal("diagnostic changed refusal", observation, actualErr, result)
	}
	diagnostic, ok := result.Outputs[codexSkillRefusalKey].(map[string]any)
	digest := sha256.Sum256(raw)
	if !ok || diagnostic["raw"] != string(original) || diagnostic["bytes"] != len(original) || diagnostic["sha256"] != hex.EncodeToString(digest[:]) || diagnostic["raw_retained"] != true || diagnostic["execution_authority"] != "none" || diagnostic["scope"] != "notification.params" {
		t.Fatal("exact original refused notification missing", diagnostic)
	}
	raw[0] = 'x'
	if diagnostic["raw"] != string(original) {
		t.Fatal("diagnostic aliases caller bytes")
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var restored workflows.SessionResult
	if json.Unmarshal(encoded, &restored) != nil {
		t.Fatal("diagnostic failed ordinary JSON roundtrip")
	}
	saved := restored.Outputs[codexSkillRefusalKey].(map[string]any)
	if saved["raw"] != string(original) {
		t.Fatal("journal JSON changed exact Params bytes")
	}
}

func TestCodexSkillSuccessAndUnselectedMessagesHaveNoRefusalDiagnostic(t *testing.T) {
	req := codexSkillFixture(t)
	for _, selected := range []bool{true, false} {
		frame := codexSkillFrame(t, req)
		if !selected {
			delete(frame["item"].(map[string]any), "internal_chat_message_metadata_passthrough")
		}
		raw, _ := json.Marshal(frame)
		result := workflows.SessionResult{Outputs: map[string]any{"sentinel": "unchanged"}}
		before := map[string]any{"sentinel": "unchanged"}
		observation, err := codexSkillObservationWithDiagnostics(req, "original-session", "original-turn", raw, &result)
		if err != nil || (observation != nil) != selected || !reflect.DeepEqual(result.Outputs, before) {
			t.Fatal("successful/unselected path changed", selected, observation, err, result)
		}
	}
}

func TestCodexSkillRefusalDiagnosticsUseExistingFrameBound(t *testing.T) {
	for _, raw := range []json.RawMessage{bytes.Repeat([]byte("x"), maxOutput+1), {0xff}} {
		var result workflows.SessionResult
		observation, err := codexSkillObservationWithDiagnostics(workflows.SessionRequest{}, "", "", raw, &result)
		diagnostic, ok := result.Outputs[codexSkillRefusalKey].(map[string]any)
		if err == nil || observation != nil || !ok || diagnostic["raw_retained"] != false || diagnostic["bytes"] != len(raw) || diagnostic["sha256"] == "" {
			t.Fatal("unbounded or invalidUTF8 diagnostic retained", err, diagnostic)
		}
		if _, present := diagnostic["raw"]; present {
			t.Fatal("unexpected raw beyond existing frame bound")
		}
	}
	// The raw value is an ordinary string so existing worker redaction can inspect
	// its contents. It is never hidden in opaque/base64 native evidence.
	var result workflows.SessionResult
	raw := json.RawMessage(`{"item":{"internal_chat_message_metadata_passthrough":{"content_item_kinds":["skills.selected_skill_instructions"]}},"native_text":"synthetic-refusal-marker"}`)
	_, _ = codexSkillObservationWithDiagnostics(workflows.SessionRequest{}, "", "", raw, &result)
	diagnostic := result.Outputs[codexSkillRefusalKey].(map[string]any)
	text, ok := diagnostic["raw"].(string)
	if !ok || !strings.Contains(text, "synthetic-refusal-marker") {
		t.Fatal("diagnostic is not visible to ordinary output redaction")
	}
}

func TestCodexSkillRefusalRawUsesRealSecretRedactor(t *testing.T) {
	raw := json.RawMessage(`{"item":{"internal_chat_message_metadata_passthrough":{"content_item_kinds":["skills.selected_skill_instructions"]}},"native_text":"synthetic-owned-secret-139"}`)
	var result workflows.SessionResult
	_, err := codexSkillObservationWithDiagnostics(workflows.SessionRequest{}, "", "", raw, &result)
	if err == nil {
		t.Fatal("expected original refusal")
	}
	diagnostic := result.Outputs[codexSkillRefusalKey].(map[string]any)
	text := diagnostic["raw"].(string)
	// Exercise the actual exported wrapper around the worker's recursive
	// redactor with an actual typed SessionResult, not a scripted sanitizer.
	// A redacted raw value cannot claim equality with its original byte SHA.
	redactedResult, ok := workflows.RedactValue(result, map[string]string{"FIXTURE_SECRET": "synthetic-owned-secret-139"}).(map[string]any)
	if !ok {
		t.Fatal("typed native result did not normalize through actual redactor")
	}
	outputs, ok := redactedResult["outputs"].(map[string]any)
	if !ok {
		t.Fatal("redacted native outputs absent")
	}
	redactedDiagnostic, ok := outputs[codexSkillRefusalKey].(map[string]any)
	if !ok {
		t.Fatal("redacted native refusal absent")
	}
	redacted, ok := redactedDiagnostic["raw"].(string)
	if !ok || !strings.Contains(text, "synthetic-owned-secret-139") {
		t.Fatal("raw diagnostic is not an ordinary string")
	}
	if strings.Contains(redacted, "synthetic-owned-secret-139") || !strings.Contains(redacted, "[REDACTED]") {
		t.Fatal("diagnostic raw string escaped actual secret redactor")
	}
	if diagnostic["sha256"] != func() string { digest := sha256.Sum256(raw); return hex.EncodeToString(digest[:]) }() {
		t.Fatal("refusal diagnostic lost original raw identity")
	}
}
