// currency.test.ts — the storefront's money formatter on the package prices
// (#6971).
//
// The offer prices packages in baisa. The packages cost 2.490 / 4.490 /
// 7.990 / 13.990 OMR — three decimals that a formatter rounding to whole OMR
// would mangle.

import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

import { formatMoney, formatOMR } from './currency';

describe('formatOMR — the order summary label', () => {
  it('renders each package price with three decimals from baisa', () => {
    expect(formatOMR(2490)).toBe('OMR 2.490');
    expect(formatOMR(4490)).toBe('OMR 4.490');
    expect(formatOMR(7990)).toBe('OMR 7.990');
    expect(formatOMR(13990)).toBe('OMR 13.990');
    expect(formatOMR(0)).toBe('OMR 0.000');
  });

  it('never drops the sub-OMR part (the pre-#6971 whole-OMR rounding)', () => {
    expect(formatOMR(2490)).not.toBe('OMR 2');
    expect(formatOMR(2490)).not.toBe('OMR 2.49');
  });

  it('formatMoney names the currency it is given', () => {
    expect(formatMoney(4490, 'USD')).toBe('USD 4.49');
    expect(formatMoney(-4490, 'USD')).toBe('-USD 4.49');
    expect(formatMoney(4490, 'USD', { signed: true })).toBe('+USD 4.49');
    expect(formatOMR(-4490)).toBe('-OMR 4.490');
  });

  it('shows the decimals of the currency and rounds no amount to them', () => {
    expect(formatMoney(13995, 'USD')).toBe('USD 13.995');
    expect(formatMoney(5000, 'JPY')).toBe('JPY 5');
    expect(formatMoney(1234567890, 'USD')).toBe('USD 1234567.89');
    expect(formatMoney(4490, 'not a code')).toBe('not a code 4.490');
  });
});

// The storefront reads its plans and add-ons from the offer only: its code
// has no reader of the catalog's plan or add-on lists left.
describe('the storefront reads no catalog plan or add-on list', () => {
  const api = readFileSync(join(__dirname, 'api.ts'), 'utf8');

  it('api.ts has no plan or add-on catalog reader', () => {
    expect(api).not.toMatch(/catalog\/(?:plans|addons)/);
    expect(api).not.toMatch(/export const (?:getPlans|getAddons)\b/);
    expect(api).not.toMatch(/export interface Plan\b/);
  });
});

// #7909 — the built-in plan deck (PlanStep.svelte) and its hard-coded fallback
// ladder are gone: the storefront offers only what the engine publishes, so no
// component may carry a plan list of its own.
describe('no component carries a built-in plan list', () => {
  it('PlanStep and its fallback ladder are gone', () => {
    expect(existsSync(join(__dirname, '..', 'components', 'PlanStep.svelte'))).toBe(false);
    for (const file of readdirSync(join(__dirname, '..', 'components'))) {
      const src = readFileSync(join(__dirname, '..', 'components', file), 'utf8');
      expect(src, file).not.toMatch(/monthly_price:\s*(2490|4490|7990|13990)/);
      expect(src, file).not.toMatch(/capsByName|capRows/);
      expect(src, file).not.toMatch(/catalog\/(?:plans|addons)/);
    }
  });
});
