/**
 * lib/commerce.api.ts — typed client for the Organizations commerce
 * editors (issue #3378 DoD 7/8). Bundles / industries / apps, edited over
 * the EXISTING endpoints (§6 — no new business endpoint):
 *
 *   • READ  — the catalyst-api commerce read-proxy that forwards to the
 *     public catalog list endpoints (org_commerce.go HandleOrgCommerceList
 *     → /catalog/{kind}):
 *       GET /api/v1/org/commerce/{bundles,industries,apps}
 *     Reads go through catalyst-api (not a bare /api/catalog/*) because the
 *     Sovereign console host (console.<sovereign>) proxies /api/* to
 *     catalyst-api, which — unlike the Organization/marketplace gateway — does NOT
 *     route /api/catalog/* to the catalog service, so a bare
 *     /api/catalog/* read 404'd on the console (issue #3378).
 *   • WRITE — the catalyst-api commerce proxy that forwards to the
 *     superadmin-JWT /catalog/admin/* endpoints (org_commerce.go):
 *       POST   /api/v1/org/commerce/{kind}
 *       PUT    /api/v1/org/commerce/{kind}/{id}
 *       DELETE /api/v1/org/commerce/{kind}/{id}
 *
 * The struct shapes mirror core/services/catalog/store/store.go exactly
 * (Bundle, Industry, App), so the editors render every field the model
 * carries — Bundle.apps + Industry.suggested_apps (multi-select),
 * Industry.bundle_id (live select).
 *
 * Plans and add-ons are not catalog kinds: they are packages of the
 * committed commerce offer (BSS-108), edited in the BSS offer editor and
 * read here only through listOfferPlans (GET /api/v1/commerce/offer).
 */

import { BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'

/* ── Wire shapes — verbatim mirror of store.go ─────────────────────── */

/** A plan package of the committed commerce offer (sku `plan.<slug>`).
 *  price_month is the offer's decimal string, shown as published, in the
 *  offer's currency. */
export interface OfferPlan {
  sku: string
  slug: string
  name: string
  price_month: string
  currency: string
}

export interface CommerceBundle {
  id?: string
  slug: string
  name: string
  tagline: string
  apps: string[]
  discount: number
  recommended_size: string
}

export interface CommerceIndustry {
  id?: string
  slug: string
  name: string
  emoji: string
  description: string
  display_order: number
  suggested_apps: string[]
  bundle_id: string
}

export interface CommerceApp {
  id?: string
  slug: string
  name: string
  tagline?: string
  category?: string
  published?: boolean
  /**
   * #3603 (EPIC #3597) — the admin-editable catalog fields. Mirror the
   * store.App JSON tags VERBATIM (core/services/catalog/store.go): the
   * legacy single `icon` plus the per-theme `icon_light` / `icon_dark`
   * overrides and the admin-curated `supported_topologies` set. All
   * optional + additive over the seed.
   */
  description?: string
  icon?: string
  icon_light?: string
  icon_dark?: string
  supported_topologies?: string[]
}

export type CommerceKind = 'bundles' | 'industries' | 'apps'

/** API_BASE root — both commerce reads AND writes hit catalyst-api under
 *  /api/v1/org/commerce/*. Reads proxy the public /catalog/{kind} list;
 *  writes proxy the superadmin-JWT /catalog/admin/* endpoints. (See the
 *  file header for why reads must NOT use a bare /api/catalog/* path on the
 *  Sovereign console host — issue #3378.) */
const apiRoot = `${BASE}api`

/* ── Reads (catalyst-api commerce read-proxy → public catalog list) ─── */

async function readList<T>(kind: CommerceKind): Promise<T[]> {
  // apps must NOT pass ?published=true here — the editor lists EVERY app
  // (published + unpublished) so the operator can toggle either way.
  const res = await authedFetch(`${apiRoot}/v1/org/commerce/${kind}`, {
    headers: { Accept: 'application/json' },
  })
  if (!res.ok) {
    throw new Error(`load ${kind}: HTTP ${res.status}`)
  }
  const body = await res.json()
  // The catalog list endpoints return either a bare array or {apps:[...]}.
  if (Array.isArray(body)) return body as T[]
  if (body && Array.isArray(body[kind])) return body[kind] as T[]
  if (body && Array.isArray(body.items)) return body.items as T[]
  return []
}

/** The plan packages of the committed commerce offer, in the offer's own
 *  order (GET /api/v1/commerce/offer, catalyst-api routes_commerce.go).
 *  Packages whose sku does not start with `plan.` (add-ons) are left out. */
export async function listOfferPlans(): Promise<OfferPlan[]> {
  const res = await authedFetch(`${apiRoot}/v1/commerce/offer`, {
    headers: { Accept: 'application/json' },
  })
  if (!res.ok) {
    throw new Error(`load offer: HTTP ${res.status}`)
  }
  const body = await res.json()
  const packages: unknown[] = body && Array.isArray(body.packages) ? body.packages : []
  const currency = body && typeof body.currency === 'string' && body.currency ? body.currency : 'OMR'
  const out: OfferPlan[] = []
  for (const p of packages) {
    const pkg = (p ?? {}) as { sku?: unknown; name?: unknown; price_month?: unknown }
    if (typeof pkg.sku !== 'string' || !pkg.sku.startsWith('plan.')) continue
    out.push({
      sku: pkg.sku,
      slug: pkg.sku.slice('plan.'.length),
      name: typeof pkg.name === 'string' && pkg.name ? pkg.name : pkg.sku,
      price_month: typeof pkg.price_month === 'string' ? pkg.price_month : '',
      currency,
    })
  }
  return out
}

export const listBundles = () => readList<CommerceBundle>('bundles')
export const listIndustries = () => readList<CommerceIndustry>('industries')
export const listApps = () => readList<CommerceApp>('apps')

/* ── Writes (catalyst-api commerce proxy → /catalog/admin/*) ────────── */

async function writeCommerce<T>(
  method: 'POST' | 'PUT' | 'DELETE',
  kind: CommerceKind,
  id: string | undefined,
  body: T | undefined,
): Promise<unknown> {
  const path =
    id && id.length > 0
      ? `${apiRoot}/v1/org/commerce/${kind}/${encodeURIComponent(id)}`
      : `${apiRoot}/v1/org/commerce/${kind}`
  const res = await authedFetch(path, {
    method,
    headers: body
      ? { 'Content-Type': 'application/json', Accept: 'application/json' }
      : { Accept: 'application/json' },
    body: body ? JSON.stringify(body) : undefined,
  })
  if (!res.ok) {
    const detail = await res.text().catch(() => '')
    throw new Error(`${method} ${kind}: HTTP ${res.status} ${detail}`.trim())
  }
  return res.status === 204 ? null : res.json().catch(() => null)
}

export const createCommerce = <T>(kind: CommerceKind, body: T) =>
  writeCommerce<T>('POST', kind, undefined, body)
export const updateCommerce = <T>(kind: CommerceKind, id: string, body: T) =>
  writeCommerce<T>('PUT', kind, id, body)
export const deleteCommerce = (kind: CommerceKind, id: string) =>
  writeCommerce<undefined>('DELETE', kind, id, undefined)

/* ── #3603 (EPIC #3597) — catalog entry edit ───────────────────────── */

/** The mutable subset of a catalog entry the #3603 edit form changes. */
export interface CatalogEntryEdit {
  name: string
  tagline: string
  supported_topologies: string[]
  icon_light: string
  icon_dark: string
}

/**
 * CatalogEntryPatch — the fields ONE per-field inline save changes (#5510).
 *
 * A per-field save must carry ONLY the keys the operator actually edited. A
 * key that is ABSENT means "leave whatever the store holds alone"; a key that
 * is PRESENT-but-empty means "the operator cleared this field" and is written.
 * `undefined` is therefore load-bearing — never spread a full 5-field record
 * into a patch to "keep the shape regular".
 */
export type CatalogEntryPatch = Partial<CatalogEntryEdit>

/**
 * toStoreColumns — project a CatalogEntryPatch onto the store's column names,
 * carrying ONLY the keys the patch actually declares (#5510).
 *
 * This is the whole point of the patch type: the returned object is spread
 * over the authoritative store row, so a key we omit here is a column the
 * store keeps. Written key-by-key on purpose — a generic key loop would need
 * a cast to satisfy the per-key value types, and a cast here is exactly how a
 * stray `undefined` would sneak back into the wire body.
 */
function toStoreColumns(patch: CatalogEntryPatch): Partial<CommerceApp> {
  const columns: Partial<CommerceApp> = {}
  if (patch.name !== undefined) columns.name = patch.name
  if (patch.tagline !== undefined) columns.tagline = patch.tagline
  if (patch.supported_topologies !== undefined) {
    columns.supported_topologies = patch.supported_topologies
  }
  if (patch.icon_light !== undefined) columns.icon_light = patch.icon_light
  if (patch.icon_dark !== undefined) columns.icon_dark = patch.icon_dark
  return columns
}

/* ── #5610 — the blank-write seatbelt ──────────────────────────────────
 *
 * A per-field save that carries `""` for a column the store currently holds
 * NON-EMPTY is a data-destroying write. `Store.UpdateApp` `$set`s every
 * column unconditionally (core/services/catalog/store/store.go:301
 * `{Key: "tagline", Value: app.Tagline}`), so an empty tagline zeroes the
 * stored one. The catalyst-api read path masks that on the sovereign-admin
 * catalog page — `overlayCatalogEdits` only overlays a NON-empty tagline
 * (catalog_overlay.go:112) and the git leg uses `setIfNonEmpty`
 * (catalog_edit_blueprint_yaml.go:75) — but the raw store column is what the
 * Organization console and the customer storefront render
 * (core/console/src/lib/api.ts:239, core/marketplace/src/lib/api.ts:164),
 * so the loss is real and user-visible; it is simply invisible from the page
 * the operator wiped it on.
 *
 * This guard is deliberately placed HERE and not only in the editor. The
 * editor's own notion of "the current value" is the very prop that #5610
 * facet A got wrong — a guard built on it would be blind in exactly the case
 * it exists for. The authoritative stored row is fetched on the save path
 * anyway (`listApps()` for the merge base), so comparing against it costs
 * nothing and holds even if the editor's pre-fill regresses again.
 *
 * It is a CONFIRMATION gate, not a ban: clearing a field is legitimate (the
 * store comments at store.go:307 call out clearing a theme-icon override
 * explicitly). The caller re-issues the save with the field named in
 * `allowBlank` once a human has confirmed.
 *
 * The refusal is reported on the RETURN verdict (`blanked`) rather than
 * thrown: the editor reads it across a module boundary that component tests
 * replace with `vi.mock`, where a thrown class identity would not survive.
 * Ignoring it fails CLOSED — `stored:false` and nothing reached the wire.
 */

/** Why a `blanked` verdict carries `stored:false` — shown if a caller
 *  surfaces `reason` without handling `blanked` explicitly. */
export const BLANKED_REASON = 'clearing a non-empty stored value needs confirmation'

/** One column an edit would clear, with the value that would be lost. */
export interface BlankedField {
  key: keyof CatalogEntryEdit
  /** The value currently stored — so the UI can name what is at stake. */
  current: string
}

/** The columns `patch` would clear on `stored`. Empty when the patch clears
 *  nothing, clears something already empty, or touches no clearable key. */
function blankedFields(patch: CatalogEntryPatch, stored: CommerceApp): BlankedField[] {
  const out: BlankedField[] = []
  const trimmed = (v: unknown) => (typeof v === 'string' ? v.trim() : '')
  const check = (key: keyof CatalogEntryEdit, next: string | undefined, cur: unknown) => {
    if (next === undefined) return // untouched key — nothing to lose
    if (trimmed(next) !== '') return // still carries a value
    const before = trimmed(cur)
    if (before === '') return // already empty — clearing loses nothing
    out.push({ key, current: before })
  }
  check('name', patch.name, stored.name)
  check('tagline', patch.tagline, stored.tagline)
  check('icon_light', patch.icon_light, stored.icon_light)
  check('icon_dark', patch.icon_dark, stored.icon_dark)
  if (
    patch.supported_topologies !== undefined &&
    patch.supported_topologies.length === 0 &&
    (stored.supported_topologies?.length ?? 0) > 0
  ) {
    out.push({
      key: 'supported_topologies',
      current: (stored.supported_topologies ?? []).join(', '),
    })
  }
  return out
}

/** Options for {@link saveCatalogEdit}. */
export interface SaveCatalogEditOptions {
  /** Columns the operator has EXPLICITLY confirmed clearing (#5610). A
   *  column not named here is refused rather than blanked. */
  allowBlank?: readonly string[]
}

/**
 * CatalogSaveVerdict — the #3668/#5113 dual-write verdict for one catalog
 * card-save. The catalyst-api `apps` create/update proxy wraps the upstream
 * store row in a `{stored, committed, reason}` envelope
 * (writeCatalogEditEnvelope in handler/org_commerce.go, honest since #5115):
 *   • stored    — the commerce store (the cache) accepted the edit.
 *   • committed — the IaC source-of-truth git commit (catalog-sovereign
 *     Gitea) durably landed AND its Flux reconcile leg is armed. `null`
 *     when the server relayed a legacy (pre-envelope) body — the UI then
 *     reports the verdict as unavailable rather than fabricating a green.
 *   • reason    — the server's why, when the commit leg failed.
 */
export interface CatalogSaveVerdict {
  slug: string
  stored: boolean
  committed: boolean | null
  reason?: string
  /**
   * #5610 — present ONLY when the save was REFUSED before reaching the wire
   * because it would have cleared these non-empty stored columns. Nothing
   * was written (`stored:false`); re-issue with `allowBlank` naming the keys
   * once a human has confirmed the clear.
   */
  blanked?: BlankedField[]
}

/** parseCatalogEditEnvelope — fold a commerce `apps` write response body
 *  onto the CatalogSaveVerdict. Tolerates the legacy raw-row shape (no
 *  envelope) by returning committed:null — verdict unknown, never a
 *  fabricated `committed:true`. */
export function parseCatalogEditEnvelope(body: unknown, slug: string): CatalogSaveVerdict {
  if (body && typeof body === 'object' && typeof (body as { committed?: unknown }).committed === 'boolean') {
    const env = body as { stored?: unknown; committed: boolean; reason?: unknown }
    return {
      slug,
      stored: env.stored !== false,
      committed: env.committed,
      reason: typeof env.reason === 'string' && env.reason ? env.reason : undefined,
    }
  }
  return { slug, stored: true, committed: null }
}

/**
 * saveCatalogEdit persists ONE per-field catalog-entry edit to the
 * Organization commerce catalog store.
 *
 * ── #5510: this is a PARTIAL PATCH, not a whole-record replace ──────────
 *
 * The wire endpoint cannot express a partial patch: `PUT /catalog/admin/apps/
 * {id}` decodes the body into a `store.App` and `Store.UpdateApp` issues a
 * full `$set` of every column (core/services/catalog/store/store.go), so
 * whatever the body omits is written as its zero value. Partial-patch
 * SEMANTICS are therefore implemented here, client-side, as read-modify-write
 * against the authoritative store row:
 *
 *   1. list every store App and find the row whose slug matches this
 *      catalog entry (slugs are bare — the catalog id's `bp-` prefix is
 *      stripped by the caller);
 *   2. if it exists, overlay ONLY the keys `patch` declares onto the FULL
 *      existing row (the runtime object still carries every store column
 *      even though the CommerceApp type only declares a few) and PUT it back
 *      by its `_id`, so no column is lost;
 *   3. if no row exists yet (a seed-only catalog entry the commerce store
 *      never had), POST a new row from `createSeed` + the patch — there is
 *      no stored value to preserve on this path, so seeding the row with the
 *      values the page currently renders keeps the create non-destructive.
 *
 * The bug this shape fixes: the caller used to build a FULL 5-field record
 * from the IaC card and PUT `{...existing, ...allFiveFields}`, so every field
 * the store held but the IaC lacked was overwritten with an IaC-derived
 * default on the next per-field save — a Summary-only save silently reverted
 * `name` and `icon_light`, with a green toast and HTTP 200. The same body is
 * also what catalyst-api commits to git (commitCatalogAppEditToGit decodes
 * these exact JSON tags), so a fat body destroyed the value in BOTH legs.
 * Passing only the edited keys removes the class in both.
 *
 * Returns the CatalogSaveVerdict (#5113 facet-a / UAT row 132): the caller
 * surfaces "Saved to IaC ✓" vs "Saved to store — IaC commit failed: …"
 * instead of closing silently.
 *
 * #5610 — a patch key that would CLEAR a non-empty stored column returns a
 * `blanked` verdict WITHOUT writing, unless the column is named in
 * `opts.allowBlank` (the operator confirmed the clear). See the seatbelt
 * commentary above `BlankedField`.
 *
 * @param slug       catalog entry id (`bp-`-prefixed or bare).
 * @param patch      ONLY the fields this save edits (#5510).
 * @param createSeed values to seed a brand-new store row with, used ONLY
 *                  when no row exists yet. Never applied over a stored value.
 * @param opts       #5610 blank-write confirmation.
 */
export async function saveCatalogEdit(
  slug: string,
  patch: CatalogEntryPatch,
  createSeed: CatalogEntryPatch = {},
  opts: SaveCatalogEditOptions = {},
): Promise<CatalogSaveVerdict> {
  const bare = slug.replace(/^bp-/, '')
  const columns = toStoreColumns(patch)
  const apps = await listApps()
  const existing = apps.find((a) => (a.slug ?? '').replace(/^bp-/, '') === bare)

  if (existing && existing.id) {
    // #5610 — refuse a write that would clear a non-empty stored column
    // before it reaches the wire. Checked against `existing` (the
    // authoritative row we already fetched for the merge base), never
    // against anything the editor believes the current value to be.
    const confirmed = opts.allowBlank ?? []
    const blanked = blankedFields(patch, existing).filter((f) => !confirmed.includes(f.key))
    if (blanked.length > 0) {
      return { slug: bare, stored: false, committed: false, blanked, reason: BLANKED_REASON }
    }

    // Overlay the edited keys onto the full runtime row: the untouched
    // columns keep their STORED values through the full-$set UpdateApp.
    const merged: CommerceApp = { ...existing, ...columns }
    const body = await updateCommerce('apps', existing.id, merged)
    return parseCatalogEditEnvelope(body, bare)
  }

  // No store row yet — create one from the seed + the edit. slug is required
  // by the store; name falls back to the seed, then to the slug when neither
  // the edit nor the seed names the entry.
  const created: CommerceApp = {
    ...toStoreColumns(createSeed),
    ...columns,
    slug: bare,
    name: patch.name ?? createSeed.name ?? bare,
  }
  const body = await createCommerce<CommerceApp>('apps', created)
  return parseCatalogEditEnvelope(body, bare)
}
