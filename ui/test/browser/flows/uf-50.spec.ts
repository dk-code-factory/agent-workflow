import { expect, test } from '@playwright/test';
import { readFileSync } from 'node:fs';
import { parse } from 'yaml';
import { open, snapshot, field, job, downloadText } from './harness';

const compatibilityFixture = (file: string) => readFileSync(new URL(`../../../../testdata/ui-compat/${file}`, import.meta.url), 'utf8');

test('retain job helper paths and replace a Docker sibling bundle with reviewed conversion and undo', async ({ page }) => {
  const ui = await open(page, `jobs: {build: {container: ubuntu:24.04, steps: [{id: sibling, uses: 'docker://ubuntu:24.04'}]}}`);
  await job(page);
  await field(page, 'Job helper files (YAML)', '[helpers/, config.json]');
  expect((await snapshot(page)).workflow.jobs.build.container).toEqual({ image: 'ubuntu:24.04', files: ['helpers/', 'config.json'] });
  await field(page, 'Job container image', 'ubuntu:22.04');
  expect((await snapshot(page)).workflow.jobs.build.container.files).toEqual(['helpers/', 'config.json']);
  await ui.getByRole('button', { name: '1. sibling', exact: true }).click();
  await field(page, 'Docker helper files (YAML)', '[alternate/]');
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toEqual(['alternate/']);
  const exported = await downloadText(page); expect(exported).toContain('helpers/'); expect(exported).toContain('alternate/');
  await field(page, 'Docker helper files (YAML)', '[]');
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toEqual([]);
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toEqual(['alternate/']);
  const [conversionMessage] = await Promise.all([
    page.waitForEvent('dialog', { timeout: 5000 }).then(async dialog => {
      const message = dialog.message();
      await dialog.dismiss();
      return message;
    }),
    ui.getByLabel('Step type', { exact: true }).selectOption('argv'),
  ]);
  expect(conversionMessage).toContain('files');
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toEqual(['alternate/']);
  page.once('dialog', dialog => dialog.accept());
  await ui.getByLabel('Step type', { exact: true }).selectOption('argv');
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toBeUndefined();
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toEqual(['alternate/']);
});

test('repair helper path traversal and misplaced ordinary-step files', async ({ page }) => {
  const ui = await open(page, `jobs: {build: {container: {image: ubuntu, files: ['../escape']}, steps: [{argv: [echo, hello], files: [helpers/]}]}}`);
  await expect(ui.locator('.aw-diagnostics')).toContainText('static relative paths without traversal');
  await expect(ui.locator('.aw-diagnostics')).toContainText('Step files require a Docker step');
  await ui.getByRole('button', { name: 'YAML', exact: true }).click();
  await ui.getByRole('textbox', { name: 'Workflow YAML' }).fill(`jobs: {build: {container: {image: ubuntu, files: [helpers/]}, steps: [{argv: [echo, hello]}]}}`);
  await expect.poll(async () => (await snapshot(page)).workflow?.jobs?.build?.container?.files).toEqual(['helpers/']);
  await expect.poll(async () => (await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  expect((await snapshot(page)).workflow.jobs.build.container.files).toEqual(['helpers/']);
  expect(parse(await downloadText(page)).jobs.build.container.files).toEqual(['helpers/']);
  await ui.getByRole('textbox', { name: 'Workflow YAML' }).fill('');
  await expect.poll(async () => (await snapshot(page)).workflow).toBeUndefined();
  await ui.getByRole('textbox', { name: 'Workflow YAML' }).fill(`jobs: {build: {container: {image: ubuntu, files: []}, steps: [{argv: [echo, hello]}]}}`);
  await expect.poll(async () => (await snapshot(page)).workflow?.jobs?.build?.container?.files).toEqual([]);
  expect((await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  expect(parse(await downloadText(page)).jobs.build.container.files).toEqual([]);
});

test('visual edits preserve inherited null bundles and runner scalar filenames through export', async ({ page }) => {
  await open(page, `jobs: {build: {container: {image: ubuntu, files: [123, true, 01]}, steps: [{id: inherited, uses: docker://ubuntu, files: null}, {id: omitted, uses: docker://ubuntu}, {id: empty, uses: docker://ubuntu, files: []}, {id: replaced, uses: docker://ubuntu, files: [FALSE, 0xA]}]}}`);
  expect((await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  await job(page);
  await field(page, 'Name', 'Keep helper declarations');
  const updated = (await snapshot(page)).workflow.jobs.build;
  expect(updated.name).toBe('Keep helper declarations');
  expect(updated.container.files).toEqual(['123', 'true', '01']);
  expect(updated.steps.map((step: any) => step.files)).toEqual([null, undefined, [], ['FALSE', '0xA']]);
  const exported = parse(await downloadText(page)).jobs.build;
  expect(exported.container.files).toEqual(['123', 'true', '01']);
  expect(exported.steps.map((step: any) => step.files)).toEqual([null, undefined, [], ['FALSE', '0xA']]);
});

test('helper-file controls preserve entered scalar filenames and inheritance through export', async ({ page }) => {
  const ui = await open(page, `jobs: {build: {container: ubuntu, steps: [{id: sibling, uses: docker://ubuntu}]}}`);
  const spelling = ['01', 'FALSE', '0xA', '1.0', '010', 'helper.py', 'hélp.py', '\uFEFFhelper.py'];
  await job(page);
  await field(page, 'Job helper files (YAML)', '[!!binary /w==]');
  await expect(ui.getByRole('alert')).toContainText('Edit has not been applied');
  expect((await snapshot(page)).workflow.jobs.build.container).toBe('ubuntu');
  await field(page, 'Job helper files (YAML)', '[01, FALSE, 0xA, 1.0, !!int 010, !!binary aGVscGVyLnB5, !!binary aMOpbHAucHk=, !!binary 77u/aGVscGVyLnB5]');
  expect((await snapshot(page)).workflow.jobs.build.container.files).toEqual(spelling);
  await ui.getByRole('button', { name: '1. sibling', exact: true }).click();
  await field(page, 'Docker helper files (YAML)', '[!!binary /w==]');
  await expect(ui.getByRole('alert')).toContainText('Edit has not been applied');
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toBeUndefined();
  await field(page, 'Docker helper files (YAML)', '[01, FALSE, 0xA, 1.0, !!int 010, !!binary aGVscGVyLnB5, !!binary aMOpbHAucHk=, !!binary 77u/aGVscGVyLnB5]');
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toEqual(spelling);
  let exported = parse(await downloadText(page)).jobs.build;
  expect(exported.container.files).toEqual(spelling);
  expect(exported.steps[0].files).toEqual(spelling);
  await field(page, 'Docker helper files (YAML)', 'null');
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toBeNull();
  expect(parse(await downloadText(page)).jobs.build.steps[0].files).toBeNull();
  await field(page, 'Docker helper files (YAML)', '[]');
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toEqual([]);
  await field(page, 'Docker helper files (YAML)', '');
  exported = parse(await downloadText(page)).jobs.build;
  expect(Object.hasOwn(exported.steps[0], 'files')).toBe(false);
  expect(exported.container.files).toEqual(spelling);
});

test('imported binary helper paths remain editable through export and undo', async ({ page }) => {
  const paths = '[!!binary aGVscGVyLnB5, !!binary aMOpbHAucHk=, !!binary 77u/aGVscGVyLnB5]';
  const source = `jobs: {build: {container: {image: ubuntu, files: ${paths}}, steps: [{id: sibling, uses: docker://ubuntu, files: ${paths}}]}}`;
  const ui = await open(page, source);
  const expected = ['helper.py', 'hélp.py', '\uFEFFhelper.py'];
  expect((await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  await job(page);
  await field(page, 'Name', 'Imported helper bundle');
  expect((await snapshot(page)).workflow.jobs.build.container.files).toEqual(expected);
  expect((await snapshot(page)).workflow.jobs.build.steps[0].files).toEqual(expected);
  let exported = parse(await downloadText(page)).jobs.build;
  expect(exported.container.files).toEqual(expected);
  expect(exported.steps[0].files).toEqual(expected);
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect((await snapshot(page)).source).toBe(source);
  expect((await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  await field(page, 'Job container image', 'ubuntu:24.04');
  exported = parse(await downloadText(page)).jobs.build;
  expect(exported.container.files).toEqual(expected);
  expect(exported.steps[0].files).toEqual(expected);
});

test('retain persistent package state declarations through edits and export, and repair unsafe targets', async ({ page }) => {
  const source = `persistent-state: {ledger: {mount-target: /cf-workflows-state}}
jobs: {build: {container: ubuntu:24.04, steps: [{argv: [cat, /cf-workflows-state/ledger]}]}}
`;
  const ui = await open(page, source);
  await ui.getByRole('button', { name: 'Split', exact: true }).click();
  const yaml = ui.getByRole('textbox', { name: 'Workflow YAML' });
  for (const target of ['/workspace/private', '/state', '../host']) {
    await yaml.fill(source.replace('mount-target: /cf-workflows-state', `mount-target: ${target}`));
    expect((await snapshot(page)).diagnostics.some((d: any) => d.code === 'persistent-state' && d.severity === 'error')).toBe(true);
  }
  await yaml.fill(source);
  await job(page);
  await field(page, 'Name', 'Retained package helper');
  const exported = parse(await downloadText(page));
  expect(exported['persistent-state']).toEqual({ ledger: { 'mount-target': '/cf-workflows-state' } });
  expect((await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect((await snapshot(page)).source).toBe(source);
  await ui.getByRole('button', { name: 'Redo', exact: true }).click();
  expect((await snapshot(page)).workflow['persistent-state']).toEqual(exported['persistent-state']);
});

test('normalize an imported binary persistent-state target through visual editing and history', async ({ page }) => {
  const source = `persistent-state: {ledger: {mount-target: !!binary L2NmLXN0YXRl}}
jobs: {build: {container: ubuntu:24.04, steps: [{argv: [cat, /cf-state/ledger]}]}}
`;
  const ui = await open(page, source);
  expect((await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  expect((await snapshot(page)).workflow['persistent-state'].ledger['mount-target']).toBe('/cf-state');
  await job(page);
  await field(page, 'Name', 'Binary target retained');
  const exported = parse(await downloadText(page));
  expect(exported['persistent-state']).toEqual({ ledger: { 'mount-target': '/cf-state' } });
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect((await snapshot(page)).source).toBe(source);
  expect((await snapshot(page)).workflow['persistent-state'].ledger['mount-target']).toBe('/cf-state');
  await ui.getByRole('button', { name: 'Redo', exact: true }).click();
  expect((await snapshot(page)).workflow['persistent-state']).toEqual(exported['persistent-state']);
  expect((await snapshot(page)).workflow.jobs.build.name).toBe('Binary target retained');
});

test('normalize an imported binary persistent-state resource key through visual editing and history', async ({ page }) => {
  const source = `persistent-state: {!!binary bGVkZ2Vy: {mount-target: /cf-state}}
jobs: {build: {container: ubuntu:24.04, steps: [{argv: [cat, /cf-state/ledger]}]}}
`;
  const ui = await open(page, source);
  const expected = { ledger: { 'mount-target': '/cf-state' } };
  expect((await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  expect((await snapshot(page)).workflow['persistent-state']).toEqual(expected);
  await job(page);
  await field(page, 'Name', 'Binary resource retained');
  expect(parse(await downloadText(page))['persistent-state']).toEqual(expected);
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect((await snapshot(page)).source).toBe(source);
  expect((await snapshot(page)).workflow['persistent-state']).toEqual(expected);
  await ui.getByRole('button', { name: 'Redo', exact: true }).click();
  expect((await snapshot(page)).workflow['persistent-state']).toEqual(expected);
  expect((await snapshot(page)).workflow.jobs.build.name).toBe('Binary resource retained');
  await ui.getByRole('button', { name: 'Split', exact: true }).click();
  await ui.getByRole('textbox', { name: 'Workflow YAML' }).fill(source.replace('!!binary bGVkZ2Vy:', 'ledger: {mount-target: /cf-first}, !!binary bGVkZ2Vy:'));
  expect((await snapshot(page)).diagnostics.some((d: any) => d.code === 'duplicate-key' && d.severity === 'error')).toBe(true);
});

for (const kind of ['high', 'low', 'pair']) test(`diagnose a persistent-state surrogate ${kind} escape and retain repaired Unicode through export and history`, async ({ page }) => {
  const source = compatibilityFixture(`persistent-state-surrogate-${kind}.yml`);
  const repaired = compatibilityFixture('persistent-state-unicode-targets.yml');
  const expected = {
    ascii: { 'mount-target': '/cf-state' }, unicode: { 'mount-target': '/cf-état' },
    literal: { 'mount-target': '/cf-literal-🚀' }, escaped: { 'mount-target': '/cf-escape-🚀' },
  };
  const ui = await open(page, source);
  await ui.getByRole('button', { name: 'Split', exact: true }).click();
  await expect(ui.locator('.aw-diagnostics')).toContainText('invalid Unicode surrogate or YAML escape');
  await expect(ui.getByRole('button', { name: 'Add job', exact: true })).toBeDisabled();
  expect((await snapshot(page)).stale).toBe(true);
  expect((await snapshot(page)).workflow).toBeUndefined();
  // Raw source remains available for repair; it is not a usable visual definition.
  expect(await downloadText(page)).toBe(source);
  await ui.getByRole('textbox', { name: 'Workflow YAML' }).fill(repaired);
  await expect.poll(async () => (await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  expect((await snapshot(page)).workflow['persistent-state']).toEqual(expected);
  await job(page);
  await field(page, 'Name', 'Unicode retained');
  const edited = (await snapshot(page)).source;
  expect(parse(await downloadText(page))['persistent-state']).toEqual(expected);
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect((await snapshot(page)).source).toBe(repaired);
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect((await snapshot(page)).source).toBe(source);
  expect((await snapshot(page)).stale).toBe(true);
  await expect(ui.locator('.aw-diagnostics')).toContainText('invalid Unicode surrogate or YAML escape');
  await ui.getByRole('button', { name: 'Redo', exact: true }).click();
  expect((await snapshot(page)).workflow['persistent-state']).toEqual(expected);
  await ui.getByRole('button', { name: 'Redo', exact: true }).click();
  expect((await snapshot(page)).source).toBe(edited);
  expect(parse(await downloadText(page))['persistent-state']).toEqual(expected);
});
