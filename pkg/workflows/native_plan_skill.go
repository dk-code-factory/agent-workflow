package workflows

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

// NativePlanSkill associates one declared entry input with a captured directory.
// Prefix is a canonical source prefix, never a path to open on the host.
// Package resolution and source discovery are outside this memory-only API.
type NativePlanSkill struct {
	Input  string `json:"input"`
	Prefix string `json:"prefix"`
}

type NativePlanSelection struct {
	NativeRole     string              `json:"native_role,omitempty"`
	Envelope       *NativePlanEnvelope `json:"envelope,omitempty"`
	Classification string              `json:"classification"`
	Inputs         map[string]any      `json:"inputs"`
	Skills         []NativePlanSkill   `json:"skills"`
	Workspace      string              `json:"workspace"`
}

// This conservative guard rejects common credential literals before public
// identities. It cannot establish that arbitrary text is nonsecret; explicit
// classification remains required. Inspection never resolves credential refs.
var nativeRoleNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

var nativePlanCredential = regexp.MustCompile(`(?i)(sk-(?:ant-)?[a-z0-9_-]{16,}|gh[pousr]_[a-z0-9]{16,}|github_pat_[a-z0-9_]{16,}|-----BEGIN (?:RSA |EC |OPENSSH )?PRIVATE KEY-----|bearer[ \t]+[a-z0-9._~-]{12,})`)

// This negative-only check is coupled to every alternative in nativePlanCredential.
// Re-prove these necessary conditions whenever that pattern changes. Only wholly
// ASCII text can skip the original regexp. The sk- branch requires sixteen token
// characters immediately after its prefix; ant- can count toward that minimum
// because the regexp's ant- segment is optional. Non-ASCII (including invalid
// UTF-8) always defers to the unchanged regexp on the whole string.
func nativePlanCredentialPossiblePrefix(value string) bool {
	// Every high byte preserves the original whole-string regexp path, including
	// Unicode simple folds and malformed UTF-8. These safe loads inspect all
	// bytes before applying the ASCII-only necessary conditions below.
	i := 0
	for ; len(value)-i >= 8; i += 8 {
		if binary.LittleEndian.Uint64([]byte(value[i:i+8]))&0x8080808080808080 != 0 {
			return true
		}
	}
	for ; i < len(value); i++ {
		if value[i] >= 128 {
			return true
		}
	}
	for start := 0; start < len(value); {
		offset := strings.IndexAny(value[start:], "-_bB")
		if offset < 0 {
			return false
		}
		i := start + offset
		start = i + 1
		switch value[i] {
		case '-':
			if i >= 2 && value[i-2]|0x20 == 's' && value[i-1]|0x20 == 'k' && len(value)-i-1 >= 16 {
				n := i + 1
				for ; n <= i+16; n++ {
					c := value[n]
					if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
						break
					}
				}
				if n == i+17 {
					return true
				}
			}
			if nativePlanCredentialASCIIPrefix(value[i:], "-----begin ") {
				return true
			}
		case '_':
			if i >= 3 && value[i-3]|0x20 == 'g' && value[i-2]|0x20 == 'h' {
				switch value[i-1] | 0x20 {
				case 'p', 'o', 'u', 's', 'r':
					return true
				}
			}
			if i >= 10 && nativePlanCredentialASCIIPrefix(value[i-10:], "github_pat_") {
				return true
			}
		case 'b', 'B':
			if nativePlanCredentialASCIIPrefix(value[i:], "bearer") {
				return true
			}
		}
	}
	return false
}

// value is ASCII here; pattern is the fixed lowercase necessary prefix. No
// Unicode normalization or positive credential decision belongs to this helper.
func nativePlanCredentialASCIIPrefix(value, pattern string) bool {
	if len(value) < len(pattern) {
		return false
	}
	for i := range pattern {
		c := value[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != pattern[i] {
			return false
		}
	}
	return true
}

func nativePlanCredentialMaterial(value any) bool {
	var inspect func(any, int) bool
	inspect = func(value any, depth int) bool {
		if depth > 64 {
			return true
		}
		switch value := value.(type) {
		case nil, bool, float64, float32, int, int64, int32, uint, uint64, uint32, json.Number:
			return false
		case string:
			return nativePlanCredentialPossiblePrefix(value) && nativePlanCredential.MatchString(value)
		case []string:
			for _, item := range value {
				if inspect(item, depth+1) {
					return true
				}
			}
		case []any:
			for _, item := range value {
				if inspect(item, depth+1) {
					return true
				}
			}
		case map[string]any:
			for key, item := range value {
				if inspect(key, depth+1) || inspect(item, depth+1) {
					return true
				}
			}
		case NativePlanSelection:
			if inspect(value.NativeRole, depth+1) || inspect(value.Workspace, depth+1) || inspect(value.Inputs, depth) {
				return true
			}
			for _, skill := range value.Skills {
				if inspect(skill.Input, depth+1) || inspect(skill.Prefix, depth+1) {
					return true
				}
			}
		default:
			return true
		}
		return false
	}
	return inspect(value, 0)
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
	budget := 1 << 20
	if len(selection.Skills) > 128 || len(selection.NativeRole) > 128 || selection.NativeRole != "" && !nativeRoleNamePattern.MatchString(selection.NativeRole) || !nativePlanInputBounds(selection.Classification, 0, &budget) || !nativePlanInputBounds(selection.Workspace, 0, &budget) {
		return NativePlanSelection{}, fmt.Errorf("invalid_input_selection")
	}
	for _, skill := range selection.Skills {
		if !nativePlanInputBounds(skill.Input, 0, &budget) || !nativePlanInputBounds(skill.Prefix, 0, &budget) {
			return NativePlanSelection{}, fmt.Errorf("invalid_input_selection")
		}
	}
	if !nativePlanInputBounds(selection.Inputs, 0, &budget) {
		return NativePlanSelection{}, fmt.Errorf("invalid_input_selection")
	}
	envelope, err := nativePlanEnvelopeValue(selection.Envelope)
	if err != nil {
		return NativePlanSelection{}, err
	}
	if envelope != nil && selection.Classification != "nonsecret" {
		return NativePlanSelection{}, fmt.Errorf("input_identity_unverified")
	}
	if !nativePlanInputBounds(envelope, 0, &budget) {
		return NativePlanSelection{}, fmt.Errorf("invalid_input_selection")
	}
	if nativePlanCredentialMaterial(selection) {
		return NativePlanSelection{}, fmt.Errorf("input_identity_unverified")
	}
	raw, err := json.Marshal(selection)
	if err != nil || len(raw) > 1<<20 || len(selection.Skills) > 128 {
		return NativePlanSelection{}, fmt.Errorf("invalid_input_selection")
	}
	// Decode into a fresh destination: decoding into selection would reuse the
	// caller's maps and slices, including the immutable capture on Record calls.
	var owned NativePlanSelection
	if err := decodeJSONWithNumbers(raw, &owned); err != nil {
		return NativePlanSelection{}, fmt.Errorf("invalid_input_selection")
	}
	return owned, nil
}

func capturedPlanSkills(ctx context.Context, w *Workflow, inputs map[string]any, sources []NativePlanSource, selection NativePlanSelection) (map[string]*SkillSource, error) {
	// Own original bytes once, independently of caller buffers and capture
	// aliases. Prefix views only borrow this request's private immutable data.
	owned := make([]NativePlanSource, len(sources))
	for i, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		owned[i] = source
		owned[i].Input.Data = bytes.Clone(source.Input.Data)
	}
	return capturedOwnedPlanSkills(ctx, w, inputs, owned, selection)
}

// The caller has already frozen/validated the source bytes. No views escape
// inspection except through detached controls and manifest hydration.
func capturedOwnedPlanSkills(ctx context.Context, w *Workflow, inputs map[string]any, owned []NativePlanSource, selection NativePlanSelection) (map[string]*SkillSource, error) {
	out := map[string]*SkillSource{}
	byPrefix := map[string]*SkillSource{}
	for _, capture := range selection.Skills {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		prefix, err := assetPath(capture.Prefix)
		if err != nil || prefix != capture.Prefix || prefix == "." || out[capture.Input] != nil || w.On.WorkflowCall == nil || w.On.WorkflowCall.Inputs[capture.Input].Type != "skill" {
			return nil, fmt.Errorf("invalid_skill_capture")
		}
		var reference SkillReference
		if err := decodeSkillValue(inputs[capture.Input], &reference); err != nil || reference.Directory == "" || reference.Package != nil || !path.IsAbs(reference.Directory) || path.Clean(reference.Directory) != reference.Directory || strings.ContainsAny(reference.Directory, "\x00\\") || containsExpression(reference.Directory) {
			return nil, fmt.Errorf("unresolved_skill_reference")
		}
		if source := byPrefix[prefix]; source != nil {
			out[capture.Input] = source
			continue
		}
		var entries []AssetInput
		var name string
		for _, source := range owned {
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
		// NewSkillSource remains an owning external constructor. These private
		// views already refer to owned bytes and must not copy them per alias.
		source := &SkillSource{Name: name, Entry: "skills/" + name + "/SKILL.md", SourceDigest: digest, ContentDigest: digest, Entries: entries}
		if err := validateSkillSource(source); err != nil {
			return nil, fmt.Errorf("invalid_skill_capture")
		}
		out[capture.Input] = source
		byPrefix[prefix] = source
	}
	return out, nil
}

func nativePlanSkill(ctx context.Context, w *Workflow, step Step, task NativePlanTask, sources map[string]*SkillSource, inputs map[string]any, workspace string, projections *nativePlanSkillProjections, textContexts ...*nativePlanSkillTextContext) (*SkillInvocation, error) {
	selection, err := parseSkillSelection(step.With["skill"])
	if err != nil || selection == nil || w.On.WorkflowCall == nil || w.On.WorkflowCall.Inputs[selection.Input].Type != "skill" {
		return nil, fmt.Errorf("invalid_skill_selection")
	}
	source := sources[selection.Input]
	if source == nil {
		return nil, fmt.Errorf("missing_skill_capture")
	}
	binding, err := projections.binding(ctx, source, selection)
	if err != nil {
		if contextfailure.InterruptionOnly(err) {
			return nil, err
		}
		return nil, fmt.Errorf("invalid_skill_resources")
	}
	// Captured inspection has a declared workspace identity, never an ambient CWD.
	if !path.IsAbs(workspace) || path.Clean(workspace) != workspace {
		return nil, fmt.Errorf("invalid_workspace_identity")
	}
	step.Definition = task.Definition
	ec := expressionContext{Inputs: inputs}
	if len(textContexts) != 0 {
		ec.skillText = textContexts[0]
	}
	plan, err := buildSkillInvocationWithContract(step, binding, selection, ec, func() (string, error) {
		text, err := skillInvocationWorkspaceText(step, ec)
		if err != nil {
			return "", err
		}
		if ec.skillText != nil {
			return ec.skillText.workspace(workspace, text)
		}
		if text != "" {
			if path.IsAbs(text) {
				return path.Clean(text), nil
			}
			return path.Join(workspace, text), nil
		}
		return workspace, nil
	}, func() (*AgentOutputContract, error) { return task.Output, nil })
	if err != nil {
		if contextfailure.InterruptionOnly(err) {
			return nil, err
		}
		if errors.Is(err, errNativePlanSkillTextLimit) {
			return nil, errNativePlanSkillTextLimit
		}
		return nil, fmt.Errorf("invalid_skill_controls")
	}
	// YAML decoding and interpolation can expose credentials hidden in source
	// escapes. Screen every materialized control before returning public plans.
	if err := nativeSnapshotSkillStrings(plan, func(value string) (string, error) {
		if nativePlanCredentialMaterial(value) {
			return "", fmt.Errorf("invalid_skill_controls")
		}
		return value, nil
	}); err != nil {
		return nil, err
	}
	// Complete manifest identities live in the private projection table. Each occurrence
	// owns its compact header and mutable invocation controls independently.
	plan.Binding = compactNativePlanSkillBinding(plan.Binding)
	return plan, nil
}
