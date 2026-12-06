/**
 * lib/compliance.api.ts — Wave-2 Family-E endpoint-helper shim.
 *
 * Re-exports compliance helpers from the canonical
 * `pages/admin/compliance/compliance.api.ts` so consumers that live
 * OUTSIDE the admin/compliance route tree can import without reaching
 * across the page boundary. The Pod vulnerability tab reads route R12
 * through the posture hub (CMP-093) and no longer imports this file.
 *
 * The canonical surface still lives next to the dashboard page so the
 * dashboard's own imports stay local; this re-export keeps the
 * dependency direction flat (lib/* → pages/*) for everything else.
 */

export {
  getPolicyByName,
  // #4085 — per-resource findings for the cloud-list resource detail
  // Compliance tab. Re-exported here so the tab imports flat (lib/* →
  // pages/*).
  getResourceCompliance,
  scoreColor,
  scoreLabel,
} from '@/pages/admin/compliance/compliance.api'
export type {
  ComplianceResult,
  ResourceFinding,
  ResourceComplianceResponse,
} from '@/pages/admin/compliance/compliance.api'
