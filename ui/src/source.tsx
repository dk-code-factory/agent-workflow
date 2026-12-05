import { useEffect, useRef } from 'react';
import { EditorState } from '@codemirror/state';
import { EditorView, keymap, lineNumbers, highlightActiveLine, drawSelection } from '@codemirror/view';
import { defaultKeymap } from '@codemirror/commands';
import { autocompletion, type CompletionContext } from '@codemirror/autocomplete';
import { syntaxHighlighting } from '@codemirror/language';
import { classHighlighter } from '@lezer/highlight';
import { yaml } from '@codemirror/lang-yaml';
import { search, searchKeymap } from '@codemirror/search';
import type { WorkflowDocument } from './document';
import type { Path, Step, Workflow } from './types';
import { completedSteps, hasExpressionReferences, inHandlerPath, isExpressionPath } from './expressions';
import { dependencies, identifier, mapping, hasAgentResult } from './validation';
import { containingStep, stepEntries } from './step-tree';
export const expressionSuggestionLimit = 200;
export function stepResultPaths(step: Step, schemas: Workflow['schemas'] = {}, prefix = '', limit = expressionSuggestionLimit): string[] {
  if (limit <= 0 || !hasAgentResult(step) && step.protocol !== 'action-v1') return [];
  const result = hasAgentResult(step) && 'text'.startsWith(prefix) ? ['text'] : [];
  const contract = step.with?.output;
  const rawSchema = step.protocol === 'action-v1' ? step['output-schema'] : mapping(contract) ? contract.schema : undefined;
  const schema = typeof rawSchema === 'string' ? schemas[rawSchema] : rawSchema;
  const visit = (value: unknown, parent = '') => {
    if (result.length >= limit || !mapping(value) || !mapping(value.properties)) return;
    for (const key in value.properties) {
      if (!Object.hasOwn(value.properties, key) || !identifier.test(key) || !parent && ['text', 'outputs', 'status', 'error', 'failure_class', 'unsafe_failure_class'].includes(key)) continue;
      const path = parent ? `${parent}.${key}` : key;
      if (path.startsWith(prefix)) result.push(path);
      if (result.length >= limit) return;
      if (path.startsWith(prefix) || prefix.startsWith(path + '.')) visit(value.properties[key], path);
      if (result.length >= limit) return;
    }
  };
  visit(schema, step.protocol === 'action-v1' ? 'outputs' : '');
  if (step.uses === 'agent/run') {
    for (const field of ['grant.mode', 'grant.provider', 'grant.profile', 'grant.native_tools', 'agent', 'invocation_id', 'task_attempt_id', 'session_fingerprint', 'formatting_tool']) {
      const path = `outputs.tool_policy.${field}`;
      if (result.length >= limit) break;
      if (path.startsWith(prefix)) result.push(path);
    }
  }
  return result;
}
export function expressionSuggestions(workflow?: Workflow, jobID?: string, stepIndex?: number, path?: Path, prefix = ''): string[] {
  if (!workflow) return [];
  const callable = workflow.on?.workflow_call as { inputs?: Record<string, unknown> } | undefined;
  const result: string[] = [];
  const schemaPaths = new Map<unknown, Map<string, string[]>>();
  const nativeSchemaPaths = new Map<unknown, Map<string, string[]>>();
  const add = (value: string) => { if (value.startsWith(prefix)) result.push(value); return result.length >= expressionSuggestionLimit; };
  const addStep = (step: Step, base: string) => {
    const start = base + '.';
    if ((hasAgentResult(step) || step.protocol === 'action-v1') && (start.startsWith(prefix) || prefix.startsWith(start))) {
      const fieldPrefix = prefix.startsWith(start) ? prefix.slice(start.length) : '';
      const contract = step.with?.output;
      const schema = step.protocol === 'action-v1' ? step : mapping(contract) ? contract.schema : undefined;
      const cache = step.uses === 'agent/run' ? nativeSchemaPaths : schemaPaths;
      let byPrefix = cache.get(schema);
      if (!byPrefix) cache.set(schema, byPrefix = new Map());
      let fields = byPrefix.get(fieldPrefix);
      if (!fields) {
        fields = stepResultPaths(step, workflow.schemas, fieldPrefix);
        byPrefix.set(fieldPrefix, fields);
      }
      for (const field of fields) {
        if (add(start + field)) return true;
      }
    }
    return false;
  };
  for (const id of Object.keys(callable?.inputs ?? {})) if (add(`inputs.${id}`)) return result;
  const job = jobID ? workflow.jobs[jobID] : undefined;
  const handler = path !== undefined && inHandlerPath(path);
  if (handler) for (const value of ['event.type', 'event.agent', 'event.result', 'event.verification', 'event.error', 'event.source', 'failed.id', 'failed.uses', 'failed.prompt', 'error.message', 'error.class']) if (add(value)) return result;
  for (const dep of job ? dependencies(job) : Object.keys(workflow.jobs)) {
    const producer = workflow.jobs[dep];
    for (const output of Object.keys(producer?.outputs ?? {})) if (add(`${job ? 'needs' : 'jobs'}.${dep}.outputs.${output}`)) return result;
    if (!producer?.uses && !producer?.['for-each']) {
      for (const { step, id } of stepEntries(producer?.steps)) if (addStep(step, `${job ? 'needs' : 'jobs'}.${dep}.steps.${id}`)) return result;
    }
  }
  if (job?.['for-each']) for (const value of ['item', 'iteration.key', 'iteration.number']) if (add(value)) return result;
  const conciseLocal = stepIndex !== undefined || path?.[2] === 'outputs' || path?.[2] === 'repeat' && path[3] === 'until';
  if (handler) {
    for (const [id, { step }] of completedSteps(workflow, path!)) {
      const base = `steps.${id}`;
      if (addStep(step, base)) return result;
      for (const output of ['agent', 'complete', 'text', 'structured', 'exit_code', 'stdout', 'stderr', 'path', 'commit']) if (add(`${base}.outputs.${output}`)) return result;
    }
    return result;
  }
  const entries = stepEntries(job?.steps);
  const consumer = containingStep(entries, path?.slice(2) ?? (stepIndex === undefined ? [] : ['steps', stepIndex]));
  for (const { step, id } of entries) {
    if (consumer && !consumer.available.has(id)) continue;
    const base = `steps.${id}`;
    if ((conciseLocal || consumer) && addStep(step, base)) return result;
    for (const output of ['agent', 'complete', 'text', 'structured', 'exit_code', 'stdout', 'stderr', 'path', 'commit']) if (add(`${base}.outputs.${output}`)) return result;
  }
  return result;
}
// CodeMirror normalizes CRLF into one code unit before the first edit. YAML
// ranges still refer to the imported source until that edit commits normalized text.
function sourceOffset(source: string, position: number): number {
  let offset = 0;
  for (let normalized = 0; offset < source.length && normalized < position; normalized++, offset++) {
    if (source[offset] === '\r' && source[offset + 1] === '\n') offset++;
  }
  return offset;
}
export function SourceEditor({ store, jobID, stepIndex, navigationKey, target }: { store: WorkflowDocument; jobID?: string; stepIndex?: number; navigationKey?: number; target?: { from: number; to: number; revision: number } }) {
  const element = useRef<HTMLDivElement>(null);
  const selection = useRef({ jobID, stepIndex, target }); selection.current = { jobID, stepIndex, target };
  const revealSelection = useRef<() => void>(() => {});
  useEffect(() => {
    const complete = (context: CompletionContext) => {
      const word = context.matchBefore(/[\w.-]*/);
      if (!word || (!context.explicit && word.from === word.to)) return null;
      const path = store.getPathAtOffset(sourceOffset(store.getSnapshot().source, context.pos));
      if (path.length && !hasExpressionReferences(path)) return null;
      const jobID = path[0] === 'jobs' ? String(path[1]) : path.length ? undefined : selection.current.jobID;
      const stepIndex = path[2] === 'steps' && typeof path[3] === 'number' ? path[3] : path.length ? undefined : selection.current.stepIndex;
      const prefix = context.state.sliceDoc(0, context.pos);
      const insideExpression = prefix.lastIndexOf('${{') > prefix.lastIndexOf('}}');
      if (!context.explicit && !insideExpression && !isExpressionPath(path)) return null;
      const suggestions = expressionSuggestions(store.getSnapshot().workflow ?? store.getSnapshot().previewWorkflow, jobID, stepIndex, path, word.text);
      return { from: word.from, options: suggestions.map(label => ({ label, type: 'variable', apply: insideExpression || isExpressionPath(path) ? label : '${{ ' + label + ' }}' })) };
    };
    let syncing = false;
    let editing = false;
    let syncQueued = false;
    let disposed = false;
    const view = new EditorView({ parent: element.current!, state: EditorState.create({
      doc: store.getSnapshot().source,
      extensions: [lineNumbers(), highlightActiveLine(), drawSelection(), yaml(), syntaxHighlighting(classHighlighter), search(), autocompletion({ override: [complete] }),
        EditorState.readOnly.of(store.readOnly), EditorView.editable.of(!store.readOnly), EditorView.contentAttributes.of({ 'aria-label': 'Workflow YAML', role: 'textbox', 'aria-multiline': 'true', tabindex: '0' }),
        keymap.of([{ key: 'Mod-z', run: () => { store.undo(); return true; } }, { key: 'Mod-Shift-z', run: () => { store.redo(); return true; } }, { key: 'Mod-y', run: () => { store.redo(); return true; } }, ...searchKeymap, ...defaultKeymap]),
        EditorView.lineWrapping,
        EditorView.updateListener.of(update => { if (update.docChanged && !syncing) { editing = true; try { store.setSource(update.state.doc.toString(), 'yaml'); } finally { editing = false; } } }),
      ],
    }) });
    revealSelection.current = () => {
      const { jobID, stepIndex, target } = selection.current;
      if (jobID === undefined && !target) return;
      const path = stepIndex === undefined ? ['jobs', jobID!] : ['jobs', jobID!, 'steps', stepIndex];
      const range = target ?? store.getSourceRange(path);
      const source = store.getSnapshot().source;
      if (target && target.revision !== store.getSnapshot().revision) return;
      if (!range || view.state.doc.toString() !== source.replace(/\r\n?/g, '\n')) return;
      // CodeMirror counts each line break once, including imported CRLF files.
      const from = source.slice(0, range.from).replace(/\r\n?/g, '\n').length;
      const to = source.slice(0, range.to).replace(/\r\n?/g, '\n').length;
      // Graph selection only reveals; explicit diagnostic navigation also focuses.
      view.dispatch({ selection: { anchor: from, head: to }, effects: EditorView.scrollIntoView(from, { y: 'start', yMargin: 12 }) });
      if (target) view.focus();
    };
    const syncSource = () => {
      if (disposed) return;
      if (editing) {
        if (!syncQueued) { syncQueued = true; queueMicrotask(() => { syncQueued = false; syncSource(); }); }
        return;
      }
      const source = store.getSnapshot().source.replace(/\r\n?/g, '\n');
      const current = view.state.doc.toString();
      if (source !== current) {
        // Apply the changed span so shared undo and host updates preserve the
        // cursor and scroll position around unchanged YAML.
        let from = 0;
        while (from < current.length && from < source.length && current[from] === source[from]) from++;
        let oldEnd = current.length;
        let newEnd = source.length;
        while (oldEnd > from && newEnd > from && current[oldEnd - 1] === source[newEnd - 1]) { oldEnd--; newEnd--; }
        syncing = true;
        try { view.dispatch({ changes: { from, to: oldEnd, insert: source.slice(from, newEnd) } }); }
        finally { syncing = false; }
      }
    };
    const unsubscribe = store.subscribe(syncSource);
    return () => { disposed = true; revealSelection.current = () => {}; unsubscribe(); view.destroy(); };
  }, [store]);
  useEffect(() => {
    if (!target) { revealSelection.current(); return; }
    // The surface first clears inert when closing the narrow inspector drawer.
    const frame = requestAnimationFrame(() => revealSelection.current());
    return () => cancelAnimationFrame(frame);
  }, [store, jobID, stepIndex, navigationKey, target]);
  return <div className="aw-source" ref={element} />;
}
