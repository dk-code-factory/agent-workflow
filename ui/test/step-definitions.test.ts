import { describe, expect, it } from 'vitest';
import { WorkflowDocument } from '../src/document';
import type { Step } from '../src/types';
import { parseWorkflow } from '../src/validation';

const source = `step-definitions:
  greet:
    parameters: {message: {type: string, required: true}}
    step: {argv: [echo, '\${{ parameters.message }}']}
jobs:
  build:
    steps:
      - {id: first, use-definition: greet, with: {message: hello}}
      - {id: second, use-definition: greet, with: {message: '\${{ steps.first.outputs.stdout }}'}}
`;
describe('step definition authoring', () => {
  it('preserves declarations, references and parameters across visual edits and history', () => {
    const doc = new WorkflowDocument({ source });
    expect(doc.getSnapshot().diagnostics.filter(d => d.severity === 'error')).toEqual([]);
    doc.setField(['jobs', 'build', 'steps', 0, 'with', 'message'], 'changed');
    const edited = doc.getSnapshot().source;
    expect(doc.getSnapshot().workflow?.['step-definitions']).toEqual(parseWorkflow(source).workflow?.['step-definitions']);
    expect(edited).toContain('use-definition: greet');
    doc.undo(); expect(doc.getSnapshot().source).toBe(source);
    doc.redo(); expect(doc.getSnapshot().source).toBe(edited);
    doc.setStepKind('build', 0, 'argv');
    expect(doc.getSnapshot().workflow?.jobs.build.steps?.[0]['use-definition']).toBeUndefined();
    doc.undo(); expect(doc.getSnapshot().source).toBe(edited);
  });
  it('diagnoses unknown definitions and missing/unknown bindings', () => {
    for (const [old, next] of [['use-definition: greet', 'use-definition: missing'], ['message: hello', 'extra: hello'], ['with: {message: hello}', 'with: {}']]) {
      expect(parseWorkflow(source.replace(old, next)).diagnostics.some(d => d.code === 'step-definition' && d.severity === 'error')).toBe(true);
    }
  });
  it('leaves expanded result admission to the host without losing the authoring form', () => {
    const parsed = parseWorkflow(source.replace('steps.first.outputs.stdout', 'steps.first__child.outputs.stdout'));
    expect(parsed.diagnostics.filter(d => d.severity === 'error')).toEqual([]);
    expect(parsed.workflow?.jobs.build.steps?.[0]['use-definition']).toBe('greet');
    expect(parsed.diagnostics.some(d => d.code === 'host-step-definition')).toBe(true);
  });
});

it('gives an anonymous step an explicit identity when converting it into a definition use', () => {
  const doc = new WorkflowDocument({ source: 'step-definitions: {greet: {step: {argv: [echo]}}}\njobs: {build: {steps: [{argv: [echo]}]}}' });
  doc.setStepKind('build', 0, 'definition');
  doc.setField(['jobs', 'build', 'steps', 0, 'use-definition'], 'greet');
  expect(doc.getSnapshot().workflow?.jobs.build.steps?.[0].id).toBe('step_1');
  expect(doc.getSnapshot().diagnostics.filter(d => d.severity === 'error')).toEqual([]);
});

const nested = `on: {workflow_call: {inputs: {task: {type: string}}}}
step-definitions:
  review:
    parameters: {literal: {type: string, default: '\${{ inputs.task }}'}}
    step:
      name: '\${{ inputs.task }}'
      sequence:
        - {id: check, argv: [echo, '\${{ inputs.task }}']}
        - {id: refine, use-definition: leaf}
        - {if: inputs.task, argv: [echo]}
  leaf:
    step: {sequence: [{argv: [echo]}]}
jobs:
  build:
    steps:
      - {id: first, use-definition: review}
      - {id: first__unrelated, argv: [echo]}
      - {argv: [echo, '\${{ steps.first__check.outputs.stdout }}', '\${{ steps.first__refine__step_sequence_1.outputs.stdout }}', '\${{ steps.first__step_sequence_3.outputs.stdout }}', '\${{ steps.first__unrelated.outputs.stdout }}']}
  consume:
    needs: build
    steps: [{argv: [echo, '\${{ needs.build.steps.first__check.outputs.stdout }}']}]
`;

it('renames only actual expanded descendants, including nested uses and implicit IDs', () => {
  const doc = new WorkflowDocument({ source: nested });
  expect(doc.deletionImpact('build', 0).map(path => path.join('.'))).toContain('jobs.consume.steps.0.argv.1');
  doc.renameStep('build', 0, 'renamed');
  const snapshot = doc.getSnapshot();
  expect(snapshot.workflow?.jobs.build.steps?.[2].argv).toEqual(['echo', '${{ steps.renamed__check.outputs.stdout }}', '${{ steps.renamed__refine__step_sequence_1.outputs.stdout }}', '${{ steps.renamed__step_sequence_3.outputs.stdout }}', '${{ steps.first__unrelated.outputs.stdout }}']);
  expect(snapshot.workflow?.jobs.consume.steps?.[0].argv?.[1]).toBe('${{ needs.build.steps.renamed__check.outputs.stdout }}');
  doc.undo(); expect(doc.getSnapshot().source).toBe(nested);
  doc.redo(); expect(doc.getSnapshot().source).toBe(snapshot.source);
});

it('keeps handler-local expanded-looking IDs shadowed during instance rename', () => {
  const doc = new WorkflowDocument({ source: nested.replace('- {argv: [echo,', '- {onComplete: [{id: first__check, argv: [echo]}, {argv: [echo, "${{ steps.first__check.outputs.stdout }}"]}], argv: [echo,') });
  doc.renameStep('build', 0, 'renamed');
  expect(doc.getSnapshot().workflow?.jobs.build.steps?.[2].onComplete?.[1].argv?.[1]).toBe('${{ steps.first__check.outputs.stdout }}');
});

it('rewrites evaluated callable references in declarations while preserving literal defaults and names', () => {
  const doc = new WorkflowDocument({ source: nested });
  const path = ['on', 'workflow_call', 'inputs', 'task'];
  expect(doc.entryDeletionImpact(path)).toContainEqual(['step-definitions', 'review', 'step', 'sequence', 2, 'if']);
  expect(() => doc.deleteEntry(path)).toThrow('confirmation');
  doc.renameEntry(path, 'request');
  const definition = doc.getSnapshot().workflow?.['step-definitions']?.review;
  expect((definition?.step as Step).sequence?.[0].argv?.[1]).toBe('${{ inputs.request }}');
  expect((definition?.step as Step).sequence?.[2].if).toBe('inputs.request');
  expect(definition?.step.name).toBe('${{ inputs.task }}');
  expect(definition?.parameters?.literal.default).toBe('${{ inputs.task }}');
  expect(doc.getSnapshot().diagnostics.filter(d => d.severity === 'error')).toEqual([]);
  doc.undo(); expect(doc.getSnapshot().source).toBe(nested);
  doc.redo();
  doc.deleteEntry(['on', 'workflow_call', 'inputs', 'request'], true);
  expect(doc.getSnapshot().diagnostics.some(d => d.code === 'expression-reference' && d.path[0] === 'step-definitions')).toBe(true);
});
