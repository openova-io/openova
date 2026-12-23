// The two listeners, the owned and the followed logins, and the stop, with a scripted provider.
// The same with the real agent kit is in e2e.test.ts.
import { after, test } from "node:test";
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { loadConfig } from "../src/config.js";
import type { RunEvent, RunSpec, Upstream } from "../src/core.js";
import { DOCUMENT_KEY } from "../src/credential.js";
import { type Axon, createAxon, SHUTDOWN_GRACE_MS } from "../src/index.js";

const folder = mkdtempSync(join(tmpdir(), "axon-index-"));
after(() => rmSync(folder, { recursive: true, force: true }));

const ASK = { model: "sim-default", messages: [{ role: "user", content: "hi" }] };
const END: RunEvent = { kind: "end", stopReason: "end_turn", stopSequence: null, usage: { input: 5, cacheRead: 0, cacheWrite: 0, output: 2, reasoning: 0 } };

/** Answers "ok", or waits for its end when `hang` is set; "never" does not even end when told to. */
class Provider implements Upstream {
  runs: { spec: RunSpec; token: string }[] = [];
  hang: false | "until told" | "never" = false;
  closed = false;
  async *run(spec: RunSpec, token: string, signal: AbortSignal): AsyncGenerator<RunEvent> {
    this.runs.push({ spec, token });
    if (this.hang === "never") await new Promise(() => {});
    if (this.hang) await new Promise((resolve) => signal.addEventListener("abort", resolve, { once: true }));
    yield { kind: "text", text: "ok" };
    yield END;
  }
  stats = () => ({ warm: 0, warmHits: 0, coldStarts: this.runs.length });
  async close() {
    this.closed = true;
  }
}

/** The usage meters say 1 percent; OpenBao and the token endpoint are not there. */
const meters = (async (url: string) =>
  String(url).endsWith("/usage") ? Response.json({ five_hour: { utilization: 1 }, seven_day: { utilization: 1 } }) : new Response("", { status: 500 })) as unknown as typeof fetch;

const document = (token: string) => JSON.stringify({ [DOCUMENT_KEY]: { accessToken: token, refreshToken: "ref-x", expiresAt: Date.now() + 4 * 3600000 } });

async function setup(env: Record<string, string>): Promise<{ axon: Axon; provider: Provider; logs: string[] }> {
  const provider = new Provider();
  const logs: string[] = [];
  const config = { ...loadConfig({ AXON_HOST: "127.0.0.1", ...env }), port: 0, adminPort: 0 };
  const axon = await createAxon(config, { upstream: provider, fetch: meters, log: (tag, line) => logs.push(`${tag} ${line}`) });
  return { axon, provider, logs };
}
/** One owned login with a valid document. */
function owned(name: string, token = "tok-one"): Record<string, string> {
  const file = join(folder, name);
  writeFileSync(file, document(token));
  return { AXON_CREDENTIAL_FILE: file };
}
const ask = (axon: Axon, headers = {}) => axon.model.inject({ method: "POST", url: "/v1/chat/completions", payload: ASK, headers });

test("the admin routes are on the admin port only, the API on the model port only", async () => {
  const { axon } = await setup(owned("ports"));
  for (const url of ["/stats", "/healthz"]) assert.equal((await axon.model.inject({ url })).statusCode, 404, url);
  assert.equal((await axon.model.inject({ method: "POST", url: "/pool/strategy", payload: { strategy: "fill-first" } })).statusCode, 404);
  assert.equal((await axon.admin.inject({ url: "/v1/models" })).statusCode, 404);
  assert.equal((await axon.admin.inject({ method: "POST", url: "/v1/chat/completions", payload: ASK })).statusCode, 404);
  for (const app of [axon.model, axon.admin]) assert.match((await app.inject({ url: "/metrics" })).body, /^vllm:num_requests_running 0$/m);
  for (const url of ["/v1/models", "/health", "/ping", "/version"]) assert.equal((await axon.model.inject({ url })).statusCode, 200, url);
  assert.deepEqual((await axon.admin.inject({ url: "/healthz" })).json(), { status: "alive" });
  assert.equal(await axon.stop(), 0);
});

test("/stats tells the credential, the engine and the pool, and no token; the strategy is changed while running", async () => {
  const { axon, logs } = await setup(owned("stats", "tok-secret"));
  assert.equal((await ask(axon)).json().choices[0].message.content, "ok");
  const res = await axon.admin.inject({ url: "/stats" });
  const stats = res.json();
  assert.equal(stats.credential.state, "valid");
  assert.deepEqual([stats.engine.requests, stats.engine.answered, stats.engine.active, stats.engine.maxActive], [1, 1, 0, 4]);
  assert.deepEqual([stats.pool.strategy, stats.pool.order, stats.pool.logins[0].usable, stats.pool.logins[0].inflight], ["least-utilized", ["e1"], true, 0]);
  const strategy = (payload: object) => axon.admin.inject({ method: "POST", url: "/pool/strategy", payload });
  assert.deepEqual((await strategy({ strategy: "round-robin" })).json(), { strategy: "round-robin" });
  assert.equal((await axon.admin.inject({ url: "/stats" })).json().pool.strategy, "round-robin");
  for (const wrong of [{ strategy: "fastest" }, {}, []]) {
    const refused = await strategy(wrong);
    assert.deepEqual([refused.statusCode, refused.json().error.code, refused.json().error.type], [400, "invalid_request", "invalid_request_error"]);
  }
  for (const text of [res.body, ...logs]) assert.doesNotMatch(text, /tok-secret|ref-x/);
  await axon.stop();
});

test("runs in the background: one on the only place, one waiting; a stop ends both, and the next start knows it", async () => {
  const env = { ...owned("background"), AXON_MAX_ACTIVE: "1", AXON_STATE_DIR: join(folder, "background-state") };
  const { axon, provider } = await setup(env);
  provider.hang = "until told";
  const create = async () => (await axon.model.inject({ method: "POST", url: "/v1/responses", payload: { model: "sim-default", input: "hi", background: true } })).json();
  const read = async (from: Axon, id: string) => (await from.model.inject({ url: `/v1/responses/${id}` })).json();
  const first = await create();
  while (provider.runs.length === 0) await new Promise((resolve) => setTimeout(resolve, 5));
  const second = await create();
  assert.deepEqual([(await read(axon, first.id)).status, (await read(axon, second.id)).status], ["in_progress", "queued"]);
  assert.equal(await axon.stop(), 0);
  assert.equal(provider.runs.length, 1);
  const next = await setup(env);
  for (const { id } of [first, second]) {
    const { status, error } = await read(next.axon, id);
    assert.equal(status, "failed");
    assert.match(error.message, /server was stopped|is shutting down/);
  }
  await next.axon.stop();
});

test("caller keys guard the API, not the probes and not the admin port", async () => {
  const { axon } = await setup({ ...owned("keys"), AXON_API_KEYS: "k-one,k-two" });
  assert.equal((await ask(axon)).statusCode, 401);
  assert.equal((await ask(axon, { authorization: "Bearer k-two" })).statusCode, 200);
  assert.equal((await axon.model.inject({ url: "/health" })).statusCode, 200);
  assert.equal((await axon.admin.inject({ url: "/stats" })).statusCode, 200);
  await axon.stop();
});

test("an empty credential document: ready, state absent, and every answer is 503 at once", async () => {
  const file = join(folder, "empty");
  writeFileSync(file, "");
  const { axon, provider } = await setup({ AXON_CREDENTIAL_FILE: file });
  assert.equal((await axon.admin.inject({ url: "/health" })).statusCode, 503);
  await axon.listen();
  assert.deepEqual((await axon.admin.inject({ url: "/health" })).json(), { status: "ok" });
  assert.deepEqual((await axon.admin.inject({ url: "/stats" })).json().credential, { state: "absent" });
  const res = await ask(axon);
  assert.deepEqual([res.statusCode, res.json().error.code, res.json().error.type], [503, "simulation_credential_invalid", "server_error"]);
  assert.equal((await axon.model.inject({ url: "/v1/models" })).statusCode, 200);
  assert.equal(provider.runs.length, 0);
  assert.equal(await axon.stop(), 0);
});

test("several owned logins: each run gets the token of one of them, and one without a document is passed over", async () => {
  const env = owned("many", "tok-one");
  writeFileSync(join(folder, "many-e2"), document("tok-two"));
  const { axon, provider } = await setup({ ...env, AXON_CREDENTIAL_LOGINS: "e1,e2,e3", AXON_POOL_STRATEGY: "round-robin" });
  for (let i = 0; i < 4; i++) {
    const res = await axon.model.inject({ method: "POST", url: "/v1/chat/completions", payload: { ...ASK, messages: [{ role: "user", content: `question ${i}` }] } });
    assert.equal(res.statusCode, 200);
  }
  assert.deepEqual(provider.runs.map((r) => r.token), ["tok-one", "tok-two", "tok-one", "tok-two"]);
  const { pool } = (await axon.admin.inject({ url: "/stats" })).json();
  assert.deepEqual(pool.logins.map((l: { name: string; credential: { state: string }; usable: boolean }) => [l.name, l.credential.state, l.usable]), [["e1", "valid", true], ["e2", "valid", true], ["e3", "absent", false]]);
  await axon.stop();
});

test("followed logins: Axon starts with an empty account folder, and an account that is added joins", async () => {
  const dir = join(folder, "accounts");
  mkdirSync(dir);
  const { axon, provider } = await setup({ AXON_LOGINS_DIR: dir });
  assert.equal((await ask(axon)).statusCode, 503);
  mkdirSync(join(dir, "blue"));
  writeFileSync(join(dir, "blue", ".credentials.json"), document("tok-blue"));
  await axon.pool.poll();
  assert.equal((await ask(axon)).statusCode, 200);
  assert.deepEqual(provider.runs.map((r) => r.token), ["tok-blue"]);
  await axon.stop();
});

test("a stop refuses new callers, ends the open request with its error, closes the provider and exits 0", async () => {
  const { axon, provider } = await setup(owned("stop"));
  await axon.listen();
  provider.hang = "until told";
  const url = `http://127.0.0.1:${(axon.model.server.address() as AddressInfo).port}`;
  const open = fetch(`${url}/v1/chat/completions`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify(ASK) });
  while (provider.runs.length === 0) await new Promise((resolve) => setTimeout(resolve, 5));
  const [first, again] = [axon.stop(), axon.stop()];
  const res = await open;
  assert.equal(res.status, 502);
  assert.equal(((await res.json()) as { error: { code: string } }).error.code, "backend_error");
  assert.deepEqual(await Promise.all([first, again]), [0, 0]);
  assert.equal(provider.closed, true);
  await assert.rejects(fetch(`${url}/v1/models`));
});

test("a child that does not end holds the exit no longer than the grace, with code 1", async () => {
  assert.equal(SHUTDOWN_GRACE_MS, 10000);
  const { axon, provider } = await setup(owned("stuck"));
  provider.hang = "never";
  void ask(axon).catch(() => {});
  while (provider.runs.length === 0) await new Promise((resolve) => setTimeout(resolve, 5));
  const started = Date.now();
  assert.equal(await axon.stop(50), 1);
  assert.ok(Date.now() - started < 1000);
});

test("both listeners limit the time a request may take to arrive, and the model port the bytes it holds", async () => {
  const { axon } = await setup({ ...owned("limits"), AXON_MAX_BUFFER_MB: "1" });
  for (const app of [axon.model, axon.admin]) assert.equal(app.server.requestTimeout, 120000);
  const res = await axon.model.inject({ method: "POST", url: "/v1/chat/completions", payload: { ...ASK, user: "x".repeat(1024 * 1024) } });
  assert.deepEqual([res.statusCode, res.json().error.code], [413, "request_too_large"]);
  await axon.stop();
});
