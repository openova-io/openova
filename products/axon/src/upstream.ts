// The provider behind Axon: one child process of the agent kit per run, killed after its one
// request. This is the only file that imports the kit and knows its habits.
import { spawn, type ChildProcess } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { startup } from "@anthropic-ai/claude-agent-sdk";
import type { Options, Query, SDKMessage, SDKRateLimitInfo, SDKUserMessage, WarmQuery } from "@anthropic-ai/claude-agent-sdk";
import type { CacheTtl, Citation, KeyPlace, LimitInfo, ProviderBody, RunEvent, RunSpec, Upstream, Usage } from "./core.js";

// At its first start the kit asks Node for a report, to learn the C library. That report also looks up the
// name behind each open connection, one after another, and nothing else runs meanwhile: 16 s were measured.
(process.report as { excludeNetwork?: boolean }).excludeNetwork = true;

export interface KitOptions {
  /** Children kept started ahead of a request, over all keys; 0 starts every child cold. */
  warmMax: number;
  /** A warm child nobody used for this long is dropped. */
  warmIdleMs: number;
  /** Where the children's folders go; the system's temporary folder by default. */
  baseHome?: string;
}

// The parent's settings of the kit (another login, other headers, models or body fields) and the secrets
// of Axon and its host do not reach a child. The provider's address and the proxy and certificate names do.
const NOT_FOR_CHILDREN = /^(AXON_|OPENBAO_|BAO_|VAULT_|AWS_(?!CA_BUNDLE$)|CLAUDE|ANTHROPIC_(?!(AWS_)?BASE_URL$)|(DISABLE|ENABLE|FORCE)_PROMPT_CACHING|MAX_THINKING_TOKENS$)/;

/** The one credential of a child, in the kit's names: an access token, or a key and where it is used. */
function credentialEnv(token: string, key: KeyPlace | undefined): Record<string, string> {
  if (!key) return { CLAUDE_CODE_OAUTH_TOKEN: token };
  if (key.platform === "anthropic") return { ANTHROPIC_API_KEY: token };
  return { CLAUDE_CODE_USE_ANTHROPIC_AWS: "1", ANTHROPIC_AWS_API_KEY: token, ANTHROPIC_AWS_WORKSPACE_ID: key.workspaceId, AWS_REGION: key.region };
}

/** A child's environment: the token as its only credential, and an empty HOME where it finds nothing to refresh. */
export function childEnv(parent: NodeJS.ProcessEnv, token: string, home: string, ttl: CacheTtl = "5m", key?: KeyPlace): Record<string, string | undefined> {
  const env: Record<string, string | undefined> = {};
  for (const [name, value] of Object.entries(parent)) if (!NOT_FOR_CHILDREN.test(name)) env[name] = value;
  return {
    ...env,
    HOME: home,
    // what the kit unpacks goes away with the folder
    TMPDIR: home,
    CLAUDE_CONFIG_DIR: join(home, "c"),
    ...credentialEnv(token, key),
    CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: "1",
    // Every way the kit has to send a second request of its own accord, off. The engine decides on retries.
    CLAUDE_CODE_MAX_RETRIES: "0",
    CLAUDE_CODE_DISABLE_NONSTREAMING_FALLBACK: "1",
    CLAUDE_CODE_DISABLE_REFUSAL_FALLBACK: "1",
    CLAUDE_CODE_NO_MODEL_FALLBACK: "1",
    CLAUDE_ENABLE_STREAM_WATCHDOG: "0",
    CLAUDE_ENABLE_BYTE_WATCHDOG: "0",
    DISABLE_COMPACT: "1",
    ...(ttl === "1h" ? { ENABLE_PROMPT_CACHING_1H: "1" } : { FORCE_PROMPT_CACHING_5M: "1" }),
  };
}

/** The kit rewrites some provider errors for a person at a terminal; back to words that fit an API. */
const REWRITTEN: [RegExp, string][] = [
  [/^Failed to authenticate\. /, ""],
  // a refused key; the second is what the kit says of one on AWS
  [/^(Invalid API key|Not logged in) · .*/s, "invalid x-api-key"],
  [/Server is temporarily limiting requests \(not your usage limit\) · /, ""],
  [/Request rejected \(\d{3}\) · /, ""],
  [/Usage credits required for 1M context.*/s, "extra usage is required for long context requests"],
  [/^Prompt is too long/, "prompt is too long"],
  [/^Image was too large.*/s, "an image exceeds the maximum size"],
  [/an image in the conversation could not be processed.*/s, "an image could not be processed"],
  [/^The PDF (file|specified) was not valid.*/s, "a PDF file is not valid"],
  [/due to tool use concurrency issues.*/s, "tool_use ids were found without tool_result blocks immediately after"],
  [/^Request too large \(max 32MB\).*/s, "the request exceeds the maximum size of 32 MB"],
  [/ This is a server-side issue, usually temporary.*/s, ""],
];

/** Turns the kit's messages of one run into events. After an end or an error it is not to be used again. */
export class EventMapper {
  private usage: Usage | undefined;
  private tools = new Map<number, number>();
  /** The searches of the provider that have not ended, by their id; their query arrives in pieces. */
  private searches = new Map<string, { block: number; json: string }>();
  /** The length of the text so far, and where its present block began. */
  private length = 0;
  private from = 0;
  private sources: Pick<Citation, "url" | "title">[] = [];

  map(msg: SDKMessage): RunEvent[] {
    if (msg.type === "rate_limit_event") {
      const info = limitInfo(msg.rate_limit_info);
      return info ? [{ kind: "limit", info }] : [];
    }
    if (msg.type === "result") return [this.result(msg)];
    // The kit sends again by itself; the first request is lost and a second one is not ours to make.
    if (msg.type === "system" && msg.subtype === "api_retry") return [{ kind: "error", message: "the connection to the provider was lost" }];
    if (msg.type !== "stream_event" || msg.parent_tool_use_id !== null) return [];
    const ev = msg.event;
    switch (ev.type) {
      case "message_start":
        this.usage = { input: 0, cacheRead: 0, cacheWrite: 0, output: 0, reasoning: 0 };
        this.count(ev.message.usage);
        return [{ kind: "usage", usage: { ...this.usage } }];
      case "content_block_start": {
        const b = ev.content_block;
        if (b.type === "text") this.from = this.length;
        if (b.type === "server_tool_use") this.searches.set(b.id, { block: ev.index, json: "" });
        if (b.type === "web_search_tool_result") return this.searched(b.tool_use_id, b.content);
        if (b.type !== "tool_use") return [];
        const index = this.tools.size;
        this.tools.set(ev.index, index);
        return [{ kind: "tool_start", index, id: b.id, name: b.name }];
      }
      case "content_block_delta": {
        const d = ev.delta;
        if (d.type === "text_delta") {
          this.length += d.text.length;
          return d.text ? [{ kind: "text", text: d.text }] : [];
        }
        if (d.type === "citations_delta") {
          const c = d.citation;
          if (c.type === "web_search_result_location" && !this.sources.some((s) => s.url === c.url)) this.sources.push({ url: c.url, title: c.title ?? "" });
          return [];
        }
        if (d.type === "input_json_delta") for (const s of this.searches.values()) if (s.block === ev.index) s.json += d.partial_json;
        if (d.type === "thinking_delta") return d.thinking ? [{ kind: "reasoning", text: d.thinking }] : [];
        const index = this.tools.get(ev.index);
        if (d.type !== "input_json_delta" || index === undefined || !d.partial_json) return [];
        return [{ kind: "tool_args", index, json: d.partial_json }];
      }
      case "content_block_stop": {
        const said: RunEvent[] = this.sources.map((s) => ({ kind: "cited", citation: { start: this.from, end: this.length, ...s } }));
        this.sources = [];
        return said;
      }
      case "message_delta":
        this.count(ev.usage);
        if (!ev.delta.stop_reason) return [];
        return [{ kind: "end", stopReason: ev.delta.stop_reason, stopSequence: ev.delta.stop_sequence ?? null, usage: this.usage! }];
      case "message_stop":
        // the kit closes a broken stream this way: a whole one has given its stop reason before
        return [{ kind: "error", message: "the provider's stream ended early" }];
      default:
        return [];
    }
  }

  /** A search has ended: with its results, or with the code of an error. */
  private searched(id: string, content: unknown): RunEvent[] {
    let query = "";
    try {
      query = String((JSON.parse(this.searches.get(id)?.json ?? "") as { query?: unknown }).query ?? "");
    } catch {
      // the results are worth telling without their question
    }
    this.searches.delete(id);
    const results = Array.isArray(content) ? (content as { url?: unknown; title?: unknown }[]) : [];
    const sources = results.flatMap((r) => (typeof r.url === "string" ? [{ url: r.url, title: String(r.title ?? "") }] : []));
    const error = Array.isArray(content) ? undefined : String((content as { error_code?: unknown } | null)?.error_code ?? "unavailable");
    return [{ kind: "search", search: { id, query, sources, ...(error && { error }) } }];
  }

  /** The counts of a message_start, and of a message_delta where it repeats or completes them. */
  private count(u: object): void {
    const n = u as Record<string, unknown> & { output_tokens_details?: { thinking_tokens?: unknown } | null };
    const usage = (this.usage ??= { input: 0, cacheRead: 0, cacheWrite: 0, output: 0, reasoning: 0 });
    const set = (field: keyof Usage, value: unknown) => { if (typeof value === "number") usage[field] = value; };
    set("input", n.input_tokens);
    set("cacheRead", n.cache_read_input_tokens);
    set("cacheWrite", n.cache_creation_input_tokens);
    set("output", n.output_tokens);
    set("reasoning", n.output_tokens_details?.thinking_tokens);
  }

  private result(msg: SDKMessage & { type: "result" }): RunEvent {
    // A refusal is the one stop reason the kit handles before it passes it on, so the budget (see
    // below) ends the child first: an answer that began, was charged, and gave no stop reason.
    if (msg.subtype === "error_max_budget_usd" && this.usage) {
      for (const m of Object.values(msg.modelUsage ?? {})) this.count({ output_tokens: m.outputTokens });
      return { kind: "end", stopReason: "refusal", stopSequence: null, usage: this.usage };
    }
    let message = msg.subtype === "success" ? msg.result : msg.errors.join("; ") || msg.subtype;
    if (msg.subtype === "success" && !msg.is_error) message = "the run ended without an answer";
    for (const [kit, plain] of REWRITTEN) message = message.replace(kit, plain);
    const status = (msg as { api_error_status?: number | null }).api_error_status ?? undefined;
    return { kind: "error", ...(status === undefined ? {} : { status }), message };
  }
}

/** The kit's limit types: the window, and the model family when the limit is of one alone (the kit itself calls the last one the Fable limit). */
const WINDOWS: Record<string, [LimitInfo["window"], string?]> = {
  five_hour: ["five_hour"],
  seven_day: ["seven_day"],
  seven_day_opus: ["seven_day", "opus"],
  seven_day_sonnet: ["seven_day", "sonnet"],
  seven_day_overage_included: ["seven_day", "fable"],
};

/** In the kit's own units, which the pool takes: utilization as a share (1 = full), resetsAt in seconds. */
function limitInfo(i: SDKRateLimitInfo): LimitInfo | undefined {
  // overage is not a window
  const [window, family] = WINDOWS[i.rateLimitType ?? ""] ?? [];
  if (!window) return undefined;
  return {
    window,
    ...(family ? { family } : {}),
    ...(typeof i.utilization === "number" ? { utilization: i.utilization } : {}),
    ...(typeof i.resetsAt === "number" ? { resetsAt: i.resetsAt } : {}),
    rejected: i.status === "rejected",
  };
}

/**
 * On some models the kit sends temperature 1 beside a disabled thinking, and those models refuse
 * temperature and top_p together. A run with top_p alone therefore starts its child with thinking
 * on, where the kit sends no temperature, and turns it off again in the body.
 */
const topPAlone = (body: ProviderBody) => body.top_p !== undefined && body.temperature === undefined;

const extraBody = (body: ProviderBody) =>
  JSON.stringify(topPAlone(body) ? { thinking: { type: "disabled" }, context_management: null, ...body } : body);

/** One child process: started, given one body, killed. */
class Child {
  /** The process is gone and so is its folder. */
  readonly gone: Promise<void>;
  /** The process is gone. */
  readonly exited: Promise<void>;
  killed = false;
  idle: NodeJS.Timeout | undefined;
  private exit!: () => void;
  private proc: ChildProcess | undefined;
  private warm: WarmQuery | undefined;
  private home: string | undefined;
  private ready: Promise<WarmQuery>;

  constructor(readonly key: string, spec: RunSpec, token: string, place: KeyPlace | undefined, private base: string, private deviceId: string) {
    this.exited = new Promise((resolve) => (this.exit = resolve));
    this.ready = this.start(spec, token, place);
    this.gone = this.ready
      .catch(() => { this.kill(); if (!this.proc) this.exit(); })
      .then(() => this.exited)
      .then(() => this.helpers())
      .then(() => (this.home ? rm(this.home, { recursive: true, force: true, maxRetries: 3 }) : undefined))
      .catch(() => undefined);
  }

  private async start(spec: RunSpec, token: string, place: KeyPlace | undefined): Promise<WarmQuery> {
    await mkdir(this.base, { recursive: true });
    const home = (this.home = await mkdtemp(join(this.base, "axon-child-")));
    // A folder of its own: nothing of one login is left for the next, and a kill cannot leave a
    // half-written file or a lock behind for another child. The device stays the same one.
    await mkdir(join(home, "c"));
    await writeFile(join(home, "c", ".claude.json"), JSON.stringify({ userID: this.deviceId }));
    if (this.killed) throw new Error("the child was stopped");
    const options: Options = {
      model: spec.model,
      systemPrompt: spec.system,
      tools: [],
      settingSources: [],
      permissionMode: "dontAsk",
      persistSession: false,
      maxTurns: 1,
      // The kit answers a cut (max_tokens, a full context) with up to three more requests, sent a few
      // milliseconds after the end of the first: too soon for a kill to be sure. A budget that the
      // first answer always exceeds stops it inside the child, before the second one.
      maxBudgetUsd: 1e-9,
      thinking: { type: topPAlone(spec.body) ? "adaptive" : "disabled" },
      includePartialMessages: true,
      cwd: home,
      env: childEnv(process.env, token, home, spec.cacheTtl, place),
      spawnClaudeCodeProcess: ({ command, args, cwd, env }) => {
        const proc = spawn(command, args, { cwd, env, stdio: ["pipe", "pipe", "ignore"], detached: true });
        this.proc = proc;
        proc.once("exit", () => { this.killed = true; this.exit(); });
        proc.once("error", () => { if (proc.pid === undefined) { this.killed = true; this.exit(); } });
        return proc;
      },
    };
    this.warm = await this.orExit(startup({ options, initializeTimeoutMs: 30_000 }));
    return this.warm;
  }

  /** What the child was asked, or a failure as soon as it is gone. */
  private orExit<T>(work: Promise<T>): Promise<T> {
    return Promise.race([work, this.exited.then((): never => { throw new Error("the child ended before its request"); })]);
  }

  /** Gives the child its body and sends the one request. Until this resolves nothing was sent. */
  async send(body: ProviderBody): Promise<Query> {
    const warm = await this.ready;
    let go!: () => void;
    const gate = new Promise<void>((resolve) => (go = resolve));
    // the body replaces this message; it only makes the kit send its request
    const input = async function* (): AsyncGenerator<SDKUserMessage> {
      await gate;
      yield { type: "user", message: { role: "user", content: "x" }, parent_tool_use_id: null };
    };
    const query = warm.query(input());
    await this.orExit(query.applyFlagSettings({ env: { CLAUDE_CODE_EXTRA_BODY: extraBody(body) } }));
    go();
    return query;
  }

  /** Waits a little for the rest of the killed group: a process takes a moment to die, and one nobody reaps stays listed. */
  private async helpers(): Promise<void> {
    for (let i = 0; i < 20 && this.proc?.pid; i++) {
      try { process.kill(-this.proc.pid, 0); } catch { return; }
      await new Promise((resolve) => setTimeout(resolve, 10));
    }
  }

  kill(): void {
    clearTimeout(this.idle);
    this.killed = true;
    // with the helpers it has started itself (a scan of the processes, about when it sends its request)
    const p = this.proc;
    if (p?.pid && p.exitCode === null && p.signalCode === null) try { process.kill(-p.pid, "SIGKILL"); } catch { p.kill("SIGKILL"); }
    this.warm?.close();
    this.warm = undefined;
  }
}

export class KitUpstream implements Upstream {
  /** Every child that is not gone yet. */
  private children = new Set<Child>();
  /** The children started ahead, the least recently wanted first. */
  private warm: Child[] = [];
  /** Tokens refused since their last run began: their logins rest, so they get no child ahead. */
  private refused = new Set<string>();
  private warmHits = 0;
  private coldStarts = 0;
  private closed = false;
  private deviceId = randomBytes(32).toString("hex");

  constructor(private o: KitOptions) {}

  async *run(spec: RunSpec, token: string, signal: AbortSignal, place?: KeyPlace): AsyncGenerator<RunEvent> {
    const digest = (...of: unknown[]) => createHash("sha256").update(JSON.stringify(of)).digest("hex");
    const prompt = digest(spec.model, spec.system, spec.cacheTtl, topPAlone(spec.body));
    const key = `${prompt} ${digest(token, place)}`;
    let child: Child | undefined;
    let again = false;
    const stop = () => child?.kill();
    // the pool gave this login, so it does not rest
    this.refused.delete(token);
    signal.addEventListener("abort", stop);
    try {
      let query: Query | undefined;
      child = this.take(key);
      if (child) {
        query = await child.send(spec.body).catch(() => undefined);
        if (query) this.warmHits++;
        else child.kill();
      }
      if (!query) {
        if (signal.aborted) throw new Error("the run was stopped");
        if (this.closed) throw new Error("the upstream is closed");
        this.coldStarts++;
        child = this.start(key, spec, token, place);
        query = await child.send(spec.body);
      }
      again = true;
      const mapper = new EventMapper();
      for await (const msg of query) {
        for (const event of mapper.map(msg)) {
          if (signal.aborted) throw new Error("the run was stopped");
          if (event.kind === "end" || event.kind === "error") {
            child!.kill();
            if (event.kind === "error" && ([401, 402, 403, 429].includes(event.status ?? 0) || /usage limits|credit balance/i.test(event.message))) this.refused.add(token);
            yield event;
            return;
          }
          if (event.kind === "limit" && event.info.rejected) this.refused.add(token);
          yield event;
        }
      }
      throw new Error("the run ended without a result");
    } catch (err) {
      child?.kill();
      yield { kind: "error", message: signal.aborted ? "the run was stopped" : err instanceof Error ? err.message : String(err) };
    } finally {
      signal.removeEventListener("abort", stop);
      child?.kill();
      if (again && !this.refused.has(token)) this.startAhead(key, spec, token, place);
      await child?.exited;
    }
  }

  stats(): { warm: number; warmHits: number; coldStarts: number } {
    return { warm: this.warm.length, warmHits: this.warmHits, coldStarts: this.coldStarts };
  }

  async close(): Promise<void> {
    this.closed = true;
    this.warm = [];
    for (const child of this.children) child.kill();
    await Promise.all([...this.children].map((child) => child.gone));
  }

  private start(key: string, spec: RunSpec, token: string, place: KeyPlace | undefined): Child {
    const child = new Child(key, spec, token, place, this.o.baseHome ?? tmpdir(), this.deviceId);
    this.children.add(child);
    void child.exited.then(() => this.drop(child));
    void child.gone.then(() => this.children.delete(child));
    return child;
  }

  /**
   * The child for the next run of a key, started once this run is over so that it never slows one down.
   * One per key: runs side by side (n answers) must not take the places of other conversations.
   */
  private startAhead(key: string, spec: RunSpec, token: string, place: KeyPlace | undefined): void {
    if (this.closed || this.o.warmMax <= 0) return;
    const ready = this.warm.findIndex((c) => c.key === key && !c.killed);
    if (ready >= 0) return void this.warm.push(...this.warm.splice(ready, 1));
    // one of the same prompt, on another login, makes room before another conversation's does
    const prompt = key.split(" ")[0];
    const twin = this.warm.length < this.o.warmMax ? undefined : this.warm.find((c) => !c.killed && c.key.startsWith(prompt));
    if (twin) this.drop(twin);
    const child = this.start(key, spec, token, place);
    child.idle = setTimeout(() => this.drop(child), this.o.warmIdleMs);
    child.idle.unref();
    this.warm.push(child);
    while (this.warm.length > this.o.warmMax) this.drop(this.warm[0]!);
  }

  /** A warm child serves one run: it leaves the list here. */
  private take(key: string): Child | undefined {
    const child = this.warm.find((c) => c.key === key && !c.killed);
    if (!child) return undefined;
    clearTimeout(child.idle);
    this.warm.splice(this.warm.indexOf(child), 1);
    return child;
  }

  private drop(child: Child): void {
    const i = this.warm.indexOf(child);
    if (i < 0) return;
    this.warm.splice(i, 1);
    child.kill();
  }
}
