// Custom tools, token counts, compaction and uploaded files of the Responses API.
import assert from "node:assert/strict";
import { after, before, beforeEach, test } from "node:test";
import { answer, events, fails, HttpError, says, type Script, serve, type Server } from "./fake-engine.js";

let s: Server;
before(async () => void (s = await serve()));
after(() => s.close());
beforeEach(() => {
  s.engine.script = says("Hello there");
  s.engine.seen = [];
});

const json = async (r: Response | Promise<Response>) => (await (await r).json()) as any;
const post = (more: object = {}, path = "", headers = {}) => s.post(`/v1/responses${path}`, { model: "sim-default", input: "hi", ...more }, headers);
const names = (r: Response, kind: string) => (r.headers.get(`x-openova-${kind}`) ?? "").split(",").sort();
const sent = (i = 0) => s.engine.seen[i].spec.body.messages.map((m) => ({ role: m.role, content: m.content.map(({ cache_control, ...b }) => b) }));

const patch = { type: "custom", name: "patch", description: "Applies a patch." };
/** Calls the custom tool in pieces that cut an escape in two. */
const patches: Script = async (_g, sink) => {
  const args = '{"input":"a \\"b\\"\\nc"}';
  sink.toolStart(0, 0, "toolu_1", "patch");
  for (const piece of [args.slice(0, 12), args.slice(12, 14), args.slice(14)]) sink.toolArgs(0, 0, piece);
  const a = answer({ finishReason: "tool_calls", toolCalls: [{ id: "toolu_1", name: "patch", arguments: args }] });
  sink.done(0, a);
  return [a];
};

test("a custom tool is called with text, whole and streamed", async () => {
  s.engine.script = patches;
  const r = await json(post({ tools: [patch] }));
  assert.deepEqual(r.tools, [{ ...patch, format: { type: "text" } }]);
  assert.equal(r.output.length, 1);
  assert.match(r.output[0].id, /^ctc_[0-9a-f]{54}$/);
  assert.deepEqual({ ...r.output[0], id: 0 }, { id: 0, type: "custom_tool_call", status: "completed", call_id: "toolu_1", name: "patch", input: 'a "b"\nc' });
  const all = events(await (await post({ tools: [patch], stream: true })).text());
  const steps = all.filter((e) => e.type.startsWith("response.custom_tool_call_input"));
  assert.deepEqual(new Set(steps.slice(0, -1).map((e) => e.type)), new Set(["response.custom_tool_call_input.delta"]));
  assert.equal(steps.slice(0, -1).map((e) => e.delta).join(""), 'a "b"\nc');
  assert.deepEqual([steps.at(-1).type, steps.at(-1).input, steps.at(-1).output_index], ["response.custom_tool_call_input.done", 'a "b"\nc', 0]);
  assert.equal(steps.at(-1).item_id, all.at(-1).response.output[0].id);
  assert.ok(!all.some((e) => e.type.startsWith("response.function_call_arguments")));
});

test("who streams gets the input of a tool as it is written", async () => {
  await (await post({ tools: [patch], stream: true })).text();
  await (await post({ tools: [patch], stream: true, background: true })).text();
  await post({ tools: [patch] });
  assert.deepEqual(s.engine.seen.map((g) => g.spec.body.tools![0].eager_input_streaming), [true, true, undefined]);
});

test("its call and its output are items of the next turn", async () => {
  s.engine.script = patches;
  const one = await json(post({ tools: [patch] }));
  s.engine.script = says("done");
  const output = { type: "custom_tool_call_output", call_id: "toolu_1", output: "applied" };
  assert.equal((await post({ tools: [patch], previous_response_id: one.id, input: [output] })).status, 200);
  // the caller that keeps the conversation itself sends the same
  assert.equal((await post({ tools: [patch], input: [{ role: "user", content: "hi" }, ...one.output, { ...output, output: [{ type: "input_text", text: "applied" }] }] })).status, 200);
  for (const i of [1, 2]) {
    assert.deepEqual(sent(i).slice(1), [
      { role: "assistant", content: [{ type: "tool_use", id: "toolu_1", name: "patch", input: { input: 'a "b"\nc' } }] },
      { role: "user", content: [{ type: "tool_result", tool_use_id: "toolu_1", content: [{ type: "text", text: "applied" }] }] },
    ]);
  }
  const r = await post({ tools: [patch], previous_response_id: one.id, input: "no output" });
  assert.deepEqual([r.status, (await r.json()).error.code], [400, "missing_tool_results"]);
});

test("a custom tool has a grammar, and is chosen like a function", async () => {
  const grammar = { type: "grammar", syntax: "regex", definition: "[a-z]+" };
  const f = { type: "function", name: "f", parameters: null, description: null, strict: null };
  const r = await post({ tools: [{ ...patch, format: grammar }, f], tool_choice: { type: "custom", name: "patch" } });
  assert.deepEqual((await r.clone().json()).tools[0].format, grammar);
  assert.ok(names(r, "emulated").includes("custom_tool_format"));
  const { body } = s.engine.seen[0].spec;
  assert.match(body.tools![0].description as string, /\[a-z\]\+/);
  assert.deepEqual(body.tool_choice, { type: "tool", name: "patch" });
  await post({ tools: [patch, f, { ...f, name: "g" }], tool_choice: { type: "allowed_tools", mode: "auto", tools: [{ type: "custom", name: "patch" }, { type: "function", name: "f" }] } });
  assert.deepEqual(s.engine.seen[1].spec.body.tools!.map((t) => t.name), ["patch", "f"]);
  for (const [more, param] of [
    [{ tools: [{ ...patch, name: "a b" }] }, "tools[0].name"], [{ tools: [{ ...patch, format: { ...grammar, syntax: "bnf" } }] }, "tools[0].format"], [{ tools: [patch], tool_choice: { type: "custom", name: "x" } }, "tool_choice"],
    [{ input: [{ type: "custom_tool_call", call_id: "c", name: "patch" }] }, "input[0].input"],
  ] as [object, string][]) assert.equal((await json(post(more))).error.param, param);
});

test("a custom call that was cut off keeps the text that came", async () => {
  s.engine.script = async (_g, sink) => {
    sink.toolStart(0, 0, "toolu_1", "patch");
    sink.toolArgs(0, 0, '{"input":"half a');
    const a = answer({ finishReason: "length" });
    sink.done(0, a);
    return [a];
  };
  const r = await json(post({ tools: [patch] }));
  assert.deepEqual([r.status, r.output[0].status, r.output[0].input], ["incomplete", "incomplete", "half a"]);
});

test("input_tokens counts what the same request would send", async () => {
  s.engine.script = says("x", { finishReason: "length" });
  const more = { instructions: "Be kind.", tools: [patch], reasoning: { effort: "high" }, text: { format: { type: "json_object" } } };
  await post(more);
  const r = await post(more, "/input_tokens");
  assert.deepEqual(await r.clone().json(), { object: "response.input_tokens", input_tokens: 95 });
  assert.ok(names(r, "emulated").includes("input_tokens"));
  const [asked, counted] = s.engine.seen.map((g) => g.spec);
  assert.equal(counted.body.max_tokens, 1);
  assert.deepEqual({ ...counted, body: { ...counted.body, max_tokens: 0, thinking: 0 } }, { ...asked, body: { ...asked.body, max_tokens: 0, thinking: 0 } });
  // a budget for thinking does not fit in one token
  assert.equal((await post({ ...more, model: "org/fast" }, "/input_tokens")).status, 200);
  assert.deepEqual(s.engine.seen[2].spec.body.thinking, { type: "disabled" });
  const { id } = await json(s.post("/v1/conversations", { items: [{ role: "user", content: "earlier" }] }));
  assert.equal((await post({ conversation: id }, "/input_tokens")).status, 200);
  assert.match(JSON.stringify(sent(3)), /earlier.*hi/);
  assert.equal((await json(fetch(`${s.url}/v1/conversations/${id}/items`))).data.length, 1);
  assert.equal((await json(post({ input: undefined }, "/input_tokens"))).error.param, "input");
  s.engine.script = fails(new HttpError(400, "context_length_exceeded", "too long", undefined, "messages"));
  assert.equal((await json(post({}, "/input_tokens"))).error.param, "input");
});

test("compact: the user's words, and a summary that comes back as text of the user", async () => {
  const one = await json(post({ input: "first question" }));
  s.engine.script = says("They greeted; the ünïcode key is 42.");
  const r = await post({ previous_response_id: one.id, input: [{ role: "developer", content: "Be brief." }, { role: "user", content: "second question" }], instructions: "Be kind." }, "/compact");
  const compacted = await r.clone().json() as any;
  assert.ok(names(r, "emulated").includes("compaction"));
  assert.deepEqual([compacted.object, compacted.usage.total_tokens, compacted.output.map((i: any) => i.type)], ["response.compaction", 102, ["message", "message", "message", "compaction"]]);
  assert.deepEqual(compacted.output.slice(0, 3).map((i: any) => i.content[0].text), ["first question", "Be brief.", "second question"]);
  assert.match(compacted.output[3].id, /^cmp_[0-9a-f]{54}$/);
  // the model was asked for it after the whole conversation, answers included
  assert.match(JSON.stringify(sent(1)), /first question.*Hello there.*second question.*Write a summary/);

  s.engine.script = says("ok");
  const next = await post({ input: [...compacted.output, { role: "user", content: "third question" }] });
  assert.equal(next.status, 200, await next.clone().text());
  const messages = sent(2);
  assert.match(JSON.stringify(messages), /second question.*the ünïcode key is 42.*third question/);
  const holder = messages.find((m) => JSON.stringify(m).includes("is 42"))!;
  assert.equal(holder.role, "user");
  // the operator's later words stand in a user turn too, but in a block that says so
  assert.ok(holder.content.some((b) => /^Summary of the conversation [^<]*is 42\.$/.test(b.text as string)), JSON.stringify(holder));
  assert.doesNotMatch(s.engine.seen[2].spec.system, /is 42/);
  // compacted again: the old summary goes into the new one
  s.engine.script = says("newer");
  const again = await json(post({ input: compacted.output }, "/compact"));
  assert.deepEqual(again.output.map((i: any) => i.type), ["message", "message", "message", "compaction"]);
  assert.match(JSON.stringify(sent(3)), /is 42.*Write a summary/);
});

test("compact: what is no summary, and what is not finished", async () => {
  const r = await json(post({ input: [{ type: "compaction", encrypted_content: "gAAAAB" }] }));
  assert.equal(r.error.param, "input[0].encrypted_content");
  for (const script of [says(""), says("half", { finishReason: "length" })]) {
    s.engine.script = script;
    assert.equal((await post({}, "/compact")).status, 502);
  }
});

test("an uploaded file is named by its id, and stays so in the kept item", async () => {
  const upload = async (content: BlobPart, name: string, organization = "") => {
    const form = new FormData();
    form.set("purpose", "user_data");
    form.set("file", new Blob([content]), name);
    return (await json(fetch(`${s.url}/v1/files`, { method: "POST", body: form, headers: organization ? { "x-openova-organization": organization } : {} }))).id as string;
  };
  const png = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3]);
  const [image, pdf] = [await upload(png, "a.png"), await upload("%PDF-1.7 x", "b.pdf")];
  const input = [{ role: "user", content: [{ type: "input_image", file_id: image }, { type: "input_file", file_id: pdf }, { type: "input_text", text: "what is it?" }] }];
  const r = await json(post({ input }));
  assert.equal(r.status, "completed", JSON.stringify(r));
  const blocks = sent()[0].content as any[];
  assert.deepEqual(blocks.map((b) => [b.type, b.source?.media_type]), [["image", "image/png"], ["document", "application/pdf"], ["text", undefined]]);
  assert.equal(blocks[0].source.data, Buffer.from(png).toString("base64"));
  assert.equal(blocks[1].title, "b.pdf");
  const [item] = (await json(fetch(`${s.url}/v1/responses/${r.id}/input_items`))).data;
  assert.deepEqual(item.content.slice(0, 2), [{ type: "input_image", detail: "auto", file_id: image }, { type: "input_file", file_id: pdf }]);
  // and the next turn sends it again
  assert.equal((await post({ previous_response_id: r.id })).status, 200);
  assert.equal((sent(1)[0].content as any[])[0].source.data, blocks[0].source.data);
  const foreign = await upload(png, "a.png", "two");
  const refused = await post({ input: [{ role: "user", content: [{ type: "input_image", file_id: foreign }] }] });
  assert.deepEqual([refused.status, (await refused.json()).error.code], [400, "file_not_found"]);
});

test("OpenAI's fields without a meaning here are named, not refused", async () => {
  const r = await post({ background_options: { completion_window: "2h" }, image: {}, storage_routing: "x", access_programs: null });
  assert.equal(r.status, 200);
  assert.deepEqual(names(r, "ignored"), ["image", "storage_routing"]);
});

// ── Web search ──────────────────────────────────────────────────────

const search = { type: "web_search", search_context_size: "low", user_location: { type: "approximate", country: "OM" }, filters: { allowed_domains: ["a.example"] } };
/** Says something, searches, and answers with two sources; the first text has a character of two units. */
const searches: Script = async (_g, sink) => {
  const found = { id: "srv_1", query: "oman", sources: [{ url: "https://a.example", title: "A" }, { url: "https://b.example", title: "B" }] };
  const citation = { start: 7, end: 15, url: "https://a.example", title: "A" };
  sink.text(0, "Look \ud83d\ude00");
  sink.searched?.(0, found);
  sink.text(0, "\ud83d\ude00Muscat");
  sink.cited?.(0, citation);
  const a = answer({ text: "Look \ud83d\ude00\ud83d\ude00Muscat", searches: [found], citations: [citation] });
  sink.done(0, a);
  return [a];
};

test("a web search is an item between the texts, its sources are annotations", async () => {
  s.engine.script = searches;
  const response = await post({ tools: [search], include: ["web_search_call.action.sources"] });
  const r = await json(response);
  const annotation = { type: "url_citation", start_index: 0, end_index: 7, url: "https://a.example", title: "A" };
  assert.deepEqual(r.output.map((i: any) => [i.type, i.status, i.content?.[0].text, i.content?.[0].annotations]), [
    ["message", "completed", "Look \ud83d\ude00", []],
    ["web_search_call", "completed", undefined, undefined],
    ["message", "completed", "\ud83d\ude00Muscat", [annotation]],
  ]);
  assert.match(r.output[1].id, /^ws_/);
  assert.deepEqual(r.output[1].action, { type: "search", query: "oman", queries: ["oman"], sources: [{ type: "url", url: "https://a.example" }, { type: "url", url: "https://b.example" }] });
  assert.deepEqual([r.tools, response.headers.get("x-openova-ignored"), names(response, "emulated")], [[search], null, ["tools.search_context_size"]]);
  assert.deepEqual(s.engine.seen[0].spec.body.tools, [{ type: "web_search_20250305", name: "web_search", max_uses: 2, allowed_domains: ["a.example"], user_location: { type: "approximate", country: "OM" }, ...cached(0) }]);

  const all = events(await (await post({ tools: [{ type: "web_search_preview" }], stream: true })).text());
  const steps = all.filter((e) => /web_search_call|annotation/.test(e.type));
  assert.deepEqual(steps.map((e) => e.type.slice(9)), ["web_search_call.in_progress", "web_search_call.searching", "web_search_call.completed", "output_text.annotation.added"]);
  const last = all.at(-1).response;
  assert.deepEqual([steps[0].item_id, steps[0].output_index, steps[3].annotation, steps[3].annotation_index], [last.output[1].id, 1, annotation, 0]);
  // without `include` the sources are not told
  assert.deepEqual(last.output[1].action, { type: "search", query: "oman", queries: ["oman"] });

  // the next turn has the texts, also when the caller keeps the conversation itself
  s.engine.script = says("ok");
  for (const more of [{ previous_response_id: r.id }, { input: [{ role: "user", content: "hi" }, ...r.output, { role: "user", content: "and" }] }]) {
    s.engine.seen = [];
    assert.equal((await post({ input: "and", tools: [search], ...more })).status, 200);
    const cited = "Web search results, those cited in the answer:\n- A (https://a.example)";
    assert.deepEqual(sent().map((m) => m.content.map((b: any) => b.text ?? b.input ?? b.content[0].text)), [["hi"], ["Look \ud83d\ude00", {}], [cited], ["\ud83d\ude00Muscat"], ["and"]]);
    assert.deepEqual(s.engine.seen[0].spec.body.tools!.map((t: any) => t.name), ["web_search"]);
  }
});

/** The cache breakpoint a tool may carry. */
const cached = (i: number) => {
  const { cache_control } = s.engine.seen[i].spec.body.tools!.at(-1) as any;
  return cache_control ? { cache_control } : {};
};
const offered = (i: number) => {
  const { tools, tool_choice } = s.engine.seen[i].spec.body;
  return [tools?.map((t: any) => t.name), (tool_choice as any)?.type, (tool_choice as any)?.name];
};

test("a web search is chosen by its type, and allowed beside functions", async () => {
  const [a, b] = ["a", "b"].map((name) => ({ type: "function", name, parameters: { type: "object", properties: {} } }));
  const allowed = (mode: string, ...tools: object[]) => ({ type: "allowed_tools", mode, tools });
  const web = { type: "web_search" };
  const cases: [unknown, unknown[]][] = [
    [web, [["a", "b", "web_search"], "tool", "web_search"]],
    ["required", [["a", "b", "web_search"], "any", undefined]],
    [allowed("required", web, a), [["a", "web_search"], "any", undefined]],
    [allowed("auto", web), [["web_search"], undefined, undefined]],
    [allowed("auto", b), [["b"], undefined, undefined]],
  ];
  for (const [i, [tool_choice, expected]] of cases.entries()) {
    const r = await post({ tools: [a, b, web], tool_choice });
    assert.equal(r.status, 200, await r.text());
    const [tools, type, name] = offered(i);
    assert.deepEqual([tools, type === "auto" ? undefined : type, name], expected, JSON.stringify(tool_choice));
  }
  for (const wrong of [allowed("nonsense", web, a), allowed("auto", web, { type: "function", name: "c" }), allowed("auto", web, { type: "custom", name: "a" }), allowed("auto", web, 5 as never)]) {
    const r = await post({ tools: [a, b, web], tool_choice: wrong });
    assert.deepEqual([r.status, (await json(r)).error.param], [400, "tool_choice"], JSON.stringify(wrong));
  }
});

test("an answer that searched goes on from an answer: the turns before it stay as they were", async () => {
  for (const script of [searches, says("Muscat.")]) {
    s.engine.seen = [];
    s.engine.script = says("One.");
    const first = await json(post({ tools: [search] }));
    s.engine.script = script;
    const second = await json(post({ input: undefined, previous_response_id: first.id, tools: [search] }));
    s.engine.script = says("Three.");
    await json(post({ input: "and", previous_response_id: second.id, tools: [search] }));
    // the last user turn of the second, which asks to go on, is of that request alone
    const [before, after] = [sent(1).slice(0, -1), sent(2)];
    assert.deepEqual(after.slice(0, before.length - 1), before.slice(0, -1));
    assert.deepEqual(after[before.length - 1].content.slice(0, before.at(-1)!.content.length), before.at(-1)!.content);
  }
});

test("what a web search cannot do is refused by name", async () => {
  for (const [more, param] of [
    [{ external_web_access: false }, "tools[0].external_web_access"], [{ search_content_types: ["image"] }, "tools[0].search_content_types"], [{ filters: 5 }, "tools[0].filters"],
    [{ filters: { allowed_domains: "a" } }, "tools.filters.allowed_domains"], [{ search_context_size: "huge" }, "tools.search_context_size"], [{ user_location: { city: 5 } }, "tools.user_location"],
  ] as const) {
    const r = await post({ tools: [{ type: "web_search", ...more }] });
    assert.deepEqual([r.status, (await json(r)).error.param], [400, param]);
  }
  assert.equal((await post({ tools: [{ type: "file_search" }] })).status, 400);
});
