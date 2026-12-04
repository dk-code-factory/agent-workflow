package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

const fixtureClaudeSkillProfile = "fixture-local-claude-skill-v1"
const fixtureCodexSkillProfile = "fixture-local-codex-skill-v1"

func fixtureSkillProfile(provider string) string {
	switch provider {
	case "claude-sdk":
		return fixtureClaudeSkillProfile
	case "", "codex-app-server":
		return fixtureCodexSkillProfile
	}
	return ""
}

// Synthetic profiles model structural restrictions without SDK discovery or
// native preflight. They attest fixture control flow, never provider support.
func (f *fixtureNative) AdmitSkillTask(plan *workflows.SkillInvocation) (*workflows.SkillInvocation, error) {
	provider := f.config.Agents[f.NativeTaskRole()].Provider
	if f.skillProfile == "" || !validFixtureSkillProfile(provider, f.skillProfile) || !reflect.DeepEqual(f.config, fixtureSkillConfig(provider, f.skillProfile)) {
		return nil, fmt.Errorf("selected skill requires an explicit compatible synthetic skill-profile")
	}
	if plan == nil || plan.Version != workflows.SkillAdmissionVersion || plan.Binding.Version != workflows.SkillAdmissionVersion || plan.Binding.Assets == nil || plan.Model == "" || !filepath.IsAbs(plan.Workspace) {
		return nil, fmt.Errorf("fixture skill requires a pinned model, workspace and admitted binding")
	}
	if f.skillProfile == fixtureChildProfile {
		return admitFixtureChild(plan)
	}
	if len(plan.Children) != 0 || plan.Effort != "" || plan.ResolvedEffort != "" || len(plan.EffectiveTools) != 0 || provider == "codex-app-server" && plan.Arguments != "" {
		return nil, fmt.Errorf("unsupported fixture skill child, effort, authority or Codex arguments")
	}
	if plan.Profile == "" && plan.ContinuationRequiresEvidence || plan.Profile != "" && (plan.Profile != f.skillProfile || !plan.ContinuationRequiresEvidence) {
		return nil, fmt.Errorf("retained fixture skill profile changed")
	}
	admitted, err := copyFixtureSkill(plan)
	if err != nil {
		return nil, err
	}
	admitted.Profile, admitted.ContinuationRequiresEvidence = f.skillProfile, true
	return admitted, nil
}

func copyFixtureSkill(plan *workflows.SkillInvocation) (*workflows.SkillInvocation, error) {
	// Own all retained slices and assets; admission must not rewrite its input.
	raw, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	var admitted workflows.SkillInvocation
	if err = json.Unmarshal(raw, &admitted); err != nil {
		return nil, err
	}
	return &admitted, nil
}

// These are boundary observations, separate from authored business results.
// Only session: current is substituted. Raw YAML must preserve JSON values,
// including numeric meaning and string object keys, before typed decoding.
type FixtureSkillEvent struct {
	Key        string         `yaml:"key"`
	Kind       string         `yaml:"kind"`
	Session    string         `yaml:"session"`
	TurnID     string         `yaml:"turn-id,omitempty"`
	CallID     string         `yaml:"call-id,omitempty"`
	Name       string         `yaml:"name"`
	Arguments  string         `yaml:"arguments,omitempty"`
	BodySHA256 string         `yaml:"body-sha256,omitempty"`
	Raw        map[string]any `yaml:"raw"`
}

// Summary fields come from durable workers, not scripted results or events.
type FixtureSkillState struct {
	Worker       string `json:"worker"`
	Session      string `json:"session"`
	Plan         string `json:"plan"`
	Profile      string `json:"profile"`
	SourceDigest string `json:"source-digest"`
	Observations int    `json:"observations"`
	Complete     bool   `json:"complete"`
}

func fixtureSkillEventNodes(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind != yaml.SequenceNode {
		return fmt.Errorf("skill-events requires a sequence")
	}
	for _, event := range node.Content {
		if event.Kind != yaml.MappingNode {
			return fmt.Errorf("skill-events entries require mappings")
		}
		for i := 0; i+1 < len(event.Content); i += 2 {
			name, value := event.Content[i].Value, event.Content[i+1]
			if name == "raw" {
				if value.Kind != yaml.MappingNode {
					return fmt.Errorf("skill-events raw requires a mapping")
				}
				if err := fixtureSkillRawNode(value); err != nil {
					return err
				}
			} else if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
				return fmt.Errorf("skill-events identity fields require YAML strings")
			}
		}
	}
	return nil
}

func fixtureSkillRawNode(node *yaml.Node) error {
	if err := fixtureJSONNode(node); err != nil {
		return fmt.Errorf("skill-events raw: %w", err)
	}
	return nil
}

func fixtureJSONNode(node *yaml.Node) error {
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
				return fmt.Errorf("fixture JSON requires YAML string object keys")
			}
			if err := fixtureJSONNode(node.Content[i+1]); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for _, value := range node.Content {
			if err := fixtureJSONNode(value); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		switch node.Tag {
		case "!!str", "!!bool", "!!null", "!!int", "!!float":
		default:
			return fmt.Errorf("fixture JSON requires JSON scalar types")
		}
		if node.Tag == "!!int" || node.Tag == "!!float" {
			var value any
			if err := node.Decode(&value); err != nil {
				return fmt.Errorf("fixture JSON requires JSON numbers")
			}
			encoded, err := json.Marshal(value)
			// Compare exact values, not float64 conversions: the YAML resolver
			// falls back to float64 even for integers overflowing uint64.
			literal := strings.ReplaceAll(node.Value, "_", "")
			authored, ok := new(big.Rat).SetString(literal)
			// Match yaml.v3's bounded integer resolution before float coercion,
			// including legacy octal on explicitly tagged float nodes.
			if integer, err := strconv.ParseInt(literal, 0, 64); err == nil {
				authored, ok = new(big.Rat).SetInt64(integer), true
			} else if integer, err := strconv.ParseUint(literal, 0, 64); err == nil {
				authored, ok = new(big.Rat).SetInt(new(big.Int).SetUint64(integer)), true
			}
			transported, valid := new(big.Rat).SetString(string(encoded))
			if err != nil || !ok || !valid || authored.Cmp(transported) != 0 {
				return fmt.Errorf("fixture JSON number changes value in JSON transport")
			}
		}
	default:
		return fmt.Errorf("fixture JSON requires JSON values")
	}
	return nil
}

func retainedSkillDigest(q workflows.SessionRequest) (string, error) {
	if q.Skill == nil || q.Skill.Binding.Assets == nil || !filepath.IsAbs(q.SkillRoot) {
		return "", fmt.Errorf("fixture consumption requires verified retained skill assets")
	}
	root, err := os.OpenRoot(q.SkillRoot)
	if err != nil {
		return "", err
	}
	defer root.Close()
	file, err := root.Open(q.Skill.Binding.Entry)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, workflows.MaxSkillEncodedInstructionBytes+1))
	if err != nil || len(data) > workflows.MaxSkillEncodedInstructionBytes {
		return "", fmt.Errorf("fixture consumption cannot read bounded retained entry: %v", err)
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	for _, entry := range q.Skill.Binding.Assets.Entries {
		if entry.Path == q.Skill.Binding.Entry && entry.Kind == "file" && entry.SHA256 == digest {
			return digest, nil
		}
	}
	return "", fmt.Errorf("fixture consumption differs from admitted skill bytes")
}

func (f *fixtureNative) emitSkillEvents(ctx context.Context, q workflows.SessionRequest, session string, events []FixtureSkillEvent, emit func(workflows.ProviderEvent)) error {
	if len(events) != 0 && q.Skill == nil {
		return f.ports.fail(fmt.Errorf("fixture skill events have no admitted selected skill"))
	}
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		identity := event.Session
		if identity == "current" {
			identity = session
		}
		digest := event.BodySHA256
		if event.Kind == "consumption" && digest == "retained-entry" {
			var err error
			digest, err = retainedSkillDigest(q)
			if err != nil {
				return f.ports.fail(err)
			}
		}
		raw, err := json.Marshal(event.Raw)
		if err != nil {
			return f.ports.fail(fmt.Errorf("fixture skill raw JSON: %w", err))
		}
		observation := workflows.SkillObservation{Key: event.Key, Kind: event.Kind, SessionID: identity, TurnID: event.TurnID, CallID: event.CallID, Name: event.Name, Arguments: event.Arguments, BodySHA256: digest, Raw: raw}
		encoded, err := json.Marshal(observation)
		if err != nil {
			return f.ports.fail(err)
		}
		var data map[string]any
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		if err = decoder.Decode(&data); err != nil {
			return f.ports.fail(err)
		}
		emit(workflows.ProviderEvent{Type: "skill_evidence", SessionID: session, Data: data})
		// Worker rejection cancels the turn synchronously; never emit later data.
		if err = ctx.Err(); err != nil {
			return err
		}
	}
	return ctx.Err()
}
