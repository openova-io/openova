import assert from "node:assert/strict";
import { test } from "node:test";
import { HttpError } from "../src/core.js";
import { modern } from "../src/legacy.js";
import { chatToGeneration, type TranslateContext } from "../src/translate.js";

const CTX: TranslateContext = { modelMap: { std: "claude-sonnet-4-6" }, cacheTtl: "5m", organization: "", defaultMaxTokens: 32000 };
const hi = { role: "user", content: "hi" };
const gen = (o: object = {}) => chatToGeneration({ model: "std", messages: [hi], ...o }, CTX);
const f = { name: "look", description: "Looks.", parameters: { type: "object", properties: { q: { type: "string" } } } };
const fcall = (name: string, args = '{"q":"x"}', more: object = {}) => ({ role: "assistant", content: null, function_call: { name, arguments: args }, ...more });

function refused(o: object, param: string, message: RegExp): void {
  assert.throws(() => gen(o), (err) => {
    assert.ok(err instanceof HttpError, String(err));
    assert.deepEqual([err.status, err.param], [400, param], err.message);
    assert.match(err.message, message);
    return true;
  });
}

test("functions become tools, with one call per answer", () => {
  const old = gen({ functions: [f] });
  const now = gen({ tools: [{ type: "function", function: f }], parallel_tool_calls: false });
  assert.deepEqual(old, now);
  assert.deepEqual(gen({ functions: [f], function_call: { name: "look" } }).spec.body.tool_choice, { type: "tool", name: "look", disable_parallel_tool_use: true });
  assert.deepEqual(gen({ functions: [f], function_call: "none" }).spec.body.tool_choice, { type: "none" });
  assert.deepEqual(gen({ functions: [f], function_call: "auto" }), old);
  assert.deepEqual(gen({ functions: null, function_call: null }), gen());
  assert.equal(gen({ function_call: "none" }).spec.body.tools, undefined);
});

test("a function call and its result become a tool call and a tool result", () => {
  const { messages } = gen({ functions: [f], messages: [hi, fcall("look"), { role: "function", name: "look", content: "found" }, { role: "user", content: "and?" }] }).spec.body;
  const [, assistant, user] = messages;
  const use = assistant.content[0];
  assert.deepEqual([use.type, use.name, use.input], ["tool_use", "look", { q: "x" }]);
  assert.deepEqual([user.content[0].type, user.content[0].tool_use_id, user.content[0].content], ["tool_result", use.id, [{ type: "text", text: "found" }]]);
  assert.equal(user.content[1].text, "and?");
});

test("the old API's loose histories are taken: a call without a result, a result without a call, another name", () => {
  const results = (list: object[]) => gen({ functions: [f], messages: list }).spec.body.messages.flatMap((m) => m.content).filter((b) => b.type === "tool_result").map((b: any) => b.content[0].text);
  assert.deepEqual(results([hi, fcall("look"), { role: "user", content: "never mind" }]), ["(no result)"]);
  assert.deepEqual(results([hi, fcall("look")]), ["(no result)"]);
  assert.deepEqual(results([hi, { role: "function", name: "look", content: "found" }]), ["found"]);
  assert.deepEqual(results([hi, fcall("look"), { role: "function", name: "other", content: "found" }]), ["(no result)", "found"]);
  assert.deepEqual(results([hi, fcall("look"), { role: "function", name: "look", content: null }]), ["(empty)"]);
  // twice the same function, one after the other
  assert.deepEqual(results([hi, fcall("look"), { role: "function", name: "look", content: "1" }, fcall("look"), { role: "function", name: "look", content: "2" }]), ["1", "2"]);
});

test("the turns of an old conversation stay the beginning of the next one's", () => {
  const turn = [hi, fcall("look"), { role: "function", name: "look", content: "found" }];
  const next = [...turn, { role: "assistant", content: "It is there." }, { role: "user", content: "thanks" }];
  const blocks = (messages: object[]) => gen({ functions: [f], messages }).spec.body.messages.flatMap((m) => m.content.map(({ cache_control: _, ...b }) => JSON.stringify([m.role, b])));
  const [a, b] = [blocks(turn), blocks(next)];
  assert.deepEqual(b.slice(0, a.length), a);
});

test("errors name the caller's own fields and places", () => {
  refused({ functions: [f], tools: [] }, "functions", /cannot be used together/);
  refused({ function_call: "auto", tool_choice: "auto" }, "function_call", /cannot be used together/);
  refused({ functions: {} }, "functions", /array/);
  refused({ functions: [null] }, "functions[0]", /'functions\[0\]'/);
  refused({ functions: [f, { name: "a b" }] }, "functions[1].name", /'functions\[1\]\.name'/);
  refused({ functions: [f, f] }, "functions[1].name", /Duplicate/);
  refused({ functions: [f], function_call: { name: "z" } }, "function_call", /'function_call'.*'z'.*'functions'/);
  refused({ functions: [f], function_call: "required" }, "function_call", /'function_call'/);
  refused({ messages: [hi, fcall("look"), hi, fcall("a b")] }, "messages[3].function_call.name", /'messages\[3\]\.function_call\.name'/);
  refused({ messages: [hi, { role: "assistant", content: null, function_call: "x" }] }, "messages[1].function_call", /object/);
  refused({ messages: [hi, { role: "function", content: "x" }] }, "messages[1].name", /messages\[1\]/);
  refused({ messages: [hi, fcall("look"), { role: "user", content: 5 }] }, "messages[2].content", /messages\[2\]/);
  refused({ messages: [fcall("look", "{}", { tool_calls: [] })] }, "messages[0].function_call", /together/);
});

test("a web search of an earlier turn is a call with the sources its text cites", () => {
  const annotation = (url: string, title: unknown) => ({ type: "url_citation", url_citation: { start_index: 0, end_index: 1, url, title } });
  const answer = { role: "assistant", content: "It is 26.", annotations: [annotation("https://a.example", "A\n1"), annotation("https://a.example", "A 1"), { type: "url_citation", url: "https://b.example" }, { type: "file_citation" }, null] };
  const { body, back } = modern({ messages: [{ role: "user", content: "q" }, answer, { role: "user", content: 5 }] });
  assert.deepEqual(body.messages, [
    { role: "user", content: "q" },
    { role: "assistant", content: null, tool_calls: [{ id: "search_1", type: "function", function: { name: "web_search", arguments: "{}" } }] },
    { role: "tool", tool_call_id: "search_1", content: "Web search results, those cited in the answer:\n- A 1 (https://a.example)\n-  (https://b.example)" },
    answer,
    { role: "user", content: 5 },
  ]);
  assert.equal((back(new HttpError(400, "invalid_request", "Invalid 'messages[4]'.", undefined, "messages[4].content")) as HttpError).param, "messages[2].content");
  // nothing cited, nothing rewritten
  const plain = { messages: [{ role: "assistant", content: "x", annotations: [] }] };
  assert.equal(modern(plain).body, plain);
});
