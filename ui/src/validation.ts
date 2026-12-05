import { isAlias, isMap, isNode, isScalar, isSeq, LineCounter, parseAllDocuments, type Document, type Node, type Scalar } from 'yaml';
import { completedSteps, hasExpressionReferences, inHandlerPath, isConciseStepReference, isExpressionPath, references } from './expressions';
import { blockKind, containingStep, stepEntries } from './step-tree';
import type { Diagnostic, Job, Mapping, Path, Step, Workflow } from './types';

export function diagnosticLabel(value: string | number): string {
  const text = String(value);
  return text.length > 80 ? text.slice(0, 77) + '…' : text;
}

const wholeExpressionValue = (value: unknown): value is string => typeof value === 'string' && /^\s*\$\{\{[^}]+\}\}\s*$/.test(value);
export const identifier = /^[A-Za-z_][A-Za-z0-9_-]*$/;
export const controllerParameters: Record<string, string[]> = {
  'workspace/create': ['commit', 'independent'], 'workspace/snapshot': ['commit'],
  'workspace/integrate': ['path', 'commits'], 'git/commit': ['path', 'message'],
  'github/pr': ['path', 'commit', 'title', 'body'],
};
export const dependencies = (job: Job): string[] => (Array.isArray(job.needs) ? job.needs : job.needs ? [job.needs] : []).map(s => s.trim()).filter(Boolean);
export const stepAction = (step: Mapping): string | undefined => step.uses as string | undefined;
export const hasAgentResult = (step: Mapping): boolean => Object.hasOwn(step, 'conversation') || !!stepAction(step)?.startsWith('agent/');
export const effectiveStepID = (step: Mapping, index: number) => String(step.id || `step_${index + 1}`);
export const mapping = (value: unknown): value is Mapping => value !== null && typeof value === 'object' && !Array.isArray(value);

function checklistError(value: unknown, node?: unknown): string | undefined {
  const retries = (n: unknown) => typeof n === 'number' && Number.isInteger(n) && n >= 0 && n <= 100;
  const timestamp = (node: unknown, value: unknown) => isScalar(node) && typeof value === 'string' &&
    (node.tag === 'tag:yaml.org,2002:timestamp' || !node.tag && node.type === 'PLAIN' && runnerTimestamp(value));
  if (!mapping(value) || Object.keys(value).length !== 2 || !retries(value['max-retries']) || !Array.isArray(value.stages) || value.stages.length < 1 || value.stages.length > 100) return 'Checklist requires max-retries from 0 to 100 and 1–100 stages';
  const nodes = isMap(node) ? node.get('stages', true) : undefined;
  for (const [index, raw] of value.stages.entries()) {
    const stageNode = isSeq(nodes) ? nodes.items[index] : undefined;
    if (timestamp(stageNode, raw)) return 'Checklist prompts must be strings; quote date values';
    const stage = typeof raw === 'string' ? { prompt: raw } : raw;
    if (!mapping(stage)) return 'Checklist stage requires a prompt or command';
    for (const [key, field] of Object.entries(stage)) {
      if (!['prompt', 'argv', 'run', 'shell', 'timeout', 'working-directory', 'max-retries'].includes(key)) return `Unknown checklist stage field "${key}"`;
      if (key === 'max-retries') { if (!retries(field)) return 'Stage max-retries must be an integer from 0 to 100'; }
      else if (key === 'argv') {
        if (!Array.isArray(field) || field.length === 0 || field.some(arg => typeof arg !== 'string') || !/\P{White_Space}/u.test(field[0])) return 'Checklist argv requires a nonempty string array and executable';
        const args = isMap(stageNode) ? stageNode.get('argv', true) : undefined;
        if (isSeq(args) && field.some((arg, i) => timestamp(args.items[i], arg))) return 'Checklist argv values must be strings; quote date values';
      }
      else if (typeof field !== 'string' || !/\P{White_Space}/u.test(field)) return `Checklist ${key} must be a nonempty string`;
      else if (isMap(stageNode) && timestamp(stageNode.get(key, true), field)) return `Checklist ${key} must be a string; quote date values`;
    }
    if ([stage.prompt, stage.argv, stage.run].filter(v => v !== undefined).length !== 1 || !!stage.run !== !!stage.shell) return 'Checklist stage requires exactly one of prompt, argv, or run with shell';
    if (stage.prompt && (stage.timeout !== undefined || stage['working-directory'] !== undefined)) return 'Checklist prompt stages cannot declare command settings';
    if (stage.timeout !== undefined && (typeof stage.timeout !== 'string' || !validDuration(stage.timeout))) return 'Checklist timeout must be a positive duration';
  }
}

export function normalizeStringScalar(node: Scalar): string {
  const value = node.value;
  const text = typeof value === 'string' ? value
    : node.tag === 'tag:yaml.org,2002:binary' && value instanceof Uint8Array
      ? new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(value)
      : node.source ?? String(value);
  node.value = text;
  if (typeof value !== 'string' && node.tag) node.tag = 'tag:yaml.org,2002:str';
  return text;
}

function invalidPersistentTargetUnicode(node: Scalar, source: string): boolean {
  if (typeof node.value === 'string' && /[\uD800-\uDFFF]/u.test(node.value)) return true;
  if (node.type !== 'QUOTE_DOUBLE' || !node.range) return false;
  const spelling = source.slice(node.range[0], node.range[1]);
  // yaml.v3 rejects surrogate escape values even when two escapes would form
  // a valid JavaScript pair. Literal astral characters and \U escapes remain valid.
  for (let i = 1; i < spelling.length - 1; i++) {
    if (spelling[i] !== '\\') continue;
    const escape = spelling[++i];
    if (escape !== 'u' && escape !== 'U') continue;
    const width = escape === 'u' ? 4 : 8;
    const point = Number.parseInt(spelling.slice(i + 1, i + 1 + width), 16);
    if (point >= 0xD800 && point <= 0xDFFF) return true;
    i += width;
  }
  return false;
}

function validContainerArgs(text: string): boolean {
  let quote = '', escaped = false;
  for (const char of text) {
    if (escaped) { escaped = false; continue; }
    if (char === '\\' && quote !== "'") { escaped = true; continue; }
    if (quote) { if (char === quote) quote = ''; }
    else if (char === "'" || char === '"') quote = char;
  }
  return !escaped && !quote;
}

// Match yaml.v3's allowedTimestampFormats and time.Parse ranges, including
// short date/time fields and fractional seconds. YAML core leaves these strings.
export function runnerTimestamp(value: string): boolean {
  const match = /^(\d{4})-(\d{1,2})-(\d{1,2})(?:([Tt]| +)(\d{1,2}):(\d{1,2}):(\d{1,2})(?:[.,]\d+)?(Z|[+-]\d{2}:\d{2})?)?$/.exec(value);
  if (!match || match[0] !== value) return false;
  const [, year, month, day, separator, hour, minute, second, zone] = match;
  const y = Number(year), m = Number(month), d = Number(day);
  const leap = y % 4 === 0 && (y % 100 !== 0 || y % 400 === 0);
  const days = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
  if (m < 1 || m > 12 || d < 1 || d > days[m - 1]) return false;
  if (!separator) return true;
  if (Number(hour) > 23 || Number(minute) > 59 || Number(second) > 59) return false;
  if (separator.trim() ? !zone : !!zone) return false;
  return !zone || zone === 'Z' || (Number(zone.slice(1, 3)) <= 24 && Number(zone.slice(4)) <= 60);
}

function runnerIntegerSpelling(source?: string): bigint | undefined {
  const match = /^([+-]?)(0[xX][0-9a-fA-F]+|0[oO][0-7]+|0[bB][01]+|[0-9]+)$/.exec(source?.replaceAll('_', '') ?? '');
  if (!match) return undefined;
  const [, sign, digits] = match;
  const magnitude = /^0[0-7]+$/.test(digits) ? BigInt('0o' + digits.slice(1)) : BigInt(digits);
  return sign === '-' ? -magnitude : magnitude;
}

function runnerStrictInteger(node: Node | undefined): bigint | undefined {
  if (!isScalar(node) || (node.tag ? node.tag !== 'tag:yaml.org,2002:int' : node.type !== 'PLAIN')) return undefined;
  const source = node.source ?? '';
  // yaml.v3 only attempts integer resolution for a digit or sign in the first
  // byte. It then removes underscores, including those after that first byte.
  // Explicit !!int also permits quoted scalar content, unlike untagged text.
  if (!/^[+\-0-9]/.test(source)) return undefined;
  // Its legacy binary/octal fallback also accepts a sign after the prefix.
  const spelling = source.replaceAll('_', '').replace(/^0([bo])([+-])/, (_match, base: string, sign: string) => `${sign}0${base}`);
  if (!/^[+-]?(?:0[xX][0-9a-fA-F]+|0[oO][0-7]+|0[bB][01]+|0[0-7]*|[1-9][0-9]*)$/.test(spelling)) return undefined;
  const integer = runnerIntegerSpelling(spelling);
  return integer !== undefined && integer >= -(1n << 63n) && integer <= (1n << 63n) - 1n ? integer : undefined;
}

function runnerTaskAllowance(node: unknown): number | undefined {
  if (!isScalar(node) || (node.tag ? !['tag:yaml.org,2002:int', 'tag:yaml.org,2002:float'].includes(node.tag) : node.type !== 'PLAIN')) return undefined;
  const source = node.source ?? '';
  if (!/^[+\-0-9.]/.test(source)) return undefined;
  const spelling = source.replaceAll('_', '').replace(/^0([bo])([+-])/, (_match, base: string, sign: string) => `${sign}0${base}`);
  const integer = runnerIntegerSpelling(spelling);
  if (integer !== undefined) return Number(integer);
  if (node.tag === 'tag:yaml.org,2002:int' || !/^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$/.test(spelling)) return undefined;
  return Number(spelling);
}

// yaml.v3 decodes an int from YAML integer scalars or truncates floats toward
// zero. Its resolver also recognizes the YAML 1.1 leading-zero octal form.
function runnerInteger(value: unknown, source?: string): number | undefined {
  if (typeof value !== 'number') return undefined;
  const integer = runnerIntegerSpelling(source);
  if (integer !== undefined) {
    if (integer >= -(1n << 63n) && integer <= (1n << 63n) - 1n) return Number(integer);
    // Negative overflow resolves as a float in yaml.v3; Go's int64 conversion
    // produces MinInt64. Positive uint64 values overflow an int and are rejected.
    if (integer < -(1n << 63n)) return -(2 ** 63);
    return undefined;
  }
  if (Number.isNaN(value) || value > 2 ** 63) return undefined;
  if (value <= -(2 ** 63) || value === 2 ** 63) return -(2 ** 63);
  return Math.trunc(value) || 0;
}

type Shape = 'integer-expression' | 'strict-integer-expression' | 'strict-string' | 'strict-integer' | 'string' | 'boolean' | 'integer' | 'any' | 'list' | 'container' | { [key: string]: Shape } | [Shape];
const context: Shape = { session: 'string', delivery: 'string' };
const input: Shape = { type: 'string', required: 'boolean', default: 'any' };
const entity: Shape = { ids: 'list', types: 'list', attributes: { '*': 'list' } };
const stepShape: { [key: string]: Shape } = {
 files: ['string'], protocol:'string', effect:'string', 'input-schema':'any', 'output-schema':'any', input:{'*':'any'}, env:{'*':'string'},
  'use-definition': 'strict-string', id: 'string', name: 'string', uses: 'string', agent: 'strict-string', prompt: 'strict-string', if: 'string', 'continue-on-error': 'boolean', with: { '*': 'any' }, context,
  conversation: ['strict-string'], start: 'strict-string', finishBy: 'strict-string', maxTurns: 'strict-integer', maxMessages: 'strict-integer',
  argv: ['string'], run: 'string', shell: 'string', 'working-directory': 'string', timeout: 'string', handlerTimeout: 'string',
};

export const handlerKinds = ['onResult', 'onComplete', 'onIncomplete', 'onError', 'onFailure', 'finally'] as const;
for (const kind of handlerKinds) stepShape[kind] = [stepShape];
stepShape.parallel = [stepShape]; stepShape.sequence = [stepShape];
const schema: Shape = {
  'persistent-state': { '*': { 'mount-target': 'string' } },
  'step-definitions': { '*': { parameters: { '*': input }, step: 'any' } },
  name: 'string', gates: { '*': 'any' }, schemas: { '*': 'any' },
  on: {
    manual: { '*': 'any' }, schedule: [{ cron: 'string' }],
    channel_message: { channels: 'list', chats: 'list', senders: 'list', mentioned: 'boolean', command: 'string', text_matches: 'string', passthrough: 'boolean', conversation: context },
    command: { name: 'string', channels: 'list', chats: 'list', senders: 'list', args: { '*': input }, passthrough: 'boolean', conversation: context },
    runtime_event: { kinds: 'list', sources: 'list', agents: 'list', sessions: 'list', channels: 'list', chats: 'list' },
    event: { sources: 'list', connectors: 'list', types: 'list', actor: entity, subject: entity, attributes: { '*': 'list' } },
    workflow_call: { inputs: { '*': input }, secrets: { '*': { required: 'boolean' } }, outputs: { '*': { value: 'string' } } },
  },
  jobs: { '*': {
    container: 'container', name: 'string', 'runs-on': 'string', needs: 'list', uses: 'string', if: 'string', 'continue-on-error': 'boolean',
    with: { '*': 'any' }, secrets: 'any', outputs: { '*': 'string' }, context,
    repeat: { 'max-attempts': 'integer-expression', until: 'string' },
    'for-each': { items: 'any', key: 'string', concurrency: 'strict-integer-expression' },
    steps: [stepShape],
  } },
};
export interface Parsed { doc?: Document; workflow?: Workflow; diagnostics: Diagnostic[]; usable: boolean }
export function parseWorkflow(source: string): Parsed {
  const diagnostics: Diagnostic[] = [];
  const lines = new LineCounter();
  let doc: Document | undefined;
  const add = (code: string, message: string, path: Path = [], node?: Node | null, sourceType: Diagnostic['source'] = 'browser', severity: Diagnostic['severity'] = 'error') => {
    const range = node?.range ?? (doc?.getIn(path, true) as Node | undefined)?.range;
    const offset = range?.[0] ?? 0;
    const pos = lines.linePos(offset);
    diagnostics.push({ code, message, path, severity, source: sourceType, location: range || code === 'size' ? { line: Math.max(1, pos.line), column: Math.max(1, pos.col), offset, endOffset: range?.[1] ?? offset } : undefined });
  };
  if (new TextEncoder().encode(source).length > 4 * 1024 * 1024) {
    add('size', 'Workflow exceeds 4 MiB', [], undefined, 'parser');
    return { diagnostics, usable: false };
  }
  try {
    const documents = parseAllDocuments(source, { lineCounter: lines, uniqueKeys: true, keepSourceTokens: true, prettyErrors: false });
    doc = documents[0];
    if (documents.length !== 1 || !doc) {
      add('documents', 'Expected exactly one YAML document', [], undefined, 'parser');
      return { diagnostics, usable: false };
    }
    for (const error of doc.errors) {
      const pos = lines.linePos(error.pos[0]);
      diagnostics.push({ severity: 'error', code: error.code, message: error.message, source: 'parser', path: [], location: { line: pos.line, column: pos.col, offset: error.pos[0], endOffset: error.pos[1] } });
    }
    let safe = doc.errors.length === 0;
    const walk = (node: Node | null, path: Path, depth: number) => {
      if (depth > 64) { add('depth', 'YAML nesting exceeds 64', path, node, 'parser'); safe = false; return; }
      if (isAlias(node)) { add('alias', 'YAML aliases are unsupported', path, node, 'parser'); safe = false; return; }
      if (isScalar(node) && path.length === 3 && path[0] === 'persistent-state' && path[2] === 'mount-target' && invalidPersistentTargetUnicode(node, source)) {
        add('persistent-state-unicode', 'Mount target contains an invalid Unicode surrogate or YAML escape', path, node, 'parser');
        safe = false;
      }
      if (isMap(node)) {
        const keys = new Set<string>();
        for (const pair of node.items) {
          if (!isScalar(pair.key) || pair.key.value === '<<') { add('key', 'Invalid mapping key or merge key', path, node, 'parser'); safe = false; }
          if (isScalar(pair.key)) {
            // Resource names are decoded map[string] keys. Struct field names
            // elsewhere retain their scalar spelling for strict schema checks.
            const resourceKey = path.length === 1 && path[0] === 'persistent-state';
            const key = resourceKey ? normalizeStringScalar(pair.key)
              : typeof pair.key.value === 'string' ? pair.key.value : pair.key.source ?? String(pair.key.value);
            if (keys.has(key)) { add('duplicate-key', `Duplicate key "${key}"`, [...path, key], pair.key, 'parser'); safe = false; }
            keys.add(key);
            if (typeof pair.key.value !== 'string' && pair.key.tag) pair.key.tag = 'tag:yaml.org,2002:str';
            pair.key.value = key;
          }
          walk(pair.value as Node, [...path, String(isScalar(pair.key) ? pair.key.value : '?')], depth + 1);
        }
      }
      if (isSeq(node)) node.items.forEach((item, i) => walk(item as Node, [...path, i], depth + 1));
    };
    walk(doc.contents, [], 0);
    if (!safe) return { doc, diagnostics, usable: false };
    const value = doc.toJS({ maxAliasCount: 0 }) as unknown;
    const valueRoot = value;
    const assign = (path: Path, next: unknown) => {
      let parent = valueRoot as Mapping;
      for (const key of path.slice(0, -1)) parent = parent[key] as Mapping;
      Object.defineProperty(parent, path[path.length - 1], { value: next, writable: true, configurable: true, enumerable: true });
    };
    const scalarString = (item: unknown, path: Path) => {
      const node = doc!.getIn(path, true);
      // Subsequent visual edits serialize this tree. Keep string semantics even
      // for YAML booleans/numbers whose canonical spelling differs (TRUE, 01).
      return isScalar(node) && item != null ? normalizeStringScalar(node) : String(item);
    };
    let shaped = true;
    const checkShape = (value: unknown, shape: Shape, path: Path) => {
      if (shape === 'container') {
        if (value != null) checkShape(value, mapping(value) ? { image: 'string', files: ['string'] } : 'strict-string', path);
        return;
      }
      if (shape === 'any') return;
      if (value == null && shape !== 'strict-string' && shape !== 'strict-integer') {
        // Null map/struct values decode to Go zero values. Optional pointers
        // remain absent; other mappings become editable empty collections.
        const preserveNull = (path[0] === 'on' && path.length === 2 && ['workflow_call', 'channel_message', 'command', 'runtime_event', 'event'].includes(String(path[1])))
          || (path[0] === 'jobs' && path.length === 3 && ['repeat', 'for-each'].includes(String(path[2])))
          || (path[0] === 'on' && path[1] === 'event' && path.length === 3 && ['actor', 'subject'].includes(String(path[2])))
          // Docker files: null inherits the job bundle, while [] replaces it.
          || (Array.isArray(shape) && path.at(-1) === 'files');
        if (!path.length || preserveNull) return;
        value = shape === 'string' ? '' : shape === 'boolean' ? false : shape === 'integer' ? 0
          : shape === 'list' || Array.isArray(shape) ? [] : {};
        assign(path, value);
        const previous = doc!.getIn(path, true);
        const replacement = doc!.createNode(value);
        if (isNode(previous)) {
          replacement.commentBefore = previous.commentBefore;
          replacement.comment = previous.comment;
          replacement.spaceBefore = previous.spaceBefore;
          replacement.range = previous.range;
        }
        doc!.setIn(path, replacement);
      }
      let valid = true;
      if (typeof shape === 'string') {
        if (shape === 'strict-string') {
          const node = doc!.getIn(path, true);
          valid = typeof value === 'string' && isScalar(node)
            && (!node.tag || node.tag === 'tag:yaml.org,2002:str')
            && !(node.type === 'PLAIN' && !node.tag && runnerTimestamp(value));
        } else if (shape === 'list') {
          // Go StringList accepts scalar values decoded as strings, trims them,
          // and discards empty/null entries. Use YAML scalar text for numbers
          // so IDs such as 01 and 0xA retain the runner's spelling.
          const items = Array.isArray(value) ? value : [value];
          valid = items.every(item => item == null || ['string', 'number', 'boolean'].includes(typeof item));
          if (valid) {
            const normalized = items.map((item, index) => {
              if (item == null) return '';
              return scalarString(item, Array.isArray(value) ? [...path, index] : path).trim();
            }).filter(Boolean);
            assign(path, normalized);
          }
        } else if (shape === 'string') {
          valid = ['string', 'number', 'boolean'].includes(typeof value) || value instanceof Uint8Array;
          if (valid) assign(path, scalarString(value, path));
        } else if (shape === 'boolean') {
          const legacy = typeof value === 'string' && ['y', 'Y', 'yes', 'Yes', 'YES', 'on', 'On', 'ON', 'n', 'N', 'no', 'No', 'NO', 'off', 'Off', 'OFF'].includes(value);
          valid = typeof value === 'boolean' || !!legacy;
          if (legacy) {
            const decoded = ['y', 'Y', 'yes', 'Yes', 'YES', 'on', 'On', 'ON'].includes(value as string);
            assign(path, decoded);
            const node = doc!.getIn(path, true);
            if (isScalar(node)) {
              node.value = decoded;
              if (node.tag) node.tag = 'tag:yaml.org,2002:bool';
            }
          }
        } else if (shape.endsWith('-expression') && wholeExpressionValue(value)) {
          valid = true;
        } else {
          const node = doc!.getIn(path, true);
          const exact = shape.startsWith('strict-integer') ? runnerStrictInteger(isNode(node) ? node : undefined) : undefined;
          const decoded = shape.startsWith('strict-integer') ? exact === undefined ? undefined : Number(exact)
            : runnerInteger(value, isScalar(node) ? node.source : undefined);
          valid = decoded !== undefined;
          if (valid) {
            assign(path, decoded);
            // Canonicalize the parsed integer before future visual edits, so
            // leading-zero octal and fractional syntax retain runner meaning.
            if (isScalar(node)) {
              // Snapshot numbers may round int64 bounds. Keep their exact
              // integer in the editable YAML tree so unrelated edits/export
              // cannot change an admitted concurrency value.
              node.value = exact !== undefined && !Number.isSafeInteger(decoded) ? exact : decoded;
              if (node.tag === 'tag:yaml.org,2002:float') node.minFractionDigits = Math.max(1, node.minFractionDigits ?? 0);
            }
          }
        }
      } else if (Array.isArray(shape)) {
        valid = Array.isArray(value) && (path.at(-1) !== 'conversation' || value.every(item => item != null));
        if (valid) {
          // yaml.v3 omits null elements from typed slices, including steps,
          // schedules and argv. Keep the YAML tree aligned with semantic step
          // indexes before any visual mutation, while retaining their comments.
          const items = (value as unknown[]).filter(item => item != null);
          const sequence = doc!.getIn(path, true);
          if (isSeq(sequence)) {
            let comments = '';
            sequence.items = sequence.items.filter(item => {
              if (!isNode(item) || (isScalar(item) && item.value == null)) {
                if (isNode(item)) comments += [item.commentBefore, item.comment].filter(Boolean).join('\n') + '\n';
                return false;
              }
              if (comments) { item.commentBefore = comments.trimEnd() + (item.commentBefore ? '\n' + item.commentBefore : ''); comments = ''; }
              return true;
            });
            if (comments) sequence.comment = [sequence.comment, comments.trimEnd()].filter(Boolean).join('\n');
          }
          assign(path, items);
          items.forEach((item, i) => checkShape(item, shape[0], [...path, i]));
        }
      } else {
        valid = mapping(value);
        if (mapping(value)) for (const [key, item] of Object.entries(value)) {
          const child = Object.hasOwn(shape, key) ? shape[key] : shape['*'];
          if (!child) add('unknown-field', `Unknown field "${key}"`, [...path, key], undefined, 'parser');
          else checkShape(item, child, [...path, key]);
        }
      }
      if (!valid) { shaped = false; add('shape', `Expected ${shape === 'strict-string' ? 'string' : typeof shape === 'string' ? shape : Array.isArray(shape) ? 'sequence' : 'mapping'}`, path, undefined, 'parser'); }
    };
    checkShape(value, schema, []);
    if (!mapping(value) || !mapping(value.jobs) || Object.values(value.jobs).some(j => !mapping(j))) {
      add('jobs', 'Workflow requires a jobs mapping'); return { doc, diagnostics, usable: false };
    }
    if (!shaped || Object.values(value.jobs).some(j => Array.isArray((j as Job).steps) && (j as Job).steps!.some(s => !mapping(s)))) return { doc, diagnostics, usable: false };
    const workflow = value as Workflow;
    validateWorkflow(workflow, add, doc);
    return { doc, workflow, diagnostics, usable: true };
  } catch (error) {
    add('parse', String(error), [], undefined, 'parser');
    return { diagnostics, usable: false };
  }
}

type Add = (code: string, message: string, path?: Path, node?: Node | null, source?: Diagnostic['source'], severity?: Diagnostic['severity']) => void;
function validateWorkflow(w: Workflow, add: Add, doc: Document) {
  const jobs = w.jobs;
  const persistentTargets: string[] = [];
  const overlaps = (a: string, b: string) => a === b || a.startsWith(b + '/') || b.startsWith(a + '/');
  for (const [name, declaration] of Object.entries(w['persistent-state'] ?? {})) {
    const location: Path = ['persistent-state', name];
    if (!/^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$/.test(name)) add('persistent-state', 'Invalid persistent-state name', location);
    const target = declaration['mount-target'];
    if (typeof target !== 'string' || !target.startsWith('/') || target === '/' || /[\\\x00\r\n]/.test(target) || target.includes('${{') || target.slice(1).split('/').some(part => part === '' || part === '.' || part === '..')) {
      add('persistent-state', 'Mount target requires a clean absolute container path', [...location, 'mount-target']);
      continue;
    }
    const reserved = ['/workspace', '/state', '/actions', '/engine-lifetime', '/engine-task-state', '/engine-guardian', '/tmp', '/proc', '/sys', '/dev', '/home', '/root'];
    if (reserved.some(path => overlaps(path, target))) add('persistent-state', 'Mount target overlaps a reserved container path', [...location, 'mount-target']);
    if (persistentTargets.some(path => overlaps(path, target))) add('persistent-state', 'Persistent-state mount targets must be disjoint', [...location, 'mount-target']);
    persistentTargets.push(target);
    add('host-persistent-state', 'Runner requires an admitted package and selects its private host directory', location, undefined, 'host', 'info');
  }
  const namedKeywords = new Set(['type', 'title', 'description', '$comment', 'pattern', 'properties', 'items', 'additionalProperties', 'required', 'enum', 'minLength', 'maxLength', 'maxItems', 'minimum']);
  const inspectSchema = (value: unknown, path: Path) => {
    if (!mapping(value)) { add('schema', 'Expected a schema mapping', path); return; }
    for (const [key, child] of Object.entries(value)) {
      if (!namedKeywords.has(key)) add('schema', `Unsupported schema keyword "${key}"; references and composition are unsupported`, [...path, key]);
      else if (key === 'properties' && mapping(child)) {
        for (const [name, property] of Object.entries(child)) inspectSchema(property, [...path, key, name]);
      } else if (key === 'items' || key === 'additionalProperties' && typeof child !== 'boolean') inspectSchema(child, [...path, key]);
    }
  };
  for (const [name, declaration] of Object.entries(w.schemas ?? {})) {
    if (!identifier.test(name)) add('identifier', 'Invalid schema name', ['schemas', name]);
    inspectSchema(declaration, ['schemas', name]);
    add('host-schema', 'Named schema constraints require runner schema admission', ['schemas', name], undefined, 'host', 'info');
  }
  for (const [name, definition] of Object.entries(w['step-definitions'] ?? {})) {
    const path: Path = ['step-definitions', name];
    if (!identifier.test(name)) add('identifier', 'Invalid step definition name', path);
    if (!mapping(definition.step)) add('step-definition', 'Definition requires a step mapping', [...path, 'step']);
    else if (Object.hasOwn(definition.step, 'id')) add('step-definition', 'Root ID belongs on the definition use', [...path, 'step', 'id']);
    for (const [name, spec] of Object.entries(definition.parameters ?? {})) {
      if (!identifier.test(name)) add('identifier', 'Invalid parameter name', [...path, 'parameters', name]);
      if (spec.type && !['string', 'boolean', 'number', 'object', 'array'].includes(spec.type)) add('input-type', 'Unsupported parameter type', [...path, 'parameters', name, 'type']);
    }
    add('host-step-definition', 'Expansion, parameter types, assets and expanded result scopes require runner admission', path, undefined, 'host', 'info');
  }
  const dependencySets = new Map<string, Set<string>>();
  const trees = new Map(Object.entries(jobs).map(([id, job]) => [id, stepEntries(job.steps)]));
  const reusableIDs = new Map([...trees].map(([id, entries]) => [id, entries.filter(entry => entry.step['use-definition']).map(entry => entry.id)]));
  const expanded = (job: string, name: string) => (reusableIDs.get(job) ?? []).some(id => name.startsWith(id + '__'));
  const stepIndexes = new Map([...trees].map(([id, entries]) => [id, new Map(entries.map((entry, index) => [entry.id, index]))]));
  if (!Object.keys(jobs).length) add('jobs', 'At least one job is required', ['jobs']);
  if (mapping(w.gates) && Object.keys(w.gates).length) add('standalone', 'Gates require PicoClaw', ['gates']);
  for (const key of ['schedule', 'channel_message', 'command', 'runtime_event', 'event']) {
    if (w.on?.[key] != null && (!Array.isArray(w.on[key]) || (w.on[key] as unknown[]).length)) add('standalone', 'Standalone supports manual and workflow_call triggers only', ['on', key]);
  }
  const callable = w.on?.workflow_call as Mapping | undefined;
  if (mapping(callable?.inputs)) for (const [id, input] of Object.entries(callable.inputs)) {
    if (mapping(input) && input.type && !['string', 'boolean', 'number', 'object', 'array', 'skill'].includes(String(input.type))) add('input-type', 'Unsupported input type', ['on', 'workflow_call', 'inputs', id, 'type']);
  }
  const validateFiles = (files: unknown, path: Path) => {
    if (!Array.isArray(files) || files.some(value => typeof value !== 'string' || !value || value.startsWith('/') || /[\\\x00]/.test(value) || value.split('/').includes('..') || value.includes('${{'))) add('files', 'Helper files require static relative paths without traversal', path);
  };
  for (const [id, job] of Object.entries(jobs)) {
    const p: Path = ['jobs', id];
    if (!identifier.test(id)) add('identifier', 'Invalid job ID', p);
    if (job['runs-on'] && job['runs-on'] !== 'local') add('standalone', 'Only runs-on: local is supported', [...p, 'runs-on']);
    if (mapping(job.context) && Object.values(job.context).some(Boolean)) add('standalone', 'Session/delivery context requires PicoClaw', [...p, 'context']);
    if (job.repeat && ((!wholeExpressionValue(job.repeat['max-attempts']) && (typeof job.repeat['max-attempts'] !== 'number' || !Number.isInteger(job.repeat['max-attempts']) || job.repeat['max-attempts'] < 1 || job.repeat['max-attempts'] > 100)) || !job.repeat.until?.trim())) add('repeat', 'Repeat requires max-attempts 1–100 and until', [...p, 'repeat']);
    const each = job['for-each'];
    if (each) {
      if (each.concurrency !== undefined && !wholeExpressionValue(each.concurrency) && (typeof each.concurrency !== 'number' || !Number.isInteger(each.concurrency) || each.concurrency < 1)) add('for-each', 'for-each.concurrency must be a positive integer', [...p, 'for-each', 'concurrency']);
      if (!job.uses || job.repeat || !each.key?.trim()) add('for-each', 'for-each requires a reusable workflow and key, and cannot combine with repeat', [...p, 'for-each']);
      if (!Array.isArray(each.items) && !(typeof each.items === 'string' && /^\s*\$\{\{[^}]+\}\}\s*$/.test(each.items))) add('for-each', 'for-each.items requires an array or a whole expression', [...p, 'for-each', 'items']);
      add('host-iteration', 'Ordered item identities, evidence and checkpoints require host runtime validation', [...p, 'for-each'], undefined, 'host', 'info');
    }
    if (job.container != null) {
      const image = typeof job.container === 'string' ? job.container : job.container?.image;
      if (image !== undefined && (typeof image !== 'string' || !image.trim() || image.includes('${{'))) add('container', 'Container image must be a static string', [...p, 'container']);
      if (mapping(job.container)) for (const key of Object.keys(job.container)) if (!['image', 'files'].includes(key)) add('container', `Unsupported container field ${key}`, [...p, 'container', key]);
      if (mapping(job.container) && job.container.files != null) validateFiles(job.container.files, [...p, 'container', 'files']);
      if (job.uses) add('container', 'Reusable calls cannot declare a container', [...p, 'container']);
    }
    const needs = dependencies(job);
    dependencySets.set(id, new Set(needs));
    for (const dep of needs) if (!Object.hasOwn(jobs, dep)) add('dependency', `Unknown dependency "${dep}"`, [...p, 'needs']);
    if (new Set(needs).size !== needs.length) add('duplicate-dependency', 'Duplicate dependency', [...p, 'needs'], undefined, 'browser', 'warning');
    if (job.uses) {
      const ref = job.uses.trim().replace(/^\.\//, '');
      if (!/^(?:[^/]+\/)*workflows\/.+\.ya?ml$/i.test(ref) || ref.split('/').some(s => !s || s === '.' || s === '..')) add('workflow-ref', 'Expected a safe local workflows/*.yml or *.yaml reference', [...p, 'uses']);
      if (job.steps?.length) add('job-kind', 'Reusable jobs cannot contain steps', p);
    } else {
      if (!job.steps?.length) add('steps', 'Job requires steps', [...p, 'steps']);
      if ((mapping(job.with) && Object.keys(job.with).length) || job.secrets != null) add('job-kind', 'with/secrets require a reusable workflow', p);
    }
    let handlerCount = 0;
    const validateSteps = (steps: Step[], parent: Path, depth = 0) => {
    const seen = new Set<string>();
    const entries = depth === 0 ? trees.get(id)! : steps.map((step, i) => ({ step, path: [...parent.slice(2), i], id: effectiveStepID(step, i) }));
    entries.forEach(({ step, path, id: sid }) => {
      const sp = [...p, ...path];
      if (!identifier.test(sid) || seen.has(sid)) add('identifier', 'Invalid or duplicate effective step ID', [...sp, 'id']);
      seen.add(sid);
      if (Object.hasOwn(step, 'use-definition')) {
        const definitions = w['step-definitions'] ?? {};
        const definition = Object.hasOwn(definitions, step['use-definition']!) ? definitions[step['use-definition']!] : undefined;
        if (!step.id || !identifier.test(step.id)) add('step-definition', 'Definition use requires an explicit valid ID', [...sp, 'id']);
        if (!identifier.test(step['use-definition']!) || !definition) add('step-definition', 'Unknown step definition', [...sp, 'use-definition']);
        for (const key of Object.keys(step)) if (!['id', 'name', 'if', 'with', 'use-definition', 'continue-on-error', ...handlerKinds, 'handlerTimeout'].includes(key)) add('step-definition', `Definition use cannot combine with ${key}`, [...sp, key]);
        if (definition) {
          for (const key of Object.keys(step.with ?? {})) if (!Object.hasOwn(definition.parameters ?? {}, key)) add('step-definition', `Unknown parameter "${key}"`, [...sp, 'with', key]);
          for (const [key, spec] of Object.entries(definition.parameters ?? {})) if (spec.required && spec.default === undefined && !Object.hasOwn(step.with ?? {}, key)) add('step-definition', `Required parameter "${key}" is missing`, [...sp, 'with', key]);
        }
        return;
      }
      const kind = blockKind(step);
      const docker = step.uses?.startsWith('docker://');
      if (step.files != null) { validateFiles(step.files, [...sp, 'files']); if (!docker) add('files', 'Step files require a Docker step; use container.files for job helpers', [...sp, 'files']); }
      if (job.container && (step.parallel || step.conversation || stepAction(step) && !docker)) add('container', 'Shared containers support sequential commands, Docker steps and sequence blocks only', sp);
      if (kind) {
        if (depth > 0) add('handler-action', 'Structural blocks cannot appear inside lifecycle handlers', sp);
        if (!step[kind]?.length) add('block', `${kind} requires at least one step`, [...sp, kind]);
        for (const key of Object.keys(step)) if (!['id', 'name', 'if', kind].includes(key)) add('block', `Block cannot contain ${key}`, [...sp, key]);
        return;
      }
      const conversation = Object.hasOwn(step, 'conversation');
      if (conversation) {
        if (depth > 0 || [...handlerKinds, 'handlerTimeout'].some(key => Object.hasOwn(step, key))) add('handler-action', 'Conversations cannot own or appear inside lifecycle handlers', sp);
        const participants = step.conversation ?? [];
        if (participants.length < 2 || participants.length > 16 || participants.some(role => !identifier.test(role)) || new Set(participants).size !== participants.length) add('conversation', 'conversation requires 2–16 distinct literal role identifiers', [...sp, 'conversation']);
        if (step.start && !participants.includes(step.start)) add('conversation', 'start must name a declared participant', [...sp, 'start']);
        if (!participants.includes(step.finishBy ?? '')) add('conversation', 'finishBy must name a declared participant', [...sp, 'finishBy']);
        for (const [key, limit] of [['maxTurns', 100], ['maxMessages', 256]] as const) if (step[key] !== undefined && (!Number.isInteger(step[key]) || step[key]! < 1 || step[key]! > limit)) add('conversation', `${key} must be an integer from 1 to ${limit}`, [...sp, key]);
        if (typeof step.prompt !== 'string' || !step.prompt.trim()) add('conversation', 'Conversation requires a nonempty prompt', [...sp, 'prompt']);
        if (step.timeout && !validDuration(String(step.timeout), 86400000000000n)) add('timeout', 'Expected a positive Go duration of at most 24h', [...sp, 'timeout']);
        for (const key of ['uses', 'agent', 'argv', 'run', 'shell', 'working-directory', 'context']) if (Object.hasOwn(step, key)) add('conversation', `Conversation cannot contain ${key}`, [...sp, key]);
        for (const key of Object.keys(step.with ?? {})) if (!['output', 'model', 'workspace'].includes(key)) add('conversation', `Unsupported conversation parameter "${key}"`, [...sp, 'with', key]);
        const output = step.with?.output;
        const completionSchema = mapping(output) && typeof output.schema === 'string' ? w.schemas?.[output.schema] : mapping(output) ? output.schema : undefined;
        if (mapping(completionSchema) && completionSchema.type !== undefined && completionSchema.type !== 'object') add('conversation-output', 'Conversation completion schema must have type object', [...sp, 'with', 'output', 'schema']);
        if (output != null) add('host-schema', 'Structured output contract requires runner schema admission', [...sp, 'with', 'output'], undefined, 'host', 'info');
        if (mapping(output) && typeof output.schema === 'string' && !Object.hasOwn(w.schemas ?? {}, output.schema)) add('schema-reference', `Unknown workflow-local schema "${output.schema}"`, [...sp, 'with', 'output', 'schema']);
        add('host-conversation', 'Resumable sessions and managed messaging require host adapter admission', [...sp, 'conversation'], undefined, 'host', 'info');
        return;
      }
      for (const key of ['start', 'finishBy', 'maxTurns', 'maxMessages']) if (Object.hasOwn(step, key)) add('conversation', `${key} requires conversation`, [...sp, key]);
      const shorthand = Object.hasOwn(step, 'agent');
      const prompt = Object.hasOwn(step, 'prompt');
      const uses = stepAction(step);
      if (shorthand) add('agent', 'agent shorthand was removed; use agent/run with with.agent', [...sp, 'agent']);
      if (shorthand && Object.hasOwn(step, 'uses')) add('agent', 'agent cannot be combined with uses', [...sp, 'agent']);
      if (prompt) add('agent', 'Top-level prompt requires conversation; use with.prompt for agent/run', [...sp, 'prompt']);
      if (prompt && Object.hasOwn(step.with ?? {}, 'prompt')) add('agent', 'prompt cannot be combined with with.prompt', [...sp, 'prompt']);
      if (step.protocol) {
        if (depth > 0 || handlerKinds.some(kind => step[kind]?.length) || step.handlerTimeout) add('protocol', 'Structured helpers cannot own or appear inside ordinary lifecycle handlers', [...sp, 'protocol']);
        if (step.protocol !== 'action-v1') add('protocol', 'Unsupported container protocol', [...sp, 'protocol']);
        if (!job.container && !docker) add('protocol', 'action-v1 requires a job container or Docker step', [...sp, 'protocol']);
        if (!['read_only', 'external_mutation'].includes(step.effect ?? '')) add('protocol', 'Structured helpers require an explicit effect', [...sp, 'effect']);
        for (const key of ['input-schema', 'output-schema'] as const) {
          const raw = step[key], declaration = typeof raw === 'string' ? w.schemas?.[raw] : raw;
          if (!mapping(declaration) || declaration.type !== 'object') add('schema', 'Structured helpers require an object schema or a known workflow-local name', [...sp, key]);
          else inspectSchema(declaration, [...sp, key]);
        }
        for (const text of [...(step.argv ?? []), step.run, step.shell, step['working-directory']]) if (typeof text === 'string' && text.includes('${{')) add('protocol', 'Structured executable commands and settings must be static; use input for business data', sp);
        for (const [key,value] of Object.entries(step.env ?? {})) if (value.includes('${{') && !/^\s*\$\{\{\s*secrets\.[A-Za-z_][A-Za-z0-9_-]*\s*\}\}\s*$/.test(value)) add('protocol', 'Structured env expressions must reference one secret directly', [...sp, 'env', key]);
      } else if (['effect', 'input', 'input-schema', 'output-schema'].some(key => step[key] !== undefined)) add('protocol', 'Structured fields require protocol: action-v1', sp);
      const command = !!(step.argv?.length || step.run);
      if (step.onResult?.length || step.onComplete?.length || step.onIncomplete?.length) {
        if (uses !== 'agent/run') add('completion', 'Completion hooks require agent/run', sp);
        const output = mapping(step.with?.output) ? step.with.output : undefined;
        const schema = output && typeof output.schema === 'string' ? w.schemas?.[output.schema] : output?.schema;
        if (!mapping(schema) || schema.type !== 'object' || !Array.isArray(schema.required) || !schema.required.includes('complete') || !mapping(schema.properties) || !mapping(schema.properties.complete) || schema.properties.complete.type !== 'boolean') add('completion', 'Completion hooks require an object schema with required boolean complete', [...sp, 'with', 'output']);
      }
      if ((depth > 0 || handlerKinds.some(kind => step[kind]?.length)) && !command && !uses?.startsWith('agent/')) add('handler-action', 'Lifecycle handlers support agent and command steps only', sp);
      const params: Mapping = { ...step.with, ...(prompt ? { prompt: step.prompt } : {}) };
      if (command) {
        if (uses) add('command', 'Commands cannot have uses', sp);
        for (const key of Object.keys(params)) if (!['input', 'output'].includes(key)) add('command', `Unsupported command parameter ${key}`, [...sp, 'with', key]);
        if (step.run && (!step.shell && !job.container || step.argv?.length)) add('command', 'run requires shell and cannot have argv', sp);
        if (!step.run && step.shell) add('command', 'shell requires run', sp);
        if (step.timeout && !validDuration(String(step.timeout))) add('timeout', 'Expected a positive Go duration', [...sp, 'timeout']);
      } else if (docker) {
        if (!step.uses!.slice(9).trim() || step.uses!.includes('${{')) add('container', 'Docker image must be static', [...sp, 'uses']);
        if (step.argv?.length || step.run || step.shell) add('container', 'Docker steps cannot combine with command fields', sp);
        for (const [key, value] of Object.entries(params)) if (!['entrypoint', 'args'].includes(key) || typeof value !== 'string' || value.includes('${{')) add('container', 'Docker steps accept static entrypoint and args strings only', [...sp, 'with', key]);
        if (typeof params.args === 'string' && !validContainerArgs(params.args)) add('container', 'Docker arguments contain an unfinished quote or escape', [...sp, 'with', 'args']);
        if (step.timeout && !validDuration(String(step.timeout))) add('timeout', 'Expected a positive Go duration', [...sp, 'timeout']);
      } else {
        if (step.shell || step.timeout || step['working-directory']) add('command', 'Command fields require argv or run', sp);
        const allowed = Object.hasOwn(controllerParameters, uses ?? '') ? controllerParameters[uses!] : undefined;
        if (allowed) {
          for (const key of Object.keys(params)) if (!allowed.includes(key)) add('action', `Unsupported controller parameter "${key}"`, [...sp, 'with', key]);
          const required = uses === 'git/commit' ? ['path', 'message'] : uses === 'github/pr' ? ['path', 'commit', 'title'] : uses === 'workspace/integrate' ? ['path'] : [];
          for (const key of required) if (params[key] == null) add('action', `Action requires ${key}`, [...sp, 'with', key]);
        } else if (uses === 'input/wait') {
          for (const key of Object.keys(params)) if (!['prompt', 'evidence-id', 'payload'].includes(key)) add('input-wait', `Unsupported input/wait parameter "${key}"`, [...sp, 'with', key]);
          for (const key of ['prompt', 'evidence-id']) if (typeof params[key] !== 'string' || !params[key].trim()) add('input-wait', `input/wait requires string ${key}`, [...sp, 'with', key]);
        } else if (/^action\/[A-Za-z_][A-Za-z0-9_-]*$/.test(uses ?? '')) {
          add('host-action', 'Registered action availability and typed schemas require host runtime validation', [...sp, 'uses'], undefined, 'host', 'info');
        } else {
          if (uses !== 'agent/run') add('action', 'Expected agent/run or a controller action', [...sp, 'uses']);
          if (mapping(params.agent)) {
            const { select, definitions } = params.agent;
            const names = mapping(definitions) ? Object.keys(definitions) : [];
            if (Object.keys(params.agent).length !== 2 || typeof select !== 'string' || !select.trim() || !mapping(definitions) || names.length < 1 || names.length > 32
              || names.some(name => !name.trim() || new TextEncoder().encode(name).length > 128 || name.includes('${{') || typeof definitions[name] !== 'string' || !definitions[name].trim() || definitions[name].includes('${{'))
              || !wholeExpressionValue(select) && !Object.hasOwn(definitions, select)) {
              add('agent-definition', 'Agent selection requires select and 1–32 literal named definition paths', [...sp, 'with', 'agent']);
            }
          } else if (typeof params.agent !== 'string' || !params.agent.trim()) add('agent-definition', 'agent/run requires a definition path, agent reference or definition selection', [...sp, 'with', 'agent']);
          for (const key of Object.keys(params)) if (!['agent', 'input', 'model', 'prompt', 'message', 'workspace', 'output', 'turns', 'checklist', 'skill'].includes(key)) add('action', `Unsupported agent parameter "${key}"`, [...sp, 'with', key]);
          if (Object.hasOwn(params, 'skill')) {
            const skill = params.skill;
            const declared = mapping(callable?.inputs) && mapping(skill) && typeof skill.input === 'string' ? callable.inputs[skill.input] : undefined;
            const evidence = mapping(skill) ? skill.evidence : undefined;
            const resourcePath = (value: unknown): value is string => typeof value === 'string' && !!value && value !== '.' && !value.startsWith('/') && !/[\\\x00]/.test(value) && !value.split('/').includes('..') && !value.includes('${{');
            const canonicalResource = (value: string) => value.split('/').filter(part => part !== '' && part !== '.').join('/');
            const admittedText = (value: unknown): value is string => typeof value === 'string' && !!value.trim() && new TextEncoder().encode(value).length <= 65536 && !value.replace(/\$\{\{\s*inputs\.[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z_][A-Za-z0-9_-]*)*\s*\}\}/g, '').includes('${{');
            const children = mapping(skill) && skill.children === undefined ? [] : mapping(skill) ? skill.children : undefined;
            const requiredChildren = mapping(evidence) && evidence.children === undefined ? [] : mapping(evidence) ? evidence.children : undefined;
            const validChildren = Array.isArray(children) && Array.isArray(requiredChildren) && children.length === requiredChildren.length && children.length <= 1
              && children.every(child => mapping(child) && Object.keys(child).every(key => ['name', 'prompt', 'description', 'tools', 'resources', 'model', 'max-turns', 'max-calls', 'background'].includes(key))
                && typeof child.name === 'string' && /^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$/.test(child.name) && child.name.length <= 48 && requiredChildren[0] === child.name
                && admittedText(child.prompt) && admittedText(child.description) && new TextEncoder().encode(child.description).length <= 512
                && Array.isArray(child.tools) && child.tools.length === 1 && child.tools[0] === 'Read' && child.model === 'inherit' && child.background === false && child['max-turns'] === 2 && child['max-calls'] === 1
                && Array.isArray(child.resources) && child.resources.length > 0 && child.resources.length <= 32 && new Set(child.resources.map(resource => typeof resource === 'string' ? canonicalResource(resource) : resource)).size === child.resources.length
                && child.resources.every(resource => resourcePath(resource) && mapping(skill) && Array.isArray(skill.resources) && skill.resources.some(parent => typeof parent === 'string' && (canonicalResource(resource) === canonicalResource(parent) || canonicalResource(resource).startsWith(canonicalResource(parent) + '/')))));
            const valid = mapping(skill) && Object.keys(skill).every(key => ['input', 'arguments', 'resources', 'evidence', 'children'].includes(key))
              && typeof skill.input === 'string' && mapping(declared) && declared.type === 'skill'
              && (skill.arguments === undefined || typeof skill.arguments === 'string' && new TextEncoder().encode(skill.arguments).length <= 65536
                && !skill.arguments.replace(/\$\{\{\s*inputs\.[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z_][A-Za-z0-9_-]*)*\s*\}\}/g, '').includes('${{'))
              && (skill.resources === undefined || Array.isArray(skill.resources) && skill.resources.length <= 128 && skill.resources.every(resourcePath))
              && mapping(evidence) && evidence.invocation === 'required' && Object.keys(evidence).every(key => ['invocation', 'children'].includes(key))
              && validChildren
              && (typeof params.agent === 'string' && !!params.agent.trim() || mapping(params.agent));
            const selectedOutputEnabled = typeof params.output === 'string' ? !!params.output.trim() : mapping(params.output) && (typeof params.output.format === 'string' && !!params.output.format.trim() || Object.hasOwn(params.output, 'schema'));
            if (selectedOutputEnabled && (!mapping(params.output) || params.output['repair-attempts'] !== 0)) add('skill-repair', 'Selected skills require output.repair-attempts: 0; tool-free repair is unverified', [...sp, 'with', 'output']);
            if (!valid) add('skill', 'Skill requires a declared type: skill input, pinned arguments/resources and required evidence; a child requires one foreground Read declaration with inherited model, max-turns 2, max-calls 1 and resource subset', [...sp, 'with', 'skill']);
            else add('host-skill', 'Skill source bytes, pinned model and supported provider profile require host admission', [...sp, 'with', 'skill'], undefined, 'host', 'info');
          }
          if (Object.hasOwn(params, 'checklist')) {
            const normalizeBudget = (object: Mapping, path: Path) => {
              if (!Object.hasOwn(object, 'max-retries')) return;
              const node = doc?.getIn([...path, 'max-retries'], true);
              const value = runnerTaskAllowance(node);
              if (value !== undefined && Number.isInteger(value) && value >= 0 && value <= 100) {
                object['max-retries'] = value;
                if (isScalar(node)) node.value = value;
              }
            };
            const normalizeText = (object: Mapping | unknown[], key: string | number, path: Path) => {
              const node = doc?.getIn(path, true);
              if (!isScalar(node) || node.tag !== 'tag:yaml.org,2002:binary') return;
              // Node's binary decoder tolerates malformed base64 that yaml.v3 rejects.
              const source = (node.source ?? '').replace(/[\r\n]/g, '');
              if (!/^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(source)) {
                add('checklist', 'Checklist binary strings require valid base64', path, node);
                return;
              }
              try { Object.defineProperty(object, key, { value: normalizeStringScalar(node), writable: true, configurable: true, enumerable: true }); }
              catch { add('checklist', 'Checklist strings require valid UTF-8', path, node); }
            };
            const checklistPath = [...sp, 'with', 'checklist'];
            if (mapping(params.checklist)) {
              normalizeBudget(params.checklist, checklistPath);
              const stages = params.checklist.stages;
              if (Array.isArray(stages)) stages.forEach((stage, index) => {
                const path = [...checklistPath, 'stages', index];
                normalizeText(stages, index, path);
                if (mapping(stage)) {
                  normalizeBudget(stage, path);
                  for (const key of ['prompt', 'run', 'shell', 'working-directory', 'timeout']) normalizeText(stage, key, [...path, key]);
                  const argv = stage.argv;
                  if (Array.isArray(argv)) argv.forEach((_, i) => normalizeText(argv, i, [...path, 'argv', i]));
                }
              });
            }
            const error = checklistError(params.checklist, doc?.getIn(checklistPath, true));
            if (error) add('checklist', error, [...sp, 'with', 'checklist']);
          }
          for (const key of ['prompt', 'message', 'model', 'workspace']) if (params[key] != null && (typeof params[key] !== 'string' || (() => { const n = doc?.getIn([...sp, 'with', key], true); return isScalar(n) && n.type === 'PLAIN' && !n.tag && runnerTimestamp(String(params[key])); })())) add('action', `Agent ${key} must be a string`, [...sp, 'with', key]);
          if (params.turns != null && !wholeExpressionValue(params.turns)) {
            const node = doc?.getIn([...sp, 'with', 'turns'], true);
            const allowance = runnerTaskAllowance(node);
            if (allowance === undefined || !Number.isInteger(allowance) || allowance < 1 || allowance > 2147483647) add('action', 'Agent turns must be a positive integer no greater than 2147483647', [...sp, 'with', 'turns']);
            else {
              step.with!.turns = allowance;
              if (isScalar(node)) node.value = allowance;
            }
          }
          if (params.prompt == null && params.message == null) add('action', 'Agent requires prompt or message', [...sp, 'with']);
          if (params.output != null) add('host-schema', 'Structured output contract requires runner schema admission', [...sp, 'with', 'output'], undefined, 'host', 'info');
          if (mapping(params.output) && typeof params.output.schema === 'string' && !Object.hasOwn(w.schemas ?? {}, params.output.schema)) {
            add('schema-reference', `Unknown workflow-local schema "${params.output.schema}"`, [...sp, 'with', 'output', 'schema']);
          }
        }
      }
      if (mapping(step.context) && Object.values(step.context).some(Boolean)) add('standalone', 'Step context is unsupported standalone', [...sp, 'context']);
      if (step.handlerTimeout && (!validDuration(step.handlerTimeout, 300000000000n) || !handlerKinds.some(kind => step[kind]?.length))) add('handler-timeout', 'Handler timeout requires handlers and a positive duration no greater than 5m', [...sp, 'handlerTimeout']);
      for (const kind of handlerKinds) if (step[kind]?.length) {
        handlerCount += step[kind]!.length;
        if (depth >= 8) add('handler-depth', 'Handler nesting exceeds 8', [...sp, kind]);
        else validateSteps(step[kind]!, [...sp, kind], depth + 1);
      }
    });
    };
    validateSteps(job.steps ?? [], [...p, 'steps']);
    if (handlerCount > 100) add('handler-count', 'A job cannot contain more than 100 handler steps', [...p, 'steps']);
  }
  const state = new Map<string, number>();
  for (const start of Object.keys(jobs)) {
    const pending = [{ id: start, exiting: false }];
    while (pending.length) {
      const { id, exiting } = pending.pop()!;
      if (exiting) { state.set(id, 2); continue; }
      if (state.get(id) === 1) { add('cycle', `Dependency cycle at "${id}"`, ['jobs', id, 'needs']); continue; }
      if (state.get(id) === 2 || !Object.hasOwn(jobs, id)) continue;
      state.set(id, 1); pending.push({ id, exiting: true });
      const needs = dependencies(jobs[id]);
      for (let index = needs.length - 1; index >= 0; index--) pending.push({ id: needs[index], exiting: false });
    }
  }
  // Expression paths are inspected, never evaluated. Only recognized dot paths are rewritten.
  const inspect = (value: unknown, path: Path, jobID?: string, namedStepPath?: Path) => {
    const contextPath = namedStepPath ?? path;
    if (typeof value === 'string') {
      if (!hasExpressionReferences(path)) return;
      const warnedProducers = new Set<string>();
      for (const ref of references(value, isExpressionPath(path))) {
        // Definition-local scopes are resolved after expansion by the host.
        if (path[0] === 'step-definitions' && ref.scope !== 'inputs' && ref.scope !== 'secrets') continue;
        if (ref.scope === 'failed' || ref.scope === 'error') {
          if (path[0] === 'schemas' && !namedStepPath) continue;
          const fields = ref.scope === 'failed' ? ['id', 'uses', 'prompt'] : ['message', 'class'];
          const field = `${ref.id}${ref.output !== undefined ? `.outputs.${ref.output}` : ''}${ref.tail ?? ''}`;
          if (!inHandlerPath(contextPath)) add('handler-context', `${ref.scope} context is available only inside step handlers`, path);
          else if (!fields.includes(field)) add('handler-context', `Unknown ${ref.scope} context field "${field}"`, path);
          continue;
        }
        if (ref.scope === 'steps' && inHandlerPath(contextPath)) {
          if (!completedSteps(w, contextPath).has(ref.id)) add('expression-reference', `Step result "${ref.id}" is unavailable here; reference a completed preceding step`, path);
          continue;
        }
        // Shared declarations have no local job until an agent uses them.
        if (path[0] === 'schemas' && (ref.scope === 'steps' || ref.scope === 'needs' || ref.scope === 'jobs') && namedStepPath === undefined) continue;
        if (path[0] === 'schemas' && (ref.scope === 'inputs' || ref.scope === 'secrets') && namedStepPath !== undefined) continue;
        if (ref.scope === 'inputs' || ref.scope === 'secrets') {
          // Manual runs may receive inputs and secrets from their host. A
          // callable interface makes these names statically knowable.
          const entries = callable?.[ref.scope];
          if (mapping(callable) && (!mapping(entries) || !Object.hasOwn(entries, ref.id))) {
            if (ref.scope === 'secrets') add('expression-reference', `Secret "${ref.id}" is not declared in the callable interface; the host must supply it`, path, undefined, 'host', 'warning');
            else add('expression-reference', `Unknown inputs reference "${ref.id}"`, path);
          }
          continue;
        }
        if (ref.scope === 'steps' && jobID && expanded(jobID, ref.id) || ref.step !== undefined && expanded(ref.id, ref.step)) continue;
        const exists = ref.scope === 'steps' ? jobID && stepIndexes.get(jobID)?.has(ref.id) : Object.hasOwn(jobs, ref.id);
        if (!exists) add('expression-reference', `Unknown ${ref.scope} reference "${ref.id}"`, path);
        if (exists && ref.scope === 'needs' && jobID && !dependencySets.get(jobID)?.has(ref.id) && !warnedProducers.has(ref.id)) {
          warnedProducers.add(ref.id);
          add('expression-dependency', `Job "${diagnosticLabel(ref.id)}" is missing from Dependencies of "${diagnosticLabel(jobID)}". Review Dependencies and explicitly add the producer if needed.`, path, undefined, 'browser', 'warning');
        }
        if (exists && (ref.scope === 'jobs' || ref.scope === 'needs') && ref.step === undefined && ref.output !== undefined && !jobs[ref.id].uses && !Object.hasOwn(jobs[ref.id].outputs ?? {}, ref.output)) {
          add('expression-reference', `Unknown output "${ref.output}" of job "${ref.id}"`, path);
        }
        if (ref.step !== undefined) {
          if (ref.scope === 'jobs' && jobID || ref.scope === 'needs' && !jobID) add('expression-reference', `${ref.scope} step results are unavailable in this scope`, path);
          if (ref.scope === 'needs' && jobID && !dependencySets.get(jobID)?.has(ref.id)) add('expression-reference', `Step results require a declared dependency on "${ref.id}"`, path);
          if (exists) {
            const producer = jobs[ref.id];
            if (producer.uses || producer['for-each']) add('expression-reference', `Job "${ref.id}" does not expose individual step results; use its outputs or items`, path);
            else if (!stepIndexes.get(ref.id)?.has(ref.step)) add('expression-reference', `Unknown step "${ref.step}" of job "${ref.id}"`, path);
          }
        }
        if (exists && ref.scope === 'steps' && jobID && (isConciseStepReference(ref) || (trees.get(jobID) ?? []).some(entry => blockKind(entry.step)))) {
          const entry = containingStep(trees.get(jobID) ?? [], contextPath.slice(2));
          const inStep = entry !== undefined;
          const afterSteps = path[2] === 'outputs' || path[2] === 'repeat' && path[3] === 'until';
          if (!inStep && !afterSteps || inStep && !entry.available.has(ref.id)) add('expression-reference', `Step result "${ref.id}" is unavailable here; reference a completed preceding step`, path);
        }
      }
    }
    else if (Array.isArray(value)) value.forEach((item, i) => inspect(item, [...path, i], jobID, namedStepPath));
    else if (mapping(value)) Object.entries(value).forEach(([key, item]) => inspect(item, [...path, key], path.length === 1 && path[0] === 'jobs' ? key : jobID, namedStepPath));
  };
  inspect(w, []);
  const inspectNamedOutputs = (steps: Step[], jobID: string, path: Path) => steps.forEach((step, index) => {
    const location = [...path, index];
    const output = step.with?.output;
    if (hasAgentResult(step) && mapping(output) && typeof output.schema === 'string') {
      const declaration = w.schemas?.[output.schema];
      if (mapping(declaration)) inspect(declaration, ['schemas', output.schema], jobID, location);
    }
    for (const kind of [...handlerKinds, 'parallel', 'sequence'] as const) inspectNamedOutputs(step[kind] ?? [], jobID, [...location, kind]);
  });
  for (const [jobID, job] of Object.entries(jobs)) inspectNamedOutputs(job.steps ?? [], jobID, ['jobs', jobID, 'steps']);
}
function validDuration(value: string, maximum = 9223372036854775807n) {
  if (!/^\+?(?:(?:\d+(?:\.\d*)?|\.\d+)(?:ns|us|µs|μs|ms|s|m|h))+$/.test(value)) return false;
  const units: Record<string, bigint> = { ns: 1n, us: 1000n, 'µs': 1000n, 'μs': 1000n, ms: 1000000n, s: 1000000000n, m: 60000000000n, h: 3600000000000n };
  let total = 0n;
  for (const match of value.matchAll(/(\d+(?:\.\d*)?|\.\d+)(ns|us|µs|μs|ms|s|m|h)/g)) {
    const [whole, fraction = ''] = match[1].split('.');
    const integer = whole.replace(/^0+/, '') || '0';
    if (integer.length > 19) return false;
    const digits = fraction.slice(0, 19);
    total += BigInt(integer) * units[match[2]] + (digits ? BigInt(digits) * units[match[2]] / (10n ** BigInt(digits.length)) : 0n);
    if (total > maximum) return false;
  }
  return total > 0n && total <= maximum;
}
