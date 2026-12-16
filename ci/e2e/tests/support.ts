// Shared checks of the portal specs.
import AxeBuilder from '@axe-core/playwright';
import { expect, type Page } from '@playwright/test';

/** The host of the demo portal in its paths. */
export const host = 'local';

/** axe with the WCAG 2.2 AA rules finds nothing on the page. */
export async function expectAccessible(page: Page, name: string): Promise<void> {
  const results = await new AxeBuilder({ page })
    .withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa'])
    .analyze();
  const found = results.violations.map((v) => `${v.id}: ${v.help} (${v.nodes.length})`);
  expect(found, `axe on ${name}`).toEqual([]);
}

/** Opens a page and checks that it loads with no console error. */
export async function open(page: Page, path: string): Promise<void> {
  const errors: string[] = [];
  page.on('console', (m) => {
    if (m.type() === 'error') errors.push(m.text());
  });
  page.on('pageerror', (e) => errors.push(e.message));
  const resp = await page.goto(path);
  expect(resp?.status(), `status of ${path}`).toBe(200);
  await expect(page.locator('h1')).toBeVisible();
  expect(errors, `console errors on ${path}`).toEqual([]);
}
