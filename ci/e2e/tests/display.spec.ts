// The display of a session (docs/design.md, section 12.6): its page runs in a sandbox, apart from the portal, and the
// portal's page around it passes the bytes of the WebSocket on.
import { expect, type Page, test } from '@playwright/test';
import { follow, host, open } from './support';

/** Opens the display of the first session of the kind screen. An echo takes the place of its sidecar. */
async function openDisplay(page: Page): Promise<string[]> {
  const sockets: string[] = [];
  await page.routeWebSocket(/.*/, (ws) => {
    sockets.push(new URL(ws.url()).pathname);
    ws.onMessage((message) => ws.send(message));
  });
  await open(page, `/${host}/views/screen`);
  await follow(page, 'table a[href*="/views/screen/"]');
  return sockets;
}

test('the display gets the bytes of its session through the page around it', async ({ page }) => {
  const sockets = await openDisplay(page);

  await expect(page.frameLocator('#display').locator('body')).toHaveAttribute('data-echo', '1,2,3');
  expect(sockets).toEqual([`${new URL(page.url()).pathname}/display/websockify`]);
});

test('a script of the display cannot reach the portal', async ({ page }) => {
  await openDisplay(page);
  const display = page.frameLocator('#display').locator('body');
  await expect(display).toHaveAttribute('data-echo', '1,2,3');

  const reached = await display.evaluate(async () => {
    const tries: Record<string, () => unknown> = {
      page: () => window.parent.document.body,
      cookie: () => document.cookie,
      storage: () => window.localStorage,
      api: () => fetch('/api/v1/kinds'),
    };
    const got: string[] = [self.origin];
    for (const [name, attempt] of Object.entries(tries)) {
      try {
        await attempt();
        got.push(name);
      } catch {
        // Refused, as it must be.
      }
    }
    return got;
  });

  expect(reached).toEqual(['null']);
});

test('the display opened in a new tab fills the window and still gets its bytes', async ({ page, context }) => {
  await openDisplay(page);
  await context.routeWebSocket(/.*/, (ws) => ws.onMessage((message) => ws.send(message)));

  const opened = context.waitForEvent('page');
  await page.getByRole('link', { name: /Open in new tab/ }).click();
  const tab = await opened;

  await expect(tab.frameLocator('#display').locator('body')).toHaveAttribute('data-echo', '1,2,3');
  const box = await tab.locator('#display').boundingBox();
  expect(box).toEqual({ x: 0, y: 0, ...tab.viewportSize() });
});
