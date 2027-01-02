// Run: cd core/console && node --test src/lib/offer.test.ts
// (Node 22 strips the TypeScript types; offer.ts has no imports.)
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { orderSettled, parseMinor, planFor, planLabel, plansFromOffer } from './offer.ts';

// The shape billing serves at /api/billing/offer, as the offer contract
// allows it: plan skus `plan.<id>` in lower case, money as a decimal string
// at the currency's minor unit, shape quantities as decimal strings (a JSON
// number is accepted on read too).
const offer = {
  version: 7,
  currency: 'OMR',
  currency_decimals: 3,
  packages: [
    { sku: 'plan.s', name: 'S', price_month: '2.490', shape: { vcpu: '1', memory_gb: '2', disk_gb: '25', vcpu_guaranteed: '0.17', memory_gb_guaranteed: '0.67' } },
    { sku: 'plan.m', name: 'Medium', price_month: '4.490', recommended: true, shape: { vcpu: 2, memory_gb: 4, disk_gb: 50 } },
    { sku: 'plan.xl', name: 'XL', price_month: '13.990' },
  ],
  features: [],
};

test('maps the offer packages to the plans the console shows', () => {
  const plans = plansFromOffer(offer);
  assert.deepEqual(plans, [
    { id: 's', sku: 'plan.s', name: 'S', price_minor: 2490, currency: 'OMR', shape: { vcpu: 1, memory_gb: 2, disk_gb: 25, vcpu_guaranteed: 0.17, memory_gb_guaranteed: 0.67 } },
    { id: 'm', sku: 'plan.m', name: 'Medium', price_minor: 4490, currency: 'OMR', shape: { vcpu: 2, memory_gb: 4, disk_gb: 50 } },
    { id: 'xl', sku: 'plan.xl', name: 'XL', price_minor: 13990, currency: 'OMR', shape: {} },
  ]);
});

test('a price is in thousandths of the unit, also in a currency with two decimals', () => {
  const dollars = { currency: 'USD', currency_decimals: 2, packages: [{ sku: 'plan.s', name: 'S', price_month: '13.99' }] };
  assert.deepEqual(plansFromOffer(dollars).map(p => [p.price_minor, p.currency]), [[13990, 'USD']]);
});

test('a document that is not an offer yields no plans', () => {
  assert.deepEqual(plansFromOffer(null), []);
  assert.deepEqual(plansFromOffer({ error: 'offer-unavailable' }), []);
  assert.deepEqual(plansFromOffer([offer]), []);
  // Without currency_decimals, or with a fractional one, no price is readable, so no plan is shown.
  assert.deepEqual(plansFromOffer({ ...offer, currency_decimals: undefined }), []);
  assert.deepEqual(plansFromOffer({ ...offer, currency_decimals: 2.5 }), []);
});

test('a package the contract refuses is left out', () => {
  const refused = [
    null,
    'plan.s',
    { name: 'No sku', price_month: '1.000' },
    { sku: 'plan.l', price_month: '9.990' },
    { sku: 'addon.backup', name: 'Backup', price_month: '1.000' },
    { sku: ' plan.s', name: 'Padded sku', price_month: '1.000' },
    { sku: 'plan.', name: 'No id', price_month: '1.000' },
    { sku: 'plan.bad', name: 'Bad price', price_month: '1.2345' },
  ];
  assert.deepEqual(plansFromOffer({ ...offer, packages: refused }), []);
});

test('a shape quantity that is not a plain finite number is left out', () => {
  const pkg = {
    sku: 'plan.s', name: 'S', price_month: '2.490',
    shape: { vcpu: '2', memory_gb: 'lots', disk_gb: Infinity, vcpu_guaranteed: '1e3', memory_gb_guaranteed: ' 1' },
  };
  assert.deepEqual(plansFromOffer({ ...offer, packages: [pkg] })[0].shape, { vcpu: 2 });
});

test('prices are parsed exactly at the currency minor unit', () => {
  assert.equal(parseMinor('4.490', 3), 4490);
  assert.equal(parseMinor('0.1', 3), 100);
  assert.equal(parseMinor('12', 3), 12000);
  assert.equal(parseMinor('9.99', 2), 999);
  assert.equal(parseMinor('5', 0), 5);
  assert.equal(parseMinor('1.2345', 3), null);
  assert.equal(parseMinor('-1.000', 3), null);
  assert.equal(parseMinor('1e3', 3), null);
  assert.equal(parseMinor(' 4.490', 3), null);
  assert.equal(parseMinor(4.49, 3), null);
  assert.equal(parseMinor('4.490', -1), null);
  assert.equal(parseMinor('4', -1), null);
  assert.equal(parseMinor('4.49', 1.5), null);
});

test('a plan id names its package the way billing maps it', () => {
  const plans = plansFromOffer(offer);
  assert.equal(planFor(plans, 'm')?.name, 'Medium');
  assert.equal(planFor(plans, ' XL ')?.name, 'XL');
  assert.equal(planFor(plans, 'plan.s'), undefined);
  assert.equal(planFor(plans, 'backup'), undefined);
  assert.equal(planFor(plans, ''), undefined);
  assert.equal(planFor(plans, undefined), undefined);
});

test('a package sku decides the plan before the plan id, as billing prices an order', () => {
  const plans = plansFromOffer(offer);
  // A storefront purchase: plan_id is the catalog's plan uuid, package_sku names the package.
  assert.equal(planFor(plans, '0b7c2f4e-9a51-4c3d-8e2f-61d0a9b4c7e3', 'plan.m')?.name, 'Medium');
  // The sku is matched exactly and, once given, the plan id is not tried.
  assert.equal(planFor(plans, 'm', 'PLAN.M'), undefined);
  assert.equal(planFor(plans, 'm', 'plan.zz'), undefined);
  // Without a sku the plan id decides.
  assert.equal(planFor(plans, 'xl', '')?.name, 'XL');
  assert.equal(planFor(plans, 'xl', null)?.name, 'XL');
});

test('the plan of an Organization is shown once its order is settled', () => {
  const plans = plansFromOffer(offer);
  const org = { plan_id: 'm', package_sku: 'plan.m' };
  assert.equal(planLabel(plans, { ...org, status: 'pending_payment' }), '');
  assert.equal(orderSettled({ ...org, status: 'pending_payment' }), false);
  for (const status of ['provisioning', 'active', 'failed', 'suspended']) {
    assert.equal(planLabel(plans, { ...org, status }), 'Medium');
  }
  assert.equal(planLabel([], { ...org, status: 'active' }), 'PLAN.M');
  assert.equal(planLabel(plans, { status: 'active' }), '');
});
