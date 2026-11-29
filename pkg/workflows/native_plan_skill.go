package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// NativePlanSkill associates one declared entry input with a captured directory.
// Prefix is a canonical source prefix, never a path to open on the host.
// Package resolution and source discovery are outside this memory-only API.
type NativePlanSkill struct {
	Input  string `json:"input"`
	Prefix string `json:"prefix"`
}

type NativePlanSelection struct {
	Classification string            `json:"classification"`
	Inputs         map[string]any    `json:"inputs"`
	Skills         []NativePlanSkill `json:"skills"`
	Workspace      string            `json:"workspace"`
}

// This conservative guard rejects common credential literals before public
// identities. It cannot establish that arbitrary text is nonsecret; explicit
// classification remains required. Inspection never resolves credential refs.
var nativePlanCredential = regexp.MustCompile(`(?i)(sk-(?:ant-)?[a-z0-9_-]{16,}|gh[pousr]_[a-z0-9]{16,}|github_pat_[a-z0-9_]{16,}|-----BEGIN (?:RSA |EC |OPENSSH )?PRIVATE KEY-----|bearer[ \t]+[a-z0-9._~-]{12,})`)

func nativePlanCredentialMaterial(value any) bool {
	raw, err := json.Marshal(value)
	return err != nil || nativePlanCredential.Match(raw)
}

// Reject non-JSON Go objects before encoding: a custom Marshaler is executable
// application code and must never enter this captured-input inspection path.
func nativePlanInputBounds(value any, depth int, budget *int) bool {
	*budget -= 1
	if depth > 64 || *budget < 0 {
		return false
	}
	switch value := value.(type) {
	case nil, bool, float64, float32, int, int64, int32, uint, uint64, uint32:
		return true
	case string:
		*budget -= len(value)
	case json.Number:
		*budget -= len(value)
	case map[string]any:
		for name, item := range value {
			*budget -= len(name)
			if !nativePlanInputBounds(item, depth+1, budget) {
				return false
			}
		}
	case []any:
		for _, item := range value {
			if !nativePlanInputBounds(item, depth+1, budget) {
				return false
			}
		}
	default:
		return false
	}
	return *budget >= 0
}

func nativePlanSelection(options []NativePlanSelection) (NativePlanSelection, error) {
	var selection NativePlanSelection
	if len(options) > 1 {
		return selection, fmt.Errorf("invalid_input_selection")
	}
	if len(options) == 0 {
		return selection, nil
	}
	selection = options[0]
	if (selection.Inputs != nil || len(selection.Skills) != 0) && selection.Classification != "nonsecret" {
		return NativePlanSelection{}, fmt.Errorf("input_identity_unverified")
	}
	budget := (1 << 20) - len(selection.Workspace)
	if len(selection.Skills) > 128 {
		return NativePlanSelection{}, fmt.Errorf("invalid_input_selection")
	}
	for _, skill := range selection.Skills {
		budget -= len(skill.Input) + len(skill.Prefix)
	}
	if !nativePlanInputBounds(selection.Inputs, 0, &budget) {
		return NativePlanSelection{}, fmt.Errorf("invalid_input_selection")
	}
	raw, err := json.Marshal(selection)
	if err != nil || len(raw) > 1<<20 || len(selection.Skills) > 128 {
		return NativePlanSelection{}, fmt.Errorf("invalid_input_selection")
	}
	if nativePlanCredentialMaterial(selection) {
		return NativePlanSelection{}, fmt.Errorf("input_identity_unverified")
	}
	if err := decodeJSONWithNumbers(raw, &selection); err != nil {
		return NativePlanSelection{}, fmt.Errorf("invalid_input_selection")
	}
	return selection, nil
}

func capturedPlanSkills(ctx context.Context, w *Workflow, inputs map[string]any, sources []NativePlanSource, selection NativePlanSelection) (map[string]*SkillSource, error) {
	out := map[string]*SkillSource{}
	for _, capture := range selection.Skills {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("canceled")
		}
		prefix, err := assetPath(capture.Prefix)
		if err != nil || prefix != capture.Prefix || prefix == "." || out[capture.Input] != nil || w.On.WorkflowCall == nil || w.On.WorkflowCall.Inputs[capture.Input].Type != "skill" {
			return nil, fmt.Errorf("invalid_skill_capture")
		}
		var reference SkillReference
		if err := decodeSkillValue(inputs[capture.Input], &reference); err != nil || reference.Directory == "" || reference.Package != nil || !path.IsAbs(reference.Directory) || path.Clean(reference.Directory) != reference.Directory || strings.ContainsAny(reference.Directory, "\x00\\") || containsExpression(reference.Directory) {
			return nil, fmt.Errorf("unresolved_skill_reference")
		}
		var entries []AssetInput
		var name string
		for _, source := range sources {
			if !strings.HasPrefix(source.Input.Path, prefix+"/") {
				continue
			}
			entry := source.Input
			entry.Path = strings.TrimPrefix(entry.Path, prefix+"/")
			if entry.Path == "SKILL.md" {
				name, err = ParseSkillMetadata(entry.Data)
				if err != nil {
					return nil, fmt.Errorf("invalid_skill_capture")
				}
			}
			entries = append(entries, entry)
		}
		if name == "" {
			return nil, fmt.Errorf("missing_skill_capture")
		}
		for i := range entries {
			entries[i].Path = "skills/" + name + "/" + entries[i].Path
		}
		digest, err := skillSourceDigest(entries)
		if err != nil {
			return nil, fmt.Errorf("invalid_skill_capture")
		}
		source, err := NewSkillSource(name, "skills/"+name+"/SKILL.md", digest, entries)
		if err != nil {
			return nil, fmt.Errorf("invalid_skill_capture")
		}
		out[capture.Input] = source
	}
	return out, nil
}

func nativePlanSkill(ctx context.Context, w *Workflow, step Step, task NativePlanTask, sources map[string]*SkillSource, inputs map[string]any, workspace string) (*SkillInvocation, error) {
	selection, err := parseSkillSelection(step.With["skill"])
	if err != nil || selection == nil || w.On.WorkflowCall == nil || w.On.WorkflowCall.Inputs[selection.Input].Type != "skill" {
		return nil, fmt.Errorf("invalid_skill_selection")
	}
	source := sources[selection.Input]
	if source == nil {
		return nil, fmt.Errorf("missing_skill_capture")
	}
	entries, err := projectSkillAssets(source, selection)
	if err != nil {
		return nil, fmt.Errorf("invalid_skill_resources")
	}
	bundle, _, _, err := describeAssetSource(ctx, entries)
	if err != nil {
		return nil, fmt.Errorf("invalid_skill_resources")
	}
	// Captured inspection has a declared workspace identity, never an ambient CWD.
	if !path.IsAbs(workspace) || path.Clean(workspace) != workspace {
		return nil, fmt.Errorf("invalid_workspace_identity")
	}
	step.Definition = task.Definition
	plan, err := buildSkillInvocationWithContract(step, skillBinding(source, bundle), selection, expressionContext{Inputs: inputs}, func() (string, error) {
		if task.Workspace != "" {
			if path.IsAbs(task.Workspace) {
				return path.Clean(task.Workspace), nil
			}
			return path.Join(workspace, task.Workspace), nil
		}
		return workspace, nil
	}, func() (*AgentOutputContract, error) { return task.Output, nil })
	if err != nil {
		return nil, fmt.Errorf("invalid_skill_controls")
	}
	return plan, nil
}
