# UI user flows

These flows describe the current workflow editor and viewer from my point of
view as a user. They cover the UI in [`ui/`](../ui/README.md), including the
local playground. Each flow lists where I start, what I do, and what I see.

The host application supplies the document and may provide saving, validation,
agent choices, reusable workflows, and custom action forms. The embedded UI
authors workflow definitions; running workflows, monitoring runs, logging in,
and publishing pull requests are outside this UI. Adding a `github/pr` step
only changes the definition.

In keyboard shortcuts, **Mod** means Command on macOS and Ctrl elsewhere.
Property text fields apply when I leave them; Enter also applies single-line
fields. Escape discards an uncommitted field edit.

## Opening and navigating

### UF-01 — Explore an existing workflow

**UI tests**: [UI tests](../ui/test/browser/flows/uf-01.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Inspecting the shared native task first asserts its explicit definition path, focus and unchanged source/history. The test then replaces it with long command-only YAML to check selection and scrolling without moving focus, in both editor and viewer.

- **Starting point:** The host opens a workflow in the editor.
- **My flow:** I read the workflow name → inspect the job cards and dependency
  arrows → expand a job to see its steps → select a job or step.
- **What I see:** The inspector shows its properties. In Split or YAML mode,
  the matching YAML definition is selected and scrolled into view without
  taking keyboard focus away from the control I selected.

### UF-02 — Choose how I view the workflow

**UI tests**: [UI tests](../ui/test/browser/flows/uf-02.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  View switches preserve source and reveal the selected job when YAML opens.

- **Starting point:** A workflow is open.
- **My flow:** I choose **Visual**, **YAML**, or **Split** in the toolbar.
- **What I see:** I get the graph, the source editor, or both. My document stays
  the same. If I select an item in Visual mode and then open YAML, its source
  definition is revealed.

### UF-03 — Find a job or step

**UI tests**: [UI tests](../ui/test/browser/flows/uf-03.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Job metadata, step names/IDs, prompts, direct and shell commands,
  duplicate names across jobs, document order, result counts, clearing and no results.
  Pointer, Tab, arrow, Enter/Space and Escape navigation cover collapsed/offscreen
  steps, YAML reveal, viewer mode, scrollable narrow layouts and independent instances.
  Compact Split mode retains canvas space while results scroll.
  Navigation preserves source, revision, undo/redo history and dependency edges;
  form edits, undo and host replacements refresh results.

- **Starting point:** A workflow has several jobs or steps.
- **My flow:** In Visual or Split mode, I type in **Search workflow** to search
  document content → choose a matching job or step from the results → inspect
  its definition. I can Tab through the result buttons, move between them with
  Arrow Up/Down, and activate with Enter or Space. Escape clears the query and
  returns focus to the search input. **Search palette** filters palette entries
  and job navigation.
- **What I see:** A scrollable list in document order identifies each matching
  step's parent job and effective ID. A status announces the result count or
  **No results**; an empty or whitespace-only query hides the list. Selecting a
  result selects that exact definition in the inspector and YAML source, expands
  its parent if needed, and brings the target into view. Viewer mode supports the
  same navigation. Unrelated jobs dim while dependency arrows remain. Search,
  selection, expansion and viewport changes stay outside document undo history.

### UF-04 — Arrange the graph for easier reading

**UI tests**: [UI tests](../ui/test/browser/flows/uf-04.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Collapse, zoom, fit, auto layout, and dragging preserve workflow source; drag positions reach host layout storage. A 5,000-job dependency chain mounts and rearranges with bounded visible cards while preserving its YAML and reporting no browser errors. New cards with different heights preserve placement order around an existing position, ignore stale positions, and retain the original source while reusing one occupied-position list per placement pass.

- **Starting point:** I am viewing the graph.
- **My flow:** I pan or zoom → drag job cards → collapse or expand cards → use
  **Fit view** to see the graph, or **Auto layout** to rearrange it.
- **What I see:** The visual arrangement changes without changing the YAML.
  Whether the arrangement survives reopening depends on the host's layout
  storage.

### UF-05 — Navigate in a narrow container

**UI tests**: [UI tests](../ui/test/browser/flows/uf-05.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Narrow drawers isolate hidden content and keep YAML usable in a short container.

- **Starting point:** The editor is embedded in a narrow space.
- **My flow:** I use **palette**, **canvas**, and **inspector** to switch panels
  → select a job or step → switch to YAML or Split when I need the source.
- **What I see:** The editor initially uses Visual mode in a narrow container.
  Selecting an item opens the inspector; hidden side panels stay out of the
  keyboard tab order.

## Creating and configuring a workflow

### UF-06 — Start a new workflow

**UI tests**: [UI tests](../ui/test/browser/flows/uf-06.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The empty-source starter contains an explicit command step with no browser admission errors; Undo restores the empty source and Redo restores the exact starter source.

- **Starting point:** The host opens an empty document.
- **My flow:** I select **Create workflow** → inspect the first job → change
  the workflow name through **Workflow properties**.
- **What I see:** An untitled workflow appears with a manual trigger and one
  job containing an example direct command. I can use **Undo** to return to
  the empty document. I can also start by typing YAML myself.

### UF-07 — Change workflow properties and triggers

**UI tests**: [UI tests](../ui/test/browser/flows/uf-07.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Name, both trigger toggles, and the advanced trigger mapping update the definition.

- **Starting point:** An editable workflow is open.
- **My flow:** I select **Workflow properties** → edit **Name** → enable or
  disable **manual** and **workflow_call** under **Triggers**.
- **What I see:** The title and YAML reflect my changes. For other trigger
  settings, I open **Advanced trigger and interface YAML** and edit the mapping.

### UF-08 — Define a reusable workflow's interface

**UI tests**: [UI tests](../ui/test/browser/flows/uf-08.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Callable input type/default/required, secret identifiers, and output expressions are stored through guided controls. Boolean, numeric, and literal string defaults keep their types; object defaults use field YAML, and defaults have no result-binding control. Skill defaults use field YAML and preserve the explicit source mapping.

- **Starting point:** I have enabled **workflow_call** in Workflow properties.
- **My flow:** I open **Callable inputs**, **Callable secrets**, or **Callable
  outputs** → select **Add input**, **Add secret**, or **Add output** → edit
  the generated identifier and its settings.
- **What I see:** Inputs offer a type, a matching text, boolean, or number
  default control, field YAML for object/array/skill values, and a required checkbox;
  secrets offer a required checkbox; outputs offer a value expression. These
  controls define the interface, rather than entering actual secret values.

## Authoring jobs and dependencies

### UF-09 — Add a job

**UI tests**: [UI tests](../ui/test/browser/flows/uf-09.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Job creation assigns unique IDs and stores the edited name and runner.

- **Starting point:** I have a usable, editable workflow.
- **My flow:** I select **Add job** → edit **Job ID**, **Name**, and, if needed,
  **Runner** in the inspector.
- **What I see:** A new job with a unique ID and an example command appears,
  is selected, and is placed clear of existing cards.

### UF-10 — Make one job depend on another

**UI tests**: [UI tests](../ui/test/browser/flows/uf-10.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Real connector gestures connect two command-only jobs and reject a cycle without adding a dependency to the prerequisite, changing either command, or removing the accepted dependency.

- **Starting point:** My workflow has at least two jobs.
- **My flow:** I drag from the bottom connector of the prerequisite job to the
  top connector of the dependent job. Alternatively, I select the dependent
  job and check the prerequisite under **Dependencies**.
- **What I see:** An arrow and the corresponding YAML dependency appear.
  Self-dependencies, duplicate connections, and cycles are rejected with an
  error, leaving the dependency unchanged.

### UF-11 — Remove a dependency

**UI tests**: [UI tests](../ui/test/browser/flows/uf-11.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Unchecking a prerequisite removes both its structural dependency and graph edge.

- **Starting point:** A job depends on another job.
- **My flow:** I select the dependent job → uncheck the prerequisite in
  **Dependencies**.
- **What I see:** The dependency arrow and YAML entry are removed. I review
  diagnostics for expressions that may still rely on the removed dependency.

### UF-12 — Call another workflow

**UI tests**: [UI tests](../ui/test/browser/flows/uf-12.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Expression concurrency and nested workflow references retain their exact strings through guided name edits, export and Undo; host resolution still owns integer validation. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters. Cancelling the steps-discard confirmation preserves the source and selected kind; confirmed reusable conversion stores inputs and secrets and supports Undo. Catalog metadata supplies named typed fields and displays omitted defaults without storing them. Expression bindings, object YAML, unknown input and secret bindings with comments, and inherited secrets survive guided edits until explicit replacement. Imported iteration YAML retains its exact concurrency bound, including positive int64 values above JavaScript integer precision and explicitly tagged binary/underscore spellings, literal payloads and item input expressions through guided call/name edits, export, Undo and Redo.

- **Starting point:** I want a job to invoke a reusable workflow.
- **My flow:** If the host provides a catalog, I choose an entry under
  **Reusable workflows**. Otherwise, I select a job, change **Job kind** to
  **Reusable workflow**, and edit **Reusable workflow** → fill in the named call
  inputs and secrets when the host supplies interface metadata. I choose Literal,
  Expression, or field YAML for each input. Without metadata, the inspector
  explains the fallback to **Advanced call YAML**, including **Call inputs
  (YAML)** and **Call secrets (YAML)**.
- **What I see:** The job shows a reusable-call badge and reference instead of
  a step list. Before replacing existing steps, a confirmation names the
  configuration to discard. I can cancel; after confirming, **Undo** restores
  the prior definition in one edit. Defaults are shown without adding bindings.
  Guided fields preserve unknown bindings; inherited secrets stay inherited until
  I choose **Configure named secrets**. Advanced YAML explains whole-value replacement. To call the workflow over an ordered list, I author `for-each: {items, key, concurrency}` in YAML with `item`, `iteration.key`, and `iteration.number` input expressions. The optional `concurrency` accepts a positive integer or a whole expression and defaults to one. Guided call-input edits preserve that configuration; identity and evidence checks belong to the host runtime.

### UF-13 — Repeat a job until a condition is met

**UI tests**: [UI tests](../ui/test/browser/flows/uf-13.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Expression limits and an OR condition with AND precedence are entered through the repeat controls and retained through export and Undo/Redo. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Imported null values recover through guided controls; repeat configuration can be added and removed.

- **Starting point:** A job is selected.
- **My flow:** I open **Repeat** → enter a number or whole expression in **Maximum attempts** and a condition in **Until** →
  review the resulting YAML and diagnostics.
- **What I see:** The job card displays its repeat bound. **Remove repeat**
  removes the repeat configuration.

### UF-14 — Expose a job output

**UI tests**: [UI tests](../ui/test/browser/flows/uf-14.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Named output fields and advanced output mappings update the job definition.

- **Starting point:** A job is selected.
- **My flow:** I open **Job outputs** → select **Add output** → edit its
  identifier and **Output value**, using an expression when appropriate.
- **What I see:** The output is added to the job definition and becomes
  available in relevant expression suggestions. **Advanced output YAML** lets
  me edit the complete output mapping.

## Authoring steps

### UF-15 — Add a step to a job

**UI tests**: [UI tests](../ui/test/browser/flows/uf-15.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Command and conversation templates append unique explicit IDs and stay disabled without a sequential job, including after confirming replacement of steps by a reusable call. Conversation templates supply declared participants, a finisher, and bounded call/message/time settings.

- **Starting point:** I have selected a job with sequential steps.
- **My flow:** I choose a step template from **Add to workflow**, using
  **Search palette** if needed, or select **Add step** in the job inspector.
- **What I see:** A step with a unique explicit ID is appended and selected.
  Step templates are unavailable until I select a job and cannot be appended
  to a reusable-call job.

### UF-16 — Configure an agent task

**UI tests**: [UI tests](../ui/test/browser/flows/uf-16.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Imported agent definition selections are edited as structured YAML; literal catalogs, unknown names and dynamic paths receive diagnostics. Selection edits, correction, export and Undo/Redo preserve every declared role. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Agent settings include prompt, message, model, workspace, and structured output; imported empty and null command fields preserve agent inspection and produce no command-conflict errors for canonical native agent tasks, matching runner admission. Definition, prompt, and option edits retain multiline text and unrelated comments. Undoing the output-contract edit preserves the native definition and other options, and Redo restores the contract. Date prompts entered through the inspector are quoted so the runner admits them as strings. Named output schema references and workflow-local declarations survive prompt edits, contract edits, undo/redo, and YAML export; unknown names produce a field diagnostic that clears after correcting the contract. Conversation controls edit participants, starter, finisher, call/message budgets, timeout, prompt, and the existing output contract; an undeclared finisher produces a diagnostic that clears on repair. Command conversion lists discarded conversation fields, cancellation preserves them, and confirmed conversion reverses completely through Undo. Imported fractional conversation call and message budgets produce field errors instead of being truncated; replacing them with integer values through the visible YAML editor clears the errors and retains the declared bounds. Conversation-owned lifecycle hooks produce an explicit diagnostic; removing the unsupported hook through the YAML editor restores the conversation controls without offering handler settings. Opening Structured output for a selected skill exposes the JSON contract. Selected-skill JSON output rejects an implicit repair attempt; setting repair-attempts to zero clears the error and preserves that explicit policy through export, Undo and Redo.
 The Checklist YAML control edits the shared retry budget and ordered prompt, argv and shell stages with local retry limits. Invalid negative budgets produce a diagnostic that clears on repair; Undo, Redo and export preserve the configured limits and command arguments. Imported unquoted date arguments produce a checklist diagnostic; quoting them through the YAML editor clears it and preserves the string argument on export. Imported binary-tagged checklist prompt and argv values decode as strings, including BOM text, remain valid during prompt edits and Undo/Redo, and export with their decoded text.
- **Coverage:** Skill invocation YAML preserves the selected typed input, arguments, resource paths and required invocation evidence through correction, export and Undo/Redo. Supplied-skill selections also accept admitted agent catalogs and nested callable input arguments; catalog edits, invalid late argument repair, export and Undo/Redo preserve the selection. Reusable workflow input names remain declared skill inputs and source capture stays host-validated. A complete foreground Read child declaration retains its required evidence name, inherited model, resource subset and turn/call limits. Incomplete declarations and background execution produce diagnostics that clear after repair; Undo/Redo restores the exact controls and export retains the child allowance. Provider capability and workspace authority checks remain host-validated. Equivalent ./ resource spellings pass parent/child subset validation and survive export; a foreign child resource produces an error that clears after repair, with Undo/Redo retaining the exact authored paths.
- **Starting point:** I add or select an agent or conversation step.
- **My flow:** For a conversation I select **Conversation** under **Step type**,
  edit **Participants (YAML)**, **Starter**, **Finisher**, and bounded call, message,
  and timeout settings. For an agent I choose it under **Step type**, or edit **Action target**
  → write the **Prompt** → optionally set **Message**, **Model**, **Workspace**,
  a **Skill invocation (YAML)**, and a **Structured output contract (YAML)**. Imported named definition selections
  use **Agent definition selection (YAML)** to edit the selector and literal catalog.
  I optionally set **Checklist (YAML)** to define the shared retry budget and
  ordered verification stages, including stage retry limits and script checks.
- **Named contracts:** Declare a workflow-level `schemas` map in YAML, then set
  `schema: Review` inside the structured output contract to reuse its local
  `Review` declaration. Definitions and references remain in exported YAML.
- **What I see:** The step definition and graph label update. If the host
  supplies an agent catalog, an unavailable agent produces a warning. Output
  contracts may still require host validation before execution. Native `agent/run` tasks retain their definition reference and typed parameters while I edit their agent controls.

### UF-17 — Configure a direct command

**UI tests**: [UI tests](../ui/test/browser/flows/uf-17.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Executable and argument rows, working directories, timeouts, and direct-command labels reflect form edits. Keyboard addition, reordering, removal, narrow inspector layouts, and advanced array editing preserve spaces, quotes, and empty arguments. Narrow setup waits for the inspector heading focus that completes the responsive transition before typing, and verifies the executable in both its control and stored source before argument operations. Rejected executable drafts remain visible and block Save until discarded; viewer controls remain disabled.

- **Starting point:** I add **Direct command** or choose it under Step type.
- **My flow:** I enter **Executable**, edit each argument row, and use **Add
  argument**, **Move up**, **Move down**, or **Remove** → optionally set **Working
  directory** and **Timeout**. **Advanced command YAML** retains **Arguments (YAML
  array)** for direct array replacement.
- **What I see:** The step stores an argument array and is labelled as a direct
  command. Each row is exactly one argument, including spaces, quotes, or an empty
  string. An empty executable stays a rejected draft until corrected or discarded.

### UF-18 — Configure a shell command

**UI tests**: [UI tests](../ui/test/browser/flows/uf-18.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Shell, command, working directory, and timeout are stored through guided controls.

- **Starting point:** I add **Shell command** or choose it under Step type.
- **My flow:** I set **Shell** and write **Command** → optionally set **Working
  directory** and **Timeout**.
- **What I see:** The step stores the shell and command text, and the graph
  identifies it as a shell command.

### UF-19 — Add workspace, Git, or pull request actions

**UI tests**: [UI tests](../ui/test/browser/flows/uf-19.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Parameterized cases confirm discarding the starter command, author all five controller actions, and inspect each configured parameter.

- **Starting point:** I have selected a sequential job.
- **My flow:** I choose an action template → fill in its inspector fields →
  review the resulting YAML.
- **What I configure:**

  | Action | Fields I fill in |
  | --- | --- |
  | `workspace/create` | Commit and Independent workspace |
  | `workspace/snapshot` | Commit |
  | `workspace/integrate` | Path and Commits (YAML) |
  | `git/commit` | Path and Message |
  | `github/pr` | Path, Commit, Title, and Body |

- **What I see:** The action is part of the workflow definition. Authoring it
  does not create a workspace, commit, or pull request.

### UF-20 — Use a custom action form

**UI tests**: [UI tests](../ui/test/browser/flows/uf-20.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Host fields and the custom prompt renderer update the appended action parameters. Registered `action/<name>` forms edit bindings while preserving nested custom evidence parameters; browser validation reports that registration and typed schemas require the host runtime.

- **Starting point:** The host provides custom action choices and forms.
- **My flow:** I add the action from the palette or select its Step type →
  complete the custom fields in the inspector.
- **What I see:** My changes appear in the step's YAML parameters. Available
  controls depend on the host application.

### UF-21 — Change a step's type

**UI tests**: [UI tests](../ui/test/browser/flows/uf-21.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters. Incompatible step conversions list discarded fields, cancellation leaves source unchanged, and one Undo restores the original. Command conversions retain timeout/directory settings; Action target uses the same reviewed conversion and retains shared controller parameters. Keyboard Save retries a cancelled target with the latest active Message draft, including a newly populated Message, and submits the converted settings without restoring discarded parameters. Docker image-to-image conversions retain entrypoint, arguments and timeout; conversion to a direct command reviews discarded overrides and supports cancellation and exact Undo. The Docker conversion dialog is dismissed before its captured message is asserted, so an incorrect discard notice cannot leave the modal open on test failure. Native agent definition edits preserve prompts and options; command conversion names discarded task fields, cancellation preserves source, and Undo restores the task.

- **Starting point:** A step already has command or action settings.
- **My flow:** I select a different **Step type** → review any confirmation
  naming populated fields that will be discarded → cancel or confirm → fill
  in the new type's fields and inspect the YAML.
- **What I see:** Agent changes keep their parameters, including prompts.
  Switching between direct and shell commands keeps timeout and working
  directory. Controller actions keep parameters supported by both actions.
  Other incompatible settings are removed only after confirmation; the new
  type gets starting values. **Action target** follows the same rules.
  Cancellation preserves the document. If I edit a parameter and retry the
  pending target through keyboard **Save**, confirmation includes the latest
  populated settings before saving the converted definition. One **Undo**
  restores a conversion. Docker image changes preserve entrypoint/argument overrides;
  converting to another step kind reviews their removal.

### UF-22 — Control conditions and error handling

**UI tests**: [UI tests](../ui/test/browser/flows/uf-22.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Job and step conditions and error flags update the definition and graph indicators. Step handler controls author fallback, reporting, nested finalization, and a shared timeout; a focused prompt edit and export retain those lists, Undo restores the configured task, and an excessive timeout produces a diagnostic. YAML completion inside a nested fallback offers the redacted failed-task fields and inserts the selected prompt reference. A fallback prompt that traverses outputs beneath a scalar error field shows its complete invalid path in a diagnostic; correcting the reference clears it. Renaming an outer producer updates named schemas used by fallback and finalization, preserves a sibling's shadowed references through a separate schema, and survives export and Undo; deletion discloses those schema references before confirmation. A rename captured by a preceding handler sibling is rejected without changing source; correcting the ID preserves prompt and named-schema producers through export and Undo. Copying a parallel block skips generated producer IDs matching direct or nested handler siblings, preserves inherited prompt and named-schema references and local shadowing, and survives export and Undo; a structural block inside fallback is diagnosed.

- **Starting point:** I have selected a job or step.
- **My flow:** I enter **Condition** and optionally check **Continue on error**.
  For an agent or command step, I open **Failure handlers and finalization**,
  set **Handler timeout**, and author **Fallback steps (YAML)**, **Failure
  reporting steps (YAML)**, or **Finalization steps (YAML)** as step lists.
- **What I see:** The YAML updates and the graph shows the corresponding
  condition or error-handling indicator. The UI does not evaluate the condition
  or predict its execution result.
  `onError` can replace a failed task result, `onFailure` reports a remaining
  failure, and `finally` runs after success or safe failure. Cancellation and
  unsafe failures skip handlers. These hooks are step-only and support agents
  and commands. Handler prompts can reference redacted `failed.id`,
  `failed.uses`, `failed.prompt`, `error.message`, and `error.class`; source
  completion offers these fields inside a handler. These fields are scalar;
  accessing an output beneath one produces a diagnostic that clears when I
  restore the field reference. Lists accept nested handlers;
  the browser diagnoses invalid child steps, timeouts above five minutes, more
  than eight nested levels, and more than 100 handler steps per job. Agent and
  command leaves inside parallel or sequence blocks support the same handlers;
  structural blocks cannot own handlers or appear in handler lists. A handler
  sees its leaf's incoming results and preceding handler siblings, excluding
  concurrent branch siblings. Duplicating a block updates inherited producer
  references and named schemas while preserving local handler shadowing.
  Generated producer IDs avoid existing handler IDs throughout the copied block,
  including nested handlers, so copied references keep their original producer.
  Renaming a preceding outer step updates its references in named handler output
  schemas while preserving references to a handler sibling with the same ID.
  A new ID that would redirect a reference to a preceding handler sibling is
  rejected; I can choose another ID without changing the stored workflow.
  Deleting that producer includes those schema uses in the confirmation.

### UF-23 — Insert a reference into an expression

**UI tests**: [UI tests](../ui/test/browser/flows/uf-23.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Expression insertion replaces selected text and restores focus and a collapsed cursor immediately after the inserted reference, with animation frames paused, including replacement by the same expression; the next typed character stays before the preserved suffix. YAML completion places the cursor directly after an unfinished `steps.` expression, offers only preceding steps, and inserts the chosen stdout path inside that expression without adding another wrapper; property hints exclude literal fields. Native agent task prompts insert local fields from a named output schema and named dependency results; the current step is excluded from local suggestions. Command producers retain their explicit stdout output suggestion without an unavailable concise text suggestion. Entering a forward result reference with a symbol field shows its scope diagnostic; quoting the same text as a literal clears that diagnostic. Escaped-quote comparison operands and wrapped conditions containing quoted closing braces retain their forward-reference diagnostic; removing the condition's reference clears it. Shared schemas keep root and dependency inspector lists at 200 suggestions; workflow search opens the consumer prompt in the large dependency graph before checking its bounded picker, and typing a YAML path still finds a later producer's field beyond that initial list. Engine failure classification names are excluded from concise business-field suggestions; typing the engine classification and explicit `outputs.structured` business path preserves both references in the edited prompt. Multiline YAML interpolation completion reuses its existing wrapper. Imported LF and CRLF documents offer the same preceding-step suggestions before any edit, preserving the imported source until a suggestion is selected.

- **Starting point:** I am editing a field that supports expressions.
- **My flow:** I use field suggestions, choose **Insert expression…** in a
  supported multiline field, or press **Ctrl-Space** at the relevant YAML
  cursor position → select an input or output reference → continue typing.
- **What I see:** The expression is inserted at my cursor or replaces my text
  selection. Suggestions depend on context, including preceding steps and
  dependency outputs, and named dependency step results. Concise paths such as
  `steps.analyze.approved` and `needs.review.steps.analyze.approved` use known
  structured schema fields; `text` offers the completed text result. Literal
  metadata fields do not offer expressions. Lists show up to 200 suggestions;
  typing a more specific YAML path narrows completion to matching references.

## Revising and removing content

### UF-24 — Rename an identifier safely

**UI tests**: [UI tests](../ui/test/browser/flows/uf-24.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Conflicting IDs can be corrected; callable renames rewrite prompt references and named-schema enum expressions together. Deletion impact review includes the named declaration's field path, and confirmed deletion reports its missing input reference. Step renames update concise local and cross-job references, including named contracts; a declaration shared by other jobs is copied for the renamed job, preserving the other consumers and atomic undo/redo. Deleting a producer lists local and dependent consuming paths and leaves an unknown-step diagnostic after confirmation. YAML next-line whitespace around a legacy output reference preserves rename tracking, deletion impact and exact source restoration through Undo.

- **Starting point:** I select a job, step, callable interface entry, or job output.
- **My flow:** I edit **Job ID**, **Step ID**, or the entry's **Identifier** →
  apply the edit → review affected expressions and diagnostics.
- **What I see:** Recognized references update together with the identifier;
  job dependencies also follow job renames. Step renames update named results
  in dependent jobs as well as local expressions; deleting a referenced step
  exposes those consumers for review. Invalid or conflicting identifiers
  show an error so I can correct them. Computed or bracket-style expression
  references need manual review.

### UF-25 — Duplicate a job or step

**UI tests**: [UI tests](../ui/test/browser/flows/uf-25.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Job and step copies have unique identifiers and each duplication is undoable.

- **Starting point:** A job or step is selected.
- **My flow:** I select **Duplicate job** or **Duplicate step** → inspect the
  copy → adjust its name, settings, and references for its new purpose.
- **What I see:** A copy with a unique identifier appears. I can undo the
  duplication as one document change.

### UF-26 — Change the order of steps

**UI tests**: [UI tests](../ui/test/browser/flows/uf-26.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Reordering and duplicating unnamed command steps materializes stable IDs and preserves the job output reference; two Undo actions restore the exact original source and implicit IDs.

- **Starting point:** I select a step in a sequential job.
- **My flow:** I select **Move up** or **Move down** → review the step list and
  any expressions that depend on earlier steps.
- **What I see:** The graph and YAML show the new order. Existing unnamed
  steps receive explicit IDs before structural changes so their original
  identities are preserved. Boundary move buttons are disabled.

### UF-27 — Delete a job, step, input, secret, or output

**UI tests**: [UI tests](../ui/test/browser/flows/uf-27.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Deletion exposes structural impacts and consumed named-schema paths for local step references; Cancel preserves source and a host replacement invalidates a pending confirmation. Confirmed producer deletion reports the remaining named-contract reference, and Undo restores its source.

- **Starting point:** I select the item and its delete control.
- **My flow:** I read the confirmation and affected document paths → choose
  **Cancel** or **Confirm delete**.
- **What I see:** Cancel preserves the document. Confirmation removes the
  item; deleting a job also removes structural dependencies on it. Expression
  references remain and receive diagnostics so I can repair them. If the
  document changes while the dialog is open, I must review deletion again.

### UF-28 — Undo or redo my edits

**UI tests**: [UI tests](../ui/test/browser/flows/uf-28.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  YAML and form changes share Undo and Redo while subsequent typing stays at the restored cursor.

- **Starting point:** I have changed the document through forms, the graph, or YAML.
- **My flow:** I select **Undo** or **Redo**, or use **Mod-Z** and
  **Mod-Shift-Z** in the YAML editor; YAML also supports **Mod-Y** for redo.
- **What I see:** Document edits share a history across all three editing
  surfaces. Navigation, zoom, and card positions are separate from that history.
  While typing in a property field, native text undo applies to its local draft.

## Editing source and recovering from errors

### UF-29 — Edit or paste workflow YAML

**UI tests**: [UI tests](../ui/test/browser/flows/uf-29.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Pasting source updates the graph and retains comments and unfamiliar fields. Bounded `for-each` YAML accepts list expressions, literal payloads and a positive integer concurrency, diagnoses zero/negative/fractional/string/null bounds and malformed underscore-prefixed scalars without rewriting their source, diagnoses nonarray items and repeat conflicts, and recovers after correction. Durable `input/wait` YAML preserves JSON payloads and answer expressions, diagnoses missing evidence IDs and empty prompts, and supports correcting requests through the existing advanced parameter editor. Canonical native task source updates graph labels and inspector fields; removed agent shorthand, misplaced top-level prompts and nonstring prompts produce diagnostics, then source correction restores the canonical task. A nested canonical YAML definition path survives error recovery, a visual prompt edit, YAML export and Undo/Redo. Plain timestamp prompts receive the runner's string diagnostic; quoting the date clears it and retains the text.

- **Starting point:** I choose YAML or Split mode in an editable document.
- **My flow:** I type or paste YAML into **Workflow YAML** → inspect the graph,
  inspector, and diagnostics as the document updates.
- **What I see:** Usable source updates the visual representation. Comments
  and unfamiliar fields remain available in the source; visual edits may
  normalize formatting. Pasting source replaces text I select, rather than
  opening a file-import dialog. I can paste `uses: agent/run` tasks with `with.agent` pointing to a canonical YAML agent definition, `with.prompt`, and typed `with.input` data. Removed `agent:` shorthand and `agent/ROLE` actions produce diagnostics. Reusable jobs accept `for-each.items` as an array or a whole array expression and a required `key` expression, with optional positive integer `concurrency` defaulting to one. I correct diagnostics if I combine `for-each` with `repeat` or use it on a step job. For a durable question I use `input/wait`, supply `with.prompt` and `with.evidence-id`, and optionally add a JSON payload. I can edit the request through Advanced parameters and reference `steps.<id>.outputs.answer` in later steps. The host owns durable answer delivery and execution.

### UF-30 — Search and replace in YAML

**UI tests**: [UI tests](../ui/test/browser/flows/uf-30.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Search and replacement work in narrow light and dark containers with visible labels and focus restoration.

- **Starting point:** The YAML pane is visible and focused.
- **My flow:** I press **Mod-F** → enter my search → navigate matches → use the
  search panel's replacement controls when I want to change matching text.
- **What I see:** Matches are highlighted. Replacements update the workflow
  and can be undone; in the viewer I can search but cannot replace source.

### UF-31 — Fix validation problems

**UI tests**: [UI tests](../ui/test/browser/flows/uf-31.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Diagnostic buttons support mouse, Enter, and Space activation in Visual, Split, and YAML modes at desktop and narrow widths. They reveal inspector fields, expand cards and collapsed controls, or focus YAML ranges with CRLF normalization, including an exact EOF caret assertion for stale parser errors. Job-output reference diagnostics focus the consuming Output value while identifier diagnostics at the same path focus its Identifier. Host diagnostics also reveal guided command arguments and typed callable defaults. Long diagnostic identifiers use bounded visible labels while retaining full paths and working navigation. Whole-job configuration diagnostics use YAML instead of Job ID in Visual and Split modes; scalar action diagnostics still focus Action target, and identifier problems focus Job ID. Unsupported fields use YAML; narrow inspector-to-YAML fallback waits until the source pane becomes interactive before selecting and focusing the range, including repeated activation; unavailable locations explain the problem without moving selection; failed pointer navigation keeps the diagnostic focused for keyboard reactivation even when restoring a formerly focused inspector. Navigation preserves document state, save failures, inspector selection for unavailable fields, and independent editors, works for viewers, and protects active or rejected inspector drafts until completion or explicit discard; pending-edit cases select the starting step through its inspector link to keep canvas motion outside the recovery assertions. The invalid-command recovery setup selects its job and stable inspector step link before opening Advanced command YAML, avoiding a moving canvas hit target. Correcting the invalid command array clears browser errors; rejected host validation appears in diagnostics. The registered-action recovery case selects its job through the palette and its step through the inspector link to avoid initial canvas-selection timing; correcting the invalid name still clears browser errors and exposes the host registration/schema check without requiring agent parameters.

- **Starting point:** The diagnostics area reports warnings or errors.
- **My flow:** I expand diagnostics → read the message, document path, source,
  and line/column when available → activate the diagnostic to reveal its field or YAML range → correct it. If an inspector edit is pending, I complete it or press Escape to discard it before navigating again.
- **What I see:** Diagnostics and the YAML error count update. If host
  validation is configured, I may see **Validating…** while it runs. A host
  validation failure is reported as a diagnostic; browser checks alone do not
  guarantee that the runner will accept the workflow.

### UF-32 — Recover from malformed YAML

**UI tests**: [UI tests](../ui/test/browser/flows/uf-32.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Host replacement with malformed YAML first preserves pending fields for confirmation; Use incoming discards them before stale editing resumes. Malformed source retains its last preview until a YAML repair; stale previews discard unapplied property drafts before editing resumes.

- **Starting point:** My source becomes malformed or structurally unusable.
- **My flow:** I read **Stale preview — fix the YAML structure to resume visual
  editing.** → fix the YAML, or undo the breaking edit.
- **What I see:** My source stays available. If there was a usable graph, it
  remains visible as the last preview, while visual authoring is disabled and
  source navigation from the preview is suspended. Recovery restores visual
  editing. If no usable workflow exists, **Create workflow** offers a starter
  replacement that I can undo.

### UF-33 — Correct an invalid inspector field

**UI tests**: [UI tests](../ui/test/browser/flows/uf-33.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Correction, Escape, and Discard edit recover rejected YAML and identifier drafts; recovery alone never invokes saving.

- **Starting point:** A structured YAML field or identifier rejects my edit.
- **My flow:** I read the error → correct the value and apply it again, or press
  **Escape** in the field or select **Discard edit** to restore the stored value.
- **What I see:** An invalid YAML draft in a structured field does not replace
  the stored field value. The field is marked invalid and explains that its edit has not been applied. Escape and Discard edit restore the stored value and clear the rejection. I select Save again after recovery.

## Saving, viewing, and the playground

### UF-34 — Save my workflow

**UI tests**: [UI tests](../ui/test/browser/flows/uf-34.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters. Toolbar and keyboard saves reject invalid YAML and all built-in identifier drafts without calling the host. Desktop and narrow layouts reveal collapsed rejected fields, track multiple errors, and allow explicit recovery. Hidden-rejection cases choose the starting step through palette job navigation and the inspector link, keeping initial canvas timing outside the save and focus assertions. Corrected job IDs save in the same toolbar click. Active valid drafts apply once without erasing a rejected sibling draft; discarding rejected Parameters YAML restores the prompt and native definition mapping independent of its YAML presentation, clears rejection, and saves the retained sibling edit. Editors save independently, in-flight saves are guarded, malformed source remains saveable, and failures remain retryable. Persistent status distinguishes unsaved, saving, saved, and failed states. Saves completing after committed edits or uncommitted inspector edits leave those edits unsaved at desktop and narrow widths; undo and discarding rejected drafts restore the saved state.

- **Starting point:** The host provides a **Save** button.
- **My flow:** I finish my edit → select **Save**, or press **Mod-S** to apply
  pending inspector fields and save → wait for **Saving…** to finish and check **Saved** or **Unsaved changes**.
- **What I see:** The host handles the exact submitted source. **Unsaved changes** appears until a successful save matches the current source and no inspector edits remain pending. Edits made during saving remain unsaved when it finishes. A failed save shows **Save failed** and an
  alert lets me read and **Dismiss** the error; I can retry. If an inspector edit cannot apply, saving stops and its field is revealed and focused. I correct it, press Escape, or choose Discard edit, then explicitly save again. Save accepts source drafts
  with diagnostics and is never automatic. Without host saving, I use export.

### UF-35 — Download the YAML

**UI tests**: [UI tests](../ui/test/browser/flows/uf-35.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Downloads preserve original source bytes and include malformed drafts. Exporting a changed draft leaves host persistence status unsaved; saving that draft through the host can mark it saved.

- **Starting point:** A workflow or draft is open in the editor or viewer.
- **My flow:** I select **Export YAML** → receive `workflow.yml` through my
  browser's download handling.
- **What I see:** The download contains the current source, including a draft
  with diagnostics. If I have not edited the source, its original bytes are
  preserved. Exporting does not change host save status. Canvas layout is separate from the exported YAML.

### UF-36 — Inspect a workflow in read-only mode

**UI tests**: [UI tests](../ui/test/browser/flows/uf-36.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Viewer inspection and expansion remain available while source and mutation controls are read-only.

- **Starting point:** The host opens the workflow in the **Viewer**.
- **My flow:** I navigate jobs and steps → inspect properties → switch views
  → search YAML → expand cards, pan, or zoom → optionally export YAML.
- **What I see:** I can explore the definition while document-changing controls
  are unavailable or read-only. The host can still replace the displayed source.

### UF-37 — Explore the local playground

**UI tests**: [UI tests](../ui/test/browser/flows/uf-37.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  All four examples export unchanged source. Switching retains valid and invalid YAML, selection, rejected inspector fields, undo/redo, and example-named downloads. Invalid-source setup uses the YAML editor’s select-all command and verifies the complete replacement before switching; returning to a cached example verifies its edited export and original example filename. Reset confirmation, cancellation, example isolation, retained layout, and theme activation are exercised. Reload disposal is checked against the unreset Parallel draft in its own example, with empty source history after reload. A zoomed canvas keeps its actual displayed transform after detachment, and the selected job remains selected in its inspector and card without reselection.

- **Starting point:** I open the development playground.
- **My flow:** I choose an **Example** (`classify`, `parallel-review`, `develop`,
  or `develop-iteration`) → explore or edit it → switch examples and return to
  my draft → choose **Theme** → use **Export YAML** to download my changes.
  I select **Reset example** and confirm when I want its original source back.
- **What I see:** Each example keeps its editor, source history, selection, and
  unapplied inspector fields while the page stays open. Reset discards only the
  active example's source, history, and inspector drafts, retaining layout and
  the current theme. Cancellation preserves the draft. Layout is stored separately
  in browser storage; reloading clears drafts. Export uses the example's filename.

## Connecting work across jobs and steps

### UF-38 — Plan parallel work followed by a combined result

**UI tests**: [UI tests](../ui/test/browser/flows/uf-38.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Two review jobs remain independent while both feed the summary through dependency checkboxes. Local parallel blocks import without admission errors, expose branch YAML editing and the correct block type, and omit unsupported block-level continuation. Nested sequence references survive editing; duplication allocates unique descendant IDs and rewrites internal references. Named contracts consumed inside a copied block receive their own declaration when they reference copied descendants, while original consumers retain the original contract; Undo and Redo restore the complete duplication transaction. Cancelling conversion preserves the block. Joined nested results appear in a following prompt's expression picker, and Undo restores each source transaction. Adding a parallel block from the palette supplies two independently identified command branches.

- **Starting point:** I want two independent reviews and a final summary.
- **My flow:** I add jobs named `review_a`, `review_b`, and `summarize` → add
  the review steps → select `summarize` and check both review jobs under
  **Dependencies** → use **Auto layout** to inspect the structure.
  For local composition inside one job, I choose **Parallel block** in the
  palette, select the block, and edit **Parallel branches (YAML)**. Each branch
  is a step or a `sequence` block; nested steps are edited through this YAML
  field or the source. I add a following agent step and insert a joined result
  such as `${{ steps.second.text }}` using **Insert expression…**.
- **What I see:** Both review jobs lead into the summary job, with no dependency
  between the reviews. The definition allows the reviews to run independently
  before the summary, subject to the runner's execution capacity.
  Local parallel branches inherit the same incoming results, while a sequence
  can use its own preceding steps. Following steps can use all named results
  after a successful join. IDs are unique within the job. Duplicating a block
  gives its descendants new IDs and updates references within the copy;
  changing its type asks before discarding its branches. Block failures
  propagate, and blocks do not offer **Continue on error**.

### UF-39 — Pass a result from one job to another

**UI tests**: [UI tests](../ui/test/browser/flows/uf-39.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Apply, Cancel, and Escape close the native picker before restoring field focus; a stale-preview Apply keeps the dialog and its error visible. The append scenario explicitly positions the caret after Cancel. A declared producer output becomes an expression option for a dependent summary prompt. Guided wiring previews the declaration, dependency, and inserted expression without changing source; Cancel preserves source and one Undo restores a confirmed transaction exactly. Existing outputs are reused and a host source change rejects a stale preview until refreshed. Named step result wiring offers nested fields from a named output schema, previews and inserts that path into an agent task prompt, adds the dependency, leaves producer outputs undeclared, restores focus, and reverses the complete transaction with one Undo. A large named schema shows at most 200 result-field suggestions; typing a later field narrows that list, and the resulting wiring still previews, applies and reverses with one Undo.

- **Starting point:** My `review` job contains an agent step with ID `analyze`,
  and a `summarize` job needs its result.
- **My flow:** In the summary step's **Prompt**, I choose **Use job result** →
  choose `review` and either an existing job output or the `analyze` step's `text`
  output → name a new output `report` if needed → **Preview result wiring** →
  review the declaration, dependency, and expression → **Apply job result**.
  I can also declare outputs and dependencies separately and use the expression picker.
  Alternatively I choose **Named step result**, select `analyze`, and enter
  `text` or a structured field path such as `details.reason`; this mode needs
  no job output name. Result-field suggestions show up to 200 matching paths;
  typing a field prefix narrows the list, including fields beyond its initial entries.
- **What I see:** Confirmation updates the output, dependency, and field together,
  inserting `${{ needs.review.outputs.report }}` at my text selection. Existing
  matching outputs are reused; conflicting names and dependency cycles are rejected.
  Cancel changes nothing and one Undo restores the complete transaction. If the
  document changes after preview, I preview again before applying.
  Named step result mode inserts `${{ needs.review.steps.analyze.details.reason }}`
  and adds the dependency without declaring an output alias. Reusable and
  per-item jobs keep their declared output interfaces. Fields colliding with
  `text`, `outputs`, `status`, or `error` use `outputs.structured.<field>`.
  The dependent job's expression suggestions include the declared `report`
  output. I am defining how results will be passed; actual values appear when
  the workflow runs outside this UI.

### UF-40 — Use an earlier step's result in a later step

**UI tests**: [UI tests](../ui/test/browser/flows/uf-40.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Only preceding command outputs appear in the prompt picker; reordering preserves the reference for manual review.

- **Starting point:** A sequential job has a direct command with ID `collect`
  followed by an agent step.
- **My flow:** I select the later agent step → write a prompt explaining what
  to do with the command result → insert `${{ steps.collect.outputs.stdout }}`
  using **Insert expression…** → review the step order.
- **What I see:** The prompt references the earlier command's output. Suggestions
  offer preceding steps rather than later steps. If I move the agent before
  `collect`, I need to correct the order or reference before execution.

## Additional editing and recovery

### UF-41 — Edit action parameters beyond the guided form

**UI tests**: [UI tests](../ui/test/browser/flows/uf-41.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Replacing advanced parameters updates both the stored mapping and guided prompt/model fields, with visible replacement guidance. Numeric custom-action fields store numbers, while guided text and number edits preserve unrelated parameters and their comments. Overflowing numeric drafts block Save and preserve the previous value until corrected or discarded with Escape.

- **Starting point:** A selected action needs parameters that its guided fields
  do not expose, or I want to edit several parameters together.
- **My flow:** I use the host's typed guided fields for individual values, including
  numeric fields, or open **Advanced parameters** → edit **Parameters (YAML)** →
  leave the field to apply the mapping → inspect any guided fields and diagnostics.
- **What I see:** The action's complete parameter mapping is replaced by my
  entry, and guided fields reflect the resulting values. I include existing
  parameters I want to keep; replacing the mapping also replaces comments
  inside it. Invalid YAML stays a field draft until I correct or cancel it.

### UF-42 — Replace a reusable call with local steps

**UI tests**: [UI tests](../ui/test/browser/flows/uf-42.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Conversion from a local job to a reusable call reviews and removes its container; cancellation and Undo preserve the exact container declaration. The container-removal dialog is dismissed before its captured message is asserted, keeping the cancellation path complete even when that notice is incorrect. The confirmation names the reusable reference, inputs, and secrets; cancellation preserves source, while confirmed conversion creates starter steps and one Undo restores the exact original call. Redo restores the same converted command job before another Undo restores the call again. An imported job containing both a reusable call and local steps retains its configured steps and comments; the dialog names only the discarded call settings, and Undo restores the exact imported source.

- **Starting point:** A job currently calls a reusable workflow, and I want to
  define its steps directly.
- **My flow:** I select the job → change **Job kind** to **Sequential steps**
  → review the reference, inputs, and secrets to discard and confirm or cancel
  → edit the existing local steps, or the starter command when no steps exist,
  and add the steps I need → review the job outputs
  and any downstream references.
- **What I see:** The reusable reference, call inputs, and call secrets are
  removed. Existing local steps are preserved; otherwise an example
  direct-command step appears. The reusable workflow's
  contents are not copied into the job. **Undo** restores the previous call.

### UF-43 — Repair references after removing an item

**UI tests**: [UI tests](../ui/test/browser/flows/uf-43.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Deleting a referenced step reports its consuming path and contextual repair guidance; activating the diagnostic focuses the remaining prompt, and repairing it clears the error. Recognized needs references to an existing producer missing from Dependencies produce one advisory per consuming field and producer, including repeated references in a prompt. Activating it reveals the consumer’s Dependencies without editing; explicitly checking the producer adds the edge and clears the warning. Viewers focus an enabled Dependencies navigation wrapper on pointer or keyboard activation while its checkboxes remain disabled.

- **Starting point:** I confirmed deletion of a referenced job, step, input,
  secret, or output, and diagnostics now identify remaining references.
- **My flow:** I read the affected paths and repair guidance → activate each diagnostic to reveal its consuming expression →
  replace the reference with a valid input or output, remove the expression,
  or undo the deletion if I still need the original item.
- **What I see:** Diagnostics update as I repair references. If I replace a
  deleted job with a different producer, I also select that producer under the
  consuming job's **Dependencies**; editing an expression alone adds no edge.

### UF-44 — Resolve an unavailable agent or reusable workflow warning

**UI tests**: [UI tests](../ui/test/browser/flows/uf-44.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The native task starts without `codex` in the host catalog and asserts a distinct agent warning alongside the missing-workflow warning. Editing its definition preserves the canonical action, prompt, typed input and turn allowance through Undo/Redo and does not clear the runtime warning; selecting the available Claude runtime through host metadata clears only that warning. Selecting a missing runtime restores it, and returning to the default with `codex` in the catalog clears it. Correcting the reusable workflow then clears the remaining warning. A dedicated React fixture changes only the runtime prop while source, catalog and callback identities remain stable; both editor and viewer refresh available, missing and default-role diagnostics without changing source or history.

- **Starting point:** The host supplies catalogs, and diagnostics say a
  referenced agent or workflow is unavailable.
- **My flow:** For a native task, I select the affected step, review its
  **Agent definition or reference**, and ask the host to make the selected workspace
  runtime available. For a reusable workflow, I select the job and correct
  **Reusable workflow** to an available catalog entry.
- **What I see:** The native runtime warning clears when the host catalog
  includes the selected runtime role (`codex` by default); changing a definition
  alone leaves that warning visible.
  The workflow warning clears when its reference matches the catalog.
  Editing **Agent definition or reference** keeps the task's other parameters.
  **Action target** and **Step type** change the step kind and review incompatible
  changes as described in UF-21. Catalog membership does not verify provider
  authentication or resolve the reusable file.

### UF-45 — Author a workflow using the keyboard

**UI tests**: [UI tests](../ui/test/browser/flows/uf-45.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Keyboard job navigation, field commits, and dependency toggles author a workflow; deletion traps focus and Escape restores the originating button.

- **Starting point:** I am in an editable workflow and prefer keyboard controls.
- **My flow:** I use Tab and Shift-Tab to reach the palette's job buttons →
  activate a job with Enter or Space → tab through inspector fields → apply
  single-line edits with Enter → toggle **Dependencies** with Space → use
  **Mod-S** when saving is available.
- **What I see:** I can author dependencies without dragging canvas connectors.
  If I open a deletion dialog, focus starts on **Cancel**, Tab stays inside the
  dialog, and Escape cancels and returns focus to the originating control when
  it is still present.

### UF-46 — Make a focused edit to a hand-written workflow

**UI tests**: [UI tests](../ui/test/browser/flows/uf-46.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  A focused name edit preserves unrelated comments, metadata, prompt text, and mapping order in the export. Focused form edits preserve out-of-range hexadecimal callable defaults and octal reusable-job parameters through export and exact-source Undo/Redo.

- **Starting point:** The host opens an existing workflow containing comments,
  multiline prompts, or fields without dedicated form controls.
- **My flow:** I choose **Split** → inspect the source → change a supported
  property in the inspector → review the surrounding YAML → select
  **Export YAML** to keep the updated definition.
- **What I see:** Ordinary property edits preserve unrelated comments, mapping
  order, and unrecognized fields, although formatting can change. Unknown
  fields may still produce diagnostics. I review whole-mapping replacements
  separately because they replace that subtree and its comments.

### UF-47 — Recover my draft after the host replaces the source

**UI tests**: [UI tests](../ui/test/browser/flows/uf-47.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. The shared native task fixture carries an explicit definition path; the controls and history below are exercised with canonical task parameters.  Visible collapse/expand transitions retain clean and pending custom DOM with unchanged source and no whole-step serialization for large supported metadata; subsequent metadata and prompt edits invalidate reuse, and clearing a raw buffer reconciles the deferred content. Clean editors and viewers accept source immediately. Conflicting replacements preserve local source and rejected fields until a choice; the latest candidate is used. Explicit handle requests can reload the last supplied source after saving or stage it while protected; unchanged React initial props are filtered at the component boundary. Successful handle resolution clears obsolete discard errors, including an intermediate Keep local choice whose synchronous host callback resets the sole raw buffer, reports fresh text, and restages the identical incoming source before React renders. The fresh DOM, source, revision, history, candidate, protection, and unrelated save error are retained; a newer UI discard failure with identical error text from that callback remains visible. Clicked UI Keep local also preserves newer nested UI failures with identical or different messages, after verifying the nested discard and retained candidate; successful nested acceptance clears old errors and accepts source once. Guided result preview/apply preserves a pending raw sibling buffer while wiring the output and dependency as one source edit. Keep local preserves drafts; Use incoming and imperative acceptance discard unapplied text without committing it, with source Undo recovery. Controlled React echoes and repeated props do not reopen notices after observed policy/theme updates complete. Participating raw renderers report buffered text without source edits; Keep local retains the focused buffer, while both replacement entrypoints discard before blur and create one undoable source edit. Raw and built-in contributions aggregate; sibling/catalog/theme updates, saves, identity replacement, obsolete callbacks, destruction, independent editors, and viewer guards are exercised. Throwing custom discard callbacks retain source, candidate, raw protection, and rejected built-in drafts. Keep local clears the obsolete discard error while preserving buffers and unrelated save errors. A newer host source sent from custom discard remains pending without accepting the older capture or adding history. The narrow keyboard acceptance case waits for the responsive inspector focus before entering its initial draft, so resizing cannot interrupt the input event. At desktop and narrow widths, a fresh raw buffer reported during the final discard notification keeps its original DOM, source, candidate, and history; a second explicit keyboard acceptance discards it once and source Undo restores the prior source. Pointer acceptance also preserves fresh blur-committing raw text, focus, DOM identity, cleanup count, source, candidate, and history when acceptance is deferred; Keep local retains focus, including a synchronous nested host choice that clears the candidate during discard notification; fresh local protection still prevents blur commits. A second explicit pointer acceptance (after restaging for the nested Keep local case) discards once, restores toolbar focus, and allows source Undo. Keyboard Keep local restores toolbar focus normally, but honors a fresh raw control focused/reported by its synchronous host callback without committing text or changing source/history. A notice staged after a delete dialog opens is excluded from native focus and the accessibility tree; Tab stays in the modal, and closing it restores operable source choices without changing the staged source or history. Anonymous-step YAML reordering, whole-step edits, and undo invalidate callbacks before cleanup so drafts cannot apply to a different step. At desktop and narrow widths, diagnostic navigation gives control-specific completion/discard guidance. The navigation cases wait for the responsive layout, focus the raw editor, and assert registered local protection before activating diagnostics, so they exercise a reported draft rather than racing drawer initialization. Pointer and keyboard activation preserve reported raw buffers and source/history until an incoming-source choice; Keep local retains them, Use incoming discards them, and navigation then reaches the other step without adding a source edit.

- **Starting point:** The host sends a different definition to the same editor.
- **My flow:** I read the incoming-source notice → select **Keep local** to retain
  my draft, or **Use incoming** to discard unapplied fields and accept the latest
  host source → review and save or export. I can **Undo** an accepted replacement.
- **What I see:** Local source edits and pending inspector text trigger confirmation.
  Clean replacements and read-only viewer updates appear immediately. Change echoes
  and repeated incoming values do not reopen resolved notices. Accepted replacement
  is one source-history edit; unapplied field text is excluded from snapshots and
  cannot be restored with document undo. `hasLocalChanges` exposes draft protection
  independently from save status. Raw custom controls participate by reporting pending
  buffers and a synchronous discard callback; unreported host state remains the
  host’s responsibility. Destruction remains unconditional; the embedding
  host must confirm disposal or retain the instance before destroying it.

## Implementation references

These flows describe existing behavior rather than proposed screens. Their
sources are the [UI guide](../ui/README.md),
[editor controls](../ui/src/editor.tsx),
[property forms](../ui/src/forms.tsx),
[YAML editor](../ui/src/source.tsx), and
[playground](../ui/playground.ts). Related interaction coverage lives in the
[browser tests](../ui/test/browser/).

### UF-48 — Configure job containers, Docker steps and native agent tasks

**UI tests**: [UI tests](../ui/test/browser/flows/uf-48.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Clearing a mapping image inherits the configured execution image while retaining helper files; expression turn allowances remain editable and survive export and Undo/Redo. Scalar and mapping job-container forms validate, shell commands default to sh inside a job container, and image edits support Undo/Redo. Null containers remain absent, and numeric, leading-zero and boolean mapping images use the runner's scalar spelling without false diagnostics; untouched exports retain the exact source. Mapping-form image edits retain the container anchor, mapping and image comments, and quoted image scalar; export matches the edited source and Undo/Redo restore the exact original and edited sources. Downloaded YAML must equal the editor source, and reparsing it verifies the exact Docker image, entrypoint, quoted arguments and trailing empty argument. Unfinished single/double quotes and trailing escapes produce Docker argument diagnostics that clear after control edits repair the value. Unsupported shared-job waits produce a diagnostic that clears after YAML repair. Imported leading-zero octal and underscore turn allowances display the runner's admitted value and retain it through prompt edits, export and Undo/Redo. Definition, bounded turn allowance and typed input edits preserve all six hook lists and exact integer, decimal and exponent literals, including integers beyond JavaScript's safe range and task inspection after omitted null steps. The flow opens every hook editor and changes a native handler's prompt while preserving its nested numeric input; unrelated task edits, history and export retain those original numeric tokens. Signed leading-zero integer tokens survive the task and nested hook editors, unrelated prompt changes, history and export, preserving the runner's original octal interpretation while quoted strings, booleans and null retain their types. Advanced parameter, parallel branch and sequence YAML editors also display and retain exact task and nested recovery input numbers when only a prompt changes. Command conversion accepts its dialog before asserting the captured completion-hook notice, so an incorrect notice cannot leave the conversion blocked. Undo/Redo and exported YAML retain the definition and typed values. Native task grant suggestions expose the optional controller profile, tool ceiling, original attempt and session fingerprint fields. The result picker previews and wires a grant-mode reference into a later verifier, adds the dependency, and preserves the external definition reference, disabled repair setting, export and exact Undo/Redo history. Structured task input edits preserve keep-chomp block scalar blank lines when a sibling value changes; export and Undo/Redo retain the original string value.

- **Starting point:** A local job has commands or Docker steps.
- **My flow:** I select the job and edit **Job container image** (or clear a mapping image to inherit the configured image), then select a Docker step and set **Docker entrypoint** and **Docker arguments**. I review validation and export YAML.
- **What I see:** Job commands share one container. Docker steps run in separate sibling containers with their own private state. Reusable calls select their containers in the called definition. Shared job containers support sequential commands and sequence blocks; waits, providers and parallel blocks require another job.

- **Native task flow:** With `agent/run`, I edit its definition path, optional numeric or expression turn allowance and typed input, inspect its six hook lists, and export. Diagnostics identify removed syntax or a missing boolean completion contract. For a host-admitted read-only definition, I can wire optional controller grant fields under `outputs.tool_policy` into a later verifier. The browser preserves the references; the host resolves the definition and verifies its runtime policy.


### UF-49 — Configure structured container helpers

**UI tests**: [UI tests](../ui/test/browser/flows/uf-49.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Protocol/effect controls and YAML fields preserve inline input schemas, named output schemas, nested business objects and arrays and explicit secret references. Export and Undo retain the nested values and schema authoring forms. Removing the protocol dismisses its dialog before asserting the captured contract-field notice, so a failed notice assertion cannot block cancellation. Cancellation keeps the helper intact and one Undo restores it. Following commands receive schema-derived helper suggestions using explicit `outputs` paths. The job-result picker previews and applies the same helper field path through a dependency, with export and Undo preservation. Missing schema names and interpolated executable commands diagnose and clear after source repair. Structured helpers inside ordinary onError, onFailure and finally handlers are diagnosed before execution.

- **Starting point:** A command has a job container, or a step uses a Docker image.
- **My flow:** I open **Helper protocol and environment**, choose **action-v1**, select an explicit effect, enter both object schemas and business input, then set environment references if needed.
- **What I see:** Structured business input stays separate from executable commands and Docker arguments. Schema fields accept a mapping or a workflow-local name. The engine validates input/output and recovers checkpoints through the action journal. Ordinary commands retain stdout/stderr/exit-code results.

### UF-50 — Package retained helper files

**UI tests**: [UI tests](../ui/test/browser/flows/uf-50.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Job helper editing converts scalar container syntax to a mapping, preserves paths during image changes, and exports both job and sibling bundles. Docker replacement declarations distinguish empty bundles from inheritance. Step conversion reviews file removal, cancellation preserves the declaration, and Undo restores it; the cancellation prompt is dismissed before its message is asserted so failed assertions cannot leave conversion blocked. Invalid relative paths and files on ordinary steps remain diagnosable and repairable through YAML. Repairs wait for the parsed populated or explicit empty job-bundle list before inspecting the workflow, so a transient absent definition during YAML replacement cannot abort the recovery assertion. The empty-bundle repair also starts from a cleared source with no parsed workflow. Both repairs clear parser and browser errors, and reparsed exports preserve both forms. Unrelated visual edits and exported YAML preserve omitted and null Docker inheritance separately from empty replacements, and retain the runner's string spelling for numeric and boolean filenames in job and sibling bundles. Direct entry into both helper-file controls also preserves noncanonical numeric/boolean spelling and explicit scalar tags through export, and decodes binary-tagged ASCII, Unicode and leading-BOM filenames to the same string used by the runner. Importing those binary-tagged paths through complete workflow YAML keeps both job and Docker declarations editable through unrelated edits, export and Undo. Invalid UTF-8 binary entries remain unapplied with a field error until corrected; applying null, an empty list, and an empty control retains their distinct inheritance, replacement, and omission behavior. Persistent package state declarations survive visual edits, export, Undo and Redo; reserved and relative mount targets produce diagnostics that clear after YAML repair. Imported binary-tagged mount targets decode to the runner's string value and remain usable through unrelated visual edits, export, Undo and Redo. Binary-tagged resource names likewise retain their decoded names through those operations, while duplicate decoded names remain unavailable for visual editing.

  Quoted persistent-state targets with lone high or low surrogate escapes, and a pair of surrogate escapes, produce a parser diagnostic and suspend visual edits. The runner rejects those YAML escapes during parsing, before runtime target validation. The shared compatibility fixtures also verify ASCII, accented Unicode, literal astral characters and valid scalar-value escapes. Repair restores visual editing, exports preserve those target values, and Undo/Redo restore the invalid diagnostic and repaired definition without changing source bytes. Raw invalid YAML remains exportable for repair.

- **Starting point:** I select a job with a container or a Docker step.
- **My flow:** I enter relative files or recursive directories in **Job helper files (YAML)**. For a Docker sibling I optionally declare **Docker helper files (YAML)** to replace the inherited job bundle, using `[]` for an empty replacement.
- **What I see:** Export retains the declared paths. The host captures them relative to their owning workflow, mounts retained content read-only at `/actions`, and validates checksums during recovery. Browser validation identifies traversal and misplaced declarations; host admission also checks symlinks, file types and bundle limits.

### UF-51 — Reuse step definitions inside a job

**UI tests**: [UI tests](../ui/test/browser/flows/uf-51.spec.ts)

- **Coverage:** The shared workflow fixture uses canonical YAML agent-definition paths; this flow keeps its interaction and recovery assertions while exercising those revised source references. Imported declarations and two independently bound uses remain in authoring form during inspection and a visual name edit. Export matches the source and reparses with the original declaration. Undo/Redo restore exact source, an unknown definition diagnostic clears after repair, and converting a use into a command removes the reference with one Undo restoring it. Instance renames update actual expanded descendant results locally and across dependencies, including history restoration. Callable input renames reach evaluated declaration fields and bare conditions while literal parameter defaults remain unchanged; deletion review lists these declaration consumers and Cancel preserves source.

- **Starting point:** Workflow YAML declares `step-definitions` and steps with explicit IDs and `use-definition` references.
- **My flow:** I select a use, inspect **Reusable steps** and **Step definition**, edit its name or reference, review diagnostics and export. Declarations and parameter bindings can be edited in YAML; bindings also use **Advanced parameters**.
- **What I see:** The editor preserves declarations and references instead of exporting expanded copies. Unknown definitions and missing or unknown bindings are diagnosed. The host runner validates expansion, parameter types, assets, placement and expanded result scopes before executing the admitted steps.
