package plugins

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"sort"
	"unicode/utf8"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

const PackageManifestVersion = 1

// PackageEntry describes one captured package-relative path. Kind is "file" or
// "directory"; Mode retains the original permission bits, without file-type bits.
// Directories have zero Size and an empty SHA256, including declared empty dirs.
type PackageEntry struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

// PackageManifest is the versioned identity of the captured dependency closure.
// Entries are sorted by their canonical slash-separated paths. Parent directories
// that were not collected as dependencies are not inferred into the manifest.
type PackageManifest struct {
	Version int            `json:"version"`
	Entries []PackageEntry `json:"entries"`
}

// CapturedPackage owns validated descriptor, skill, workflow, agent and resource
// bytes independently of their installation. Accessors never reread source files
// and return copies so callers cannot change the captured identity or content.
type CapturedPackage struct {
	descriptor Descriptor
	files      map[string]file
	manifest   PackageManifest
	digest     string
	// Derived solely from validated descriptor/workflow declarations. This is
	// build-planning provenance, not another part of the versioned file identity.
	resourceFiles map[string]bool
	// Per-workflow dependency provenance never changes the versioned manifest.
	workflowFiles       map[string]map[string]bool
	workflowCalls       map[string]map[string]bool
	workflowDirectories map[string]map[string]bool
}

// Capture validates and retains the complete declared package closure in one
// load. Undeclared files and the absolute source location are not part of it.
func Capture(root string) (*CapturedPackage, error) {
	descriptor, captured, err := loadCaptured(root)
	if err != nil {
		return nil, err
	}
	return newCapturedPackage(descriptor, captured)
}

func newCapturedPackage(descriptor *Descriptor, captured *collector) (*CapturedPackage, error) {
	p := &CapturedPackage{
		descriptor:          cloneDescriptor(*descriptor),
		files:               make(map[string]file, len(captured.files)),
		manifest:            PackageManifest{Version: PackageManifestVersion, Entries: make([]PackageEntry, 0, len(captured.files))},
		resourceFiles:       make(map[string]bool, len(captured.resourceFiles)),
		workflowFiles:       make(map[string]map[string]bool, len(captured.workflowFiles)),
		workflowCalls:       make(map[string]map[string]bool, len(captured.workflowCalls)),
		workflowDirectories: make(map[string]map[string]bool, len(captured.workflowDirectories)),
	}
	for ref, files := range captured.workflowFiles {
		p.workflowFiles[ref] = maps.Clone(files)
	}
	for ref, calls := range captured.workflowCalls {
		p.workflowCalls[ref] = maps.Clone(calls)
	}
	for ref, roots := range captured.workflowDirectories {
		p.workflowDirectories[ref] = maps.Clone(roots)
	}
	paths := make([]string, 0, len(captured.files))
	for name := range captured.files {
		canonical, err := localPath(name)
		if err != nil || canonical != name || !utf8.ValidString(name) {
			return nil, fmt.Errorf("%q: package paths must be canonical UTF-8 relative paths", name)
		}
		paths = append(paths, name)
	}
	sort.Strings(paths)
	for _, name := range paths {
		source := captured.files[name]
		p.files[name] = file{data: bytes.Clone(source.data), mode: source.mode}
		if captured.resourceFiles[name] {
			p.resourceFiles[name] = true
		}
		entry := PackageEntry{Path: name, Kind: "directory", Mode: uint32(source.mode.Perm())}
		if !source.mode.IsDir() {
			entry.Kind, entry.Size = "file", int64(len(source.data))
			hash := sha256.Sum256(source.data)
			entry.SHA256 = hex.EncodeToString(hash[:])
		}
		p.manifest.Entries = append(p.manifest.Entries, entry)
	}
	// This struct contains only integers, strings and slices, so encoding cannot
	// fail. Its field order and JSON tags define the version-1 digest encoding.
	encoded, _ := json.Marshal(p.manifest)
	entries := make([]workflows.AssetEntry, 0, len(p.manifest.Entries))
	for _, entry := range p.manifest.Entries {
		entries = append(entries, workflows.AssetEntry{Path: entry.Path, Kind: entry.Kind, Mode: entry.Mode, Size: entry.Size, SHA256: entry.SHA256})
	}
	if err := workflows.ValidateAssetEntries(entries); err != nil {
		return nil, err
	}
	for _, skill := range p.descriptor.Skills {
		if skill.HostDispatcher != nil {
			if _, err := p.DispatcherManifest(skill.Name); err != nil {
				return nil, err
			}
		}
	}
	hash := sha256.Sum256(encoded)
	p.digest = hex.EncodeToString(hash[:])
	return p, nil
}

func cloneDescriptor(d Descriptor) Descriptor {
	d.Hosts = slices.Clone(d.Hosts)
	d.Skills = slices.Clone(d.Skills)
	for i := range d.Skills {
		d.Skills[i].HostDispatcher = cloneHostDispatcher(d.Skills[i].HostDispatcher)
	}
	d.Resources = slices.Clone(d.Resources)
	return d
}

// Descriptor returns the validated metadata with its original path spelling.
// ReadFile(DescriptorFile) returns the exact descriptor source bytes.
func (p *CapturedPackage) Descriptor() Descriptor { return cloneDescriptor(p.descriptor) }

// Binding returns a selected skill with canonical package-relative paths.
func (p *CapturedPackage) Binding(name string) (Skill, error) {
	for _, skill := range p.descriptor.Skills {
		if skill.Name == name {
			skill.HostDispatcher = cloneHostDispatcher(skill.HostDispatcher)
			skill.Path, _ = localPath(skill.Path)
			skill.Workflow, _ = workflows.CanonicalLocalRef(skill.Workflow)
			return skill, nil
		}
	}
	return Skill{}, fmt.Errorf("unknown plugin skill %q", name)
}

// Manifest returns an independent copy of the captured path and content identity.
func (p *CapturedPackage) Manifest() PackageManifest {
	return PackageManifest{Version: p.manifest.Version, Entries: slices.Clone(p.manifest.Entries)}
}

// Digest is the lowercase SHA-256 of json.Marshal(Manifest()). Version 1 uses
// the declared struct field order, numeric permission bits and sorted entries.
// Raw descriptor and skill bytes participate through their file digests, so
// metadata edits change identity even when their parsed meaning is unchanged.
func (p *CapturedPackage) Digest() string { return p.digest }

// workflowClosureEntries selects only dependencies recorded by the canonical
// package collector, from already captured bytes. Shared/cached calls retain
// their own dependency graph; unrelated descriptor resources are excluded.
func (p *CapturedPackage) workflowClosureEntries(ref string) ([]PackageEntry, error) {
	selected, visited, directories := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var visit func(string) error
	visit = func(ref string) error {
		if visited[ref] {
			return nil
		}
		files, ok := p.workflowFiles[ref]
		if !ok {
			return fmt.Errorf("workflow closure was not captured")
		}
		visited[ref] = true
		for name := range files {
			selected[name] = true
		}
		for root := range p.workflowDirectories[ref] {
			directories[root] = true
		}
		for child := range p.workflowCalls[ref] {
			if err := visit(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(ref); err != nil {
		return nil, err
	}
	entries := []PackageEntry{}
	directMatches, directoryMatches := 0, 0
	for _, entry := range p.manifest.Entries {
		if directories[entry.Path] && entry.Kind == "directory" {
			directoryMatches++
		}
		include := selected[entry.Path]
		if include {
			directMatches++
		}
		// Ancestor lookup visits each manifest entry once, independently of how
		// many workflows declare the same or overlapping resource directories.
		for parent := entry.Path; !include; parent = path.Dir(parent) {
			include = directories[parent]
			if parent == "." {
				break
			}
		}
		if include {
			entries = append(entries, entry)
		}
	}
	if directMatches != len(selected) || directoryMatches != len(directories) {
		return nil, fmt.Errorf("workflow closure source is missing")
	}
	return entries, nil
}

// Admission adapts this exact validated capture to provider-neutral engine data.
// It never rewalks the installation or reuses a digest for transformed files.
func (p *CapturedPackage) Admission(name string) (*workflows.PackageSource, error) {
	skill, err := p.Binding(name)
	if err != nil {
		return nil, err
	}
	if skill.HostDispatcher != nil {
		return nil, fmt.Errorf("skill %s requires plugin dispatch; direct workflow admission would bypass the dispatcher", name)
	}
	return p.admission(skill), nil
}

func (p *CapturedPackage) admission(skill Skill) *workflows.PackageSource {
	d := p.descriptor
	out := &workflows.PackageSource{Binding: workflows.PackageBinding{Version: 1, Name: d.Name, PackageVersion: d.Version, EngineVersion: d.EngineVersion, Skill: skill.Name, Workflow: skill.Workflow, Digest: p.digest}}
	for _, entry := range p.manifest.Entries {
		source := p.files[entry.Path]
		out.Entries = append(out.Entries, workflows.AssetInput{Path: entry.Path, Mode: source.mode, Data: bytes.Clone(source.data)})
	}
	return out
}

// ReadFile returns a copy of a declared file's captured bytes. It never reads the
// installation; directories and undeclared or escaping paths are rejected.
func (p *CapturedPackage) ReadFile(name string) ([]byte, error) {
	canonical, err := localPath(name)
	if err != nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fmt.Errorf("%w: %s", fs.ErrInvalid, err)}
	}
	source, ok := p.files[canonical]
	if !ok {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	if source.mode.IsDir() {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	return bytes.Clone(source.data), nil
}
