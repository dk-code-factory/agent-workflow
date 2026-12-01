package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Use the shipped fixture ports, role restoration and worker scheduler. Tests
// own all input/state directories and mutate sources only after real Prepare.
func prepareSkillFixture(t *testing.T, root string) (*fixtureEngine, *workflows.Run, fixtureSource) {
	t.Helper()
	captured, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	cases, err := readFixtures(root, captured)
	if err != nil || len(cases) != 1 {
		t.Fatal(cases, err)
	}
	source := cases[0]
	ports := newFixturePorts(source.test.Operations)
	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	if err = os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	e := &workflows.Executor{WorkspaceDir: workspace, MaxParallel: 1, Slots: make(chan struct{}, 1), Agents: &fixtureNative{ports: ports, config: fixtureSkillConfig(source.test.Runtime, source.test.SkillProfile), skillProfile: source.test.SkillProfile}, Actions: ports, Boundary: ports, ResolveSkillPackage: ResolveSkillPackage}
	e.Capacity = &workflows.Capacity{Slots: e.Slots}
	engine := &fixtureEngine{dir: dir, executor: e, ports: ports}
	e.RoleRunner = func(raw json.RawMessage) (workflows.AgentRunner, error) { return engine.restore(raw) }
	if err = engine.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.close(); err != nil {
			t.Error(err)
		}
		if err := removeFixtureDirectory(dir); err != nil {
			t.Error(err)
		}
	})
	admission, err := captured.Admission(source.test.Skill)
	if err != nil {
		t.Fatal(err)
	}
	run, err := e.Prepare(t.Context(), workflows.RunRequest{Ref: admission.Binding.Workflow, Package: admission, Inputs: source.test.Inputs, Secrets: source.test.Secrets})
	if err != nil {
		t.Fatal(err)
	}
	return engine, run, source
}

func reopenSkillFixture(t *testing.T, engine *fixtureEngine) {
	t.Helper()
	if err := engine.close(); err != nil {
		t.Fatal(err)
	}
	if err := engine.start(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestPluginFixtureSkillPackageInputs(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"valid", "digest", "relative", "unknown", "symlink", "resource"} {
		t.Run(variant, func(t *testing.T) {
			packageRoot := filepath.Join(canonicalPluginTempDir(t), "package")
			if err := Init(packageRoot, "probe", "1.2.3", ""); err != nil {
				t.Fatal(err)
			}
			captured, err := Capture(packageRoot)
			if err != nil {
				t.Fatal(err)
			}
			ref := workflows.SkillPackageReference{Root: packageRoot, Digest: captured.Digest(), Skill: "probe"}
			want := ""
			switch variant {
			case "digest":
				ref.Digest, want = strings.Repeat("0", 64), "digest changed"
			case "relative":
				ref.Root, want = ".", "absolute"
			case "unknown":
				ref.Skill, want = "unknown", "unknown"
			case "symlink":
				data, err := os.ReadFile(filepath.Join(packageRoot, "plugin.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				put(t, packageRoot, "plugin.yaml", string(data)+"\nresources: [skills/probe]\n")
				if err := os.Symlink(filepath.Join(packageRoot, "skills/probe/SKILL.md"), filepath.Join(packageRoot, "skills/probe/alias")); err != nil {
					t.Fatal(err)
				}
				want = "symlink"
			case "resource":
				data, err := os.ReadFile(filepath.Join(packageRoot, "plugin.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				put(t, packageRoot, "outside.txt", "Outside selected skill.")
				put(t, packageRoot, "plugin.yaml", string(data)+"\nresources: [outside.txt]\n")
				captured, err = Capture(packageRoot)
				if err != nil {
					t.Fatal(err)
				}
				ref.Digest, want = captured.Digest(), "outside the selected skill directory"
			}
			operations, expect := fixtureSkillOperation(fixtureSkillConsumption), "{state: succeeded, invocation-count: 1, sessions: 1}"
			if want != "" {
				operations, expect = "", "{error: '"+want+"', invocation-count: 0, sessions: 0}"
			}
			root := fixtureSkillProject(t, "claude-sdk", "exact", operations, expect)
			data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			cases := strings.SplitN(string(data), "      selected:", 2)
			tail := strings.SplitN(cases[1], "\n", 2)[1]
			encoded, _ := json.Marshal(map[string]any{"package": ref})
			put(t, root, "fixtures/example.yaml", cases[0]+"      selected: "+string(encoded)+"\n"+tail)
			r := fixtureReport(t, root)
			if want == "" && (len(r.Cases[0].Skills) != 1 || !r.Cases[0].Skills[0].Complete || r.Cases[0].Skills[0].SourceDigest != ref.Digest) {
				t.Fatal("package fixture did not retain selected package identity", r)
			}
		})
	}
}

const fixtureCalledSkill = `on: {workflow_call: {inputs: {supplied: {type: skill, required: true}, task: {type: object, required: true}}}}
jobs:
  work:
    steps:
      - id: selected
        uses: agent/run
        with:
          agent: {select: '${{ inputs.task.role }}', definitions: {review: agents/task.yaml, alternate: agents/alternate.yaml}}
          prompt: Work.
          skill: {input: supplied, arguments: '${{ inputs.task.argument }}', evidence: {invocation: required}}
      - id: continued
        uses: agent/run
        with: {agent: '${{ steps.selected.outputs.agent }}', prompt: Continue.}
      - id: sibling
        uses: agent/run
        with: {agent: agents/task.yaml, prompt: Independent.}
`

func reusableSkillProject(t *testing.T, kind string) (string, []string, map[string]string) {
	t.Helper()
	root := fixtureSkillProject(t, "claude-sdk", "exact", "", "{state: succeeded, invocation-count: 6}")
	first, second := canonicalPluginTempDir(t), canonicalPluginTempDir(t)
	for i, directory := range []string{first, second} {
		put(t, directory, "SKILL.md", fmt.Sprintf("---\nname: probe\ndescription: Source %d.\n---\nOriginal source %d.\n", i, i))
	}
	inputs := map[string]any{"selected": map[string]any{"directory": first}, "alternate": map[string]any{"directory": second}}
	remove := []string{first, second}
	original := map[string]string{}
	for argument, directory := range map[string]string{"first": first, "second": second} {
		data, err := os.ReadFile(filepath.Join(directory, "SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		original[argument] = string(data)
	}
	if kind == "package" {
		packageRoot := filepath.Join(canonicalPluginTempDir(t), "package")
		if err := Init(packageRoot, "probe", "1.2.3", ""); err != nil {
			t.Fatal(err)
		}
		captured, err := Capture(packageRoot)
		if err != nil {
			t.Fatal(err)
		}
		inputs["alternate"] = map[string]any{"package": workflows.SkillPackageReference{Root: packageRoot, Digest: captured.Digest(), Skill: "probe"}}
		remove = append(remove, packageRoot)
		data, err := os.ReadFile(filepath.Join(packageRoot, "skills/probe/SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		original["second"] = string(data)
	}
	inputs["tasks"] = []any{map[string]any{"id": "one", "role": "review", "argument": "first", "source": inputs["selected"]}, map[string]any{"id": "two", "role": "alternate", "argument": "second", "source": inputs["alternate"]}}
	encoded, _ := json.Marshal(inputs)
	operations := "    operations:\n"
	for i := 1; i <= 6; i++ {
		operations += fmt.Sprintf("      - uses: agent/run\n        call: %d\n        result: {text: done}\n", i)
		if i == 1 || i == 4 {
			argument := "first"
			if i == 4 {
				argument = "second"
			}
			operations += strings.Replace(fixtureSkillConsumption, "arguments: exact", "arguments: "+argument, 1)
		}
	}
	put(t, root, "fixtures/example.yaml", "schema-version: 1\ncases:\n  - name: reusable\n    skill: sample\n    runtime: claude-sdk\n    skill-profile: "+fixtureClaudeSkillProfile+"\n    inputs: "+string(encoded)+"\n"+operations+"    expect: {state: succeeded, invocation-count: 6}\n")
	put(t, root, "workflows/main.yml", `on: {workflow_call: {inputs: {selected: {type: skill}, alternate: {type: skill}, tasks: {type: array}}}}
jobs:
  dispatch:
    uses: workflows/wrapper.yml
    with: {supplied: '${{ item.source }}', task: '${{ item }}'}
    for-each: {items: '${{ inputs.tasks }}', key: item.id}
`)
	put(t, root, "workflows/wrapper.yml", `on: {workflow_call: {inputs: {supplied: {type: skill}, task: {type: object}}}}
jobs: {dispatch: {uses: workflows/native.yml, with: {supplied: '${{ inputs.supplied }}', task: '${{ inputs.task }}'}}}
`)
	put(t, root, "workflows/native.yml", fixtureCalledSkill)
	put(t, root, "workflows/agents/alternate.yaml", exampleAgent+"model: alternate-model\n")
	return root, remove, original
}

func TestPluginFixtureReusableSkillRecoveryRetainsOriginalSourcesAndSiblings(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"directory", "package"} {
		t.Run(kind, func(t *testing.T) {
			root, remove, original := reusableSkillProject(t, kind)
			engine, prepared, _ := prepareSkillFixture(t, root)
			for _, directory := range append(remove, root) {
				if err := os.RemoveAll(directory); err != nil {
					t.Fatal(err)
				}
			}
			reopenSkillFixture(t, engine)
			engine.executor.Agents = &fixtureNative{ports: engine.ports, config: fixtureConfig("codex-app-server"), skillProfile: fixtureCodexSkillProfile}
			engine.executor.ResolveSkillPackage = func(context.Context, workflows.SkillPackageReference) (*workflows.SkillSource, error) {
				t.Fatal("recovery attempted to recapture a package")
				return nil, nil
			}
			run, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false)
			if err != nil || run.Status != workflows.RunStatusSucceeded {
				t.Fatal(run, err)
			}
			workers, err := engine.executor.Workers.List(t.Context(), run.ID)
			if err != nil || len(workers) != 4 || engine.ports.count() != 6 {
				t.Fatal(workers, engine.ports.count(), err)
			}
			selected := map[string]workflows.Worker{}
			for _, worker := range workers {
				if worker.Skill == nil {
					if worker.SkillEvidence != nil || worker.Remaining != 31 {
						t.Fatal("ordinary sibling inherited skill evidence or allowance", worker)
					}
					continue
				}
				selected[worker.Skill.Arguments] = worker
				wantModel := "fixture-model"
				if worker.Skill.Arguments == "second" {
					wantModel = "alternate-model"
				}
				if worker.Skill.Occurrence == "" || worker.Skill.Model != wantModel || worker.Definition.Model != wantModel || worker.Skill.Profile != fixtureClaudeSkillProfile || worker.Remaining != 30 || worker.SkillEvidence.Complete(worker.Skill) != nil {
					t.Fatal("original catalog controls or consumption were lost", worker)
				}
				assetRoot, err := engine.store.SkillAssets(t.Context(), worker.RunID, worker.Skill)
				if err != nil {
					t.Fatal(err)
				}
				retained, err := os.ReadFile(filepath.Join(assetRoot, filepath.FromSlash(worker.Skill.Binding.Entry)))
				if err != nil || string(retained) != original[worker.Skill.Arguments] {
					t.Fatal("retained entry differs from independent pre-admission source bytes", string(retained), err)
				}
				if _, err := retainedSkillDigest(workflows.SessionRequest{AgentRequest: workflows.AgentRequest{Skill: worker.Skill, SkillRoot: assetRoot}}); err != nil {
					t.Fatal("recovered worker did not retain actual original bytes", err)
				}
			}
			first, second := selected["first"], selected["second"]
			if len(selected) != 2 || first.ID == "" || second.ID == "" || first.ID == second.ID || first.SessionID == second.SessionID || first.Skill.ID == second.Skill.ID || first.Skill.Occurrence == second.Skill.Occurrence || first.Skill.Binding.SourceDigest == second.Skill.Binding.SourceDigest || first.Skill.Binding.Assets.ID == second.Skill.Binding.Assets.ID {
				t.Fatal("independent supplied occurrences shared identities", selected)
			}
			for _, offset := range []int{0, 3} {
				calls := engine.ports.invocations[offset : offset+3]
				if calls[0].Runtime != "claude-sdk" || calls[0].Session == "" || calls[0].Worker != calls[1].Worker || calls[0].Session != calls[1].Session || calls[1].RequestedSession != calls[0].Session || calls[2].Worker == calls[0].Worker || calls[2].Session == calls[0].Session {
					t.Fatal("continuation or sibling session was replaced", calls)
				}
			}
			reopenSkillFixture(t, engine)
			if resumed, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false); err != nil || resumed.Status != workflows.RunStatusSucceeded || engine.ports.count() != 6 {
				t.Fatal("completed recovery replayed operations", resumed, err, engine.ports.count())
			}
			after, err := engine.executor.Workers.List(t.Context(), prepared.ID)
			if err != nil || !reflect.DeepEqual(workers, after) || engine.ports.finish() != nil {
				t.Fatal("completed recovery changed original durable workers", workers, after, err)
			}
		})
	}
}

func TestPluginFixtureSkillEntryCatalogAndGateRecovery(t *testing.T) {
	t.Parallel()
	for _, catalog := range []bool{false, true} {
		t.Run(fmt.Sprint(catalog), func(t *testing.T) {
			operations := fixtureSkillOperation(fixtureSkillConsumption) + "      - uses: agent/run\n        call: 2\n        result: {text: continued}\n"
			root := fixtureSkillProject(t, "claude-sdk", "exact", operations, "{state: succeeded, invocation-count: 2, sessions: 1, worker-remaining: [30]}")
			data, err := os.ReadFile(filepath.Join(root, "workflows/main.yml"))
			if err != nil {
				t.Fatal(err)
			}
			workflow := string(data) + `      - id: approval
        uses: input/wait
        with: {prompt: "Approve?", evidence-id: skill-evidence}
      - uses: agent/run
        with: {agent: '${{ steps.selected.outputs.agent }}', prompt: Continue.}
`
			if catalog {
				workflow = strings.Replace(workflow, "agent: agents/task.yaml", "agent: {select: review, definitions: {review: agents/task.yaml}}", 1)
			}
			put(t, root, "workflows/main.yml", workflow)
			data, err = os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			controls := `    controls:
      - {action: interrupt, expect-state: interrupted, invocation-count: 1}
      - {action: reopen, invocation-count: 1}
      - {action: configure-runtime, runtime: codex-app-server, invocation-count: 1}
      - {action: answer, step: approval, value: {approved: true}, invocation-count: 1}
      - {action: resume, expect-state: succeeded, invocation-count: 2}
      - {action: reopen, invocation-count: 2}
      - {action: resume, expect-state: succeeded, invocation-count: 2}
`
			put(t, root, "fixtures/example.yaml", strings.Replace(string(data), "    expect:", controls+"    expect:", 1))
			r := fixtureReport(t, root)
			result := r.Cases[0]
			if len(result.Skills) != 1 || !result.Skills[0].Complete || result.Skills[0].Observations != 1 || len(result.Invocations) != 2 || result.Invocations[0].Worker != result.Invocations[1].Worker || result.Invocations[0].Session != result.Invocations[1].Session || result.Invocations[1].RequestedSession != result.Invocations[0].Session || result.Invocations[1].Runtime != "claude-sdk" {
				t.Fatal("gate recovery replaced original selected session/evidence", r)
			}
		})
	}
}

func TestPluginFixtureSkillReusableInvalidSelectionBeforeSelectedClaim(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"catalog", "source"} {
		t.Run(variant, func(t *testing.T) {
			root, _, _ := reusableSkillProject(t, "directory")
			data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			text := string(data)
			if variant == "catalog" {
				text = strings.Replace(text, `"role":"review"`, `"role":"unknown"`, 1)
			} else {
				other := canonicalPluginTempDir(t)
				put(t, other, "SKILL.md", "---\nname: probe\ndescription: Unadmitted.\n---\nDo not select these bytes.\n")
				line := strings.SplitN(strings.SplitN(text, "    inputs: ", 2)[1], "\n", 2)[0]
				var inputs map[string]any
				if err := json.Unmarshal([]byte(line), &inputs); err != nil {
					t.Fatal(err)
				}
				inputs["tasks"].([]any)[0].(map[string]any)["source"] = map[string]any{"directory": other}
				encoded, _ := json.Marshal(inputs)
				text = strings.Replace(text, line, string(encoded), 1)
			}
			put(t, root, "fixtures/example.yaml", text)
			engine, run, _ := prepareSkillFixture(t, root)
			_, err = engine.executor.Resume(t.Context(), run.ID, nil, false)
			want := "unknown admitted agent definition selection"
			if variant == "source" {
				want = "outside admitted entry inputs"
			}
			if err == nil || !strings.Contains(err.Error(), want) || engine.ports.count() != 0 {
				t.Fatal("invalid occurrence reached fixture dispatch", err, engine.ports.count())
			}
			attempts, err := engine.store.Attempts(t.Context(), run.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, attempt := range attempts {
				if attempt.StepID == "selected" {
					t.Fatal("invalid occurrence claimed a selected step", attempt)
				}
			}
			workers, err := engine.executor.Workers.List(t.Context(), run.ID)
			if err != nil || len(workers) != 0 {
				t.Fatal("invalid occurrence created a worker", workers, err)
			}
		})
	}
}

func editSkillFixtureState(t *testing.T, engine *fixtureEngine, statement string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(engine.dir, "state/state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	result, err := db.Exec(statement, args...)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		t.Fatal("fault must affect exactly one original record", rows, err)
	}
}

// Capture original durable bytes after fault injection. A rejected recovery
// must not repair, replace or reserialize the admitted run, worker or receipts.
func skillFixtureRecords(t *testing.T, engine *fixtureEngine, run string) map[string][]string {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(engine.dir, "state/state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	out := map[string][]string{}
	for name, query := range map[string]string{
		"run":         "SELECT record FROM runs WHERE id=?",
		"snapshot":    "SELECT snapshot FROM runs WHERE id=?",
		"workers":     "SELECT record FROM workers WHERE run_id=? ORDER BY id",
		"messages":    "SELECT m.record FROM messages m JOIN workers w ON w.id=m.worker_id WHERE w.run_id=? ORDER BY m.id",
		"occurrences": "SELECT record FROM iteration_plans WHERE run_id=? ORDER BY job_id",
		"manifests":   "SELECT a.manifest FROM helper_assets a JOIN run_helper_assets r ON r.asset_origin=a.origin_id AND r.asset_id=a.id WHERE r.run_id=? ORDER BY a.id",
	} {
		rows, err := db.Query(query, run)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			out[name] = append(out[name], string(raw))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestPluginFixtureSkillRetainedIntegrityRejectsBeforeResumeClaim(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"bytes", "manifest", "profile", "plan", "occurrence", "session", "evidence"} {
		t.Run(variant, func(t *testing.T) {
			root := fixtureSkillProject(t, "claude-sdk", "exact", fixtureSkillOperation(fixtureSkillConsumption), "{state: succeeded, invocation-count: 1}")
			late := variant == "occurrence" || variant == "session" || variant == "evidence"
			if late {
				data, err := os.ReadFile(filepath.Join(root, "workflows/main.yml"))
				if err != nil {
					t.Fatal(err)
				}
				put(t, root, "workflows/main.yml", string(data)+"      - id: approval\n        uses: input/wait\n        with: {prompt: 'Approve?', evidence-id: original-skill}\n")
			}
			engine, prepared, _ := prepareSkillFixture(t, root)
			if late {
				waiting, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false)
				if err != nil || waiting.Status != workflows.RunStatusWaiting || engine.ports.count() != 1 {
					t.Fatal("missing real pre-fault selected turn", waiting, err)
				}
			}
			before, snap, err := engine.store.Load(t.Context(), prepared.ID)
			if err != nil {
				t.Fatal(err)
			}
			workers, err := engine.executor.Workers.List(t.Context(), prepared.ID)
			if err != nil || late && (len(workers) != 1 || workers[0].SkillEvidence.Complete(workers[0].Skill) != nil) {
				t.Fatal("missing complete original evidence", workers, err)
			}
			if variant == "bytes" {
				plan := snap.Definitions[prepared.WorkflowRef].Jobs["main"].Steps[0].Skill
				assetRoot, err := engine.store.AssetBundlePath(plan.Binding.Assets)
				if err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(assetRoot, filepath.FromSlash(plan.Binding.Entry))
				if err := os.Chmod(file, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("tampered retained bytes"), 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(file, 0444); err != nil {
					t.Fatal(err)
				}
			}
			if err := engine.close(); err != nil {
				t.Fatal(err)
			}
			switch variant {
			case "manifest":
				originalRecords := skillFixtureRecords(t, engine, before.ID)
				db, err := sql.Open("sqlite", filepath.Join(engine.dir, "state/state.db"))
				if err != nil {
					t.Fatal(err)
				}
				_, updateErr := db.Exec("UPDATE helper_assets SET manifest=json_set(CAST(manifest AS TEXT),'$.entries[0].sha256','tampered') WHERE origin_id=?", before.ID)
				closeErr := db.Close()
				if updateErr == nil || updateErr.Error() != "constraint failed: helper asset manifests are immutable (1811)" || closeErr != nil {
					t.Fatal("manifest mutation did not reach the immutable storage guard", updateErr, closeErr)
				}
				if retained := skillFixtureRecords(t, engine, before.ID); !reflect.DeepEqual(originalRecords, retained) || engine.ports.count() != 0 {
					t.Fatal("refused manifest mutation changed original records or dispatched a turn", originalRecords, retained)
				}
				if err := engine.start(t.Context()); err != nil {
					t.Fatal(err)
				}
				run, err := engine.executor.Resume(t.Context(), before.ID, nil, false)
				if err != nil || run.Status != workflows.RunStatusSucceeded || engine.ports.count() != 1 || engine.ports.finish() != nil {
					t.Fatal("refused manifest mutation prevented original recovery", run, err)
				}
				afterWorkers, err := engine.executor.Workers.List(t.Context(), before.ID)
				if err != nil || len(afterWorkers) != 1 || afterWorkers[0].Skill == nil || afterWorkers[0].Skill.ID != snap.Definitions[prepared.WorkflowRef].Jobs["main"].Steps[0].Skill.ID || afterWorkers[0].SkillEvidence.Complete(afterWorkers[0].Skill) != nil {
					t.Fatal("original manifest recovery lost selected skill evidence", afterWorkers, err)
				}
				return
			case "profile":
				snap.Roles = json.RawMessage(strings.Replace(string(snap.Roles), fixtureClaudeSkillProfile, "tampered-profile", 1))
				raw, _ := json.Marshal(snap)
				editSkillFixtureState(t, engine, "UPDATE runs SET snapshot=? WHERE id=?", raw, before.ID)
			case "plan":
				plan := snap.Definitions[prepared.WorkflowRef].Jobs["main"].Steps[0].Skill
				plan.Arguments = "tampered"
				raw, _ := json.Marshal(snap)
				editSkillFixtureState(t, engine, "UPDATE runs SET snapshot=? WHERE id=?", raw, before.ID)
			case "occurrence":
				editSkillFixtureState(t, engine, "UPDATE iteration_plans SET record=json_set(CAST(record AS TEXT),'$.items[0].inputs.skill.arguments','tampered') WHERE run_id=? AND substr(job_id,1,7)='$skill/'", before.ID)
			case "session":
				editSkillFixtureState(t, engine, "UPDATE workers SET record=json_set(CAST(record AS TEXT),'$.session_id','foreign-session') WHERE id=?", workers[0].ID)
			case "evidence":
				editSkillFixtureState(t, engine, "UPDATE workers SET record=json_set(CAST(record AS TEXT),'$.skill_evidence.observations[0].body_sha256','tampered') WHERE id=?", workers[0].ID)
			}
			originalRecords := skillFixtureRecords(t, engine, before.ID)
			if err := engine.start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := engine.executor.Resume(t.Context(), before.ID, nil, false); err == nil || variant == "occurrence" && !strings.Contains(err.Error(), "skill occurrence identity changed") {
				t.Fatal("tampered original skill state did not reach its recovery guard", variant, err)
			}
			after, _, err := engine.store.Load(t.Context(), before.ID)
			if err != nil || before.Generation != after.Generation || before.Status != after.Status || before.Owner != after.Owner || engine.ports.count() != map[bool]int{false: 0, true: 1}[late] {
				t.Fatal("integrity rejection claimed work or replaced an original turn", before, after, err)
			}
			if retained := skillFixtureRecords(t, engine, before.ID); !reflect.DeepEqual(originalRecords, retained) {
				t.Fatal("rejected resume changed original durable record bytes", originalRecords, retained)
			}
			afterWorkers, err := engine.executor.Workers.List(t.Context(), before.ID)
			if err != nil || len(afterWorkers) != len(workers) || late && (afterWorkers[0].ID != workers[0].ID || afterWorkers[0].Remaining != workers[0].Remaining || afterWorkers[0].SkillActiveMessageID != workers[0].SkillActiveMessageID) {
				t.Fatal("rejection changed original worker identity or allowance", workers, afterWorkers, err)
			}
		})
	}
}

func TestPluginFixtureSkillUnselectedIterationCannotInheritEvidence(t *testing.T) {
	t.Parallel()
	for _, forged := range []bool{false, true} {
		t.Run(fmt.Sprint(forged), func(t *testing.T) {
			root, _, _ := reusableSkillProject(t, "directory")
			put(t, root, "workflows/native.yml", strings.Replace(strings.Replace(fixtureCalledSkill, "      - id: selected\n", "      - id: selected\n        if: '${{ inputs.task.selected }}'\n", 1), "      - id: continued\n", "      - id: continued\n        if: '${{ inputs.task.selected }}'\n", 1))
			data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			text := string(data)
			line := strings.SplitN(strings.SplitN(text, "    inputs: ", 2)[1], "\n", 2)[0]
			var inputs map[string]any
			if err := json.Unmarshal([]byte(line), &inputs); err != nil {
				t.Fatal(err)
			}
			tasks := inputs["tasks"].([]any)
			tasks[0].(map[string]any)["selected"] = true
			tasks[1].(map[string]any)["selected"] = false
			encoded, _ := json.Marshal(inputs)
			text = strings.Replace(text, line, string(encoded), 1)
			text = strings.SplitN(text, "    operations:", 2)[0] + "    operations:\n"
			for i := 1; i <= 4; i++ {
				text += fmt.Sprintf("      - uses: agent/run\n        call: %d\n        result: {text: done}\n", i)
				if i == 1 {
					text += strings.Replace(fixtureSkillConsumption, "arguments: exact", "arguments: first", 1)
				} else if forged && i == 4 {
					text += strings.Replace(fixtureSkillConsumption, "arguments: exact", "arguments: second", 1)
				}
			}
			text += "    expect: {state: succeeded, invocation-count: 4, sessions: 3}\n"
			put(t, root, "fixtures/example.yaml", text)
			r := Test(t.Context(), root)
			if forged {
				if r.Passed || len(r.Diagnostics) != 1 || !strings.Contains(r.Diagnostics[0].Reason, "fixture skill events have no admitted selected skill") {
					t.Fatal("unselected iteration accepted foreign evidence", r)
				}
			} else if !r.Passed {
				t.Fatal("selected/unselected control failed", r)
			}
			if len(r.Cases) != 1 || r.Cases[0].InvocationCount != 4 || len(r.Cases[0].Skills) != 1 || !r.Cases[0].Skills[0].Complete {
				t.Fatal("unselected iteration expanded the original skill", r)
			}
			calls := r.Cases[0].Invocations
			if calls[0].Worker != calls[1].Worker || calls[0].Session != calls[1].Session || calls[2].Worker == calls[0].Worker || calls[3].Worker == calls[0].Worker || calls[2].Worker == calls[3].Worker {
				t.Fatal("unselected iteration or sibling inherited original worker", calls)
			}
		})
	}
}

func TestPluginFixtureSkillResourcesRejectBeforeDispatch(t *testing.T) {
	t.Parallel()
	for _, resource := range []string{"missing.txt", "../outside.txt"} {
		t.Run(resource, func(t *testing.T) {
			root := fixtureSkillProject(t, "claude-sdk", "exact", "", "{error: 'skill resource', invocation-count: 0, sessions: 0}")
			data, err := os.ReadFile(filepath.Join(root, "workflows/main.yml"))
			if err != nil {
				t.Fatal(err)
			}
			put(t, root, "workflows/main.yml", strings.Replace(string(data), "arguments: ", "resources: ["+resource+"], arguments: ", 1))
			r := fixtureReport(t, root)
			if len(r.Cases[0].Skills) != 0 || len(r.Cases[0].Invocations) != 0 {
				t.Fatal("unavailable resource reached a worker turn", r)
			}
		})
	}
}
