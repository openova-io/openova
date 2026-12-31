// #5634 (UAT row 92) — unit tests for the funnel's plain TypeScript modules,
// and (CTL-710) the pages that follow the state stream of an Organization,
// mounted in jsdom with the Svelte plugin. The console's pages are imported
// from core/console: its svelte is this tree's (dedupe), and its .ts modules
// lose their types without its tsconfig, whose base (astro's) only an
// installed core/console could resolve; the same for the sign-out of
// core/admin. The page surfaces stay covered by
// the Playwright suite in `playwright/` as well.
import { svelte } from '@sveltejs/vite-plugin-svelte';
import { transformWithOxc } from 'vite';
import { defineConfig } from 'vitest/config';

const consoleTs = /\/core\/(console|admin)\/src\/.+\.ts$/;

export default defineConfig({
  plugins: [svelte(), { name: 'console-ts', transform: (code, id) => (consoleTs.test(id) ? transformWithOxc(code, id, { tsconfig: false }) : null) }],
  oxc: { exclude: [consoleTs] },
  resolve: { conditions: ['browser'], dedupe: ['svelte'] },
  test: {
    environment: 'jsdom',
    include: ['src/**/*.test.ts'],
  },
});
