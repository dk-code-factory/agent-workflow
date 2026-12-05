import type { Path, Step, Workflow } from './types';

export const blockKind = (step: Step): 'parallel' | 'sequence' | undefined =>
  Object.hasOwn(step, 'parallel') ? 'parallel' : Object.hasOwn(step, 'sequence') ? 'sequence' : undefined;

export interface StepEntry {
  step: Step;
  /** Path relative to the job, including the initial steps key. */
  path: Path;
  id: string;
  /** Results completed before this step starts, excluding parallel siblings. */
  available: Pick<ReadonlySet<string>, 'has'>;
}

export function stepEntries(steps: Step[] = []): StepEntry[] {
  const entries: StepEntry[] = [];
  type Position = { start: number; end: number; branches: ReadonlyMap<number, number> };
  const positions = new Map<string, Position>();
  let clock = 0;
  let group = 0;
  const visit = (items: Step[], path: Path, prefix: string, branches: ReadonlyMap<number, number>, firstIndex = 0) => {
    items.forEach((step, offset) => {
      const index = firstIndex + offset;
      const fallback = `${prefix}${index + 1}`;
      const position: Position = { start: clock++, end: Infinity, branches };
      const entry: StepEntry = { step, path: [...path, index], id: step.id || fallback, available: {
        has(id) {
          const producer = positions.get(id);
          if (!producer || producer.end >= position.start) return false;
          // DFS visits parallel siblings in an arbitrary order. Their results
          // become visible only after joining the enclosing parallel block.
          for (const [group, branch] of branches) {
            const sibling = producer.branches.get(group);
            if (sibling !== undefined && sibling !== branch) return false;
          }
          return true;
        },
      } };
      entries.push(entry);
      positions.set(entry.id, position);
      const kind = blockKind(step);
      if (kind === 'parallel') {
        const parallelGroup = group++;
        (step.parallel ?? []).forEach((child, branch) => {
          const childBranches = new Map(branches).set(parallelGroup, branch);
          // Preserve the declared branch's index in its path and fallback ID.
          visit([child], [...entry.path, kind], `${fallback}_${kind}_`, childBranches, branch);
        });
      } else if (kind === 'sequence') visit(step.sequence ?? [], [...entry.path, kind], `${fallback}_${kind}_`, branches);
      position.end = clock++;
    });
  };
  visit(steps, ['steps'], 'step_', new Map());
  return entries;
}

export function containingStep(entries: StepEntry[], path: Path): StepEntry | undefined {
  for (let index = entries.length - 1; index >= 0; index--) {
    const entry = entries[index];
    if (entry.path.length <= path.length && entry.path.every((part, offset) => part === path[offset])) return entry;
  }
}

export function producerStep(steps: Step[] | undefined, selection: number | Path): StepEntry | undefined {
  const path = typeof selection === 'number' ? ['steps', selection] : selection;
  return stepEntries(steps).find(entry => entry.path.length === path.length && entry.path.every((part, index) => part === path[index]));
}

// Match the host's namespaceDefinition traversal, including implicit IDs and
// nested uses. Handler-local children do not enter the enclosing job scope.
export function expandedStepIDs(workflow: Workflow, step: Step, instance: string): Set<string> {
  const result = new Set<string>();
  const expand = (use: Step, prefix: string, ancestors: ReadonlySet<string>) => {
    const name = use['use-definition'];
    if (!name || ancestors.has(name) || ancestors.size >= 32) return;
    const root = workflow['step-definitions']?.[name]?.step;
    if (!root) return;
    const visiting = new Set(ancestors).add(name);
    const collect = (node: Step, path: string, isRoot: boolean) => {
      const id = isRoot ? prefix : `${prefix}__${node.id || path}`;
      if (!isRoot) result.add(id);
      if (node['use-definition']) { expand(node, id, visiting); return; }
      for (const kind of ['sequence', 'parallel'] as const) (node[kind] ?? []).filter(Boolean).forEach((child, index) => collect(child, `${path}_${kind}_${index + 1}`, false));
    };
    collect(root, 'step', true);
  };
  expand(step, instance, new Set());
  return result;
}
