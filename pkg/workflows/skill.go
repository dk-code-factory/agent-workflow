package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const SkillAdmissionVersion = 1

// Reserve ample bounded ledger space for native envelopes and child outputs.
const MaxSkillEncodedInstructionBytes = 64 << 10

var errSkillResourceUnavailable = errors.New("undeclared skill resource")

// SkillSource owns captured bytes. Only fresh admission consumes source paths;
// provider sessions and recovery receive retained, verified assets instead.
type SkillSource struct {
	Name          string
	Entry         string
	SourceDigest  string
	ContentDigest string
	Entries       []AssetInput
}

type SkillPackageReference struct {
	Root   string `json:"root"`
	Digest string `json:"digest"`
	Skill  string `json:"skill"`
}

type SkillReference struct {
	Directory string                 `json:"directory,omitempty"`
	Package   *SkillPackageReference `json:"package,omitempty"`
}

type SkillBinding struct {
	Version      int          `json:"version"`
	Name         string       `json:"name"`
	Entry        string       `json:"entry"`
	SourceDigest string       `json:"source_digest"`
	Assets       *AssetBundle `json:"assets"`
}

// SkillInvocation is pinned before the selected step's claim. Entry-workflow
// literal definitions are pinned during initial admission; reusable and catalog
// selections are pinned during occurrence binding after the root run claim.
// It never grants tools, credentials, publication authority or a different
// provider runtime.
type SkillInvocation struct {
	Occurrence     string       `json:"occurrence,omitempty"`
	Workspace      string       `json:"workspace,omitempty"`
	Children       []SkillChild `json:"children,omitempty"`
	EffectiveTools []string     `json:"effective_parent_tools,omitempty"`
	ResolvedEffort string       `json:"resolved_effort,omitempty"`
	// ContinuationRequiresEvidence pins profiles whose resumed process cannot
	// publish a fresh native-consumption event. Recovery must retain the original.
	ContinuationRequiresEvidence bool         `json:"continuation_requires_evidence,omitempty"`
	Version                      int          `json:"version"`
	ID                           string       `json:"id"`
	Binding                      SkillBinding `json:"binding"`
	Arguments                    string       `json:"arguments"`
	Resources                    []string     `json:"resources"`
	Model                        string       `json:"model"`
	Effort                       string       `json:"effort,omitempty"`
	Profile                      string       `json:"profile"`
}

type SkillSelection struct {
	Input     string   `json:"input"`
	Arguments string   `json:"arguments,omitempty"`
	Resources []string `json:"resources,omitempty"`
	Evidence  struct {
		Invocation string   `json:"invocation"`
		Children   []string `json:"children,omitempty"`
	} `json:"evidence"`
	Children []SkillChildSelection `json:"children,omitempty"`
}

type SkillTaskRunner interface {
	AdmitSkillTask(*SkillInvocation) (*SkillInvocation, error)
}

var skillNamePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)

func decodeSkillValue(value any, target any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid skill contract: %w", err)
	}
	return nil
}

func parseSkillSelection(value any) (*SkillSelection, error) {
	if value == nil {
		return nil, nil
	}
	var selection SkillSelection
	if err := decodeSkillValue(value, &selection); err != nil {
		return nil, err
	}
	if selection.Input == "" || strings.Contains(selection.Input, "${{") || len(selection.Input) > 128 {
		return nil, fmt.Errorf("skill requires an explicit declared input name")
	}
	if len(selection.Children) > 1 || len(selection.Evidence.Children) > 1 || len(selection.Children) != len(selection.Evidence.Children) {
		return nil, fmt.Errorf("skill requires exactly one declared and required child")
	}
	if selection.Evidence.Invocation != "required" {
		return nil, fmt.Errorf("skill evidence.invocation must be required")
	}
	if len(selection.Arguments) > 64<<10 || len(selection.Resources) > 128 {
		return nil, fmt.Errorf("skill arguments/resources exceed admission limits")
	}
	return &selection, nil
}

// ParseSkillMetadata deliberately accepts only portable metadata. Provider
// frontmatter that changes agents, hooks, tools or models cannot expand policy.
func ParseSkillMetadata(data []byte) (string, error) {
	if !utf8.Valid(data) {
		return "", fmt.Errorf("skill instruction must be valid UTF-8 for exact native evidence")
	}
	encoded, err := json.Marshal(string(data))
	if err != nil || len(encoded) > MaxSkillEncodedInstructionBytes {
		return "", fmt.Errorf("skill instruction exceeds 64 KiB JSON evidence admission bound")
	}
	if len(data) > 1<<20 || !bytes.HasPrefix(data, []byte("---\n")) {
		return "", fmt.Errorf("skill requires bounded YAML name/description frontmatter")
	}
	end := bytes.Index(data[4:], []byte("\n---\n"))
	if end < 0 {
		return "", fmt.Errorf("unterminated skill frontmatter")
	}
	var metadata struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	var node yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(data[4 : 4+end]))
	if err := decoder.Decode(&node); err != nil {
		return "", err
	}
	if len(node.Content) != 1 || node.Content[0].Kind != yaml.MappingNode {
		return "", fmt.Errorf("skill metadata must be a mapping")
	}
	seen := map[string]bool{}
	for i := 0; i < len(node.Content[0].Content); i += 2 {
		k, v := node.Content[0].Content[i], node.Content[0].Content[i+1]
		if k.Kind != yaml.ScalarNode || seen[k.Value] || (k.Value != "name" && k.Value != "description") || v.Kind != yaml.ScalarNode || v.Tag != "!!str" {
			return "", fmt.Errorf("unsupported or duplicate skill metadata %q", k.Value)
		}
		seen[k.Value] = true
	}
	if err := node.Decode(&metadata); err != nil {
		return "", err
	}
	if !skillNamePattern.MatchString(metadata.Name) || len(metadata.Name) > 64 || strings.TrimSpace(metadata.Description) == "" {
		return "", fmt.Errorf("skill requires a portable name and description")
	}
	return metadata.Name, nil
}

// CaptureSkillDirectory captures a single explicitly supplied skill, without
// discovery, executing metadata or reading any installation settings.
func CaptureSkillDirectory(ctx context.Context, directory string) (*SkillSource, error) {
	if !filepath.IsAbs(directory) {
		return nil, fmt.Errorf("skill directory must be absolute")
	}
	for ancestor := filepath.Clean(directory); ; ancestor = filepath.Dir(ancestor) {
		info, err := os.Lstat(ancestor)
		if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("skill source symlinks are unsupported")
		}
		if filepath.Dir(ancestor) == ancestor {
			break
		}
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	source := &SkillSource{}
	var total int64
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if len(source.Entries) >= MaxAssetPaths {
			return fmt.Errorf("skill exceeds retained path limit")
		}
		if err := noSymlinkComponents(root, name); err != nil {
			return err
		}
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		input := AssetInput{Path: name, Mode: info.Mode()}
		if info.IsDir() {
			source.Entries = append(source.Entries, input)
			return nil
		}
		if !info.Mode().IsRegular() || info.Size() > MaxHelperBytes-total {
			return fmt.Errorf("unsupported skill file or byte limit: %s", name)
		}
		file, err := openRegularAsset(root, name)
		if err != nil {
			return err
		}
		opened, err := file.Stat()
		if err != nil {
			file.Close()
			return err
		}
		data, readErr := io.ReadAll(io.LimitReader(file, MaxHelperBytes-total+1))
		after, statErr := file.Stat()
		closeErr := file.Close()
		if readErr != nil {
			return readErr
		}
		if statErr != nil {
			return statErr
		}
		if closeErr != nil {
			return closeErr
		}
		if !os.SameFile(info, opened) || opened.Size() != info.Size() || !opened.ModTime().Equal(info.ModTime()) || !after.ModTime().Equal(info.ModTime()) || int64(len(data)) != info.Size() {
			return fmt.Errorf("skill source changed during capture: %s", name)
		}
		if err := noSymlinkComponents(root, name); err != nil {
			return err
		}
		total += int64(len(data))
		input.Data = data
		source.Entries = append(source.Entries, input)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, input := range source.Entries {
		if input.Path == "SKILL.md" {
			source.Name, err = ParseSkillMetadata(input.Data)
		}
	}
	if err != nil {
		return nil, err
	}
	if source.Name == "" {
		return nil, fmt.Errorf("skill directory requires SKILL.md")
	}
	prefix := "skills/" + source.Name + "/"
	for i := range source.Entries {
		source.Entries[i].Path = prefix + source.Entries[i].Path
	}
	source.Entry = prefix + "SKILL.md"
	source.SourceDigest, err = skillSourceDigest(source.Entries)
	source.ContentDigest = source.SourceDigest
	return source, err
}

// NewSkillSource binds an application's explicit package capture to its exact
// selected entry bytes. ProvenanceDigest remains the complete package identity.
// The returned source owns its slices; resolution never borrows mutable files.
func NewSkillSource(name, entry, provenanceDigest string, inputs []AssetInput) (*SkillSource, error) {
	source := &SkillSource{Name: name, Entry: entry, SourceDigest: provenanceDigest}
	for _, input := range inputs {
		input.Data = append([]byte(nil), input.Data...)
		source.Entries = append(source.Entries, input)
	}
	var err error
	source.ContentDigest, err = skillSourceDigest(source.Entries)
	if err != nil {
		return nil, err
	}
	if err := validateSkillSource(source); err != nil {
		return nil, err
	}
	return source, nil
}

func skillSourceDigest(inputs []AssetInput) (string, error) {
	entries := make([]AssetEntry, 0, len(inputs))
	for _, input := range inputs {
		entry := AssetEntry{Path: input.Path, Kind: "file", Mode: uint32(input.Mode.Perm()), Size: int64(len(input.Data)), SHA256: digestBytes(input.Data)}
		if input.Mode.IsDir() {
			entry.Kind, entry.Size, entry.SHA256 = "directory", 0, ""
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	if err := ValidateAssetEntries(entries); err != nil {
		return "", err
	}
	return assetBundleID(entries), nil
}

// CaptureSkillInputs is a fresh-admission operation. The controller uses the
// same capture for idempotency comparison and Prepare; callers cannot substitute
// a mutable directory after comparison. Package resolution is application-owned.
func (e *Executor) CaptureSkillInputs(ctx context.Context, ref string, inputs map[string]any, pack *PackageSource) (map[string]*SkillSource, error) {
	var data []byte
	if pack != nil {
		for _, input := range pack.Entries {
			if input.Path == ref {
				data = input.Data
				break
			}
		}
	} else {
		resolved, err := (Resolver{WorkspaceDir: e.sourceRoot(), DefinitionsDir: e.DefinitionsDir}).ResolveLocal(ref)
		if err != nil {
			return nil, err
		}
		file, err := os.Open(resolved.Path)
		if err != nil {
			return nil, err
		}
		data, err = readDefinition(file)
		file.Close()
		if err != nil {
			return nil, err
		}
	}
	w, err := Parse(data)
	if err != nil {
		return nil, err
	}
	if err = Validate(w); err != nil {
		return nil, err
	}
	call := w.On.WorkflowCall
	if call != nil {
		copy := *call
		copy.Secrets = nil
		call = &copy
	}
	resolved, err := resolveInputs(call, inputs, nil)
	if err != nil {
		return nil, err
	}
	out := map[string]*SkillSource{}
	if w.On.WorkflowCall == nil {
		return out, nil
	}
	for name, spec := range w.On.WorkflowCall.Inputs {
		if spec.Type != "skill" {
			continue
		}
		value, ok := resolved[name]
		if !ok {
			continue
		}
		var reference SkillReference
		if err := decodeSkillValue(value, &reference); err != nil {
			return nil, err
		}
		if (reference.Directory == "") == (reference.Package == nil) {
			return nil, fmt.Errorf("skill input %s requires exactly one directory or pinned package", name)
		}
		var source *SkillSource
		if reference.Package != nil {
			if e.ResolveSkillPackage == nil {
				return nil, fmt.Errorf("skill package resolution is unavailable")
			}
			if !hexID(reference.Package.Digest) || len(reference.Package.Digest) != 64 {
				return nil, fmt.Errorf("skill package requires exact digest")
			}
			source, err = e.ResolveSkillPackage(ctx, *reference.Package)
		} else {
			source, err = CaptureSkillDirectory(ctx, reference.Directory)
		}
		if err != nil {
			return nil, fmt.Errorf("skill input %s: %w", name, err)
		}
		if err := validateSkillSource(source); err != nil {
			return nil, fmt.Errorf("skill input %s: %w", name, err)
		}
		out[name] = source
	}
	return out, nil
}

func SkillInputIdentities(sources map[string]*SkillSource) map[string]string {
	if len(sources) == 0 {
		return nil
	}
	out := map[string]string{}
	for name, source := range sources {
		if source == nil {
			out[name] = "invalid"
			continue
		}
		content, err := skillSourceDigest(source.Entries)
		if err != nil {
			out[name] = "invalid"
			continue
		}
		out[name] = actionHash([]any{source.Name, source.Entry, source.SourceDigest, content})
	}
	return out
}

func skillPlanID(plan *SkillInvocation) string {
	copy := *plan
	copy.ID = ""
	if copy.Binding.Assets != nil {
		bundle := *copy.Binding.Assets
		bundle.OriginID = ""
		copy.Binding.Assets = &bundle
	}
	return actionHash(copy)
}

func (e *Executor) admitSkills(ctx context.Context, all map[string]*Workflow, req *RunRequest) error {
	canonical, _ := CanonicalLocalRef(req.Ref)
	sources := req.SkillSources
	var err error
	if sources == nil {
		sources, err = e.CaptureSkillInputs(ctx, req.Ref, req.Inputs, req.Package)
		if err != nil {
			return err
		}
	}
	req.skillInputs = SkillInputIdentities(sources)
	entryInputs, err := resolveInputs(all[canonical].On.WorkflowCall, req.Inputs, req.Secrets)
	if err != nil {
		return err
	}
	// Only bound execution owns immutable captured sources. Its occurrences retain
	// detached headers against one request table; ordinary admission stays full.
	var boundBindings *nativeBoundSkillBindings
	if e.nativePlan != nil {
		if nativePlanCredentialMaterial(entryInputs) {
			return fmt.Errorf("input_identity_unverified")
		}
		boundBindings = &nativeBoundSkillBindings{table: &NativePlanSkillBindings{}, keys: map[string]string{}}
		if e.nativePlanText == nil {
			e.nativePlanText = newNativeBoundSkillText(ctx)
		}
		req.nativeSkillText, err = e.nativePlanText.newContext(entryInputs)
		if err != nil {
			return err
		}
	}
	return admitSkillSteps(all, canonical, sources, entryInputs, func() bool {
		_, ok := e.Agents.(SkillTaskRunner)
		return ok
	}, func(source *SkillSource, selection *SkillSelection, persist bool) (*SkillBinding, error) {
		capture := func() (*SkillBinding, error) {
			return e.captureSkillBinding(ctx, source, selection, req.Secrets, persist)
		}
		if boundBindings != nil {
			return boundBindings.capture(ctx, source, selection, persist, capture)
		}
		return capture()
	}, func(step Step, w *Workflow, binding *SkillBinding, selection *SkillSelection, inputs map[string]any) (Step, error) {
		return e.admitSkillInvocation(ctx, step, w, binding, selection, expressionContext{Inputs: inputs, skillText: req.nativeSkillText}, req.Secrets)
	})
}

// admitSkillSteps shares placement and entry-input forwarding without changing
// ordinary map order, durable capture, credential checks or runtime preflight.
// Projection supplies memory-only adapters; those do not replace ordinary ones.
func admitSkillSteps(all map[string]*Workflow, canonical string, sources map[string]*SkillSource, entryInputs map[string]any,
	supported func() bool,
	capture func(*SkillSource, *SkillSelection, bool) (*SkillBinding, error),
	invoke func(Step, *Workflow, *SkillBinding, *SkillSelection, map[string]any) (Step, error),
) error {
	var err error
	for reference, w := range all {
		for id, job := range w.Jobs {
			job.Steps, err = mapSteps(job.Steps, "", func(step Step) (Step, error) {
				if step.With["skill"] == nil {
					return step, nil
				}
				selection, err := parseSkillSelection(step.With["skill"])
				if err != nil {
					return step, err
				}
				if w.On.WorkflowCall == nil || w.On.WorkflowCall.Inputs[selection.Input].Type != "skill" {
					return step, fmt.Errorf("skill selection requires declared type: skill input %q", selection.Input)
				}
				if !supported() {
					return step, fmt.Errorf("runtime does not support admitted skills")
				}
				if reference == canonical && step.Definition != nil && len(step.Definitions) == 0 {
					source := sources[selection.Input]
					if source == nil {
						return step, fmt.Errorf("selected skill input %s is missing", selection.Input)
					}
					binding, err := capture(source, selection, false)
					if err != nil {
						return step, err
					}
					step, err = invoke(step, w, binding, selection, entryInputs)
					if err != nil {
						return step, err
					}
					_, err = capture(source, selection, true)
					return step, err
				}
				// Only sources captured from declared entry inputs may reach a late
				// occurrence. A called workflow cannot introduce a new source path.
				step.SkillAdmissions = map[string]*SkillBinding{}
				for name, source := range sources {
					binding, err := capture(source, selection, true)
					// Another entry input can be intended for a different skill
					// selection. It need not expose this step's resource paths.
					if errors.Is(err, errSkillResourceUnavailable) {
						continue
					}
					if err != nil {
						return step, err
					}
					if err := admitSkillInputBinding(step.SkillAdmissions, entryInputs[name], binding); err != nil {
						return step, err
					}
				}
				if len(step.SkillAdmissions) == 0 {
					return step, fmt.Errorf("selected skill requires an admitted entry input")
				}
				return step, nil
			})
			if err != nil {
				return fmt.Errorf("%s job %s: %w", reference, id, err)
			}
			w.Jobs[id] = job
		}
	}
	return nil
}

// Admission and occurrence binding share the exact captured entry-input key.
// A later call can select an existing binding, never introduce a source path.
func admitSkillInputBinding(bindings map[string]*SkillBinding, input any, binding *SkillBinding) error {
	identity := actionHash(input)
	if prior := bindings[identity]; prior != nil && actionHash(prior) != actionHash(binding) {
		return fmt.Errorf("ambiguous captured skill input reference")
	}
	bindings[identity] = binding
	return nil
}

func selectedSkillInputBinding(bindings map[string]*SkillBinding, input any) *SkillBinding {
	return bindings[actionHash(input)]
}

func (e *Executor) captureSkillBinding(ctx context.Context, source *SkillSource, selection *SkillSelection, secrets map[string]string, persist bool) (*SkillBinding, error) {
	entries, err := projectSkillAssets(source, selection)
	if err != nil {
		return nil, err
	}
	for _, input := range source.Entries {
		if secret, err := containsCredential(string(input.Data), e.redactions(secrets)); err != nil || secret {
			return nil, fmt.Errorf("skill source contains credential material")
		}
	}
	store := invocationStore(e.Store)
	if store == nil {
		return nil, fmt.Errorf("skill tasks require durable owned asset storage")
	}
	bundle, _, _, err := describeAssetInputs(ctx, e.bundleOrigin, entries)
	if err == nil && persist {
		bundle, err = store.CaptureAssetBundle(ctx, e.bundleOrigin, entries)
	}
	if err != nil {
		return nil, err
	}
	return skillBinding(source, bundle), nil
}

// projectSkillAssets is shared by captured inspection and durable admission.
// Credential checks remain with each caller; inspection never reads runner secrets.
func projectSkillAssets(source *SkillSource, selection *SkillSelection) ([]AssetInput, error) {
	if err := validateSkillSource(source); err != nil {
		return nil, err
	}
	selected := map[string]bool{source.Entry: true}
	for _, resource := range selection.Resources {
		if strings.Contains(resource, "${{") {
			return nil, fmt.Errorf("skill resources must be literal paths")
		}
		name, err := assetPath(resource)
		if err != nil || name == "." {
			return nil, fmt.Errorf("invalid skill resource %q", resource)
		}
		resource = name
		name = path.Join(path.Dir(source.Entry), name)
		found := false
		for _, input := range source.Entries {
			if input.Path == name || strings.HasPrefix(input.Path, name+"/") {
				selected[input.Path] = true
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("%w %q", errSkillResourceUnavailable, resource)
		}
	}
	entries := []AssetInput{}
	for _, input := range source.Entries {
		if selected[input.Path] {
			entries = append(entries, input)
		}
	}
	manifest, _ := json.Marshal(map[string]string{"name": "aw-" + source.Name, "version": "1.0.0"})
	return append(entries, AssetInput{Path: ".claude-plugin/plugin.json", Mode: 0644, Data: manifest}), nil
}

func skillBinding(source *SkillSource, bundle *AssetBundle) *SkillBinding {
	return &SkillBinding{Version: SkillAdmissionVersion, Name: source.Name, Entry: source.Entry, SourceDigest: source.SourceDigest, Assets: bundle}
}

func (e *Executor) admitSkillInvocation(ctx context.Context, step Step, w *Workflow, binding *SkillBinding, selection *SkillSelection, expressionCtx expressionContext, secrets map[string]string) (Step, error) {
	plan, err := e.buildAdmittedSkillInvocation(step, w, binding, selection, expressionCtx)
	if err != nil {
		return step, err
	}
	runner, ok := e.Agents.(SkillTaskRunner)
	if !ok {
		return step, fmt.Errorf("runtime does not support admitted skills")
	}
	assetsIdentity := actionHash(binding.Assets)
	plan, err = runner.AdmitSkillTask(plan)
	if err != nil {
		return step, err
	}
	if plan == nil {
		return step, fmt.Errorf("runtime returned no admitted skill contract")
	}
	if checker, ok := e.Agents.(interface {
		SkillTaskPreflight(context.Context, *SkillInvocation, string) error
	}); ok {
		if err = checker.SkillTaskPreflight(ctx, plan, plan.Workspace); err != nil {
			return step, err
		}
	}
	if actionHash(plan.Binding.Assets) != assetsIdentity {
		return step, fmt.Errorf("runtime changed admitted skill assets")
	}
	plan.ID = skillPlanID(plan)
	if secret, err := containsCredential(plan, e.redactions(secrets)); err != nil || secret {
		return step, fmt.Errorf("skill admission contains credential material")
	}
	step.With["workspace"] = plan.Workspace
	step.With["model"] = plan.Model
	step.Skill = plan
	return step, nil
}

// buildSkillInvocation shares text, output and child rules without runtime effects.
// The workspace adapter preserves execution's existing filepath.Abs behavior.
func buildSkillInvocation(step Step, w *Workflow, binding *SkillBinding, selection *SkillSelection, expressionCtx expressionContext, resolveWorkspace func() (string, error)) (*SkillInvocation, error) {
	return buildSkillInvocationWithContract(step, binding, selection, expressionCtx, resolveWorkspace, func() (*AgentOutputContract, error) {
		output, err := resolveNamedOutput(w, step.With["output"])
		if err != nil {
			return nil, err
		}
		return ParseAgentOutputContract(output)
	})
}

// Inspection supplies its already bounded, parsed contract; execution resolves
// the same contract at the original point in invocation construction.
func buildSkillInvocationWithContract(step Step, binding *SkillBinding, selection *SkillSelection, expressionCtx expressionContext, resolveWorkspace func() (string, error), resolveContract func() (*AgentOutputContract, error)) (*SkillInvocation, error) {
	arguments, err := admitSkillText(selection.Arguments, expressionCtx)
	if err != nil {
		return nil, err
	}
	resources := make([]string, 0, len(selection.Resources))
	for _, resource := range selection.Resources {
		name, err := assetPath(resource)
		if err != nil || name == "." {
			return nil, fmt.Errorf("invalid skill resource %q", resource)
		}
		resources = append(resources, name)
	}
	plan := &SkillInvocation{Version: SkillAdmissionVersion, Binding: *binding, Arguments: arguments, Resources: resources, Model: step.Definition.Model, Effort: step.Definition.ReasoningEffort}
	if value, ok := step.With["model"]; ok && value != nil {
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("skill model must be a string or null")
		}
		model, err := admitSkillText(text, expressionCtx)
		if err != nil {
			return nil, err
		}
		plan.Model = model
	}
	if strings.Contains(plan.Model, "${{") {
		return nil, fmt.Errorf("unresolved skill model")
	}
	contract, err := resolveContract()
	if err != nil {
		return nil, err
	}
	if contract != nil && contract.RepairAttempts > 0 {
		return nil, fmt.Errorf("selected-skill output repairs are unverified; set output.repair-attempts: 0")
	}
	plan.Workspace, err = resolveWorkspace()
	if err != nil {
		return nil, err
	}
	if err := admitSkillChildren(plan, selection, expressionCtx); err != nil {
		return nil, err
	}
	return plan, nil
}

// Both adapters admit the authored workspace before resolving it against their
// base. Inspection still supplies identities without ambient path discovery.
func skillInvocationWorkspaceText(step Step, expressionCtx expressionContext) (string, error) {
	value := step.With["workspace"]
	if value == nil {
		return "", nil
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("skill workspace must resolve from admitted text")
	}
	return admitSkillText(text, expressionCtx)
}

func skillInvocationWorkspace(base string, step Step, expressionCtx expressionContext) (string, error) {
	text, err := skillInvocationWorkspaceText(step, expressionCtx)
	if err != nil {
		return "", err
	}
	workspace := base
	if text != "" {
		if filepath.IsAbs(text) {
			workspace = text
		} else {
			workspace = filepath.Join(base, text)
		}
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	return workspace, nil
}

// Revalidate retained controls without consulting any mutable source. A changed
// adapter profile cannot silently rewrite a previously admitted invocation.
func (e *Executor) validateRetainedSkills(ctx context.Context, definitions map[string]*Workflow) error {
	for _, w := range definitions {
		for _, job := range w.Jobs {
			_, err := mapSteps(job.Steps, "", func(step Step) (Step, error) {
				if step.Skill == nil {
					return step, nil
				}
				if err := e.validateRetainedSkill(ctx, step.Skill); err != nil {
					return step, err
				}
				return step, nil
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

var skillInputExpression = regexp.MustCompile(`\$\{\{\s*inputs\.[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z_][A-Za-z0-9_-]*)*\s*\}\}`)

func admitSkillText(value string, ec expressionContext) (string, error) {
	if ec.skillText != nil {
		if err := ec.skillText.owner.ctx.Err(); err != nil {
			return "", err
		}
		ec.Inputs = ec.skillText.inputs
	}
	for _, expression := range skillInputExpression.FindAllString(value, -1) {
		name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expression, "${{"), "}}"))
		name = strings.Split(strings.TrimPrefix(name, "inputs."), ".")[0]
		if _, ok := ec.Inputs[name]; !ok {
			return "", fmt.Errorf("skill control references missing admitted input %s", name)
		}
	}
	remainder := skillInputExpression.ReplaceAllString(value, "")
	if strings.Contains(remainder, "${{") {
		return "", fmt.Errorf("skill controls allow only admitted input expressions")
	}
	size, err := preflightSkillText(value, ec)
	if err != nil {
		return "", err
	}
	if ec.skillText != nil && size >= 0 {
		return ec.skillText.render(value, ec, size)
	}
	return renderAdmittedSkillText(value, ec)
}

func renderAdmittedSkillText(value string, ec expressionContext) (string, error) {
	rendered, err := renderString(value, ec)
	if err != nil {
		return "", err
	}
	result, ok := rendered.(string)
	if !ok {
		return "", fmt.Errorf("skill control must resolve to a string")
	}
	if strings.Contains(result, "${{") {
		return "", fmt.Errorf("unresolved skill control expression")
	}
	if len(result) > 64<<10 {
		return "", fmt.Errorf("skill control exceeds 64 KiB")
	}
	return result, nil
}

// Bound interpolation before renderString can copy repeated inputs or clone a
// whole-expression object. Admission permits only input paths, so this preflight
// uses the same evaluator and fmt representation as the shared renderer.
func preflightSkillText(value string, ec expressionContext) (int, error) {
	limit := func() error { return fmt.Errorf("skill control exceeds 64 KiB") }
	if ec.Literal {
		if len(value) > 64<<10 {
			return 0, limit()
		}
		return len(value), nil
	}
	matches := expressionPattern.FindAllStringSubmatchIndex(value, -1)
	if len(matches) == 1 && strings.TrimSpace(value[matches[0][0]:matches[0][1]]) == strings.TrimSpace(value) {
		resolved, err := evalExpression(value[matches[0][2]:matches[0][3]], ec)
		if err != nil {
			return 0, err
		}
		text, ok := resolved.(string)
		if !ok {
			return 0, fmt.Errorf("skill control must resolve to a string")
		}
		if len(text) > 64<<10 {
			return 0, limit()
		}
		return len(text), nil
	}
	remaining, end := 64<<10, 0
	for _, match := range matches {
		if match[0]-end > remaining {
			return 0, limit()
		}
		remaining -= match[0] - end
		resolved, err := evalExpression(value[match[2]:match[3]], ec)
		if err != nil {
			return 0, err
		}
		fits, plain := skillTextValueFits(resolved, &remaining)
		if !plain {
			return -1, nil // Preserve opaque execution values' original formatting once.
		}
		if !fits {
			return 0, limit()
		}
		end = match[1]
	}
	if len(value)-end > remaining {
		return 0, limit()
	}
	return (64 << 10) - remaining + len(value) - end, nil
}

// fmt.Sprint embeds JSON strings without quotes and containers with separators.
// Count that representation without formatting a potentially large container.
// Other Go values retain execution's existing formatting behavior; captured
// inspection rejects non-JSON values before reaching invocation construction.
func skillTextValueFits(value any, remaining *int) (fits, plain bool) {
	return skillTextValueFitsChecked(value, remaining, nil, nil)
}

// Optional visits bound/cancel captured-input formatting before fmt allocates.
// Nil preserves the existing execution preflight and exact fmt representation.
func skillTextValueFitsChecked(value any, remaining *int, visit func() bool, check func() error) (fits, plain bool) {
	if visit != nil && !visit() {
		return false, true
	}
	take := func(n int) bool {
		if n > *remaining {
			return false
		}
		*remaining -= n
		return true
	}
	switch value := value.(type) {
	case string:
		return take(len(value)), true
	case json.Number:
		return take(len(value)), true
	case nil, bool, float64, float32, int, int64, int32, int16, int8, uint, uint64, uint32, uint16, uint8:
		return take(len(fmt.Sprint(value))), true
	case []any:
		if !take(2) {
			return false, true
		}
		for i, item := range value {
			if i > 0 && !take(1) {
				return false, true
			}
			if fits, plain := skillTextValueFitsChecked(item, remaining, visit, check); !fits || !plain {
				return fits, plain
			}
		}
	case map[string]any:
		if !take(5) {
			return false, true
		}
		if visit != nil && len(value) > *remaining/64 {
			return false, true
		}
		first := true
		for key, err := range constructionKeys(value, check) {
			if err != nil {
				return false, true
			}
			item := value[key]
			if !first && !take(1) {
				return false, true
			}
			first = false
			if !take(len(key)) || !take(1) {
				return false, true
			}
			if fits, plain := skillTextValueFitsChecked(item, remaining, visit, check); !fits || !plain {
				return fits, plain
			}
		}
	default:
		return false, false
	}
	return true, true
}

func validateSkillSource(source *SkillSource) error {
	if source == nil || !skillNamePattern.MatchString(source.Name) || source.Entry != "skills/"+source.Name+"/SKILL.md" || len(source.SourceDigest) != 64 || !hexID(source.SourceDigest) {
		return fmt.Errorf("invalid captured skill source identity")
	}
	if content, err := skillSourceDigest(source.Entries); err != nil {
		return err
	} else if content != source.ContentDigest {
		return fmt.Errorf("captured skill content identity changed")
	}
	found := false
	for _, entry := range source.Entries {
		if path.Base(entry.Path) == "SKILL.md" && entry.Path != source.Entry {
			return fmt.Errorf("skill source contains another SKILL.md")
		}
		if entry.Path == source.Entry {
			name, err := ParseSkillMetadata(entry.Data)
			if err != nil {
				return err
			}
			if name != source.Name {
				return fmt.Errorf("skill name differs from captured metadata")
			}
			found = true
		}
	}
	if !found {
		return fmt.Errorf("captured skill entry is missing")
	}
	return nil
}

func (e *Executor) validateRetainedSkill(ctx context.Context, plan *SkillInvocation) error {
	if plan.ID == "" || plan.ID != skillPlanID(plan) || plan.Binding.Assets == nil {
		return fmt.Errorf("retained skill invocation identity changed")
	}
	// Only the actual engine's data-only retained validator may compare an old
	// profile without invoking current execution admission or native preflight.
	if plan.Profile == "claude-sdk@0.3.332/local-skill-v1" || plan.Profile == "claude-sdk@0.3.332/sonnet46-one-read-child-v1" || plan.Profile == "codex-app-server@0.172.0/local-skill-no-delegation-v1" {
		if reader, ok := e.Agents.(interface{ ValidateRetainedSkillTask(*SkillInvocation) error }); ok {
			return reader.ValidateRetainedSkillTask(plan)
		}
	}
	runner, ok := e.Agents.(SkillTaskRunner)
	if !ok {
		return fmt.Errorf("runtime does not support retained skills")
	}
	admitted, err := runner.AdmitSkillTask(plan)
	if err != nil {
		return err
	}
	if checker, ok := e.Agents.(interface {
		SkillTaskPreflight(context.Context, *SkillInvocation, string) error
	}); ok {
		if err = checker.SkillTaskPreflight(ctx, plan, plan.Workspace); err != nil {
			return err
		}
	}
	if admitted == nil || skillPlanID(admitted) != plan.ID || admitted.ID != plan.ID {
		return fmt.Errorf("retained skill capability profile changed")
	}
	return nil
}
