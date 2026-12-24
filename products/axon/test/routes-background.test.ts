import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, beforeEach, test } from "node:test";
import { setTimeout as sleep } from "node:timers/promises";
import type { FastifyReply } from "fastify";
import { EventEmitter } from "node:events";
import { follow, Log, MAX_RUN_BYTES, MAX_RUNS, Run, Runs } from "../src/background.js";
import { Events } from "../src/routes/shared.js";
import { LruStore } from "../src/store.js";
import { answer, events, fails, failsLate, HttpError, says, type Script, serve, type Server, waitsForAbort } from "./fake-engine.js";

let s: Server;
before(async () => void (s = await serve()));
after(() => s.close());
beforeEach(() => {
  s.engine.script = says("Hello there");
  s.engine.place = undefined;
  s.engine.seen = [];
});

const post = (more: object = {}, headers = {}, to = s) => to.post("/v1/responses", { model: "sim-default", input: "hi", background: true, ...more }, headers);
const start = async (more: object = {}, headers = {}, to = s) => (await (await post(more, headers, to)).json()) as any;
const call = (path: string, method = "GET", headers = {}, to = s) => fetch(`${to.url}/v1/responses/${path}`, { method, headers });
const read = async (id: string, to = s) => (await (await call(id, "GET", {}, to)).json()) as any;
const cancel = async (id: string, to = s) => (await (await call(`${id}/cancel`, "POST", {}, to)).json()) as any;

async function until(id: string, status: string, to = s): Promise<any> {
  for (let i = 0; i < 400; i++) {
    const r = await read(id, to);
    if (r.status === status) return r;
    await sleep(5);
  }
  assert.fail(`${id} never became ${status}: ${JSON.stringify(await read(id, to))}`);
}

/** A promise and what fulfils it. */
function gate(): { open: () => void; passed: Promise<void> } {
  let open!: () => void;
  const passed = new Promise<void>((resolve) => (open = resolve));
  return { open, passed };
}

/** Says "Hel", waits, says the rest; ends early when it is aborted. */
const inTwo = (rest: Promise<void>): Script => async (g, sink, signal, n) => {
  sink.text(0, "Hel");
  await Promise.race([rest, waitsForAbort(g, sink, signal, n)]);
  sink.text(0, "lo");
  const a = answer({ text: "Hello" });
  sink.done(0, a);
  return [a];
};

test("it is answered at once, and read from queued to completed", async () => {
  const [place, rest] = [gate(), gate()];
  s.engine.place = () => place.passed;
  s.engine.script = inTwo(rest.passed);
  const first = await start({ metadata: { a: "b" } });
  assert.deepEqual([first.status, first.background, first.output, first.usage, first.completed_at, first.metadata], ["queued", true, [], null, null, { a: "b" }]);
  assert.deepEqual(await read(first.id), first);
  place.open();
  assert.deepEqual((await until(first.id, "in_progress")).output, []);
  rest.open();
  const done = await until(first.id, "completed");
  assert.deepEqual([done.id, done.created_at, done.output[0].content[0].text, done.usage.output_tokens, done.background], [first.id, first.created_at, "Hello", 7, true]);
  assert.ok(done.completed_at >= first.created_at);
  assert.equal((await (await call(`${first.id}/input_items`)).json()).data[0].content[0].text, "hi");
  // and the next turn goes on from it
  await start({ input: "more", background: false, previous_response_id: first.id });
  assert.match(JSON.stringify(s.engine.seen[1].spec.body.messages), /hi.*Hello.*more/);
});

test("it needs the store, and its owner", async () => {
  const r = await post({ store: false });
  assert.deepEqual([r.status, (await r.json()).error.param], [400, "background"]);
  s.engine.script = waitsForAbort;
  const { id } = await start({}, { "x-openova-organization": "one" });
  for (const [path, method] of [[id, "GET"], [`${id}/cancel`, "POST"], [`${id}?stream=true`, "GET"], [id, "DELETE"]]) {
    assert.equal((await call(path, method, { "x-openova-organization": "two" })).status, 404, `${method} ${path}`);
  }
  assert.equal((await call(`${id}/cancel`, "POST", { "x-openova-organization": "one" })).status, 200);
});

test("cancel: while it waits, while it runs, twice, and too late", async () => {
  s.engine.place = (signal) => waitsForAbort(undefined as never, undefined as never, signal, 0);
  const waiting = await start();
  const none = await cancel(waiting.id);
  assert.deepEqual([none.status, none.output, none.error, none.usage, none.completed_at], ["cancelled", [], null, null, null]);
  assert.equal(s.engine.active, 0);

  s.engine.place = undefined;
  s.engine.script = inTwo(new Promise(() => {}));
  const running = await start();
  await until(running.id, "in_progress");
  const [one, two] = await Promise.all([cancel(running.id), cancel(running.id)]);
  assert.deepEqual([one.status, one.output[0].status, one.output[0].content[0].text], ["cancelled", "incomplete", "Hel"]);
  assert.deepEqual(two, one);
  assert.equal(s.engine.active, 0);
  assert.deepEqual(await cancel(running.id), one);
  assert.deepEqual(await read(running.id), one);

  s.engine.script = says("done");
  const finished = await start();
  await until(finished.id, "completed");
  assert.equal((await cancel(finished.id)).status, "completed");

  const synchronous = await start({ background: false });
  const r = await call(`${synchronous.id}/cancel`, "POST");
  assert.deepEqual([r.status, (await r.json()).error.message], [400, "Cannot cancel a synchronous response."]);
  assert.equal((await call(`resp_${"0".repeat(48)}/cancel`, "POST")).status, 404);
});

test("its events go to the caller, and a caller that leaves does not end it", async () => {
  const [place, rest] = [gate(), gate()];
  s.engine.place = () => place.passed;
  s.engine.script = inTwo(rest.passed);
  const leaves = new AbortController();
  const r = await fetch(`${s.url}/v1/responses`, {
    method: "POST", signal: leaves.signal, headers: { "content-type": "application/json" }, body: JSON.stringify({ model: "sim-default", input: "hi", background: true, stream: true }),
  });
  assert.equal(r.headers.get("content-type"), "text/event-stream; charset=utf-8");
  const first = events(new TextDecoder().decode((await r.body!.getReader().read()).value))[0];
  assert.deepEqual([first.type, first.sequence_number, first.response.status], ["response.created", 0, "queued"]);
  leaves.abort();
  await sleep(20);
  place.open();
  await until(first.response.id, "in_progress");
  assert.equal(s.engine.active, 1);
  rest.open();
  assert.equal((await until(first.response.id, "completed")).output[0].content[0].text, "Hello");
});

test("the events are kept, and replayed from any number on", async () => {
  const [place, rest] = [gate(), gate()];
  s.engine.place = () => place.passed;
  s.engine.script = inTwo(rest.passed);
  const own = post({ stream: true }).then((r) => r.text());
  while (s.engine.seen.length === 0) await sleep(5);
  place.open();
  rest.open();
  const all = events(await own);
  const { id } = all[0].response;
  assert.deepEqual(all.map((e) => e.sequence_number), all.map((_, i) => i));
  assert.deepEqual(all.map((e) => e.type), [
    "response.created", "response.queued", "response.in_progress", "response.output_item.added", "response.content_part.added", "response.output_text.delta", "response.output_text.delta",
    "response.output_text.done", "response.content_part.done", "response.output_item.done", "response.completed",
  ]);
  assert.deepEqual(all.at(-1).response, await read(id));
  const again = async (query: string) => events(await (await call(`${id}?stream=true${query}`)).text());
  assert.deepEqual(await again(""), all);
  assert.deepEqual(await again("&starting_after=0"), all.slice(1));
  assert.deepEqual(await again("&starting_after=6"), all.slice(7));
  assert.deepEqual(await again("&starting_after=99"), []);
  for (const wrong of ["x", "-2", "1.5"]) {
    const r = await call(`${id}?stream=true&starting_after=${wrong}`);
    assert.deepEqual([r.status, (await r.json()).error.param], [400, "starting_after"], wrong);
  }
});

test("a second reader follows the run live, each event once", async () => {
  const rest = gate();
  s.engine.script = inTwo(rest.passed);
  const r = await post({ stream: true });
  const reader = r.body!.getReader();
  let text = "";
  const more = async () => {
    const { value, done } = await reader.read();
    text += new TextDecoder().decode(value);
    return !done;
  };
  while (!text.includes('"delta":"Hel"')) await more();
  const { id } = events(text.slice(0, text.lastIndexOf("\n\n") + 2))[0].response;
  assert.equal((await read(id)).status, "in_progress");
  const second = call(`${id}?stream=true&starting_after=2`).then((x) => x.text());
  const third = call(`${id}?stream=true`).then((x) => x.text());
  await sleep(20);
  rest.open();
  while (await more());
  const all = events(text);
  assert.equal(all.at(-1).type, "response.completed");
  assert.deepEqual(events(await third), all);
  assert.deepEqual(events(await second), all.slice(3));
});

test("only a response of background and stream has events to replay", async () => {
  s.engine.script = says("x");
  const plain = await start();
  await until(plain.id, "completed");
  const streamed = events(await (await post({ stream: true, background: false })).text())[0].response;
  for (const id of [plain.id, streamed.id, (await start({ background: false })).id]) {
    const r = await call(`${id}?stream=true`);
    assert.deepEqual([r.status, (await r.json()).error.param], [400, "stream"]);
  }
  assert.equal((await call(`resp_${"0".repeat(48)}?stream=true`)).status, 404);
});

test("a slow reader gets a long replay whole", async () => {
  const piece = "x".repeat(100_000);
  s.engine.script = async (_g, sink) => {
    for (let i = 0; i < 60; i++) sink.text(0, piece);
    const a = answer({ text: piece.repeat(60) });
    sink.done(0, a);
    return [a];
  };
  const { id } = events(await (await post({ stream: true })).text())[0].response;
  const r = await call(`${id}?stream=true`);
  await sleep(300);
  const all = events(await r.text());
  assert.equal(all.at(-1).type, "response.completed");
  assert.equal(all.filter((e) => e.type === "response.output_text.delta").length, 60);
});

test("what goes wrong is told by the response", async () => {
  const cases: [Script, string, string][] = [
    [fails(new HttpError(502, "backend_error", "broke")), "server_error", "broke"],
    [fails(new HttpError(400, "invalid_request", "too long", undefined, "messages")), "invalid_prompt", "too long"],
    [fails(new HttpError(429, "rate_limit_exceeded", "used up", 7200)), "rate_limit_exceeded", "used up"],
    [failsLate(new HttpError(429, "rate_limit_exceeded", "used up", 0)), "rate_limit_exceeded", "used up"],
  ];
  for (const [script, code, message] of cases) {
    s.engine.script = script;
    s.engine.seen = [];
    const { id } = await start();
    assert.deepEqual((await until(id, "failed")).error, { code, message });
    assert.equal(s.engine.seen.length, 1);
  }
  const all = events(await (await post({ stream: true })).text());
  assert.deepEqual([all.at(-1).type, all.at(-1).response.output[0].content[0].text], ["response.failed", "Hel"]);
  const hidden = await (async () => {
    s.engine.script = fails(new Error("secret detail"));
    return until((await start()).id, "failed");
  })();
  assert.doesNotMatch(JSON.stringify(hidden), /secret/);
});

test("a busy backend is asked again, until the caller cancels", async () => {
  const busy = (seconds: number) => new HttpError(429, "rate_limit_exceeded", "busy", seconds);
  s.engine.script = (g, sink, signal, n) => (n < 2 ? Promise.reject(busy(0.01)) : says("at last")(g, sink, signal, n));
  const { id } = await start();
  assert.equal((await until(id, "completed")).output[0].content[0].text, "at last");
  assert.equal(s.engine.seen.length, 3);
  s.engine.script = fails(busy(60));
  const waiting = await start();
  assert.equal((await cancel(waiting.id)).status, "cancelled");
});

test("after a restart nothing stays under way", async () => {
  const dir = mkdtempSync(join(tmpdir(), "axon-background-"));
  const o = { maxBytes: 1e6, ttlMs: 60000, dir };
  const a = await serve({ store: new LruStore(o) });
  a.engine.script = waitsForAbort;
  const { id } = await start({}, {}, a);
  await until(id, "in_progress", a);
  // the first one is not closed: it was killed
  const b = await serve({ store: new LruStore(o) });
  try {
    const r = await read(id, b);
    assert.deepEqual([r.status, r.error.code], ["failed", "server_error"]);
    assert.equal((await cancel(id, b)).status, "failed");
    assert.equal((await start({ background: false, input: "again", previous_response_id: id }, {}, b)).status, "completed");
  } finally {
    await b.close();
    await a.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a shutdown ends the runs and those who follow them, and keeps that they failed", async () => {
  const dir = mkdtempSync(join(tmpdir(), "axon-background-"));
  const o = { maxBytes: 1e6, ttlMs: 60000, dir };
  const a = await serve({ store: new LruStore(o) });
  a.engine.script = inTwo(new Promise(() => {}));
  const plain = await start({}, {}, a);
  const followed = post({ stream: true }, {}, a).then((r) => r.text());
  while (a.engine.active < 2) await sleep(5);
  await sleep(20);
  await a.close();
  const last = events(await followed).at(-1);
  assert.deepEqual([last.type, last.response.output[0].content[0].text], ["response.failed", "Hel"]);
  const b = await serve({ store: new LruStore(o) });
  try {
    for (const id of [plain.id, last.response.id]) assert.match((await read(id, b)).error.message, /was stopped/);
    assert.deepEqual(events(await (await call(`${last.response.id}?stream=true`, "GET", {}, b)).text()).at(-1), last);
  } finally {
    await b.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("one organization cannot take every place", async () => {
  s.engine.script = waitsForAbort;
  const one = { "x-openova-organization": "one" };
  const mine = await Promise.all(Array.from({ length: MAX_RUNS / 2 }, () => start({}, one)));
  assert.deepEqual(new Set(mine.map((r) => r.status)), new Set(["queued"]));
  const over = await post({}, one);
  assert.deepEqual([over.status, over.headers.get("retry-after"), (await over.json()).error.code], [429, "5", "rate_limit_exceeded"]);
  const other = await start({}, { "x-openova-organization": "two" });
  assert.equal(other.status, "queued");
  await call(`${other.id}/cancel`, "POST", { "x-openova-organization": "two" });
  await Promise.all(mine.map((r) => call(`${r.id}/cancel`, "POST", one)));
  s.engine.script = says("free again");
  assert.equal((await start({}, one)).status, "queued");
});

test("nor all of the memory", async () => {
  const runs = new Runs();
  const add = async (organization: string, bytes: number) => {
    const run = new Run(organization, { response: {}, input: [] }, bytes);
    await runs.start(`${organization}${Math.random()}`, run, async () => {}, () => new Promise((resolve) => run.abort.signal.addEventListener("abort", () => resolve())), assert.fail);
  };
  const refused = (e: HttpError) => e.status === 429;
  await add("one", MAX_RUN_BYTES / 2 - 10);
  await assert.rejects(add("one", 20), refused);
  await add("two", MAX_RUN_BYTES / 2 - 10);
  await assert.rejects(add("three", 30), refused);
  await runs.close();
  await assert.rejects(add("three", 1), (e: HttpError) => e.status === 502);
});

test("one that is under way cannot be continued, and is gone when it is deleted", async () => {
  s.engine.script = inTwo(new Promise(() => {}));
  const { id } = await start();
  await until(id, "in_progress");
  const r = await post({ background: false, previous_response_id: id });
  assert.deepEqual([r.status, (await r.json()).error.param], [400, "previous_response_id"]);
  assert.deepEqual(await (await call(id, "DELETE")).json(), { id, object: "response.deleted", deleted: true });
  assert.equal(s.engine.active, 0);
  await sleep(20);
  assert.equal((await call(id)).status, 404);
  s.engine.script = says("x");
  const streamed = events(await (await post({ stream: true })).text())[0].response.id;
  assert.equal((await call(streamed, "DELETE")).status, 200);
  assert.equal((await call(`${streamed}?stream=true`)).status, 404);
});

test("a request counts with all it holds, whatever the model is asked of it", async () => {
  s.engine.script = waitsForAbort;
  const more = { unknown: "x".repeat(MAX_RUN_BYTES / 5) };
  const [one, two] = [await start(more), await start(more)];
  const third = await post(more);
  assert.deepEqual([one.status, two.status, third.status], ["queued", "queued", 429]);
  await Promise.all([cancel(one.id), cancel(two.id)]);
  // one alone may be larger than the share of its organization
  const runs = new Runs();
  await runs.start("a", new Run("one", { response: {}, input: [] }, MAX_RUN_BYTES - 1), async () => {}, async () => {}, assert.fail);
  await runs.close();
});

test("the events of a streamed run count before they are told", () => {
  const log = new Log();
  const run = new Run("one", { response: {}, input: [] }, 100, log, 1000);
  assert.equal(run.bytes, 1100);
  log.push("x".repeat(2000));
  assert.ok(run.bytes >= 2100);
});

test("a run that cannot begin, or goes wrong when nobody waits any more, leaves its place and harms no other", async () => {
  const runs = new Runs();
  const run = () => new Run("one", { response: {}, input: [] }, 1, new Log());
  await assert.rejects(runs.start("a", run(), async () => assert.fail("no store"), async () => {}, assert.fail), /no store/);
  const told: unknown[] = [];
  const late = run();
  await runs.start("b", late, async () => {}, async () => assert.fail("too late"), (err) => told.push(err));
  await late.done;
  assert.match(String(told), /too late/);
  assert.deepEqual([runs.get("one", "a"), runs.get("one", "b"), late.log!.ended], [undefined, undefined, true]);
});

test("the backend is told that nobody waits for a background response", async () => {
  const { id } = await start();
  await until(id, "completed");
  await (await post({ background: false })).text();
  assert.deepEqual(s.engine.seen.map((g) => g.tier), ["background", undefined]);
});

test("a background response cannot go first, and says so; flex it is already", async () => {
  for (const [service_tier, told, ignored] of [["priority", "default", "service_tier"], ["flex", "flex", null]]) {
    const r = await post({ background: true, stream: false, service_tier });
    const response = await r.json();
    assert.deepEqual([r.status, response.service_tier, r.headers.get("x-openova-ignored")], [200, told, ignored]);
    await until(response.id, "completed");
    assert.equal(s.engine.seen.at(-1)!.tier, "background");
  }
});

test("who follows a run and stops reading is cut off", async () => {
  const raw = Object.assign(new EventEmitter(), {
    destroyed: false, writableEnded: false, writableNeedDrain: true, writableLength: 0,
    writeHead() {}, write() {}, end() {},
    destroy() {
      raw.destroyed = true;
      raw.emit("close");
    },
  });
  const reply = { raw, elapsedTime: 1, getHeaders: () => ({}), hijack() {} } as unknown as FastifyReply;
  const log = new Log();
  log.push('{"type":"response.created"}');
  await follow(log, 0, reply, new Events(reply, () => ({})), 20);
  assert.equal(raw.destroyed, true);
});
