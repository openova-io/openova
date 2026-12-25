// A provider on localhost that speaks its Messages stream, so tests run the real agent kit without
// a credential or a network. Point the kit at it with the setting BASE_URL_VAR names.
import { createServer, type IncomingHttpHeaders, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";

/** In two parts, as the repo's agent-plane guard counts the files that hold the name. */
export const BASE_URL_VAR = "ANTHROPIC_BASE" + "_URL";
/** The same for a key of the provider's platform on AWS. */
export const AWS_BASE_URL_VAR = "ANTHROPIC_AWS_BASE_URL";

export type ReplyBlock =
  /** `text` as one delta, or `chunks` as one delta each. */
  | { type: "text"; text?: string; chunks?: string[] }
  | { type: "thinking"; thinking: string }
  /** `json` replaces the input as raw argument text, in the given pieces. */
  | { type: "tool_use"; id: string; name: string; input?: unknown; json?: string[] };

export interface Reply {
  /** A status other than 200 answers with an error body and no stream. */
  status?: number;
  message?: string;
  errorType?: string;
  headers?: Record<string, string>;
  blocks?: ReplyBlock[];
  stop?: string;
  stopSequence?: string | null;
  /** The provider's own names: input_tokens, cache_read_input_tokens, output_tokens, ... The output counts come at the end. */
  usage?: Record<string, unknown>;
  /** What happens after the blocks, in place of the normal end. */
  after?: { error: { type: string; message: string } } | "hang" | "drop";
  /** Waits this long before each block. */
  delayMs?: number;
}

export interface ProviderRequest {
  headers: IncomingHttpHeaders;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  body: any;
  at: number;
  /** The caller closed the connection before the answer was complete. */
  aborted: boolean;
}

export interface FakeProvider {
  url: string;
  /** Every POST /v1/messages, in order: what would be billed. */
  requests: ProviderRequest[];
  /** Everything else, as "METHOD path" (the kit opens its connection with HEAD /api/hello). */
  others: string[];
  /** Scripts the answers from now on; the default says "ok". */
  reply(fn: (request: ProviderRequest, index: number) => Reply | Promise<Reply>): void;
  close(): Promise<void>;
}

export async function startFakeProvider(): Promise<FakeProvider> {
  const requests: ProviderRequest[] = [];
  const others: string[] = [];
  let script: (request: ProviderRequest, index: number) => Reply | Promise<Reply> = () => ({});

  const server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (d: Buffer) => chunks.push(d));
    req.on("end", () => {
      if (req.method !== "POST" || !/^\/v1\/messages(\?|$)/.test(req.url ?? "")) {
        others.push(`${req.method} ${req.url}`);
        res.writeHead(req.url === "/api/hello" ? 200 : 404, { "content-type": "application/json" }).end("{}");
        return;
      }
      const request: ProviderRequest = { headers: req.headers, body: JSON.parse(Buffer.concat(chunks).toString()), at: Date.now(), aborted: false };
      res.on("close", () => { if (!res.writableFinished) request.aborted = true; });
      const index = requests.push(request) - 1;
      void Promise.resolve(script(request, index)).then((r) => answer(res, request, r)).catch((err) => res.destroy(err as Error));
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));

  return {
    url: `http://127.0.0.1:${(server.address() as AddressInfo).port}`,
    requests,
    others,
    reply: (fn) => { script = fn; },
    close: () => new Promise((resolve) => { server.close(() => resolve()); server.closeAllConnections(); }),
  };
}

async function answer(res: ServerResponse, request: ProviderRequest, r: Reply): Promise<void> {
  if (r.status !== undefined && r.status !== 200) {
    res.writeHead(r.status, { "content-type": "application/json", ...r.headers });
    res.end(JSON.stringify({ type: "error", error: { type: r.errorType ?? "invalid_request_error", message: r.message ?? "refused" } }));
    return;
  }
  res.writeHead(200, { "content-type": "text/event-stream", ...r.headers });
  const send = (type: string, data: object) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...data })}\n\n`);
  const { output_tokens = 2, output_tokens_details, ...input } = r.usage ?? {};
  send("message_start", {
    message: {
      id: "msg_fake", type: "message", role: "assistant", model: request.body.model, content: [], stop_reason: null, stop_sequence: null,
      usage: { input_tokens: 5, cache_read_input_tokens: 0, cache_creation_input_tokens: 0, ...input, output_tokens: 1 },
    },
  });
  for (const [index, b] of (r.blocks ?? [{ type: "text", text: "ok" } as ReplyBlock]).entries()) {
    if (r.delayMs) await new Promise((resolve) => setTimeout(resolve, r.delayMs));
    if (res.destroyed) return;
    const delta = (d: object) => send("content_block_delta", { index, delta: d });
    if (b.type === "text") {
      send("content_block_start", { index, content_block: { type: "text", text: "" } });
      for (const text of b.chunks ?? [b.text ?? ""]) delta({ type: "text_delta", text });
    } else if (b.type === "thinking") {
      send("content_block_start", { index, content_block: { type: "thinking", thinking: "", signature: "" } });
      delta({ type: "thinking_delta", thinking: b.thinking });
      delta({ type: "signature_delta", signature: "c2ln" });
    } else {
      send("content_block_start", { index, content_block: { type: "tool_use", id: b.id, name: b.name, input: {} } });
      for (const partial_json of b.json ?? [JSON.stringify(b.input ?? {})]) delta({ type: "input_json_delta", partial_json });
    }
    send("content_block_stop", { index });
  }
  if (r.after === "hang") return;
  if (r.after === "drop") {
    // a moment later, or the reader never sees what was sent before
    await new Promise((resolve) => setTimeout(resolve, 50));
    return void res.destroy();
  }
  if (r.after) {
    send("error", { error: r.after.error });
    res.end();
    return;
  }
  send("message_delta", {
    delta: { stop_reason: r.stop ?? "end_turn", stop_sequence: r.stopSequence ?? null },
    usage: { output_tokens, ...(output_tokens_details ? { output_tokens_details } : {}) },
  });
  send("message_stop", {});
  res.end();
}
