import { configure } from '@testing-library/react'

/**
 * Vitest setup — polyfills + global stubs for jsdom.
 *
 * Issue #669 — FlowCanvasOrganic uses `ResizeObserver` to track its
 * canvas-host pixel size so the SVG viewBox can render at 1:1. jsdom
 * doesn't ship `ResizeObserver`; a minimal stub is enough for the
 * existing tests, which never assert against the canvas dimensions
 * directly (the FlowCanvas test suite asserts node positions / DOM
 * structure, not measured rects).
 */

if (typeof globalThis.ResizeObserver === 'undefined') {
  class StubResizeObserver {
    // eslint-disable-next-line @typescript-eslint/no-unused-vars
    constructor(_cb: ResizeObserverCallback) {}
    observe(): void {}
    unobserve(): void {}
    disconnect(): void {}
  }
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  ;(globalThis as any).ResizeObserver = StubResizeObserver
}

/**
 * EPIC-4 X2 (#1099): xterm.js's renderer reads `window.matchMedia` to
 * watch device-pixel-ratio changes. jsdom doesn't implement
 * matchMedia; a no-op stub is enough for the LogViewer / ExecPanel
 * tests which assert against the wrapper widget's data-testids, not
 * the terminal canvas.
 */
if (typeof globalThis.window !== 'undefined' && !globalThis.window.matchMedia) {
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  ;(globalThis.window as any).matchMedia = (_query: string) => ({
    matches: false,
    media: _query,
    onchange: null,
    addListener: () => undefined,
    removeListener: () => undefined,
    addEventListener: () => undefined,
    removeEventListener: () => undefined,
    dispatchEvent: () => false,
  })
}

/**
 * The suite's standard wait for @testing-library's findBy* and waitFor: 4000 ms.
 *
 * The library's own default is 1000 ms. It is a time budget, not a
 * condition: the query passes the moment the element is there and fails only
 * when the budget runs out first. The first test of a file pays the cold
 * start of a page in a fresh worker inside that budget (the router's first
 * load, the first render of the whole shell, then the mocked fetch round
 * trips): the first test of AppsPage.handover.test.tsx took 820 ms at the
 * median and 1.07 s at the 90th percentile of 47 CI runs, and failed at 1.5
 * to 2.1 s on a loaded runner with nothing wrong. 4000 ms is the wait the
 * suite already writes out most often, and it stays under vitest's 5000 ms
 * test timeout, so a test that really fails still reports the DOM it searched
 * rather than a bare timeout.
 */
configure({ asyncUtilTimeout: 4000 })
