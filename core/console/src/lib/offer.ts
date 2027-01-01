// The Organization console reads its plans from the offer document that
// billing serves at `/api/billing/offer` — the same document the storefront
// renders — and never from the catalog's plan list. This module is the one
// mapping from the document's `packages` to the fields the console's pages
// use: the plan id an Organization's subscription carries, the name, the
// monthly price and the shape. It has no imports so it runs under
// `node --test` as it is.

/** The resources one package grants; every field is optional in the document. */
export interface PlanShape {
  vcpu?: number;
  memory_gb?: number;
  disk_gb?: number;
  vcpu_guaranteed?: number;
  memory_gb_guaranteed?: number;
}

/** One plan, as the console's pages use it. */
export interface Plan {
  /** The plan id an Organization or subscription carries: the package sku without its `plan.` prefix ("m"). */
  id: string;
  /** The package sku as the offer states it ("plan.m"). */
  sku: string;
  name: string;
  /** The monthly price in thousandths of the currency's unit, as billing counts (baisa for OMR), parsed exactly from the document's decimal string. */
  price_minor: number;
  currency: string;
  shape: PlanShape;
}

/** The prefix billing puts before a plan id to name its package (`planPackageSKU`). */
const PLAN_SKU_PREFIX = 'plan.';

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

/**
 * Parses a money string at the currency's minor unit ("4.490" with three
 * decimals) into an integer count of minor units (4490), digit by digit so
 * no binary float rounding enters a price. Returns null for anything that is
 * not a plain non-negative decimal with at most `decimals` fraction digits.
 */
export function parseMinor(amount: unknown, decimals: number): number | null {
  // A negative `decimals` needs no test of its own: no fraction is shorter than it.
  if (typeof amount !== 'string' || !Number.isInteger(decimals)) return null;
  const m = /^(\d+)(?:\.(\d+))?$/.exec(amount);
  if (!m) return null;
  const frac = m[2] ?? '';
  if (frac.length > decimals) return null;
  return Number(m[1] + frac.padEnd(decimals, '0'));
}

/** A money string of the document in thousandths of the unit, whatever decimals the document states. */
function thousandths(amount: unknown, decimals: number): number | null {
  const minor = parseMinor(amount, decimals);
  return minor === null ? null : (minor * 1000) / 10 ** decimals;
}

/**
 * The shape's quantities. The engine writes a quantity as a decimal string
 * ("2", "0.17"); a JSON number is accepted too, as the offer contract says.
 */
function shapeOf(v: unknown): PlanShape {
  const out: PlanShape = {};
  if (!isRecord(v)) return out;
  for (const k of ['vcpu', 'memory_gb', 'disk_gb', 'vcpu_guaranteed', 'memory_gb_guaranteed'] as const) {
    const q = v[k];
    const n = typeof q === 'string' && /^\d+(?:\.\d+)?$/.test(q) ? Number(q) : q;
    if (typeof n === 'number' && Number.isFinite(n)) out[k] = n;
  }
  return out;
}

/**
 * Maps the offer document's `packages` to plans. A package without a
 * `plan.` sku, a name or a readable monthly price is not a plan the console
 * can show and is left out.
 */
export function plansFromOffer(doc: unknown): Plan[] {
  if (!isRecord(doc) || !Array.isArray(doc.packages)) return [];
  const decimals = typeof doc.currency_decimals === 'number' ? doc.currency_decimals : -1;
  const currency = typeof doc.currency === 'string' ? doc.currency : '';
  const plans: Plan[] = [];
  for (const p of doc.packages) {
    if (!isRecord(p) || typeof p.sku !== 'string' || typeof p.name !== 'string') continue;
    // The sku is taken exactly as the offer states it, as billing looks a package sku up.
    if (!p.sku.startsWith(PLAN_SKU_PREFIX)) continue;
    const id = p.sku.slice(PLAN_SKU_PREFIX.length);
    const price = thousandths(p.price_month, decimals);
    if (!id || price === null) continue;
    plans.push({ id, sku: p.sku, name: p.name, price_minor: price, currency, shape: shapeOf(p.shape) });
  }
  return plans;
}

/** One add-on the offer sells with a plan. */
export interface PlanAddon {
  sku: string;
  name: string;
  price_minor: number;
}

/**
 * The add-ons a package can be ordered with, read from its cell of each
 * feature as the storefront reads them: an optional feature, or the next level
 * of an included one. An add-on without a readable price is left out.
 */
export function addonsFromOffer(doc: unknown, sku: string): PlanAddon[] {
  if (!isRecord(doc) || !Array.isArray(doc.features)) return [];
  const decimals = typeof doc.currency_decimals === 'number' ? doc.currency_decimals : -1;
  const out: PlanAddon[] = [];
  const add = (addonSKU: unknown, name: string, amount: unknown) => {
    const price = thousandths(amount, decimals);
    if (typeof addonSKU === 'string' && addonSKU && price !== null) out.push({ sku: addonSKU, name, price_minor: price });
  };
  for (const f of doc.features) {
    if (!isRecord(f) || typeof f.name !== 'string' || !isRecord(f.cells)) continue;
    const cell = f.cells[sku];
    if (!isRecord(cell)) continue;
    if (cell.state === 'optional') {
      add(cell.addon_sku, f.name, cell.price_month);
    } else if (cell.state === 'included' && f.kind === 'level' && isRecord(cell.next_level_addon)) {
      const level = typeof cell.level === 'number' ? cell.level : 0;
      const next = Array.isArray(f.levels) ? f.levels[level + 1] : undefined;
      add(cell.next_level_addon.addon_sku, typeof next === 'string' ? `${f.name}: ${next}` : f.name, cell.next_level_addon.price_month);
    }
  }
  return out;
}

/** Whether the offer lets a package grow above its allowance. */
export function growAllowed(doc: unknown, sku: string): boolean {
  if (!isRecord(doc) || !Array.isArray(doc.packages)) return false;
  const p = doc.packages.find(x => isRecord(x) && x.sku === sku);
  return isRecord(p) && isRecord(p.grow) && p.grow.allowed === true;
}

/**
 * The plan an Organization or subscription names, decided the way billing
 * prices its order: a package sku decides the package (exact match), and
 * without one the `plan_id` is matched trimmed and lower-cased ("M" and " m "
 * both name `plan.m`). A storefront purchase carries the package sku beside a
 * `plan_id` that is the catalog's plan uuid, so the sku comes first.
 */
export function planFor(
  plans: readonly Plan[],
  planID: string | null | undefined,
  packageSKU?: string | null,
): Plan | undefined {
  if (packageSKU) return plans.find(p => p.sku === packageSKU);
  const key = (planID ?? '').trim().toLowerCase();
  return plans.find(p => p.id === key);
}

/**
 * The plans an Organization can order: the one it has, for a change of its
 * add-ons or applications, and every larger one. Larger is what the
 * Organization's service calls larger: nothing of the shape gets less and
 * something gets more; what the offer does not limit is above every limit. The
 * service decides; this only leaves out what it would refuse.
 */
export function plansToOrder(plans: readonly Plan[], current: Plan | undefined): Plan[] {
  if (!current) return [];
  const axes = ['vcpu', 'memory_gb', 'disk_gb'] as const;
  const size = (p: Plan, axis: (typeof axes)[number]) => p.shape[axis] || Infinity;
  return plans.filter(p => p.sku === current.sku
    || axes.every(a => size(p, a) >= size(current, a)) && axes.some(a => size(p, a) > size(current, a)));
}

/** What the pages read of an Organization's record to name its plan. */
export interface PlanRecord { status: string; plan_id?: string; package_sku?: string; }

/** True when the Organization's order is settled. Until then its record holds a wish, and no page shows that as its plan. */
export function orderSettled(org: PlanRecord): boolean {
  return org.status !== 'pending_payment';
}

/** The name of the plan an Organization has, its code when the offer does not name it, and '' when it has none (yet). */
export function planLabel(plans: readonly Plan[], org: PlanRecord): string {
  if (!orderSettled(org)) return '';
  return planFor(plans, org.plan_id, org.package_sku)?.name ?? (org.package_sku || org.plan_id || '').toUpperCase();
}

/** What the owner reads while a change he paid is not in force: which one, since when, and what holds until then. */
export function pendingChange(
  plans: readonly Plan[],
  org: PlanRecord & { pending_order?: { package_sku?: string; ordered_at?: string } },
): string {
  const { package_sku: sku, ordered_at: at } = org.pending_order ?? {};
  const what = sku && sku !== org.package_sku
    ? `to plan ${planFor(plans, '', sku)?.name ?? sku.toUpperCase()}`
    : 'of your add-ons or applications';
  const since = at ? `, ordered on ${new Date(at).toLocaleString()},` : '';
  return `Your change ${what}${since} is paid and not in force yet. It is tried again by itself; until it is in force, your Organization stays on its present plan.`;
}
