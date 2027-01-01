// orderCurrency.test.ts — a person reads the amount of an order in the order's
// own currency and with that currency's decimals, on every page that shows one:
// the admin page's orders and revenue, the Organization console's plan change,
// and the storefront's add-ons and review steps. Billing counts thousandths of
// the unit in every currency.

import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import { flushSync, mount, unmount, type Component } from 'svelte';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';

import OrdersPage from '../../../admin/src/components/OrdersPage.svelte';
import RevenuePage from '../../../admin/src/components/RevenuePage.svelte';
import PlanChange from '../../../console/src/components/PlanChange.svelte';
import { plansFromOffer } from '../../../console/src/lib/offer';
import AddonsStep from './AddonsStep.svelte';
import ReviewStep from './ReviewStep.svelte';

const PUBLISHED = JSON.parse(readFileSync(join(__dirname, '..', '..', 'fixtures', 'public-packages.json'), 'utf8'));

// path → the answer's status and body; any other path is a 404.
let answers: Record<string, [number, unknown]>;
let component: ReturnType<typeof mount> | null = null;

async function show(page: Component<any>, props: Record<string, unknown> = {}) {
  component = mount(page, { target: document.body, props });
  await settle();
}
async function settle() {
  for (let round = 0; round < 4; round++) {
    for (let i = 0; i < 30; i++) await Promise.resolve();
    flushSync();
  }
}
const text = () => (document.body.textContent ?? '').replace(/\s+/g, ' ');
const amounts = () => Array.from(document.querySelectorAll('tbody tr')).map((r) => r.querySelector('td.text-right')?.textContent);

beforeEach(() => {
  answers = {};
  vi.stubGlobal('fetch', async (input: string) => {
    const [status, body] = answers[new URL(input, 'https://x').pathname] ?? [404, { error: 'not found' }];
    return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
  });
  for (const key of ['org-token', 'org-admin-token']) localStorage.setItem(key, 'signed-in');
});

afterEach(() => {
  if (component) unmount(component);
  component = null;
  vi.unstubAllGlobals();
  localStorage.clear();
  document.body.innerHTML = '';
});

const order = (id: string, amount_baisa: number, currency?: string) =>
  ({ id, tenant_id: 'org-1', plan_id: 'm', amount_baisa, currency, status: 'paid', created_at: '2026-06-20T10:00:00Z' });
const LIST = [order('usd2', 13990, 'USD'), order('usd3', 13995, 'USD'), order('omr', 4490, 'OMR'), order('older', 9000)];
const SHOWN = ['USD 13.99', 'USD 13.995', 'OMR 4.490', 'OMR 9.000'];

it('the admin page lists each order in its currency and adds no two currencies together', async () => {
  answers = {
    '/api/auth/me': [200, { user: { id: 'u', email: 'a@b.example', name: 'A', role: 'superadmin' } }],
    '/api/billing/admin/orders': [200, LIST],
  };
  await show(OrdersPage);
  expect(amounts()).toEqual(SHOWN);
  expect(text()).toContain('Total: USD 27.985, OMR 13.490');
});

it('the admin page without an order has a total of nothing', async () => {
  answers = {
    '/api/auth/me': [200, { user: { id: 'u', email: 'a@b.example', name: 'A', role: 'superadmin' } }],
    '/api/billing/admin/orders': [200, []],
  };
  await show(OrdersPage);
  expect(text()).toContain('Total: OMR 0.000');
});

it('the recent orders of the admin revenue page name their currency, the revenue stays in OMR', async () => {
  answers = {
    '/api/auth/me': [200, { user: { id: 'u', email: 'a@b.example', name: 'A', role: 'superadmin' } }],
    '/api/billing/admin/orders': [200, LIST],
    '/api/billing/admin/revenue': [200, { total_mrr_baisa: 13490, total_customers: 2, active_subscriptions: 2 }],
  };
  await show(RevenuePage);
  expect(amounts()).toEqual(SHOWN);
  expect(text()).toContain('Monthly Recurring Revenue OMR 13.490');
});

// The offer with two decimals, as the engine publishes one in USD.
const inCurrency = (currency: string, decimals: number) =>
  JSON.parse(
    JSON.stringify({ ...PUBLISHED, currency, currency_decimals: decimals }, (key, v) =>
      /_month$/.test(key) && typeof v === 'string' && v ? Number(v).toFixed(decimals) : v),
  );

it.each([
  ['USD', 2, 'USD 4.49', 'USD 1.50', 'USD 5.99', 'USD 2.50'],
  ['OMR', 3, 'OMR 4.490', 'OMR 1.500', 'OMR 5.990', 'OMR 2.500'],
] as const)('the plan change of the Organization console in %s', async (currency, decimals, plan, addon, total, missing) => {
  const offer = inCurrency(currency, decimals);
  offer.packages[0].price_month = Number('4.49').toFixed(decimals);
  const [small] = offer.packages;
  const backup = offer.features.find((f: any) => f.cells[small.sku]?.state === 'optional');
  backup.cells[small.sku].price_month = Number('1.5').toFixed(decimals);
  answers = {
    '/api/catalog/apps': [200, []],
    '/api/billing/quote': [200, { amount_baisa: 5990, currency, offer_version: 7 }],
    '/api/billing/checkout': [402, { error: 'insufficient-credit', missing_micro: 2_500_000, currency }],
  };
  const org = { id: 'o1', name: 'Acme', plan_id: small.sku.replace('plan.', ''), package_sku: small.sku, apps: [], addons: [] };
  await show(PlanChange, { org, offer, plans: plansFromOffer(offer), onOrdered: () => {} });
  expect(text()).toContain(`${plan} / month`);
  const box = Array.from(document.querySelectorAll('label')).find((l) => l.textContent?.includes(backup.name))!;
  expect(box.textContent).toContain(`${addon} / month`);
  box.querySelector('input')!.click();
  await settle();
  expect(text()).toContain(`To pay now: ${total}`);
  Array.from(document.querySelectorAll('button')).find((b) => b.textContent?.includes('Order and pay'))!.click();
  await settle();
  expect(text()).toContain(`Your credit balance is ${missing} short.`);
});

it.each([['the add-ons step', AddonsStep], ['the review step', ReviewStep]])('%s names no OMR when the offer is in USD', async (_name, step) => {
  const offer = inCurrency('USD', 2);
  const [small] = offer.packages;
  const addon = offer.features.map((f: any) => f.cells[small.sku]).find((c: any) => c?.state === 'optional');
  localStorage.setItem('org-cart', JSON.stringify({
    plan: small.sku.replace('plan.', ''), planName: small.name, packageSku: small.sku, apps: ['1'], addons: [addon.addon_sku],
    orgName: 'Acme', subdomain: 'acme', email: 'a@b.example', tld: 'one.example',
  }));
  answers = { '/api/billing/offer': [200, offer], '/order-domains.json': [200, { domains: ['one.example'] }] };
  await show(step as Component<any>);
  expect(text()).toContain(`+USD ${addon.price_month}`);
  expect(text()).not.toMatch(/OMR \d/);
});
