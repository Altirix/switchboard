// The portal screenshots of screenshots.json, taken from the demo portal. Run: make screenshots.
// Not a check: screenshots.config.ts runs this file alone, so make e2e never writes the pictures.
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { expect, test } from '@playwright/test';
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
}

interface Settings {
  out: string;
  viewport: Size;
  shots: Shot[];
}

const settings = JSON.parse(readFileSync(join(import.meta.dirname, '..', 'screenshots.json'), 'utf8')) as Settings;

for (const shot of settings.shots) {
  test(shot.name, async ({ page }) => {
    await page.setViewportSize(shot.viewport ?? settings.viewport);
    await page.emulateMedia({ colorScheme: shot.colorScheme ?? 'light' });
    await open(page, shot.path);
    if (shot.follow !== undefined) {
      await page.locator(shot.follow).first().click();
      await expect(page.locator('h1')).toBeVisible();
    }
    await page.screenshot({ path: join(import.meta.dirname, '..', settings.out, `${shot.name}.png`), fullPage: true });
  });
}
