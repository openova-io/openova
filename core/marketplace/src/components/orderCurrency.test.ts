// orderCurrency.test.ts — a person reads the amount of an order, a voucher or
// credit in its own currency and with that currency's decimals, on every page
// that shows one: the admin page's orders, revenue and vouchers, the Organization
// console's plan change and billing page, and the storefront's add-ons and review
// steps. Billing counts thousandths of the unit in every currency.

import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import { flushSync, mount, unmount, type Component } from 'svelte';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';

import VouchersPage from '../../../admin/src/components/BillingPage.svelte';
import OrdersPage from '../../../admin/src/components/OrdersPage.svelte';
import RevenuePage from '../../../admin/src/components/RevenuePage.svelte';
import CreditPage from '../../../console/src/components/BillingPage.svelte';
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
  sessionStorage.clear();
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

it('the admin page lists the credit of each voucher in its currency, and the form names the one it changes', async () => {
  const voucher = (code: string, credit_omr: number, currency?: string) =>
    ({ code, credit_omr, currency, description: '', active: true, max_redemptions: 0, times_redeemed: 0, created_at: '2026-06-20T10:00:00Z' });
  answers = {
    '/api/auth/me': [200, { user: { id: 'u', email: 'a@b.example', name: 'A', role: 'sovereign-admin' } }],
    '/api/billing/admin/promos': [200, [voucher('DOLLARS2027ABCDE', 25, 'USD'), voucher('RIALS2027ABCDEFG', 5, 'OMR'), voucher('OLDER2027ABCDEFG', 7)]],
  };
  await show(VouchersPage);
  expect(amounts()).toEqual(['USD 25.00', 'OMR 5.000', 'OMR 7.000']);
  expect(text()).toContain('Credit (OMR)');
  const code = document.querySelector<HTMLInputElement>('form input[type="text"]')!;
  code.value = 'dollars2027abcde';
  code.dispatchEvent(new Event('input', { bubbles: true }));
  await settle();
  expect(text()).toContain('Credit (USD)');
});

const signedIn = () => sessionStorage.setItem('org-session-cache-v1', JSON.stringify({ user: { id: 'u', email: 'a@b.example', name: 'A', role: 'member' }, orgs: [] }));
const entry = (id: string, amount_baisa: number, currency?: string) => ({ id, amount_baisa, currency, reason: 'promo:' + id, created_at: '2026-06-20T10:00:00Z' });

it('the billing page of the Organization console shows the credit and each movement in its currency', async () => {
  signedIn();
  answers = { '/api/billing/balance': [200, {
    credit_baisa: 4490,
    credits: [{ currency: 'OMR', credit_baisa: 4490 }, { currency: 'USD', credit_baisa: 13990 }],
    entries: [entry('a', 13990, 'USD'), entry('b', -13995, 'USD'), entry('c', 4490, 'OMR')],
  }] };
  await show(CreditPage);
  expect(text()).toContain('OMR 4.490USD 13.99 available'); // one line each
  const moved = Array.from(document.querySelectorAll('.divide-y span')).map((e) => e.textContent?.trim());
  expect(moved).toEqual(['+USD 13.99', '-USD 13.995', '+OMR 4.490']);
});

it.each([
  ['nobody credited', { credit_baisa: 0, credits: [], entries: [] }, 'OMR 0.000 available'],
  ['a billing that names no currency', { credit_baisa: 9000, entries: [entry('a', 9000)] }, 'OMR 9.000 available'],
])('the billing page of the Organization console: %s', async (_name, balance, shown) => {
  signedIn();
  answers = { '/api/billing/balance': [200, balance] };
  await show(CreditPage);
  expect(text()).toContain(shown);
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
  expect(text()).not.toContain('OMR');
});
