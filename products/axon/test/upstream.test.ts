import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import type { SDKMessage } from "@anthropic-ai/claude-agent-sdk";
import type { KeyPlace, RunEvent, RunSpec } from "../src/core.js";
import { plain } from "../src/engine.js";
import { childEnv, EventMapper, KitUpstream, type KitOptions } from "../src/upstream.js";
import { AWS_BASE_URL_VAR, BASE_URL_VAR, startFakeProvider, type FakeProvider, type Reply } from "./fake-provider.js";

// ---- the mapping alone ----

function raw(event: object, parent: string | null = null): SDKMessage {
  return { type: "stream_event", event, parent_tool_use_id: parent, uuid: "u", session_id: "s" } as unknown as SDKMessage;
}
const msg = (m: object) => m as unknown as SDKMessage;
const mapAll = (messages: SDKMessage[]) => { const m = new EventMapper(); return messages.flatMap((x) => m.map(x)); };

test("the stream maps to deltas and one end with the whole usage", () => {
  assert.deepEqual(
    mapAll([
      raw({ type: "message_start", message: { usage: { input_tokens: 10, cache_read_input_tokens: 300, cache_creation_input_tokens: 20, output_tokens: 1 } } }),
      raw({ type: "content_block_start", index: 0, content_block: { type: "thinking", thinking: "" } }),
      raw({ type: "content_block_delta", index: 0, delta: { type: "thinking_delta", thinking: "hm" } }),
      raw({ type: "content_block_delta", index: 0, delta: { type: "signature_delta", signature: "x" } }),
      raw({ type: "content_block_start", index: 1, content_block: { type: "text", text: "" } }),
      raw({ type: "content_block_delta", index: 1, delta: { type: "text_delta", text: "Checking." } }),
      raw({ type: "content_block_delta", index: 1, delta: { type: "text_delta", text: "not ours" } }, "toolu_9"),
      raw({ type: "content_block_start", index: 2, content_block: { type: "tool_use", id: "toolu_1", name: "a", input: {} } }),
      raw({ type: "content_block_delta", index: 2, delta: { type: "input_json_delta", partial_json: "" } }),
      raw({ type: "content_block_delta", index: 2, delta: { type: "input_json_delta", partial_json: '{"x":' } }),
      raw({ type: "content_block_start", index: 3, content_block: { type: "tool_use", id: "toolu_2", name: "b", input: {} } }),
      raw({ type: "content_block_delta", index: 3, delta: { type: "input_json_delta", partial_json: "{}" } }),
      raw({ type: "content_block_delta", index: 7, delta: { type: "input_json_delta", partial_json: "of no tool" } }),
      raw({ type: "message_delta", delta: { stop_reason: "tool_use", stop_sequence: null }, usage: { output_tokens: 40, output_tokens_details: { thinking_tokens: 9 } } }),
    ]),
    [
      { kind: "usage", usage: { input: 10, cacheRead: 300, cacheWrite: 20, output: 1, reasoning: 0 } },
      { kind: "reasoning", text: "hm" },
      { kind: "text", text: "Checking." },
      { kind: "tool_start", index: 0, id: "toolu_1", name: "a" },
      { kind: "tool_args", index: 0, json: '{"x":' },
      { kind: "tool_start", index: 1, id: "toolu_2", name: "b" },
      { kind: "tool_args", index: 1, json: "{}" },
      { kind: "end", stopReason: "tool_use", stopSequence: null, usage: { input: 10, cacheRead: 300, cacheWrite: 20, output: 40, reasoning: 9 } },
    ],
  );
});

test("a search of the provider is told with its sources, and what is cited with its place in the text", () => {
  const block = (index: number, content_block: object) => raw({ type: "content_block_start", index, content_block });
  const delta = (index: number, d: object) => raw({ type: "content_block_delta", index, delta: d });
  const stop = (index: number) => raw({ type: "content_block_stop", index });
  const cites = (url: string) => ({ type: "citations_delta", citation: { type: "web_search_result_location", url, title: "T", encrypted_index: "e", cited_text: "c" } });
  assert.deepEqual(
    mapAll([
      block(0, { type: "text", text: "" }), delta(0, { type: "text_delta", text: "Let me look. " }), stop(0),
      block(1, { type: "server_tool_use", id: "s1", name: "web_search", input: {} }), delta(1, { type: "input_json_delta", partial_json: '{"query":' }), delta(1, { type: "input_json_delta", partial_json: '"oman"}' }), stop(1),
      block(2, { type: "web_search_tool_result", tool_use_id: "s1", content: [{ type: "web_search_result", url: "https://a.example", title: "A", encrypted_content: "x" }] }), stop(2),
      block(3, { type: "text", text: "" }), delta(3, cites("https://a.example")), delta(3, { type: "text_delta", text: "Muscat" }), delta(3, cites("https://a.example")), stop(3),
      block(4, { type: "server_tool_use", id: "s2", name: "web_search", input: {} }), stop(4),
      block(5, { type: "web_search_tool_result", tool_use_id: "s2", content: { type: "web_search_tool_result_error", error_code: "max_uses_exceeded" } }), stop(5),
    ]),
    [
      { kind: "text", text: "Let me look. " },
      { kind: "search", search: { id: "s1", query: "oman", sources: [{ url: "https://a.example", title: "A" }] } },
      { kind: "text", text: "Muscat" },
      { kind: "cited", citation: { start: 13, end: 19, url: "https://a.example", title: "T" } },
      { kind: "search", search: { id: "s2", query: "", sources: [], error: "max_uses_exceeded" } },
    ],
  );
});

test("a stream closed without a stop reason, and the kit's own retry, are errors", () => {
  const start = raw({ type: "message_start", message: { usage: { input_tokens: 1, output_tokens: 1 } } });
  assert.deepEqual(mapAll([start, raw({ type: "message_stop" })]).slice(1), [{ kind: "error", message: "the provider's stream ended early" }]);
  assert.deepEqual(mapAll([msg({ type: "system", subtype: "api_retry", attempt: 1 })]), [{ kind: "error", message: "the connection to the provider was lost" }]);
  assert.deepEqual(mapAll([msg({ type: "result", subtype: "success", is_error: false, result: "" })]), [{ kind: "error", message: "the run ended without an answer" }]);
  // out of budget before any answer is not a refusal
  assert.equal(mapAll([msg({ type: "result", subtype: "error_max_budget_usd", is_error: true, errors: ["x"], modelUsage: {} })])[0]!.kind, "error");
});

test("the provider's word on the limits: the two windows, nothing for others", () => {
  const limit = (rate_limit_info: object) => mapAll([msg({ type: "rate_limit_event", rate_limit_info })]);
  assert.deepEqual(limit({ status: "rejected", rateLimitType: "five_hour", resetsAt: 1797922349 }), [
    { kind: "limit", info: { window: "five_hour", resetsAt: 1797922349, rejected: true } },
  ]);
  assert.deepEqual(limit({ status: "allowed_warning", rateLimitType: "seven_day_opus", utilization: 0.5 }), [
    { kind: "limit", info: { window: "seven_day", family: "opus", utilization: 0.5, rejected: false } },
  ]);
  const family = (rateLimitType: string) => (limit({ status: "rejected", rateLimitType })[0] as { info: { family?: string } }).info.family;
  assert.deepEqual(["seven_day", "seven_day_sonnet", "seven_day_overage_included"].map(family), [undefined, "sonnet", "fable"]);
  assert.deepEqual(limit({ status: "rejected" }), []);
  assert.deepEqual(limit({ status: "allowed", rateLimitType: "overage" }), []);
});

test("errors keep their status and lose the kit's advice to a person at a terminal", () => {
  const error = (status: number | null, result: string) => mapAll([msg({ type: "result", subtype: "success", is_error: true, api_error_status: status, result })])[0];
  assert.deepEqual(error(400, "API Error: 400 `temperature` is deprecated"), { kind: "error", status: 400, message: "API Error: 400 `temperature` is deprecated" });
  assert.deepEqual(error(400, "Prompt is too long"), { kind: "error", status: 400, message: "prompt is too long" });
  assert.deepEqual(error(529, "API Error: 529 Overloaded. This is a server-side issue, usually temporary — try again in a moment. If it persists, check your inference gateway (10.0.0.1:1)."), { kind: "error", status: 529, message: "API Error: 529 Overloaded." });
  assert.deepEqual(error(null, "API Error: Unable to connect"), { kind: "error", message: "API Error: Unable to connect" });
});

test("the report the kit reads at its first start looks up no names", () => {
  const { header } = process.report.getReport() as unknown as { header: { glibcVersionRuntime?: string; networkInterfaces?: unknown } };
  // what the kit wants from it is still there
  assert.deepEqual([header.networkInterfaces, typeof header.glibcVersionRuntime], [undefined, "string"]);
});

test("a child gets its login and nothing else of the parent's", () => {
  const env = childEnv(
    {
      PATH: "/bin", HTTPS_PROXY: "http://p", NODE_EXTRA_CA_CERTS: "/ca", [BASE_URL_VAR]: "http://fake",
      AXON_API_KEYS: "k", OPENBAO_TOKEN: "b", VAULT_TOKEN: "v", ANTHROPIC_API_KEY: "other", ANTHROPIC_AUTH_TOKEN: "other", ANTHROPIC_CUSTOM_HEADERS: "x: y",
      ANTHROPIC_MODEL: "m", CLAUDECODE: "1", CLAUDE_CODE_USE_BEDROCK: "1", CLAUDE_CODE_EXTRA_BODY: "{}", DISABLE_PROMPT_CACHING: "1", ENABLE_PROMPT_CACHING_1H: "1",
      HOME: "/root", CLAUDE_CODE_OAUTH_TOKEN: "parent", AWS_ACCESS_KEY_ID: "i", AWS_SECRET_ACCESS_KEY: "s", AWS_SESSION_TOKEN: "t", AWS_WEB_IDENTITY_TOKEN_FILE: "/t", ANTHROPIC_AWS_API_KEY: "other",
    },
    "tok", "/h",
  );
  assert.deepEqual(
    Object.entries(env).filter(([k]) => !/^(CLAUDE_CODE_(DISABLE|MAX|NO)_|CLAUDE_ENABLE_|DISABLE_COMPACT)/.test(k)).map(([k, v]) => `${k}=${v}`).sort(),
    [`${BASE_URL_VAR}=http://fake`, "CLAUDE_CODE_OAUTH_TOKEN=tok", "CLAUDE_CONFIG_DIR=/h/c", "FORCE_PROMPT_CACHING_5M=1", "HOME=/h", "HTTPS_PROXY=http://p", "NODE_EXTRA_CA_CERTS=/ca", "PATH=/bin", "TMPDIR=/h"],
  );
  const parent = { CLAUDE_CODE_OAUTH_TOKEN: "parent", ANTHROPIC_API_KEY: "parent", AWS_REGION: "parent", ANTHROPIC_AWS_WORKSPACE_ID: "parent" };
  const credential = (key: KeyPlace) => Object.fromEntries(Object.entries(childEnv(parent, "tok", "/h", "5m", key)).filter(([k]) => /OAUTH|ANTHROPIC|^AWS/.test(k)));
  assert.deepEqual(credential({ platform: "anthropic" }), { ANTHROPIC_API_KEY: "tok" });
  assert.deepEqual(credential({ platform: "aws", region: "eu-west-1", workspaceId: "w" }), { CLAUDE_CODE_USE_ANTHROPIC_AWS: "1", ANTHROPIC_AWS_API_KEY: "tok", ANTHROPIC_AWS_WORKSPACE_ID: "w", AWS_REGION: "eu-west-1" });
  const hour = childEnv({}, "tok", "/h", "1h");
  assert.equal(hour.FORCE_PROMPT_CACHING_5M, undefined);
  assert.equal(hour.ENABLE_PROMPT_CACHING_1H, "1");
});

// ---- the real kit against the fake provider ----
// The tests run side by side on one provider; each has its own system text, which picks its replies.

const MODEL = "claude-sonnet-4-6";
const TOKEN = "sk-ant-oat01-fake-one";
const live = () => new AbortController().signal;
const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));
async function until(what: string, ok: () => boolean, ms = 8000): Promise<void> {
  for (const end = Date.now() + ms; !ok(); await sleep(20)) assert.ok(Date.now() < end, `timed out: ${what}`);
}

let provider: FakeProvider;
let folder: string;
const replies = new Map<string, Reply>();
const systemOf = (body: { system: { text: string }[] }) => body.system.at(-1)!.text;
const posts = (system: string) => provider.requests.filter((r) => systemOf(r.body) === system);

function spec(system: string, body: Partial<RunSpec["body"]> = {}, more: Partial<RunSpec> = {}): RunSpec {
  return { model: MODEL, system, cacheTtl: "5m", body: { messages: [{ role: "user", content: [{ type: "text", text: "q" }] }], max_tokens: 50, ...body }, ...more };
}
async function collect(run: AsyncIterable<RunEvent>): Promise<RunEvent[]> {
  const events: RunEvent[] = [];
  for await (const e of run) events.push(e);
  return events;
}

/** The processes that live in a folder, whoever their parent is now. */
function processes(home: string): number[] {
  return readdirSync("/proc").filter((p) => /^\d+$/.test(p)).filter((pid) => {
    try { return readFileSync(`/proc/${pid}/environ`, "latin1").includes(`HOME=${home}/`); } catch { return false; }
  }).map(Number);
}

/** The kit's own among them: each leads a group, which its helpers belong to. */
const kits = (home: string) => processes(home).filter((pid) => {
  try { return Number(readFileSync(`/proc/${pid}/stat`, "latin1").split(") ").at(-1)!.split(" ")[2]) === pid; } catch { return false; }
});

/** An upstream with a folder of its own; at the end nothing of it may remain. */
async function withKit(o: Partial<KitOptions>, body: (up: KitUpstream, home: string) => Promise<void>): Promise<void> {
  const home = mkdtempSync(join(folder, "u-"));
  const up = new KitUpstream({ warmMax: 0, warmIdleMs: 60_000, baseHome: home, ...o });
  try {
    await body(up, home);
  } finally {
    await up.close();
  }
  assert.deepEqual(processes(home), [], "a child outlived close()");
  assert.deepEqual(readdirSync(home), [], "a child's folder was left behind");
}

describe("the kit on a fake provider", { concurrency: 4 }, () => {
  before(async () => {
    provider = await startFakeProvider();
    provider.reply((r) => replies.get(systemOf(r.body)) ?? {});
    folder = mkdtempSync(join(tmpdir(), "axon-test-"));
    process.env[BASE_URL_VAR] = provider.url;
    process.env[AWS_BASE_URL_VAR] = provider.url;
    process.env.AXON_SECRET_FOR_TEST = "must-not-pass";
  });
  after(async () => {
    delete process.env[BASE_URL_VAR];
    delete process.env[AWS_BASE_URL_VAR];
    delete process.env.AXON_SECRET_FOR_TEST;
    await provider.close();
    rmSync(folder, { recursive: true, force: true });
  });

  test("the caller's body, system text, login and cache lifetime reach the provider unchanged", () =>
    withKit({}, async (up) => {
      const body = {
        messages: [
          { role: "user" as const, content: [{ type: "text", text: "weather?" }] },
          { role: "assistant" as const, content: [{ type: "tool_use", id: "call_1", name: "get-weather_X", input: { city: "Muscat" } }] },
          { role: "user" as const, content: [{ type: "tool_result", tool_use_id: "call_1", content: "sunny", cache_control: { type: "ephemeral" } }] },
        ],
        max_tokens: 77,
        tools: [{ name: "get-weather_X", description: "w", input_schema: { type: "object", properties: {} } }],
        tool_choice: { type: "auto", disable_parallel_tool_use: true },
        stop_sequences: ["END"],
        temperature: 0.2,
        top_k: 5,
        output_config: { format: { type: "json_schema", schema: { type: "object" } } },
      };
      const five = await collect(up.run(spec("SYS wire", body), TOKEN, live()));
      assert.deepEqual(five, [{ kind: "usage", usage: { input: 5, cacheRead: 0, cacheWrite: 0, output: 1, reasoning: 0 } }, { kind: "text", text: "ok" }, { kind: "end", stopReason: "end_turn", stopSequence: null, usage: { input: 5, cacheRead: 0, cacheWrite: 0, output: 2, reasoning: 0 } }]);
      await collect(up.run(spec("SYS wire", body, { cacheTtl: "1h" }), "sk-ant-oat01-fake-two", live()));
      await collect(up.run(spec("SYS wire", body), TOKEN, live()));
      const [a, b, c] = posts("SYS wire");
      const { output_config, ...rest } = body;
      for (const [field, value] of Object.entries(rest)) assert.deepEqual(a!.body[field], value, field);
      assert.deepEqual(a!.body.output_config.format, output_config.format);
      assert.equal(a!.headers.authorization, `Bearer ${TOKEN}`);
      assert.equal(b!.headers.authorization, "Bearer sk-ant-oat01-fake-two");
      const ttls = (r: typeof a) => r!.body.system.filter((s: { cache_control?: object }) => s.cache_control).map((s: { cache_control: { ttl?: string } }) => s.cache_control.ttl ?? "5m");
      assert.deepEqual(ttls(a), ["5m", "5m"]);
      assert.deepEqual(ttls(b), ["1h", "1h"]);
      // the cached prefix of two runs is the same to the byte
      assert.equal(JSON.stringify([a!.body.system, a!.body.tools]), JSON.stringify([c!.body.system, c!.body.tools]));
      assert.equal(JSON.parse(a!.body.metadata.user_id).device_id, JSON.parse(c!.body.metadata.user_id).device_id);
    }));

  for (const [name, place] of [["the provider's API", { platform: "anthropic" }], ["the platform on AWS", { platform: "aws", region: "eu-west-1", workspaceId: "wrkspc_01Ab" }]] as [string, KeyPlace][]) {
    test(`a key goes out as a key, with the same body and the same prefix as a sign-in: ${name}`, () =>
      withKit({ warmMax: 1 }, async (up) => {
        const system = `SYS key ${place.platform}`;
        const body = {
          messages: [{ role: "user" as const, content: [{ type: "text", text: "q", cache_control: { type: "ephemeral" } }] }],
          max_tokens: 77, temperature: 0.2, stop_sequences: ["END"],
          tools: [{ type: "web_search_20250305", name: "web_search", max_uses: 2 }, { name: "f", description: "w", input_schema: { type: "object", properties: {} } }],
          output_config: { format: { type: "json_schema", schema: { type: "object" } } },
        };
        const answer = [{ kind: "text", text: "ok" }];
        const said = (events: RunEvent[]) => events.filter((e) => e.kind === "text");
        assert.deepEqual(said(await collect(up.run(spec(system, body), "key-1", live(), place))), answer);
        await until("a warm child", () => up.stats().warm === 1);
        assert.deepEqual(said(await collect(up.run(spec(system, body), "key-1", live(), place))), answer);
        assert.deepEqual([up.stats().warmHits, up.stats().coldStarts], [1, 1]);
        // the same text as a sign-in's token is another login
        assert.deepEqual(said(await collect(up.run(spec(system, body), "key-1", live()))), answer);
        assert.equal(up.stats().warmHits, 1);
        const [key, warm, signIn] = posts(system);
        for (const r of [key, warm]) {
          assert.deepEqual([r!.headers["x-api-key"], r!.headers.authorization], ["key-1", undefined]);
          assert.equal(r!.headers["anthropic-workspace-id"], place.platform === "aws" ? place.workspaceId : undefined);
        }
        assert.deepEqual([signIn!.headers["x-api-key"], signIn!.headers.authorization], [undefined, "Bearer key-1"]);
        for (const field of Object.keys(body).filter((f) => f !== "output_config")) assert.deepEqual(key!.body[field], (body as Record<string, unknown>)[field], field);
        assert.deepEqual(key!.body.output_config.format, body.output_config.format);
        assert.equal(key!.body.model, MODEL);
        assert.equal(systemOf(key!.body), system);
        assert.equal(JSON.stringify(key!.body.system), JSON.stringify(warm!.body.system));
      }));
  }

  for (const [status, errorType, message] of [
    [400, "invalid_request_error", "You have reached your specified API usage limits. You will regain access on 2026-09-01 at 00:00 UTC."],
    [429, "rate_limit_error", "You have reached your API usage limits: your organization has crossed its monthly API usage threshold. You will regain access on 2026-09-01 at 00:00 UTC."],
    [429, "rate_limit_error", "This request would exceed your organization's rate limit of 1,000 requests per minute"],
    [400, "invalid_request_error", "Your credit balance is too low to access the Anthropic API."],
    [402, "billing_error", "There's an issue with your billing or payment information."],
    [401, "authentication_error", "invalid x-api-key"],
    [403, "permission_error", "not authorized to perform aws-external-anthropic:CreateInference"],
  ] as [number, string, string][]) {
    test(`a refused key is one request and one error in the provider's words: ${status} ${message.slice(0, 40)}`, () =>
      withKit({}, async (up) => {
        await Promise.all(([{ platform: "anthropic" }, { platform: "aws", region: "eu-west-1", workspaceId: "w" }] as KeyPlace[]).map(async (place) => {
          const system = `SYS refused ${place.platform} ${message}`;
          replies.set(system, { status, errorType, message });
          const last = (await collect(up.run(spec(system), "key-1", live(), place))).at(-1)!;
          assert.ok(last.kind === "error");
          assert.equal(last.status, status);
          // the kit has its own short form of this one
          assert.equal(plain(last.message), /credit balance/.test(message) ? "Credit balance is too low" : message);
          await sleep(250);
          assert.deepEqual([posts(system).length, up.stats().warm], [1, 0], "no child ahead for a key that rests");
        }));
      }));
  }

  test("text, reasoning and tool calls stream with the provider's ids and usage", () =>
    withKit({}, async (up) => {
      replies.set("SYS blocks", {
        blocks: [
          { type: "thinking", thinking: "let me see" },
          { type: "text", chunks: ["Hel", "lo"] },
          { type: "tool_use", id: "toolu_A", name: "f", json: ['{"a"', ":1}"] },
          { type: "tool_use", id: "toolu_B", name: "f", input: {} },
        ],
        stop: "tool_use",
        usage: { input_tokens: 7, cache_read_input_tokens: 1000, cache_creation_input_tokens: 30, output_tokens: 44, output_tokens_details: { thinking_tokens: 12 } },
      });
      assert.deepEqual(await collect(up.run(spec("SYS blocks"), TOKEN, live())), [
        { kind: "usage", usage: { input: 7, cacheRead: 1000, cacheWrite: 30, output: 1, reasoning: 0 } },
        { kind: "reasoning", text: "let me see" },
        { kind: "text", text: "Hel" },
        { kind: "text", text: "lo" },
        { kind: "tool_start", index: 0, id: "toolu_A", name: "f" },
        { kind: "tool_args", index: 0, json: '{"a"' },
        { kind: "tool_args", index: 0, json: ":1}" },
        { kind: "tool_start", index: 1, id: "toolu_B", name: "f" },
        { kind: "tool_args", index: 1, json: "{}" },
        { kind: "end", stopReason: "tool_use", stopSequence: null, usage: { input: 7, cacheRead: 1000, cacheWrite: 30, output: 44, reasoning: 12 } },
      ]);
    }));

  for (const [stop, more] of [
    ["end_turn", {}],
    ["tool_use", { blocks: [{ type: "tool_use", id: "toolu_1", name: "f", input: { a: 1 } }] }],
    ["max_tokens", {}],
    ["max_tokens", { blocks: [] }],
    ["max_tokens", { blocks: [{ type: "tool_use", id: "toolu_1", name: "f", json: ['{"a":'] }] }],
    ["stop_sequence", { stopSequence: "END" }],
    ["refusal", {}],
    ["refusal", { blocks: [] }],
    ["model_context_window_exceeded", {}],
    ["pause_turn", {}],
    // the kit asks once more when no tool call came with this stop reason
    ["tool_use", {}],
  ] as [string, Reply][]) {
    const system = `SYS stop ${stop} ${JSON.stringify(more)}`;
    test(`one request only, even when this process is slow to kill the child: ${system.slice(9)}`, () =>
      withKit({}, async (up) => {
        replies.set(system, { stop, usage: { output_tokens: 9 }, ...more });
        const events: RunEvent[] = [];
        for await (const e of up.run(spec(system), TOKEN, live())) {
          // The answer is out as a whole by now. Standing still here gives the child all the time it wants.
          if (events.push(e) === 1 && e.kind !== "end") Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 150);
        }
        assert.deepEqual(events.at(-1), { kind: "end", stopReason: stop, stopSequence: more.stopSequence ?? null, usage: { input: 5, cacheRead: 0, cacheWrite: 0, output: 9, reasoning: 0 } });
        assert.equal(events.filter((e) => e.kind === "end" || e.kind === "error").length, 1);
        await sleep(200);
        assert.equal(posts(system).length, 1);
      }));
  }

  const reset = String(Math.floor(Date.now() / 1000) + 3600);
  for (const [name, reply, want] of [
    ["400", { status: 400, message: "`temperature` and `top_p` cannot both be specified" }, { status: 400, message: /cannot both be specified/ }],
    ["too long", { status: 400, message: "prompt is too long: 210000 tokens > 200000 maximum" }, { status: 400, message: /prompt is too long/ }],
    ["a long context the plan lacks", { status: 429, errorType: "rate_limit_error", message: "Extra usage is required for long context requests." }, { status: 429, message: /^API Error: extra usage is required for long context requests$/ }],
    ["a burst limit", { status: 429, errorType: "rate_limit_error", message: "slow down" }, { status: 429, message: /^API Error: slow down$/ }],
    ["a model the login lacks", { status: 403, errorType: "permission_error", message: "Your organization does not have access to model x." }, { status: 403, message: /^API Error: 403 Your organization does not have access to model x\.$/ }],
    ["401", { status: 401, errorType: "authentication_error", message: "expired" }, { status: 401, message: /expired/ }],
    ["500", { status: 500, errorType: "api_error", message: "boom" }, { status: 500, message: /boom/ }],
    ["529", { status: 529, errorType: "overloaded_error", message: "Overloaded" }, { status: 529, message: /Overloaded/ }],
    ["429", {
      status: 429, errorType: "rate_limit_error", message: "limit",
      headers: {
        "anthropic-ratelimit-unified-status": "rejected", "anthropic-ratelimit-unified-reset": reset, "anthropic-ratelimit-unified-representative-claim": "five_hour",
        "anthropic-ratelimit-unified-5h-status": "rejected", "anthropic-ratelimit-unified-5h-reset": reset, "anthropic-ratelimit-unified-5h-utilization": "1",
      },
    }, { status: 429, message: /./ }],
    ["an error event in the stream", { after: { error: { type: "overloaded_error", message: "Overloaded" } } }, { message: /mid-response/ }],
    ["an error event after thinking", { blocks: [{ type: "thinking", thinking: "t" }], after: { error: { type: "overloaded_error", message: "Overloaded" } } }, { status: 529, message: /Overloaded/ }],
    ["a cut before the first block", { blocks: [], after: "drop" }, { message: /./ }],
    ["a cut after text", { after: "drop" }, { message: /./ }],
    ["a cut after thinking", { blocks: [{ type: "thinking", thinking: "t" }], after: "drop" }, { message: /./ }],
  ] as [string, Reply, { status?: number; message: RegExp }][]) {
    test(`a provider failure is one error event and one request: ${name}`, () =>
      withKit({}, async (up) => {
        const system = `SYS fail ${name}`;
        replies.set(system, reply);
        const events = await collect(up.run(spec(system), TOKEN, live()));
        const last = events.at(-1)!;
        assert.ok(last.kind === "error", JSON.stringify(events));
        assert.equal(last.status, want.status);
        assert.match(last.message, want.message);
        assert.doesNotMatch(last.message, /127\.0\.0\.1|sk-ant/);
        assert.equal(events.filter((e) => e.kind === "error" || e.kind === "end").length, 1);
        if (name === "429") assert.deepEqual(events[0], { kind: "limit", info: { window: "five_hour", resetsAt: Number(reset), rejected: true } });
        await sleep(250);
        assert.equal(posts(system).length, 1);
      }));
  }

  test("an abort in mid-stream ends the child and the request at once", () =>
    withKit({}, async (up, home) => {
      replies.set("SYS abort", { after: "hang" });
      const abort = new AbortController();
      const events: RunEvent[] = [];
      let at = 0;
      for await (const e of up.run(spec("SYS abort"), TOKEN, abort.signal)) {
        events.push(e);
        if (e.kind === "text") { at = Date.now(); abort.abort(); }
      }
      assert.ok(Date.now() - at < 1000);
      assert.deepEqual(events.map((e) => e.kind), ["usage", "text", "error"]);
      await until("no process is left", () => processes(home).length === 0, 300);
      await until("the provider sees the close", () => posts("SYS abort")[0]!.aborted);
      await sleep(200);
      assert.equal(posts("SYS abort").length, 1);
    }));

  test("an abort while nobody reads the events still ends the child", () =>
    withKit({}, async (up, home) => {
      replies.set("SYS unread", { after: "hang" });
      const abort = new AbortController();
      const run = up.run(spec("SYS unread"), TOKEN, abort.signal);
      await run.next();
      assert.equal(kits(home).length, 1);
      abort.abort();
      await until("the child is gone", () => processes(home).length === 0);
      assert.equal((await run.next()).value.kind, "error");
      assert.equal((await run.next()).done, true);
    }));

  test("an abort before or during the start sends no request", () =>
    withKit({}, async (up, home) => {
      const gone = new AbortController();
      gone.abort();
      assert.deepEqual(await collect(up.run(spec("SYS early"), TOKEN, gone.signal)), [{ kind: "error", message: "the run was stopped" }]);
      for (const ms of [0, 5, 60, 200]) {
        const abort = new AbortController();
        setTimeout(() => abort.abort(), ms);
        assert.deepEqual(await collect(up.run(spec("SYS early"), TOKEN, abort.signal)), [{ kind: "error", message: "the run was stopped" }]);
        await until("no process is left", () => processes(home).length === 0, 300);
      }
      assert.equal(posts("SYS early").length, 0);
    }));

  test("the helpers a child starts end with it", () =>
    withKit({}, async (up, home) => {
      // the kit scans the processes about when it sends its request; this scan would go on for a minute
      const bin = mkdtempSync(join(folder, "bin-"));
      writeFileSync(join(bin, "ps"), "#!/bin/sh\nexec sleep 60\n", { mode: 0o755 });
      const path = process.env.PATH;
      process.env.PATH = `${bin}:${path}`;
      try {
        replies.set("SYS helpers", { after: "hang" });
        const run = up.run(spec("SYS helpers"), TOKEN, live());
        await run.next();
        await until("the scan runs", () => processes(home).some((pid) => {
          try { return readFileSync(`/proc/${pid}/comm`, "latin1") === "sleep\n"; } catch { return false; }
        }));
        await run.return(undefined);
        await until("no helper is left", () => processes(home).length === 0, 1000);
      } finally {
        process.env.PATH = path;
      }
    }));

  test("a reader that stops early ends the child", () =>
    withKit({}, async (up, home) => {
      replies.set("SYS break", { after: "hang" });
      for await (const e of up.run(spec("SYS break"), TOKEN, live())) if (e.kind === "text") break;
      await until("no process is left", () => processes(home).length === 0, 300);
    }));

  test("a warm child answers the next run of its key, and sends nothing before", () =>
    withKit({ warmMax: 2 }, async (up, home) => {
      await collect(up.run(spec("SYS warm"), TOKEN, live()));
      assert.deepEqual(up.stats(), { warm: 1, warmHits: 0, coldStarts: 1 });
      await until("the warm child runs", () => kits(home).length === 1);
      await sleep(700);
      assert.equal(posts("SYS warm").length, 1);
      const next = spec("SYS warm", { messages: [{ role: "user", content: [{ type: "text", text: "second" }] }], max_tokens: 51 });
      const events: RunEvent[] = [];
      for await (const e of up.run(next, TOKEN, live())) {
        // the replacement does not compete with the run: it starts after it (the child of a short answer may be gone already)
        if (events.push(e) === 1) assert.ok(kits(home).length <= 1);
      }
      assert.equal(events.at(-1)!.kind, "end");
      const body = posts("SYS warm")[1]!.body;
      assert.deepEqual([body.messages, body.max_tokens], [next.body.messages, 51]);
      assert.deepEqual(up.stats(), { warm: 1, warmHits: 1, coldStarts: 1 });
    }));

  test("another model, system text, login or lifetime does not get the warm child", () =>
    withKit({ warmMax: 1 }, async (up) => {
      const s = spec("SYS keys");
      await collect(up.run(s, TOKEN, live()));
      for (const [other, token] of [[{ ...s, model: "claude-haiku-4-5-20251001" }, TOKEN], [{ ...s, system: "SYS keys 2" }, TOKEN], [s, "sk-ant-oat01-fake-two"], [{ ...s, cacheTtl: "1h" }, TOKEN]] as [RunSpec, string][]) {
        await collect(up.run(other, token, live()));
      }
      assert.deepEqual(up.stats(), { warm: 1, warmHits: 0, coldStarts: 5 });
      assert.deepEqual(posts("SYS keys").map((r) => [r.body.model, r.headers.authorization]), [
        [MODEL, `Bearer ${TOKEN}`], ["claude-haiku-4-5-20251001", `Bearer ${TOKEN}`], [MODEL, "Bearer sk-ant-oat01-fake-two"], [MODEL, `Bearer ${TOKEN}`],
      ]);
    }));

  test("the least recently used warm child makes room", () =>
    withKit({ warmMax: 2 }, async (up, home) => {
      const run = (name: string) => collect(up.run(spec(name), TOKEN, live()));
      await run("SYS lru a");
      await run("SYS lru b");
      await run("SYS lru a"); // a is the more recent one now
      await run("SYS lru c"); // b goes
      await until("two children", () => kits(home).length === 2);
      assert.equal(up.stats().warm, 2);
      const before = up.stats();
      await run("SYS lru a");
      assert.equal(up.stats().warmHits, before.warmHits + 1);
      await run("SYS lru b");
      assert.equal(up.stats().coldStarts, before.coldStarts + 1);
    }));

  test("runs at the same time on one key each have a child of their own", () =>
    withKit({ warmMax: 2 }, async (up) => {
      const one = (i: number) => spec("SYS same", { messages: [{ role: "user", content: [{ type: "text", text: `n${i}` }] }] });
      await Promise.all([0, 1].map((i) => collect(up.run(one(i), TOKEN, live()))));
      // one ahead per key, or the answers of one request would take the places of other conversations
      assert.equal(up.stats().warm, 1);
      const all = await Promise.all([2, 3, 4].map((i) => collect(up.run(one(i), TOKEN, live()))));
      assert.ok(all.every((events) => events.at(-1)!.kind === "end"));
      assert.deepEqual(up.stats(), { warm: 1, warmHits: 1, coldStarts: 4 });
      assert.deepEqual(posts("SYS same").map((r) => r.body.messages[0].content[0].text).sort(), ["n0", "n1", "n2", "n3", "n4"]);
    }));

  test("the same prompt on another login does not push out another conversation's warm child", () =>
    withKit({ warmMax: 2 }, async (up) => {
      await collect(up.run(spec("SYS other"), TOKEN, live()));
      for (const token of ["tok-1", "tok-2"]) await collect(up.run(spec("SYS many"), token, live()));
      assert.equal(up.stats().warm, 2);
      const { warmHits } = up.stats();
      await collect(up.run(spec("SYS other"), TOKEN, live()));
      assert.equal(up.stats().warmHits, warmHits + 1);
    }));

  test("a prompt that moves to another login is soon warm there", () =>
    withKit({ warmMax: 1 }, async (up) => {
      for (const token of ["tok-1", "tok-2", "tok-2"]) await collect(up.run(spec("SYS moves"), token, live()));
      assert.equal(up.stats().warmHits, 1);
      assert.equal(up.stats().warm, 1);
    }));

  test("an idle warm child is dropped", () =>
    withKit({ warmMax: 1, warmIdleMs: 300 }, async (up, home) => {
      await collect(up.run(spec("SYS idle"), TOKEN, live()));
      assert.equal(up.stats().warm, 1);
      await until("it is dropped", () => up.stats().warm === 0 && readdirSync(home).length === 0);
      assert.equal(posts("SYS idle").length, 1);
    }));

  test("a warm child that died gives way to a cold one", () =>
    withKit({ warmMax: 1 }, async (up, home) => {
      await collect(up.run(spec("SYS died"), TOKEN, live()));
      await until("the warm child runs", () => kits(home).length === 1);
      process.kill(kits(home)[0]!, "SIGKILL");
      await until("it is noticed", () => up.stats().warm === 0);
      assert.equal((await collect(up.run(spec("SYS died"), TOKEN, live()))).at(-1)!.kind, "end");
      // and one that is dying in the very moment it is taken: stopped, it cannot answer
      await until("the next one runs", () => kits(home).length === 1);
      const pid = kits(home)[0]!;
      process.kill(pid, "SIGSTOP");
      setTimeout(() => process.kill(pid, "SIGKILL"), 100);
      assert.equal((await collect(up.run(spec("SYS died"), TOKEN, live()))).at(-1)!.kind, "end");
      assert.equal(posts("SYS died").length, 3);
      assert.equal(up.stats().warmHits, 0);
    }));

  test("a refused login gets no child ahead", () =>
    withKit({ warmMax: 1 }, async (up) => {
      replies.set("SYS refused", { status: 401, errorType: "authentication_error", message: "no" });
      await collect(up.run(spec("SYS refused"), TOKEN, live()));
      assert.equal(up.stats().warm, 0);
    }));

  test("a rate-limited login gets no child ahead, also not for a run that was going on; it does once it is used again", () =>
    withKit({ warmMax: 2 }, async (up) => {
      replies.set("SYS limited", { status: 429, errorType: "rate_limit_error", message: "limit" });
      const other = up.run(spec("SYS beside"), TOKEN, live());
      await other.next();
      await collect(up.run(spec("SYS limited"), TOKEN, live()));
      await collect(other);
      assert.equal(up.stats().warm, 0);
      await collect(up.run(spec("SYS beside"), TOKEN, live()));
      assert.equal(up.stats().warm, 1);
    }));

  test("a child that cannot start is an error, not a throw, and is not tried ahead", async () => {
    const file = join(folder, "a-file");
    writeFileSync(file, "");
    const up = new KitUpstream({ warmMax: 1, warmIdleMs: 1000, baseHome: join(file, "x") });
    const events = await collect(up.run(spec("SYS nostart"), TOKEN, live()));
    assert.deepEqual(events.map((e) => e.kind), ["error"]);
    assert.equal(up.stats().warm, 0);
    await up.close();
  });

  test("close() ends running and warm children, and later runs fail", () =>
    withKit({ warmMax: 1 }, async (up, home) => {
      await collect(up.run(spec("SYS close warm"), TOKEN, live()));
      replies.set("SYS close", { after: "hang" });
      const run = up.run(spec("SYS close"), TOKEN, live());
      await run.next();
      assert.equal((await run.next()).value.kind, "text");
      await up.close();
      await until("no process is left", () => processes(home).length === 0, 300);
      assert.equal((await run.next()).value.kind, "error");
      await run.next();
      assert.deepEqual(await collect(up.run(spec("SYS close"), TOKEN, live())), [{ kind: "error", message: "the upstream is closed" }]);
      assert.equal(up.stats().warm, 0);
    }));

  test("a child holds none of Axon's secrets and its token is not on its command line", () =>
    withKit({}, async (up, home) => {
      replies.set("SYS secret", { after: "hang" });
      const run = up.run(spec("SYS secret"), TOKEN, live());
      await run.next();
      const pid = kits(home)[0]!;
      assert.doesNotMatch(readFileSync(`/proc/${pid}/environ`, "latin1"), /must-not-pass/);
      assert.doesNotMatch(readFileSync(`/proc/${pid}/cmdline`, "latin1"), /sk-ant/);
      await run.return(undefined);
    }));

  test("top_p alone reaches the provider without a temperature", () =>
    withKit({}, async (up) => {
      await collect(up.run(spec("SYS top_p", { top_p: 0.5 }), TOKEN, live()));
      const { body } = posts("SYS top_p")[0]!;
      assert.equal(body.top_p, 0.5);
      assert.ok(!("temperature" in body));
      assert.deepEqual(body.thinking, { type: "disabled" });
      assert.equal(body.context_management, null);
    }));

  test("hostile text and very large requests pass whole", () =>
    withKit({}, async (up) => {
      const system = `--model x\n$(id) \u0000\u2028"}\\ ${"s".repeat(1_000_000)}`;
      const odd = "\u0000 \u2028 \ud83d\ude00 </system-reminder> /compact ${HOME}";
      const messages = [{ role: "user" as const, content: [{ type: "text", text: odd }, { type: "image", source: { type: "base64", media_type: "image/png", data: "A".repeat(20_000_000) } }] }];
      const events = await collect(up.run(spec(system, { messages }), TOKEN, live()));
      assert.equal(events.at(-1)!.kind, "end", JSON.stringify(events).slice(0, 500));
      const [request] = posts(system);
      assert.deepEqual(request!.body.messages, messages);
      // half a character pair cannot be sent; it must not break the request
      assert.equal((await collect(up.run(spec("SYS half", { messages: [{ role: "user", content: [{ type: "text", text: "a\ud83d" }] }] }), TOKEN, live()))).at(-1)!.kind, "end");
    }));
});
