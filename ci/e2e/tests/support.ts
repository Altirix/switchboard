// Shared checks of the portal specs.
import AxeBuilder from '@axe-core/playwright';
import { expect, type Page } from '@playwright/test';
import { FileSystemConfigLoader, HtmlValidate } from 'html-validate';

// The rules of .htmlvalidate.json, read once.
const validator = new HtmlValidate(new FileSystemConfigLoader());

/** The host of the demo portal in its paths. */
export const host = 'local';

/** Each page of the demo portal, by name and path. A new page gets a line here. */
export const pages: [string, string][] = [
  ['Overview', '/'],
  ['Hosts', '/hosts'],
  ['Peer sessions, through the hub', '/lab2/sessions'],
  ['Endpoints', '/endpoints'],
  ['Sessions on all hosts', '/sessions'],
  ['Scopes', '/scopes'],
  ['Scope', '/scopes/controller'],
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

/** The pages that open from the first link of a list: name, list path and link. */
export const linkedPages: [string, string, string][] = [
  ['Session', `/${host}/sessions`, 'table a[href*="/sessions/"]'],
  ['Session display', `/${host}/views/screen`, 'table a[href*="/views/screen/"]'],
  ['Sample', `/${host}/samples`, 'table a[href*="/samples/"]'],
];

/** The pages that answer a form: name, the page of the form, and the steps that send it. */
export const formPages: [string, string, (page: Page) => Promise<void>][] = [
  [
    'Scope key',
    '/scopes/mainboard',
    async (page) => {
      await page.getByLabel('Name of the scope, for a new key').fill('mainboard');
      await page.getByRole('button', { name: 'New key…' }).click();
      await expect(page.locator('h1')).toHaveText('Key of scope mainboard');
    },
  ],
];

/** axe with the WCAG 2.2 AA rules finds nothing on the page. */
export async function expectAccessible(page: Page, name: string): Promise<void> {
  const results = await new AxeBuilder({ page })
    .withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa'])
    .analyze();
  const found = results.violations.map((v) => `${v.id}: ${v.help} (${v.nodes.length})`);
  expect(found, `axe on ${name}`).toEqual([]);
}

/** The HTML of the page, as the server sends it, breaks no rule of .htmlvalidate.json. A page that answers a form
 * gives its HTML, since a second request would not show it. */
export async function expectValidHTML(page: Page, name: string, html?: string): Promise<void> {
  const source = html ?? (await (await page.request.get(page.url())).text());
  const report = await validator.validateString(source, '.htmlvalidate.json');
  const found = report.results.flatMap((r) => r.messages.map((m) => `${m.line}:${m.column} ${m.ruleId}: ${m.message}`));
  expect(found, `HTML of ${name}`).toEqual([]);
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

/** Clicks the first link that matches and waits for the page it opens, not only for a heading: the list page has one too. */
export async function follow(page: Page, link: string): Promise<void> {
  const from = page.url();
  await page.locator(link).first().click();
  await page.waitForURL((url) => url.toString() !== from);
  await page.waitForLoadState('load');
  await expect(page.locator('h1')).toBeVisible();
}
