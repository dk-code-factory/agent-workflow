import { expect, test } from '@playwright/test';
import { open, field, downloadText } from './harness';

test('preserve handwritten metadata and export a focused form edit', async ({ page }) => {
  const source = `# retained header
name: Original
custom: keep
jobs:
  build:
    # retained step
    steps:
      - id: greet
        uses: agent/run
        with:
          prompt: |
            Line one
            Line two
          agent: claude.yaml
`;
  const ui = await open(page, source); await ui.getByRole('button', { name: 'Split', exact: true }).click();
  await field(page, 'Name', 'Renamed');
  const exported = await downloadText(page);
  expect(exported).toContain('# retained header'); expect(exported).toContain('# retained step');
  expect(exported).toContain('custom: keep'); expect(exported).toContain('Line two');
  expect(exported.indexOf('name:')).toBeLessThan(exported.indexOf('jobs:'));
  expect(exported).toContain('name: Renamed');
});

test('unrelated form edits preserve exact hexadecimal and octal values through export and history', async ({ page }) => {
  const source = `name: Original
on: {workflow_call: {inputs: {config: {type: object, default: {count: 0x20000000000001}}}}}
jobs: {call: {uses: workflows/child.yml, with: {n: 0o400000000000000001}}}
`;
  const ui = await open(page, source);
  await field(page, 'Name', 'Renamed');
  const exported = await downloadText(page);
  expect(exported).toContain('count: 0x20000000000001'); expect(exported).toContain('n: 0o400000000000000001');
  await ui.getByRole('button', { name: 'Undo', exact: true }).click();
  expect(await page.evaluate(() => (window as any).first.getSnapshot().source)).toBe(source);
  await ui.getByRole('button', { name: 'Redo', exact: true }).click();
  expect(await downloadText(page)).toBe(exported);
});
