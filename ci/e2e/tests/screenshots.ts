// The portal screenshots of screenshots.json, taken from the demo portal. Run: make screenshots.
// Not a check: screenshots.config.ts runs this file alone, so make e2e never writes the pictures.
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { devices, expect, test } from '@playwright/test';
import { open } from './support';

interface Size {
  width: number;
  height: number;
}

interface Shot {
  name: string;
  path: string;
  follow?: string;
  colorScheme?: 'light' | 'dark';
  viewport?: Size;
  device?: string;
}

interface Settings {
  out: string;
  viewport: Size;
  scale: number;
  shots: Shot[];
}

const settings = JSON.parse(readFileSync(join(import.meta.dirname, '..', 'screenshots.json'), 'utf8')) as Settings;

// The device's size, scale, touch and user agent. Its browser is dropped: only Chromium is installed.
function context(shot: Shot) {
  if (shot.device === undefined) {
    return { viewport: shot.viewport ?? settings.viewport, deviceScaleFactor: settings.scale };
  }
  const device = devices[shot.device];
  if (device === undefined) {
    throw new Error(`screenshots.json: ${shot.name}: no Playwright device "${shot.device}"`);
  }
  const { defaultBrowserType: _, ...options } = device;
  return options;
}

for (const shot of settings.shots) {
  test.describe(shot.name, () => {
    test.use({ ...context(shot), colorScheme: shot.colorScheme ?? 'light' });
    test('screenshot', async ({ page }) => {
      await open(page, shot.path);
      if (shot.follow !== undefined) {
        await page.locator(shot.follow).first().click();
        await expect(page.locator('h1')).toBeVisible();
      }
      // A phone shows one screen: a full-page phone shot is too tall to read.
      const file = join(import.meta.dirname, '..', settings.out, `${shot.name}.png`);
      await page.screenshot({ path: file, fullPage: shot.device === undefined });
    });
  });
}
