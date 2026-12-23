// Lists of what an organization keeps: the store knows only ids, so each kind has one more value
// there, with an entry for each kept object, the oldest first.
import type { ResponseStore } from "../store.js";
import { bad, type Json } from "./shared.js";

/** Entries of one list; the oldest leave it first, and are still found by their id. */
export const MAX_LISTED = 10_000;

export class Listed<T extends { id: string }> {
  /** The last change of each organization's list: the next one waits for it, so that none is lost. */
  private last = new Map<string, Promise<void>>();

  constructor(private store: ResponseStore, private kind: string) {}

  async all(organization: string): Promise<T[]> {
    const value = await this.store.get(organization, `list-${this.kind}`);
    try {
      return value === undefined ? [] : (JSON.parse(value) as T[]);
    } catch {
      // A file cut short by a crash counts as lost.
      return [];
    }
  }

  add(organization: string, entry: T): Promise<void> {
    return this.change(organization, (list) => [...list.filter((e) => e.id !== entry.id), entry].slice(-MAX_LISTED));
  }

  replace(organization: string, entry: T): Promise<void> {
    return this.change(organization, (list) => list.map((e) => (e.id === entry.id ? entry : e)));
  }

  remove(organization: string, ids: ReadonlySet<string>): Promise<void> {
    return this.change(organization, (list) => list.filter((e) => !ids.has(e.id)));
  }

  private change(organization: string, to: (list: T[]) => T[]): Promise<void> {
    const before = this.last.get(organization) ?? Promise.resolve();
    const next = before.then(async () => this.store.put(organization, `list-${this.kind}`, JSON.stringify(to(await this.all(organization)))));
    const settled = next.catch(() => undefined).then(() => {
      if (this.last.get(organization) === settled) this.last.delete(organization);
    });
    this.last.set(organization, settled);
    return next;
  }
}

export interface PageRules { limit: number; max: number; order: "asc" | "desc" }

/** One page as OpenAI cuts it. `load` gives the object of an entry; one the store has dropped since is passed over. */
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
