package plugins

import (
	"fmt"
	"reflect"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

// This profile models the supported local Claude empty native-tool ceiling. It
// is deliberately distinct from any provider certification or SDK version.
const fixtureReadOnlyProfile = "fixture-local-claude-read-only-v1"

func (f *fixtureNative) admitNativeTask(d *workflows.AgentDefinition) (*workflows.AgentDefinition, error) {
	if d.ToolPolicy == "" {
		return f.validator().AdmitNativeTask(d)
	}
	if d.ToolPolicy != "read-only" || f.policyProfile != fixtureReadOnlyProfile || !reflect.DeepEqual(f.config, fixtureConfig("claude-sdk")) {
		return nil, fmt.Errorf("fixture native read-only policy requires claude-sdk and the explicit %s synthetic profile", fixtureReadOnlyProfile)
	}
	// Retain general native-definition validation, but policy admission belongs
	// to this explicit fixture boundary and must never probe SDK dependencies.
	copy := *d
	copy.ToolPolicy, copy.NativePolicy = "", nil
	admitted, err := f.validator().AdmitNativeTask(&copy)
	if err != nil {
		return nil, err
	}
	policy := &workflows.NativeTaskPolicy{Mode: "read-only", Provider: "claude-sdk", Profile: fixtureReadOnlyProfile, NativeTools: []string{}}
	if d.NativePolicy != nil && !reflect.DeepEqual(d.NativePolicy, policy) {
		return nil, fmt.Errorf("retained fixture native task read-only policy changed")
	}
	admitted.ToolPolicy, admitted.NativePolicy = d.ToolPolicy, policy
	return admitted, nil
}

func (p *FixtureTaskPolicyReceipt) evidence(q workflows.SessionRequest, session string) *workflows.NativeTaskPolicyEvidence {
	if p == nil {
		return nil
	}
	identity := func(value, current string) string {
		if value == "current" {
			return current
		}
		return value
	}
	return &workflows.NativeTaskPolicyEvidence{
		Grant: workflows.NativeTaskPolicy{Mode: p.Grant.Mode, Provider: p.Grant.Provider, Profile: p.Grant.Profile, NativeTools: append([]string{}, p.Grant.NativeTools...)},
		Agent: identity(p.Agent, q.ParentWorkerID), InvocationID: identity(p.InvocationID, q.InvocationID), TaskAttemptID: p.TaskAttemptID,
		SessionFingerprint: workflows.NativeTaskSessionFingerprint(identity(p.Session, session)), FormattingTool: *p.FormattingTool,
	}
}

// yaml.v3 coerces numbers to strings and bypasses pointer unmarshalling for
// null. Receipt authority must survive exactly as authored, including booleans
// and the explicit empty native-tools sequence.
func fixtureTaskPolicyNodes(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("requires a mapping")
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		name, value := node.Content[i].Value, node.Content[i+1]
		if name == "grant" {
			if value.Kind != yaml.MappingNode {
				return fmt.Errorf("grant requires a mapping")
			}
			for j := 0; j+1 < len(value.Content); j += 2 {
				key, field := value.Content[j].Value, value.Content[j+1]
				if key == "native-tools" {
					if field.Kind != yaml.SequenceNode {
						return fmt.Errorf("native-tools requires an explicit sequence")
					}
					for _, tool := range field.Content {
						if tool.Kind != yaml.ScalarNode || tool.Tag != "!!str" {
							return fmt.Errorf("native-tools requires YAML strings")
						}
					}
				} else if field.Kind != yaml.ScalarNode || field.Tag != "!!str" {
					return fmt.Errorf("grant fields require YAML strings")
				}
			}
		} else if name == "formatting-tool" {
			if value.Kind != yaml.ScalarNode || value.Tag != "!!bool" {
				return fmt.Errorf("formatting-tool requires a YAML boolean")
			}
		} else if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
			return fmt.Errorf("identity fields require YAML strings")
		}
	}
	return nil
}
