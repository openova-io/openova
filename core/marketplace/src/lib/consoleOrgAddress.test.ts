import { readdirSync, readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { describe, expect, it } from 'vitest';
import { appAddress, orgAddress } from '../../../console/src/lib/orgAddress';

// BSS-604: the Organization console shows and opens the address that was sold.
// The console tree has no test runner of its own; its shared code is tested
// here, like orgStream.
describe('the address in the Organization console', () => {
  it('is the domain the Organization was sold, whatever host the console runs on', () => {
    const org = { slug: 'acme', subdomain: 'acme', parent_domain: 'two.example' };
    expect(orgAddress(org, 'console.acme.one.example')).toBe('acme.two.example');
    expect(appAddress(org, 'blog', 'console.acme.one.example')).toBe('https://acme.two.example/blog');
  });

  it('follows the subdomain when it differs from the slug', () => {
    expect(orgAddress({ slug: 'acme', subdomain: 'shop', parent_domain: 'one.example' }, '')).toBe('shop.one.example');
  });

  it('comes from the console\'s own host for a record without the domain', () => {
    expect(orgAddress({ slug: 'acme' }, 'console.acme.one.example')).toBe('acme.one.example');
  });

  it('is unknown, never guessed, when neither names it', () => {
    expect(orgAddress({ slug: 'acme' }, 'console.one.example')).toBeNull();
    expect(orgAddress({ slug: 'acme' }, 'console.other.one.example')).toBeNull();
    expect(orgAddress({ slug: 'acme' }, '')).toBeNull();
    expect(appAddress({ slug: 'acme' }, 'blog', 'localhost')).toBeNull();
  });

  it('is never a slug with a fixed domain behind it, on any page', () => {
    const pages = resolve(process.cwd(), '../console/src/components');
    const fixed = readdirSync(pages)
      .filter((f) => f.endsWith('.svelte'))
      .filter((f) => /(slug\}|>)\.[a-z0-9-]+\.[a-z]{2,}\b/.test(readFileSync(join(pages, f), 'utf8')));
    expect(fixed).toEqual([]);
  });
});
