import { expect, test } from '@playwright/test';
import { open, snapshot } from './harness';

test('collapse zoom and rearrange without editing source', async ({ page }) => {
  const ui = await open(page); const before = (await snapshot(page)).source;
  const expand = ui.getByRole('button', { name: 'Expand build', exact: true });
  await expand.click(); await expect(expand).toHaveAttribute('aria-expanded', 'false');
  await expand.click(); await expect(expand).toHaveAttribute('aria-expanded', 'true');
  await ui.getByRole('button', { name: 'Zoom In', exact: true }).click();
  await ui.getByRole('button', { name: 'Fit view', exact: true }).click();
  await ui.getByRole('button', { name: 'Auto layout', exact: true }).click();
  expect((await snapshot(page)).source).toBe(before);
});


test('dragging persists card positions without changing YAML', async ({ page }) => {
  const first = await open(page);
  await page.evaluate(() => (window as any).first.update({ onLayoutChange: (layout: any) => { (window as any).savedLayout = layout; } }));
  await first.getByRole('button', { name: 'Visual', exact: true }).click();
  await first.getByRole('button', { name: 'Fit view', exact: true }).click();
  const node = (id: string) => first.locator(`.react-flow__node[data-id="${id}"]`);
  const source = await page.evaluate(() => (window as any).first.getSnapshot().source);
  const before = await node('build').evaluate(element => (element as HTMLElement).style.transform);
  const header = node('build').locator('.aw-card-title'); await header.hover({ position: { x: 15, y: 5 } });
  const box = await header.boundingBox();
  await page.mouse.move(box!.x + 15, box!.y + 5); await page.mouse.down(); await page.mouse.move(box!.x + 75, box!.y + 35, { steps: 12 }); await page.mouse.up();
  await expect.poll(() => node('build').evaluate(element => (element as HTMLElement).style.transform)).not.toBe(before);
  expect(await page.evaluate(() => (window as any).savedLayout.positions.build)).toBeTruthy();
  expect(await page.evaluate(() => (window as any).first.getSnapshot().source)).toBe(source);
});

test('large dependency chains mount and rearrange without changing YAML', async ({ page }) => {
  const errors: string[] = []; page.on('pageerror', error => errors.push(error.message));
  const count = 5000;
  const source = 'jobs:\n' + Array.from({ length: count }, (_, index) => `  job_${index}: {${index ? `needs: job_${index - 1}, ` : ''}steps: [{argv: [echo]}]}`).join('\n') + '\n';
  const ui = await open(page, source);
  await ui.getByRole('button', { name: 'Visual', exact: true }).click();
  await ui.getByRole('button', { name: 'Auto layout', exact: true }).click();
  expect((await snapshot(page)).source).toBe(source);
  expect((await snapshot(page)).diagnostics.filter((d: any) => d.severity === 'error')).toEqual([]);
  await expect.poll(() => ui.locator('.react-flow__node').count()).toBeGreaterThan(0);
  expect(await ui.locator('.react-flow__node').count()).toBeLessThan(count);
  expect(errors).toEqual([]);
});


test('new jobs retain collision order and ignore stale stored positions', async ({ page }) => {
  await open(page);
  const source = 'jobs:\n  build: {steps: [{argv: [echo]}, {argv: [echo]}]}\n  first: {needs: build, steps: [{argv: [echo]}]}\n  second: {needs: build, steps: [{argv: [echo]}, {argv: [echo]}, {argv: [echo]}]}\n';
  await page.evaluate(source => (window as any).first.update({
    source, layout: { positions: { build: { x: 0, y: 336 }, stale: { x: 344, y: 396 } }, collapsed: {} },
    onLayoutChange: (layout: any) => { (window as any).savedLayout = layout; },
  }), source);
  await expect.poll(() => page.evaluate(() => (window as any).savedLayout?.positions.first)).toEqual({ x: 344, y: 396 });
  const positions = await page.evaluate(() => (window as any).savedLayout.positions);
  expect(positions.build).toEqual({ x: 0, y: 336 });
  expect(positions.second).toEqual({ x: 688, y: 336 });
  expect(positions.stale).toEqual({ x: 344, y: 396 });
  expect((await snapshot(page)).source).toBe(source);
});
