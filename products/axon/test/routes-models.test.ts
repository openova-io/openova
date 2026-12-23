import assert from "node:assert/strict";
import { after, before, test } from "node:test";
import { serve, type Server } from "./fake-engine.js";

let s: Server;
before(async () => void (s = await serve()));
after(() => s.close());
const get = (path: string) => fetch(s.url + path);

test("the list and one model, with vLLM's fields and without the real name", async () => {
  const list = await (await get("/v1/models")).json();
  assert.equal(list.object, "list");
  assert.deepEqual(list.data[0], { id: "sim-default", object: "model", created: 1700000000, owned_by: "openova", root: "sim-default", parent: null, max_model_len: 200000 });
  assert.doesNotMatch(JSON.stringify(list), /claude/);
  assert.deepEqual(await (await get("/v1/models/sim-default")).json(), list.data[0]);
  assert.equal((await (await get("/v1/models/org/fast")).json()).id, "org/fast");
  assert.equal((await (await get("/v1/models/org%2Ffast")).json()).id, "org/fast");
  for (const name of ["nope", "__proto__", "constructor", ""]) {
    const r = await get(`/v1/models/${name}`);
    assert.equal(r.status, 404);
    assert.equal((await r.json()).error.code, "model_not_found");
  }
});

test("a model cannot be deleted", async () => {
  for (const [name, status, code] of [["sim-default", 403, "permission_denied"], ["org/fast", 403, "permission_denied"], ["nope", 404, "model_not_found"]] as const) {
    const r = await fetch(`${s.url}/v1/models/${name}`, { method: "DELETE" });
    assert.deepEqual([r.status, (await r.json()).error.code], [status, code]);
  }
});

test("the probes of vLLM", async () => {
  for (const path of ["/health", "/ping"]) {
    const r = await get(path);
    assert.equal(r.status, 200);
    assert.equal(await r.text(), "");
  }
  assert.match((await (await get("/version")).json()).version, /^\d+\.\d+\.\d+/);
});

test("endpoints not served say so, whatever the body", async () => {
  for (const path of ["/v1/embeddings", "/v1/audio/transcriptions", "/v1/images/generations", "/v1/moderations", "/tokenize", "/detokenize", "/v1/rerank", "/v1/score", "/pooling", "/v1/batches", "/v1/vector_stores", "/v1/fine_tuning/jobs"]) {
    const form = new FormData();
    form.set("a", "b");
    for (const body of [form, "{"]) {
      const r = await fetch(s.url + path, { method: "POST", body });
      assert.equal(r.status, 404, path);
      const { error } = await r.json();
      assert.equal(error.code, "unsupported_endpoint");
      assert.match(error.message, /is not supported/);
    }
  }
});
