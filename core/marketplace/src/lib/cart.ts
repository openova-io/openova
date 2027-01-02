import { NO_PACKAGE_MESSAGE } from './api';
import {
  PACKAGE_STRINGS,
  packageForCart,
  planIdForPackage,
  pruneAddonsForPackage,
  skuTail,
  type PublicPackages,
} from './packages';

export interface CartState {
  plan: string | null;
  planName: string;
  // One list for every add-on the customer picked on /addons: the offer's
  // add-on SKUs such as `addon.backup`, since the chosen package's optional
  // features ARE that step's add-ons.
  apps: string[];
  addons: string[];
  // The offer package chosen on the step-1 comparison table (`plan.m`); every
  // order sends it as `package_sku`, and `plan` above is its tail (`m`). Null
  // only before a package is chosen, or in a cart stored before the storefront
  // read the offer — settleCart below re-prices or empties such a cart.
  packageSku: string | null;
  // #6971 — what happens when the Organization reaches its package, chosen on
  // /addons ("When you reach your package"). `capped` (the default): the
  // package is a hard limit. `grow`: resources grow above the allowance up to
  // `growCeiling` (null = the package's own ceiling from the document) and
  // the usage above it is billed after the month, optionally bounded by
  // `spendLimitMonth` ("25.000"). Sent as overage_mode / grow_ceiling /
  // spend_limit_month on the quote and checkout POSTs.
  overageMode: 'capped' | 'grow';
  growCeiling: { vcpu: number; memory_gb: number; disk_gb: number; bandwidth_mbps: number } | null;
  spendLimitMonth: string | null;
  orgName: string;
  subdomain: string;
  // Parent domain (TLD) chosen on /addons. Persisted across wizard steps
  // so /review and /checkout don't fall back to the default. Convergence
  // bug: previously local to AddonsStep, so a user picking .omani.homes
  // would see .omani.rest on Review + Checkout.
  tld: string;
  email: string;
  // TBD-V18-D follow-up to PR #2038 — per-app config values keyed by
  // the marketplace app SLUG (NOT id, so the persisted cart survives a
  // catalog id reshuffle). Shape per slug is the dict of
  // `ConfigField.key` → user-chosen value, matching the ConfigField
  // schema declared by the catalog. Threaded into the install POST
  // body (createTenant → /tenant/orgs) under the `app_configs`
  // sibling field. Empty record when no app exposes a configSchema
  // (e.g. all picks are Ghost/Nextcloud, which ship empty schemas
  // today).
  //
  // Independent of TBD-V26 (#2040): this wires the SHAPE end-to-end;
  // the backend HelmRelease consumption is gated on Path A/B of
  // TBD-V26 and lives in its own track. The shape is correct today so
  // that flipping the Path A/B switch lights up the form values
  // without a second frontend round-trip.
  appConfigs: Record<string, Record<string, number | string | boolean>>;
  // The names of the chosen applications by id: the catalog no longer names one
  // it stopped offering.
  appNames?: Record<string, string>;
  // The applications that were taken out of this order because the catalog no
  // longer offers them: each page of the order names them.
  leftOut?: { id: string; name: string }[];
}

const STORAGE_KEY = 'org-cart';

const defaultCart: CartState = {
  plan: null,
  planName: '',
  apps: [],
  addons: [],
  orgName: '',
  subdomain: '',
  // No domain is known here: the installation's own list names the first one
  // (lib/address.ts).
  tld: '',
  email: '',
  appConfigs: {},
  packageSku: null,
  overageMode: 'capped',
  growCeiling: null,
  spendLimitMonth: null,
};

export function readCart(): CartState {
  try {
    const raw = localStorage.getItem(STORAGE_KEY);
    if (!raw) return { ...defaultCart };
    return { ...defaultCart, ...JSON.parse(raw) };
  } catch {
    return { ...defaultCart };
  }
}

export function writeCart(cart: CartState): void {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(cart));
    window.dispatchEvent(new CustomEvent('cart-updated', { detail: cart }));
  } catch {}
}

export function toggleApp(appId: string, name = ''): CartState {
  const cart = readCart();
  const idx = cart.apps.indexOf(appId);
  if (idx >= 0) {
    cart.apps.splice(idx, 1);
  } else {
    cart.apps.push(appId);
    if (name) cart.appNames = { ...cart.appNames, [appId]: name };
    cart.leftOut = (cart.leftOut ?? []).filter((app) => app.id !== appId);
  }
  writeCart(cart);
  return cart;
}

/**
 * Drop the applications the catalog does not offer (any more) from the stored
 * cart. No step shows such an entry, so the customer could not remove it, and
 * the order that names it is refused. What was dropped stays in the cart's
 * `leftOut`, for the sentence of leftOutSentence.
 */
export function keepOfferedApps(offered: { id: string; name: string }[]): CartState {
  const cart = readCart();
  if (offered.length === 0) return cart;
  const names = new Map(offered.map((app) => [app.id, app.name]));
  const gone = cart.apps.filter((id) => !names.has(id));
  const kept = cart.apps.filter((id) => names.has(id));
  const appNames = Object.fromEntries(kept.map((id) => [id, names.get(id)!]));
  if (gone.length === 0 && JSON.stringify(appNames) === JSON.stringify(cart.appNames ?? {})) return cart;
  cart.leftOut = [...(cart.leftOut ?? []), ...gone.map((id) => ({ id, name: cart.appNames?.[id] ?? '' }))];
  cart.apps = kept;
  cart.appNames = appNames;
  writeCart(cart);
  return cart;
}

/** Names the applications that were taken out of the order and why, or ''. */
export function leftOutSentence(cart: CartState): string {
  const left = cart.leftOut ?? [];
  if (left.length === 0) return '';
  // A cart stored before the names were: the application cannot be named.
  const unnamed = left.filter((app) => !app.name).length;
  const names = left.filter((app) => app.name).map((app) => app.name);
  if (unnamed > 0) names.push(unnamed === 1 ? 'an application you chose earlier' : `${unnamed} applications you chose earlier`);
  const all = names.length > 1 ? `${names.slice(0, -1).join(', ')} and ${names.at(-1)}` : names[0];
  const said = `${all[0].toUpperCase()}${all.slice(1)} ${left.length > 1 ? 'are' : 'is'} no longer offered and ${left.length > 1 ? 'were' : 'was'} taken out of your order.`;
  return cart.apps.length > 0 ? said : `${said} No application is left in it: please choose one before you order.`;
}

/**
 * #6971 — persist a package choice: the plan id (the sku's tail), the display
 * name and the offer package sku. Pass
 * `addons` to replace the add-on list in the same write — the step-1 table
 * and the Review radios use it to drop a BSS add-on the new package no longer
 * offers as optional (packages.ts::pruneAddonsForPackage).
 */
export function setPackage(sel: {
  planId: string;
  planName: string;
  packageSku: string;
  addons?: string[];
}): CartState {
  const cart = readCart();
  // A grow ceiling is a range of ONE package; it does not survive a switch
  // (the mode and the spend limit do — the steps re-check the mode against
  // the new package with packages.ts::growSelectionFor).
  if (cart.packageSku !== sel.packageSku) cart.growCeiling = null;
  cart.plan = sel.planId;
  cart.planName = sel.planName;
  cart.packageSku = sel.packageSku;
  if (sel.addons) cart.addons = [...sel.addons];
  writeCart(cart);
  return cart;
}

/**
 * #6971 — persist the "When you reach your package" choice. Fields left out
 * keep their value; `growCeiling: null` means the package's own ceiling and
 * `spendLimitMonth: null` no limit.
 */
export function setOverage(sel: {
  mode?: CartState['overageMode'];
  growCeiling?: CartState['growCeiling'];
  spendLimitMonth?: string | null;
}): CartState {
  const cart = readCart();
  if (sel.mode) cart.overageMode = sel.mode;
  if (sel.growCeiling !== undefined) cart.growCeiling = sel.growCeiling ? { ...sel.growCeiling } : null;
  if (sel.spendLimitMonth !== undefined) cart.spendLimitMonth = sel.spendLimitMonth;
  writeCart(cart);
  return cart;
}

export function toggleAddon(addonId: string): CartState {
  const cart = readCart();
  const idx = cart.addons.indexOf(addonId);
  if (idx >= 0) {
    cart.addons.splice(idx, 1);
  } else {
    cart.addons.push(addonId);
  }
  writeCart(cart);
  return cart;
}

export function setOrgDetails(orgName: string, subdomain: string, email: string): CartState {
  const cart = readCart();
  cart.orgName = orgName;
  cart.subdomain = subdomain;
  cart.email = email;
  writeCart(cart);
  return cart;
}

// Persist the parent domain (TLD) chosen on /addons. Separate setter from
// setOrgDetails so the TLD picker can save immediately on change (no need
// to wait for the subdomain input to blur).
export function setTLD(tld: string): CartState {
  const cart = readCart();
  cart.tld = tld;
  writeCart(cart);
  return cart;
}

// setAppConfig stores the customer-chosen configSchema field values
// for a single app, keyed by the app's marketplace SLUG. Called by
// AppDetail.svelte whenever the user mutates any field in the rendered
// ConfigField form — Svelte's reactive update fires this so the cart
// always reflects the on-screen state. Empty `values` is a legitimate
// signal that the operator wiped the form; we keep the slot present
// rather than deleting it so the install-POST shape stays stable. See
// TBD-V18-D follow-up to PR #2038.
export function setAppConfig(
  appSlug: string,
  values: Record<string, number | string | boolean>,
): CartState {
  const cart = readCart();
  cart.appConfigs = { ...(cart.appConfigs || {}), [appSlug]: { ...values } };
  writeCart(cart);
  return cart;
}

export function clearCart(): void {
  localStorage.removeItem(STORAGE_KEY);
  window.dispatchEvent(new CustomEvent('cart-updated', { detail: defaultCart }));
}

export const CART_STRINGS = {
  reset: 'Your earlier selection is no longer offered. Please choose a package again.',
  /** The cart read at Purchase is not the one the total on the page priced. */
  changed: 'Your order changed since it was priced. Check the new total, then press Purchase again.',
  /** The offer changed after the quote: billing refused the order at the old total. */
  totalChanged: (from: string, to: string) =>
    `The total of this order changed from ${from} to ${to}. The order was not placed and nothing was paid. Press again if you want to order at the new total.`,
  /** The same for a grow order whose total stayed: its usage prices may be others. */
  offerChanged: (total: string) =>
    `The offer changed since you opened this page. The total of this order is still ${total}. The order was not placed and nothing was paid. Press again if you want to order.`,
  /** Said with either of them for a grow order: usage is in no total. */
  usageRates: (rates: string[]) => `Usage above your package now costs, per month: ${rates.join(', ')}.`,
} as const;

/** What settleCart did: the cart now names an offer package, or it was emptied. */
export type SettleResult =
  | { reset: false; cart: CartState }
  | { reset: true; cart: CartState; message: string };

/**
 * Make the stored cart name a package of the offer before any step prices or
 * sends it. A cart whose stamp is a package of the offer is kept as it is. A
 * cart without one (stored before the storefront read the offer, or stamped
 * with a package the offer no longer sells) is re-priced to the package its
 * plan stands for, by billing's own rule `plan.<plan>`, and its add-ons are
 * pruned to that package; when no package matches, the cart is emptied and
 * the result carries the sentence to show. With no offer in hand (null) the
 * cart is left unchanged and nothing is settled: cartForOrder refuses it.
 */
export function settleCart(doc: PublicPackages | null): SettleResult {
  const cart = readCart();
  if (!doc) return { reset: false, cart };
  const pkg = packageForCart(doc, cart);
  if (pkg) {
    const addons = pruneAddonsForPackage(doc, pkg.sku, cart.addons);
    const sameAddons = addons.length === cart.addons.length && addons.every((a, i) => a === cart.addons[i]);
    if (pkg.sku === cart.packageSku && cart.plan === planIdForPackage(pkg) && sameAddons) return { reset: false, cart };
    const settled = setPackage({
      planId: planIdForPackage(pkg),
      planName: pkg.name,
      packageSku: pkg.sku,
      addons,
    });
    return { reset: false, cart: settled };
  }
  if (!cart.packageSku && !cart.plan) return { reset: false, cart };
  clearCart();
  return { reset: true, cart: readCart(), message: CART_STRINGS.reset };
}

/** The cart as an order may send it, or the sentence that says why it may not. */
export type OrderCart =
  | { ok: true; cart: CartState; packageSku: string; planId: string }
  | { ok: false; cart: CartState; message: string };

/**
 * Read the stored cart at the moment an order is placed, settle it against
 * the offer, and hand back the package sku and plan id every order request
 * carries. A cart that names no package is never sent, nor is any cart while
 * the offer is unreadable (a stamp cannot be checked against an offer not in
 * hand): the result carries the sentence to show instead.
 */
export function cartForOrder(doc: PublicPackages | null): OrderCart {
  if (!doc) return { ok: false, cart: readCart(), message: PACKAGE_STRINGS.pricesUnavailable };
  const settled = settleCart(doc);
  if (settled.reset) return { ok: false, cart: settled.cart, message: settled.message };
  const packageSku = settled.cart.packageSku?.trim() ?? '';
  if (!packageSku) return { ok: false, cart: settled.cart, message: NO_PACKAGE_MESSAGE };
  return { ok: true, cart: settled.cart, packageSku, planId: skuTail(packageSku) };
}

/**
 * Where the tenant made for an order is cached: under the user, the order's
 * plan id (the package's sku tail, `cartForOrder(...).planId`) and the address
 * (slug and domain: the same name under another domain is another address).
 * A key stored under any other plan id (another package, or the catalog plan
 * id a cart held before the storefront read the offer) is simply not found,
 * and a new tenant is made: a tenant made for one package is never reused for
 * an order of another, whose billing would read the first package's plan.
 */
export function tenantCacheKey(userId: string, planId: string, slug: string, tld: string): string {
  return `org-tenant:${userId}:${planId}:${slug}.${tld}`;
}

export function cartItemCount(cart: CartState): number {
  return cart.apps.length;
}
