// The design map of design/screens.json, and the pictures of design-match.spec.ts (design/README.md).
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { delimiter, join } from 'node:path';
import type { Browser, Locator, Page } from '@playwright/test';

/** What a board shows, found in the page by role and name (and level, for a heading), or by text. */
export interface DesignElement {
  role?: string;
  /** The exact accessible name, or a regular expression written as "/source/flags". */
  name?: string;
  level?: number;
  /** Visible text, exact or "/source/flags". */
  text?: string;
  /** Set when the page does not match the board yet: how it differs. */
  drift?: string;
}

export interface DesignScreen {
  id: string;
  route: string;
  /** Board titles by state: desktop, dark, phone, and the screen's own states. */
  boards: Record<string, string>;
  elements?: DesignElement[];
}

export type Theme = 'light' | 'dark';

const DESIGN_DIR = join(import.meta.dirname, '..', '..', '..', 'design');

/** The screens of design/screens.json. */
export function designScreens(): DesignScreen[] {
  return (JSON.parse(readFileSync(join(DESIGN_DIR, 'screens.json'), 'utf8')) as { screens: DesignScreen[] }).screens;
}

/** A name or text: "/source/flags" is a regular expression, any other string is exact. */
export function matcher(value: string): string | RegExp {
  const match = /^\/(.+)\/([a-z]*)$/.exec(value);
  return match ? new RegExp(match[1] ?? '', match[2]) : value;
}

/** The element in the page. */
export function locate(page: Page, element: DesignElement): Locator {
  if (element.text !== undefined) {
    const text = matcher(element.text);
    return page.getByText(text, { exact: typeof text === 'string' });
  }
  const name = matcher(element.name ?? '');
  return page.getByRole(element.role as Parameters<Page['getByRole']>[0], {
    name,
    exact: typeof name === 'string',
    ...(element.level === undefined ? {} : { level: element.level }),
  });
}

export function describeElement(element: DesignElement): string {
  return element.text === undefined ? `${element.role} "${element.name}"` : `text "${element.text}"`;
}

/** The board of a theme of a screen: its dark board, or its desktop board. */
export function boardFor(screen: DesignScreen, theme: Theme): string | undefined {
  return theme === 'dark' ? screen.boards.dark : screen.boards.desktop;
}

/** The file name of a board's picture, by the rule of design/README.md. */
export function pictureName(title: string): string {
  return `${title.toLowerCase().replace(/[:,]/g, '').replaceAll(' ', '-')}.png`;
}

/*
 * Pictures of each screen, off unless one of these is set:
 *
 * - DESIGN_COMPARE_DIR: one picture per screen and theme, the page next to its board. CI sets it on pull requests
 *   and uploads the folder as the design-compare artifact.
 * - DESIGN_SHOTS_DIR: the bare screenshot, <screen id>.<theme>.png. make design-review reads these.
 *
 * DESIGN_THEMES lists the themes to take: light (the default), dark, or light,dark. The portal follows the system
 * setting (prefers-color-scheme) and has no theme switch of its own, so the spec sets the colour scheme of the page.
 * DESIGN_BOARD_DIRS adds folders to look for board pictures in, besides design/boards.
 */
const COMPARE_DIR = process.env.DESIGN_COMPARE_DIR ?? '';
const SHOTS_DIR = process.env.DESIGN_SHOTS_DIR ?? '';
const THEMES = (process.env.DESIGN_THEMES ?? 'light')
  .split(',')
  .map((t) => t.trim())
  .filter((t): t is Theme => t === 'light' || t === 'dark');
const BOARD_DIRS = [
  join(DESIGN_DIR, 'boards'),
  ...(process.env.DESIGN_BOARD_DIRS ?? '').split(delimiter).filter((d) => d !== ''),
];

/** The themes that the pictures are taken in. */
export const pictureThemes: Theme[] = COMPARE_DIR === '' && SHOTS_DIR === '' ? [] : THEMES;

function boardPicture(title: string | undefined): string | undefined {
  if (title === undefined) return undefined;
  return BOARD_DIRS.map((dir) => join(dir, pictureName(title))).find((path) => existsSync(path));
}

async function sideBySide(browser: Browser, shot: Buffer, screen: DesignScreen, theme: Theme): Promise<void> {
  mkdirSync(COMPARE_DIR, { recursive: true });
  const png = (data: Buffer) => `data:image/png;base64,${data.toString('base64')}`;
  const title = boardFor(screen, theme);
  const path = boardPicture(title);
  const board =
    path === undefined
      ? `<p style="width:720px">No picture of board ${title ?? '(none)'}.</p>`
      : `<img style="width:720px" src="${png(readFileSync(path))}">`;
  const sheet = await browser.newPage({ viewport: { width: 1500, height: 900 } });
  await sheet.setContent(
    '<body style="margin:0;padding:12px;display:flex;gap:24px;align-items:flex-start;font:13px system-ui;background:#eee">' +
      `<figure style="margin:0"><figcaption>Page: ${screen.route} (${theme})</figcaption>` +
      `<img style="width:720px" src="${png(shot)}"></figure>` +
      `<figure style="margin:0"><figcaption>Board: ${title ?? '(none)'}</figcaption>${board}</figure></body>`,
  );
  const file = theme === 'light' ? `${screen.id}.png` : `${screen.id}.${theme}.png`;
  await sheet.screenshot({ path: join(COMPARE_DIR, file), fullPage: true });
  await sheet.close();
}

/** Takes the page as it is now in each theme of the pictures, then puts the page back to light. */
export async function takePictures(browser: Browser, page: Page, screen: DesignScreen): Promise<void> {
  for (const theme of pictureThemes) {
    await page.emulateMedia({ colorScheme: theme });
    const shot = await page.screenshot({ fullPage: true, animations: 'disabled' });
    if (SHOTS_DIR !== '') {
      mkdirSync(SHOTS_DIR, { recursive: true });
      writeFileSync(join(SHOTS_DIR, `${screen.id}.${theme}.png`), shot);
    }
    if (COMPARE_DIR !== '') await sideBySide(browser, shot, screen, theme);
  }
  await page.emulateMedia({ colorScheme: 'light' });
}
