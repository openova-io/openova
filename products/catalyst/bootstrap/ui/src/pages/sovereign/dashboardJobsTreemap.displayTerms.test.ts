/**
 * dashboardJobsTreemap.displayTerms.test.ts — CLD-212: a word of a cloud takes
 * the casing its provider pack declares in spec.displayTerms, read from the
 * table generated for the API and the console alike
 * (src/shared/constants/displayTerms.generated.ts), not from a console list.
 * The install tile of the storage driver keeps reading "Huawei EVS CSI".
 */

import { describe, it, expect } from 'vitest'

import { buildJobsTreemapData } from './dashboardJobsTreemap'
import { DISPLAY_TERMS } from '@/shared/constants/displayTerms.generated'
import type { Job } from '@/lib/jobs.types'
import type { TreemapItem } from '@/lib/treemap.types'

const DEP = 'd-212'

function install(slug: string): Job {
  return {
    id: `${DEP}:install-${slug}`,
    jobName: `install-${slug}`,
    type: 'install',
    kind: 'install',
    appId: `bp-${slug}`,
    parentId: '',
    dependsOn: [],
    childIds: [],
    status: 'succeeded',
    startedAt: null,
    finishedAt: null,
    durationMs: 0,
  }
}

function leafName(items: readonly TreemapItem[], jobId: string): string | undefined {
  for (const it of items) {
    if (it.jobId === jobId) return it.name
    const hit = it.children ? leafName(it.children, jobId) : undefined
    if (hit) return hit
  }
  return undefined
}

describe('treemap install tiles take the display terms of the provider packs (CLD-212)', () => {
  it('keeps the storage driver tile "Huawei EVS CSI"', () => {
    const data = buildJobsTreemapData([install('huawei-evs-csi')], ['kind'])
    expect(leafName(data.items, `${DEP}:install-huawei-evs-csi`)).toBe('Huawei EVS CSI')
  })

  it('reads the casing from the generated table', () => {
    expect(DISPLAY_TERMS.evs).toBe('EVS')
    expect(DISPLAY_TERMS.eip).toBe('EIP')
    const data = buildJobsTreemapData([install('eip-sync')], ['kind'])
    expect(leafName(data.items, `${DEP}:install-eip-sync`)).toBe('EIP Sync')
  })

  it('title-cases a word no pack declares', () => {
    const data = buildJobsTreemapData([install('volume-sync')], ['kind'])
    expect(leafName(data.items, `${DEP}:install-volume-sync`)).toBe('Volume Sync')
  })
})
