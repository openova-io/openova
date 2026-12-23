import assert from "node:assert/strict";
import { connect } from "node:net";
import { after, before, test } from "node:test";
import Fastify from "fastify";
import { HTTP_OPTIONS, registerHttp } from "../src/http.js";
import { answer, fails, HttpError, says, serve, type Server } from "./fake-engine.js";

let s: Server;
before(async () => void (s = await serve()));
after(() => s.close());

const chat = { model: "sim-default", messages: [{ role: "user", content: "hi" }] };

async function error(r: Response, status: number, code: string, type = "invalid_request_error") {
  const body = await r.json();
  assert.equal(r.status, status, JSON.stringify(body));
  assert.deepEqual(Object.keys(body), ["error"]);
  assert.deepEqual(Object.keys(body.error).sort(), ["code", "message", "param", "type"]);
  assert.equal(body.error.code, code);
  assert.equal(body.error.type, type);
  assert.match(r.headers.get("x-request-id") ?? "", /./);
  return body.error;
}

const raw = (url: string, bytes: string) =>
  new Promise<string>((resolve, reject) => {
    const socket = connect(Number(new URL(url).port), "127.0.0.1", () => socket.write(bytes));
    let all = "";
    socket.on("data", (d) => (all += d)).on("close", () => resolve(all)).on("error", reject);
  });

test("every failure has the OpenAI error body", async () => {
  await error(await s.post("/v1/chat/completions", '{"model":'), 400, "invalid_request");
  await error(await s.post("/v1/chat/completions", ""), 400, "invalid_request");
  await error(await s.post("/v1/chat/completions", "[]"), 400, "invalid_request");
  await error(await s.post("/v1/chat/completions", "null"), 400, "invalid_request");
  await error(await s.post("/v1/chat/completions", '{"__proto__":{"x":1}}'), 400, "invalid_request");
  await error(await s.post("/v1/chat/completions", "x=1", { "content-type": "application/x-www-form-urlencoded" }), 415, "unsupported_media_type");
  await error(await s.post("/v1/chat/completions", "{}", { "content-type": "text/plain" }), 415, "unsupported_media_type");
  const e = await error(await s.post("/v1/nothing?key=secret", {}), 404, "unknown_url");
  assert.equal(e.message, "Unknown request URL: POST /v1/nothing");
  await error(await s.post("/v1/nothing", "x", { "content-type": "multipart/form-data" }), 404, "unknown_url");
  await error(await fetch(`${s.url}/v1/models/%zz`), 400, "invalid_request");
});

test("a wrong method is a 405 with Allow", async () => {
  const r = await fetch(`${s.url}/v1/completions`);
  assert.equal(r.headers.get("allow"), "POST");
  await error(r, 405, "method_not_supported");
  await error(await fetch(`${s.url}/v1/responses/resp_x`, { method: "PUT", body: "x" }), 405, "method_not_supported");
  await error(await s.post("/v1/models/sim-default", {}), 405, "method_not_supported");
});

test("a body over the limit is a 413, deep nesting is no 500", async () => {
  const app = Fastify(HTTP_OPTIONS);
  registerHttp(app);
  app.post("/v1/small", { bodyLimit: 10 }, async (r) => r.body);
  const r = await app.inject({ method: "POST", url: "/v1/small", payload: { a: "0123456789" } });
  assert.equal(r.statusCode, 413);
  assert.equal(r.json().error.code, "request_too_large");
  const deep = "[".repeat(200000) + "]".repeat(200000);
  for (const [path, field] of [["/v1/chat/completions", "messages"], ["/v1/responses", "input"], ["/v1/responses", "text"], ["/v1/completions", "prompt"]]) {
    const body = `{"model":"sim-default","messages":[{"role":"user","content":"x"}],"${field}":${deep}}`;
    assert.equal((await s.post(path, body)).status, 400, `${path} ${field}`);
    assert.equal((await s.post(path, `{"model":"sim-default","input":"x","prompt":"x","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","name":"f","parameters":{"a":${deep}},"function":{"name":"f","parameters":{"a":${deep}}}}]}`)).status, 400, path);
  }
  // also where nobody looks at it, but not within a text
  const nested = (n: number) => `{"model":"sim-default","messages":[{"role":"user","content":"\\"${"[".repeat(300)}"}],"unknown":${"[".repeat(n)}${"]".repeat(n)}}`;
  assert.equal((await s.post("/v1/chat/completions", nested(255))).status, 200);
  const e = await error(await s.post("/v1/chat/completions", nested(256)), 400, "invalid_request");
  assert.equal(e.message, "The JSON is nested too deeply: at most 256 levels.");
});

test("bytes that are not HTTP get the error body too", async () => {
  const text = await raw(s.url, "NOT HTTP\r\n\r\n");
  assert.match(text, /^HTTP\/1\.1 400 Bad Request/);
  assert.equal(JSON.parse(text.split("\r\n\r\n")[1]).error.type, "invalid_request_error");
  assert.match(await raw(s.url, `GET /health HTTP/1.1\r\nhost: x\r\nx-a: ${"a".repeat(70000)}\r\n\r\n`), /^HTTP\/1\.1 431 /);
});

test("engine errors keep their status, param and Retry-After; unexpected ones tell nothing", async () => {
  s.engine.script = fails(new HttpError(429, "rate_limit_exceeded", "busy", 2.2));
  const r = await s.post("/v1/chat/completions", chat);
  assert.equal(r.headers.get("retry-after"), "3");
  await error(r, 429, "rate_limit_exceeded", "rate_limit_error");
  s.engine.script = fails(new HttpError(400, "context_length_exceeded", "long", undefined, "messages"));
  assert.equal((await error(await s.post("/v1/chat/completions", chat), 400, "context_length_exceeded")).param, "messages");
  s.engine.script = fails(new Error("token sk-secret at /home/x"));
  const e = await error(await s.post("/v1/chat/completions", chat), 500, "internal_error", "server_error");
  assert.doesNotMatch(e.message, /secret|home/);
});

test("the OpenAI headers; a caller's x-request-id is echoed only when it is harmless", async () => {
  const id = async (value?: string) => {
    const r = await fetch(`${s.url}/v1/models`, { headers: value === undefined ? {} : { "x-request-id": value } });
    assert.equal(r.headers.get("openai-version"), "2020-10-01");
    assert.match(r.headers.get("openai-processing-ms") ?? "", /^\d+$/);
    return r.headers.get("x-request-id");
  };
  assert.equal(await id("01ARZ3NDEKTSV4RRFFQ69G5FAV"), "01ARZ3NDEKTSV4RRFFQ69G5FAV");
  assert.match((await id()) ?? "", /^req_[0-9a-f]{32}$/);
  assert.match((await id("a b<script>")) ?? "", /^req_/);
  assert.match((await id("x".repeat(500))) ?? "", /^req_/);
});

test("API keys guard /v1, however the path is written, and nothing else", async () => {
  const k = await serve({ apiKeys: ["key-one", "key-two", ""] });
  try {
    const get = (path: string, authorization?: string) => fetch(k.url + path, { headers: authorization === undefined ? {} : { authorization } });
    for (const path of ["/v1/models", "/%76%31/models", "/v1/nothing", "/v1/embeddings"]) await error(await get(path), 401, "invalid_api_key", "authentication_error");
    for (const bad of ["Bearer wrong", "Bearer ", "key-one", "Basic key-one", "Bearer key-one key-two"]) assert.equal((await get("/v1/models", bad)).status, 401, bad);
    assert.equal((await get("/v1/models", "Bearer key-one")).status, 200);
    assert.equal((await get("/v1/models", "bearer key-two")).status, 200);
    for (const path of ["/health", "/ping", "/version", "/metrics"]) assert.equal((await get(path)).status, 200, path);
    const e = await (await get("/v1/models", "Bearer sk-mine")).json();
    assert.doesNotMatch(JSON.stringify(e), /sk-mine/);
    assert.equal((await k.post("/v1/chat/completions", "{")).status, 401);
  } finally {
    await k.close();
  }
});

test("the bodies held at once are bounded: 429 with Retry-After, and room again after an answer", async () => {
  const b = await serve({ maxBufferBytes: 4000 });
  try {
    const ask = (size: number) => b.post("/v1/chat/completions", { ...chat, user: "x".repeat(size) });
    // no declared length: chunked
    const chunked = (size: number) =>
      fetch(`${b.url}/v1/chat/completions`, {
        method: "POST", headers: { "content-type": "application/json" }, duplex: "half",
        body: new Blob([JSON.stringify({ ...chat, user: "x".repeat(size) })]).stream(),
      } as RequestInit);
    let finish = () => {};
    b.engine.script = async () => {
      await new Promise<void>((resolve) => (finish = resolve));
      return [answer({ text: "ok" })];
    };
    for (const send of [ask, chunked]) {
      b.engine.seen = [];
      const first = send(2000);
      while (b.engine.seen.length === 0) await new Promise((resolve) => setTimeout(resolve, 2));
      for (const again of [ask, chunked]) {
        const r = await again(2000);
        assert.equal(r.headers.get("retry-after"), "5");
        await error(r, 429, "rate_limit_exceeded", "rate_limit_error");
      }
      assert.equal((await fetch(`${b.url}/v1/models`)).status, 200);
      finish();
      assert.equal((await first).status, 200);
    }
    b.engine.script = says("ok");
    for (const send of [ask, chunked]) {
      for (let i = 0; i < 3; i++) assert.equal((await send(2000)).status, 200);
      await error(await send(4000), 413, "request_too_large");
    }
  } finally {
    await b.close();
  }
});

test("a body counts by what it takes once parsed, not by its length", async () => {
  const b = await serve({ maxBufferBytes: 1_000_000 });
  try {
    const ask = (x: unknown) => b.post("/v1/chat/completions", { ...chat, x });
    await error(await ask(Array(20_000).fill({})), 413, "request_too_large", "invalid_request_error");
    await error(await ask(Object.fromEntries(Array.from({ length: 20_000 }, (_, i) => [`k${i}`, 1]))), 413, "request_too_large", "invalid_request_error");
    assert.equal((await ask("x".repeat(60_000))).status, 200);
    assert.equal((await ask(Array(1000).fill({}))).status, 200, "the room is free again");
  } finally {
    await b.close();
  }
});

test("an upload that is given up frees its room", async () => {
  const b = await serve({ maxBufferBytes: 3000 });
  try {
    const socket = connect(Number(new URL(b.url).port), "127.0.0.1");
    socket.write("POST /v1/chat/completions HTTP/1.1\r\nhost: x\r\ncontent-type: application/json\r\ncontent-length: 2900\r\n\r\n{");
    const status = async () => (await b.post("/v1/chat/completions", { ...chat, user: "x".repeat(500) })).status;
    while ((await status()) !== 429) await new Promise((resolve) => setTimeout(resolve, 2));
    socket.destroy();
    while ((await status()) !== 200) await new Promise((resolve) => setTimeout(resolve, 2));
  } finally {
    await b.close();
  }
});

test("a request that does not arrive in time gets a 408", async () => {
  assert.equal(HTTP_OPTIONS.requestTimeout, 120000);
  const app = Fastify({ ...HTTP_OPTIONS, requestTimeout: 100, http: { connectionsCheckingInterval: 20, headersTimeout: 100 } });
  registerHttp(app);
  app.post("/v1/x", async () => "ok");
  try {
    const url = await app.listen({ port: 0, host: "127.0.0.1" });
    const text = await raw(url, "POST /v1/x HTTP/1.1\r\nhost: x\r\ncontent-type: application/json\r\ncontent-length: 100\r\n\r\n{");
    assert.match(text, /^HTTP\/1\.1 408 Request Timeout/);
  } finally {
    await app.close();
  }
});

test("a chunked body over the route's limit is refused and the server lives on", async () => {
  const app = Fastify(HTTP_OPTIONS);
  registerHttp(app);
  app.post("/v1/small", { bodyLimit: 1e6 }, async () => "ok");
  try {
    const url = await app.listen({ port: 0, host: "127.0.0.1" });
    const send = (size: number) =>
      fetch(`${url}/v1/small`, { method: "POST", headers: { "content-type": "application/json" }, duplex: "half", body: new Blob([JSON.stringify("x".repeat(size))]).stream() } as RequestInit);
    // the refusal may cut the upload before its answer is read
    for (let i = 0; i < 3; i++) assert.equal(await send(5e6).then((r) => r.status, () => 413), 413);
    assert.equal((await send(1000)).status, 200);
  } finally {
    await app.close();
  }
});
