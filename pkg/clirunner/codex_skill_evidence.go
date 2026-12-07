package clirunner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// The pinned native loader produces this user fragment with server-owned
// metadata (rust-v0.173.0 ext/skills/src/fragments.rs). A requested typed input,
// model report, analytics event or historical message is not this receipt.
func codexSkillObservation(req workflows.SessionRequest, session, turn string, raw json.RawMessage) (*workflows.SkillObservation, error) {
	var event struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Item     struct {
			Type    string `json:"type"`
			ID      string `json:"id"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Metadata struct {
				TurnID  string   `json:"turn_id"`
				Kinds   []string `json:"content_item_kinds"`
				Content []struct {
					Provenance struct {
						Type string `json:"type"`
					} `json:"provenance"`
				} `json:"content_item_metadata"`
			} `json:"internal_chat_message_metadata_passthrough"`
		} `json:"item"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return nil, fmt.Errorf("malformed native skill event: %w", err)
	}
	selected := false
	for _, kind := range event.Item.Metadata.Kinds {
		if kind == "skills.selected_skill_instructions" {
			selected = true
		}
	}
	if !selected {
		return nil, nil
	}
	item := event.Item
	if req.Skill == nil || event.ThreadID != session || event.TurnID != turn || item.Metadata.TurnID != turn || item.Type != "message" || item.ID == "" || item.Role != "user" || len(item.Content) != 1 || item.Content[0].Type != "input_text" || len(item.Metadata.Kinds) != 1 || len(item.Metadata.Content) != 1 || item.Metadata.Content[0].Provenance.Type != "skills" {
		return nil, fmt.Errorf("native skill event has mismatched identity or provenance")
	}
	entry := filepath.Join(req.SkillRoot, filepath.FromSlash(req.Skill.Binding.Entry))
	body, err := os.ReadFile(entry)
	if err != nil {
		return nil, fmt.Errorf("retained skill evidence bytes unavailable: %w", err)
	}
	digest := sha256.Sum256(body)
	bodyDigest := hex.EncodeToString(digest[:])
	verified := false
	assets, err := req.Skill.Binding.Assets.ManifestEntries()
	if err != nil {
		return nil, err
	}
	for _, asset := range assets {
		if asset.Path == req.Skill.Binding.Entry && asset.SHA256 == bodyDigest {
			verified = true
		}
	}
	if !verified {
		return nil, fmt.Errorf("retained skill evidence digest changed")
	}
	want := "<skill>\n<name>aw-" + req.Skill.Binding.Name + ":" + req.Skill.Binding.Name + "</name>\n<path>" + entry + "</path>\n" + string(body) + "\n</skill>"
	if item.Content[0].Text != want {
		return nil, fmt.Errorf("native skill fragment differs from admitted identity or bytes")
	}
	return &workflows.SkillObservation{Key: "consumption:" + item.ID, Kind: "consumption", SessionID: session, TurnID: turn, Name: req.Skill.Binding.Name, Arguments: req.Skill.Arguments, BodySHA256: bodyDigest, Raw: append(json.RawMessage(nil), raw...)}, nil
}

const codexSkillRefusalKey = "native_skill_refusal_diagnostic"

// A refusal diagnostic is provider output, never skill evidence or permission
// to continue. Keep the existing guard/error and emit no success observation.
// The exact rawResponseItem/completed Params string remains visible to ordinary
// worker secret redaction; encoding opaque/base64 bytes would bypass that path.
func codexSkillObservationWithDiagnostics(req workflows.SessionRequest, session, turn string, raw json.RawMessage, result *workflows.SessionResult) (*workflows.SkillObservation, error) {
	observation, err := codexSkillObservation(req, session, turn, raw)
	if err == nil || result == nil {
		return observation, err
	}
	digest := sha256.Sum256(raw)
	diagnostic := map[string]any{"version": 1, "kind": "codex-native-skill-refusal-v1", "method": "rawResponseItem/completed", "scope": "notification.params", "execution_authority": "none", "bytes": len(raw), "sha256": hex.EncodeToString(digest[:]), "raw_retained": false}
	// appRPC already caps each frame and the aggregate stream at maxOutput. The
	// same limit applies here; worker output retention/redaction is unchanged.
	if len(raw) <= maxOutput && utf8.Valid(raw) {
		diagnostic["raw"] = string(raw)
		diagnostic["raw_retained"] = true
	}
	if result.Outputs == nil {
		result.Outputs = map[string]any{}
	}
	result.Outputs[codexSkillRefusalKey] = diagnostic
	return observation, err
}
