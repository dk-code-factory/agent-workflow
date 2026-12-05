import { expect, test } from '@playwright/test';
import { open, snapshot, field, downloadText } from './harness';
import { parseWorkflow } from '../../../src/validation';

const source = `step-definitions:
  greet:
    parameters: {message: {type: string, required: true}}
    step: {argv: [echo, '\${{ parameters.message }}']}
jobs:
  build:
    steps:
      - {id: first, use-definition: greet, with: {message: hello}}
      - {id: second, use-definition: greet, with: {message: world}}
`;

test('reuse declarations and instance bindings survive inspection, export and history', async ({ page }) => {
  const ui = await open(page, source);
  await ui.getByRole('button', { name: 'first definition: greet', exact: true }).click();
  await expect(ui.getByLabel('Step type', { exact: true })).toHaveValue('definition');
  await expect(ui.getByLabel('Step definition', { exact: true })).toHaveValue('greet');
  await field(page, 'Name', 'First invocation');
  const edited = await snapshot(page);
  expect(edited.workflow['step-definitions'].greet.step.argv).toEqual(['echo', '${{ parameters.message }}']);
  expect(edited.workflow.jobs.build.steps[0].with.message).toBe('hello');
  expect(edited.diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  const exported = await downloadText(page);
  expect(exported).toBe(edited.source);
  expect(parseWorkflow(exported).workflow?.['step-definitions']).toEqual(edited.workflow['step-definitions']);
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect((await snapshot(page)).source).toBe(source);
  await ui.getByRole('button', { name: 'Redo', exact: true }).click();
  expect((await snapshot(page)).source).toBe(edited.source);
  // Definition reference edits diagnose and recover without replacing the body.
  await field(page, 'Step definition', 'absent');
  expect((await snapshot(page)).diagnostics.some((d: any) => d.code === 'step-definition' && d.severity === 'error')).toBe(true);
  await field(page, 'Step definition', 'greet');
  expect((await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  const beforeConversion = (await snapshot(page)).source;
  page.once('dialog', dialog => dialog.accept());
  await ui.getByLabel('Step type', { exact: true }).selectOption('argv');
  expect((await snapshot(page)).workflow.jobs.build.steps[0]['use-definition']).toBeUndefined();
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect((await snapshot(page)).source).toBe(beforeConversion);
});

test('renaming an instance updates expanded results and declaration input renames include conditions', async ({ page }) => {
  const source = `on: {workflow_call: {inputs: {task: {type: string}}}}
step-definitions:
  review:
    parameters: {literal: {type: string, default: '\${{ inputs.task }}'}}
    step: {sequence: [{id: check, argv: [echo, '\${{ inputs.task }}']}, {id: refine, if: inputs.task, argv: [echo]}]}
jobs:
  build:
    steps:
      - {id: first, use-definition: review}
      - {argv: [echo, '\${{ steps.first__refine.outputs.stdout }}']}
  consume:
    needs: build
    steps: [{argv: [echo, '\${{ needs.build.steps.first__check.outputs.stdout }}']}]
`;
  const ui = await open(page, source);
  await ui.getByRole('button', { name: 'first definition: review', exact: true }).click();
  const id = ui.getByLabel('Step ID', { exact: true }); await id.fill('renamed'); await id.press('Enter');
  let changed = await snapshot(page);
  expect(changed.workflow.jobs.build.steps[1].argv[1]).toBe('${{ steps.renamed__refine.outputs.stdout }}');
  expect(changed.workflow.jobs.consume.steps[0].argv[1]).toBe('${{ needs.build.steps.renamed__check.outputs.stdout }}');
  await ui.getByRole('button', { name: 'Undo', exact: true }).click(); expect((await snapshot(page)).source).toBe(source);
  await ui.getByRole('button', { name: 'Redo', exact: true }).click(); expect((await snapshot(page)).source).toBe(changed.source);
  await ui.getByRole('button', { name: 'Workflow properties', exact: true }).click();
  await ui.getByText('Callable inputs', { exact: true }).click();
  const input = ui.getByLabel('Identifier: task', { exact: true }); await input.fill('request'); await input.press('Enter');
  changed = await snapshot(page);
  const definition = changed.workflow['step-definitions'].review;
  expect(definition.step.sequence[0].argv[1]).toBe('${{ inputs.request }}');
  expect(definition.step.sequence[1].if).toBe('inputs.request');
  expect(definition.parameters.literal.default).toBe('${{ inputs.task }}');
  expect(await downloadText(page)).toBe(changed.source);
  await ui.getByRole('button', { name: 'Delete request', exact: true }).click();
  await expect(ui.getByRole('alertdialog')).toContainText('step-definitions.review.step.sequence.1.if');
  await ui.getByRole('button', { name: 'Cancel', exact: true }).click();
  expect((await snapshot(page)).source).toBe(changed.source);
});
