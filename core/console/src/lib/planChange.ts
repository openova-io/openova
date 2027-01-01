// The order an Organization places for itself: another plan, other add-ons,
// other applications. This module holds the rules of that order and nothing
// of the page or the network, so it runs under `node --test` as it is.
//
// The order says what the Organization shall have: its add-ons and its overage
// choice are replaced whole. Its applications change one by one: `apps` names
// only the ones to install and `change.remove_apps` the ones to remove. So one
// that was installed or removed after the page was opened stays as it is.

import { addonsFromOffer, growAllowed, type Plan } from './offer.ts';

/** What the order reads of the Organization's own record. */
export interface OrderingOrg {
  id: string;
  plan_id: string;
  package_sku?: string;
  apps?: string[] | null;
  addons?: string[] | null;
  topology?: string;
  overage_mode?: string;
  grow_ceiling?: Record<string, unknown>;
  spend_limit_month?: string;
}

/** What the order reads of a catalog application. */
export interface OrderableApp {
  id: string;
  slug: string;
  name: string;
  kind: string;
}

/** What the owner chose on the page. */
export interface PlanChoice {
  plan: Plan;
  /** Add-on skus wanted; one the chosen plan does not offer is left out of the order. */
  addons: readonly string[];
  /** Slugs of applications to install with the order. */
  installApps: readonly string[];
  /** Slugs of applications to remove with the order. */
  removeApps: readonly string[];
}

/** The body of `POST /billing/checkout` for an Organization that exists. */
export interface ChangeOrder {
  tenant_id: string;
  plan_id: string;
  package_sku: string;
  apps: string[];
  addons: string[];
  /** The one the Organization has: a change keeps it. */
  topology?: string;
  overage_mode: 'capped' | 'grow';
  grow_ceiling?: Record<string, unknown>;
  spend_limit_month?: string;
  change: { remove_apps: string[] };
}

/** What billing's quote says of the order; the page shows `amount_baisa`. */
export interface ChangeQuote {
  amount_baisa: number;
  currency: string;
  offer_version: number;
}

/** The price the owner agreed to. Billing takes the order at no other one. */
export interface AgreedPrice {
  expected_total_baisa: number;
  expected_currency: string;
  expected_offer_version: number;
}

export function agreedPrice(quote: ChangeQuote): AgreedPrice {
  return {
    expected_total_baisa: quote.amount_baisa,
    expected_currency: quote.currency,
    expected_offer_version: quote.offer_version,
  };
}

/** The Organization's own applications a User chose; the services behind them follow by themselves. */
export function appsOf<A extends OrderableApp>(org: OrderingOrg, catalog: readonly A[]): A[] {
  const held = new Set(org.apps ?? []);
  return catalog.filter(a => a.kind !== 'service' && (held.has(a.id) || held.has(a.slug)));
}

/** The add-ons the Organization has and the chosen plan does not sell: they end with the order. */
export function endingAddons(doc: unknown, org: OrderingOrg, sku: string): string[] {
  const offered = new Set(addonsFromOffer(doc, sku).map(a => a.sku));
  return [...new Set(org.addons ?? [])].filter(a => !offered.has(a));
}

/** Builds the order from the offer, the Organization's record and the choice. */
export function changeOrder(
  doc: unknown,
  org: OrderingOrg,
  current: Plan | undefined,
  choice: PlanChoice,
): ChangeOrder {
  const sku = choice.plan.sku;
  const wanted = new Set(choice.addons);
  const removed = new Set(choice.removeApps);
  const order: ChangeOrder = {
    tenant_id: org.id,
    plan_id: choice.plan.id,
    package_sku: sku,
    apps: [...new Set(choice.installApps)].filter(s => !removed.has(s)),
    addons: addonsFromOffer(doc, sku).map(a => a.sku).filter(s => wanted.has(s)),
    overage_mode: 'capped',
    change: { remove_apps: [...removed] },
  };
  if (org.topology) order.topology = org.topology;
  // The overage choice is replaced by every change, so the present one is sent
  // again. A ceiling belongs to the package it was chosen on; another package
  // starts at its own.
  if (org.overage_mode === 'grow' && growAllowed(doc, sku)) {
    order.overage_mode = 'grow';
    if (org.grow_ceiling && current?.sku === sku) order.grow_ceiling = org.grow_ceiling;
    if (org.spend_limit_month) order.spend_limit_month = org.spend_limit_month;
  }
  return order;
}

/** Whether the order differs from what the Organization has; one that does not is never placed. */
export function changesAnything(
  order: ChangeOrder,
  org: OrderingOrg,
  current: Plan | undefined,
  ownApps: readonly OrderableApp[],
): boolean {
  const own = new Set(ownApps.map(a => a.slug));
  const had = new Set(org.addons ?? []);
  return order.package_sku !== current?.sku
    || order.change.remove_apps.length > 0
    || order.apps.some(s => !own.has(s))
    || order.addons.length !== had.size
    || order.addons.some(s => !had.has(s));
}

/** The key of one order: the same content keeps it, so a service can tell a repeated request from a new order. */
export class OrderKey {
  private content = '';
  private key = '';
  private readonly mint: () => string;

  constructor(mint: () => string) {
    this.mint = mint;
  }

  for(order: ChangeOrder): string {
    const content = JSON.stringify(order);
    if (content !== this.content) {
      this.content = content;
      this.key = this.mint();
    }
    return this.key;
  }

  /** After a placed order the next one is a new order, also with the same content. */
  placed(): void {
    this.content = '';
  }
}

/** A refused order, read from the error `request()` throws ("<status>: <body>"). */
export interface Refusal {
  /** The sentence of the service, "" when it gave none. */
  message: string;
  /** What the credit balance lacks, in baisa rounded up; 0 when the balance was not the reason. */
  missing_baisa: number;
  /** The price the page showed is not the price any more; it has to be read again. */
  repriced: boolean;
}

export function refusalOf(err: unknown): Refusal {
  const none = { message: '', missing_baisa: 0, repriced: false };
  const m = /^\d{3}: ([\s\S]*)$/.exec(err instanceof Error ? err.message : '');
  if (!m) return none;
  let body: { code?: unknown; error?: unknown; message?: unknown; missing_micro?: unknown } | null;
  try {
    body = JSON.parse(m[1]);
  } catch {
    return none; // a gateway's page, not a sentence of the service
  }
  if (body?.error === 'insufficient-credit' && typeof body.missing_micro === 'number') {
    return { ...none, missing_baisa: Math.ceil(body.missing_micro / 1000) };
  }
  const text = body?.message || body?.error;
  return {
    message: typeof text === 'string' ? text : '', missing_baisa: 0,
    repriced: body?.code === 'total-changed' || body?.code === 'offer-changed',
  };
}
