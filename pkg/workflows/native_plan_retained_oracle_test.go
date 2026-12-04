package workflows

// Frozen actual873 bodies; only the documented symbols are renamed. The
// normalization oracle freezes the changed compactor and steps plus their
// hydrate callers. No candidate retained or normalized-mode helper is called.
import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

func originalRetainedCheckpoint873(b, p []byte, generation int64, owner string, inspectBound bool) (*Run, Snapshot, error) {
	var snap Snapshot
	r := Run{Generation: generation, Owner: owner}
	hasOwner, err := decodeRunRecordWithOwnerMarker(b, &r)
	if err != nil {
		return nil, snap, err
	}
	decoded := nativeCheckpointSnapshotDecoder{snapshot: &snap, raw: p}
	if err := decoded.decode(p); err != nil {
		return nil, snap, err
	}
	// The initial decoder inspected these same owned bytes. Reuse only its
	// marker presence within this call; every fresh checkpoint classifies anew.
	if hasOwner || nativePlanJSONField(b, "native_plan_sha") || nativePlanJSONField(p, "native_plan") || snap.Version == nativePlanSnapshotVersion {
		retained := nativePlanRunRecord{nativePlanRunJSON: nativePlanRunJSON(r)}
		if !hasOwner || nativePlanStrictJSON(b, &retained) != nil || (!decoded.strict.matches(p) && nativePlanStrictJSONDepth(p, &snap, 128) != nil) || r.NativePlanSHA == "" || snap.NativePlan == nil {
			return nil, snap, nativePlanInvalid()
		}
		r = Run(retained.nativePlanRunJSON)
		r.Owner = retained.Owner
		canonicalRun, runErr := marshalRunRecord(&r)
		var canonicalSnapshot []byte
		var snapErr error
		if decoded.strict.matches(p) {
			// Hydration just constructed these exact canonical definitions from
			// this read's graph. No caller can mutate it before this check. Keep
			// the complete envelope/definition allowance and JSON byte comparison;
			// only avoid constructing the same canonical definitions twice.
			canonicalSnapshot, snapErr = snap.marshalNativeJSON(decoded.strict.canonical)
		} else {
			canonicalSnapshot, snapErr = json.Marshal(snap)
		}
		if runErr != nil || snapErr != nil || !bytes.Equal(b, canonicalRun) || !bytes.Equal(p, canonicalSnapshot) {
			return nil, snap, nativePlanInvalid()
		}
	}
	if snap.NativePlan != nil && (r.Generation != generation || r.Owner != owner || r.OriginID != nativeString(snap.Metadata, "origin_run_id")) {
		return nil, snap, nativePlanInvalid()
	}
	r.OriginID = nativeString(snap.Metadata, "origin_run_id")
	if r.Version > 1 {
		return nil, snap, fmt.Errorf("unsupported result version %d", r.Version)
	}
	if err := nativePlanMarkers(&r, snap); err != nil {
		return nil, snap, err
	}
	if snap.NativePlan != nil && !inspectBound {
		return nil, snap, ErrNativePlanExecutionDisabled
	}
	if snap.Version != 1 && snap.Version != nativePlanSnapshotVersion {
		return nil, snap, fmt.Errorf("unsupported snapshot version %d", snap.Version)
	}
	return &r, snap, nil
}

func originalRetainedOccurrence873(run Run, snap Snapshot) ([]byte, error) {
	snap.NativePlan = nil
	snap.RequiredSecrets = append([]string(nil), snap.RequiredSecrets...)
	sort.Strings(snap.RequiredSecrets)
	raw, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		RunID          string `json:"run_id"`
		OriginID       string `json:"origin_id"`
		Workflow       string `json:"workflow"`
		SnapshotSHA256 string `json:"snapshot_sha256"`
	}{run.ID, run.OriginID, run.WorkflowRef, digestBytes(raw)})
}

func originalRetainedNormalization873(ctx context.Context, all map[string]*Workflow) (any, error) {
	defs, err := originalRetainedCompact873(ctx, all)
	if err != nil {
		return nil, err
	}
	detached, err := defs.originalRetainedHydrate873()
	if err != nil {
		return nil, err
	}
	for _, w := range detached {
		for id, j := range w.Jobs {
			if j.Container != nil {
				copy := *j.Container
				copy.Implementation = nil
				j.Container = &copy
			}
			j.Steps, err = mapSteps(j.Steps, "", func(s Step) (Step, error) { s.ContainerImplementation = nil; return s, nil })
			if err != nil {
				return nil, err
			}
			w.Jobs[id] = j
		}
	}
	return originalRetainedCompact873(ctx, detached)
}

func originalRetainedWitness873(run Run, snap Snapshot) error {
	if snap.NativePlan == nil || snap.NativePlan.Occurrence == nil {
		return nativePlanInvalid()
	}
	b := snap.NativePlan.Occurrence
	if b.OriginID != run.OriginID || len(b.Entries) != 1 || b.Entries[0].Path != "native-occurrence.json" || b.Entries[0].Kind != "file" {
		return nativePlanInvalid()
	}
	raw, err := originalRetainedOccurrence873(run, snap)
	if err != nil || b.Entries[0].SHA256 != digestBytes(raw) || b.Entries[0].Size != int64(len(raw)) {
		return nativePlanInvalid()
	}
	return nil
}

func (b *nativeSnapshotBuilder) originalRetainedSteps873(src []Step, depth int) ([]nativeSnapshotStep, error) {
	if src == nil {
		return nil, nil
	}
	if depth > 64 || len(src) > maxNativeSnapshotReferences || int64(len(src))*512 > b.remaining {
		return nil, nativeSnapshotLimit()
	}
	out := make([]nativeSnapshotStep, 0, len(src))
	for _, s := range src {
		if b.remaining < 512 {
			return nil, nativeSnapshotLimit()
		}
		if err := b.ctx.Err(); err != nil {
			return nil, err
		}
		b.remaining -= 512
		n := nativeSnapshotStep{Step: s}
		var err error
		n.Definition, err = b.agent(s.Definition)
		if err != nil {
			return nil, err
		}
		if s.Definitions != nil {
			n.Definitions = map[string]string{}
			for _, key := range nativeSnapshotKeys(s.Definitions) {
				id, err := b.agent(s.Definitions[key])
				if err != nil {
					return nil, err
				}
				n.Definitions[key] = id
			}
		}
		n.Step.Definition = nil
		n.Step.Definitions = nil

		if s.Skill != nil {
			id, err := b.binding(s.Skill.Binding)
			if err != nil {
				return nil, err
			}
			invocation := cloneNativeSnapshotSkill(s.Skill)
			invocation.Binding = SkillBinding{}
			if err := nativeSnapshotSkillStrings(invocation, b.text); err != nil {
				return nil, err
			}
			n.Skill = &nativeSnapshotSkill{SkillInvocation: *invocation, BindingReference: id}
			// Admission pins these values from the selected invocation. They share
			// exactly the same text refs instead of expanding the values again in With.
			if s.With != nil {
				n.Step.With = map[string]any{}
				for key, value := range s.With {
					n.Step.With[key] = value
				}
				for _, key := range []string{"workspace", "model"} {
					if value, ok := s.With[key].(string); ok {
						ref, err := b.text(value)
						if err != nil {
							return nil, err
						}
						if n.WithStrings == nil {
							n.WithStrings = map[string]string{}
						}
						n.WithStrings[key] = ref
						delete(n.Step.With, key)
					}
				}
			}
		}
		if s.SkillAdmissions != nil {
			n.SkillAdmissions = map[string]string{}
			for _, key := range nativeSnapshotKeys(s.SkillAdmissions) {
				binding := s.SkillAdmissions[key]
				if binding == nil {
					return nil, nativePlanInvalid()
				}
				id, err := b.binding(*binding)
				if err != nil {
					return nil, err
				}
				n.SkillAdmissions[key] = id
			}
		}
		n.Step.Skill = nil
		n.Step.SkillAdmissions = nil
		for _, pair := range []struct {
			source []Step
			target *[]nativeSnapshotStep
			clear  *[]Step
		}{{s.OnResult, &n.OnResult, &n.Step.OnResult}, {s.OnComplete, &n.OnComplete, &n.Step.OnComplete}, {s.OnIncomplete, &n.OnIncomplete, &n.Step.OnIncomplete}, {s.OnError, &n.OnError, &n.Step.OnError}, {s.OnFailure, &n.OnFailure, &n.Step.OnFailure}, {s.Finally, &n.Finally, &n.Step.Finally}, {s.Parallel, &n.Parallel, &n.Step.Parallel}, {s.Sequence, &n.Sequence, &n.Step.Sequence}} {
			*pair.target, err = b.originalRetainedSteps873(pair.source, depth+1)
			if err != nil {
				return nil, err
			}
			*pair.clear = nil
		}
		out = append(out, n)
	}
	return out, nil
}

func originalRetainedCompact873(ctx context.Context, all map[string]*Workflow) (*nativeSnapshotDefinitions, error) {
	b := nativeSnapshotBuilder{ctx: ctx, data: nativeSnapshotDefinitions{Workflows: map[string]*nativeSnapshotWorkflow{}, Agents: map[string]nativeSnapshotAgent{}, Text: map[string]string{}}, textIDs: map[string]string{}, agents: map[*AgentDefinition]string{}, remaining: maxNativeSnapshotBytes}
	for _, ref := range nativeSnapshotKeys(all) {
		w := all[ref]
		if w == nil {
			return nil, nativePlanInvalid()
		}
		copy := *w
		copy.Jobs = nil
		n := &nativeSnapshotWorkflow{Workflow: &copy, Jobs: map[string]nativeSnapshotJob{}}
		for _, id := range nativeSnapshotKeys(w.Jobs) {
			j := w.Jobs[id]
			steps, err := b.originalRetainedSteps873(j.Steps, 0)
			if err != nil {
				return nil, err
			}
			j.Steps = nil
			n.Jobs[id] = nativeSnapshotJob{Job: j, Steps: steps}
		}
		b.data.Workflows[ref] = n
	}
	// Account for the actual compact graph, including all non-definition values,
	// before the first JSON encoder can allocate its output buffer.
	remaining := int64(maxNativeSnapshotBytes)
	if !nativeSnapshotWeight(reflect.ValueOf(b.data), &remaining, 0) {
		return nil, nativeSnapshotLimit()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &b.data, nil
}

func (d *nativeSnapshotDefinitions) originalRetainedHydrateCanonical873() (*nativeSnapshotHydration, error) {
	remaining := int64(maxNativeSnapshotBytes)
	if d == nil || !nativeSnapshotWeight(reflect.ValueOf(d), &remaining, 0) {
		return nil, nativeSnapshotLimit()
	}
	for id, text := range d.Text {
		if nativeSnapshotID([]byte(text)) != id {
			return nil, nativePlanInvalid()
		}
	}
	agents := map[string]*AgentDefinition{}
	for id, a := range d.Agents {
		raw, err := json.Marshal(a)
		if err != nil || nativeSnapshotID(raw) != id {
			return nil, nativePlanInvalid()
		}
		v := &AgentDefinition{NativePolicy: cloneNativeSnapshotPolicy(a.NativePolicy)}
		for _, pair := range []struct {
			id     string
			target *string
		}{{a.Name, &v.Name}, {a.Description, &v.Description}, {a.Instructions, &v.DeveloperInstructions}, {a.Model, &v.Model}, {a.Reasoning, &v.ReasoningEffort}, {a.ToolPolicy, &v.ToolPolicy}, {a.Source, &v.Source}, {a.Bytes, &v.Bytes}} {
			s, ok := d.Text[pair.id]
			if !ok {
				return nil, nativePlanInvalid()
			}
			*pair.target = s
		}
		agents[id] = v
	}
	references := 0
	agent := func(id string) (*AgentDefinition, error) {
		if id == "" {
			return nil, nil
		}
		references++
		v, ok := agents[id]
		if !ok || references > maxNativeSnapshotReferences {
			return nil, nativePlanInvalid()
		}
		copy := *v
		copy.NativePolicy = cloneNativeSnapshotPolicy(v.NativePolicy)
		return &copy, nil
	}
	var steps func([]nativeSnapshotStep) ([]Step, error)
	steps = func(src []nativeSnapshotStep) ([]Step, error) {
		if src == nil {
			return nil, nil
		}
		out := make([]Step, 0, len(src))
		for _, n := range src {
			s := n.Step
			// Full inline copies in a compact slot are never an alternate authority.
			if s.Skill != nil || s.SkillAdmissions != nil || s.Definition != nil || s.Definitions != nil || s.OnResult != nil || s.OnComplete != nil || s.OnIncomplete != nil || s.OnError != nil || s.OnFailure != nil || s.Finally != nil || s.Parallel != nil || s.Sequence != nil {
				return nil, nativePlanInvalid()
			}
			var err error
			s.Definition, err = agent(n.Definition)
			if err != nil {
				return nil, err
			}

			if n.Skill != nil {
				if n.Skill.SkillInvocation.Binding.Assets != nil || n.Skill.SkillInvocation.Binding.Name != "" || n.Skill.SkillInvocation.Binding.Entry != "" || n.Skill.SkillInvocation.Binding.SourceDigest != "" || n.Skill.SkillInvocation.Binding.Version != 0 {
					return nil, nativePlanInvalid()
				}
				binding, err := d.Skills.reference(n.Skill.BindingReference)
				if err != nil {
					return nil, nativePlanInvalid()
				}
				invocation := cloneNativeSnapshotSkill(&n.Skill.SkillInvocation)
				if err := nativeSnapshotSkillStrings(invocation, func(id string) (string, error) {
					value, ok := d.Text[id]
					if !ok {
						return "", nativePlanInvalid()
					}
					return value, nil
				}); err != nil {
					return nil, err
				}
				invocation.Binding = *binding
				s.Skill = invocation
			}
			if n.WithStrings != nil {
				if s.Skill == nil {
					return nil, nativePlanInvalid()
				}
				copy := map[string]any{}
				for key, value := range s.With {
					copy[key] = value
				}
				s.With = copy
				for key, id := range n.WithStrings {
					if key != "workspace" && key != "model" {
						return nil, nativePlanInvalid()
					}
					if _, exists := s.With[key]; exists {
						return nil, nativePlanInvalid()
					}
					value, ok := d.Text[id]
					if !ok {
						return nil, nativePlanInvalid()
					}
					s.With[key] = value
				}
			}
			if n.SkillAdmissions != nil {
				s.SkillAdmissions = map[string]*SkillBinding{}
				for key, ref := range n.SkillAdmissions {
					binding, err := d.Skills.reference(ref)
					if err != nil {
						return nil, nativePlanInvalid()
					}
					s.SkillAdmissions[key] = binding
				}
			}
			if n.Definitions != nil {
				s.Definitions = map[string]*AgentDefinition{}
				for key, id := range n.Definitions {
					v, err := agent(id)
					if err != nil {
						return nil, err
					}
					s.Definitions[key] = v
				}
			}
			for _, pair := range []struct {
				source []nativeSnapshotStep
				target *[]Step
			}{{n.OnResult, &s.OnResult}, {n.OnComplete, &s.OnComplete}, {n.OnIncomplete, &s.OnIncomplete}, {n.OnError, &s.OnError}, {n.OnFailure, &s.OnFailure}, {n.Finally, &s.Finally}, {n.Parallel, &s.Parallel}, {n.Sequence, &s.Sequence}} {
				*pair.target, err = steps(pair.source)
				if err != nil {
					return nil, err
				}
			}
			out = append(out, s)
		}
		return out, nil
	}
	out := map[string]*Workflow{}
	for ref, w := range d.Workflows {
		if w == nil || w.Workflow == nil || w.Workflow.Jobs != nil {
			return nil, nativePlanInvalid()
		}
		copy := *w.Workflow
		copy.Jobs = map[string]Job{}
		for key, j := range w.Jobs {
			if j.Job.Steps != nil {
				return nil, nativePlanInvalid()
			}
			s, err := steps(j.Steps)
			if err != nil {
				return nil, err
			}
			job := j.Job
			job.Steps = s
			copy.Jobs[key] = job
		}
		out[ref] = &copy
	}
	// Require minimal, canonical tables: unreferenced entries and alternate IDs
	// cannot carry hidden values past comparison or redaction.
	canonical, err := originalRetainedCompact873(context.Background(), out)
	if err != nil {
		return nil, err
	}
	a, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(canonical)
	if err != nil || !bytes.Equal(a, b) {
		return nil, nativePlanInvalid()
	}
	return &nativeSnapshotHydration{workflows: out, canonical: canonical}, nil
}

func (d *nativeSnapshotDefinitions) originalRetainedHydrate873() (map[string]*Workflow, error) {
	hydrated, err := d.originalRetainedHydrateCanonical873()
	if err != nil {
		return nil, err
	}
	return hydrated.workflows, nil
}

func originalRetainedEngine873(ctx context.Context, actual, source *NativePlanCapture, record, engine json.RawMessage, run Run, snap Snapshot, identity, origin string, roles json.RawMessage, policy runtimeexec.Policy, projection *NativePlanEnvelopeSnapshotVerifier) error {
	if actual != source || !bytes.Equal(record, engine) || identity != run.NativePlanSHA || snap.NativePlan == nil || snap.NativePlan.SHA256 != identity || run.OriginID != origin || !bytes.Equal(roles, snap.Roles) || !reflect.DeepEqual(policy, snap.Execution) {
		return fmt.Errorf("invalid_native_plan_verification")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return projection.Verify(ctx, run, snap)
}
