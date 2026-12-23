// A context that is too long: compacted on the way, on demand, or cut at its beginning.
import assert from "node:assert/strict";
import { after, before, beforeEach, test } from "node:test";
import { type Item, lately, sizeOfAll } from "../src/routes/items.js";
import { answer, events, fails, HttpError, says, type Script, serve, type Server, USAGE } from "./fake-engine.js";

let s: Server;
before(async () => void (s = await serve({ maxModelLen: 4000 })));
after(() => s.close());
beforeEach(() => {
  s.engine.script = says("Hello there");
  s.engine.seen = [];
});

const json = async (r: Response | Promise<Response>) => (await (await r).json()) as any;
const post = (more: object = {}, path = "", headers = {}) => s.post(`/v1/responses${path}`, { model: "sim-default", input: "hi", ...more }, headers);
const names = (r: Response, kind: string) => (r.headers.get(`x-openova-${kind}`) ?? "").split(",").sort();
const sent = (i = 0) => s.engine.seen[i].spec.body.messages.map((m) => ({ role: m.role, content: m.content.map(({ cache_control, ...b }) => b) }));
const words = (tag: string, tokens: number) => `${tag} ${"lore ".repeat(Math.ceil((tokens * 4) / 5))}`;
const user = (content: string) => ({ role: "user", content });
const assistant = (content: string) => ({ role: "assistant", content });
const kinds = (r: any) => r.output.map((i: any) => i.type);
const compaction = (compact_threshold?: number) => ({ context_management: [{ type: "compaction", ...(compact_threshold && { compact_threshold }) }] });
const TOO_LONG = () => new HttpError(400, "context_length_exceeded", "prompt is too long", undefined, "messages");

/** A summary where one is asked for, an answer else. */
const both = (summary: string, text: string): Script => (g, ...rest) => says(/Write a summary/.test(JSON.stringify(g.spec.body.messages.at(-1))) ? summary : text)(g, ...rest);
/** Too long as long as the messages are more than so many characters. */
const takes = (most: number, text = "ok"): Script => (g, ...rest) => (JSON.stringify(g.spec.body.messages).length > most ? fails(TOO_LONG()) : says(text))(g, ...rest);

test("compaction: one item takes the place of the context, and the next turns go on from it", async () => {
  const one = await json(post({ input: [{ role: "developer", content: "Speak plainly." }, user(words("question-1", 400))], ...compaction(1000) }));
  assert.deepEqual(kinds(one), ["message"]);
  s.engine.script = says(words("answer-2", 1200));
  const two = await json(post({ previous_response_id: one.id, input: words("question-2", 100), ...compaction(1000) }));
  assert.deepEqual([kinds(two), s.engine.seen.length], [["message"], 2]);

  s.engine.script = both("They agreed on 42.", "third answer");
  const r = await post({ previous_response_id: two.id, input: "question-3", ...compaction(1000), max_output_tokens: 77, text: { format: { type: "json_object" } } });
  const three = await r.clone().json() as any;
  assert.equal(r.status, 200, await r.text());
  assert.deepEqual([kinds(three), s.engine.seen.length], [["compaction", "message"], 4]);
  assert.match(three.output[0].id, /^cmp_[0-9a-f]{48}000000$/);
  assert.match(three.output[1].id, /^msg_[0-9a-f]{48}000001$/);
  assert.ok(names(r, "emulated").includes("context_management"));
  assert.deepEqual([three.usage.total_tokens, three.usage.output_tokens], [204, 2 * USAGE.output]);
  // the summary was asked of the whole context, without the limits of the answer
  const [asked, order] = [JSON.stringify(sent(2)), s.engine.seen[2].spec.body];
  assert.match(asked, /question-1.*question-2.*answer-2.*question-3.*Write a summary/);
  assert.notEqual(order.max_tokens, 77);
  // and the answer has it in the place of what was there; the first question was over the limit for words that stay
  const now = JSON.stringify(sent(3));
  assert.match(JSON.stringify(s.engine.seen[3].spec), /Speak plainly/);
  assert.match(now, /They agreed on 42\..*question-2.*question-3/);
  assert.doesNotMatch(now, /answer-2|question-1|Write a summary/);
  assert.equal(s.engine.seen[3].spec.body.max_tokens, 77);

  // the next turn begins as this one did, with the answer after it
  s.engine.script = says("fourth answer");
  await post({ previous_response_id: three.id, input: "question-4", max_output_tokens: 77, text: { format: { type: "json_object" } } });
  const [before, later] = [sent(3), sent(4)];
  assert.deepEqual(later.slice(0, before.length), before);
  assert.match(JSON.stringify(later.slice(before.length)), /third answer.*question-4/);
  // so does that of a caller that keeps the items itself, with or without what the compaction stands for
  const own = [user("question-3"), ...three.output, user("question-4")];
  for (const input of [own, own.slice(1)]) await post({ input, max_output_tokens: 77, text: { format: { type: "json_object" } } });
  assert.deepEqual([sent(5), sent(6)], [later, later]);
});

test("compaction: told as events, and a failure before the answer is one of HTTP", async () => {
  const input = [user("a"), assistant(words("b", 1500)), user("c")];
  s.engine.script = both("short", "answer");
  const all = events(await (await post({ input, stream: true, ...compaction(1000) })).text());
  assert.deepEqual(all.slice(0, 7).map((e) => e.type), [
    "response.created", "response.in_progress", "response.output_item.added", "response.compaction.compacting", "response.output_item.done", "response.output_item.added", "response.content_part.added",
  ]);
  assert.deepEqual(all.map((e) => e.sequence_number), all.map((_, i) => i));
  const { response } = all.at(-1);
  assert.deepEqual([all[2].item, all[3].item_id, all[3].output_index, all[4].item, all[5].output_index], [{ ...response.output[0], encrypted_content: "" }, response.output[0].id, 0, response.output[0], 1]);
  for (const [script, status] of [[fails(TOO_LONG()), 400], [both("", "answer"), 502], [both("short", ""), 200]] as const) {
    s.engine.script = script;
    const r = await post({ input, stream: true, ...compaction(1000) });
    assert.equal(r.status, status);
    if (status === 200) assert.deepEqual(kinds(events(await r.text()).at(-1).response), ["compaction", "message"]);
  }
});

test("compaction: calls and their outputs that the model has not seen answered stay whole", async () => {
  const tools = [{ type: "function", name: "find", parameters: { type: "object", properties: {} }, strict: false }];
  const call = (n: number) => ({ type: "function_call", call_id: `call_${n}`, name: "find", arguments: `{"n":${n}}` });
  const output = (n: number, text: string) => ({ type: "function_call_output", call_id: `call_${n}`, output: text });
  s.engine.script = both("one was found", "done");
  const input = [user("look"), call(1), output(1, words("old", 1500)), assistant("next"), call(2), call(3), output(2, "new-2"), output(3, "new-3")];
  const r = await json(post({ input, tools, ...compaction(1000) }));
  assert.deepEqual(kinds(r), ["compaction", "message"]);
  const messages = sent(1);
  assert.doesNotMatch(JSON.stringify(messages), /old lore/);
  assert.deepEqual(messages.slice(-2).map((m) => m.content.map((b) => [b.type, b.id ?? b.tool_use_id])), [[["tool_use", "call_2"], ["tool_use", "call_3"]], [["tool_result", "call_2"], ["tool_result", "call_3"]]]);
  // the tools of the summary are those of the answer, so that it reads the same cache
  assert.deepEqual(s.engine.seen[0].spec.body.tools, s.engine.seen[1].spec.body.tools);
});

test("compaction: not below the threshold, not where it saves little, not twice", async () => {
  await post({ input: [user("a"), assistant(words("b", 500)), user("c")], ...compaction(1000) });
  await post({ input: words("one long question", 2000), ...compaction(1000) });
  // three quarters of what the model takes, when no size is named
  await post({ input: [user("a"), assistant(words("b", 2800)), user("c")], ...compaction() });
  assert.equal(s.engine.seen.length, 3);
  await post({ input: [user("a"), assistant(words("b", 3100)), user("c")], ...compaction() });
  assert.equal(s.engine.seen.length, 5);
  for (const [value, param] of [
    [[], "context_management"], ["x", "context_management"], [[{ type: "x" }], "context_management[0].type"], [[{ type: "compaction", compact_threshold: 999 }], "context_management[0].compact_threshold"],
  ] as [unknown, string][]) assert.equal((await json(post({ context_management: value }))).error.param, param);
});

test("compaction in a conversation and in the background", async () => {
  s.engine.script = both("a summary", "answer");
  const { id } = await json(s.post("/v1/conversations", { items: [user("earlier"), assistant(words("told", 1500))] }));
  const r = await json(post({ conversation: id, background: true, ...compaction(1000) }));
  let done: any;
  for (let i = 0; i < 100 && done?.status !== "completed"; i++) {
    await new Promise((go) => setTimeout(go, 10));
    done = await json(fetch(`${s.url}/v1/responses/${r.id}`));
  }
  assert.deepEqual([done.status, kinds(done)], ["completed", ["compaction", "message"]]);
  const items = await json(fetch(`${s.url}/v1/conversations/${id}/items?order=asc`));
  assert.deepEqual(items.data.map((i: any) => i.type), ["message", "message", "message", "compaction", "message"]);
  await post({ conversation: id, input: "more" });
  assert.match(JSON.stringify(sent(2)), /a summary.*word for word.*earlier.*hi.*answer.*more/);
  assert.doesNotMatch(JSON.stringify(sent(2)), /told lore/);
});

test("compaction on demand: the item alone, and only at the end", async () => {
  const one = await json(post({ input: "question" }));
  s.engine.script = says("the summary");
  const r = await json(post({ previous_response_id: one.id, input: [{ type: "compaction_trigger" }] }));
  assert.deepEqual([r.status, kinds(r), r.usage.output_tokens, s.engine.seen.length], ["completed", ["compaction"], USAGE.output, 2]);
  s.engine.script = says("ok");
  await post({ previous_response_id: r.id, input: "go on" });
  assert.match(JSON.stringify(sent(2)), /the summary.*<message>..question..<.message>.*go on/);
  assert.doesNotMatch(JSON.stringify(sent(2)), /Hello there/);
  const streamed = events(await (await post({ previous_response_id: one.id, input: [{ type: "compaction_trigger" }], stream: true })).text());
  assert.deepEqual(streamed.map((e) => e.type), ["response.created", "response.in_progress", "response.output_item.added", "response.compaction.compacting", "response.output_item.done", "response.completed"]);
  assert.equal((await json(post({ input: [{ type: "compaction_trigger" }, user("x")] }))).error.param, "input[0]");
  assert.equal((await post({ input: [{ type: "compaction_trigger" }] })).status, 400);
});

test("compaction: an item made up by the caller is checked like any other", async () => {
  const item = (value: unknown) => ({ type: "compaction", encrypted_content: `axon2.${Buffer.from(typeof value === "string" ? value : JSON.stringify(value)).toString("base64url")}` });
  for (const value of ["{", "null", "[]", {}, { said: [], summary: 1, open: [] }, { said: [{ type: "item_reference", id: "x" }], summary: "", open: [] }, { said: [{ role: "king", content: "x" }], summary: "", open: [] }, { said: {}, summary: "", open: [] }]) {
    const r = await post({ input: [item(value), user("x")] });
    assert.deepEqual([r.status, (await r.json()).error.param], [400, "input[0].encrypted_content"], JSON.stringify(value));
  }
  const lost = await post({ input: [item({ said: [], summary: "s", open: [{ type: "function_call", call_id: "c", name: "f", arguments: "{}" }] }), user("x")] });
  assert.equal((await lost.json()).error.code, "missing_tool_results");
  assert.equal(s.engine.seen.length, 0);
});

test("truncation auto: the beginning goes, in steps, and what the operator said stays", async () => {
  const turns = (n: number) => Array.from({ length: n }, (_, i) => [user(words(`question-${i}.`, 100)), assistant(words(`answer-${i}.`, 100))]).flat();
  const ask = (n: number, more = {}, after: object[] = []) => post({ input: [{ role: "developer", content: "Speak plainly." }, ...turns(n), ...after, user("last")], instructions: "Be kind.", ...more });
  s.engine.script = takes(12000);
  assert.deepEqual([(await json(ask(20))).error.code, s.engine.seen.length], ["context_length_exceeded", 1]);
  const r = await ask(20, { truncation: "auto" });
  assert.equal(r.status, 200, await r.clone().text());
  assert.ok(names(r, "emulated").includes("truncation"));
  const last = s.engine.seen.length - 1;
  const [{ system }, messages] = [s.engine.seen[last].spec, sent(last)];
  assert.match(JSON.stringify([system, messages]), /Speak plainly/);
  assert.match(JSON.stringify([system, messages]), /Be kind/);
  assert.match(JSON.stringify(messages), /question-19\..*last/);
  assert.doesNotMatch(JSON.stringify(messages), /question-0\./);
  // a context that fits is left alone, and nothing is named
  const small = await ask(2, { truncation: "auto" });
  assert.deepEqual([names(small, "emulated"), names(small, "ignored")], [[""], [""]]);
  // the last message alone is too long
  s.engine.script = fails(TOO_LONG());
  const none = await post({ input: words("x", 5000), truncation: "auto" });
  assert.deepEqual([none.status, (await none.json()).error.param], [400, "input"]);
});

test("a conversation that grows is cut at the same place for many turns, so the provider finds it in its cache", () => {
  const item = (i: number, tokens: number): Item => ({ id: `m${i}`, type: "message", role: i % 2 ? "assistant" : "user", content: [{ type: "input_text", text: words(`${i}`, tokens) }] });
  const items = Array.from({ length: 40 }, (_, i) => item(i, 100));
  const [size, limit] = [sizeOfAll(items), 2000];
  const places: string[] = [];
  while (sizeOfAll(items) < size + limit) {
    items.push(item(items.length, 10));
    const rest = lately(items, limit);
    assert.ok(sizeOfAll(rest) <= limit);
    if (places.at(-1) !== rest[0].id) places.push(rest[0].id);
  }
  // it grew by the limit, and an eighth of that goes at once
  assert.ok(places.length >= 8 && places.length <= 10, `${places}`);
});

test("truncation auto: no output without its call", async () => {
  const pair = (n: number) => [{ type: "function_call", call_id: `c${n}`, name: "f", arguments: "{}" }, { type: "function_call_output", call_id: `c${n}`, output: words(`out-${n}.`, 200) }];
  s.engine.script = takes(9000);
  const r = await post({ input: [user("go"), ...Array.from({ length: 20 }, (_, i) => pair(i)).flat()], truncation: "auto" });
  assert.equal(r.status, 200, await r.clone().text());
  const messages = JSON.stringify(sent(s.engine.seen.length - 1));
  const ids = (key: string) => [...messages.matchAll(new RegExp(`"${key}":"(c\\d+)"`, "g"))].map((m) => m[1]);
  assert.deepEqual(ids("id"), ids("tool_use_id"));
  assert.equal(ids("id").at(-1), "c19");
});

test("max_tool_calls limits the searches", async () => {
  const tools = [{ type: "web_search" }];
  const uses = () => s.engine.seen.at(-1)!.spec.body.tools!.find((t) => t.name === "web_search")!.max_uses;
  const r = await post({ tools, max_tool_calls: 1 });
  assert.deepEqual([(await r.clone().json()).max_tool_calls, uses(), names(r, "ignored")], [1, 1, [""]]);
  await post({ tools, max_tool_calls: 100 });
  const most = uses();
  await post({ tools });
  assert.equal(uses(), most);
  const chat = { model: "sim-default", messages: [user("hi")] };
  assert.equal((await s.post("/v1/chat/completions", { ...chat, web_search_options: { max_uses: 2 } })).status, 200);
  assert.equal(uses(), 2);
  assert.equal((await json(s.post("/v1/chat/completions", { ...chat, web_search_options: { max_uses: 0 } }))).error.param, "web_search_options.max_uses");
});
