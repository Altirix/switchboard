// Playwright config of the portal's browser checks (docs/developer-guide.md, section 11).
// The web server is ci/cmd/portaldemo: a gateway and its portal with demo data.
import { defineConfig } from '@playwright/test';

// E2E_PORT moves the demo portal, so make design-review can run while another check holds the default port.
const port = Number(process.env.E2E_PORT ?? 8413);
// The pictures of make design-review need the same pages on each run: portaldemo -fixed (design/README.md).
const fixed = process.env.DESIGN_SHOTS_DIR ? ' -fixed' : '';

export default defineConfig({
  testDir: 'tests',
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: 0,
  reporter: process.env.CI ? [['github'], ['html', { open: 'never' }]] : 'list',
  use: {
    baseURL: `http://127.0.0.1:${port}`,
    // The demo portal trusts 127.0.0.1 as its edge: the browser sends the signed-in user itself.
    extraHTTPHeaders: { 'X-Forwarded-User': 'owner' },
    launchOptions: process.env.CHROMIUM_PATH ? { executablePath: process.env.CHROMIUM_PATH } : {},
    trace: 'retain-on-failure',
  },
  // The flows change the demo data (a drain ends every session), so they run after the page and design checks.
  projects: [
    { name: 'pages', testMatch: 'pages.spec.ts' },
    { name: 'fonts', testMatch: 'fonts.spec.ts' },
    { name: 'design', testMatch: 'design-match.spec.ts' },
    { name: 'layout', testMatch: 'layout.spec.ts' },
    { name: 'display', testMatch: 'display.spec.ts' },
    { name: 'live', testMatch: 'live.spec.ts' },
    { name: 'flows', testMatch: 'flows.spec.ts', dependencies: ['pages', 'fonts', 'design', 'layout', 'display', 'live'] },
  ],
  webServer: {
    command: `go run ./ci/cmd/portaldemo -listen 127.0.0.1:${port}${fixed}`,
    cwd: '../..',
    url: `http://127.0.0.1:${port}/`,
    timeout: 180_000,
    reuseExistingServer: !process.env.CI,
  },
});
