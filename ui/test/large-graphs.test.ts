import { expect, it } from 'vitest';
import { spawnSync } from 'node:child_process';
import { stepEntries } from '../src/step-tree';
import { automaticLayout } from '../src/editor';
import { parseWorkflow } from '../src/validation';
import type { Step, Path, Job } from '../src/types';

it('retains branch visibility and fallback IDs without copying preceding result sets', () => {
  const oracle = (steps: Step[]) => {
    const entries: {id: string; path: Path; available: Set<string>}[] = [];
    const visit = (items: Step[], path: Path, prefix: string, incoming: Set<string>, parallel = false): Set<string> => {
      const completed = new Set(incoming);
      items.forEach((step, index) => {
        const fallback = `${prefix}${index + 1}`;
        const entry = {id: step.id || fallback, path: [...path, index], available: new Set(parallel ? incoming : completed)};
        entries.push(entry);
        const kind = step.parallel ? 'parallel' : step.sequence ? 'sequence' : undefined;
        if (kind) for (const id of visit(step[kind]!, [...entry.path, kind], `${fallback}_${kind}_`, entry.available, kind === 'parallel')) completed.add(id);
        completed.add(entry.id);
      });
      return completed;
    };
    visit(steps, ['steps'], 'step_', new Set()); return entries;
  };
  let seed = 17, id = 0;
  const random = () => (seed = Math.imul(seed, 1664525) + 1013904223 >>> 0);
  const generate = (depth: number): Step[] => Array.from({length: 4}, () => {
    const step: Step = random() % 2 ? {id: `named${id++}`} : {};
    if (depth && random() % 3) step[random() % 2 ? 'parallel' : 'sequence'] = generate(depth - 1);
    else step.argv = ['echo'];
    return step;
  });
  const cases = [...Array.from({length: 12}, () => generate(3)), [{parallel: Array.from({length: 12}, () => ({sequence: [{argv: ['echo']}, {argv: ['echo']}]}))}, {argv: ['echo']}]];
  for (const steps of cases) {
    const expected = oracle(steps), actual = stepEntries(steps);
    expect(actual.map(({id, path}) => ({id, path}))).toEqual(expected.map(({id, path}) => ({id, path})));
    for (let i = 0; i < actual.length; i++) for (const id of [...expected.map(entry => entry.id), 'missing']) expect(actual[i].available.has(id), `${i}:${id}`).toBe(expected[i].available.has(id));
  }
});

it('indexes twenty thousand sequential steps in a bounded owned process', () => {
  const module = new URL('../src/step-tree.ts', import.meta.url).href;
  const script = `import {stepEntries} from ${JSON.stringify(module)};
const entries = stepEntries(Array.from({length:20000},()=>({argv:['echo']})));
if(entries.length!==20000 || !entries.at(-1).available.has('step_1') || entries[0].available.has('step_20000') || entries.at(-1).available.has('step_20000')) process.exit(2);`;
  const result = spawnSync(process.execPath, ['--max-old-space-size=128', '--input-type=module', '-e', script], {encoding: 'utf8', timeout: 15000});
  expect(result.error).toBeUndefined(); expect(result.status, result.stderr.slice(-1000)).toBe(0);
});

it('lays out a long dependency chain and validates reverse declaration order iteratively', () => {
  const jobs: Record<string, Job> = Object.fromEntries(Array.from({length: 20000}, (_, i) => [`job${i}`, {needs: i ? [`job${i - 1}`] : [], steps: [{argv: ['echo']}]}]));
  const positions = automaticLayout(jobs);
  expect(Object.keys(positions)).toHaveLength(20000);
  expect(positions.job19999.y).toBeGreaterThan(positions.job19998.y);
  const source = JSON.stringify({jobs: Object.fromEntries(Object.entries(jobs).slice(0, 5000).reverse())});
  const parsed = parseWorkflow(source);
  expect(parsed.usable).toBe(true);
  expect(parsed.diagnostics.filter(d => d.severity === 'error')).toEqual([]);
}, 15000);
