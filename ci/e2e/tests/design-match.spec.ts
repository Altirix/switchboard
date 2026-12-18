// The page shows what its board shows (design/README.md). Each screen of design/screens.json lists the elements of
// its board. This spec opens the screen in the demo portal and looks for each element, in light and, for a screen
// with a dark board, in dark. A missing element fails (softly, so one run lists them all). An element with a drift
// note is one the page does not match yet: the spec reports it, and fails once the page shows it, so that the note
// goes. DESIGN_COMPARE_DIR and DESIGN_SHOTS_DIR take pictures of each screen: see design.ts.
import { expect, type Page, test } from '@playwright/test';
import { describeElement, designScreens, type DesignScreen, locate, takePictures, type Theme } from './design';
import { host, open } from './support';

/** How the spec gets to a screen: a path, or a path and the first link that matches a selector there. */
type Reach = string | { path: string; follow: string };

const reach: Record<string, Reach> = {
  overview: '/',
  hosts: '/hosts',
  endpoints: '/endpoints',
  sessions: `/${host}/sessions`,
  'session-details': { path: `/${host}/sessions`, follow: 'table a[href*="/sessions/"]' },
  projects: `/${host}/projects`,
  'project-details': `/${host}/projects/controller`,
  'new-project': `/${host}/projects/new`,
  kinds: `/${host}/kinds`,
  units: `/${host}/units`,
  branches: `/${host}/branches`,
  samples: `/${host}/samples`,
  'sample-details': { path: `/${host}/samples`, follow: 'table a[href*="/samples/"]' },
  evidence: { path: `/${host}/evidence?project=mainboard`, follow: 'a.chip[href*="sample="]' },
  views: `/${host}/views`,
  'browser-view': `/${host}/views/browser`,
  'render-view': `/${host}/views/boards`,
  resources: `/${host}/resources`,
  audit: `/${host}/audit`,
};

/** Screens the demo portal cannot show, with the reason. */
const notInDemo: Record<string, string> = {
  scopes: 'the portal has no Scopes pages yet',
  'scope-details': 'the portal has no Scopes pages yet',
  'scope-key': 'the portal has no Scopes pages yet',
  changes: 'the demo portal has no change service, so it has no Changes page',
};

/** The size of the desktop boards. */
const desktop = { width: 1440, height: 900 };

async function goTo(page: Page, way: Reach): Promise<void> {
  if (typeof way === 'string') {
    await open(page, way);
    return;
  }
  await open(page, way.path);
  await page.locator(way.follow).first().click();
  await expect(page.locator('h1')).toBeVisible();
}

async function checkElements(page: Page, screen: DesignScreen, theme: Theme): Promise<void> {
  const elements = screen.elements ?? [];
  for (const element of elements.filter((e) => e.drift === undefined)) {
    await expect
      .soft(locate(page, element).first(), `${screen.id} (${theme}): ${describeElement(element)}`)
      .toBeVisible({ timeout: 2_000 });
  }
  for (const element of elements.filter((e) => e.drift !== undefined)) {
    if (theme === 'light') {
      test.info().annotations.push({ type: 'design drift', description: `${screen.id}: ${element.drift ?? ''}` });
    }
    expect
      .soft(
        await locate(page, element).count(),
        `${screen.id}: the page now shows ${describeElement(element)}. Remove its drift note in design/screens.json`,
      )
      .toBe(0);
  }
}

const screens = designScreens().filter((s) => (s.elements ?? []).length > 0);

test('every screen with elements has a way to reach it in the demo, or a reason why not', () => {
  const unreachable = screens.map((s) => s.id).filter((id) => reach[id] === undefined && notInDemo[id] === undefined);
  expect(unreachable, 'add the screen to reach or notInDemo in design-match.spec.ts').toEqual([]);
});

test.describe('the page shows what its board shows', () => {
  test.use({ viewport: desktop, colorScheme: 'light' });

  for (const screen of screens) {
    const way = reach[screen.id];
    if (way === undefined) continue;
    test(screen.id, async ({ browser, page }) => {
      await goTo(page, way);
      await checkElements(page, screen, 'light');
      if (screen.boards.dark !== undefined) {
        await page.emulateMedia({ colorScheme: 'dark' });
        await checkElements(page, screen, 'dark');
        await page.emulateMedia({ colorScheme: 'light' });
      }
      await takePictures(browser, page, screen);
    });
  }
});
