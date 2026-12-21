// The owner's flows of docs/portal.md, section 7, through the pages as a person uses them.
import { expect, type Page, test } from '@playwright/test';
import { host, open } from './support';

/** The banner that a change shows after its redirect. */
const banner = (page: Page) => page.locator('main .banner').first();

// The flows change the demo data, so they run one after another.
test.describe.configure({ mode: 'serial' });

test('add a project, then remove it with its name typed', async ({ page }) => {
  await open(page, `/${host}/projects/new`);
  await page.getByLabel('Name').fill('scratchpad');
  await page.getByLabel('Kind').selectOption('firmware');
  await page.getByRole('button', { name: /create|add/i }).click();
  await expect(banner(page)).toContainText('Copy the key now.');
  await expect(page.locator('main')).toContainText('The project scratchpad was added. Its scope has a key.');

  await open(page, `/${host}/projects/scratchpad`);
  await page.getByLabel('Project name').fill('wrong');
  await page.getByRole('button', { name: 'Remove…' }).click();
  await expect(banner(page)).toContainText('The typed name does not match.');
  await page.getByLabel('Project name').fill('scratchpad');
  await page.getByRole('button', { name: 'Remove…' }).click();
  await expect(banner(page)).toContainText('The project was removed.');
});

test('add a scope, see the rule of web and data, then remove it with its name typed', async ({ page }) => {
  await open(page, '/scopes');
  await page.getByLabel('Name', { exact: true }).fill('pair');
  await page.getByLabel('local/controller').check();
  await page.getByLabel('local/mainboard').check();
  await page.getByLabel(/Fetch web pages/).check();
  await page.getByRole('button', { name: 'Add scope' }).click();
  await expect(banner(page)).toContainText('The scope was not added.');
  await expect(banner(page)).toContainText('project local/mainboard holds your data');

  await page.getByLabel(/Fetch web pages/).uncheck();
  await page.getByRole('button', { name: 'Add scope' }).click();
  await expect(banner(page)).toContainText('Copy the key now.');

  await open(page, '/scopes/pair');
  await page.getByLabel('Name of the scope, to remove it').fill('pair');
  await page.getByRole('button', { name: 'Remove…' }).click();
  await expect(banner(page)).toContainText('The scope was removed.');
});

test('add a host with its token file, change its address, then remove it with its name typed', async ({ page }) => {
  await open(page, '/hosts');
  await page.getByLabel('Name', { exact: true }).fill('lab4');
  await page.getByLabel('Address', { exact: true }).fill('http://127.0.0.1:9');
  await page.getByLabel('Token file', { exact: true }).fill('missing');
  await page.getByRole('button', { name: 'Add host' }).click();
  await expect(banner(page)).toContainText('The host was not added.');
  await expect(banner(page)).toContainText('token file missing: there is no such file');
  // The form keeps what the owner typed. It names a file on the hub, never a token.
  await expect(page.getByLabel('Name', { exact: true })).toHaveValue('lab4');
  await page.getByLabel('Token file', { exact: true }).fill('lab4');
  await page.getByRole('button', { name: 'Add host' }).click();
  await expect(banner(page)).toContainText('The host was added.');
  await expect(page.getByLabel('Token file of lab4')).toHaveValue('');

  // A new address gets the host's token, so the owner names the token file again.
  await page.getByLabel('Address of lab4').fill('http://127.0.0.1:7');
  await page.getByRole('button', { name: 'Save lab4' }).click();
  await expect(banner(page)).toContainText('a new address needs the token file too');
  await page.getByLabel('Token file of lab4').fill('lab4');
  await page.getByRole('button', { name: 'Save lab4' }).click();
  await expect(banner(page)).toContainText('The host was changed.');
  await expect(page.getByLabel('Address of lab4')).toHaveValue('http://127.0.0.1:7');

  await page.getByLabel('Host name of lab4').fill('lab4');
  await page.getByRole('button', { name: 'Remove lab4…' }).click();
  await expect(banner(page)).toContainText('The host was removed.');
  await expect(page.getByLabel('Address of lab4')).toHaveCount(0);
});

test('change a project, and see why a change waits for its sessions', async ({ page }) => {
  await open(page, `/${host}/projects/controller`);
  await page.getByLabel('Protected branches').fill('release');
  await page.getByRole('button', { name: 'Save' }).click();
  await expect(banner(page)).toContainText('The project was changed.');
  await expect(page.getByLabel('Protected branches')).toHaveValue('release');

  // The project has a live session, so its base branch cannot change.
  await page.getByLabel('Base branch').fill('trunk');
  await page.getByRole('button', { name: 'Save' }).click();
  await expect(banner(page)).toContainText('The project was not changed.');
  await expect(banner(page)).toContainText('live or parked');
  await expect(page.getByLabel('Base branch')).toHaveValue('trunk');
});

test('break a claim', async ({ page }) => {
  await open(page, `/${host}/units?project=mainboard`);
  await expect(page.getByText('Held')).toBeVisible();
  await page.getByRole('button', { name: 'Break claim' }).click();
  await expect(banner(page)).toContainText('The claim was broken.');
});

test('drain the host, then resume', async ({ page }) => {
  await open(page, `/${host}/projects`);
  await page.getByRole('link', { name: 'Drain host…' }).click();
  await page.getByLabel('Host name').fill(host);
  await page.getByRole('button', { name: 'Drain host' }).click();
  await expect(banner(page)).toContainText('The host drains.');
  await expect(async () => {
    await page.reload();
    await expect(page.getByText('Safe to reset.')).toBeVisible();
  }).toPass({ timeout: 60_000 });
  await page.getByRole('button', { name: 'Resume' }).click();
  await expect(banner(page)).toContainText('The host takes new sessions again.');
});
