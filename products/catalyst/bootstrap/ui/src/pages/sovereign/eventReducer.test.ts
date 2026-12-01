/**
 * eventReducer.test.ts — vitest coverage for the pure event-folding
 * reducer that drives the Sovereign Admin shell.
 *
 * Coverage:
 *   • initial state seeds every supplied Application id at `pending`.
 *   • `tofu-*` phases drive the infrastructure banner state machine.
 *   • `flux-bootstrap` drives the Cluster-bootstrap banner.
 *   • Per-component `install` / `component` events with explicit
 *     `state:` flip the matching Application's status; siblings stay
 *     `pending`.
 *   • Bare-id (no `bp-` prefix) component fields are normalised.
 *   • GROUNDING — markAllReady() does NOT promote pending Applications
 *     to installed when no componentStates map is supplied (the
 *     historical bug). It instead flips `phase1WatchSkipped=true` so
 *     the AdminPage banner renders. When componentStates IS supplied,
 *     every card seeds from it. Failed cards never get demoted.
 *   • A `phase: "component"` warn event WITHOUT a `component:` field
 *     flips `phase1WatchSkipped=true` (this is the helmwatch-skipped
 *     signal the catalyst-api emits when no kubeconfig is available).
 *   • seedComponentStates() seeds cards from a Result.componentStates
 *     map even without going through markAllReady.
 *   • computeOverallStatus aggregates correctly across the mix.
 */

import { describe, it, expect } from 'vitest'
import {
  applyEvent,
  buildInitialState,
  computeOverallStatus,
  INFRA_BUCKET,
  markAllReady,
  markFailedTerminal,
  normaliseComponentId,
  reduceEvents,
  seedComponentStates,
  type DeploymentEvent,
} from './eventReducer'

const APPS = ['bp-cilium', 'bp-cert-manager', 'bp-flux', 'bp-crossplane'] as const

describe('eventReducer — buildInitialState', () => {
  it('seeds every Application id at pending', () => {
    const s = buildInitialState(APPS)
    for (const id of APPS) {
      expect(s.apps[id]?.status).toBe('pending')
    }
    expect(s.infra.status).toBe('pending')
    expect(s.clusterBootstrap.status).toBe('pending')
  })

  it('normalises bare ids to bp- prefix', () => {
    const s = buildInitialState(['cilium'])
    expect(s.apps['bp-cilium']).toBeTruthy()
  })
})

describe('eventReducer — tofu phases drive infrastructure banner', () => {
  it('tofu-init flips banner to running', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'tofu-init', message: 'init' })
    expect(s.infra.status).toBe('running')
  })
  it('tofu-output flips banner to done', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'tofu-init' })
    applyEvent(s, { phase: 'tofu-output' })
    expect(s.infra.status).toBe('done')
  })
  it('error level flips banner to failed', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'tofu-apply', level: 'error', message: 'apply failed' })
    expect(s.infra.status).toBe('failed')
  })
  it('records the resource type of every tofu resource address, whatever the cloud', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'tofu', message: 'examplecloud_network.foo: Creation complete after 2s [id=1]' })
    applyEvent(s, { phase: 'tofu', message: 'module.region_a.othercloud_load_balancer.api[0]: Creating...' })
    applyEvent(s, { phase: 'tofu', message: 'data.examplecloud_image.base: Reading...' })
    applyEvent(s, { phase: 'tofu', message: 'Apply complete! Resources: 2 added, 0 changed, 0 destroyed.' })
    expect([...s.infra.seenResources].sort()).toEqual(['examplecloud_network', 'othercloud_load_balancer'])
    // Every tofu event lands in the infrastructure bucket, whose key names no cloud.
    expect(Object.keys(s.eventsByTarget)).toEqual(['__infra__'])
    expect(s.eventsByTarget[INFRA_BUCKET()]).toHaveLength(4)
  })
})

describe('eventReducer — flux-bootstrap drives Cluster-bootstrap banner', () => {
  it('first flux-bootstrap event flips banner to running', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'flux-bootstrap', message: 'cloud-init bootstrap' })
    expect(s.clusterBootstrap.status).toBe('running')
    // infrastructure converged to done because bootstrap can only fire after.
    expect(s.infra.status).toBe('done')
  })
})

describe('eventReducer — per-component install events', () => {
  it('explicit state: installed flips the Application card', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'install', component: 'bp-cilium', state: 'installed', message: 'ready' })
    expect(s.apps['bp-cilium']?.status).toBe('installed')
  })
  it('bare id is normalised', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'install', component: 'cilium', state: 'installing' })
    expect(s.apps['bp-cilium']?.status).toBe('installing')
  })
  it('error level without explicit state flips to failed', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'install', component: 'bp-flux', level: 'error', message: 'helm failed' })
    expect(s.apps['bp-flux']?.status).toBe('failed')
  })
  it('captures namespace + helmRelease + chartVersion when emitted', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, {
      phase: 'install',
      component: 'bp-cilium',
      state: 'installing',
      namespace: 'kube-system',
      helmRelease: 'cilium',
      chartVersion: '1.17.6',
    })
    expect(s.apps['bp-cilium']?.namespace).toBe('kube-system')
    expect(s.apps['bp-cilium']?.helmRelease).toBe('cilium')
    expect(s.apps['bp-cilium']?.chartVersion).toBe('1.17.6')
  })
  it('routes events to per-component bucket', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'install', component: 'bp-cilium', state: 'installing', message: 'a' })
    applyEvent(s, { phase: 'install', component: 'bp-cilium', state: 'installing', message: 'b' })
    expect(s.eventsByTarget['bp-cilium']?.length).toBe(2)
  })
})

describe('eventReducer — reduceEvents + markAllReady', () => {
  it('reduceEvents folds an array immutably (returns new state ref)', () => {
    const s = buildInitialState(APPS)
    const events: DeploymentEvent[] = [
      { phase: 'tofu-init' },
      { phase: 'tofu-output' },
      { phase: 'install', component: 'bp-cilium', state: 'installed' },
    ]
    const next = reduceEvents(s, events)
    expect(next).not.toBe(s)
    expect(next.infra.status).toBe('done')
    expect(next.apps['bp-cilium']?.status).toBe('installed')
    // Original is untouched.
    expect(s.infra.status).toBe('pending')
  })

  // GROUNDING RULE — `deployment.status === "ready"` is a Phase-0
  // signal only. markAllReady() must NOT promote pending Applications
  // to installed without a componentStates map. The previous
  // behaviour (this is the omantel bug) caused every card to flip
  // green even though every HelmRelease was actually 0/11 ready.
  it('markAllReady — components default to pending even when ready (no componentStates)', () => {
    const s = buildInitialState(APPS)
    const next = markAllReady(s)
    // Every card stays pending. None are promoted.
    for (const id of APPS) {
      expect(next.apps[id]?.status).toBe('pending')
    }
    // Phase banners ARE allowed to converge — they reflect Phase-0,
    // not per-component install state.
    expect(next.infra.status).toBe('done')
    expect(next.clusterBootstrap.status).toBe('done')
    // The skipped banner flag is set so the AdminPage renders the
    // "per-component install monitoring is unavailable" prose.
    expect(next.phase1WatchSkipped).toBe(true)
    expect(next.phase1WatchSkippedReason).toBeTruthy()
  })

  // Per-component event with state: 'installed' flips that ONE card;
  // siblings stay pending. The `phase` value is "component" — this is
  // helmwatch.PhaseComponent, the wire string the catalyst-api emits.
  it('per-component event with state=installed flips that card; siblings stay pending', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'component', component: 'bp-cilium', state: 'installed' })
    expect(s.apps['bp-cilium']?.status).toBe('installed')
    // Siblings are still pending — they got no event of their own.
    expect(s.apps['bp-cert-manager']?.status).toBe('pending')
    expect(s.apps['bp-flux']?.status).toBe('pending')
    expect(s.apps['bp-crossplane']?.status).toBe('pending')
  })

  // The kubeconfig-skipped warn event sets the banner flag. Format:
  // phase=='component' + level=='warn' + NO `component` field. This
  // exact shape is what phase1_watch.go emits when dep.Result.
  // Kubeconfig is empty.
  it('phase: "component" warn event without component flips phase1WatchSkipped', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, {
      phase: 'component',
      level: 'warn',
      message:
        'Phase-1 watch skipped: no kubeconfig is available on the catalyst-api side. Operator must fetch the kubeconfig via SSH and re-run the deployment.',
    })
    expect(s.phase1WatchSkipped).toBe(true)
    expect(s.phase1WatchSkippedReason).toMatch(/Phase-1 watch skipped/)
    // Cards are NOT promoted by this event — they stay pending.
    for (const id of APPS) {
      expect(s.apps[id]?.status).toBe('pending')
    }
  })

  // The error variant (NewWatcher() failed to start) takes the same
  // path — same banner. The catalyst-api emits the same shape with
  // level=='error' instead of 'warn'.
  it('phase: "component" error event without component also flips phase1WatchSkipped', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, {
      phase: 'component',
      level: 'error',
      message: 'Phase-1 watch could not start: build dynamic client: invalid kubeconfig',
    })
    expect(s.phase1WatchSkipped).toBe(true)
    expect(s.phase1WatchSkippedReason).toMatch(/Phase-1 watch could not start/)
  })

  // Once flipped, phase1WatchSkipped stays true through events that
  // carry NO ground truth for per-component install state (tofu /
  // flux-bootstrap / unrelated noise). It only clears when a fresh
  // per-component event with real `state:` arrives — see the
  // "clears on fresh component event" test below.
  it('phase1WatchSkipped survives non-component events (tofu, flux-bootstrap)', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'component', level: 'warn', message: 'kubeconfig missing' })
    expect(s.phase1WatchSkipped).toBe(true)
    applyEvent(s, { phase: 'tofu-output' })
    applyEvent(s, { phase: 'flux-bootstrap' })
    expect(s.phase1WatchSkipped).toBe(true)
  })

  // CLEAR-RULE (issue #232) — the AdminPage banner was sticking
  // permanently because of an old SSE replay event with `state:
  // skipped` from a transient `status: ready` phase, even though the
  // deployment record had since transitioned to `phase1-watching` and
  // the UI was now receiving healthy per-component events. The
  // monotonic-true guarantee was therefore wrong: a fresh per-
  // component event with real ground truth must clear the flag.
  it('phase1WatchSkipped clears on a fresh per-component event with real state', () => {
    const s = buildInitialState(APPS)
    // Flip the flag with the kubeconfig-missing warn event.
    applyEvent(s, { phase: 'component', level: 'warn', message: 'kubeconfig missing' })
    expect(s.phase1WatchSkipped).toBe(true)
    // A real installing event arrives — helmwatch IS observing.
    applyEvent(s, { phase: 'component', component: 'bp-cilium', state: 'installing' })
    expect(s.phase1WatchSkipped).toBe(false)
    expect(s.phase1WatchSkippedReason).toBeNull()
    // Card itself is now installing.
    expect(s.apps['bp-cilium']?.status).toBe('installing')
  })

  // Same path, terminal state — `installed` clears the flag too.
  it('phase1WatchSkipped clears on a per-component installed event', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'component', level: 'warn', message: 'kubeconfig missing' })
    expect(s.phase1WatchSkipped).toBe(true)
    applyEvent(s, { phase: 'component', component: 'bp-flux', state: 'installed' })
    expect(s.phase1WatchSkipped).toBe(false)
  })

  // A `phase: deployment` event with status==='phase1-watching' is
  // the explicit signal from the catalyst-api that helmwatch is alive.
  // It clears any stale skipped flag even before per-component events
  // start arriving.
  it('phase1WatchSkipped clears on phase: deployment status=phase1-watching', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'component', level: 'warn', message: 'kubeconfig missing' })
    expect(s.phase1WatchSkipped).toBe(true)
    applyEvent(s, {
      phase: 'deployment',
      message: 'helmwatch attached',
      // status is in the catalyst-api wire shape but not the typed
      // DeploymentEvent; the reducer reads it via a runtime cast.
      ...({ status: 'phase1-watching' } as Record<string, string>),
    } as never)
    expect(s.phase1WatchSkipped).toBe(false)
    expect(s.phase1WatchSkippedReason).toBeNull()
  })

  // A `state: skipped` per-component event does NOT clear the flag —
  // it's the API's explicit "no data for this slot" marker.
  it('phase1WatchSkipped does NOT clear when component event carries state=skipped', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'component', level: 'warn', message: 'kubeconfig missing' })
    expect(s.phase1WatchSkipped).toBe(true)
    applyEvent(s, {
      phase: 'component',
      component: 'bp-cilium',
      ...({ state: 'skipped' } as Record<string, string>),
    } as never)
    expect(s.phase1WatchSkipped).toBe(true)
  })

  // When the durable Result.componentStates map IS populated (the
  // helmwatch happy path), seed every card directly from it.
  // Component-state values that are unknown are skipped.
  it('seedComponentStates seeds cards from a Result.componentStates map', () => {
    const s = buildInitialState(APPS)
    const next = seedComponentStates(s, {
      cilium: 'installed',
      'cert-manager': 'installing',
      flux: 'failed',
      crossplane: 'pending',
    })
    expect(next.apps['bp-cilium']?.status).toBe('installed')
    expect(next.apps['bp-cert-manager']?.status).toBe('installing')
    expect(next.apps['bp-flux']?.status).toBe('failed')
    expect(next.apps['bp-crossplane']?.status).toBe('pending')
  })

  it('seedComponentStates accepts already-prefixed bp- ids', () => {
    const s = buildInitialState(APPS)
    const next = seedComponentStates(s, { 'bp-cilium': 'installed' })
    expect(next.apps['bp-cilium']?.status).toBe('installed')
  })

  it('seedComponentStates ignores ids not in the application set', () => {
    const s = buildInitialState(APPS)
    const next = seedComponentStates(s, { 'unknown-bp': 'installed' })
    // No card was promoted; every original card stays pending.
    for (const id of APPS) {
      expect(next.apps[id]?.status).toBe('pending')
    }
  })

  // markAllReady + componentStates is the happy-path finalize call.
  // Every card seeds from the supplied map; banner does NOT show
  // (we have ground truth for at least one component).
  it('markAllReady seeds cards from componentStates and does NOT show the banner', () => {
    const s = buildInitialState(APPS)
    const next = markAllReady(s, {
      cilium: 'installed',
      'cert-manager': 'installed',
      flux: 'installed',
      crossplane: 'installed',
    })
    expect(next.apps['bp-cilium']?.status).toBe('installed')
    expect(next.apps['bp-cert-manager']?.status).toBe('installed')
    expect(next.apps['bp-flux']?.status).toBe('installed')
    expect(next.apps['bp-crossplane']?.status).toBe('installed')
    // Banner stays off because we have per-component data.
    expect(next.phase1WatchSkipped).toBe(false)
  })

  // markAllReady never demotes a `failed` card — even on the empty
  // componentStates path the failed card stays failed.
  it('markAllReady — failed cards never get demoted', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'component', component: 'bp-cilium', state: 'failed' })
    const next = markAllReady(s)
    expect(next.apps['bp-cilium']?.status).toBe('failed')
    // Other cards stay pending (no banner-flip-to-installed fallback).
    expect(next.apps['bp-flux']?.status).toBe('pending')
    expect(next.apps['bp-cert-manager']?.status).toBe('pending')
  })
})

describe('eventReducer — computeOverallStatus', () => {
  it('returns failed when any Application failed', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'install', component: 'bp-cilium', state: 'failed' })
    expect(computeOverallStatus(s)).toBe('failed')
  })
  it('returns installing when any Application is installing', () => {
    const s = buildInitialState(APPS)
    applyEvent(s, { phase: 'install', component: 'bp-cilium', state: 'installing' })
    expect(computeOverallStatus(s)).toBe('installing')
  })
  it('returns installed when every Application + banner are terminal', () => {
    const s = buildInitialState(APPS)
    // GROUNDING — the only way every card reaches `installed` is via
    // a real componentStates map (the helmwatch happy path) or one
    // component event per card. We use the durable map here.
    const next = markAllReady(reduceEvents(s, [
      { phase: 'tofu-output' },
      { phase: 'flux-bootstrap' },
    ]), {
      cilium: 'installed',
      'cert-manager': 'installed',
      flux: 'installed',
      crossplane: 'installed',
    })
    expect(computeOverallStatus(next)).toBe('installed')
  })
})

describe('eventReducer — normaliseComponentId', () => {
  it('handles undefined / empty / already-prefixed', () => {
    expect(normaliseComponentId(undefined)).toBeNull()
    expect(normaliseComponentId('')).toBeNull()
    expect(normaliseComponentId('bp-foo')).toBe('bp-foo')
    expect(normaliseComponentId('foo')).toBe('bp-foo')
  })
})

/**
 * markFailedTerminal — issue #519 regression coverage.
 *
 * The Phase-0 banner used to stay pinned at "running" for an entire
 * deployment lifetime when the SSE producer-channel overflowed and
 * dropped the `tofu-output` event (typical on the high-throughput
 * tofu-apply burst). Pre-PR #495 this was masked because every
 * Phase-1 short-circuit flipped Status="ready" and the wizard called
 * markAllReady (which converges banners). Post-#495, Phase-1 failures
 * correctly flip Status="failed" — but the wizard skipped banner
 * convergence on the failed path, freezing the UI on jobs that had
 * actually finished an hour ago.
 *
 * Coverage:
 *   • non-empty phase1Outcome → Phase-0 banner converges to done
 *   • outcome="ready" + failed status → cluster-bootstrap=done
 *   • outcome=any-non-ready → cluster-bootstrap=failed (the helmwatch
 *     reports its outcome on termination, not as per-event errors —
 *     so the streaming events alone wouldn't have flipped this banner
 *     to failed)
 *   • empty phase1Outcome (Phase 0 itself failed) → banners untouched;
 *     the streaming events' verdict stands
 *   • per-Application cards are seeded from componentStates (no
 *     auto-installed promotion on the failed path)
 *   • previously-failed banner is preserved (never demote-to-done)
 *   • phase1WatchSkipped flag fires when phase0Succeeded but no
 *     per-component ground truth exists (mirrors markAllReady)
 */
describe('eventReducer — markFailedTerminal (issue #519)', () => {
  it('outcome="flux-not-reconciling" — Phase 0 banner converges to done, cluster-bootstrap to failed', () => {
    // Reproduces the exact otech17 deployment 6b17518f12d529ea state:
    // ~237 tofu events captured before producer overflow dropped the
    // `tofu-output` line. Reducer sees only `tofu-init`/`-plan`/`-apply`
    // (banner: running) and never receives `tofu-output` (which would
    // flip it to done). Without markFailedTerminal, banner stays
    // "running" forever after deployment.status===failed.
    const s = reduceEvents(buildInitialState(APPS), [
      { phase: 'tofu-init' },
      { phase: 'tofu-plan' },
      { phase: 'tofu-apply' },
      // NOTE: NO tofu-output event — that's the regression scenario.
    ])
    expect(s.infra.status).toBe('running')

    const next = markFailedTerminal(s, 'flux-not-reconciling', null)
    expect(next.infra.status).toBe('done')
    expect(next.clusterBootstrap.status).toBe('failed')
  })

  it('outcome="ready" + failed deployment — cluster-bootstrap=done (rare but legal: Phase-1 ran to completion then a downstream check failed)', () => {
    const s = reduceEvents(buildInitialState(APPS), [
      { phase: 'tofu-init' },
      { phase: 'tofu-plan' },
      { phase: 'tofu-apply' },
    ])
    const next = markFailedTerminal(s, 'ready', null)
    expect(next.infra.status).toBe('done')
    expect(next.clusterBootstrap.status).toBe('done')
  })

  it('outcome="kubeconfig-missing" — Phase 0 done, cluster-bootstrap failed (pre-PR #495 false-ready regression)', () => {
    const s = reduceEvents(buildInitialState(APPS), [
      { phase: 'tofu-init' },
      { phase: 'tofu-plan' },
    ])
    const next = markFailedTerminal(s, 'kubeconfig-missing', null)
    expect(next.infra.status).toBe('done')
    expect(next.clusterBootstrap.status).toBe('failed')
  })

  it('outcome="watcher-start-failed" — Phase 0 done, cluster-bootstrap failed', () => {
    const s = buildInitialState(APPS)
    const next = markFailedTerminal(s, 'watcher-start-failed', null)
    expect(next.infra.status).toBe('done')
    expect(next.clusterBootstrap.status).toBe('failed')
  })

  it('empty phase1Outcome — banners untouched (Phase 0 itself failed; streaming events have set the truthful state)', () => {
    // Streaming events drove the infrastructure banner to failed via a level=error
    // tofu line. markFailedTerminal MUST NOT flip it back to done.
    const s = reduceEvents(buildInitialState(APPS), [
      { phase: 'tofu-init' },
      { phase: 'tofu-apply', level: 'error', message: 'examplecloud_server.cp[0]: HTTP 503 from the cloud' },
    ])
    expect(s.infra.status).toBe('failed')

    const next = markFailedTerminal(s, '', null)
    expect(next.infra.status).toBe('failed')
    // cluster-bootstrap stays pending — Phase 1 never ran, no signal to
    // mark it failed; streaming events alone are the source of truth.
    expect(next.clusterBootstrap.status).toBe('pending')
  })

  it('previously-failed Phase-0 banner is preserved (never demote-to-done)', () => {
    const s = reduceEvents(buildInitialState(APPS), [
      { phase: 'tofu-init' },
      { phase: 'tofu-apply', level: 'error', message: 'fatal' },
    ])
    expect(s.infra.status).toBe('failed')

    // Even if helmwatch somehow ran AFTER a Phase-0 failure (it
    // shouldn't, but the contract is: never demote a failed banner
    // to done), markFailedTerminal honours the streaming-events verdict.
    const next = markFailedTerminal(s, 'ready', null)
    expect(next.infra.status).toBe('failed')
  })

  it('does not auto-promote pending Application cards to installed on the failed path', () => {
    const s = buildInitialState(APPS)
    const next = markFailedTerminal(s, 'flux-not-reconciling', null)
    for (const id of APPS) {
      expect(next.apps[id]?.status).toBe('pending')
    }
  })

  it('seeds Application cards from componentStates map when supplied', () => {
    const s = buildInitialState(APPS)
    const next = markFailedTerminal(s, 'failed', {
      cilium: 'installed',
      'cert-manager': 'installed',
      flux: 'failed',
      // crossplane: not in the map, stays pending
    })
    expect(next.apps['bp-cilium']?.status).toBe('installed')
    expect(next.apps['bp-cert-manager']?.status).toBe('installed')
    expect(next.apps['bp-flux']?.status).toBe('failed')
    expect(next.apps['bp-crossplane']?.status).toBe('pending')
  })

  it('flips phase1WatchSkipped=true when Phase-0 succeeded but no per-component ground truth exists (matches markAllReady contract)', () => {
    const s = buildInitialState(APPS)
    const next = markFailedTerminal(s, 'flux-not-reconciling', null)
    expect(next.phase1WatchSkipped).toBe(true)
    expect(next.phase1WatchSkippedReason).toBeTruthy()
  })

  it('does not flip phase1WatchSkipped when ground truth IS present', () => {
    const s = buildInitialState(APPS)
    const next = markFailedTerminal(s, 'failed', {
      cilium: 'failed',
    })
    expect(next.phase1WatchSkipped).toBe(false)
  })
})
