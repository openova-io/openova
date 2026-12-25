// Chat completions made with `store: true`: read, listed, given other metadata, and deleted.
import type { FastifyInstance, FastifyRequest } from "fastify";
import { HttpError } from "../core.js";
import { costOf } from "../json.js";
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

  constructor(store: ResponseStore) {
    this.list = new Listed(store, "chats");
  }

  /** `messages` as JSON, taken before the request was worked on. */
  async keep(request: FastifyRequest, body: Json, messages: string, completion: Json & { id: string }): Promise<void> {
    const organization = organizationOf(request);
    const metadata = metadataOf(body.metadata);
    const told = Object.fromEntries(TOLD.map((f) => [f, body[f] ?? null]));
    const kept: Kept = { completion: { ...completion, request_id: request.id, ...told, input_user: body.user ?? null, metadata }, messages: JSON.parse(messages) };
    await this.list.keep(organization, { id: completion.id, model: completion.model, metadata }, JSON.stringify(kept));
  }

  /** `held`: what the request has counted already for the ones before, of which it holds none any more. */
  private async load(request: FastifyRequest, id: string, held = 0): Promise<(Kept & { size: number }) | undefined> {
    const value = CHAT_ID.test(id) ? await this.list.get(organizationOf(request), id) : undefined;
    const size = value === undefined ? 0 : value.length + costOf(value);
    if (size > held) request.reserve(size - held);
    try {
      return value === undefined ? undefined : { ...(JSON.parse(value) as Kept), size };
    } catch {
      // A file cut short by a crash counts as lost.
      return undefined;
    }
  }

  async find(request: FastifyRequest): Promise<Kept> {
    const { id } = request.params as { id: string };
    const kept = await this.load(request, id);
    if (!kept) throw this.missing(id);
    return kept;
  }

  private missing(id: string): HttpError {
    return new HttpError(404, "chat_completion_not_found", `Chat completion with id '${id.slice(0, 100)}' not found. Only completions made with 'store' set to true are kept.`);
  }

  /** The kept completions that fit the query, the oldest first. */
  async page(request: FastifyRequest): Promise<Json> {
    const query = request.query as Json;
    const wanted = Object.entries(query).flatMap(([key, value]) => {
      const name = /^metadata\[(.*)\]$/.exec(key)?.[1];
      return name === undefined ? [] : [[name, value] as const];
    });
    const fits = (e: Entry) => (query.model === undefined || e.model === query.model) && wanted.every(([k, v]) => Object.hasOwn(e.metadata, k) && e.metadata[k] === v);
    let held = 0;
    return pageOf(await this.list.all(organizationOf(request)), query, { limit: 20, max: 100, order: "asc" }, async (e) => {
      const kept = fits(e) ? await this.load(request, e.id, held) : undefined;
      if (!kept) return undefined;
      held = Math.max(held, kept.size);
      request.reserve(costOf(JSON.stringify(kept.completion)));
      return kept.completion;
    });
  }

  async change(request: FastifyRequest): Promise<Json> {
    const { id } = (await this.find(request)).completion;
    const { metadata: given } = bodyOf(request);
    if (given === undefined) throw bad("Missing required parameter: 'metadata'.", "metadata");
    const metadata = metadataOf(given);
    const changed = await this.list.change(organizationOf(request), id, (value) => {
      const kept = JSON.parse(value) as Kept;
      const completion: Kept["completion"] = { ...kept.completion, metadata };
      return { completion, entry: { id, model: completion.model, metadata }, value: JSON.stringify({ ...kept, completion }) };
    });
    if (!changed) throw this.missing(id);
    return changed.completion;
  }

  async remove(request: FastifyRequest): Promise<Json> {
    const { id } = (await this.find(request)).completion;
    if (!(await this.list.remove(organizationOf(request), id))) throw this.missing(id);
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
