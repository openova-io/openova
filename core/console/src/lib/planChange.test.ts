// Run: cd core/console && node --test src/lib/*.test.ts
import { test } from 'node:test';
import assert from 'node:assert/strict';

import { addonsFromOffer, growAllowed, plansFromOffer, plansToOrder } from './offer.ts';
import { agreedPrice, appsOf, changeOrder, changesAnything, endingAddons, OrderKey, refusalOf, type OrderingOrg } from './planChange.ts';

const offer = {
  currency: 'OMR',
  currency_decimals: 3,
  packages: [
    { sku: 'plan.s', name: 'Small', price_month: '4.490', grow: { allowed: true } },
    { sku: 'plan.m', name: 'Medium', price_month: '8.990', grow: { allowed: true } },
    { sku: 'plan.xl', name: 'XL', price_month: '29.990', grow: { allowed: false } },
  ],
  features: [
    { key: 'backup', name: 'Backup', kind: 'boolean', cells: {
      'plan.s': { state: 'optional', addon_sku: 'addon.backup', price_month: '1.500' },
      'plan.m': { state: 'optional', addon_sku: 'addon.backup', price_month: '1.500' },
      'plan.xl': { state: 'included' } } },
    { key: 'ip', name: 'Dedicated IP address', kind: 'boolean', cells: {
      'plan.s': { state: 'not_offered' },
      'plan.m': { state: 'optional', addon_sku: 'addon.dedicated-ip', price_month: '2.000' } } },
    { key: 'support', name: 'Support', kind: 'level', levels: ['Basic', 'Business', 'Premium'], cells: {
      'plan.m': { state: 'included', level: 0, next_level_addon: { addon_sku: 'addon.support-1', price_month: '5.000' } } } },
  ],
};
const plans = plansFromOffer(offer);
const [small, medium, xl] = plans;
const catalog = [
  { id: 'a1', slug: 'wordpress', name: 'WordPress', kind: 'business' },
  { id: 'a2', slug: 'nextcloud', name: 'Nextcloud', kind: 'business' },
  { id: 'a3', slug: 'postgres', name: 'PostgreSQL', kind: 'service' },
];
const org: OrderingOrg = { id: 'o1', plan_id: 's', package_sku: 'plan.s', apps: ['a1', 'a3'], addons: ['addon.backup'] };
const own = appsOf(org, catalog);
const keep = { addons: ['addon.backup'], installApps: [], removeApps: [] };

test('the add-ons of a plan are the ones the offer sells with it', () => {
  assert.deepEqual(addonsFromOffer(offer, 'plan.s').map(a => a.sku), ['addon.backup']);
  assert.deepEqual(addonsFromOffer(offer, 'plan.m').map(a => [a.sku, a.name, a.price_minor]), [
    ['addon.backup', 'Backup', 1500],
    ['addon.dedicated-ip', 'Dedicated IP address', 2000],
    ['addon.support-1', 'Support: Business', 5000],
  ]);
  assert.deepEqual(addonsFromOffer(offer, 'plan.xl'), []);
  assert.deepEqual(addonsFromOffer(null, 'plan.s'), []);
  assert.equal(growAllowed(offer, 'plan.m'), true);
  assert.equal(growAllowed(offer, 'plan.xl'), false);
});

test('an order for a larger plan names the Organization and removes nothing', () => {
  const order = changeOrder(offer, org, small, { plan: medium, ...keep });
  assert.deepEqual(order, {
    tenant_id: 'o1', plan_id: 'm', package_sku: 'plan.m',
    apps: [], addons: ['addon.backup'], overage_mode: 'capped',
    change: { remove_apps: [] },
  });
  assert.equal(changesAnything(order, org, small, own), true);
});

test('an add-on the chosen plan does not sell leaves the order and is named as ending', () => {
  const order = changeOrder(offer, org, small, { plan: xl, ...keep });
  assert.deepEqual(order.addons, []);
  assert.deepEqual(endingAddons(offer, org, 'plan.xl'), ['addon.backup']);
  assert.deepEqual(endingAddons(offer, org, 'plan.m'), []);
});

test('fewer and more applications are named one by one', () => {
  const order = changeOrder(offer, org, small, { plan: small, ...keep, installApps: ['nextcloud'], removeApps: ['wordpress'] });
  assert.deepEqual(order.apps, ['nextcloud']);
  assert.deepEqual(order.change, { remove_apps: ['wordpress'] });
  assert.equal(changesAnything(order, org, small, own), true);
});

test('an order that changes nothing is known as one', () => {
  assert.equal(changesAnything(changeOrder(offer, org, small, { plan: small, ...keep }), org, small, own), false);
  assert.equal(changesAnything(changeOrder(offer, org, small, { plan: small, ...keep, addons: [] }), org, small, own), true);
});

test('the overage choice goes with the order; its ceiling stays with its package', () => {
  const grow = { ...org, overage_mode: 'grow', grow_ceiling: { vcpu: 2 }, spend_limit_month: '25.000' };
  const same = changeOrder(offer, grow, small, { plan: small, ...keep });
  assert.deepEqual([same.overage_mode, same.grow_ceiling, same.spend_limit_month], ['grow', { vcpu: 2 }, '25.000']);
  const larger = changeOrder(offer, grow, small, { plan: medium, ...keep });
  assert.deepEqual([larger.overage_mode, larger.grow_ceiling, larger.spend_limit_month], ['grow', undefined, '25.000']);
  const cannotGrow = changeOrder(offer, grow, small, { plan: xl, ...keep });
  assert.deepEqual([cannotGrow.overage_mode, cannotGrow.spend_limit_month], ['capped', undefined]);
});

test('a repeated request keeps its key; other content and the next order get a new one', () => {
  let n = 0;
  const keys = new OrderKey(() => `k${++n}`);
  const a = changeOrder(offer, org, small, { plan: medium, ...keep });
  const b = changeOrder(offer, org, small, { plan: xl, ...keep });
  assert.deepEqual([keys.for(a), keys.for({ ...a }), keys.for(b)], ['k1', 'k1', 'k2']);
  keys.placed();
  assert.equal(keys.for(b), 'k3');
});

test('the plans to order are the present one and the larger ones', () => {
  const plan = (sku: string, shape: object) => ({ ...small, sku, id: sku, shape });
  const s = plan('s', { vcpu: 1, memory_gb: 2, disk_gb: 10 });
  const m = plan('m', { vcpu: 2, memory_gb: 2, disk_gb: 10 });
  const other = plan('other', { vcpu: 4, memory_gb: 1, disk_gb: 10 });
  const free = plan('free', { vcpu: 2, memory_gb: 2 });
  const all = [s, m, other, free];
  assert.deepEqual(plansToOrder(all, s).map(p => p.sku), ['s', 'm', 'free']);
  assert.deepEqual(plansToOrder(all, m).map(p => p.sku), ['m', 'free']);
  assert.deepEqual(plansToOrder(all, free).map(p => p.sku), ['free']);
  assert.deepEqual(plansToOrder(all, undefined), []);
});

test('the order keeps the topology and carries the price that was shown', () => {
  const order = changeOrder(offer, { ...org, topology: 'active-hot-standby' }, small, { plan: medium, ...keep });
  assert.equal(order.topology, 'active-hot-standby');
  assert.deepEqual(agreedPrice({ amount_baisa: 10490, currency: 'OMR', offer_version: 7 }),
    { expected_total_baisa: 10490, expected_currency: 'OMR', expected_offer_version: 7 });
  const changed = refusalOf(new Error('409: {"code":"total-changed","error":"the total of this order changed; nothing was paid"}'));
  assert.deepEqual(changed, { message: 'the total of this order changed; nothing was paid', missing_baisa: 0, repriced: true });
});

test('a refusal is read from the service and never shows a gateway page', () => {
  assert.deepEqual(refusalOf(new Error('402: {"error":"insufficient-credit","missing_micro":4500001}')), { message: '', missing_baisa: 4501, repriced: false });
  assert.equal(refusalOf(new Error('409: {"error":"plan capacity exceeded","message":"Too many apps."}')).message, 'Too many apps.');
  assert.equal(refusalOf(new Error('403: {"error":"only an owner"}')).message, 'only an owner');
  assert.equal(refusalOf(new Error('502: <html>bad gateway</html>')).message, '');
  assert.equal(refusalOf(new TypeError('Failed to fetch')).message, '');
});
