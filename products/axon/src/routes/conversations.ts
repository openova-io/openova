// The Conversations API: a named list of items that a response continues and is added to.
import type { FastifyInstance, FastifyRequest } from "fastify";
import { HttpError } from "../core.js";
import type { ResponseStore } from "../store.js";
import { MAX_BODY_BYTES } from "../translate.js";
import { costOf } from "../json.js";
import { CONVERSATION_ID, inputItem, isCall, isOutput, type Item, itemId, newOwner, type Reserve, sinceWhole } from "./items.js";
import { pageOf } from "./listed.js";
import { bad, bodyOf, type Json, metadataOf, nowSeconds, organizationOf } from "./shared.js";

/** As the store keeps it. `made`: how many item ids it has given out. */
export interface Conversation { head: Json & { id: string }; made: number; items: Item[] }

const MAX_NEW_ITEMS = 20;

export const noConversation = (id: string, param: string | null = null) => new HttpError(404, "conversation_not_found", `Conversation with id '${id.slice(0, 100)}' not found.`, undefined, param);
const noItem = (id: string) => new HttpError(404, "item_not_found", `Item with id '${id.slice(0, 100)}' not found in this conversation.`);

export class Conversations {
  /** The last change under way of each conversation. */
  private last = new Map<string, Promise<unknown>>();

  constructor(private store: ResponseStore) {}

  async get(organization: string, id: string, reserve: Reserve = () => {}): Promise<Conversation | undefined> {
    const value = CONVERSATION_ID.test(id) ? await this.store.get(organization, id) : undefined;
    if (value === undefined) return undefined;
    reserve(costOf(value));
    try {
      return JSON.parse(value) as Conversation;
    } catch {
      // A file cut short by a crash counts as lost.
      return undefined;
    }
  }

  put(organization: string, c: Conversation): Promise<void> {
    return this.store.put(organization, c.head.id, JSON.stringify(c));
  }

  /** One change after the other, each on what the one before left: none is lost. Undefined when there is no such conversation. */
  change<T>(organization: string, id: string, by: (c: Conversation) => T, reserve?: Reserve): Promise<T | undefined> {
    return this.alone(organization, id, async () => {
      const c = await this.get(organization, id, reserve);
      if (!c) return undefined;
      const result = by(c);
      await this.put(organization, c);
      return result;
    });
  }

  /** In turn with the changes: one that was under way does not bring the conversation back. */
  delete(organization: string, id: string): Promise<boolean> {
    return this.alone(organization, id, async () => CONVERSATION_ID.test(id) && (await this.store.delete(organization, id)));
  }

  private async alone<T>(organization: string, id: string, work: () => Promise<T>): Promise<T> {
    const key = `${organization}\0${id}`;
    const before = this.last.get(key);
    const mine = (async () => {
      await before?.catch(() => {});
      return work();
    })();
    this.last.set(key, mine);
    try {
      return await mine;
    } finally {
      if (this.last.get(key) === mine) this.last.delete(key);
    }
  }
}

/** Adds the items of a finished turn, all that the model has seen: one whose id is taken gets another. */
export function append(c: Conversation, items: Item[]): void {
  const known = new Set(c.items.map((i) => i.id));
  /** By call id, the calls without an output. */
  const open = new Map<unknown, number>();
  const count = (item: Item) => {
    if (isCall(item)) open.set(item.call_id, (open.get(item.call_id) ?? 0) + 1);
    else if (isOutput(item)) open.set(item.call_id, (open.get(item.call_id) ?? 0) - 1);
  };
  c.items.forEach(count);
  for (const item of items) {
    // Two turns at once may bring the same output, but there is one call for it.
    if (isOutput(item) && (open.get(item.call_id) ?? 0) < 1) continue;
    count(item);
    const own = known.has(item.id) ? { ...item, id: itemId(c.head.id, item.type, c.made++) } : item;
    known.add(own.id);
    c.items.push(own);
  }
}

/** The caller's own items: all of them are new, or none is added. */
function add(c: Conversation, value: unknown, reserve: Reserve): Item[] {
  if (!Array.isArray(value)) throw bad("Invalid type for 'items': expected an array of items.", "items");
  if (value.length > MAX_NEW_ITEMS) throw bad(`Invalid 'items': at most ${MAX_NEW_ITEMS} at a time.`, "items");
  const known = new Set(c.items.map((i) => i.id));
  const items = value.map((raw, i) => {
    const param = `items[${i}]`;
    const item = inputItem(raw, param, (type) => itemId(c.head.id, type, c.made++), reserve);
    if (item.type === "item_reference") throw bad("An item reference cannot be added to a conversation.", param);
    if (known.has(item.id)) throw bad(`The item '${item.id.slice(0, 100)}' is already in the conversation.`, param);
    known.add(item.id);
    return item;
  });
  c.items.push(...items);
  if (JSON.stringify(sinceWhole(c.items)).length > MAX_BODY_BYTES) throw bad("The conversation is too long.", "items", "context_length_exceeded");
  return items;
}

export async function conversationsRoute(app: FastifyInstance, conversations: Conversations): Promise<void> {
  const idOf = (request: FastifyRequest) => (request.params as { id: string }).id;
  const found = async (request: FastifyRequest): Promise<Conversation> => {
    const c = await conversations.get(organizationOf(request), idOf(request), (n) => request.reserve(n));
    if (!c) throw noConversation(idOf(request));
    return c;
  };
  const change = async <T>(request: FastifyRequest, by: (c: Conversation) => T): Promise<T> => {
    const result = await conversations.change(organizationOf(request), idOf(request), by, (n) => request.reserve(n));
    if (result === undefined) throw noConversation(idOf(request));
    return result;
  };

  app.post("/v1/conversations", { bodyLimit: MAX_BODY_BYTES }, async (request) => {
    // every field is optional, and so is the body
    const body = request.body === undefined ? {} : bodyOf(request);
    const id = newOwner("conv");
    const c: Conversation = { head: { id, object: "conversation", created_at: nowSeconds(), metadata: metadataOf(body.metadata) }, made: 0, items: [] };
    add(c, body.items ?? [], (n) => request.reserve(n));
    await conversations.put(organizationOf(request), c);
    return c.head;
  });

  app.get("/v1/conversations/:id", async (request) => (await found(request)).head);

  app.post("/v1/conversations/:id", async (request) => {
    const body = bodyOf(request);
    if (body.metadata === undefined) throw bad("Missing required parameter: 'metadata'.", "metadata");
    const metadata = metadataOf(body.metadata);
    return change(request, (c) => (c.head = { ...c.head, metadata }));
  });

  app.delete("/v1/conversations/:id", async (request) => {
    const id = idOf(request);
    if (!(await conversations.delete(organizationOf(request), id))) throw noConversation(id);
    return { id, object: "conversation.deleted", deleted: true };
  });

  app.get("/v1/conversations/:id/items", async (request) => {
    const query = request.query as Json;
    const { items } = await found(request);
    if (query.after !== undefined && !items.some((i) => i.id === query.after)) throw noItem(String(query.after));
    return pageOf(items, query, { limit: 20, max: 100, order: "desc" }, async (i) => i);
  });

  app.post("/v1/conversations/:id/items", { bodyLimit: MAX_BODY_BYTES }, async (request) => {
    const { items } = bodyOf(request);
    const data = await change(request, (c) => add(c, items, (n) => request.reserve(n)));
    return { object: "list", data, first_id: data[0]?.id ?? null, last_id: data.at(-1)?.id ?? null, has_more: false };
  });

  app.get("/v1/conversations/:id/items/:item", async (request) => {
    const { item } = request.params as { item: string };
    const target = (await found(request)).items.find((i) => i.id === item);
    if (!target) throw noItem(item);
    return target;
  });

  app.delete("/v1/conversations/:id/items/:item", async (request) => {
    const { item } = request.params as { item: string };
    return change(request, (c) => {
      const at = c.items.findIndex((i) => i.id === item);
      if (at < 0) throw noItem(item);
      c.items.splice(at, 1);
      return c.head;
    });
  });
}
