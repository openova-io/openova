// ACC-201 spike: render one screen frame of a recording as a PNG, headless, with the
// guacamole-common-js build the console player vendors. Records seconds per frame and the
// peak proportional memory (PSS) of the whole browser process tree.
// Usage: node frame.mjs <playwright-core dir> <guacamole all.min.js> <rec dir> <out dir> <name:offsetSeconds,...>...
import { readFileSync, readdirSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';

const [pwDir, guacJs, recDir, outDir, ...specs] = process.argv.slice(2);
const { chromium } = await import(join(pwDir, 'index.mjs'));

function children(pid) {
  const out = [];
  for (const d of readdirSync('/proc')) {
    if (!/^\d+$/.test(d)) continue;
    try {
      const st = readFileSync(`/proc/${d}/stat`, 'utf8');
      const ppid = Number(st.slice(st.lastIndexOf(')') + 2).split(' ')[1]);
      if (ppid === pid) out.push(Number(d));
    } catch { /* gone */ }
  }
  return out;
}
function tree(pid) {
  const all = [pid];
  for (let i = 0; i < all.length; i++) all.push(...children(all[i]));
  return all;
}
function kb(pid, file, key) {
  try {
    const m = readFileSync(`/proc/${pid}/${file}`, 'utf8').match(new RegExp(`^${key}:\\s+(\\d+)`, 'm'));
    return m ? Number(m[1]) : 0;
  } catch { return 0; }
}

const server = await chromium.launchServer({ headless: true });
const root = server.process().pid;
let peakPss = 0, peakRss = 0;
const sample = () => {
  let pss = 0, rss = 0;
  for (const p of tree(root)) { pss += kb(p, 'smaps_rollup', 'Pss'); rss += kb(p, 'status', 'VmRSS'); }
  peakPss = Math.max(peakPss, pss); peakRss = Math.max(peakRss, rss);
};
const timer = setInterval(sample, 50);
const browser = await chromium.connect(server.wsEndpoint());
const results = [];
try {
  for (const spec of specs) {
    const [name, offs] = spec.split(':');
    const page = await browser.newPage();
    await page.route('http://acc201.invalid/**', (route) => {
      const f = route.request().url().split('/').pop();
      if (f === 'index.html') {
        return route.fulfill({ status: 200, contentType: 'text/html',
          body: '<html><body><script src="all.min.js"></script></body></html>' });
      }
      route.fulfill({ status: 200, contentType: f.endsWith('.js') ? 'text/javascript' : 'application/octet-stream',
        body: f.endsWith('.js') ? readFileSync(guacJs) : readFileSync(join(recDir, f)) });
    });
    await page.goto('http://acc201.invalid/index.html');
    peakPss = 0; peakRss = 0;
    const load = await page.evaluate(async (n) => {
      const t0 = performance.now();
      const blob = await (await fetch('http://acc201.invalid/' + n)).blob();
      const rec = new Guacamole.SessionRecording(blob);
      await new Promise((res) => { rec.onload = res; rec.onerror = res; });
      window.__rec = rec;
      return { seconds: (performance.now() - t0) / 1000, duration: rec.getDuration(), bytes: blob.size };
    }, name);
    sample();
    const frames = [];
    for (const o of offs.split(',')) {
      const ms = o === 'end' ? Math.max(0, load.duration - 1) : Number(o) * 1000;
      const t0 = Date.now();
      const r = await page.evaluate(async (pos) => {
        const rec = window.__rec;
        const t = performance.now();
        await new Promise((res) => rec.seek(pos, res));
        const d = rec.getDisplay();
        await new Promise((res) => d.flush(res));
        const png = d.flatten().toDataURL('image/png');
        return { seconds: (performance.now() - t) / 1000, png, w: d.getWidth(), h: d.getHeight() };
      }, ms);
      sample();
      const file = join(outDir, `${name}-at-${Math.round(ms / 1000)}s.png`);
      writeFileSync(file, Buffer.from(r.png.split(',')[1], 'base64'));
      frames.push({ offsetMs: ms, seconds: r.seconds, wallSeconds: (Date.now() - t0) / 1000, size: `${r.w}x${r.h}`, file });
    }
    results.push({ name, load, frames, peakPssMiB: peakPss / 1024, peakRssSumMiB: peakRss / 1024 });
    await page.close();
  }
} finally {
  clearInterval(timer);
  await browser.close();
  await server.close();
}
console.log(JSON.stringify(results, null, 1));
