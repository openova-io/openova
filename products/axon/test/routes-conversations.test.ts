import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, beforeEach, test } from "node:test";
import { setTimeout as sleep } from "node:timers/promises";
import { LruStore } from "../src/store.js";
import { answer, events, failsLate, HttpError, says, serve, type Server, tool } from "./fake-engine.js";

let s: Server;
before(async () => void (s = await serve()));
after(() => s.close());
beforeEach(() => {
  s.engine.script = says("Hello there");
  s.engine.seen = [];
});

const json = async (r: Response | Promise<Response>) => (await (await r).json()) as any;
const call = (path: string, method = "GET", headers = {}) => fetch(`${s.url}/v1/conversations${path}`, { method, headers });
const send = (path: string, body: object, headers = {}) => s.post(`/v1/conversations${path}`, body, headers);
const create = (body: object = {}, headers = {}) => json(send("", body, headers));
const turn = (conversation: unknown, input: unknown, more: object = {}) => s.post("/v1/responses", { model: "sim-default", input, conversation, ...more });
const user = (content: string, more: object = {}) => ({ role: "user", content, ...more });
const said = (item: any) => (item.type === "message" ? item.content[0].text : item.type);
const items = async (id: string, query = "?order=asc&limit=100") => (await json(call(`/${id}/items${query}`))).data;
const sent = (i: number) => s.engine.seen[i].spec.body.messages.map((m) => ({ role: m.role, content: m.content.map(({ cache_control, ...b }) => b) }));

test("a conversation is made, read, changed and deleted", async () => {
  const c = await create({ metadata: { topic: "a" }, items: [user("one")] });
  assert.match(c.id, /^conv_[0-9a-f]{48}$/);
  assert.deepEqual({ ...c, id: 0, created_at: 0 }, { id: 0, object: "conversation", created_at: 0, metadata: { topic: "a" } });
  assert.deepEqual(await json(call(`/${c.id}`)), c);
  assert.deepEqual(await json(send(`/${c.id}`, { metadata: { topic: "b" } })), { ...c, metadata: { topic: "b" } });
  assert.equal((await json(call(`/${c.id}`))).metadata.topic, "b");
  assert.equal((await json(send(`/${c.id}`, {}))).error.param, "metadata");
  assert.deepEqual(await json(call(`/${c.id}`, "DELETE")), { id: c.id, object: "conversation.deleted", deleted: true });
  assert.equal((await call(`/${c.id}`)).status, 404);
  assert.equal((await call(`/${c.id}`, "DELETE")).status, 404);
  // without a body, too
  assert.deepEqual((await json(call("", "POST"))).metadata, {});
});

test("its items are added, listed in pages, read and deleted", async () => {
  const { id } = await create({ items: [user("0"), user("1")] });
  const added = await json(send(`/${id}/items`, { items: [user("2"), { type: "function_call", call_id: "c", name: "f", arguments: "{}" }, { type: "function_call_output", call_id: "c", output: "x" }] }));
  assert.deepEqual([added.object, added.data.map(said), added.first_id, added.last_id, added.has_more], ["list", ["2", "function_call", "function_call_output"], added.data[0].id, added.data[2].id, false]);
  const all = await items(id);
  assert.deepEqual(all.map(said), ["0", "1", "2", "function_call", "function_call_output"]);
  assert.equal(new Set(all.map((i: any) => i.id)).size, 5);
  const page = await json(call(`/${id}/items?limit=2`));
  assert.deepEqual([page.data.map(said), page.has_more, page.last_id], [["function_call_output", "function_call"], true, all[3].id]);
  assert.deepEqual((await items(id, `?limit=9&after=${page.last_id}`)).map(said), ["2", "1", "0"]);
  assert.deepEqual(await json(call(`/${id}/items/${all[2].id}`)), { ...all[2], content: [{ type: "input_text", text: "2" }] });
  assert.equal((await json(call(`/${id}/items/${all[2].id}`, "DELETE"))).id, id);
  assert.deepEqual((await items(id)).map(said), ["0", "1", "function_call", "function_call_output"]);
  for (const [path, method] of [[`/items/${all[2].id}`, "GET"], [`/items/${all[2].id}`, "DELETE"], ["/items?after=msg_x", "GET"]]) assert.equal((await call(`/${id}${path}`, method)).status, 404, path);
});

test("what cannot be added is refused whole", async () => {
  const { id } = await create({ items: [user("a", { id: "mine" })] });
  const cases: [unknown, string][] = [
    [undefined, "items"], ["x", "items"], [Array.from({ length: 21 }, () => user("x")), "items"], [[user("b"), user("c", { id: "mine" })], "items[1]"], [[user("b", { id: "z" }), user("c", { id: "z" })], "items[1]"],
    [[user("b"), { type: "computer_call" }], "items[1].type"], [[{ type: "item_reference", id: "mine" }], "items[0]"],
  ];
  for (const [value, param] of cases) {
    const r = await send(`/${id}/items`, { items: value });
    assert.deepEqual([r.status, (await r.json()).error.param], [400, param]);
  }
  assert.deepEqual((await items(id)).map(said), ["a"]);
  assert.equal((await send("", { items: Array.from({ length: 21 }, () => user("x")) })).status, 400);
});

test("a turn sees the conversation, and is added to it", async () => {
  const { id } = await create({ items: [{ role: "developer", content: "Be brief." }, user("first")] });
  const one = await json(turn(id, "second"));
  assert.deepEqual([one.status, one.conversation, one.previous_response_id], ["completed", { id }, null]);
  assert.match(JSON.stringify(sent(0)), /first.*second/);
  assert.deepEqual((await items(id)).map(said), ["Be brief.", "first", "second", "Hello there"]);
  // named by an object, streamed, and not stored: the conversation is another matter than the response
  const two = events(await (await turn({ id }, "third", { stream: true, store: false })).text()).at(-1).response;
  assert.deepEqual([two.conversation, two.store], [{ id }, false]);
  assert.deepEqual((await items(id)).map(said).slice(2), ["second", "Hello there", "third", "Hello there"]);
  // the earlier prompt is the beginning of the later one
  assert.deepEqual(sent(1).slice(0, sent(0).length), sent(0));
  assert.equal((await json(call(`/${id}/items/${one.output[0].id}`))).content[0].text, "Hello there");
  // no input at all: the conversation goes on as it is
  assert.equal((await turn(id, undefined)).status, 200);
});

test("tool calls go on over the turns, and one that was cut off is passed over", async () => {
  const { id } = await create();
  s.engine.script = tool;
  const tools = [{ type: "function", name: "find" }, { type: "function", name: "now" }];
  const r = await json(turn(id, "look", { tools }));
  const calls = r.output.filter((i: any) => i.type === "function_call");
  s.engine.script = says("found");
  assert.equal((await turn(id, calls.map((c: any) => ({ type: "function_call_output", call_id: c.call_id, output: "ok" })), { tools })).status, 200);
  assert.deepEqual(sent(1).slice(-1)[0].content.map((b) => b.type), ["tool_result", "tool_result"]);
  s.engine.script = async (_g, sink) => {
    sink.toolStart(0, 0, "toolu_9", "find");
    sink.toolArgs(0, 0, '{"q":');
    const a = answer({ finishReason: "length" });
    sink.done(0, a);
    return [a];
  };
  assert.equal((await json(turn(id, "again", { tools }))).status, "incomplete");
  assert.equal((await items(id)).at(-1).status, "incomplete");
  s.engine.script = says("fine");
  assert.equal((await turn(id, "and now", { tools })).status, 200);
  assert.doesNotMatch(JSON.stringify(sent(3)), /toolu_9/);
});

test("two turns at once lose nothing", async () => {
  const { id } = await create();
  const n = 8;
  let waiting = 0;
  let go!: () => void;
  const all = new Promise<void>((resolve) => (go = resolve));
  s.engine.script = async (g, sink, signal, i) => {
    if (++waiting === n) go();
    await all;
    return says(`answer ${i}`)(g, sink, signal, i);
  };
  const turns = await Promise.all(Array.from({ length: n }, (_, i) => json(turn(id, `question ${i}`))));
  // items added by hand and a change of the metadata at the same time
  await Promise.all([send(`/${id}`, { metadata: { a: "b" } }), ...Array.from({ length: n }, (_, i) => send(`/${id}/items`, { items: [user(`note ${i}`)] }))]);
  const kept = await items(id);
  assert.equal(kept.length, 3 * n);
  assert.equal(new Set(kept.map((i: any) => i.id)).size, 3 * n);
  for (const t of turns) {
    // each answer right after its own question
    const at = kept.findIndex((i: any) => i.id === t.output[0].id);
    assert.equal(kept[at - 1].id, (await json(fetch(`${s.url}/v1/responses/${t.id}/input_items`))).data[0].id);
  }
  assert.equal((await json(call(`/${id}`))).metadata.a, "b");
});

test("a turn that failed or was cancelled leaves the conversation as it was", async () => {
  const { id } = await create({ items: [user("a")] });
  s.engine.script = failsLate(new HttpError(502, "backend_error", "broke"));
  assert.equal(events(await (await turn(id, "b", { stream: true })).text()).at(-1).type, "response.failed");
  assert.deepEqual((await items(id)).map(said), ["a"]);
  s.engine.script = says("late");
  const queued = await json(turn(id, "c", { background: true }));
  assert.deepEqual(queued.conversation, { id });
  while ((await json(fetch(`${s.url}/v1/responses/${queued.id}`))).status !== "completed") await sleep(5);
  assert.deepEqual((await items(id)).map(said), ["a", "c", "late"]);
});

test("a conversation deleted during a turn does not come back", async () => {
  const { id } = await create();
  s.engine.script = async (g, sink, signal, n) => {
    await call(`/${id}`, "DELETE");
    return says("alone")(g, sink, signal, n);
  };
  assert.equal((await json(turn(id, "x"))).status, "completed");
  assert.equal((await call(`/${id}`)).status, 404);
});

test("an item is referred to by its id, the caller's own ids too", async () => {
  const { id } = await create({ items: [user("by its id"), user("by my id", { id: "mine" })] });
  const [first] = await items(id);
  assert.equal((await s.post("/v1/responses", { model: "sim-default", input: [{ type: "item_reference", id: first.id }] })).status, 200);
  assert.match(JSON.stringify(sent(0)), /by its id/);
  // where it is already, it is a duplicate
  const again = await turn(id, [{ type: "item_reference", id: "mine" }]);
  assert.deepEqual([again.status, (await json(again)).error.param], [400, "input"]);
  const other = await create();
  assert.equal((await turn(other.id, [{ type: "item_reference", id: first.id }])).status, 200);
  assert.deepEqual((await items(other.id)).map(said), ["by its id", "Hello there"]);
});

test("what a turn may not ask for", async () => {
  const { id } = await create();
  const r = await json(turn(id, "x"));
  const cases: [object, number, string][] = [
    [{ conversation: id, previous_response_id: r.id }, 400, "conversation"], [{ previous_response_id: r.id }, 400, "previous_response_id"], [{ conversation: `conv_${"0".repeat(48)}` }, 404, "conversation"],
    [{ conversation: r.id }, 404, "conversation"], [{ conversation: 5 }, 400, "conversation"], [{ conversation: {} }, 400, "conversation.id"],
  ];
  for (const [more, status, param] of cases) {
    const answered = await s.post("/v1/responses", { model: "sim-default", input: "y", ...more });
    assert.deepEqual([answered.status, (await answered.json()).error.param], [status, param], JSON.stringify(more));
  }
});

test("another organization's conversation is unknown", async () => {
  const mine = { "x-openova-organization": "one" };
  const { id } = await create({ items: [user("secret", { id: "mine" })] }, mine);
  const theirs = { "x-openova-organization": "two" };
  for (const [path, method] of [["", "GET"], ["", "DELETE"], ["/items", "GET"], ["/items/mine", "GET"], ["/items/mine", "DELETE"]]) assert.equal((await call(`/${id}${path}`, method, theirs)).status, 404, `${method} ${path}`);
  assert.equal((await send(`/${id}`, { metadata: {} }, theirs)).status, 404);
  assert.equal((await send(`/${id}/items`, { items: [user("x")] }, theirs)).status, 404);
  assert.equal((await s.post("/v1/responses", { model: "sim-default", input: "x", conversation: id }, theirs)).status, 404);
  assert.equal((await call(`/${id}/items/mine`, "GET", mine)).status, 200);
});

test("with a directory it survives a restart, and it counts to the bytes held at once", async () => {
  const dir = mkdtempSync(join(tmpdir(), "axon-conversations-"));
  const o = { maxBytes: 1e6, ttlMs: 60000, dir };
  let a = await serve({ store: new LruStore(o) });
  try {
    const { id } = await json(a.post("/v1/conversations", { items: [user("x".repeat(3000))] }));
    await a.close();
    a = await serve({ store: new LruStore(o), maxBufferBytes: 17_000 });
    const ask = (input: string) => a.post("/v1/responses", { model: "sim-default", input, conversation: id });
    assert.equal((await ask("y".repeat(1000))).status, 200);
    assert.match(JSON.stringify(a.engine.seen[0].spec.body.messages), /xxx.*yyy/);
    assert.equal((await json(ask("y".repeat(1000)))).error.code, "request_too_large");
  } finally {
    await a.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

/** Runs both at once: neither ends before the other has begun. */
async function together(a: () => Promise<Response>, b: () => Promise<Response>, script = says("Done.")): Promise<number[]> {
  let open!: () => void;
  const gate = new Promise<void>((resolve) => (open = resolve));
  s.engine.script = async (g, sink, signal, n) => {
    await gate;
    return script(g, sink, signal, n);
  };
  const both = [a(), b()];
  while (s.engine.active < 2) await sleep(5);
  open();
  return (await Promise.all(both)).map((r) => r.status);
}

test("two turns at once with the outputs of the same calls leave a conversation that goes on", async () => {
  const { id } = await create();
  const tools = [{ type: "function", name: "find" }, { type: "function", name: "now" }];
  s.engine.script = tool;
  await (await turn(id, "x", { tools })).text();
  const outputs = [{ type: "function_call_output", call_id: "toolu_1", output: "1" }, { type: "function_call_output", call_id: "toolu_2", output: "2" }];
  const answered = () => turn(id, outputs, { tools });
  assert.deepEqual(await together(answered, answered), [200, 200]);
  assert.deepEqual((await items(id)).map((i: any) => i.type).filter((t: string) => t === "function_call_output").length, 2);
  assert.equal((await turn(id, "and now?", { tools })).status, 200);
});

test("two turns at once with the same id of the caller's own: neither message is lost", async () => {
  const { id } = await create();
  assert.deepEqual(await together(() => turn(id, [user("a", { id: "mine" })]), () => turn(id, [user("b", { id: "mine" })])), [200, 200]);
  const all = await items(id);
  assert.deepEqual(all.map(said).sort(), ["Done.", "Done.", "a", "b"]);
  assert.equal(new Set(all.map((i: any) => i.id)).size, 4);
});

test("a change of a conversation counts with what it reads", async () => {
  const store = new LruStore({ maxBytes: 1e8, ttlMs: 1e9 });
  const [large, small] = [await serve({ store }), await serve({ store, maxBufferBytes: 1e6 })];
  try {
    const { id } = await json(large.post("/v1/conversations", { items: [user("x".repeat(2e6))] }));
    for (const [path, body] of [["", { metadata: { a: "b" } }], ["/items", { items: [user("y")] }]] as const) {
      assert.equal((await small.post(`/v1/conversations/${id}${path}`, body)).status, 413, path);
      assert.equal((await large.post(`/v1/conversations/${id}${path}`, body)).status, 200, path);
    }
  } finally {
    await Promise.all([large.close(), small.close()]);
  }
});
