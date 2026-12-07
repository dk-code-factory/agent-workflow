package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
)

// Literal HEAD57f24 implementations. These remain independent of candidate wire paths.
type originalSnapshotDecoder57 nativeCheckpointSnapshotDecoder

func (d *nativeSnapshotDefinitions) originalCanonicalHydrate57(limit int64) (*nativeSnapshotHydration, error) {
	remaining := limit
	if d == nil || !nativeSnapshotWeight(reflect.ValueOf(d), &remaining, 0) {
		return nil, nativeSnapshotLimit()
	}
	// Immutable strings remain shared, but every occurrence owns its definition,
	// policy and tool slice. Charge those allocations before cloning them.
	cloneAgent := func(v *AgentDefinition) (*AgentDefinition, error) {
		cost := int64(reflect.TypeFor[AgentDefinition]().Size())
		if v.NativePolicy != nil {
			cost += int64(reflect.TypeFor[NativeTaskPolicy]().Size()) + int64(len(v.NativePolicy.NativeTools))*int64(reflect.TypeFor[string]().Size())
		}
		if cost > remaining {
			return nil, nativeSnapshotLimit()
		}
		remaining -= cost
		copy := *v
		copy.NativePolicy = cloneNativeSnapshotPolicy(v.NativePolicy)
		return &copy, nil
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
		v, err := cloneAgent(&AgentDefinition{NativePolicy: a.NativePolicy, NativeEffortProfile: a.NativeEffortProfile})
		if err != nil {
			return nil, err
		}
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
		if err := validateNativeTaskEffort(v); err != nil {
			return nil, err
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
		return cloneAgent(v)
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
	canonical, err := compactNativeDefinitions(context.Background(), out)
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
	var encoded nativeSnapshotEncoding
	if len(b) <= maxNativeSnapshotEncodingBytes {
		// b is the original successful standard encoding, not borrowed input
		// or a second encoding to populate retained state.
		encoded = nativeSnapshotEncoding{definitions: canonical, raw: b}
	}
	return &nativeSnapshotHydration{workflows: out, canonical: canonical, encoding: encoded}, nil
}

func (s Snapshot) originalCanonicalMarshal57(defs *nativeSnapshotDefinitions, weight *nativeSnapshotWeightDebit, encoded *nativeSnapshotEncoding) ([]byte, error) {
	alias := snapshotJSON(s)
	alias.Definitions = nil
	remaining := int64(maxNativeSnapshotBytes)
	// Inspect the promoted envelope directly: reflection skips the private
	// embedded alias, while encoding/json includes its exported fields.
	if !nativeSnapshotWeight(reflect.ValueOf(alias), &remaining, 0) || !weight.consume(defs, &remaining) {
		return nil, nativeSnapshotLimit()
	}
	if encoded.matches(defs) {
		wire := struct {
			snapshotJSON
			Definitions json.RawMessage `json:"definitions"`
		}{alias, encoded.raw}
		return json.Marshal(wire)
	}
	wire := struct {
		snapshotJSON
		Definitions *nativeSnapshotDefinitions `json:"definitions"`
	}{alias, defs}
	return json.Marshal(wire)
}

func (s *Snapshot) originalCanonicalUnmarshal57(raw []byte) (*nativeSnapshotStrictWire, error) {
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return nil, err
	}
	if header.Version != nativePlanSnapshotVersion {
		return nil, decodeJSONWithNumbers(raw, (*snapshotJSON)(s))
	}
	if len(raw) > maxNativeSnapshotBytes {
		return nil, nativeSnapshotLimit()
	}
	var wire struct {
		snapshotJSON
		Definitions *nativeSnapshotDefinitions `json:"definitions"`
	}
	if err := nativePlanStrictJSONDepth(raw, &wire, 128); err != nil {
		return nil, err
	}
	hydrated, err := wire.Definitions.originalCanonicalHydrate57(maxNativeSnapshotBytes)
	if err != nil {
		return nil, err
	}
	*s = Snapshot(wire.snapshotJSON)
	s.Definitions = hydrated.workflows
	return &nativeSnapshotStrictWire{raw: raw, canonical: hydrated.canonical, encoding: hydrated.encoding}, nil
}

func (d *originalSnapshotDecoder57) decode(raw []byte) error {
	// Bound the extra scan for malformed objects that need the original path.
	// This is only an optimization threshold; larger snapshots keep all their
	// existing decoding and resource limits.
	const maxDirectBytes = 1 << 20
	// A complete object with no outer whitespace reaches this same callback
	// with exactly these bytes. Validate before borrowing the owned input so
	// malformed or trailing data retains the streaming decoder's callback,
	// partial-receiver and error ordering. Nested decoding keeps its own options.
	if len(raw) >= 2 && len(raw) <= maxDirectBytes && raw[0] == '{' && raw[len(raw)-1] == '}' && json.Valid(raw) {
		return d.UnmarshalJSON(raw)
	}
	return decodeJSONWithNumbers(raw, d)
}

func (d *originalSnapshotDecoder57) UnmarshalJSON(raw []byte) error {
	d.strict = nil
	strict, err := d.snapshot.originalCanonicalUnmarshal57(raw)
	if err == nil && strict.matches(d.raw) {
		// encoding/json may reuse its callback buffer when the outer decoder
		// checks for trailing values. Keep only the matching owned input.
		strict.raw = d.raw
		d.strict = strict
	}
	return err
}

func originalCanonicalDecode57(b, p []byte, generation int64, owner string, inspectBound bool, retained **nativePlanRetainedCheckpoint) (*Run, Snapshot, error) {
	if retained != nil {
		*retained = nil
	}
	var snap Snapshot
	r := Run{Generation: generation, Owner: owner}
	hasOwner, err := decodeRunRecordWithOwnerMarker(b, &r)
	if err != nil {
		return nil, snap, err
	}
	decoded := originalSnapshotDecoder57{snapshot: &snap, raw: p}
	var weight nativeSnapshotWeightDebit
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
			canonicalSnapshot, snapErr = snap.originalCanonicalMarshal57(decoded.strict.canonical, &weight, &decoded.strict.encoding)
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
	if retained != nil && snap.NativePlan != nil && decoded.strict.matches(p) {
		*retained = &nativePlanRetainedCheckpoint{run: r, snapshot: snap, canonical: decoded.strict.canonical, weight: weight, encoding: decoded.strict.encoding}
	}
	return &r, snap, nil
}

func originalCanonicalOccurrence57(run Run, snap Snapshot, canonical *nativeSnapshotDefinitions, weight *nativeSnapshotWeightDebit, encoded *nativeSnapshotEncoding) ([]byte, error) {
	snap.NativePlan = nil
	snap.RequiredSecrets = append([]string(nil), snap.RequiredSecrets...)
	sort.Strings(snap.RequiredSecrets)
	var raw []byte
	var err error
	if canonical == nil {
		raw, err = json.Marshal(snap)
	} else {
		raw, err = snap.originalCanonicalMarshal57(canonical, weight, encoded)
	}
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
