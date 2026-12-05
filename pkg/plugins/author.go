package plugins

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

// Init creates a new authoring project. The caller supplies the exact engine
// release used by the CLI; plugin versions are independent of engine versions.
func Init(directory, name, engineVersion, workflow string) error {
	return initProject(directory, name, engineVersion, workflow, authoringIO())
}

type authorFile interface {
	io.WriteCloser
	Stat() (fs.FileInfo, error)
}

type authorIO struct {
	create func(*os.Root, string, fs.FileMode) (authorFile, error)
	rename func(*os.Root, string, string) error
	load   func(string) (*Descriptor, *collector, error)
}

func authoringIO() authorIO {
	return authorIO{
		create: func(root *os.Root, name string, mode fs.FileMode) (authorFile, error) {
			relative, err := filepath.Rel(root.Name(), name)
			if err != nil {
				return nil, err
			}
			return root.OpenFile(relative, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		},
		rename: func(root *os.Root, old, new string) error { return root.Rename(old, new) },
		load:   loadCaptured,
	}
}

func initProject(directory, name, engineVersion, workflow string, disk authorIO) error {
	if !identity.MatchString(name) {
		return fmt.Errorf("invalid plugin name %q", name)
	}
	if _, err := os.Lstat(directory); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s: destination already exists", directory)
	}
	files := map[string]file{}
	d := &Descriptor{SchemaVersion: SchemaVersion, Name: name, Version: "0.1.0", EngineVersion: engineVersion, Hosts: []string{"codex", "claude"}}
	if workflow == "" {
		files["workflows/main.yml"] = file{data: []byte(exampleWorkflow), mode: 0644}
		files["workflows/agents/task.yaml"] = file{data: []byte(exampleAgent), mode: 0644}
		d.Skills = []Skill{{Name: name, Path: path.Join("skills", name, "SKILL.md"), Workflow: "workflows/main.yml"}}
	} else {
		skill, imported, err := importWorkflow(name, workflow)
		if err != nil {
			return err
		}
		d.Skills = []Skill{skill}
		for p, f := range imported {
			files[p] = f
		}
	}
	files[d.Skills[0].Path] = file{data: skillText(name), mode: 0644}
	files["config/agents.codex.example.yml"] = file{data: []byte(codexTemplate), mode: 0644}
	files["config/agents.claude.example.yml"] = file{data: []byte(claudeTemplate), mode: 0644}
	// Importing an unknown workflow must not invent passing fixture behavior.
	files["fixtures/example.yaml"] = file{data: []byte(fixtureText(name, workflow != "")), mode: 0644}
	files["README.md"] = file{data: []byte(projectReadme), mode: 0644}
	if err := d.Validate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(d)
	if err != nil {
		return err
	}
	files[DescriptorFile] = file{data: data, mode: 0644}
	if err = validateProjectFiles(files, disk); err != nil {
		return err
	}
	// Mkdir reserves the destination without replacing an existing empty directory.
	if err = os.Mkdir(directory, 0755); err != nil {
		return err
	}
	reserved, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	view, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer view.Close()
	if info, err := view.Stat("."); err != nil || !os.SameFile(reserved, info) {
		return errors.Join(err, fmt.Errorf("project directory changed identity"))
	}
	if _, err = disk.writeFiles(view, files); err != nil {
		return errors.Join(err, rollbackPaths([]createdPath{{directory, reserved}}))
	}
	return nil
}

// AddSkill imports only the declared closure and adds a descriptor binding.
// It preserves existing skill sources; plugin.yaml is reserialized atomically.
func AddSkill(root, name, workflow string) error {
	return addSkill(root, name, workflow, authoringIO())
}

func addSkill(root, name, workflow string, disk authorIO) (err error) {
	if !identity.MatchString(name) {
		return fmt.Errorf("invalid skill name %q", name)
	}
	view, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer view.Close()
	// Keep lock creation, sources, descriptor replacement and rollback on the
	// same opened project even if its pathname is replaced concurrently.
	lock, err := view.OpenFile(".plugin-author.lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("plugin authoring lock: %w", err)
	}
	lockInfo, err := lock.Stat()
	_ = lock.Close()
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, rollbackRootPaths(view, []createdPath{{".plugin-author.lock", lockInfo}}))
	}()
	d, captured, err := disk.load(root)
	if err != nil {
		return err
	}
	original := captured.files[DescriptorFile].data
	for _, s := range d.Skills {
		if s.Name == name {
			return fmt.Errorf("%s: skill %q already exists", DescriptorFile, name)
		}
	}
	skill, files, err := importWorkflow(name, workflow)
	if err != nil {
		return err
	}
	files[skill.Path] = file{data: skillText(name), mode: 0644}
	files[path.Join("fixtures", name, "example.yaml")] = file{data: []byte(fixtureText(name, true)), mode: 0644}
	d.Skills = append(d.Skills, skill)
	if err = d.Validate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(d)
	if err != nil {
		return err
	}
	for p := range files {
		if err := checkNewPath(root, p); err != nil {
			return err
		}
	}
	// Admit the complete proposed project from the exact captured source bytes.
	// A fresh collector applies the same aggregate limits as a subsequent Load.
	combined := make(map[string]file, len(captured.files)+len(files))
	for name, source := range captured.files {
		combined[name] = source
	}
	for name, source := range files {
		combined[name] = source
	}
	combined[DescriptorFile] = file{data: data, mode: 0644}
	if err = validateProjectFiles(combined, authoringIO()); err != nil {
		return err
	}
	// Prepare the updated descriptor before writing new sources, then rename it
	// atomically only after all exclusive file creations succeed.
	tmpName := ".plugin-descriptor-" + rand.Text()
	tmp, err := view.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	tmpInfo, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return err
	}
	defer func() { err = errors.Join(err, rollbackRootPaths(view, []createdPath{{tmpName, tmpInfo}})) }()
	if _, err = tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	rollback, err := disk.writeFiles(view, files)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, rollback())
		}
	}()
	latest, err := view.ReadFile(DescriptorFile)
	if err != nil {
		return err
	}
	if string(original) != string(latest) {
		return fmt.Errorf("%s changed during import; descriptor update refused", DescriptorFile)
	}
	if err := checkRootIdentity(view); err != nil {
		return err
	}
	return disk.rename(view, tmpName, DescriptorFile)
}

// validateProjectFiles validates only the supplied declared files in a private
// directory. Cleanup reopens owned read-only directories before removing them.
func validateProjectFiles(files map[string]file, disk authorIO) (err error) {
	stage, err := os.MkdirTemp("", ".plugin-validate-")
	if err != nil {
		return err
	}
	info, err := os.Lstat(stage)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rollbackPaths([]createdPath{{stage, info}})) }()
	view, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer view.Close()
	cleanup, err := disk.writeFiles(view, files)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, cleanup()) }()
	_, err = Load(stage)
	return err
}

func importWorkflow(name, source string) (Skill, map[string]file, error) {
	source, err := filepath.Abs(source)
	if err != nil {
		return Skill{}, nil, err
	}
	c, entry, namespaced, err := collectImport(source)
	if err != nil {
		return Skill{}, nil, err
	}
	prefix := path.Join("imports", name)
	if !namespaced {
		prefix = path.Join(prefix, "workflows")
	}
	files := map[string]file{}
	for p, f := range c.files {
		if c.loaded[p] != nil {
			f.data, err = rewriteWorkflow(f.data, prefix)
			if err != nil {
				return Skill{}, nil, err
			}
		}
		files[path.Join(prefix, p)] = f
	}
	return Skill{Name: name, Path: path.Join("skills", name, "SKILL.md"), Workflow: path.Join(prefix, entry)}, files, nil
}

// A FILE alone does not identify its workspace. With reusable refs, check only
// their exact declared paths at ancestor roots and require one consistent closure.
// Without reusable refs, retain the containing workflows/ parent (or FILE's dir).
func collectImport(source string) (*collector, string, bool, error) {
	base := filepath.Dir(source)
	root := base
	namespaced := false
	for probe := base; ; probe = filepath.Dir(probe) {
		if filepath.Base(probe) == "workflows" {
			root = filepath.Dir(probe)
			namespaced = true
			break
		}
		if filepath.Dir(probe) == probe {
			break
		}
	}
	entry, err := filepath.Rel(root, source)
	if err != nil {
		return nil, "", false, err
	}
	initial := newCollector(root)
	data, err := initial.read(filepath.ToSlash(entry))
	if err != nil {
		return nil, "", false, err
	}
	w, err := workflows.Parse(data)
	if err != nil {
		return nil, "", false, fmt.Errorf("%s: %w", source, err)
	}
	var refs []string
	for _, job := range w.Jobs {
		if job.Uses != "" {
			ref, err := workflows.CanonicalLocalRef(job.Uses)
			if err != nil {
				return nil, "", false, fmt.Errorf("%s: %w", source, err)
			}
			refs = append(refs, ref)
		}
	}
	var selected *collector
	var selectedEntry string
	var firstError error
	for count, candidate := 0, root; ; count, candidate = count+1, filepath.Dir(candidate) {
		if count >= 200 {
			return nil, "", false, fmt.Errorf("%s: source root ancestry exceeds 200 directories", source)
		}
		entry, err := filepath.Rel(candidate, source)
		if err != nil {
			return nil, "", false, err
		}
		c := newCollector(candidate)
		// Avoid reading any candidate's assets unless every direct reusable ref
		// exists there. This is an exact-path check, never a repository search.
		for _, ref := range refs {
			if err = c.safe(ref); err != nil {
				break
			}
		}
		if err == nil {
			err = c.visit(filepath.ToSlash(entry), 0)
		}
		if err == nil {
			if selected != nil {
				return nil, "", false, fmt.Errorf("%s: ambiguous source root: both %s and %s contain its declared workflow closure", source, selected.root, candidate)
			}
			selected, selectedEntry = c, filepath.ToSlash(entry)
		} else if firstError == nil {
			firstError = err
		}
		if len(refs) == 0 || filepath.Dir(candidate) == candidate {
			break
		}
	}
	if selected == nil {
		return nil, "", false, fmt.Errorf("%s: no consistent source root for declared workflow closure: %w", source, firstError)
	}
	return selected, selectedEntry, namespaced, nil
}

func checkNewPath(root, name string) error {
	p := root
	for _, part := range strings.Split(name, "/") {
		p = filepath.Join(p, part)
		info, err := os.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s: destination symlink is unsupported", p)
		}
		if p == filepath.Join(root, filepath.FromSlash(name)) || !info.IsDir() {
			return fmt.Errorf("%s: destination already exists", p)
		}
	}
	return nil
}

type createdPath struct {
	name string
	info fs.FileInfo
}

// Rollback removes only entries created by this attempt, never existing paths
// or a replacement inode. Remove leaves directories containing other files intact.
func rollbackPaths(created []createdPath) error {
	var failures []error
	for i := len(created) - 1; i >= 0; i-- {
		entry := created[i]
		current, err := os.Lstat(entry.name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !os.SameFile(entry.info, current) {
			failures = append(failures, fmt.Errorf("%s changed identity; retained during rollback", entry.name))
			continue
		}
		if err := os.Remove(entry.name); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) != 0 {
		return fmt.Errorf("rollback newly created paths: %w", errors.Join(failures...))
	}
	return nil
}

func createParents(root *os.Root, name string, created *[]createdPath) error {
	parent := "."
	for _, part := range strings.Split(path.Dir(name), "/") {
		if part == "." {
			continue
		}
		parent = filepath.Join(parent, part)
		err := root.Mkdir(parent, 0755)
		if err != nil && !os.IsExist(err) {
			return err
		}
		info, statErr := root.Lstat(parent)
		if statErr != nil {
			return statErr
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s: requires a directory without symlinks", parent)
		}
		if err == nil {
			*created = append(*created, createdPath{parent, info})
		}
	}
	return nil
}

func setDirectoryMode(root *os.Root, entry createdPath, mode fs.FileMode) error {
	current, err := root.Lstat(entry.name)
	if err != nil {
		return err
	}
	if !current.IsDir() || !os.SameFile(entry.info, current) {
		return fmt.Errorf("%s changed identity; directory permissions retained", entry.name)
	}
	directory, err := openSourceFile(root, entry.name)
	if err != nil {
		return err
	}
	opened, err := directory.Stat()
	if err == nil && !os.SameFile(entry.info, opened) {
		err = fmt.Errorf("%s changed identity; directory permissions retained", entry.name)
	}
	if err == nil {
		err = directory.Chmod(mode)
	}
	return errors.Join(err, directory.Close())
}

func (disk authorIO) writeFiles(root *os.Root, files map[string]file) (undo func() error, err error) {
	var created []createdPath
	var directories []struct {
		entry createdPath
		mode  fs.FileMode
	}
	undo = func() error {
		var failures []error
		// Finalized read-only directories must be writable before owned children
		// can be removed. Existing or replacement directories are never chmodded.
		for _, directory := range directories {
			if err := setDirectoryMode(root, directory.entry, directory.mode|0700); err != nil && !os.IsNotExist(err) {
				failures = append(failures, err)
			}
		}
		return errors.Join(append(failures, rollbackRootPaths(root, created))...)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, undo())
		}
	}()
	names := make([]string, 0, len(files))
	for p := range files {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		if err := checkNewRootPath(root, p); err != nil {
			return undo, err
		}
		target := filepath.FromSlash(p)
		if err := createParents(root, p, &created); err != nil {
			return undo, err
		}
		if files[p].mode.IsDir() {
			if err := root.Mkdir(target, files[p].mode.Perm()|0700); err != nil {
				return undo, err
			}
			info, err := root.Lstat(target)
			if err != nil {
				return undo, err
			}
			created = append(created, createdPath{target, info})
			directories = append(directories, struct {
				entry createdPath
				mode  fs.FileMode
			}{createdPath{target, info}, files[p].mode.Perm()})
			continue
		}
		f, err := disk.create(root, filepath.Join(root.Name(), target), files[p].mode)
		if err != nil {
			return undo, err
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return undo, err
		}
		created = append(created, createdPath{target, info})
		n, err := f.Write(files[p].data)
		if err == nil && n != len(files[p].data) {
			err = io.ErrShortWrite
		}
		closeErr := f.Close()
		if err != nil {
			return undo, err
		}
		if closeErr != nil {
			return undo, closeErr
		}
	}
	// Populate every child before applying declared permissions. Finalize deepest
	// directories first while their parents are still writable and searchable.
	for i := len(directories) - 1; i >= 0; i-- {
		if err := setDirectoryMode(root, directories[i].entry, directories[i].mode); err != nil {
			return undo, err
		}
	}
	return undo, checkRootIdentity(root)
}
func skillText(name string) []byte {
	return []byte("---\nname: " + name + "\ndescription: Run the " + name + " workflow against the target workspace.\n---\n\nRun the bound workflow with inputs declared in its workflow_call contract.\nKeep runtime permissions and credentials in the target workspace's agents.yml.\n")
}
func fixtureText(name string, imported bool) string {
	if imported {
		return "schema-version: 1\n# Add scripted responses and assertions for the imported workflow before plugin test.\ncases: []\n"
	}
	return "schema-version: 1\ncases:\n  - name: success\n    skill: " + name + "\n    inputs: {task: Say hello}\n    operations:\n      - uses: agent/run\n        result: {text: Hello}\n    expect:\n      state: succeeded\n      invocation-count: 1\n"
}

const exampleWorkflow = `name: Example workflow skill
on:
  workflow_call:
    inputs:
      task:
        type: string
        required: true
    outputs:
      result:
        value: ${{ jobs.main.outputs.result }}
jobs:
  main:
    outputs:
      result: ${{ steps.task.outputs.text }}
    steps:
      - id: task
        uses: agent/run
        with:
          agent: agents/task.yaml
          prompt: ${{ inputs.task }}
`
const exampleAgent = `name: "task"
description: "Complete the supplied workflow task."
instructions: "Complete the supplied task. Respect the target workspace permissions."
`
const codexTemplate = `# Example only: review and copy into the TARGET workspace's agents.yml.
# Scaffolding never changes target configuration or invokes a provider.
agents:
  codex:
    provider: codex-app-server
    authentication: {mode: native}
    sandbox: read-only
`
const claudeTemplate = `# Example only: review and copy into the TARGET workspace agents.yml.
# Set bridge to a separately installed, locked Claude SDK bridge.
# Supply an existing token via the named environment variable; do not log in implicitly.
agent-runtime: claude
agents:
  claude:
    provider: claude-sdk
    bridge: /absolute/path/to/bridge/claude/bridge.mjs
    authentication: {mode: native, credential-env: CLAUDE_CODE_OAUTH_TOKEN}
    tools: []
`
const projectReadme = `# Workflow plugin project

Developer-owned sources are plugin.yaml, skills/, workflows/ (or imports/),
config/ and fixtures/. plugin build generates platform manifests and launchers
into a separate output directory; do not hand-maintain them.

SKILL.md owns discovery names, descriptions and instructions. The descriptor binds
each skill to a workflow. Workflow on.workflow_call.inputs owns the input contract.
Plugin version and exact engine-version are independent semantic versions.

The example uses agent/run with a portable YAML definition. Edit the workflow and
skill instructions, and maintain scripted fixture responses and assertions.
Imported workflows receive an empty fixture template that needs authored cases.
Fixtures are deterministic control-flow evidence, not live host/model acceptance.
Use plugin check, plugin test and plugin build for deterministic validation and packaging.

Provider credentials, runtime limits and permissions belong to the target
workspace's agents.yml. config/ contains examples only and is never installed as
authority. Host selection (codex/claude) is independent from execution provider.
Scaffolding does not install dependencies, contact services or start a provider.
`

func checkNewRootPath(root *os.Root, name string) error {
	p := "."
	for _, part := range strings.Split(name, "/") {
		p = filepath.Join(p, part)
		info, err := root.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s: destination symlink is unsupported", p)
		}
		if p == filepath.FromSlash(name) || !info.IsDir() {
			return fmt.Errorf("%s: destination already exists", p)
		}
	}
	return nil
}

func rollbackRootPaths(root *os.Root, created []createdPath) error {
	var failures []error
	for i := len(created) - 1; i >= 0; i-- {
		entry := created[i]
		current, err := root.Lstat(entry.name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !os.SameFile(entry.info, current) {
			failures = append(failures, fmt.Errorf("%s changed identity; retained during rollback", entry.name))
			continue
		}
		if err := root.Remove(entry.name); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) != 0 {
		return fmt.Errorf("rollback newly created paths: %w", errors.Join(failures...))
	}
	return nil
}

func checkRootIdentity(root *os.Root) error {
	owned, err := root.Stat(".")
	if err != nil {
		return err
	}
	current, err := os.Lstat(root.Name())
	if err != nil {
		return err
	}
	if !os.SameFile(owned, current) {
		return fmt.Errorf("%s changed identity; project retained for inspection", root.Name())
	}
	return nil
}
