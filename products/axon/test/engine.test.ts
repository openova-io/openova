// The engine with a scripted upstream: queue, several answers, affinity, failover, what models
// refuse, errors, stop strings, unwrapping, disconnect, deadline and shutdown.
import { test } from "node:test";
import assert from "node:assert/strict";
import { Disconnected, HttpError, type Generation, type KeyPlace, type LimitInfo, type Logins, type ProviderBody, type RunEvent, type RunSpec, type Sink, type Upstream } from "../src/core.js";
import { AxonEngine, type EngineOptions } from "../src/engine.js";
import { Pool, type Login } from "../src/pool.js";

const USAGE = { input: 10, cacheRead: 3, cacheWrite: 2, output: 5, reasoning: 1 };
const end = (stopReason = "end_turn", stopSequence: string | null = null): RunEvent => ({ kind: "end", stopReason, stopSequence, usage: USAGE });
const text = (...parts: string[]): RunEvent[] => parts.map((t) => ({ kind: "text", text: t }));
const fail = (status: number | undefined, message = "x"): RunEvent => ({ kind: "error", status, message: status ? `API Error: ${status} ${message}` : message });

type Step = RunEvent | Promise<unknown> | "hang";
type Script = Step[] | ((spec: RunSpec, token: string) => Step[]);

class Fake implements Upstream {
  runs: { spec: RunSpec; token: string; key?: KeyPlace; ended: boolean }[] = [];
  open = 0;
  most = 0;
  closed = false;
  constructor(private script: Script | ((n: number) => Script)[] | Script[]) {}
  async *run(spec: RunSpec, token: string, signal: AbortSignal, key?: KeyPlace): AsyncGenerator<RunEvent> {
    const run = { spec, token, key, ended: false };
    const n = this.runs.push(run) - 1;
    this.most = Math.max(this.most, ++this.open);
    try {
      const many = Array.isArray(this.script) && this.script.length > 0 && (this.script as unknown[]).every((s) => Array.isArray(s) || typeof s === "function");
      const own = (many ? (this.script as Script[])[n] : this.script) as Script | undefined;
      assert.ok(own, `no script for run ${n + 1}`);
      for (const s of typeof own === "function" ? own(spec, token) : own) {
        if (s === "hang") await new Promise((r) => signal.addEventListener("abort", r, { once: true }));
        else if (s instanceof Promise) await Promise.race([s, new Promise((r) => signal.addEventListener("abort", r, { once: true }))]);
        else yield s;
        if (signal.aborted) return;
      }
    } finally {
      this.open--;
      run.ended = true;
    }
  }
  stats = () => ({ warm: 0, warmHits: 0, coldStarts: this.runs.length });
  close = async () => void (this.closed = true);
}

const login = (name: string): Login => ({ name, token: () => `tok-${name}`, state: () => ({ state: "valid" }), account: () => undefined });
const pool = (...names: string[]) =>
  new Pool(names.map(login), { strategy: "fill-first", capFiveHour: 95, capWeek: 98, usagePollMs: 60000, fetch: (async () => new Response("{}", { status: 500 })) as typeof fetch });

function setup(script: ConstructorParameters<typeof Fake>[0], o: Partial<EngineOptions> = {}) {
  const upstream = new Fake(script);
  const engine = new AxonEngine({ upstream, logins: pool("a", "b"), maxActive: 4, queueMax: 16, queueWaitMs: 5000, stepTimeoutMs: 5000, backoffMs: 1, ...o });
  return { upstream, engine };
}

function gen(o: Partial<Generation> & { body?: Partial<ProviderBody>; model?: string } = {}): Generation {
  const { body, model, ...rest } = o;
  return {
    spec: { model: model ?? "m1", system: "sys", cacheTtl: "5m", body: { messages: [{ role: "user", content: [{ type: "text", text: "hi" }] }], max_tokens: 100, ...body } },
    n: 1, affinity: [], remember: [], localStops: [], includeStop: false, emulated: [], ignored: [], ...rest,
  };
}

/** Records what reaches the caller. */
function recorder() {
  const log: unknown[][] = [];
  const sink: Sink = {
    text: (c, d) => log.push(["text", c, d]),
    reasoning: (c, d) => log.push(["reasoning", c, d]),
    toolStart: (c, i, id, name) => log.push(["start", c, i, id, name]),
    toolArgs: (c, i, json) => log.push(["args", c, i, json]),
    done: (c, a) => log.push(["done", c, a.finishReason]),
  };
  const texts = () => log.filter((l) => l[0] === "text").map((l) => l[2] as string);
  return { log, sink, texts };
}

const tick = () => new Promise((r) => setTimeout(r, 5));
function gate() {
  let open = () => {};
  const promise = new Promise<void>((r) => (open = r));
  return { promise, open };
}
async function rejects(p: Promise<unknown>, status: number, code: string): Promise<HttpError> {
  const err = await p.then(() => assert.fail(`expected ${status} ${code}`), (e) => e);
  assert.ok(err instanceof HttpError, String(err));
  assert.deepEqual([err.status, err.code], [status, code]);
  return err;
}

// ---- The answer

test("text, reasoning and usage; the sink gets the same as it arrives, and nothing before", async () => {
  const { engine, upstream } = setup([{ kind: "reasoning", text: "hm" }, ...text("", "Hel", "lo"), end()]);
  const r = recorder();
  const [a] = await engine.generate(gen(), r.sink);
  assert.deepEqual(a, { text: "Hello", reasoning: "hm", toolCalls: [], finishReason: "stop", stopReason: null, usage: USAGE });
  assert.deepEqual(r.log, [["reasoning", 0, "hm"], ["text", 0, "Hel"], ["text", 0, "lo"], ["done", 0, "stop"]]);
  assert.equal(upstream.runs[0].token, "tok-a");
  await tick();
  const s = engine.stats();
  assert.deepEqual([s.active, s.queued, s.requests, s.answered, s.upstreamErrors], [0, 0, 1, 1, 0]);
  assert.deepEqual(s.tokens, USAGE);
});

test("finish reasons", async () => {
  for (const [stop, finish] of [["end_turn", "stop"], ["stop_sequence", "stop"], ["max_tokens", "length"], ["model_context_window_exceeded", "length"], ["schema_enforcement_failed", "length"], ["refusal", "content_filter"]]) {
    const [a] = await setup([...text("x"), end(stop)]).engine.generate(gen());
    assert.equal(a.finishReason, finish, stop);
  }
});

test("tool calls: places count from 0 whatever the provider's index; no arguments are {}", async () => {
  const { engine } = setup([
    ...text("Look."),
    { kind: "tool_start", index: 3, id: "t1", name: "one" }, { kind: "tool_args", index: 3, json: "" },
    { kind: "tool_start", index: 5, id: "t2", name: "two" }, { kind: "tool_args", index: 5, json: '{"a"' }, { kind: "tool_args", index: 5, json: ":1}" },
    { kind: "tool_args", index: 9, json: "stray" }, end("tool_use"),
  ]);
  const r = recorder();
  const [a] = await engine.generate(gen(), r.sink);
  assert.equal(a.finishReason, "tool_calls");
  assert.deepEqual(a.toolCalls, [{ id: "t1", name: "one", arguments: "{}" }, { id: "t2", name: "two", arguments: '{"a":1}' }]);
  assert.deepEqual(r.log, [["text", 0, "Look."], ["start", 0, 0, "t1", "one"], ["args", 0, 0, "{}"], ["start", 0, 1, "t2", "two"], ["args", 0, 1, '{"a"'], ["args", 0, 1, ":1}"], ["done", 0, "tool_calls"]]);
});

test("a call cut by max_tokens is dropped when its JSON does not parse, and kept when it does", async () => {
  const call = (json: string): RunEvent[] => [{ kind: "tool_start", index: 0, id: "t", name: "f" }, { kind: "tool_args", index: 0, json }, end("max_tokens")];
  const [cut] = await setup(call('{"a":')).engine.generate(gen());
  assert.deepEqual([cut.toolCalls, cut.finishReason], [[], "length"]);
  const [whole] = await setup(call('{"a":1}')).engine.generate(gen());
  assert.deepEqual([whole.toolCalls.length, whole.finishReason], [1, "tool_calls"]);
  // a call that broke its schema is not to be run, whole or not
  for (const json of ['{"a":"x', '{"a":1}']) {
    const [broken] = await setup([...call(json).slice(0, 2), end("schema_enforcement_failed")]).engine.generate(gen());
    assert.deepEqual([broken.toolCalls, broken.finishReason], [[], "length"]);
  }
  const [bare] = await setup(call("")).engine.generate(gen());
  assert.deepEqual([bare.toolCalls, bare.finishReason], [[], "length"]);
});

// ---- Stop strings

test("no part of a local stop string is sent, whatever the pieces; the earliest one wins", async () => {
  const whole = "one\n \ntwo ENDthree\n\nfour";
  const cases: [string[], string, string | null][] = [
    [["\n\n"], "one\n \ntwo ENDthree", "\n\n"],
    [["\n\n", "END"], "one\n \ntwo ", "END"],
    [["ENDthree\n\nX", "three"], "one\n \ntwo END", "three"],
    [["\n \n\n", "zzz", ""], whole, null],
    [["four"], "one\n \ntwo ENDthree\n\n", "four"],
    [["\n\nfourX"], whole, null],
  ];
  for (const [localStops, expected, stop] of cases) {
    for (const size of [1, 2, 3, 7, 100]) {
      const parts = whole.match(new RegExp(`[^]{1,${size}}`, "g"))!;
      const { engine, upstream } = setup([...text(...parts), end()]);
      const r = recorder();
      const [a] = await engine.generate(gen({ localStops }), r.sink);
      assert.equal(a.text, expected, `${JSON.stringify(localStops)} by ${size}`);
      assert.equal(r.texts().join(""), expected);
      assert.deepEqual([a.stopReason, a.finishReason], [stop, "stop"]);
      if (stop) assert.ok(a.usage.output >= 1 && a.usage.input >= 1);
      else assert.deepEqual(a.usage, USAGE);
      await tick();
      assert.equal(upstream.runs[0].ended, true);
    }
  }
});

test("a stop string ends a run that would go on, and does not wait for it", async () => {
  const { engine, upstream } = setup([...text("a\n", "\nb"), "hang"]);
  const [a] = await engine.generate(gen({ localStops: ["\n\n"] }));
  assert.equal(a.text, "a");
  await tick();
  assert.equal(upstream.open, 0);
  assert.equal(engine.stats().active, 0);
});

test("includeStop keeps the stop string, a local one and the provider's", async () => {
  const [a] = await setup([...text("a\n", "\nb"), end()]).engine.generate(gen({ localStops: ["\n\n"], includeStop: true }));
  assert.equal(a.text, "a\n\n");
  const r = recorder();
  const [b] = await setup([...text("a"), end("stop_sequence", "END")]).engine.generate(gen({ includeStop: true }), r.sink);
  assert.deepEqual([b.text, b.stopReason, r.texts()], ["aEND", "END", ["a", "END"]]);
  const [c] = await setup([...text("a"), end("stop_sequence", "END")]).engine.generate(gen());
  assert.deepEqual([c.text, c.stopReason], ["a", "END"]);
});

test("text held back is sent before a tool call", async () => {
  const r = recorder();
  await setup([...text("Look.\n"), { kind: "tool_start", index: 0, id: "t", name: "f" }, end("tool_use")]).engine.generate(gen({ localStops: ["\n\n"] }), r.sink);
  assert.deepEqual(r.log.map((l) => l[0]), ["text", "text", "start", "args", "done"]);
});

// ---- Unwrapping

test("a Markdown fence around the whole answer goes, streaming too; other fences stay", async () => {
  const cases: [string, string][] = [
    ['```json\n{"a": 1}\n```', '{"a": 1}'],
    ['  \n```\n{"a": [1,\n 2]}\n```\n\n', '{"a": [1,\n 2]}'],
    ['```json {"a":1}```', '{"a":1}'],
    ['```{"a":1}```', '{"a":1}'],
    ['{"a": "```"}', '{"a": "```"}'],
    ['```json\n{"a": "```x"}\n```', '{"a": "```x"}'],
    ['```json\n{"a":', '{"a":'],
    ['{"a":1}\n', '{"a":1}'],
    ['{"a":1}\n\nHope it helps', '{"a":1}'],
    ['Here:\n{"a":"}\\"]"}\nbye', '{"a":"}\\"]"}'],
    ['Here you go: ```json\n{"a":1}\n```', '{"a":1}'],
    ['```json\n{"a":1}```\nHope', '{"a":1}'],
    ['```json\n[1, [2]]\n```', "[1, [2]]"],
    ['```text\nno\n```\n{"a":1}', '{"a":1}'],
    ['[Note] below:\n{"a":1}', '{"a":1}'],
    ['{name} is replaced.\n{ "a":1}', '{ "a":1}'],
    ['```\ntype T\n```\n[1] see\n{"a":1}', '{"a":1}'],
    ['```json\n{\n  "a": {}\n}\n```', '{\n  "a": {}\n}'],
    ["{ ", "{ "],
    ["[]", "[]"],
    ["``", "``"],
    ["```json", "```json"],
    ['```json\n{"a":1}\n```\nHope it helps ``` {', '{"a":1}'],
    ['Here you go:\n```json\n{\n "a":1\n}\n  ```\n', '{\n "a":1\n}'],
    ['Sure.\n\n{"a": "```"}', '{"a": "```"}'],
    ["I cannot.\nSorry {really}", "I cannot.\nSorry {really}"],
    ["[1]", "[1]"],
    ["", ""],
  ];
  for (const [raw, expected] of cases) {
    for (const size of [1, 2, 5, 100]) {
      const r = recorder();
      const [a] = await setup([...text(...(raw.match(new RegExp(`[^]{1,${size}}`, "g")) ?? [])), end()]).engine.generate(gen({ unwrap: "fences" }), r.sink);
      assert.equal(a.text, expected, `${JSON.stringify(raw)} by ${size}`);
      assert.equal(r.texts().join(""), expected);
    }
  }
  // the inside is not held back until the end
  const r = recorder();
  const g = gate();
  const p = setup([...text('```json\n{"a"', ":1"), g.promise, ...text("}\n```"), end()]).engine.generate(gen({ unwrap: "fences" }), r.sink);
  await tick();
  assert.equal(r.texts().join(""), '{"a":1');
  g.open();
  await p;
});

test("a choice is unwrapped, with stop strings on the choice itself", async () => {
  const run = async (raw: string, stop = "end_turn", localStops: string[] = []) =>
    (await setup([...text(...raw), end(stop)]).engine.generate(gen({ unwrap: "choice", localStops })))[0];
  assert.equal((await run('{"choice":"ye\\"s"}')).text, 'ye"s');
  assert.equal((await run('{"choice": 7}')).text, "7");
  const cut = await run('{"choice":"ye', "max_tokens");
  assert.deepEqual([cut.text, cut.finishReason], ["ye", "length"]);
  assert.equal((await run("I cannot do that.", "refusal")).text, "I cannot do that.");
  const stopped = await run('{"choice":"a b"}', "end_turn", [" "]);
  assert.deepEqual([stopped.text, stopped.stopReason, stopped.finishReason], ["a", " ", "stop"]);
});

// ---- Several answers and the queue

test("n answers: the first runs first, the others start at its first event and use its login", async () => {
  const begun = gate();
  const hold = gate();
  const { engine, upstream } = setup([begun.promise, ...text("x"), hold.promise, end()], { logins: new Pool([login("a"), login("b")], { strategy: "round-robin", capFiveHour: 95, capWeek: 98, usagePollMs: 60000 }) });
  const r = recorder();
  const p = engine.generate(gen({ n: 3 }), r.sink);
  await tick();
  assert.equal(upstream.runs.length, 1);
  begun.open();
  await tick();
  assert.deepEqual(upstream.runs.map((x) => x.token), ["tok-a", "tok-a", "tok-a"]);
  hold.open();
  assert.equal((await p).length, 3);
  assert.deepEqual(r.log.filter((l) => l[0] === "done").map((l) => l[1]).sort(), [0, 1, 2]);
});

test("more answers than slots, and more than the queue holds, all come", async () => {
  const { engine, upstream } = setup([...text("x"), end()], { maxActive: 2, queueMax: 1 });
  const both = await Promise.all([engine.generate(gen({ n: 8 })), engine.generate(gen({ n: 8 }))]);
  assert.deepEqual(both.map((b) => b.length), [8, 8]);
  assert.equal(upstream.most, 2);
  const one = setup([...text("x"), end()], { maxActive: 1, queueMax: 1 });
  assert.equal((await one.engine.generate(gen({ n: 5 }))).length, 5);
});

test("a failing answer ends the others", async () => {
  const { engine, upstream } = setup([[...text("x"), "hang"], [fail(400, "no")], [...text("y"), "hang"]]);
  await rejects(engine.generate(gen({ n: 3 })), 400, "invalid_request");
  await tick();
  assert.equal(upstream.open, 0);
  assert.equal(engine.stats().active, 0);
});

test("the queue is first in first out; a full one and a long wait answer 429", async () => {
  const gates = [gate(), gate(), gate()];
  const { engine, upstream } = setup(gates.map((g) => [g.promise, ...text("x"), end()]) as Script[], { maxActive: 1, queueMax: 2, queueWaitMs: 60 });
  const order: number[] = [];
  const ps = gates.map((_, i) => engine.generate(gen()).then(() => order.push(i)));
  const full = await rejects(engine.generate(gen()), 429, "rate_limit_exceeded");
  assert.equal(full.retryAfter, 5);
  assert.deepEqual([engine.stats().active, engine.stats().queued], [1, 2]);
  gates[0].open();
  await ps[0];
  await tick();
  assert.equal(upstream.runs.length, 2);
  await rejects(ps[2], 429, "rate_limit_exceeded");
  gates[1].open();
  await ps[1];
  assert.deepEqual(order, [0, 1]);
  assert.equal(engine.stats().rejected429, 2);
});

// ---- Affinity

test("a conversation goes back to the login that holds its cache, for as long as the cache lives", async () => {
  let now = 0;
  const logins = new Pool([login("a"), login("b"), login("c")], { strategy: "round-robin", capFiveHour: 95, capWeek: 98, usagePollMs: 60000 });
  const { engine, upstream } = setup([...text("x"), end()], { logins, now: () => now });
  const turn = async (affinity: string[], remember: string[], cacheTtl: "5m" | "1h" = "5m") => {
    const g = gen({ affinity, remember });
    g.spec.cacheTtl = cacheTtl;
    await engine.generate(g);
    return upstream.runs.at(-1)!.token.slice(4);
  };
  assert.equal(await turn([], ["k1"]), "a");
  assert.equal(await turn([], ["other"], "1h"), "b");
  assert.equal(await turn(["k1"], ["k2"]), "a");
  assert.equal(await turn(["k2", "k1", "other"], ["k3"]), "a"); // the longest prefix first
  now = 299999;
  assert.equal(await turn(["k3"], ["k4"]), "a");
  now += 300000;
  assert.equal(await turn(["k4"], []), "c"); // expired: the strategy decides
  assert.equal(await turn(["other"], []), "b"); // one hour
  const s = engine.stats();
  assert.deepEqual([s.affinityHits, s.affinityMisses], [4, 1]);
});

test("the memory of conversations has a bound; the least recently used goes first", async () => {
  const { engine } = setup([...text("x"), end()], { affinityMax: 2 });
  const hits = async (key: string) => {
    const before = engine.stats().affinityHits;
    await engine.generate(gen({ affinity: [key] }));
    return engine.stats().affinityHits > before;
  };
  for (const k of ["k1", "k2", "k1", "k3"]) await engine.generate(gen({ remember: [k] }));
  assert.deepEqual([await hits("k1"), await hits("k2"), await hits("k3")], [true, false, true]);
});

// ---- Failover

test("429, 401 and 403 before any output go to another login, and the caller sees nothing of it", async () => {
  for (const status of [429, 401, 403]) {
    const logins = pool("a", "b");
    const { engine, upstream } = setup([[fail(status)], [...text("ok"), end()]], { logins });
    const r = recorder();
    const [a] = await engine.generate(gen({ remember: ["k"], affinity: ["k"] }), r.sink);
    assert.equal(a.text, "ok");
    assert.deepEqual(upstream.runs.map((x) => x.token), ["tok-a", "tok-b"]);
    assert.deepEqual(r.texts(), ["ok"]);
    assert.equal(engine.stats().failovers, 1);
    assert.equal(logins.report().logins[0].usable, false);
    assert.ok(logins.report().logins.every((l) => l.inflight === 0));
  }
});

test("when every login refuses, the caller gets the refusal, each login tried once", async () => {
  const all = setup([fail(429)], { logins: pool("a", "b", "c") });
  const err = await rejects(all.engine.generate(gen()), 429, "rate_limit_exceeded");
  assert.ok(err.retryAfter! > 0 && err.retryAfter! <= 60);
  assert.equal(all.upstream.runs.length, 3);
  const bad = setup([fail(401)]);
  await rejects(bad.engine.generate(gen()), 503, "simulation_credential_invalid");
  assert.equal(bad.upstream.runs.length, 2);
  await rejects(bad.engine.generate(gen()), 503, "simulation_credential_invalid");
  assert.equal(bad.upstream.runs.length, 2);
});

test("a provider failure is tried once more on the same login, then answered with 502", async () => {
  for (const e of [fail(529), fail(500), fail(undefined, "ECONNRESET")]) {
    const { engine, upstream } = setup([[e], [...text("ok"), end()]]);
    assert.equal((await engine.generate(gen()))[0].text, "ok");
    assert.deepEqual(upstream.runs.map((x) => x.token), ["tok-a", "tok-a"]);
    const twice = setup([e]);
    await rejects(twice.engine.generate(gen()), 502, "backend_error");
    assert.equal(twice.upstream.runs.length, 2);
  }
  // at most one more than there are logins
  const mixed = setup([[fail(529)], [fail(429)], [fail(500)], [...text("never")]]);
  await rejects(mixed.engine.generate(gen()), 502, "backend_error");
  assert.equal(mixed.upstream.runs.length, 3);
});

test("a run that throws, or stops without an end, is a provider failure", async () => {
  await rejects(setup((() => { throw new Error("spawn failed"); }) as unknown as Script).engine.generate(gen()), 502, "backend_error");
  await rejects(setup(() => []).engine.generate(gen()), 502, "backend_error");
  const throws = { run: () => { throw new Error("no"); }, stats: () => ({ warm: 0, warmHits: 0, coldStarts: 0 }), close: async () => {} } as Upstream;
  await rejects(setup([], { upstream: throws }).engine.generate(gen()), 502, "backend_error");
});

test("once a delta is out there is no second run; without a sink there still is one, with nothing kept of the first", async () => {
  const script: Script[] = [[...text("half"), fail(529)], [...text("whole"), end()]];
  const streamed = setup(script);
  const r = recorder();
  await rejects(streamed.engine.generate(gen(), r.sink), 502, "backend_error");
  assert.equal(streamed.upstream.runs.length, 1);
  assert.deepEqual(r.log, [["text", 0, "half"]]);
  assert.equal((await setup(script).engine.generate(gen()))[0].text, "whole");
  // text held back has not reached the caller
  const held = recorder();
  await setup([[...text("\n"), fail(529)], [...text("whole"), end()]]).engine.generate(gen({ localStops: ["\n\n"] }), held.sink);
  assert.deepEqual(held.texts(), ["whole"]);
});

test("a login pool that gives a tried login again does not loop", async () => {
  let taken = 0;
  const logins: Logins = { size: 1, acquire: () => (taken++, { name: "x", token: "t" }), release: () => void taken--, failed() {}, observe() {} };
  const { engine, upstream } = setup([fail(429)], { logins });
  const err = await rejects(engine.generate(gen()), 429, "rate_limit_exceeded");
  assert.deepEqual([err.retryAfter, upstream.runs.length, taken], [30, 1, 0]);
});

test("the provider's words on a login's limits reach the pool", async () => {
  const logins = pool("a", "b");
  const info: LimitInfo = { window: "five_hour", utilization: 1, resetsAt: Math.floor(Date.now() / 1000) + 3600, rejected: true };
  const { engine, upstream } = setup([[{ kind: "limit", info }, fail(429)], [...text("ok"), end()]], { logins });
  await engine.generate(gen());
  assert.equal(upstream.runs[1].token, "tok-b");
  assert.ok(Date.parse(logins.report().logins[0].coolingUntil!) > Date.now() + 3500000);
});

test("200 requests at once over three logins, one of them refused: all are answered", async () => {
  const logins = new Pool(["a", "b", "c"].map(login), { strategy: "round-robin", capFiveHour: 95, capWeek: 98, usagePollMs: 60000, fetch: (async () => new Response("{}", { status: 500 })) as typeof fetch });
  const { engine, upstream } = setup((_, token) => (token === "tok-b" ? [fail(429)] : [...text("ok"), end()]), { logins, queueMax: 200, maxActive: 8 });
  const all = await Promise.all(Array.from({ length: 200 }, () => engine.generate(gen())));
  assert.ok(all.every(([a]) => a.text === "ok"));
  const by = (t: string) => upstream.runs.filter((r) => r.token === t).length;
  assert.equal(by("tok-a") + by("tok-c"), 200);
  assert.ok(Math.abs(by("tok-a") - by("tok-c")) <= 8 && by("tok-b") <= 8, `${by("tok-a")} ${by("tok-b")} ${by("tok-c")}`);
  assert.equal(upstream.most, 8);
  assert.ok(logins.report().logins.every((l) => l.inflight === 0));
});

// ---- What models refuse

/** A model that refuses while `refuses` says so. */
const picky = (refuses: (b: ProviderBody) => string | undefined): Script => (spec) => {
  const why = refuses(spec.body);
  return why ? [fail(400, why)] : [...text("ok"), end()];
};

test("a country the provider does not search from is left out, for whoever names it next too", async () => {
  const search = (country: string, city?: string) => ({ type: "web_search_20250305", name: "web_search", user_location: { type: "approximate", country, ...(city && { city }) } });
  const countryOf = (b: any) => b.tools?.[0].user_location?.country;
  const { engine, upstream } = setup(picky((b) => (countryOf(b) === "OM" ? "tools.0.web_search_20250305: Country code OM is not supported." : undefined)));
  const ask = async (tool: object) => {
    const g = gen({ body: { tools: [tool] as never } });
    await engine.generate(g);
    return [g.ignored, (upstream.runs.at(-1)!.spec.body.tools as any)[0].user_location, upstream.runs.length];
  };
  const field = "web_search_options.user_location";
  assert.deepEqual(await ask(search("OM", "Muscat")), [[field], { type: "approximate", city: "Muscat" }, 2]);
  assert.deepEqual(await ask(search("OM")), [[field], undefined, 3]);
  assert.deepEqual(await ask(search("DE")), [[], { type: "approximate", country: "DE" }, 4]);
  // refused at the same moment, each is asked again
  const both = setup(picky((b) => (countryOf(b) === "OM" ? "tools.0.web_search_20250305: Country code OM is not supported." : undefined)));
  await Promise.all([1, 2, 3].map(() => both.engine.generate(gen({ body: { tools: [search("OM")] as never } }))));
  assert.equal(both.upstream.runs.length, 6);
});

test("a field a model refuses is dropped, named, and not sent to that model again", async () => {
  for (const [field, name, message] of [
    ["temperature", "temperature", "`temperature` is deprecated for this model."],
    ["temperature", "temperature", "temperature: this field is not supported"],
    ["top_p", "top_p", "This model does not support the top_p parameter."],
    ["top_k", "top_k", '{"type":"error","error":{"type":"invalid_request_error","message":"top_k is unsupported on this model"}}'],
  ] as const) {
    const { engine, upstream } = setup(picky((b) => (b[field] !== undefined ? message : undefined)));
    const ask = async (model: string) => {
      const g = gen({ model, body: { [field]: 0.5 } });
      await engine.generate(g);
      return g.ignored;
    };
    assert.deepEqual(await ask("m1"), [name]);
    assert.equal(upstream.runs.length, 2);
    assert.deepEqual(await ask("m1"), [name]);
    assert.equal(upstream.runs.length, 3);
    await ask("m2");
    assert.equal(upstream.runs.length, 5); // each model for itself
    const plain = gen();
    await engine.generate(plain);
    assert.deepEqual(plain.ignored, []);
    assert.equal(engine.stats().upstreamErrors, 0);
  }
});

test("of temperature and top_p together only top_p goes", async () => {
  const { engine, upstream } = setup(picky((b) => (b.temperature !== undefined && b.top_p !== undefined ? "`temperature` and `top_p` cannot both be specified for this model. Please use only one." : undefined)));
  const g = gen({ body: { temperature: 0.2, top_p: 0.9 } });
  await engine.generate(g);
  assert.deepEqual([upstream.runs[1].spec.body.temperature, upstream.runs[1].spec.body.top_p, g.ignored], [0.2, undefined, ["top_p"]]);
  const alone = gen({ body: { top_p: 0.9 } });
  await engine.generate(alone);
  assert.equal(upstream.runs[2].spec.body.top_p, 0.9);
});

test("the ways of thinking a model wants are learned, several in a row", async () => {
  const wants = setup(picky((b) => ((b.thinking?.type ?? "disabled") === "disabled" ? 'thinking.type: "disabled" is not supported for this model; use "between_tools" instead' : undefined)));
  for (const body of [{}, { thinking: { type: "disabled" } }]) await wants.engine.generate(gen({ body }));
  assert.equal(wants.upstream.runs.length, 3);
  assert.deepEqual(wants.upstream.runs[2].spec.body.thinking, { type: "between_tools" });

  const old = setup(picky((b) =>
    b.thinking?.type === "adaptive" ? "adaptive thinking is not supported on this model"
    : b.output_config?.effort ? "This model does not support the effort parameter."
    : undefined));
  const format = { type: "json_schema", schema: {} };
  const g = gen({ body: { thinking: { type: "adaptive", display: "summarized" }, output_config: { effort: "high", format } } });
  await old.engine.generate(g);
  assert.equal(old.upstream.runs.length, 3);
  const sent = old.upstream.runs[2].spec.body;
  assert.deepEqual([sent.thinking, sent.output_config, sent.max_tokens], [{ type: "enabled", budget_tokens: 16384 }, { format }, 16484]);
  assert.deepEqual(g.ignored, ["reasoning_effort"]);
  assert.equal(g.spec.body.max_tokens, 100); // the request itself is not changed
  await old.engine.generate(gen({ body: { thinking: { type: "adaptive" }, output_config: { effort: "max" } } }));
  assert.deepEqual(old.upstream.runs[3].spec.body.thinking, { type: "enabled", budget_tokens: 16384 });
});

test("a model that refuses all the same is answered, not asked for ever; the answers of one request learn together", async () => {
  const { engine, upstream } = setup([fail(400, "temperature is deprecated for this model")]);
  const err = await rejects(engine.generate(gen({ body: { temperature: 1 } })), 400, "invalid_request");
  assert.equal(err.message, "temperature is deprecated for this model");
  assert.equal(upstream.runs.length, 2);
  const many = setup(picky((b) => (b.temperature !== undefined ? "temperature is deprecated for this model" : undefined)));
  const gs = Array.from({ length: 4 }, () => gen({ n: 2, body: { temperature: 1 } }));
  await Promise.all(gs.map((g) => many.engine.generate(g)));
  assert.ok(gs.every((g) => g.ignored.length === 1));
});

test("a refusal that quotes the caller teaches nothing", async () => {
  for (const message of [
    "messages.0.content.0.text: 'temperature is not supported for this model'",
    "tools.0.name: 'temperature' is not supported",
    'tools.0.input_schema: keyword "effort" is not supported',
    "messages.1: thinking must be between_tools",
    "Invalid value 'temperature is deprecated'",
  ]) {
    const { engine, upstream } = setup([fail(400, message)]);
    await rejects(engine.generate(gen({ body: { temperature: 0.5, output_config: { effort: "low" } } })), 400, "invalid_request");
    assert.equal(upstream.runs.length, 1, message);
  }
});

// ---- Errors

test("provider errors in the OpenAI shape", async () => {
  const cases: [number | undefined, string, number, string, string | null, string?][] = [
    [400, "prompt is too long: 210000 tokens > 200000 maximum", 400, "context_length_exceeded", "messages"],
    [undefined, "Prompt is too long", 400, "context_length_exceeded", "messages"],
    [400, "input length and `max_tokens` exceed context limit: 1 + 2 > 2", 400, "context_length_exceeded", "messages"],
    [400, "messages: roles must alternate", 400, "invalid_request", null, "messages: roles must alternate"],
    [400, '{"type":"error","error":{"message":"tools: bad"}}', 400, "invalid_request", null, "tools: bad"],
    [400, "", 400, "invalid_request", null, "the request was refused"],
    [400, "max_tokens: 100000 > 64000, which is the maximum allowed number of output tokens for m1", 400, "invalid_request", "max_tokens", "max_tokens: 100000 > 64000, which is the maximum allowed number of output tokens for this model"],
    [400, "m1-20260101 and m10 are bad", 400, "invalid_request", null, "this model and m10 are bad"],
    [413, "Request too large", 413, "request_too_large", null],
    [404, "model: claude-x", 404, "model_not_found", "model", "model not found"],
    [400, "Your credit balance is too low", 429, "rate_limit_exceeded", null],
    [400, "You have reached your specified API usage limits. You will regain access on 2026-09-01 at 00:00 UTC.", 429, "rate_limit_exceeded", null],
    [400, "You have reached your specified workspace API usage limits. You will regain access on 2026-09-01 at 00:00 UTC.", 429, "rate_limit_exceeded", null],
    [429, "You have reached your API usage limits: your organization has crossed its monthly API usage threshold.", 429, "rate_limit_exceeded", null],
    [400, "This organization has been disabled.", 503, "simulation_credential_invalid", null],
  ];
  for (const [status, message, to, code, param, words] of cases) {
    const err = await rejects(setup([fail(status, message)]).engine.generate(gen()), to, code);
    assert.equal(err.param, param);
    if (words) assert.equal(err.message, words);
  }
});

test("an error message never holds a token or the name of a login", async () => {
  const { engine } = setup([fail(400, "bad tok-acct-7 for acct-7, sk-ant-oat01-AbC_d-9 and acct-77")], { logins: pool("acct-7") });
  const err = await rejects(engine.generate(gen()), 400, "invalid_request");
  assert.equal(err.message, "bad [redacted] for [redacted], [redacted] and acct-77");
});

test("a run gets the place of its login's key, and the pool hears until when a spent account rests", async () => {
  const failed: unknown[][] = [];
  const given = { name: "k", token: "tok-k", key: { platform: "aws", region: "eu-west-1", workspaceId: "w" } } as const;
  let left = 3;
  const logins: Logins = { size: 1, acquire: () => { if (!left--) throw new HttpError(429, "rate_limit_exceeded", "x", 600); return given; }, release() {}, failed: (...a) => void failed.push(a), observe() {} };
  const day = Date.parse("2026-09-01T00:00Z");
  for (const [status, message, until] of [
    [429, "You have reached your API usage limits: x. You will regain access on 2026-09-01 at 00:00 UTC.", day],
    [429, "You have reached your API usage limits.", Infinity],
    [400, "Your credit balance is too low to access the Anthropic API.", Infinity],
    [402, "There's an issue with your billing or payment information.", Infinity],
    [429, "slow down", undefined],
  ] as const) {
    left = 1;
    const { engine, upstream } = setup([fail(status, message)], { logins });
    const err = await rejects(engine.generate(gen()), 429, "rate_limit_exceeded");
    assert.equal(err.retryAfter, 600);
    assert.deepEqual(upstream.runs[0]!.key, given.key);
    assert.deepEqual(failed.pop(), ["k", "tok-k", 429, "m1", { spentUntil: until, doubtful: false, said: message }]);
  }
});

test("a key beside sign-ins: who rests, who answers, and what the caller hears", async () => {
  const ARN = "User: arn:aws:sts::123456789012:assumed-role/r/s is not authorized to perform: aws-external-anthropic:CreateInference on wrkspc_01Ab";
  const ok = [...text("ok"), end()];
  const extra = fail(429, "Extra usage is required for long context requests.");
  const odd = fail(403, "Request not allowed");
  // what each login answers; the outcome; who is at rest afterwards, with its seconds
  const cases: [string, Record<string, Step[]>, [number, number | undefined] | "ok", Record<string, number>][] = [
    ["an odd request does not send all others to the key", { a: [odd], k: ok }, "ok", {}],
    ["nor do words of a key in the refusal of a sign-in", { a: [fail(403, "Your API key does not have permission to use the specified resource.")], b: [fail(403, "Your organization or workspace is not allowed to perform this operation.")] }, [403, undefined], {}],
    ["a key that another key shows to be at fault rests", { k: [odd], k2: ok }, "ok", { k: 300 }],
    ["two sign-ins refuse what the key may", { a: [extra], b: [extra], k: ok }, "ok", {}],
    ["and what it may not either", { a: [extra], b: [extra], k: [extra] }, [400, undefined], {}],
    ["the wait is that of the spent key", { a: [extra], k: [fail(402, "billing")] }, [429, 600], { k: 600 }],
    ["a key without permission beside a limited sign-in", { a: [fail(429, "limit")], k: [fail(403, ARN)] }, [429, 60], { a: 60, k: 300 }],
    ["a refusal nobody knows, beside a limited sign-in", { a: [fail(429, "limit")], k: [odd] }, [429, 60], { a: 60 }],
    ["the same refusal by both is one of the request", { a: [odd], k: [odd] }, [403, undefined], {}],
    ["so is one by a sign-in, when the key has no permission", { a: [odd], k: [fail(403, ARN)] }, [403, undefined], { k: 300 }],
    ["and it stays one, whatever happens to the next login", { a: [odd], b: [odd], k: [fail(401, "x")] }, [403, undefined], { k: 300 }],
    ["or when the next one is limited", { a: [odd], b: [odd], k: [fail(429, "limit")] }, [403, undefined], { k: 10 }],
    ["a key without permission, alone", { k: [fail(403, ARN)] }, [503, undefined], { k: 300 }],
    ["a refusal nobody knows, of a key alone", { k: [odd] }, [503, undefined], {}],
    ["a spent key and a good one", { k: [fail(402, "billing")], k2: ok }, "ok", { k: 600 }],
  ];
  for (const [what, answers, outcome, resting] of cases) {
    let now = 0;
    const names = Object.keys(answers);
    const logins = new Pool(names.map((n) => (n[0] === "k" ? { ...login(n), key: { platform: "anthropic" } } : login(n))), {
      strategy: "fill-first", capFiveHour: 95, capWeek: 98, usagePollMs: 60000, now: () => now, fetch: (async () => new Response("{}", { status: 500 })) as typeof fetch,
    });
    const { engine, upstream } = setup((_, token) => answers[token.replace("tok-", "")]!, { logins });
    if (outcome === "ok") await engine.generate(gen());
    else {
      const err = await engine.generate(gen()).then(() => assert.fail(what), (e: HttpError) => e);
      assert.deepEqual([err.status, err.retryAfter], outcome, `${what}: ${err.message}`);
      assert.doesNotMatch(err.message, /arn:|\d{12}|wrkspc_|assumed-role/, what);
    }
    assert.deepEqual(upstream.runs.map((r) => r.token), names.map((n) => `tok-${n}`), what);
    const free = () => logins.report().logins.filter((l) => l.usable).map((l) => l.name);
    assert.deepEqual(free(), names.filter((n) => !(n in resting)), what);
    for (const [n, s] of Object.entries(resting)) {
      now = s * 1000 - 1;
      assert.ok(!free().includes(n), `${what}: ${n} rests ${s} s`);
      now = s * 1000;
      assert.ok(free().includes(n), `${what}: ${n} is back after ${s} s`);
      now = 0;
    }
  }
});

test("a login that goes while it is asked once more leaves a wait, not a bare 429", async () => {
  const logins = pool("a", "b");
  const { engine } = setup((_, token) => {
    if (token === "tok-a") return [fail(429, "Extra usage is required for long context requests.")];
    logins.failed("b", "tok-b", 401); // another run hears it
    return [fail(529, "overloaded")];
  }, { logins });
  const err = await rejects(engine.generate(gen()), 429, "rate_limit_exceeded");
  assert.equal(err.retryAfter, 60);
});

test("the deadline answers 504 and ends the run", async () => {
  const { engine, upstream } = setup(["hang"], { stepTimeoutMs: 20 });
  await rejects(engine.generate(gen()), 504, "backend_timeout");
  await tick();
  assert.deepEqual([upstream.open, engine.stats().active, engine.stats().upstreamErrors], [0, 0, 1]);
});

// ---- Leaving

test("a caller that leaves ends its runs, in the queue, in the pause and in mid-stream", async () => {
  const { engine, upstream } = setup([...text("x"), "hang"], { maxActive: 1 });
  const [one, two] = [new AbortController(), new AbortController()];
  const r = recorder();
  const running = engine.generate(gen({ n: 3 }), r.sink, one.signal);
  const waiting = engine.generate(gen(), undefined, two.signal);
  await tick();
  two.abort();
  await assert.rejects(waiting, Disconnected);
  one.abort();
  await assert.rejects(running, Disconnected);
  await tick();
  assert.deepEqual([upstream.open, upstream.runs.length, engine.stats().active, engine.stats().queued], [0, 1, 0, 0]);
  await assert.rejects(engine.generate(gen(), undefined, one.signal), Disconnected);

  const pausing = setup([fail(529)], { backoffMs: 60000 });
  const three = new AbortController();
  const p = pausing.engine.generate(gen(), undefined, three.signal);
  await tick();
  three.abort();
  await assert.rejects(p, Disconnected);
  await tick();
  assert.equal(pausing.engine.stats().active, 0);
});

test("a sink that throws ends the run", async () => {
  const { engine, upstream } = setup([...text("x"), "hang"]);
  const { sink } = recorder();
  sink.text = () => { throw new Error("socket gone"); };
  await assert.rejects(engine.generate(gen(), sink), /socket gone/);
  await tick();
  assert.deepEqual([upstream.open, engine.stats().active], [0, 0]);
});

test("shutdown ends the queued and the running requests, waits for the children, closes the upstream and refuses new ones", async () => {
  const { engine, upstream } = setup([...text("x"), "hang"], { maxActive: 1 });
  const ps = [engine.generate(gen({ n: 2 })), engine.generate(gen())].map((p) => rejects(p, 502, "backend_error"));
  await tick();
  await engine.shutdown();
  for (const e of await Promise.all(ps)) assert.match(e.message, /shutting down/);
  assert.deepEqual([upstream.open, upstream.closed, engine.stats().active, engine.stats().queued], [0, true, 0, 0]);
  await rejects(engine.generate(gen()), 502, "backend_error");
});

test("a slot is free only when its child has gone, while the answer does not wait", async () => {
  const going = gate();
  const upstream: Upstream = {
    async *run() {
      try {
        yield* [...text("x"), end()];
      } finally {
        await going.promise;
      }
    },
    stats: () => ({ warm: 0, warmHits: 0, coldStarts: 0 }),
    close: async () => {},
  };
  const { engine } = setup([], { upstream, maxActive: 1 });
  await engine.generate(gen());
  assert.equal(engine.stats().active, 1);
  going.open();
  await tick();
  assert.equal(engine.stats().active, 0);
});

// ---- Whose fault a refusal is, and what a cut run cost

const three = (o: object = {}) => new Pool(["a", "b", "c"].map(login), { strategy: "fill-first", capFiveHour: 95, capWeek: 98, usagePollMs: 60000, fetch: (async () => new Response("{}", { status: 500 })) as typeof fetch, ...o });
const usable = (p: Pool) => p.report().logins.map((l) => l.usable);

test("a refusal of the request itself rests no login: one other login is asked, then the caller has the answer", async () => {
  for (const [status, message, to, code] of [
    [403, "Your organization does not have access to model m1.", 403, "permission_denied"],
    [429, "extra usage is required for long context requests", 400, "invalid_request"],
  ] as const) {
    const logins = three();
    const { engine, upstream } = setup((s) => (s.model === "m1" ? [fail(status, message)] : [...text("ok"), end()]), { logins });
    for (let i = 0; i < 3; i++) {
      const err = await rejects(engine.generate(gen()), to, code);
      assert.equal(err.message, message.replace("m1", "this model"));
    }
    assert.equal(upstream.runs.length, 6);
    assert.equal(engine.stats().upstreamErrors, 0);
    assert.deepEqual(usable(logins), [true, true, true]);
    assert.equal((await engine.generate(gen({ model: "m2" })))[0].text, "ok");
  }
  // the plan of the other login allows it
  const logins = three();
  const { engine } = setup((_, t) => (t === "tok-a" ? [fail(429, "Extra usage is required")] : [...text("ok"), end()]), { logins });
  assert.equal((await engine.generate(gen()))[0].text, "ok");
  assert.deepEqual(usable(logins), [true, true, true]);
});

test("a 403 without a reason rests a login only once another has taken the same request; a 429 at once", async () => {
  for (const [status, to, code] of [[429, 429, "rate_limit_exceeded"], [403, 403, "permission_denied"]] as const) {
    const all = three();
    const no = setup([fail(status, "no")], { logins: all });
    await rejects(no.engine.generate(gen()), to, code);
    assert.equal(no.upstream.runs.length, 3);
    assert.deepEqual(usable(all), Array(3).fill(status === 403));
    const some = three();
    await setup((_, t) => (t === "tok-c" ? [...text("ok"), end()] : [fail(status, "no")]), { logins: some }).engine.generate(gen());
    assert.deepEqual(usable(some), [false, false, true]);
  }
  // the login is named as the one at fault
  for (const [status, message] of [[401, "x"], [403, "Your account does not have access to Claude. Please login again"], [429, "You've hit your usage limit"]] as const) {
    const logins = three();
    await engineFails(logins, status, message);
    assert.deepEqual(usable(logins), [false, false, false], message);
  }
});
const engineFails = (logins: Pool, status: number, message: string) => assert.rejects(setup([fail(status, message)], { logins }).engine.generate(gen()), HttpError);

test("a family's used-up week fails over for its models and leaves the others alone", async () => {
  const logins = three();
  const info: LimitInfo = { window: "seven_day", family: "opus", resetsAt: Math.floor(Date.now() / 1000) + 432000, rejected: true };
  const { engine, upstream } = setup((s) => (s.model.includes("opus") ? [{ kind: "limit", info }, fail(429)] : [...text("ok"), end()]), { logins });
  for (let i = 0; i < 2; i++) assert.ok((await rejects(engine.generate(gen({ model: "claude-opus-5-6" })), 429, "rate_limit_exceeded")).retryAfter! > 430000);
  assert.equal(upstream.runs.length, 3);
  assert.equal((await engine.generate(gen({ model: "claude-sonnet-5-5" })))[0].text, "ok");
});

test("one key shared by many callers does not hold all runs on one login", async () => {
  const hold = gate();
  const { engine, upstream } = setup([...text("x"), hold.promise, end()], { logins: three({ strategy: "least-utilized" }), maxActive: 12 });
  const all = Array.from({ length: 12 }, () => engine.generate(gen({ affinity: ["shared"], remember: ["shared"] })));
  await tick();
  const by = ["a", "b", "c"].map((n) => upstream.runs.filter((r) => r.token === `tok-${n}`).length);
  assert.ok(Math.max(...by) - Math.min(...by) <= 3, String(by));
  hold.open();
  await Promise.all(all);
});

test("a cut, a failed and an aborted run have the provider's counts of the prompt", async () => {
  const begun: RunEvent = { kind: "usage", usage: { input: 5, cacheRead: 9000, cacheWrite: 7, output: 1, reasoning: 0 } };
  const cut = setup([begun, ...text("abcdefgh\n", "more"), end()]);
  const [a] = await cut.engine.generate(gen({ localStops: ["\n"] }));
  assert.deepEqual(a.usage, { input: 5, cacheRead: 9000, cacheWrite: 7, output: 2, reasoning: 0 });
  assert.deepEqual(cut.engine.stats().tokens, a.usage);

  const left = setup([begun, ...text("abcdefgh"), "hang"]);
  const caller = new AbortController();
  const p = left.engine.generate(gen(), undefined, caller.signal);
  await tick();
  caller.abort();
  await assert.rejects(p, Disconnected);
  await tick();
  assert.deepEqual(left.engine.stats().tokens, a.usage);

  // it is no delta: a failure after it is still tried again
  const again = setup([[begun, fail(529)], [begun, ...text("ok"), end()]]);
  const r = recorder();
  assert.deepEqual((await again.engine.generate(gen(), r.sink))[0].usage, USAGE);
  assert.equal(again.engine.stats().tokens.cacheRead, 9000 + USAGE.cacheRead);
});

test("a caller that leaves in the very moment its run gets a slot ends it", async () => {
  const { engine, upstream } = setup([...text("x"), "hang"]);
  const caller = new AbortController();
  const p = engine.generate(gen(), undefined, caller.signal);
  caller.abort();
  await assert.rejects(p, Disconnected);
  await tick();
  assert.deepEqual([upstream.runs.length, engine.stats().active], [0, 0]);
});

// ---- Runs that nobody waits for

test("background runs take half of the places, stand behind the callers and out of their count", async () => {
  const [held, late] = [gate(), gate()];
  const { engine, upstream } = setup((spec) => [spec.model === "slow" ? held.promise : late.promise, ...text("x"), end()], { maxActive: 4, queueMax: 1 });
  const background = Array.from({ length: 6 }, () => engine.generate(gen({ model: "slow", tier: "background" })));
  await tick();
  assert.deepEqual([upstream.open, engine.stats().queued], [2, 4]);
  // the callers have the other half, and their own queue
  const callers = Array.from({ length: 3 }, () => engine.generate(gen()));
  await tick();
  assert.deepEqual([upstream.open, engine.stats().queued], [4, 5]);
  await rejects(engine.generate(gen()), 429, "rate_limit_exceeded");
  late.open();
  assert.equal((await Promise.all(callers)).length, 3);
  assert.equal(upstream.runs.filter((r) => r.spec.model === "slow").length, 2);
  held.open();
  assert.equal((await Promise.all(background)).length, 6);
  assert.deepEqual([engine.stats().active, engine.stats().queued], [0, 0]);
  // with one place there is one for them too
  assert.equal((await setup([...text("x"), end()], { maxActive: 1 }).engine.generate(gen({ tier: "background" })))[0].text, "x");
});

test("the organizations take turns with the runs that nobody waits for", async () => {
  for (const [maxActive, most] of [[1, 1], [4, 2]]) {
    const gates = Array.from({ length: 12 }, gate);
    const order: string[] = [];
    const { engine, upstream } = setup((spec) => [gates[order.push(spec.model) - 1].promise, ...text("x"), end()], { maxActive });
    const runs = [..."aaaaaabbc"].map((o) => engine.generate(gen({ model: o, tier: "background", organization: o })));
    await tick();
    assert.equal(upstream.open, most);
    for (const g of gates) {
      g.open();
      await tick();
    }
    await Promise.all(runs);
    assert.equal(order.join(""), most === 1 ? "abcabaaaa" : "aabcabaaa");
    assert.deepEqual([engine.stats().active, engine.stats().queued], [0, 0]);
  }
});

test("a background run that is given up leaves the queue", async () => {
  const held = gate();
  const { engine } = setup([held.promise, ...text("x"), end()], { maxActive: 1 });
  const first = engine.generate(gen({ tier: "background" }));
  const gone = new AbortController();
  const second = engine.generate(gen({ tier: "background" }), undefined, gone.signal);
  await tick();
  gone.abort();
  await assert.rejects(second, Disconnected);
  assert.equal(engine.stats().queued, 0);
  held.open();
  await first;
});

// ---- Who goes first

/** One place, held; then everybody asks at once. The order in which they get it, by the names of their models. */
async function orderOf(asked: Partial<Generation & { model: string }>[]): Promise<string> {
  const held = gate();
  const order: string[] = [];
  const { engine } = setup((spec) => [spec.model === "held" ? held.promise : (order.push(spec.model), undefined), ...text("x"), end()].filter(Boolean) as Step[], { maxActive: 1 });
  const first = engine.generate(gen({ model: "held", organization: "h" }));
  const runs = asked.map((o) => engine.generate(gen(o)));
  await tick();
  held.open();
  await Promise.all([first, ...runs]);
  await tick();
  assert.deepEqual([engine.stats().active, engine.stats().queued], [0, 0]);
  return order.join("");
}

test("tiers go in their order, whoever came first", async () => {
  assert.equal(await orderOf([{ model: "b", tier: "background" }, { model: "f", tier: "flex" }, { model: "d" }, { model: "p", tier: "priority" }, { model: "e", tier: "default" }, { model: "q", tier: "priority" }]), "pqdefb");
  // the further answers of a request keep its tier
  assert.equal(await orderOf([{ model: "d", principal: "other" }, { model: "p", tier: "priority", n: 3 }]), "pppd");
});

test("a lower priority goes first among one caller's requests of one tier, and passes nobody else's", async () => {
  assert.equal(await orderOf([{ model: "a" }, { model: "b", priority: 5 }, { model: "c", priority: -1 }, { model: "d" }, { model: "e", priority: 9, tier: "priority" }]), "ecadb");
  assert.equal(await orderOf([{ model: "a", organization: "one" }, { model: "b", organization: "one" }, { model: "c", organization: "two", priority: -9 }, { model: "d", organization: "two", priority: -10 }]), "adbc");
  assert.equal(await orderOf([{ model: "a", organization: "two" }, { model: "b", organization: "one", priority: -9 }, { model: "c", organization: "two", priority: -1 }]), "cba");
  assert.equal(await orderOf([{ model: "a", principal: "one" }, { model: "b", principal: "two", priority: -9 }, { model: "c", principal: "one", priority: -1 }]), "cba");
});

test("the organizations take turns, and the callers of one with its turns", async () => {
  const of = (organization: string, principal: string) => (model: string) => ({ model, organization, principal });
  const [a, b, c] = [of("one", "cinema"), of("one", "talks"), of("two", "cinema")];
  assert.equal(await orderOf([a("1"), a("2"), a("3"), b("4"), c("5"), c("6")]), "154623");
});

test("what an organization or a caller gets in one tier takes none of its turns in another", async () => {
  for (const [one, two] of [[{ organization: "one" }, { organization: "two" }], [{ principal: "one" }, { principal: "two" }]]) {
    assert.equal(await orderOf([{ model: "p", tier: "priority", ...one }, { model: "d", ...one }, { model: "e", ...two }, { model: "f", ...two }]), "pdef");
  }
});

test("what a caller has at work does not push its next request back", async () => {
  const held = gate();
  const { engine } = setup((spec) => [...text("x"), spec.model === "long" ? held.promise : new Promise((r) => setTimeout(r, 2)), end()], { maxActive: 4, queueWaitMs: 300 });
  const long = [engine.generate(gen({ model: "long", organization: "a" })), engine.generate(gen({ model: "long", organization: "a", tier: "background" }))];
  await tick();
  let busy = true;
  const others = Array.from({ length: 12 }, async (_, i) => {
    while (busy) await engine.generate(gen({ organization: `o${i}` })).catch(() => {});
  });
  await tick();
  assert.equal((await engine.generate(gen({ organization: "a" })))[0].text, "x");
  busy = false;
  held.open();
  await Promise.all([...long, ...others]);
});

test("a caller's begun request is finished before its next one, and each answer is a turn", async () => {
  assert.equal(await orderOf([{ model: "a", n: 3 }, { model: "b", priority: -9, tier: "flex" }, { model: "c" }]), "aaacb");
  assert.equal(await orderOf([{ model: "a", n: 3, organization: "one" }, { model: "b", organization: "two" }, { model: "c", organization: "two" }]), "abaca");
  // many prompts of one request pass nobody
  const [more, two] = [(model: string) => ({ model, organization: "one", further: true }), { model: "d", organization: "two" }];
  assert.equal(await orderOf([more("a"), more("b"), more("c"), two]), "adbc");
  assert.equal(await orderOf([{ model: "d", organization: "one" }, more("a")]), "da");
  // and what waits of a begun request takes no room of the others
  const held = gate();
  const { engine } = setup([...text("x"), held.promise, end()], { maxActive: 1, queueMax: 1 });
  const all = [engine.generate(gen({ n: 5 }))];
  await tick();
  all.push(engine.generate(gen()));
  await tick();
  assert.equal(engine.stats().queued, 5);
  held.open();
  assert.deepEqual((await Promise.all(all)).map((a) => a.length), [5, 1]);
});

test("further answers come through behind steady callers of a higher tier", async () => {
  const { engine } = setup((spec) => [...text("x"), new Promise((r) => setTimeout(r, 2)), end()], { maxActive: 2, queueWaitMs: 40 });
  let busy = true;
  const many = engine.generate(gen({ n: 3 }));
  const others = Array.from({ length: 4 }, async () => {
    while (busy) await engine.generate(gen({ tier: "priority" })).catch(() => {});
  });
  const late = setTimeout(() => (busy = false), 5000);
  assert.equal((await many).length, 3);
  assert.equal(busy, true);
  clearTimeout(late);
  busy = false;
  await Promise.all(others);
});

test("overdue answers take at most every second place", async () => {
  const held = gate();
  const order: string[] = [];
  const { engine } = setup((spec) => [...text("x"), order.push(spec.model) === 1 ? held.promise : Promise.resolve(), end()], { maxActive: 1, queueWaitMs: 300 });
  const runs: Promise<unknown>[] = [engine.generate(gen({ model: "a", n: 4 }))];
  await new Promise((r) => setTimeout(r, 350));
  runs.push(...[1, 2, 3].map(() => engine.generate(gen({ model: "p", tier: "priority" }))));
  held.open();
  await Promise.all(runs);
  assert.equal(order.join(""), "aapapap");
});

test("callers that come anew do not pass one that waits, and nobody is remembered who does not wait", async () => {
  const { engine } = setup([...text("x"), new Promise((r) => setTimeout(r, 1)), end()], { maxActive: 1 });
  const { turns } = engine as unknown as { turns: Map<string, number> };
  let [busy, name, most] = [true, 0, 0];
  const strangers = Array.from({ length: 8 }, async () => {
    while (busy) {
      await engine.generate(gen({ principal: `new-${name++}` }));
      most = Math.max(most, turns.size);
    }
  });
  for (let i = 0; i < 10; i++) assert.equal((await engine.generate(gen({ principal: "steady" })))[0].text, "x");
  busy = false;
  await Promise.all(strangers);
  assert.ok(name > 40 && most <= 10, `${name} callers, ${most} remembered`);
  assert.equal(turns.size, 0);
});

test("an overdue answer that has no room yet holds nobody up", async () => {
  const [low, other] = [gate(), gate()];
  const { engine } = setup((spec) => [...text("x"), spec.model === "low" ? low.promise : spec.model === "held" ? other.promise : Promise.resolve(), end()], { maxActive: 2, queueWaitMs: 20 });
  const flex = engine.generate(gen({ model: "low", tier: "flex", n: 2 })); // one runs in the half of the places, one waits
  const first = engine.generate(gen({ model: "held" }));
  await new Promise((r) => setTimeout(r, 40)); // it is overdue now
  const second = engine.generate(gen());
  await tick();
  other.open();
  assert.equal((await Promise.all([first, second])).length, 2);
  low.open();
  assert.equal((await flex).length, 2);
});

test("background runs share the half of flex, and wait longer than a caller", async () => {
  const held = gate();
  const { engine, upstream } = setup([held.promise, ...text("x"), end()], { maxActive: 4, queueWaitMs: 20 });
  const runs = [...["flex", "flex", "background", "background"] as const].map((tier) => engine.generate(gen({ tier })));
  await new Promise((r) => setTimeout(r, 40));
  assert.deepEqual([upstream.open, engine.stats().queued], [2, 2]);
  held.open();
  assert.equal((await Promise.all(runs)).length, 4);
});

test("flex requests leave half of the places free, their further answers too, and wait as long as any caller", async () => {
  const held = gate();
  const { engine, upstream } = setup((spec) => [...text("x"), spec.model === "slow" ? held.promise : Promise.resolve(), end()], { maxActive: 4, queueMax: 1, queueWaitMs: 40 });
  const many = engine.generate(gen({ model: "slow", tier: "flex", n: 6 }));
  await tick();
  assert.deepEqual([upstream.open, engine.stats().queued], [2, 4]);
  const late = rejects(engine.generate(gen({ tier: "flex" })), 429, "rate_limit_exceeded");
  await rejects(engine.generate(gen({ tier: "flex" })), 429, "rate_limit_exceeded"); // their own queue holds one
  assert.equal((await engine.generate(gen({ tier: "priority" })))[0].text, "x");
  assert.equal((await engine.generate(gen()))[0].text, "x");
  await late; // after the wait of a caller, not after an hour
  held.open();
  assert.equal((await many).length, 6);
  await tick();
  assert.deepEqual([engine.stats().active, engine.stats().queued, engine.stats().rejected429], [0, 0, 2]);
});

test("a full queue of one tier refuses nobody of another", async () => {
  const held = gate();
  const { engine } = setup([held.promise, ...text("x"), end()], { maxActive: 1, queueMax: 1 });
  const taken = [engine.generate(gen()), engine.generate(gen())];
  await rejects(engine.generate(gen({ priority: -5 })), 429, "rate_limit_exceeded");
  const others = (["priority", "flex", "background"] as const).map((tier) => engine.generate(gen({ tier })));
  await tick();
  assert.equal(engine.stats().queued, 4);
  held.open();
  assert.equal((await Promise.all([...taken, ...others])).length, 5);
});

// ---- Searches

const searched: RunEvent = { kind: "search", search: { id: "s", query: "q", sources: [] } };

test("JSON after a word about the search is the answer alone", async () => {
  for (const [unwrap, json, expected] of [["fences", '{"a":1}', '{"a":1}'], ["fences", '```json\n{"a":1}\n```', '{"a":1}'], ["choice", '{"choice":"b"}', "b"], ["choice", '```json\n{"choice":"b"}\n```', "b"]] as const) {
    for (const intro of ["I'll look that up.", "I'll look that up.\n\n", ""]) {
      const r = recorder();
      const [a] = await setup([...text(...(intro ? [intro] : [])), searched, ...text(...json), end()]).engine.generate(gen({ unwrap }), r.sink);
      assert.deepEqual([a.text, r.texts().join("")], [expected, expected], intro);
    }
  }
});

test("while the caller has heard nothing, a run that fails after a search is asked anew", async () => {
  const run = async (sink: Sink, first: RunEvent) => {
    const { engine, upstream } = setup([[first, fail(529)], [...text("fine"), end()]]);
    const answered = await engine.generate(gen(), sink).then(([a]) => a.text, () => "failed");
    return [answered, upstream.runs.length];
  };
  const told = recorder().sink;
  assert.deepEqual(await run(told, searched), ["fine", 2], "it is not told of searches");
  assert.deepEqual(await run({ ...told, searched: () => {} }, searched), ["failed", 1]);
  assert.deepEqual(await run(told, text("a")[0]), ["failed", 1]);
  assert.deepEqual(await run({ ...told, unheard: true }, text("a")[0]), ["fine", 2]);
});
