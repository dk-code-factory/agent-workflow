# Workflow UI

`@agent-workflow/ui` embeds this repository's workflow definition authoring in a host application. It includes a job graph, step navigation, property forms, and synchronized YAML. Persistence, execution, filesystem resolution, credentials, and agent availability belong to the host.

Development requires Node 24. React exports support React 18 and 19. The browser targets are modern Chrome, Firefox, and Safari. The package is independent of the Go build. It is prepared for packing locally; it has not been published to a registry.

## Install and embed

Build and pack from this repository:

```sh
make ui-install ui-check ui-test ui-build
cd ui && npm pack
# In your application:
npm install /path/to/agent-workflow-ui-0.1.0.tgz
```

React applications import the styles once and give the component a container with a height:

```tsx
import { WorkflowEditor, WorkflowViewer } from '@agent-workflow/ui';
import '@agent-workflow/ui/style.css';

<div style={{ height: 800 }}>
  <WorkflowEditor
    source={yamlSource}
    theme="system"
    onChange={snapshot => setYamlSource(snapshot.source)}
    onSave={async snapshot => persist(snapshot.source)}
  />
</div>
```

`source` is the initial document and accepts subsequent host replacements. A different incoming source is staged when `hasLocalChanges` is true; the notice offers **Keep local** and **Use incoming**. The latter discards unapplied built-in fields and participating custom-renderer buffers without committing them and replaces source as one undoable edit. Clean editors and viewers accept replacements immediately. Repeated incoming values and current-source change echoes do not reopen notices or clear local protection. A newer distinct incoming value replaces the pending candidate. The editor keeps its own draft between host updates; an unchanged source prop does not reset the draft. `onChange` runs after edits and validation/save state changes. Inline React callbacks and catalogs are supported. Use `validationKey` to rerun validation when external policy or host context changes without a source edit. React and ReactDOM are peers and are external in the ES module build.

Plain JavaScript module consumers use:

```js
import { mountWorkflowEditor, mountWorkflowViewer } from '@agent-workflow/ui';
import '@agent-workflow/ui/style.css';

const editor = mountWorkflowEditor(document.getElementById('workflow'), {
  source: yamlSource,
  onChange: snapshot => console.log(snapshot.diagnostics),
});
editor.update({ theme: 'dark' });
const draft = editor.getSnapshot();
editor.destroy();
```

`update` merges options. Host document replacements participate in the same undo history. `getSnapshot` returns an independent copy. `pendingSourceReplacement` exposes the incoming candidate; `resolveSourceReplacement('keep-local' | 'use-incoming')` on the handle or document makes the same choice as the notice. Snapshots exclude unapplied inspector field text. `destroy` unmounts React, destroys CodeMirror, cleans up custom forms, and aborts pending validation. Destruction is unconditional: the embedding host owns confirmation or retention before destroying an editor, including React unmounts. Retain the instance to keep inspector text and history; a source snapshot alone cannot restore them. Each mount has its own document, selection, history, layout, and viewport.

For a framework-free HTML page, copy `dist/standalone.js` and `dist/style.css` to your application's static assets:

```html
<link rel="stylesheet" href="./style.css">
<div id="workflow" style="height:800px"></div>
<script src="./standalone.js"></script>
<script>
  const editor = AgentWorkflow.mountWorkflowEditor(
    document.getElementById('workflow'),
    { source: 'jobs: {hello: {steps: [{argv: [echo, hello]}]}}' }
  );
</script>
```

The IIFE includes React and the canvas/editor runtime. It needs no global framework installation. Both bundles use local styles and assets and make no provider, execution, or persistence requests.

## Snapshots, validation, and saving

A snapshot contains `source`, `workflow` when the current structure is usable, `previewWorkflow` for the last usable graph, `stale`, `diagnostics`, `revision`, history availability, and asynchronous save/validation state. `dirty` remains true until the current source matches a successful save and no built-in or reported custom inspector edits remain pending; initial documents have not yet been saved through this editor. Undoing back to saved source clears `dirty`. Host source updates are edits, not save acknowledgements. `hasLocalChanges` starts false and compares source against the initial document, latest accepted host replacement, or successful save, including pending built-in and reported custom inspector edits. This protection is separate from `dirty`; echoes and export do not acknowledge persistence or draft disposal. A stale asynchronous save cannot clear protection for a newer edit or accepted replacement. The source remains authoritative. Opening/exporting without changes preserves every byte, including line endings. Visual edits use YAML document nodes to preserve comments, mapping order, block prompts, and unrecognized fields; formatting can be normalized when an edit is serialized. Explicitly replacing a structured field replaces that subtree, including its comments.

Diagnostics identify their `source` (`parser`, `browser`, or `host`), severity, code, document path, and source location where available. Browser parsing enforces one document, the 4 MiB byte limit, bounded nesting, no aliases/merge keys/duplicate keys, field shapes, and unknown fields. Browser admission checks IDs, dependency integrity/cycles, command/action requirements, repeat bounds, and standalone restrictions. Unknown fields remain in the document for round trips. Duplicate dependencies are a browser warning (the runner currently accepts them), and new duplicate connections are rejected.

The browser does not evaluate expressions or provide a complete runner/runtime admission substitute. It inspects recognized dot-path references in `${{ ... }}` expressions and bare `if`/`repeat.until` conditions, excluding quoted operands. Only fields evaluated by the runner participate; names, callable defaults, and imported metadata remain literal. Bracket/computed paths are not rewritten. Role availability and reusable resolution can use optional `agents` and `workflows` catalogs; these checks are advisory and do not resolve files or nested calls. Structured output contracts need the runner's schema admission (including Go RE2 semantics), which is explicitly marked as a host check.

Workflow-local `step-definitions` and `use-definition` references remain in their
authoring form through visual edits, export and Undo/Redo. Imported uses show
**Reusable steps** and a **Step definition** field; declarations use YAML and
bindings use YAML or **Advanced parameters**. Basic names and bindings are checked
in the browser; the host admits expansion, types, placement, assets and expanded
result scopes. See [reusable step definitions](../docs/REUSABLE_STEPS.md).

Agent tasks use `uses: agent/run` with `with.agent` naming a canonical YAML agent definition or an expression returning an opaque agent reference. The inspector edits the definition reference, prompt, typed input, output contract, and all six ordered hook lists. Conversion review, Undo/Redo, and export preserve these declarations. Removed shorthand and role targets produce diagnostics. See [native agent tasks](../docs/AGENT_TASKS.md).

An external agent definition can request `tool-policy: read-only`. The host
admits supported runtime profiles and retains the exact grant; the browser does
not load that file or certify its policy. Native task result suggestions include
the optional controller evidence under `outputs.tool_policy`, including grant,
agent, original attempt and session fingerprint fields. These references remain
editable and survive export and Undo/Redo. A task without an admitted narrower
policy has no such evidence.

Choose **Conversation** to author a bounded conversation among 2–16 declared
roles. **Participants (YAML)** lists role IDs; **Starter** defaults to the first,
and **Finisher** must name a participant. Set **Prompt**, **Maximum turns**,
**Maximum messages**, and **Timeout**; omitted bounds default to 8 calls,
32 messages, and 2 minutes. Model, workspace, and structured output settings use
the existing `with` mapping. The browser checks memberships and declared bounds;
the host admits registered roles and adapters supporting resumable sessions and
managed messaging. Conversation results participate in prompt suggestions,
named output schemas, renames, duplication, and result wiring. Conversion confirms
discarded conversation settings, and Undo restores them.

YAML jobs can contain nested `parallel` and `sequence` blocks. Add them through
the palette and edit their children through **Parallel branches (YAML)** or
**Sequence steps (YAML)**, or directly in the source; nested leaves do not have
individual visual inspectors. Block inspectors support names, IDs and conditions.
Blocks require nonempty child lists and cannot mix leaf action fields or
`continue-on-error`. Results and IDs are job-scoped: parallel branches share
the incoming result snapshot, sequences see their own preceding children, and
all descendants become available after the join. Diagnostics and suggestions
observe those boundaries. The job-result picker includes nested producer leaves.
Reordering preserves anonymous descendant IDs; duplication assigns new IDs and
rewrites references inside the copy. Type conversion confirms discarded branches.

Durable `input/wait` steps use **Action target** and **Advanced parameters** to
edit required string `prompt` and `evidence-id` fields and an optional JSON
`payload`. YAML and visual edits preserve payloads and answer expressions. The
browser validates request shape; the host supplies an engine advertising
`durable-external-input-v1` and owns inspection, answer delivery and continuation.
See [durable external input](../docs/EXTERNAL_INPUT.md).

Registered Go `action/<name>` steps preserve custom parameters and use the existing
host action forms. The browser validates identifier syntax and reports registration
availability and typed schema validation as host checks. See the
[Go action contract](../docs/REGISTERED_ACTIONS.md) for execution and recovery.

The host can pass `agentRuntime` with the workspace's selected native task role.
Native task catalog warnings use this role, defaulting to `codex` when omitted.
Updating this metadata refreshes warnings without editing workflow YAML. Catalog
membership does not verify runtime authentication or provider capabilities.

```ts
const options = {
  source: yamlSource,
  agentRuntime: 'claude',
  agents: [{ id: 'claude', label: 'Claude' }],
  workflows: [{ id: 'workflows/classify.yml', label: 'Classifier', interface: {
    inputs: { task: { type: 'string', required: true }, retries: { type: 'number', default: 3 } },
    secrets: { token: { required: true } },
  } }],
  validate: async (snapshot, signal) => {
    const response = await fetch('/validate', {
      method: 'POST', body: snapshot.source, signal,
    });
    if (!response.ok) throw new Error('Validation unavailable');
    return response.json(); // Diagnostic[] with source: 'host'
  },
  onSave: async snapshot => {
    await saveDraft(snapshot.source);
  },
};
```

`validationKey` accepts a string or number identifying the host validation context; changing it reruns validation without editing the source. Superseded validation requests receive an aborted signal and their results are ignored even if the host ignores cancellation. Hook failures become diagnostics or `saveError` and are visible in the editor. Source edits clear old save errors; a failure for an older revision is ignored. Save and export accept drafts with diagnostics. The toolbar shows Unsaved changes, Saving…, Saved, or Save failed when host saving is available. Success applies only to the exact submitted source; newer source or inspector edits remain unsaved after it finishes. Export does not acknowledge host persistence. Set `exportFilename` to customize the default `workflow.yml` download name. Saving requires an `onSave` hook and is never automatic. Treat submitted sources and host validation as untrusted input on your server.

`WorkflowCatalogEntry` extends `CatalogEntry` with optional `interface.inputs`
and `interface.secrets` metadata. Input types match the runner: `string` (default),
`boolean`, `number`, `object`, and `array`, with optional `required` and `default`.
Secret definitions accept `required`. ID-only catalogs remain supported and show
an explanation of the advanced YAML fallback. Metadata supplies authoring controls;
the host still resolves workflows and validates calls. Shown defaults are never
inserted automatically. Named edits preserve unknown bindings and `secrets: inherit`
until the user explicitly configures named secrets.

Direct commands offer an executable and ordered argument rows, preserving empty
arguments, spaces, and quotes. Advanced array YAML remains available. Expression
fields offer **Use job result** to preview an output declaration, dependency, and
text insertion. Confirmation applies one transaction and Undo restores it in one
operation. Matching outputs are reused; conflicting names, cycles, and stale
previews are rejected. Cancellation does not edit the document.

Malformed or structurally unusable YAML retains its text and the last graph, marks the preview stale, and suspends visual edits until recovery. Syntax edits, property edits, and graph mutations share undo/redo. Uncommitted text in a form is applied on blur or Enter. YAML supports Mod-Z/Mod-Shift-Z/Mod-Y, search (Mod-F), and expression completion (Ctrl-Space) based on the cursor context. Multiline prompts and commands provide an Insert expression picker; literal metadata fields do not suggest expressions. Save and Mod-S synchronously apply pending built-in inspector fields before invoking optional save. Rejected edits keep their typed values, are marked invalid, and block saving; the first affected field is revealed and focused. Correct the edit or restore its stored value with Escape or Discard edit, then save again. Source documents with diagnostics can still be saved. Graph controls expose zoom and fit; Auto layout explicitly recalculates positions. The dependency checkboxes provide keyboard authoring without canvas gestures.

Diagnostics are keyboard-accessible buttons. In Visual and Split modes they reveal the matching inspector field, opening collapsed sections and the narrow inspector drawer; unsupported controls use YAML. YAML diagnostics focus and select their source range, including parser errors with a stale preview. Locations that cannot be resolved show an explanation. Complete a pending inspector edit or discard it with Escape before navigating. Navigation leaves source, undo history, and save state unchanged. Recognized `needs` references to existing jobs outside the consumer’s Dependencies produce advisory guidance; add dependencies explicitly.

Deleting a job or step shows referenced document paths and requires confirmation. Job deletion removes structural dependencies; expression references remain and produce diagnostics. Renaming a job, step, callable input/secret, or job output updates recognized references atomically. Guided interface and output sections also offer identifier fields and deletion-impact review. Before reordering, duplicating, deleting, or appending steps, existing unnamed steps receive their current `step_N` IDs. New steps get explicit unique IDs.

`WorkflowViewer` and `mountWorkflowViewer` retain navigation, source search, selection, expansion, zoom, and inspection while disabling document editing. Source can still be replaced by the host through `update`.

Selecting a job or step in the graph, navigation, or inspector reveals and selects its definition in the YAML source. Focus stays on the selected control. Re-selecting an element reveals it again after manually scrolling the source; opening YAML after a selection reveals that element too. Navigation does not change the document or undo history, and is suspended while the preview is stale.

## Custom action authoring

Host definitions change labels and authoring forms; they do not register runner actions or relax runner admission:

```ts
const actions = [{
  uses: 'agent/run',
  label: 'Reviewer',
  fields: [{ key: 'model', label: 'Review model', type: 'text' }],
  renderInspector(element, context) {
    const button = document.createElement('button');
    button.type = 'button';
    button.textContent = 'Use review prompt';
    button.disabled = context.readOnly;
    button.onclick = () => context.setField(['with', 'prompt'], 'Review this task');
    element.append(button);
    return () => { button.onclick = null; }; // Called on update/unmount
  },
}];
```

Fields support `text`, `textarea`, `boolean`, `number`, and `yaml`. Keys are relative to the step's `with` mapping. Numeric edits store finite numbers. A custom renderer gets a copied `step`, the absolute document `path`, `readOnly`, and a guarded `setField` accepting paths relative to that step. Respect `readOnly` in custom controls. Cleanup runs before a replacement render and when unmounted. Host-required field policies belong in additional validation. Built-in forms cover agent prompts/output contracts, direct argv commands, explicit shell commands, all five controller actions, reusable calls, conditions, repeats, and error handling. Guided callable fields cover input types/defaults, required secrets, and outputs; text, boolean, and number controls match their types, while object/array values use field YAML. Guided fields update individual paths; advanced mapping editors explain that applying YAML replaces the entire mapping and its comments.

Raw renderer controls that buffer text before calling `setField` participate through `context.reportDraft(pending, discard)`. Each renderer reports one aggregate pending flag, independently of built-in fields and other editors. Call it whenever the buffer changes and report `false` after applying or resetting it. `discard` must synchronously restore the control's stored value and cancel any queued commit; it must not apply text. The editor suppresses `setField` and reports during discard and disables both callbacks after cleanup. **Keep local** retains the buffer; **Use incoming** invokes discard before replacing source or moving focus. Source undo cannot restore discarded text.

Inside `renderInspector`, return cleanup for the buffered control:

```ts
const input = document.createElement('input');
const stored = String(context.step.with?.prompt ?? '');
input.value = stored;
input.readOnly = context.readOnly;
const discard = () => { input.value = stored; };
input.oninput = () => context.reportDraft(input.value !== stored, discard);
input.onblur = () => {
  if (input.value !== stored) context.setField(['with', 'prompt'], input.value);
  context.reportDraft(false, discard);
};
element.append(input);
return () => { input.oninput = null; input.onblur = null; };
```

While a renderer reports pending text, its DOM and copied context are retained through sibling value changes, argument-leaf edits, admitted job-result wiring, inline catalog replacements, host rerenders, theme updates, and current-source echoes. After it clears pending state, the next render reconciles the latest step/catalog. Arbitrary source edits, undo/redo, other structural edits, or changing the selected job/step, step ID/action kind, or read-only state end that renderer's lifetime; hosts own any additional retention before those transitions. Cleanup must release handlers and cancel delayed work. Unreported renderer state remains the host's responsibility. Reporting does not apply custom text on Save or serialize it into snapshots; the host controls custom apply behavior. A successful source save leaves reported buffers unsaved and protected. If discard throws, the incoming source remains pending and the failing renderer keeps its protection; the editor error alert shows the failure and the pending notice permits retry or Keep local. Custom discards run before built-in drafts reset, so a throwing custom discard preserves pending built-in fields. Already completed discards and arbitrary host effects are not rolled back. Keep local clears the discard error while retaining buffers; unrelated save errors remain. Imperative resolution throws the error to its caller.

## Styling and layout persistence

Set `theme` to `light`, `dark`, or `system` (default). Use the `tokens` option or scoped CSS custom properties: `--aw-bg`, `--aw-panel`, `--aw-text`, `--aw-muted`, `--aw-border`, `--aw-accent`, `--aw-focus`, `--aw-error`, `--aw-radius`, `--aw-syntax-key`, `--aw-syntax-string`, and `--aw-syntax-literal`. Token overrides belong in `tokens` because theme defaults are defined on the editor root. Styles are scoped to `.aw-editor`; React Flow also supplies its standard `.react-flow` styles. Focus indicators and reduced-motion preferences are supported. Container queries turn the side panels into drawers below 760px, independently for each instance. Narrow containers initially show Visual mode, with YAML and Split available; hidden panels are excluded from keyboard focus. Canvas resizing refits the graph, and new jobs avoid existing positions.

`layout` and `onLayoutChange` carry `{ positions, collapsed, viewport }` outside the workflow YAML. Store them separately, keyed by the host's document ID. Positions use job IDs as keys. Initial layout is automatic when positions are missing. Renames carry layout entries to the new ID; undo restores the document without rolling back navigation metadata.

```ts
mountWorkflowEditor(element, {
  source,
  layout: savedLayout,
  onLayoutChange: layout => persistLayout(documentID, layout),
});
```

## Development and verification

```sh
make ui-install
npm exec --prefix ui -- playwright install --with-deps chromium firefox webkit
make ui-check ui-test ui-browser-test
make test check
npm run dev --prefix ui
```

The playground loads all four repository examples and retains each editor instance in memory while the page is open, including invalid YAML, history, selection, and pending inspector edits. Switching reattaches its mount and applies the current theme. **Reset example** confirms before recreating only the active editor with original source and empty history/inspector drafts; layout and theme remain. Only layout is stored in local storage; reload clears drafts. Export YAML downloads an example-named file, and the playground offers no host Save action. Browser tests exercise module embedding under React 19/StrictMode, plain mounts, read-only controls, custom renderer cleanup, keyboard dependencies, independent instances, themes, and container resizing, real canvas gestures, controlled hosts, host form embedding, and WCAG contrast/focus checks. Packed consumer fixtures build a React 18 application and a standalone HTML page, then check loading and basic editing in Chromium, Firefox, and WebKit. The React 18 fixture typechecks `reportDraft` against the packed declarations; direct source-browser UF-47 cases exercise buffered renderer lifecycle behavior. Shared `testdata/ui-compat` cases run through JavaScript checks and Go `Parse`/`Validate`. `Workflow UI` is included in CI's required aggregate job. All these checks are deterministic and use no live providers or GitHub publication.

PR, merge-queue, and main-push CI run the complete Chromium project. The manual
and mandatory release [pre-release workflow](../.github/workflows/pre-release.yml)
runs Chromium, Firefox, and WebKit in parallel. Both workflows use the official
Playwright image with browsers and system libraries preinstalled. Keep its version
in `.github/workflows/test.yml` and `.github/workflows/pre-release.yml` aligned
with `@playwright/test` in `ui/package-lock.json` when updating Playwright. Regular
CI runs the flow gate, unit and type checks, builds the package and consumer
fixtures, and runs the complete Chromium project. Pre-release prepares those
checks and builds once, bundles all browser fixture pages, and shares that
immutable artifact across the three browser projects. Each browser job still
runs the flow gate. The bundled fixtures retain React development and StrictMode
checks. `Required` waits for Chromium in regular CI; `Pre-release Required` waits
for preparation, all three browsers and the full native/runtime suite before
release builds and publication.

Both workflows use the shared `.github/actions/ui-checks` action. Its default
`full` mode prepares and tests Chromium in CI; pre-release uses `prepare` in
workflow validation and `browser` in each dependent browser job.

To reproduce the prepared browser path locally, run `npm run build`,
`npm run test:consumers`, and `npm run build:browser` in `ui`, then run
`WORKFLOW_UI_PREBUILT=1 npm run test:browser`. Ordinary development and
`make ui-pr-check` continue to use the Vite development server without builds.

## Required flow gate

Every PR, including an unrelated PR, must pass this local command before it is
ready and again after relevant edits:

```sh
make ui-install
cd ui && npx playwright install --with-deps chromium
cd ..
make ui-pr-check BASE=origin/main
```

Use the PR target branch for `BASE`. If port 4173 is occupied, select a private
test port with `WORKFLOW_UI_TEST_PORT=4187 make ui-pr-check BASE=origin/main`.
The checker compares its merge base with
HEAD against the complete working tree (committed, staged, unstaged, and
untracked inputs). If history is missing it prints the exact fetch and rerun
commands; it never skips pairing silently. For discovery and synchronization
without launching browsers, run `make ui-flows-check BASE=origin/main`.
`make ui-flow-checker-test` runs disposable Git fixture tests of the gate itself.
Builds and type checks use TypeScript 7. The checker imports the AST API from
Microsoft's `@typescript/typescript6` compatibility package because TypeScript 7
does not expose the previous compiler API. The check and build scripts select
TypeScript 7 explicitly so hoisted compatibility executables cannot override it.

The [user flows](../docs/UI_USER_FLOWS.md) each link to their dedicated
`test/browser/flows/uf-NN.spec.ts`. IDs stay stable when flows are added or
removed. Tests interact with visible controls; host APIs set up fixtures and
inspect outcomes. The gate discovers cases through Playwright without launching
a browser. It rejects missing/duplicate/malformed IDs, missing/orphan specs,
broken links, focused tests, and skipped or expected-failure declarations.
At runtime every selected case must pass and execute a successful assertion in
its test body; an empty case or assertions only in setup hooks cannot cover a flow.

A changed UF section requires a substantive change to its owning test. A changed
test requires a substantive change to that UF section. Shared test imports are
followed in both revisions so removed imports and deleted helpers still count.
The browser HTML/TSX harness conservatively affects every harness flow. A helper
change can satisfy the test side of pairing, but every affected UF still needs
a prose update. Formatting, comments, and coverage-link edits do not count.
When behavior has not changed, revise the short **Coverage** note to explain the
new assertions or recovery scenario. Do not use timestamps, checksums, or empty
acknowledgments. Failures name the UF and title, changed file/section, missing
counterpart, repair action, and rerun command; shared helper failures identify
the affected group. CI emits the same findings as annotations and job summaries.

Browser selection is conservative:

- UF/spec changes select those flows; shared helper or fixture changes select
  their affected flows.
- UI source, styles, playground, examples, dependencies, and browser/build/gate
  configuration (including both CI and pre-release workflows and their shared
  `.github/actions/ui-checks` action, plus the Node toolchain in `images/pins.json`)
  select all flows.
- Unrelated changes still check all mappings but start no browser.

The local run uses Chromium, two workers, no retries, and automatic waiting.
It needs neither packed-consumer artifacts nor package builds or provider
credentials. Each Workflow UI CI job runs the structural gate before builds and
browser tests. PR pairing uses the actual PR base SHA with full Git
history. Merge queue, push, and reusable-workflow runs validate structure and
run all flows.
The existing Chromium/Firefox/WebKit suite executes the UF specs once alongside
technical embedding and packed-consumer checks, retaining traces and uploading
browser reports when it fails. Passing the gate establishes traceability and
executed assertions; reviewers still assess whether each test represents its
flow. The seven separately tracked UX issues remain outside this coverage work.

With installed dependencies and browsers on the implementation machine (Node 24,
two workers), structural validation took about 1 second; all 65 UF cases in
Chromium took 14.9 seconds, and the complete `make ui-pr-check` command including
checker self-tests took 23.7 seconds. These are local measurements, with targets
of roughly 2 seconds for structure and under 30 seconds for the full local run.
Unrelated-change fixtures verified that the command starts no browser.
