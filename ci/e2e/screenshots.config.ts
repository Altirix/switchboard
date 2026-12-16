// Playwright config of make screenshots: the shots of screenshots.json on the demo portal of playwright.config.ts.
import { defineConfig } from '@playwright/test';
import base from './playwright.config';

export default defineConfig({
  ...base,
  reporter: 'list',
  projects: [{ name: 'screenshots', testMatch: 'screenshots.ts' }],
});
