import assert from "node:assert/strict";
import { connect } from "node:net";
import { after, before, beforeEach, test } from "node:test";
import { MAX_FILE_BYTES } from "../src/routes/files.js";
import { LruStore } from "../src/store.js";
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

// ── The lists and what they list ────────────────────────────────────

const on = (server: Server) => {
  const get = async (path: string): Promise<[number, Any]> => {
    const r = await fetch(server.url + path);
    return [r.status, await r.json()];
  };
  const file = async (text: string): Promise<string> => {
    const form = new FormData();
    form.set("file", new File([text], "a.txt"));
    form.set("purpose", "user_data");
    return ((await (await fetch(`${server.url}/v1/files`, { method: "POST", body: form })).json()) as Any).id;
  };
  const kept = async (more: object = {}): Promise<string> => ((await (await server.post("/v1/chat/completions", { model: "sim-default", messages: [hi], store: true, ...more })).json()) as Any).id;
  const listed = async (path: string) => (await get(path))[1].data.map((o: Any) => o.id);
  return { get, file, kept, listed };
};
const having = async (options: Any, work: (server: Server) => Promise<void>) => {
  const server = await serve(options);
  try {
    await work(server);
  } finally {
    await server.close();
  }
};

test("a list has what is still there: not the evicted, not the expired, and all that is in use", async () => {
  await having({ store: new LruStore({ maxBytes: 6000, ttlMs: 1e9 }) }, async (server) => {
    const { get, file, listed } = on(server);
    for (let i = 0; i < 4; i++) await file("x".repeat(1200));
    const ids = await listed("/v1/files");
    assert.ok(ids.length > 0 && ids.length < 4);
    for (const id of ids) assert.equal((await get(`/v1/files/${id}`))[0], 200);
  });
  let now = 0;
  await having({ store: new LruStore({ maxBytes: 1e6, ttlMs: 1000, now: () => now }) }, async (server) => {
    const { get, file, kept, listed } = on(server);
    const [used, idle, chatId] = [await file("used"), await file("idle"), await kept()];
    for (let i = 0; i < 3; i++) {
      now += 600;
      assert.deepEqual([(await get(`/v1/files/${used}`))[0], (await get(`/v1/chat/completions/${chatId}`))[0]], [200, 200]);
    }
    assert.equal((await get(`/v1/files/${idle}`))[0], 404);
    assert.deepEqual([await listed("/v1/files"), await listed("/v1/chat/completions")], [[used], [chatId]]);
  });
});

test("a chat deleted while it is changed stays deleted", async () => {
  await having({}, async (server) => {
    const { get, kept, listed } = on(server);
    for (let i = 0; i < 20; i++) {
      const id = await kept();
      const [changed, deleted] = await Promise.all([server.post(`/v1/chat/completions/${id}`, { metadata: { a: "1" } }), fetch(`${server.url}/v1/chat/completions/${id}`, { method: "DELETE" })]);
      assert.equal(deleted.status, 200);
      assert.ok(changed.status === 200 || changed.status === 404);
      assert.equal((await get(`/v1/chat/completions/${id}`))[0], 404);
    }
    assert.deepEqual(await listed("/v1/chat/completions"), []);
  });
});

test("the next page is found although the cursor no longer fits the query", async () => {
  await having({}, async (server) => {
    const { kept, listed } = on(server);
    const ids: string[] = [];
    for (let i = 0; i < 4; i++) ids.push(await kept({ metadata: { state: "new" } }));
    assert.deepEqual(await listed("/v1/chat/completions?metadata[state]=new&limit=2"), ids.slice(0, 2));
    for (const id of ids.slice(0, 2)) await server.post(`/v1/chat/completions/${id}`, { metadata: { state: "done" } });
    assert.deepEqual(await listed(`/v1/chat/completions?metadata[state]=new&limit=2&after=${ids[1]}`), ids.slice(2));
  });
});

test("what is read counts against the memory of all requests", async () => {
  // more than the connections themselves take in
  const text = "x".repeat(8 * 1024 * 1024);
  await having({ maxBufferBytes: 64 * 1024 * 1024 }, async (server) => {
    const { get, file, kept } = on(server);
    const [id, chatId] = [await file(text), await kept({ messages: [{ role: "user", content: text }] })];
    const paths = [`/v1/files/${id}/content`, `/v1/chat/completions/${chatId}/messages`];
    // each alone has room
    for (const path of paths) assert.equal((await fetch(server.url + path).then(async (r) => (await r.text(), r))).status, 200, path);
    for (const path of paths) {
      const sockets = Array.from({ length: 8 }, () => connect(Number(new URL(server.url).port), "127.0.0.1"));
      for (const c of sockets) c.pause().write(`GET ${path} HTTP/1.1\r\nhost: x\r\n\r\n`);
      // they do not read, so what they asked for stays held
      let status = 0;
      for (let i = 0; i < 100 && status !== 429; i++) {
        await new Promise((r) => setTimeout(r, 10));
        [status] = await get(`/v1/files/${id}`);
      }
      for (const c of sockets) c.destroy();
      assert.equal(status, 429, path);
      for (let i = 0; i < 100 && status !== 200; i++) {
        await new Promise((r) => setTimeout(r, 10));
        [status] = await get(`/v1/files/${id}`);
      }
      assert.equal(status, 200, path);
    }
  });
});

test("a form of very many parts, and a file id that is no string, are a 400", async () => {
  const part = '--b\r\ncontent-disposition: form-data; name="a"; filename="a"\r\n\r\n\r\n';
  const r = await fetch(`${s.url}/v1/files`, { method: "POST", headers: { "content-type": "multipart/form-data; boundary=b" }, body: `${part.repeat(17)}--b--\r\n` });
  assert.deepEqual([r.status, ((await r.json()) as Any).error.message], [400, "The form has more than 16 parts."]);
  // whatever else the header says
  for (const type of ["xboundary=zzz; boundary=b", 'a="; boundary=zzz"; boundary=b', "boundary=b; boundary=zzz", 'boundary="b"']) {
    const hidden = await fetch(`${s.url}/v1/files`, { method: "POST", headers: { "content-type": `multipart/form-data; ${type}` }, body: `${part.repeat(17)}--b--\r\n` });
    assert.equal(hidden.status, 400, type);
  }
  for (const file_id of [{ toString: 1 }, [{ toString: 1 }], true]) {
    const bad = await chat({ messages: [{ role: "user", content: [{ type: "file", file: { file_id } }] }] });
    assert.deepEqual([bad.status, (await bad.json()).error.code], [400, "file_not_found"]);
  }
});

test("a file uploaded while an expired one is named is in the list", async () => {
  const clock = Date.now;
  let ahead = 0;
  Date.now = () => clock() + ahead;
  try {
    const mine = org("lists");
    for (let i = 0; i < 24; i++) {
      const [, old] = await upload("old", { purpose: "user_data", "expires_after[anchor]": "created_at", "expires_after[seconds]": "3600" }, mine);
      ahead += 3_700_000;
      const naming = async () => {
        for (let k = i % 12; k > 0; k--) await new Promise((r) => setImmediate(r));
        await (await chat({ messages: [{ role: "user", content: [{ type: "file", file: { file_id: old.id } }] }] }, mine)).text();
      };
      const [[, fresh]] = await Promise.all([upload("new", { purpose: "user_data" }, mine), naming()]);
      const [, list] = await call("GET", "/v1/files", mine);
      assert.ok(list.data.some((f: Any) => f.id === fresh.id), `round ${i}`);
    }
  } finally {
    Date.now = clock;
  }
});
