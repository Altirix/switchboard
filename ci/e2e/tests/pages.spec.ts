// axe (WCAG 2.2 AA) on each portal page of support.ts, in light and dark, and the HTML rules of .htmlvalidate.json.
import { expect, test } from '@playwright/test';
import { expectAccessible, expectValidHTML, follow, formPages, host, open, pages } from './support';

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

    for (const [name, path, send] of formPages) {
      test(`${name} passes axe`, async ({ page }) => {
        await open(page, path);
        const answer = page.waitForResponse((r) => r.request().method() === 'POST');
        await send(page);
        await expectAccessible(page, name);
        await expectValidHTML(page, name, await (await answer).text());
      });
    }

    test('a session, a session display and a sample pass axe', async ({ page }) => {
      await open(page, `/${host}/sessions`);
      await follow(page, 'table a[href*="/sessions/"]');
      await expectAccessible(page, 'Session');
      await expectValidHTML(page, 'Session');

      await open(page, `/${host}/views/screen`);
      await follow(page, 'table a[href*="/views/screen/"]');
      await expect(page.locator('iframe.display')).toBeVisible();
      await expectAccessible(page, 'Session display');
      await expectValidHTML(page, 'Session display');

      await open(page, `/${host}/samples`);
      await follow(page, 'table a[href*="/samples/"]');
      await expectAccessible(page, 'Sample');
      await expectValidHTML(page, 'Sample');
    });
  });
}
