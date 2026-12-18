// The portal shows its text only in its own fonts: Inter, and JetBrains Mono for code (docs/portal.md, section 9).
// Chromium tells, through the DevTools protocol, which font drew the glyphs of each node. A system font fails.
import { expect, test, type CDPSession, type Page } from '@playwright/test';
import { formPages, linkedPages, open, pages } from './support';

/** The families of the portal's @font-face rules. */
const families = ['Inter', 'JetBrains Mono'];

/** The node types of the DOM: the test runs in Node, which has no DOM constants. */
const elementNode = 1;
const textNode = 3;

/** The node tree of DOM.getDocument, as far as the walk needs it. */
interface DomNode {
  nodeId: number;
  nodeType: number;
  nodeName: string;
  nodeValue: string;
  children?: DomNode[];
  shadowRoots?: DomNode[];
  pseudoElements?: DomNode[];
}

/** The elements and pseudo-elements of the page and of its shadow roots. A frame is another page: it is left out. */
function elements(node: DomNode): DomNode[] {
  const inside = [...(node.children ?? []), ...(node.shadowRoots ?? []), ...(node.pseudoElements ?? [])];
  const own = node.nodeType === elementNode ? [node] : [];
  return [...own, ...inside.flatMap(elements)];
}

/** The text of a node's own text children, for the failure message. */
function ownText(node: DomNode): string {
  return (node.children ?? [])
    .filter((c) => c.nodeType === textNode)
    .map((c) => c.nodeValue.trim())
    .join(' ')
    .slice(0, 40);
}

/** Each font that drew a glyph on the page and is not one of the portal's own, with the node it drew. */
async function foreignFonts(cdp: CDPSession): Promise<string[]> {
  const { root } = await cdp.send('DOM.getDocument', { depth: -1, pierce: true });
  const found: string[] = [];
  for (const node of elements(root as DomNode)) {
    const { fonts } = await cdp.send('CSS.getPlatformFontsForNode', { nodeId: node.nodeId });
    for (const f of fonts) {
      if (!f.isCustomFont || !families.some((family) => f.familyName.startsWith(family))) {
        found.push(`${f.familyName} (${f.glyphCount} glyphs) in <${node.nodeName.toLowerCase()}> "${ownText(node)}"`);
      }
    }
  }
  return [...new Set(found)];
}

/** Opens a page with each fold open, so that the text of menus is laid out too, and waits for its fonts. */
async function show(page: Page, name: string, path: string, follow?: string): Promise<void> {
  if (name === 'Not found') {
    expect((await page.goto(path))?.status()).toBe(404);
  } else {
    await open(page, path);
  }
  if (follow !== undefined) {
    await page.locator(follow).first().click();
    await expect(page.locator('h1')).toBeVisible();
  }
  await page.evaluate(async () => {
    document.querySelectorAll('details').forEach((d) => d.setAttribute('open', ''));
    await document.fonts.ready;
  });
}

/** The faces of the portal's fonts that the page needs have loaded from the portal. */
async function expectFontsLoaded(page: Page, name: string): Promise<void> {
  const loaded = await page.evaluate(() => [...document.fonts].filter((f) => f.status === 'loaded').map((f) => f.family));
  const needsMono = await page.locator('code, pre, kbd, samp, .mono').count();
  const want = needsMono > 0 ? families : families.slice(0, 1);
  for (const family of want) {
    expect.soft(loaded.map((f) => f.replaceAll('"', '')), `${family} loaded on ${name}`).toContain(family);
  }
}

async function expectOwnFonts(page: Page, name: string): Promise<void> {
  await expectFontsLoaded(page, name);
  const cdp = await page.context().newCDPSession(page);
  await cdp.send('DOM.enable');
  await cdp.send('CSS.enable');
  expect(await foreignFonts(cdp), `fonts other than ${families.join(' and ')} on ${name}`).toEqual([]);
}

const sizes = [
  { colorScheme: 'light', viewport: { width: 1280, height: 800 } },
  { colorScheme: 'dark', viewport: { width: 1280, height: 800 } },
  { colorScheme: 'light', viewport: { width: 390, height: 844 } },
] as const;

for (const { colorScheme, viewport } of sizes) {
  test.describe(`${colorScheme} mode, ${viewport.width} wide`, () => {
    test.use({ colorScheme, viewport });

    for (const [name, path] of pages) {
      test(`${name} draws text only in the portal's fonts`, async ({ page }) => {
        await show(page, name, path);
        await expectOwnFonts(page, name);
      });
    }

    for (const [name, path, send] of formPages) {
      test(`${name} draws text only in the portal's fonts`, async ({ page }) => {
        await open(page, path);
        await send(page);
        await page.evaluate(() => document.fonts.ready);
        await expectOwnFonts(page, name);
      });
    }

    for (const [name, path, follow] of linkedPages) {
      test(`${name} draws text only in the portal's fonts`, async ({ page }) => {
        await show(page, name, path, follow);
        await expectOwnFonts(page, name);
      });
    }
  });
}
