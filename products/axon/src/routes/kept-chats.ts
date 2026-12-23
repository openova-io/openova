// Chat completions made with `store: true`: read, listed, given other metadata, and deleted.
import type { FastifyInstance, FastifyRequest } from "fastify";
import { HttpError } from "../core.js";
import type { ResponseStore } from "../store.js";
import { Listed, pageOf } from "./listed.js";
import { bad, bodyOf, type Json, metadataOf, organizationOf } from "./shared.js";

interface Kept { completion: Json & { id: string }; messages: Json[] }
/** What the list is searched by. */
interface Entry { id: string; model: unknown; metadata: Json }

const CHAT_ID = /^chatcmpl-[0-9a-f]{32}$/;

/** Of the request, told with the completion. */
const TOLD = ["tools", "tool_choice", "response_format", "seed", "temperature", "top_p", "presence_penalty", "frequency_penalty"];

export class KeptChats {
  private list: Listed<Entry>;

  constructor(private store: ResponseStore) {
    this.list = new Listed(store, "chats");
  }

  /** `messages` as JSON, taken before the request was worked on. */
  async keep(request: FastifyRequest, body: Json, messages: string, completion: Json & { id: string }): Promise<void> {
    const organization = organizationOf(request);
    const metadata = metadataOf(body.metadata);
    const told = Object.fromEntries(TOLD.map((f) => [f, body[f] ?? null]));
    const kept: Kept = { completion: { ...completion, request_id: request.id, ...told, input_user: body.user ?? null, metadata }, messages: JSON.parse(messages) };
    await this.store.put(organization, completion.id, JSON.stringify(kept));
    await this.list.add(organization, { id: completion.id, model: completion.model, metadata });
  }

  async load(organization: string, id: string): Promise<Kept | undefined> {
    const value = CHAT_ID.test(id) ? await this.store.get(organization, id) : undefined;
    try {
      return value === undefined ? undefined : (JSON.parse(value) as Kept);
    } catch {
      // A file cut short by a crash counts as lost.
      return undefined;
    }
  }

  async find(request: FastifyRequest): Promise<Kept> {
    const { id } = request.params as { id: string };
    const kept = await this.load(organizationOf(request), id);
    if (!kept) throw new HttpError(404, "chat_completion_not_found", `Chat completion with id '${id.slice(0, 100)}' not found. Only completions made with 'store' set to true are kept.`);
    return kept;
  }

  /** The kept completions that fit the query, the oldest first. */
  async page(request: FastifyRequest): Promise<Json> {
    const organization = organizationOf(request);
    const query = request.query as Json;
    const wanted = Object.entries(query).flatMap(([key, value]) => {
      const name = /^metadata\[(.*)\]$/.exec(key)?.[1];
      return name === undefined ? [] : [[name, value] as const];
    });
    const fits = (e: Entry) => (query.model === undefined || e.model === query.model) && wanted.every(([k, v]) => Object.hasOwn(e.metadata, k) && e.metadata[k] === v);
    const entries = (await this.list.all(organization)).filter(fits);
    return pageOf(entries, query, { limit: 20, max: 100, order: "asc" }, async (e) => (await this.load(organization, e.id))?.completion);
  }

  async change(request: FastifyRequest): Promise<Json> {
    const kept = await this.find(request);
    const { metadata } = bodyOf(request);
    if (metadata === undefined) throw bad("Missing required parameter: 'metadata'.", "metadata");
    kept.completion.metadata = metadataOf(metadata);
    const organization = organizationOf(request);
    const { id, model } = kept.completion;
    await this.store.put(organization, id, JSON.stringify(kept));
    await this.list.replace(organization, { id, model, metadata: kept.completion.metadata as Json });
    return kept.completion;
  }

  async remove(request: FastifyRequest): Promise<Json> {
    const { id } = (await this.find(request)).completion;
    const organization = organizationOf(request);
    await this.store.delete(organization, id);
    await this.list.remove(organization, new Set([id]));
    return { object: "chat.completion.deleted", id, deleted: true };
  }

  async messages(request: FastifyRequest): Promise<Json> {
    const { completion, messages } = await this.find(request);
    const all = messages.map((m, i) => ({
      ...m,
      id: `${completion.id}-${i}`,
      name: m.name ?? null,
      content: typeof m.content === "string" ? m.content : null,
      content_parts: Array.isArray(m.content) ? m.content : null,
    }));
    return pageOf(all, request.query as Json, { limit: 20, max: 100, order: "asc" }, async (m) => m);
  }
}

export function keptChatsRoute(app: FastifyInstance, kept: KeptChats): void {
  app.get("/v1/chat/completions", (request) => kept.page(request));
  app.get("/v1/chat/completions/:id", async (request) => (await kept.find(request)).completion);
  app.post("/v1/chat/completions/:id", (request) => kept.change(request));
  app.delete("/v1/chat/completions/:id", (request) => kept.remove(request));
  app.get("/v1/chat/completions/:id/messages", (request) => kept.messages(request));
}
