// The sheet page of make design-review (ci/designreview, design/README.md). The Go code compares the pictures and
// numbers the changed areas. This page only draws: it reads a job file of laid-out sheets, lays out each in Chromium,
// draws the numbered outlines over the pictures, and saves a screenshot to the sheet's out path.
//
//   node --experimental-strip-types sheet.ts <job.json>
//
// The text uses only the font files of the job (Inter, and JetBrains Mono for commits and paths), never a font of the
// system: the page fails when a font does not load.
import { readFileSync } from 'node:fs';
import { chromium, type Page } from '@playwright/test';

interface Outline {
  n: number;
  x: number;
  y: number;
  w: number;
  h: number;
}

interface Panel {
  label: string;
  image?: string;
  missing?: string;
  outlines: Outline[];
}

interface Row {
  title?: string;
  changed?: string;
  panels: Panel[];
}

interface Sheet {
  title?: string;
  out: string;
  rows: Row[];
}

interface Job {
  look: { panelWidth: number; scale: number; highlight: string };
  fonts: { sans: string; mono: string };
  sheets: Sheet[];
}

const esc = (text: string) =>
  text.replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c] ?? c);

/** Text with its commits and paths set in the mono font. */
const words = (text: string) =>
  esc(text).replace(/(\b[0-9a-f]{7,40}\b|[^\s()]*\/[^\s()]*)/g, '<code>$1</code>');

const dataURL = (path: string, type: string) => `data:${type};base64,${readFileSync(path).toString('base64')}`;

function html(job: Job, sheet: Sheet): string {
  const { panelWidth, highlight } = job.look;
  const rows = sheet.rows.map((row, r) => {
    const panels = row.panels.map((panel, p) => {
      const body =
        panel.image === undefined
          ? `<div class="missing" style="width:${panelWidth}px">${words(panel.missing ?? '')}</div>`
          : `<div class="shot"><img data-row="${r}" data-panel="${p}" style="width:${panelWidth}px" src="${dataURL(panel.image, 'image/png')}"><canvas></canvas></div>`;
      return `<figure><figcaption>${words(panel.label)}</figcaption>${body}</figure>`;
    });
    const title = row.title === undefined ? '' : `<h2>${esc(row.title)}</h2>`;
    const changed = row.changed === undefined ? '' : `<p class="changed">${words(row.changed)}</p>`;
    return `<section>${title}${changed}<div class="panels">${panels.join('')}</div></section>`;
  });
  const title = sheet.title === undefined ? '' : `<h1>${words(sheet.title)}</h1>`;
  return `<!doctype html><meta charset="utf-8"><style>
    @font-face { font-family: "Sheet Sans"; src: url(${dataURL(job.fonts.sans, 'font/woff2')}) format("woff2"); font-weight: 100 900; }
    @font-face { font-family: "Sheet Mono"; src: url(${dataURL(job.fonts.mono, 'font/woff2')}) format("woff2"); font-weight: 100 900; }
    body { margin: 0; padding: 16px 20px; background: #f1f0ec; font: 14px "Sheet Sans"; color: #222; width: max-content; }
    code { font-family: "Sheet Mono"; font-size: 0.92em; }
    h1 { font-size: 20px; margin: 0 0 4px; }
    h2 { font-size: 16px; margin: 18px 0 2px; }
    .legend { margin: 0 0 8px; color: #555; }
    .legend i { display: inline-block; width: 14px; height: 10px; border: 2px solid ${highlight}; vertical-align: -1px; }
    .changed { margin: 2px 0 8px; max-width: ${panelWidth * 3}px; }
    .panels { display: flex; gap: 24px; align-items: flex-start; }
    figure { margin: 0; }
    figcaption { display: inline-block; margin-bottom: 6px; padding: 3px 10px; border-radius: 999px; background: #26252b; color: #fff; font-weight: 600; }
    figcaption code { font-weight: 500; }
    .shot { position: relative; width: max-content; line-height: 0; box-shadow: 0 0 0 1px #d8d6d0; }
    .shot canvas { position: absolute; inset: 0; width: 100%; height: 100%; }
    .missing { height: 160px; display: grid; place-items: center; border: 2px dashed #bbb; color: #777; text-align: center; }
  </style><body>${title}<p class="legend"><i></i> Outlined areas differ from the panel they are compared with.</p>${rows.join('')}`;
}

/** Draws the outlines of each picture on the canvas over it. It runs in the page. */
function drawOutlines(args: { rows: Row[]; highlight: string }): void {
  args.rows.forEach((row, r) =>
    row.panels.forEach((panel, p) => {
      const img = document.querySelector<HTMLImageElement>(`img[data-row="${r}"][data-panel="${p}"]`);
      const canvas = img?.nextElementSibling;
      if (img === null || !(canvas instanceof HTMLCanvasElement)) return;
      const scale = img.clientWidth / img.naturalWidth;
      canvas.width = img.clientWidth;
      canvas.height = img.clientHeight;
      const ctx = canvas.getContext('2d');
      if (ctx === null) return;
      const pad = 3;
      for (const o of panel.outlines) {
        const [x, y, w, h] = [o.x * scale - pad, o.y * scale - pad, o.w * scale + 2 * pad, o.h * scale + 2 * pad];
        ctx.fillStyle = `${args.highlight}22`;
        ctx.fillRect(x, y, w, h);
        ctx.strokeStyle = args.highlight;
        ctx.lineWidth = 3;
        ctx.strokeRect(x, y, w, h);
        // The number sits above the box, or inside it at the top edge of the picture.
        ctx.font = 'bold 12px "Sheet Sans"';
        const label = String(o.n);
        const tw = ctx.measureText(label).width + 6;
        const ty = y < 16 ? y : y - 16;
        ctx.fillStyle = args.highlight;
        ctx.fillRect(x - 1.5, ty, tw, 16);
        ctx.fillStyle = '#fff';
        ctx.fillText(label, x + 1.5, ty + 12);
      }
    }),
  );
}

async function render(page: Page, job: Job, sheet: Sheet): Promise<void> {
  await page.setContent(html(job, sheet), { waitUntil: 'load' });
  const loaded = await page.evaluate(async () => {
    const faces = ['14px "Sheet Sans"', '14px "Sheet Mono"'];
    // A face loads when the page uses it, so load both: a sheet can have no commit or path.
    await Promise.all(faces.map((f) => document.fonts.load(f)));
    return faces.every((f) => document.fonts.check(f));
  });
  if (!loaded) throw new Error(`${sheet.out}: a font of the sheet did not load`);
  await page.evaluate(drawOutlines, { rows: sheet.rows, highlight: job.look.highlight });
  await page.screenshot({ path: sheet.out, fullPage: true });
}

const file = process.argv[2];
if (file === undefined) throw new Error('usage: node --experimental-strip-types sheet.ts <job.json>');
const job = JSON.parse(readFileSync(file, 'utf8')) as Job;
const browser = await chromium.launch(process.env.CHROMIUM_PATH ? { executablePath: process.env.CHROMIUM_PATH } : {});
try {
  const page = await browser.newPage({ viewport: { width: 1200, height: 800 }, deviceScaleFactor: job.look.scale });
  for (const sheet of job.sheets) await render(page, job, sheet);
} finally {
  await browser.close();
}
