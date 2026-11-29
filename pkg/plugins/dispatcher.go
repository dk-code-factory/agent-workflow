package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
)

const HostDispatcherProtocolVersion = 1

// HostDispatcher declares Python source and data, never an arbitrary command or
// provider authority. Execution and the closed host protocol are not implemented
// yet; Build rejects these bindings until a supported route is available.
type HostDispatcher struct {
	ProtocolVersion int      `yaml:"protocol-version" json:"protocol-version"`
	Entrypoint      string   `yaml:"entrypoint" json:"entrypoint"`
	Dependencies    []string `yaml:"dependencies,omitempty" json:"dependencies,omitempty"`
}

func cloneHostDispatcher(d *HostDispatcher) *HostDispatcher {
	if d == nil {
		return nil
	}
	copy := *d
	copy.Dependencies = slices.Clone(d.Dependencies)
	return &copy
}

func (d *HostDispatcher) validate() error {
	if d.ProtocolVersion != HostDispatcherProtocolVersion {
		return fmt.Errorf("unsupported protocol-version %d; expected %d", d.ProtocolVersion, HostDispatcherProtocolVersion)
	}
	if err := dispatcherPath(d.Entrypoint); err != nil {
		return fmt.Errorf("entrypoint: %w", err)
	}
	if path.Ext(d.Entrypoint) != ".py" {
		return fmt.Errorf("entrypoint must name a Python .py source file")
	}
	seen := map[string]bool{d.Entrypoint: true}
	for _, dependency := range d.Dependencies {
		if err := dispatcherPath(dependency); err != nil {
			return fmt.Errorf("dependency %q: %w", dependency, err)
		}
		if seen[dependency] {
			return fmt.Errorf("duplicate dependency %q", dependency)
		}
		seen[dependency] = true
	}
	return nil
}

func dispatcherPath(name string) error {
	canonical, err := localPath(name)
	if err != nil {
		return err
	}
	if canonical != name {
		return fmt.Errorf("requires a canonical package-relative path")
	}
	if name == DescriptorFile {
		return fmt.Errorf("the generated descriptor cannot be a dispatcher dependency")
	}
	return nil
}

// HostDispatcherManifest is a location-independent identity of the declared host
// closure. Entries use the package manifest's sorted path/mode/content encoding.
// It describes declarations, not proof that Python imports are safe or complete.
type HostDispatcherManifest struct {
	Version         int            `json:"version"`
	ProtocolVersion int            `json:"protocol_version"`
	Skill           string         `json:"skill"`
	Entrypoint      string         `json:"entrypoint"`
	ModuleRoot      string         `json:"module_root"`
	Entries         []PackageEntry `json:"entries"`
}

// Digest identifies exact declared host bytes independently of installation or
// unrelated workflow/resource bytes. It does not authenticate the publisher.
func (m HostDispatcherManifest) Digest() string {
	encoded, _ := json.Marshal(m)
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:])
}

// DispatcherManifest returns a fresh manifest from captured bytes only. Ordinary
// skills return nil; an unknown skill is an error. It never imports host code.
func (p *CapturedPackage) DispatcherManifest(name string) (*HostDispatcherManifest, error) {
	skill, err := p.Binding(name)
	if err != nil {
		return nil, err
	}
	d := skill.HostDispatcher
	if d == nil {
		return nil, nil
	}
	roots := map[string]bool{}
	for _, dependency := range d.Dependencies {
		roots[dependency] = p.files[dependency].mode.IsDir()
	}
	manifest := &HostDispatcherManifest{Version: 1, ProtocolVersion: d.ProtocolVersion, Skill: skill.Name, Entrypoint: d.Entrypoint, ModuleRoot: path.Dir(d.Entrypoint), Entries: []PackageEntry{}}
	for _, entry := range p.manifest.Entries {
		selected := entry.Path == d.Entrypoint
		for root, directory := range roots {
			selected = selected || entry.Path == root || directory && strings.HasPrefix(entry.Path, root+"/")
		}
		if !selected {
			continue
		}
		if entry.Kind == "file" {
			switch strings.ToLower(path.Ext(entry.Path)) {
			case ".pyc", ".pyo", ".so", ".pyd", ".dll", ".dylib":
				return nil, fmt.Errorf("skill %s host-dispatcher: compiled dependency %s is unsupported; declare Python source and data", name, entry.Path)
			}
		}
		manifest.Entries = append(manifest.Entries, entry)
	}
	return manifest, nil
}
