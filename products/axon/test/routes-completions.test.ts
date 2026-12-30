import assert from "node:assert/strict";
import { after, before, beforeEach, test } from "node:test";
import { events, failsLate, HttpError, says, serve, type Server, waitsForAbort } from "./fake-engine.js";

let s: Server;
before(async () => void (s = await serve()));
after(() => s.close());
beforeEach(() => {
  s.engine.script = says(" world");
  s.engine.seen = [];
});
const complete = (more: object = {}) => s.post("/v1/completions", { model: "sim-default", prompt: "Hello", ...more });

test("a text completion", async () => {
  const r = await complete();
  assert.equal(r.headers.get("x-openova-emulated"), "completions");
  const body = await r.json();
  assert.match(body.id, /^cmpl-/);
  assert.equal(body.object, "text_completion");
  assert.deepEqual(body.choices, [{ index: 0, text: " world", logprobs: null, finish_reason: "stop", stop_reason: null }]);
  assert.equal(body.usage.total_tokens, 102);
  const g = s.engine.seen[0];
  assert.equal(g.spec.body.max_tokens, 16);
  assert.match(g.spec.system, /^Continue the text/);
  assert.equal(g.spec.body.messages[0].content[0].text, "Hello");
});

test("several prompts and n: one block of choices each, tokens summed, echo in front", async () => {
  const body = await (await complete({ prompt: ["a", "b", "c"], n: 2, best_of: 2, echo: true, max_tokens: 9, logprobs: null })).json();
  assert.deepEqual(body.choices.map((c: any) => [c.index, c.text]), [[0, "a world"], [1, "a world"], [2, "b world"], [3, "b world"], [4, "c world"], [5, "c world"]]);
  assert.equal(body.usage.prompt_tokens, 95 * 3);
  assert.equal(body.usage.completion_tokens, 7 * 6);
  assert.equal(s.engine.seen[0].spec.body.max_tokens, 9);
});

test("a suffix: the text between the two is asked for", async () => {
  const r = await complete({ prompt: "def f(x):\n", suffix: "\n    return y" });
  assert.equal(r.headers.get("x-openova-emulated"), "completions,suffix");
  assert.equal((await r.json()).choices[0].text, " world");
  const { system, body } = s.engine.seen[0].spec;
  assert.match(system, /^Fill the gap/);
  assert.equal(body.messages[0].content[0].text, "<before>def f(x):\n</before>\n<after>\n    return y</after>");
  assert.equal((await complete({ suffix: "" })).headers.get("x-openova-emulated"), "completions");
  assert.equal((await complete({ store: true })).headers.get("x-openova-ignored"), "store");
});

test("the stream", async () => {
  const all = events(await (await complete({ prompt: ["a", "b"], echo: true, stream: true, stream_options: { include_usage: true } })).text());
  assert.equal(all.pop(), "[DONE]");
  assert.equal(all.pop().usage.prompt_tokens, 190);
  for (const i of [0, 1]) {
    const mine = all.map((c) => c.choices[0]).filter((c) => c.index === i);
    assert.equal(mine.map((c) => c.text).join(""), `${"ab"[i]} world`);
    assert.equal(mine.at(-1).finish_reason, "stop");
    assert.ok(mine.slice(0, -1).every((c) => c.finish_reason === null));
  }
});

test("the first failure stops the other prompts and is the one answered", async () => {
  s.engine.script = (g, sink, signal, n) => (n === 1 ? Promise.reject(new HttpError(502, "backend_error", "broke")) : waitsForAbort(g, sink, signal, n));
  const r = await complete({ prompt: ["a", "b", "c", "d", "e", "f"] });
  assert.equal(r.status, 502);
  assert.equal(s.engine.seen.length, 4);
  s.engine.script = failsLate(new HttpError(502, "backend_error", "broke"));
  const all = events(await (await complete({ stream: true })).text());
  assert.equal(all.at(-1).error.code, "backend_error");
});

test("what is refused, and under which name", async () => {
  for (const [more, param] of [
    [{ prompt: undefined }, "prompt"], [{ prompt: [] }, "prompt"], [{ prompt: [1, 2] }, "prompt"], [{ prompt: [[1], [2]] }, "prompt"], [{ prompt: { a: 1 } }, "prompt"],
    [{ suffix: 5 }, "suffix"], [{ logprobs: 0 }, "logprobs"], [{ logprobs: 3 }, "logprobs"], [{ best_of: 3 }, "best_of"], [{ n: 2, best_of: 3 }, "best_of"],
    [{ max_tokens: 0 }, "max_tokens"], [{ echo: "yes" }, "echo"], [{ n: 99 }, "n"], [{ prompt: Array(100).fill("x"), n: 2 }, "prompt"], [{ temperature: "hot" }, "temperature"],
  ] as const) {
    const r = await complete(more);
    const { error } = await r.json();
    assert.equal(r.status, 400, JSON.stringify(more));
    assert.equal(error.param, param, JSON.stringify(more));
  }
  // chat fields in a completions request are not obeyed
  assert.equal((await complete({ messages: 5, tools: "x" })).status, 200);
});

test("a model that always thinks gets room for the answer when the caller names no limit", async () => {
  const t = await serve({ ctx: { modelMap: { m: "claude-opus-5-5" }, cacheTtl: "5m", defaultMaxTokens: 32000 } });
  try {
    const r = await t.post("/v1/completions", { model: "m", prompt: "Hello" });
    assert.equal(t.engine.seen[0].spec.body.max_tokens, 1024);
    assert.match(r.headers.get("x-openova-emulated")!, /\bmax_tokens\b/);
    await t.post("/v1/completions", { model: "m", prompt: "Hello", max_tokens: 16 });
    assert.equal(t.engine.seen[1].spec.body.max_tokens, 16);
  } finally {
    await t.close();
  }
});

test("service_tier and priority reach the queue, and the prompts after the first belong to a request that has begun", async () => {
  assert.equal((await complete({ prompt: ["a", "b", "c"], service_tier: "flex", priority: 2 })).status, 200);
  assert.deepEqual(s.engine.seen.map((g) => [g.tier, g.priority, g.further ?? false]), [["flex", 2, false], ["flex", 2, true], ["flex", 2, true]]);
});

test("the other prompts ask for a place only once the first one has its own", async () => {
  let give = () => {};
  const free = new Promise<void>((resolve) => (give = resolve));
  s.engine.place = () => free;
  try {
    const asked = complete({ prompt: ["a", "b", "c", "d", "e"] });
    while (s.engine.seen.length === 0) await new Promise((r) => setTimeout(r, 5));
    await new Promise((r) => setTimeout(r, 30));
    assert.equal(s.engine.seen.length, 1);
    give();
    assert.equal(((await (await asked).json()) as any).choices.length, 5);
  } finally {
    s.engine.place = undefined;
  }
});

test("a prompt without text asks for a new text, and echo keeps it", async () => {
  for (const prompt of ["", " \n"]) {
    s.engine.seen = [];
    assert.equal((await (await complete({ prompt, echo: true })).json()).choices[0].text, `${prompt} world`);
    const { system, body } = s.engine.seen[0].spec;
    assert.doesNotMatch(JSON.stringify([system, body.messages]), /\(empty\)|Continue/);
    assert.match(JSON.stringify(body.messages), /beginning of a new text/);
  }
});

test("chat fields that mean nothing here are named", async () => {
  assert.equal((await complete({ tools: [], messages: [], functions: null, moderation: {} })).headers.get("x-openova-ignored"), "moderation,messages,tools");
});
