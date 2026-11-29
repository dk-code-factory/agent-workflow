package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

const fixtureChildProfile = "fixture-local-claude-one-read-child-v1"

var fixtureChildName = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)

func validFixtureSkillProfile(provider, profile string) bool {
	return profile != "" && (profile == fixtureSkillProfile(provider) || provider == "claude-sdk" && profile == fixtureChildProfile)
}

func fixtureSkillConfig(provider, profile string) clirunner.Config {
	config := fixtureConfig(provider)
	if provider == "claude-sdk" && profile == fixtureChildProfile {
		role := config.Agents["claude"]
		role.Tools = []string{"Read"}
		config.Agents["claude"] = role
	}
	return config
}

func admitFixtureChild(plan *workflows.SkillInvocation) (*workflows.SkillInvocation, error) {
	if plan.Model != "claude-sonnet-4-6" || plan.Effort != "" || len(plan.Children) != 1 {
		return nil, fmt.Errorf("fixture child requires exact Sonnet4.6 and one foreground Read child")
	}
	child := plan.Children[0]
	if !fixtureChildName.MatchString(child.Name) || len(child.Name) > 48 || child.Type != "aw-child-"+child.Name || child.Prompt == "" || child.Description == "" || len(child.Description) > 512 || child.Model != plan.Model || child.Background || child.MaxTurns != 2 || child.MaxCalls != 1 || !slices.Equal(child.Tools, []string{"Read"}) || len(child.Resources) == 0 {
		return nil, fmt.Errorf("fixture child controls differ from the admitted foreground Read profile")
	}
	seen := map[string]bool{}
	for _, resource := range child.Resources {
		allowed := false
		for _, parent := range plan.Resources {
			allowed = allowed || resource == parent || strings.HasPrefix(resource, parent+"/")
		}
		if !allowed || seen[resource] || !fixtureChildResource(plan, resource) {
			return nil, fmt.Errorf("fixture child resource exceeds original retained parent authority")
		}
		seen[resource] = true
	}
	copy, err := copyFixtureSkill(plan)
	if err != nil {
		return nil, err
	}
	copy.Profile, copy.ContinuationRequiresEvidence = fixtureChildProfile, true
	copy.ResolvedEffort, copy.Children[0].Effort, copy.EffectiveTools = "high", "high", []string{"Read"}
	if plan.Profile != "" && !reflect.DeepEqual(plan, copy) || plan.Profile == "" && (plan.ContinuationRequiresEvidence || plan.ResolvedEffort != "" || child.Effort != "" || len(plan.EffectiveTools) != 0) {
		return nil, fmt.Errorf("retained fixture child profile or resolved controls changed")
	}
	return copy, nil
}

func fixtureChildResource(plan *workflows.SkillInvocation, resource string) bool {
	if plan == nil || plan.Binding.Assets == nil {
		return false
	}
	if resource == "." || resource == ".." || strings.HasPrefix(resource, "../") || path.IsAbs(resource) || path.Clean(resource) != resource || strings.Contains(resource, "\\") {
		return false
	}
	for _, entry := range plan.Binding.Assets.Entries {
		if entry.Path == path.Join(path.Dir(plan.Binding.Entry), resource) && entry.Kind == "file" {
			return true
		}
	}
	return false
}

type FixtureChildObservation struct {
	Key           string         `yaml:"key"`
	Kind          string         `yaml:"kind"`
	Session       string         `yaml:"session"`
	ParentCallID  string         `yaml:"parent-call-id"`
	ChildID       string         `yaml:"child-id,omitempty"`
	Name          string         `yaml:"name"`
	Type          string         `yaml:"type"`
	Raw           map[string]any `yaml:"raw"`
	ParentMessage map[string]any `yaml:"parent-message,omitempty"`
}

type FixtureChildRead struct {
	Resource    string                  `yaml:"resource"`
	Observation FixtureChildObservation `yaml:"observation"`
}

type FixtureSkillChildEvent struct {
	Authorize    *FixtureChildObservation `yaml:"authorize,omitempty"`
	Observe      *FixtureChildObservation `yaml:"observe,omitempty"`
	RetainedRead *FixtureChildRead        `yaml:"retained-read,omitempty"`
	Terminal     *FixtureChildTerminal    `yaml:"terminal,omitempty"`
}

type FixtureChildTerminal struct {
	Session string         `yaml:"session"`
	Raw     map[string]any `yaml:"raw"`
}

func fixtureChildEventNodes(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind != yaml.SequenceNode {
		return fmt.Errorf("skill-child-events requires a sequence")
	}
	var observation func(*yaml.Node) error
	observation = func(n *yaml.Node) error {
		if n.Kind != yaml.MappingNode {
			return fmt.Errorf("child observations require mappings")
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, value := n.Content[i].Value, n.Content[i+1]
			if key == "raw" || key == "parent-message" {
				if value.Kind != yaml.MappingNode {
					return fmt.Errorf("child raw and parent-message require mappings")
				}
				if err := fixtureSkillRawNode(value); err != nil {
					return err
				}
			} else if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
				return fmt.Errorf("child observation identities require YAML strings")
			}
		}
		return nil
	}
	for _, event := range node.Content {
		if event.Kind != yaml.MappingNode || len(event.Content) != 2 || event.Content[1].Kind != yaml.MappingNode {
			return fmt.Errorf("child events require exactly one nonnull mapping variant")
		}
		if event.Content[0].Value != "retained-read" {
			if err := observation(event.Content[1]); err != nil {
				return err
			}
			continue
		}
		fields := event.Content[1].Content
		for i := 0; i+1 < len(fields); i += 2 {
			if fields[i].Value == "observation" {
				if err := observation(fields[i+1]); err != nil {
					return err
				}
			} else if fields[i+1].Kind != yaml.ScalarNode || fields[i+1].Tag != "!!str" {
				return fmt.Errorf("retained-read resource requires a YAML string")
			}
		}
	}
	return nil
}

func validateFixtureChildEvents(c FixtureCase, op FixtureOperation) error {
	if op.SkillChildEvents != nil && (c.SkillProfile != fixtureChildProfile || op.Uses != "agent/run" || op.Phase != "" && op.Phase != "execute") {
		return fmt.Errorf("skill-child-events require explicit child profile and agent/run execute")
	}
	if len(op.SkillEvents)+len(op.SkillChildEvents) > workflows.MaxSkillObservations {
		return fmt.Errorf("combined skill observations exceed retention limit")
	}
	if c.SkillProfile == fixtureChildProfile {
		for _, key := range []string{"usage", "cost_usd", "usage_counter_basis", "usage_incomplete", "provider", "model", "session_id", "native_child_result", "native_parent_usage", "native_model_usage"} {
			if _, exists := op.Result[key]; exists {
				return fmt.Errorf("child accounting metadata must come from its observed terminal")
			}
		}
	}
	for _, event := range op.SkillChildEvents {
		count, o := 0, event.Observe
		if event.Terminal != nil {
			count++
			o = &FixtureChildObservation{Session: event.Terminal.Session, Raw: event.Terminal.Raw}
			if len(op.SkillChildEvents) != 1 || len(op.SkillEvents) != 0 || o.Session == "" {
				return fmt.Errorf("child continuation terminal requires one accounting event without replayed evidence")
			}
		}
		if event.Observe != nil {
			count++
		}
		if event.Authorize != nil {
			count++
			o = event.Authorize
		}
		if event.RetainedRead != nil {
			count++
			o = &event.RetainedRead.Observation
		}
		if count != 1 || o.Raw == nil || event.Authorize != nil && o.Kind != "permit" || event.Observe != nil && !slices.Contains([]string{"start", "stop", "message", "task", "result", "failed_result", "parent_terminal"}, o.Kind) || event.RetainedRead != nil && (o.Kind != "message" || event.RetainedRead.Resource == "") {
			return fmt.Errorf("invalid child event variant, kind or explicit raw mapping")
		}
		if event.Observe != nil && o.Kind == "message" && o.Raw["type"] == "user" {
			for _, block := range fixtureArray(fixtureObject(o.Raw["message"])["content"]) {
				if fixtureObject(block)["type"] == "tool_result" {
					return fmt.Errorf("child Read results require explicit retained-read")
				}
			}
		}
		for _, value := range []map[string]any{o.Raw, o.ParentMessage} {
			if data, err := json.Marshal(value); err != nil || len(data) > workflows.MaxSkillEvidenceBytes {
				return fmt.Errorf("child raw data must be JSON representable")
			}
		}
	}
	return nil
}

func (o FixtureChildObservation) bound(session string) (workflows.SkillChildObservation, map[string]any, error) {
	// Copy raw input before substituting only the three documented identity slots.
	encoded, err := json.Marshal(o.Raw)
	if err != nil {
		return workflows.SkillChildObservation{}, nil, err
	}
	var raw map[string]any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err = decoder.Decode(&raw); err != nil {
		return workflows.SkillChildObservation{}, nil, err
	}
	if o.Session == "current" {
		o.Session = session
	}
	if raw["session_id"] == "current" {
		raw["session_id"] = session
	}
	parent := cloneFixtureMap(o.ParentMessage)
	if parent["session_id"] == "current" {
		parent["session_id"] = session
	}
	rawJSON, err := json.Marshal(raw)
	parentJSON, parentErr := json.Marshal(parent)
	return workflows.SkillChildObservation{Key: o.Key, Kind: o.Kind, SessionID: o.Session, ParentCallID: o.ParentCallID, ChildID: o.ChildID, Name: o.Name, Type: o.Type, Raw: rawJSON, ParentMessage: parentJSON}, raw, errors.Join(err, parentErr)
}

func cloneFixtureMap(value map[string]any) map[string]any {
	out := make(map[string]any, len(value))
	for key, item := range value {
		out[key] = item
	}
	return out
}

func fixtureObject(value any) map[string]any { object, _ := value.(map[string]any); return object }
func fixtureArray(value any) []any           { array, _ := value.([]any); return array }

func fixtureRetainedRead(q workflows.SessionRequest, resource string) ([]byte, error) {
	if q.Skill == nil || len(q.Skill.Children) != 1 || !slices.Contains(q.Skill.Children[0].Resources, resource) || !fixtureChildResource(q.Skill, resource) || !filepath.IsAbs(q.SkillRoot) {
		return nil, fmt.Errorf("fixture child Read exceeds retained resources")
	}
	root, err := os.OpenRoot(q.SkillRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	name := path.Join(path.Dir(q.Skill.Binding.Entry), resource)
	for prefix := name; prefix != "."; prefix = path.Dir(prefix) {
		info, err := root.Lstat(prefix)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || prefix == name && !info.Mode().IsRegular() || prefix != name && !info.IsDir() {
			return nil, fmt.Errorf("fixture child retained resource has a missing, nonregular or symlink path")
		}
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, workflows.MaxSkillEncodedInstructionBytes+1))
	if err != nil || len(data) > workflows.MaxSkillEncodedInstructionBytes || !utf8.Valid(data) {
		return nil, fmt.Errorf("fixture child retained Read exceeds its bounded file")
	}
	sum := sha256.Sum256(data)
	for _, entry := range q.Skill.Binding.Assets.Entries {
		if entry.Path == name && entry.Kind == "file" && entry.SHA256 == hex.EncodeToString(sum[:]) {
			return data, nil
		}
	}
	return nil, fmt.Errorf("fixture child Read differs from admitted bytes")
}

func (f *fixtureNative) emitChildEvents(ctx context.Context, q workflows.SessionRequest, session string, events []FixtureSkillChildEvent, emit func(workflows.ProviderEvent)) (map[string]any, error) {
	outputs := map[string]any{"usage_incomplete": true}
	if q.Skill == nil || len(q.Skill.Children) != 1 || q.Skill.Profile != fixtureChildProfile || q.AuthorizeSkillChild == nil || q.ObserveUsage == nil {
		return outputs, fmt.Errorf("fixture child requires original admitted authorization and usage callbacks")
	}
	encoded, sizeErr := json.Marshal(events)
	if sizeErr != nil || len(encoded) > workflows.MaxSkillEvidenceBytes || len(events) > workflows.MaxSkillObservations {
		return outputs, f.ports.fail(fmt.Errorf("fixture child events exceed evidence bounds"))
	}
	reads := map[string]string{}
	authorized, terminal := false, false
	completedReads := 0
	for index, event := range events {
		if err := ctx.Err(); err != nil {
			return outputs, err
		}
		if event.Terminal != nil {
			o := FixtureChildObservation{Session: event.Terminal.Session, Raw: event.Terminal.Raw}
			bound, raw, err := o.bound(session)
			if err != nil || len(events) != 1 || event.Authorize != nil || event.Observe != nil || event.RetainedRead != nil || q.SessionID == "" || q.SessionID != session || bound.SessionID != session || raw["session_id"] != session || q.SkillEvidence == nil || q.SkillEvidence.Complete(q.Skill) != nil {
				return outputs, fmt.Errorf("child continuation terminal requires complete original evidence and the same retained session")
			}
			outputs, err = fixtureChildTerminalUsage(ctx, q, session, "continuation", raw, false)
			return outputs, errors.Join(err, ctx.Err())
		}
		o := event.Observe
		if event.Authorize != nil {
			o = event.Authorize
		} else if event.RetainedRead != nil {
			o = &event.RetainedRead.Observation
		}
		if o == nil {
			return outputs, f.ports.fail(fmt.Errorf("missing fixture child event variant"))
		}
		observation, raw, err := o.bound(session)
		if err != nil {
			return outputs, f.ports.fail(err)
		}
		if event.Authorize != nil {
			if err = q.AuthorizeSkillChild(ctx, observation); err != nil {
				return outputs, err
			}
			authorized = true
		} else {
			if !authorized {
				return outputs, fmt.Errorf("fixture child event precedes durable authorization")
			}
			if event.RetainedRead != nil {
				blocks := fixtureArray(fixtureObject(raw["message"])["content"])
				if len(blocks) != 1 || raw["type"] != "user" || fixtureObject(blocks[0])["type"] != "tool_result" || reads[fmt.Sprint(fixtureObject(blocks[0])["tool_use_id"])] != event.RetainedRead.Resource || fixtureObject(blocks[0])["content"] != nil {
					return outputs, fmt.Errorf("retained-read requires one original Read result with empty content")
				}
				data, err := fixtureRetainedRead(q, event.RetainedRead.Resource)
				if err != nil {
					return outputs, err
				}
				fixtureObject(blocks[0])["content"] = string(data)
				completedReads++
				observation.Raw, _ = json.Marshal(raw)
			}
			encoded, _ := json.Marshal(observation)
			var data map[string]any
			decoder := json.NewDecoder(bytes.NewReader(encoded))
			decoder.UseNumber()
			if err := decoder.Decode(&data); err != nil {
				return outputs, f.ports.fail(err)
			}
			emit(workflows.ProviderEvent{Type: "skill_child_evidence", SessionID: session, Data: data})
			if err := ctx.Err(); err != nil {
				return outputs, err
			}
			if observation.Kind == "message" && raw["type"] == "assistant" {
				for _, block := range fixtureArray(fixtureObject(raw["message"])["content"]) {
					call := fixtureObject(block)
					if call["type"] == "tool_use" && call["name"] == "Read" {
						reads[fmt.Sprint(call["id"])] = fmt.Sprint(fixtureObject(call["input"])["file_path"])
					}
				}
			}
			if observation.Kind == "parent_terminal" {
				terminal = true
				var usageErr error
				outputs, usageErr = fixtureChildTerminalUsage(ctx, q, session, observation.Key, raw, completedReads != 1 || index != len(events)-1)
				if usageErr != nil {
					return outputs, usageErr
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return outputs, err
		}
	}
	if !terminal {
		return outputs, fmt.Errorf("fixture child original accounting terminal is missing")
	}
	return outputs, nil
}

func fixtureChildTerminalUsage(ctx context.Context, q workflows.SessionRequest, session, key string, raw map[string]any, missingRead bool) (map[string]any, error) {
	parentErr := q.ObserveUsage(workflows.UsageUpdate{Key: "fixture-parent:" + key, Provider: "claude-sdk", Model: q.Skill.Model, SessionID: session, Usage: fixtureObject(raw["usage"]), Incomplete: true})
	if err := ctx.Err(); err != nil {
		return map[string]any{"usage_incomplete": true}, errors.Join(parentErr, err)
	}
	update, usageErr := workflows.SkillChildUsage(raw)
	if raw["subtype"] != "success" || raw["is_error"] != false {
		update.Incomplete = true
		usageErr = errors.Join(usageErr, fmt.Errorf("fixture child accounting terminal is not an explicit success"))
	}
	if missingRead {
		update.Incomplete = true
		usageErr = errors.Join(usageErr, fmt.Errorf("fixture child requires exactly one original retained Read and a final accounting terminal"))
	}
	usageErr = errors.Join(parentErr, usageErr, q.ObserveUsage(update))
	return map[string]any{"usage": update.Usage, "cost_usd": update.CostUSD, "usage_counter_basis": update.CounterBasis, "usage_incomplete": update.Incomplete, "provider": update.Provider, "model": update.Model, "session_id": update.SessionID}, errors.Join(usageErr, ctx.Err())
}
