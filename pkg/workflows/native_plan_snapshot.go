package workflows

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"reflect"
	"sort"
	"sync"
)

// Only the unpublished bound version uses this representation. Legacy snapshots
// retain their historical workflow JSON and hashes. Large immutable definition
// text is interned separately from complete admitted controls: differing models,
// sources or native grants never alias, and hydration detaches mutable policies.
const maxNativeSnapshotBytes = 256 << 20
const maxNativeSnapshotReferences = 1 << 20

func nativeSnapshotLimit() error { return fmt.Errorf("native_plan_storage_materialization_limit") }

type nativeSnapshotDefinitions struct {
	Workflows map[string]*nativeSnapshotWorkflow `json:"workflows"`
	Agents    map[string]nativeSnapshotAgent     `json:"agents"`
	Text      map[string]string                  `json:"text"`
	Skills    *NativePlanSkillBindings           `json:"skills,omitempty"`
}
type nativeSnapshotAgent struct {
	Name                string            `json:"name"`
	Description         string            `json:"description"`
	Instructions        string            `json:"instructions"`
	Model               string            `json:"model"`
	Reasoning           string            `json:"reasoning"`
	ToolPolicy          string            `json:"tool_policy"`
	Source              string            `json:"source"`
	Bytes               string            `json:"bytes"`
	NativePolicy        *NativeTaskPolicy `json:"native_policy,omitempty"`
	NativeEffortProfile string            `json:"native_effort_profile,omitempty"`
}
type nativeSnapshotWorkflow struct {
	*Workflow
	Jobs map[string]nativeSnapshotJob `json:"jobs"`
}
type nativeSnapshotJob struct {
	Job
	Steps []nativeSnapshotStep `json:"steps,omitempty"`
}
type nativeSnapshotSkill struct {
	SkillInvocation
	BindingReference string `json:"binding"`
}
type nativeSnapshotStep struct {
	Step
	Skill           *nativeSnapshotSkill `json:"skill,omitempty"`
	SkillAdmissions map[string]string    `json:"skill_admissions,omitempty"`
	WithStrings     map[string]string    `json:"with_text,omitempty"`
	Definition      string               `json:"agent_definition,omitempty"`
	Definitions     map[string]string    `json:"agent_definitions,omitempty"`
	OnResult        []nativeSnapshotStep `json:"onResult,omitempty"`
	OnComplete      []nativeSnapshotStep `json:"onComplete,omitempty"`
	OnIncomplete    []nativeSnapshotStep `json:"onIncomplete,omitempty"`
	OnError         []nativeSnapshotStep `json:"onError,omitempty"`
	OnFailure       []nativeSnapshotStep `json:"onFailure,omitempty"`
	Finally         []nativeSnapshotStep `json:"finally,omitempty"`
	Parallel        []nativeSnapshotStep `json:"parallel,omitempty"`
	Sequence        []nativeSnapshotStep `json:"sequence,omitempty"`
}

type nativeSnapshotBuilder struct {
	ctx        context.Context
	data       nativeSnapshotDefinitions
	textIDs    map[string]string
	agents     map[*AgentDefinition]string
	remaining  int64
	references int
	normalize  bool
}

func nativeSnapshotKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
func cloneNativeSnapshotPolicy(p *NativeTaskPolicy) *NativeTaskPolicy {
	if p == nil {
		return nil
	}
	copy := *p
	if p.NativeTools != nil {
		copy.NativeTools = append([]string{}, p.NativeTools...)
	}
	return &copy
}
func nativeSnapshotID(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func (b *nativeSnapshotBuilder) text(s string) (string, error) {
	if id, ok := b.textIDs[s]; ok {
		return id, nil
	}
	// JSON escaping costs at most six bytes per input byte, plus table framing.
	cost := int64(len(s))*6 + 128
	if cost > b.remaining {
		return "", nativeSnapshotLimit()
	}
	if err := b.ctx.Err(); err != nil {
		return "", err
	}
	b.remaining -= cost
	id := nativeSnapshotID([]byte(s))
	b.textIDs[s] = id
	b.data.Text[id] = s
	return id, nil
}
func (b *nativeSnapshotBuilder) agent(d *AgentDefinition) (string, error) {
	if d == nil {
		return "", nil
	}
	b.references++
	if b.references > maxNativeSnapshotReferences {
		return "", nativeSnapshotLimit()
	}
	if err := b.ctx.Err(); err != nil {
		return "", err
	}
	if id, ok := b.agents[d]; ok {
		return id, nil
	}
	policyAllowance := b.remaining
	if !nativeSnapshotWeight(reflect.ValueOf(d.NativePolicy), &policyAllowance, 0) {
		return "", nativeSnapshotLimit()
	}
	if err := validateNativeTaskEffort(d); err != nil {
		return "", err
	}
	a := nativeSnapshotAgent{NativePolicy: cloneNativeSnapshotPolicy(d.NativePolicy), NativeEffortProfile: d.NativeEffortProfile}
	for _, pair := range []struct {
		source string
		target *string
	}{{d.Name, &a.Name}, {d.Description, &a.Description}, {d.DeveloperInstructions, &a.Instructions}, {d.Model, &a.Model}, {d.ReasoningEffort, &a.Reasoning}, {d.ToolPolicy, &a.ToolPolicy}, {d.Source, &a.Source}, {d.Bytes, &a.Bytes}} {
		id, err := b.text(pair.source)
		if err != nil {
			return "", err
		}
		*pair.target = id
	}
	if !nativeSnapshotWeight(reflect.ValueOf(a), &b.remaining, 0) {
		return "", nativeSnapshotLimit()
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	id := nativeSnapshotID(raw)
	b.data.Agents[id] = a
	b.agents[d] = id
	return id, nil
}
func (b *nativeSnapshotBuilder) steps(src []Step, depth int) ([]nativeSnapshotStep, error) {
	if src == nil {
		// The ordinary normalization mapSteps pass turns only a nil job-level
		// list into an empty list. Nested absent lifecycle lists remain nil.
		if b.normalize && depth == 0 {
			return []nativeSnapshotStep{}, nil
		}
		return nil, nil
	}
	if depth > 64 || len(src) > maxNativeSnapshotReferences || int64(len(src))*512 > b.remaining {
		return nil, nativeSnapshotLimit()
	}
	out := make([]nativeSnapshotStep, 0, len(src))
	for _, s := range src {
		if b.normalize {
			s.ContainerImplementation = nil
		}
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
			*pair.target, err = b.steps(pair.source, depth+1)
			if err != nil {
				return nil, err
			}
			*pair.clear = nil
		}
		out = append(out, n)
	}
	return out, nil
}
func compactNativeDefinitions(ctx context.Context, all map[string]*Workflow) (*nativeSnapshotDefinitions, error) {
	return compactNativeDefinitionsMode(ctx, all, false)
}

func compactNativeDefinitionsMode(ctx context.Context, all map[string]*Workflow, normalize bool) (*nativeSnapshotDefinitions, error) {
	b := nativeSnapshotBuilder{ctx: ctx, data: nativeSnapshotDefinitions{Workflows: map[string]*nativeSnapshotWorkflow{}, Agents: map[string]nativeSnapshotAgent{}, Text: map[string]string{}}, textIDs: map[string]string{}, agents: map[*AgentDefinition]string{}, remaining: maxNativeSnapshotBytes, normalize: normalize}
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
			if normalize && j.Container != nil {
				copy := *j.Container
				copy.Implementation = nil
				j.Container = &copy
			}
			steps, err := b.steps(j.Steps, 0)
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

type nativeSnapshotTypeMetadata struct {
	fields  []int
	encoder bool
}

// Only immutable Go type information is shared. Never retain a value, its size
// allowance, decoded bytes or a successful validation. Bound dynamic type
// retention; types beyond the limit still receive exactly the same checks.
type nativeSnapshotTypeCache struct {
	sync.Map
	mu    sync.Mutex
	count int
}

var nativeSnapshotTypes nativeSnapshotTypeCache

func (c *nativeSnapshotTypeCache) metadata(t reflect.Type) nativeSnapshotTypeMetadata {
	if cached, ok := c.Load(t); ok {
		return cached.(nativeSnapshotTypeMetadata)
	}
	m := nativeSnapshotTypeMetadata{encoder: t.Implements(reflect.TypeFor[json.Marshaler]()) || t.Implements(reflect.TypeFor[encoding.TextMarshaler]())}
	if t.Kind() == reflect.Struct {
		for i := 0; i < t.NumField(); i++ {
			if t.Field(i).PkgPath == "" {
				m.fields = append(m.fields, i)
			}
		}
	}
	c.mu.Lock()
	if c.count < 256 {
		if _, loaded := c.LoadOrStore(t, m); !loaded {
			c.count++
		}
	}
	c.mu.Unlock()
	return m
}

// A conservative encoded-size/depth allowance; no JSON buffer or expanded copy
// is allocated by this walk. The already interned representation is inspected.
func nativeSnapshotWeight(v reflect.Value, remaining *int64, depth int) bool {
	if !v.IsValid() {
		return true
	}
	if depth > 128 || *remaining < 32 {
		return false
	}
	*remaining -= 32
	if v.CanInterface() && !(v.Kind() == reflect.Interface && v.IsNil()) {
		// Interface assertions inspect the dynamic type, including a typed nil
		// pointer. Use that same type without copying ordinary struct values.
		t := v.Type()
		if v.Kind() == reflect.Interface && !v.IsNil() {
			t = v.Elem().Type()
		}
		switch t {
		case reflect.TypeFor[AssetBundle]():
			if v.Interface().(AssetBundle).nativePlanAssets != nil {
				return false
			}
		case reflect.TypeFor[*AssetBundle]():
			if value := v.Interface().(*AssetBundle); value != nil && value.nativePlanAssets != nil {
				return false
			}
		case reflect.TypeFor[json.RawMessage]():
		default:
			if t.NumMethod() != 0 && nativeSnapshotTypes.metadata(t).encoder {
				return false
			}
		}
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			return nativeSnapshotWeight(v.Elem(), remaining, depth+1)
		}
	case reflect.String:
		n := int64(v.Len()) * 6
		if n > *remaining {
			return false
		}
		*remaining -= n
	case reflect.Struct:
		for _, i := range nativeSnapshotTypes.metadata(v.Type()).fields {
			// This optional capability must not consume legacy absent-profile allowance.
			if (v.Type() == reflect.TypeFor[AgentDefinition]() || v.Type() == reflect.TypeFor[nativeSnapshotAgent]()) && v.Type().Field(i).Name == "NativeEffortProfile" && v.Field(i).Len() == 0 {
				continue
			}
			if !nativeSnapshotWeight(v.Field(i), remaining, depth+1) {
				return false
			}
		}
	case reflect.Map:
		for iter := v.MapRange(); iter.Next(); {
			if !nativeSnapshotWeight(iter.Key(), remaining, depth+1) || !nativeSnapshotWeight(iter.Value(), remaining, depth+1) {
				return false
			}
		}
	case reflect.Array, reflect.Slice:
		// Raw JSON and byte slices are encoded bytes, not one scalar per byte.
		if v.Type().Elem().Kind() == reflect.Uint8 {
			n := int64(v.Len()) * 6
			if n > *remaining {
				return false
			}
			*remaining -= n
			return true
		}
		for i := 0; i < v.Len(); i++ {
			if !nativeSnapshotWeight(v.Index(i), remaining, depth+1) {
				return false
			}
		}
	}
	return true
}

type nativeSnapshotHydration struct {
	workflows map[string]*Workflow
	canonical *nativeSnapshotDefinitions
	encoding  nativeSnapshotEncoding
}

func (d *nativeSnapshotDefinitions) hydrate() (map[string]*Workflow, error) {
	hydrated, err := d.hydrateCanonical()
	if err != nil {
		return nil, err
	}
	return hydrated.workflows, nil
}

func (d *nativeSnapshotDefinitions) hydrateCanonical() (*nativeSnapshotHydration, error) {
	return d.hydrateCanonicalWithin(maxNativeSnapshotBytes)
}

func (d *nativeSnapshotDefinitions) hydrateCanonicalWithin(limit int64) (*nativeSnapshotHydration, error) {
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
	equal, err := nativeCanonicalEncodingEqual(a, canonical)
	if err != nil || !equal {
		return nil, nativePlanInvalid()
	}
	var encoded nativeSnapshotEncoding
	if len(a) <= maxNativeSnapshotEncodingBytes {
		// The first original owning standard encoding is now proved equal to
		// the independently compacted graph. It never borrows decoder input.
		encoded = nativeSnapshotEncoding{definitions: canonical, raw: a}
	}
	return &nativeSnapshotHydration{workflows: out, canonical: canonical, encoding: encoded}, nil
}

type snapshotJSON Snapshot

func (s Snapshot) MarshalJSON() ([]byte, error) {
	if s.Version != nativePlanSnapshotVersion {
		return json.Marshal(snapshotJSON(s))
	}
	defs, err := compactNativeDefinitions(context.Background(), s.Definitions)
	if err != nil {
		return nil, err
	}
	return s.marshalNativeJSON(defs)
}

// defs must come from this call's compaction, or from the same checkpoint's
// completed hydration before its graph has been exposed to a caller.
func (s Snapshot) marshalNativeJSON(defs *nativeSnapshotDefinitions) ([]byte, error) {
	return s.marshalNativeJSONWeighted(defs, nil)
}

func (s Snapshot) marshalNativeJSONWeighted(defs *nativeSnapshotDefinitions, weight *nativeSnapshotWeightDebit) ([]byte, error) {
	return s.marshalNativeJSONRetained(defs, weight, nil)
}

func (s Snapshot) marshalNativeJSONRetained(defs *nativeSnapshotDefinitions, weight *nativeSnapshotWeightDebit, encoded *nativeSnapshotEncoding) ([]byte, error) {
	wire, err := s.nativeJSONRetainedWire(defs, weight, encoded)
	if err != nil {
		return nil, err
	}
	return wire.bytes(), nil
}

func (s Snapshot) nativeJSONRetainedWire(defs *nativeSnapshotDefinitions, weight *nativeSnapshotWeightDebit, encoded *nativeSnapshotEncoding) (nativeSnapshotWire, error) {
	alias := snapshotJSON(s)
	alias.Definitions = nil
	remaining := int64(maxNativeSnapshotBytes)
	// Inspect the promoted envelope directly: reflection skips the private
	// embedded alias, while encoding/json includes its exported fields.
	if !nativeSnapshotWeight(reflect.ValueOf(alias), &remaining, 0) || !weight.consume(defs, &remaining) {
		return nativeSnapshotWire{}, nativeSnapshotLimit()
	}
	if encoded.matches(defs) {
		// The fixed override is the final JSON member. Standard encoding still
		// observes every fresh envelope value with its original options/errors.
		wire := struct {
			snapshotJSON
			Definitions json.RawMessage `json:"definitions"`
		}{alias, nil}
		raw, err := json.Marshal(wire)
		if err != nil {
			return nativeSnapshotWire{}, err
		}
		const tail = `"definitions":null}`
		if bytes.HasSuffix(raw, []byte(tail)) {
			return nativeSnapshotWire{prefix: raw[:len(raw)-5], definitions: encoded.raw, suffix: raw[len(raw)-1:]}, nil
		}
		// Preserve the original complete encoder if the fixed shape ever
		// changes. Never locate an arbitrary data occurrence as a wire slot.
		original := struct {
			snapshotJSON
			Definitions json.RawMessage `json:"definitions"`
		}{alias, encoded.raw}
		raw, err = json.Marshal(original)
		return nativeSnapshotWire{prefix: raw}, err
	}
	wire := struct {
		snapshotJSON
		Definitions *nativeSnapshotDefinitions `json:"definitions"`
	}{alias, defs}
	raw, err := json.Marshal(wire)
	return nativeSnapshotWire{prefix: raw}, err
}
func (s *Snapshot) UnmarshalJSON(raw []byte) error {
	_, err := s.unmarshalJSON(raw)
	return err
}

// nativeSnapshotStrictWire is produced only by the complete strict wire decode
// and hydration below. The unmarshaler's raw bytes are borrowed only during its
// callback. The checkpoint wrapper binds them to its owned input while
// the callback is active, after comparing the complete bytes. This provenance
// must never be retained across reads or used for a different snapshot.
type nativeSnapshotStrictWire struct {
	raw       []byte
	canonical *nativeSnapshotDefinitions
	encoding  nativeSnapshotEncoding
}

func (w *nativeSnapshotStrictWire) matches(raw []byte) bool {
	return w != nil && bytes.Equal(w.raw, raw)
}

// The wrapper keeps the normal JSON decoder's framing and error behavior while
// exposing provenance that the public Snapshot unmarshaler intentionally omits.
type nativeCheckpointSnapshotDecoder struct {
	snapshot *Snapshot
	raw      []byte
	strict   *nativeSnapshotStrictWire
}

func (d *nativeCheckpointSnapshotDecoder) decode(raw []byte) error {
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

func (d *nativeCheckpointSnapshotDecoder) UnmarshalJSON(raw []byte) error {
	d.strict = nil
	strict, err := d.snapshot.unmarshalJSON(raw)
	if err == nil && strict.matches(d.raw) {
		// encoding/json may reuse its callback buffer when the outer decoder
		// checks for trailing values. Keep only the matching owned input.
		strict.raw = d.raw
		d.strict = strict
	}
	return err
}

func (s *Snapshot) unmarshalJSON(raw []byte) (*nativeSnapshotStrictWire, error) {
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
	hydrated, err := wire.Definitions.hydrateCanonical()
	if err != nil {
		return nil, err
	}
	*s = Snapshot(wire.snapshotJSON)
	s.Definitions = hydrated.workflows
	return &nativeSnapshotStrictWire{raw: raw, canonical: hydrated.canonical, encoding: hydrated.encoding}, nil
}

func nativeSnapshotHashes(all map[string]*Workflow) (map[string]string, error) {
	out := map[string]string{}
	for _, ref := range nativeSnapshotKeys(all) {
		d, err := compactNativeDefinitions(context.Background(), map[string]*Workflow{ref: all[ref]})
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(d)
		if err != nil {
			return nil, err
		}
		out[ref] = nativeSnapshotID(raw)
	}
	return out, nil
}

func admittedBoundFingerprint(all map[string]*Workflow, roles json.RawMessage, execution runtimeexec.Policy, pkg *PackageBinding) (string, error) {
	defs, err := compactNativeDefinitions(context.Background(), all)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(defs)
	if err != nil {
		return "", err
	}
	var detached nativeSnapshotDefinitions
	if err = decodeJSONWithNumbers(raw, &detached); err != nil {
		return "", err
	}
	hydrated, err := detached.hydrate()
	if err != nil {
		return "", err
	}
	normalizeAdmittedOwners(hydrated)
	normalized, err := compactNativeDefinitions(context.Background(), hydrated)
	if err != nil {
		return "", err
	}
	if pkg != nil {
		copy := *pkg
		copy.Assets = nil
		return actionHash([]any{normalized, roles, execution, copy}), nil
	}
	return actionHash([]any{normalized, roles, execution}), nil
}
