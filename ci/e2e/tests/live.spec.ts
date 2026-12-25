// The live mark of the portal: a page that lost its event stream for a while turns pale, and a page that has it
// again does not (docs/portal.md, PD02).
import { expect, type Page, test } from '@playwright/test';
import { expectAccessible, host, open } from './support';

/** The part of an event stream that the page uses. The test calls its handlers. */
interface Stream {
  onopen: () => void;
  onerror: () => void;
}

/** Opens a page whose event stream the test drives, on a clock that the test moves. */
async function openPage(page: Page): Promise<(event: keyof Stream) => Promise<void>> {
  await page.clock.install();
  await page.addInitScript(() => {
    Object.assign(window, {
      EventSource: class {
        constructor() {
          Object.assign(window, { stream: this });
        }
        addEventListener(): void {}
      },
    });
  });
  await open(page, `/${host}/kinds`);
  return (event) => page.evaluate((name) => (window as unknown as { stream: Stream }).stream[name](), event);
}

test('a page that has its event stream again does not turn pale', async ({ page }) => {
  const fire = await openPage(page);
  await fire('onerror');
  await page.clock.fastForward(3_000);
  await fire('onerror');
  await fire('onopen');

  await page.clock.fastForward(20_000);

  await expect(page.locator('#live')).toHaveAttribute('data-state', 'live');
  await expect(page.locator('body')).not.toHaveClass(/stale/);
});

test('a page without its event stream for ten seconds turns pale', async ({ page }) => {
  const fire = await openPage(page);
  await fire('onerror');
  await page.clock.fastForward(6_000);
  await fire('onerror');

  await page.clock.fastForward(5_000);

  await expect(page.locator('body')).toHaveClass(/stale/);
  await expectAccessible(page, 'A page without its event stream');
});
