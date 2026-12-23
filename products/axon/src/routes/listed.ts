// What an organization keeps of one kind, and the list of it: the store knows only ids, so each kind
// has one more value there, with an entry for each kept object, the oldest first.
import type { ResponseStore } from "../store.js";
import { bad, type Json } from "./shared.js";

/** The longest list, in characters: it is read and written whole. The oldest entries leave it first, and are still found by their id. */
export const MAX_LIST = 1024 * 1024;

export class Listed<T extends { id: string }> {
  /** The last change of each organization: the next one waits for it, so that none is lost and nothing deleted comes back. */
  private last = new Map<string, Promise<unknown>>();
  private name: string;

  constructor(private store: ResponseStore, kind: string) {
    this.name = `list-${kind}`;
  }

  /** The entries whose object is still there. */
  async all(organization: string): Promise<T[]> {
    return (await this.read(organization)).filter((e) => this.store.has(organization, e.id));
  }

  /** The value of an object. The list is used with it, so it lives as long as what it lists. */
  async get(organization: string, id: string): Promise<string | undefined> {
    const value = await this.store.get(organization, id);
    if (value !== undefined) await this.store.touch(organization, this.name);
    return value;
  }

  /** Keeps an object; false when the store has no room for it. */
  keep(organization: string, entry: T, value: string): Promise<boolean> {
    return this.alone(organization, async () => {
      await this.store.put(organization, entry.id, value);
      if (!this.store.has(organization, entry.id)) return false;
      await this.write(organization, [...(await this.all(organization)), entry]);
      return true;
    });
  }

  /** Gives an object another value and entry, from its present value; undefined when there is none. */
  change<R extends { entry: T; value: string }>(organization: string, id: string, to: (value: string) => R): Promise<R | undefined> {
    return this.alone(organization, async () => {
      const value = await this.store.get(organization, id);
      if (value === undefined) return undefined;
      const next = to(value);
      await this.store.put(organization, id, next.value);
      await this.write(organization, (await this.all(organization)).map((e) => (e.id === id ? next.entry : e)));
      return next;
    });
  }

  remove(organization: string, id: string): Promise<boolean> {
    return this.alone(organization, async () => {
      const there = await this.store.delete(organization, id);
      if (there) await this.write(organization, await this.all(organization));
      return there;
    });
  }

  private async read(organization: string): Promise<T[]> {
    const value = await this.store.get(organization, this.name);
    try {
      return value === undefined ? [] : (JSON.parse(value) as T[]);
    } catch {
      // A file cut short by a crash counts as lost.
      return [];
    }
  }

  private async write(organization: string, entries: T[]): Promise<void> {
    const texts = entries.map((e) => JSON.stringify(e));
    let size = texts.reduce((n, t) => n + t.length + 1, 0);
    let first = 0;
    while (size > MAX_LIST && first < texts.length) size -= texts[first++].length + 1;
    await this.store.put(organization, this.name, `[${texts.slice(first).join(",")}]`);
  }

  private alone<R>(organization: string, work: () => Promise<R>): Promise<R> {
    const next = (this.last.get(organization) ?? Promise.resolve()).then(work);
    const settled: Promise<unknown> = next.catch(() => undefined).then(() => {
      if (this.last.get(organization) === settled) this.last.delete(organization);
    });
    this.last.set(organization, settled);
    return next;
  }
}

export interface PageRules { limit: number; max: number; order: "asc" | "desc" }

/** One page as OpenAI cuts it. `load` gives the object of an entry, or undefined for one that is passed over: not asked for, or gone since. */
export async function pageOf<T extends { id: string }>(entries: T[], query: Json, rules: PageRules, load: (entry: T) => Promise<Json | undefined>): Promise<Json> {
  const order = query.order ?? rules.order;
  if (order !== "asc" && order !== "desc") throw bad("Invalid value for 'order': supported values are 'asc' and 'desc'.", "order");
  const limit = query.limit === undefined ? rules.limit : Number(query.limit);
  if (!Number.isInteger(limit) || limit < 1 || limit > rules.max) throw bad(`Invalid 'limit': expected an integer from 1 to ${rules.max}.`, "limit");
  const all = order === "desc" ? [...entries].reverse() : entries;
  let i = 0;
  if (query.after !== undefined) {
    i = all.findIndex((e) => e.id === query.after) + 1;
    if (i === 0) throw bad("Invalid 'after': no such object.", "after");
  }
  const data: Json[] = [];
  // One more than asked for tells whether there is more.
  for (; i < all.length && data.length <= limit; i++) {
    const found = await load(all[i]);
    if (found) data.push(found);
  }
  const has_more = data.length > limit;
  if (has_more) data.pop();
  return { object: "list", data, first_id: data[0]?.id ?? null, last_id: data.at(-1)?.id ?? null, has_more };
}
