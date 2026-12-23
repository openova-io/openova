import assert from "node:assert/strict";
import { after, before, beforeEach, test } from "node:test";
import { MAX_FILE_BYTES } from "../src/routes/files.js";
import { answer, events, failsLate, HttpError, says, type Script, serve, type Server } from "./fake-engine.js";

let s: Server;
before(async () => void (s = await serve()));
after(() => s.close());
beforeEach(() => {
  s.engine.script = says("Hello there");
  s.engine.seen = [];
});

type Any = any;
const hi = { role: "user", content: "hi" };
const chat = (more: object = {}, headers = {}) => s.post("/v1/chat/completions", { model: "sim-default", messages: [hi], ...more }, headers);
const call = async (method: string, path: string, headers = {}): Promise<[number, Any]> => {
  const r = await fetch(s.url + path, { method, headers });
  return [r.status, await r.json()];
};
const org = (name: string) => ({ "x-openova-organization": name });

// ── Calls in their other forms ──────────────────────────────────────

const ARGS = JSON.stringify({ input: 'print("é")\n' });
/** One call of `sql`, its arguments in pieces of three characters. */
const calls: Script = async (_g, sink) => {
  sink.toolStart(0, 0, "toolu_1", "sql");
  for (let i = 0; i < ARGS.length; i += 3) sink.toolArgs(0, 0, ARGS.slice(i, i + 3));
  const a = answer({ finishReason: "tool_calls", toolCalls: [{ id: "toolu_1", name: "sql", arguments: ARGS }] });
  sink.done(0, a);
  return [a];
};

test("a custom tool's call is told as text, whole and streamed", async () => {
  s.engine.script = calls;
  const more = { tools: [{ type: "custom", custom: { name: "sql" } }] };
  const { choices } = await (await chat(more)).json();
  assert.deepEqual(choices[0].message.tool_calls, [{ id: "toolu_1", type: "custom", custom: { name: "sql", input: 'print("é")\n' } }]);
  assert.equal(choices[0].finish_reason, "tool_calls");
  const deltas = events(await (await chat({ ...more, stream: true })).text()).slice(1, -1).map((c) => c.choices[0].delta);
  assert.deepEqual(deltas.shift().tool_calls, [{ index: 0, id: "toolu_1", type: "custom", custom: { name: "sql", input: "" } }]);
  assert.deepEqual(deltas.pop(), {});
  assert.ok(deltas.length > 2, "in pieces");
  assert.equal(deltas.map((d) => d.tool_calls[0].custom.input).join(""), 'print("é")\n');
});

test("a call held back to the end, or in another form, still comes whole", async () => {
  for (const [args, text] of [[ARGS, 'print("é")\n'], ['{"query":"x"}', '{"query":"x"}']]) {
    s.engine.script = async () => [answer({ finishReason: "tool_calls", toolCalls: [{ id: "t", name: "sql", arguments: args }] })];
    const deltas = events(await (await chat({ tools: [{ type: "custom", custom: { name: "sql" } }], stream: true })).text()).slice(2, -2).map((c) => c.choices[0].delta);
    assert.equal(deltas.map((d) => d.tool_calls[0].custom.input).join(""), text);
  }
});

test("a request with functions is answered with a function_call", async () => {
  s.engine.script = calls;
  const more = { functions: [{ name: "sql", parameters: { type: "object", properties: {} } }] };
  const { choices } = await (await chat(more)).json();
  assert.deepEqual([choices[0].message.function_call, choices[0].message.tool_calls, choices[0].finish_reason], [{ name: "sql", arguments: ARGS }, undefined, "function_call"]);
  const all = events(await (await chat({ ...more, stream: true })).text()).slice(1, -1).map((c) => c.choices[0]);
  assert.equal(all.at(-1).finish_reason, "function_call");
  assert.deepEqual(all[0].delta, { function_call: { name: "sql", arguments: "" } });
  assert.equal(all.slice(0, -1).map((c) => c.delta.function_call.arguments).join(""), ARGS);
  s.engine.script = says("no call");
  assert.equal((await (await chat(more)).json()).choices[0].finish_reason, "stop");
});

// ── Kept chat completions ───────────────────────────────────────────

test("a chat with store is kept: read, listed by model and metadata, changed, deleted", async () => {
  const acme = org("kept");
  const make = async (more: object) => (await (await chat({ store: true, ...more }, acme)).json()).id as string;
  const first = await make({ metadata: { a: "1", b: "x" }, temperature: 0.5 });
  const second = await make({ metadata: { a: "2" }, stream: false, model: "org/fast" });
  const text = await (await chat({ store: true, stream: true, metadata: { a: "1" } }, acme)).text();
  const third = events(text)[0].id;
  await (await chat({ metadata: { a: "1" } }, acme)).json();
  await (await chat({ store: false }, acme)).json();

  const [status, one] = await call("GET", `/v1/chat/completions/${first}`, acme);
  assert.deepEqual([status, one.object, one.choices[0].message.content, one.metadata, one.temperature, one.usage.completion_tokens], [200, "chat.completion", "Hello there", { a: "1", b: "x" }, 0.5, 7]);
  const ids = async (query = "") => (await call("GET", `/v1/chat/completions${query}`, acme))[1].data.map((c: Any) => c.id);
  assert.deepEqual(await ids(), [first, second, third]);
  assert.deepEqual(await ids("?order=desc"), [third, second, first]);
  assert.deepEqual(await ids("?model=org/fast"), [second]);
  assert.deepEqual(await ids("?metadata[a]=1"), [first, third]);
  assert.deepEqual(await ids("?metadata[a]=1&metadata[b]=x"), [first]);
  assert.deepEqual(await ids(`?after=${first}&limit=1`), [second]);
  const [, page] = await call("GET", "/v1/chat/completions?limit=2", acme);
  assert.deepEqual([page.object, page.first_id, page.last_id, page.has_more], ["list", first, second, true]);
  assert.equal((await call("GET", "/v1/chat/completions?limit=3", acme))[1].has_more, false);

  const changed = await (await s.post(`/v1/chat/completions/${first}`, { metadata: { c: "3" } }, acme)).json();
  assert.deepEqual([changed.id, changed.metadata], [first, { c: "3" }]);
  assert.deepEqual(await ids("?metadata[a]=1"), [third]);
  assert.deepEqual(await ids("?metadata[c]=3"), [first]);
  assert.deepEqual(await call("DELETE", `/v1/chat/completions/${first}`, acme), [200, { object: "chat.completion.deleted", id: first, deleted: true }]);
  assert.deepEqual(await ids(), [second, third]);
  assert.equal((await call("GET", `/v1/chat/completions/${first}`, acme))[0], 404);
});

test("the messages of a kept chat, as the caller wrote them", async () => {
  const parts = [{ type: "text", text: "look" }, { type: "image_url", image_url: { url: "https://x.example/a.png" } }];
  const { id } = await (await chat({ store: true, messages: [{ role: "system", content: "Be brief." }, { role: "user", content: parts, name: "bob" }] })).json();
  const [, list] = await call("GET", `/v1/chat/completions/${id}/messages`);
  assert.deepEqual(list.data, [
    { id: `${id}-0`, role: "system", content: "Be brief.", content_parts: null, name: null },
    { id: `${id}-1`, role: "user", content: null, content_parts: parts, name: "bob" },
  ]);
  assert.deepEqual((await call("GET", `/v1/chat/completions/${id}/messages?after=${id}-0`))[1].data.map((m: Any) => m.id), [`${id}-1`]);
});

test("many chats kept at once are all in the list", async () => {
  const many = org("many");
  const made = await Promise.all(Array.from({ length: 25 }, async () => (await (await chat({ store: true }, many)).json()).id));
  const [, all] = await call("GET", "/v1/chat/completions?limit=100", many);
  assert.deepEqual(new Set(all.data.map((c: Any) => c.id)), new Set(made));
  await Promise.all(made.slice(0, 20).map((id) => call("DELETE", `/v1/chat/completions/${id}`, many)));
  assert.equal((await call("GET", "/v1/chat/completions?limit=100", many))[1].data.length, 5);
});

test("nothing is kept of a failed chat, and one organization does not see another's", async () => {
  const [a, b] = [org("a"), org("b")];
  s.engine.script = failsLate(new HttpError(502, "backend_error", "broke"));
  await (await chat({ store: true, stream: true }, a)).text();
  assert.equal((await call("GET", "/v1/chat/completions", a))[1].data.length, 0);
  s.engine.script = says("x");
  const { id } = await (await chat({ store: true }, a)).json();
  for (const [method, path] of [["GET", ""], ["DELETE", ""], ["GET", "/messages"]]) {
    const [status, { error }] = await call(method, `/v1/chat/completions/${id}${path}`, b);
    assert.deepEqual([status, error.code], [404, "chat_completion_not_found"]);
  }
  assert.equal((await s.post(`/v1/chat/completions/${id}`, { metadata: {} }, b)).status, 404);
  assert.equal((await call("GET", "/v1/chat/completions", b))[1].data.length, 0);
  assert.equal((await call("GET", `/v1/chat/completions/${id}`, a))[0], 200);
  for (const query of ["limit=0", "limit=x", "order=up", "after=nope"]) assert.equal((await call("GET", `/v1/chat/completions?${query}`, a))[0], 400, query);
  assert.equal((await s.post(`/v1/chat/completions/${id}`, {}, a)).status, 400);
  assert.equal((await chat({ store: "yes" })).status, 400);
});

// ── Files ───────────────────────────────────────────────────────────

const upload = async (content: Uint8Array | string, fields: Record<string, string> = { purpose: "user_data" }, headers = {}, name = "a.bin"): Promise<[number, Any]> => {
  const form = new FormData();
  form.set("file", new File([content as never], name));
  for (const [k, v] of Object.entries(fields)) form.set(k, v);
  const r = await fetch(`${s.url}/v1/files`, { method: "POST", body: form, headers });
  return [r.status, await r.json()];
};
const PNG = Buffer.from("iVBORw0KGgo=", "base64");

test("a file: uploaded, read, downloaded, listed, deleted", async () => {
  const mine = org("files");
  const bytes = Buffer.from([0x25, 0x50, 0x44, 0x46, 0x2d, 0, 255, 13, 10, 45, 45]);
  const [status, file] = await upload(bytes, { purpose: "user_data" }, mine, "é b.pdf");
  assert.equal(status, 200);
  assert.match(file.id, /^file-/);
  assert.deepEqual([file.object, file.bytes, file.filename, file.purpose, file.status, "expires_at" in file], ["file", 11, "é b.pdf", "user_data", "processed", false]);
  assert.deepEqual(await call("GET", `/v1/files/${file.id}`, mine), [200, file]);
  const content = await fetch(`${s.url}/v1/files/${file.id}/content`, { headers: mine });
  assert.deepEqual(Buffer.from(await content.arrayBuffer()), bytes);
  const [, other] = await upload("x", { purpose: "vision", "expires_after[anchor]": "created_at", "expires_after[seconds]": "3600" }, mine);
  assert.equal(other.expires_at, other.created_at + 3600);
  const ids = async (query = "") => (await call("GET", `/v1/files${query}`, mine))[1].data.map((f: Any) => f.id);
  assert.deepEqual(await ids(), [other.id, file.id]);
  assert.deepEqual(await ids("?order=asc&limit=1"), [file.id]);
  assert.deepEqual(await ids("?purpose=vision"), [other.id]);
  for (const path of [`/v1/files/${file.id}`, `/v1/files/${file.id}/content`]) assert.equal((await call("GET", path, org("another")))[0], 404);
  assert.deepEqual(await call("DELETE", `/v1/files/${file.id}`, mine), [200, { id: file.id, object: "file", deleted: true }]);
  assert.deepEqual(await ids(), [other.id]);
  assert.equal((await call("DELETE", `/v1/files/${file.id}`, mine))[0], 404);
});

test("a message names a file by id: a PDF, a text, an image", async () => {
  const id = async (content: Uint8Array | string, name: string) => (await upload(content, { purpose: "user_data" }, {}, name))[1].id;
  const [pdf, text, image] = [await id("%PDF-1.7 x", "a.pdf"), await id("a,b\n1,2", "b.csv"), await id(PNG, "c.png")];
  const file = (file_id: string) => ({ type: "file", file: { file_id } });
  const content = [file(pdf), file(text), { type: "image_url", image_url: { file_id: image } }, file(pdf)];
  const r = await chat({ messages: [{ role: "user", content }], store: true });
  assert.equal(r.status, 200);
  const blocks = s.engine.seen[0].spec.body.messages[0].content.map(({ cache_control: _, ...b }) => b);
  const document = { type: "document", source: { type: "base64", media_type: "application/pdf", data: Buffer.from("%PDF-1.7 x").toString("base64") }, title: "a.pdf" };
  assert.deepEqual(blocks, [
    document,
    { type: "document", source: { type: "text", media_type: "text/plain", data: "a,b\n1,2" }, title: "b.csv" },
    { type: "image", source: { type: "base64", media_type: "image/png", data: PNG.toString("base64") } },
    document,
  ]);
  // the kept chat names the file, it does not hold it
  const [, list] = await call("GET", `/v1/chat/completions/${(await r.json()).id}/messages`);
  assert.deepEqual(list.data[0].content_parts, content);

  for (const [headers, file_id] of [[org("another"), pdf], [{}, "file-nope"], [{}, 5]] as const) {
    const bad = await chat({ messages: [hi, { role: "user", content: [{ type: "text", text: "x" }, file(file_id as string)] }] }, headers);
    const { error } = await bad.json();
    assert.deepEqual([bad.status, error.code, error.param], [400, "file_not_found", "messages[1].content[1].file.file_id"]);
  }
  const zip = await id(Buffer.from([0x50, 0x4b, 3, 4, 0xff, 0xfe, 0]), "d.zip");
  assert.equal((await (await chat({ messages: [{ role: "user", content: [file(zip)] }] })).json()).error.code, "unsupported_content");
});

test("what is no upload is a 400, too large a 413", async () => {
  for (const [content, fields, param] of [
    ["x", {}, "purpose"], ["x", { purpose: "fun" }, "purpose"], ["", { purpose: "user_data" }, "file"],
    ["x", { purpose: "user_data", "expires_after[seconds]": "3600" }, "expires_after.anchor"],
    ["x", { purpose: "user_data", "expires_after[anchor]": "created_at", "expires_after[seconds]": "5" }, "expires_after.seconds"],
  ] as const) {
    const [status, { error }] = await upload(content, fields as Record<string, string>);
    assert.deepEqual([status, error.param], [400, param]);
  }
  const form = new FormData();
  form.set("purpose", "user_data");
  form.set("file", "a text, not a file");
  assert.equal((await fetch(`${s.url}/v1/files`, { method: "POST", body: form })).status, 400);
  assert.equal((await s.post("/v1/files", { purpose: "user_data" })).status, 400);
  assert.equal((await s.post("/v1/files", "garbage", { "content-type": "multipart/form-data" })).status, 400);
  assert.equal((await s.post("/v1/files", "garbage", { "content-type": "multipart/form-data; boundary=x" })).status, 400);
  assert.equal((await upload(Buffer.alloc(MAX_FILE_BYTES + 1, 97)))[0], 413);
  // only this route takes a form
  assert.equal((await fetch(`${s.url}/v1/chat/completions`, { method: "POST", body: form })).status, 415);
});
