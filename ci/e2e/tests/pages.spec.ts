// axe (WCAG 2.2 AA) on each portal page, in light and dark, and the HTML rules of .htmlvalidate.json. A new page gets a line here.
import { expect, test } from '@playwright/test';
import { expectAccessible, expectValidHTML, host, open } from './support';

const pages: [string, string][] = [
  ['Overview', '/'],
  ['Hosts', '/hosts'],
  ['Peer sessions, through the hub', '/lab2/sessions'],
  ['Endpoints', '/endpoints'],
  ['Sessions', `/${host}/sessions`],
  ['Projects', `/${host}/projects`],
  ['New project', `/${host}/projects/new`],
  ['Project', `/${host}/projects/controller`],
  ['Kinds', `/${host}/kinds`],
  ['Samples', `/${host}/samples`],
  ['Units', `/${host}/units`],
  ['Branches', `/${host}/branches`],
  ['Evidence', `/${host}/evidence`],
  ['Resources', `/${host}/resources`],
  ['Views', `/${host}/views`],
  ['View', `/${host}/views/browser`],
  ['View with a display per session', `/${host}/views/screen`],
  ['Render', `/${host}/views/boards`],
  ['Render diff', `/${host}/views/boards?diff=1`],
  ['Drain', `/${host}/drain`],
  ['Project drain', `/${host}/projects/controller/drain`],
  ['Audit', `/${host}/audit`],
  ['Not found', `/${host}/projects/none`],
];

for (const colorScheme of ['light', 'dark'] as const) {
  test.describe(`${colorScheme} mode`, () => {
    test.use({ colorScheme });

    for (const [name, path] of pages) {
      test(`${name} passes axe`, async ({ page }) => {
        if (name === 'Not found') {
          const resp = await page.goto(path);
          expect(resp?.status()).toBe(404);
        } else {
          await open(page, path);
        }
        await expectAccessible(page, name);
        await expectValidHTML(page, name);
      });
    }

    test('a session, a session display and a sample pass axe', async ({ page }) => {
      await open(page, `/${host}/sessions`);
      await page.locator('table a[href*="/sessions/"]').first().click();
      await expect(page.locator('h1')).toBeVisible();
      await expectAccessible(page, 'Session');
      await expectValidHTML(page, 'Session');

      await open(page, `/${host}/views/screen`);
      await page.locator('table a[href*="/views/screen/"]').first().click();
      await expect(page.locator('iframe.display')).toBeVisible();
      await expectAccessible(page, 'Session display');
      await expectValidHTML(page, 'Session display');

      await open(page, `/${host}/samples`);
      await page.locator('table a[href*="/samples/"]').first().click();
      await expect(page.locator('h1')).toBeVisible();
      await expectAccessible(page, 'Sample');
      await expectValidHTML(page, 'Sample');
    });
  });
}
