// PD26 in docs/portal.md.
// Each portal page reads well at desktop and phone sizes.
// - No text is squeezed into a thin column: a short value may wrap to two lines at most,
//   and longer text keeps at least three words a line.
// - No page scrolls sideways, and no box cuts off its content at the side.
// - On a phone the list tables read as cards: a cell uses the width of its card, never a thin column.
import { expect, test, type Page } from '@playwright/test';
import { follow, linkedPages, open, pages } from './support';

const sizes = {
  desktop: { width: 1280, height: 900 },
  phone: { width: 390, height: 844 },
};

// On a phone, a cell narrower than this part of its table is a squeezed column.
const minShare = 0.8;

// The most lines a run of text may take: two, or one line for each three words of longer text.
const rule = { wordsPerLine: 3, shortLines: 2 };

/** Runs of text in the page that take more lines than the rule allows, as "<tag> text (L lines)". */
async function squeezedText(page: Page): Promise<string[]> {
  return page.locator('main').evaluate((main, { wordsPerLine, shortLines }) => {
    const found: string[] = [];
    const walker = document.createTreeWalker(main, NodeFilter.SHOW_TEXT);
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      const text = node.textContent?.trim() ?? '';
      const words = text ? text.split(/\s+/).length : 0;
      if (words <= shortLines) continue;
      // The lines of the run are the tops of its line boxes; tops closer than 6 px are one line.
      // Text on separate lines by design is in separate elements, so each run is checked on its own.
      const range = document.createRange();
      range.selectNodeContents(node);
      const tops: number[] = [];
      for (const rect of Array.from(range.getClientRects())) {
        if (rect.width > 0 && !tops.some((top) => Math.abs(top - rect.top) < 6)) tops.push(rect.top);
      }
      if (tops.length > Math.max(shortLines, Math.ceil(words / wordsPerLine))) {
        const tag = node.parentElement?.tagName.toLowerCase() ?? '';
        found.push(`<${tag}> ${text.replace(/\s+/g, ' ')} (${tops.length} lines)`);
      }
    }
    return found;
  }, rule);
}

/** How far the page is wider than the window, in px. */
async function sidewaysScroll(page: Page): Promise<number> {
  return page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
}

/** Boxes that cut off their content at the side, as "<tag class> W of N px". Text cut on purpose with an ellipsis (.clip), text for screen readers only and form fields are left out. */
async function clippedBoxes(page: Page): Promise<string[]> {
  return page.locator('main').evaluate((main) =>
    Array.from(main.querySelectorAll<HTMLElement>('*'))
      .filter((el) => !el.closest('.clip, .sr-only, input, textarea, select'))
      .filter((el) => getComputedStyle(el).overflowX !== 'visible' && el.scrollWidth > el.clientWidth + 1)
      .map((el) => `<${el.tagName.toLowerCase()} ${el.className}> ${el.scrollWidth} of ${el.clientWidth} px`),
  );
}

/** On a phone, cells of list tables narrower than minShare of their table, as "table T row R cell C: W of N px". */
async function squeezedCells(page: Page): Promise<string[]> {
  return page.locator('table.list').evaluateAll(
    (tables, share) =>
      tables.flatMap((table, t) => {
        const width = table.getBoundingClientRect().width;
        return Array.from(table.querySelectorAll('tbody tr')).flatMap((row, r) =>
          Array.from(row.children)
            .map((cell, c) => ({ c, w: cell.getBoundingClientRect().width }))
            .filter(({ w }) => w > 0 && w < width * share)
            .map(({ c, w }) => `table ${t} row ${r} cell ${c}: ${Math.round(w)} of ${Math.round(width)} px`),
        );
      }),
    minShare,
  );
}

type Opener = (page: Page) => Promise<void>;

/** The pages to check, as name and a function that opens the page. */
const targets: [string, Opener][] = [
  ...pages
    .filter(([name]) => name !== 'Not found')
    .map(([name, path]): [string, Opener] => [name, (page) => open(page, path)]),
  ...linkedPages.map(([name, list, link]): [string, Opener] => [
    name,
    async (page) => {
      await open(page, list);
      await follow(page, link);
    },
  ]),
];

// mixedLabels gives each phone card label that is not in the app's text font. A label takes the font of its cell, so a
// label of a mono cell would read as data.
async function mixedLabels(page: Page): Promise<string[]> {
  return page.locator('table[data-cards] td[data-label]').evaluateAll((cells) =>
    cells
      .filter((cell) => !getComputedStyle(cell, '::before').fontFamily.startsWith('Inter'))
      .map((cell) => `${cell.getAttribute('data-label')}: ${getComputedStyle(cell, '::before').fontFamily}`),
  );
}

// stretchedBadges gives each badge that is much wider than its own text, as a badge in a card cell that fills the cell.
async function stretchedBadges(page: Page): Promise<string[]> {
  return page.locator('main .badge').evaluateAll((badges) =>
    badges.flatMap((badge) => {
      const range = document.createRange();
      range.selectNodeContents(badge);
      const text = range.getBoundingClientRect().width;
      const width = badge.getBoundingClientRect().width;
      return width > text + 40 ? [`${badge.textContent?.trim()}: ${Math.round(width)} px for ${Math.round(text)} px of text`] : [];
    }),
  );
}

for (const [size, viewport] of Object.entries(sizes)) {
  test.describe(`${size} size`, () => {
    test.use({ viewport });

    for (const [name, go] of targets) {
      test(`${name} keeps its text readable`, async ({ page }) => {
        await go(page);

        const squeezed = await squeezedText(page);
        const sideways = await sidewaysScroll(page);
        const clipped = await clippedBoxes(page);
        const badges = await stretchedBadges(page);

        expect(squeezed, `squeezed text on ${name}`).toEqual([]);
        expect(sideways, `px of sideways scroll on ${name}`).toBe(0);
        expect(clipped, `boxes that cut off their content on ${name}`).toEqual([]);
        expect(badges, `badges stretched past their text on ${name}`).toEqual([]);
      });

      if (size === 'phone') {
        test(`${name} shows its tables as cards`, async ({ page }) => {
          await go(page);

          const squeezed = await squeezedCells(page);
          const labels = await mixedLabels(page);

          expect(squeezed, `squeezed cells on ${name}`).toEqual([]);
          expect(labels, `card labels not in the text font on ${name}`).toEqual([]);
        });
      }
    }
  });
}
