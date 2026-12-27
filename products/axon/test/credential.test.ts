// The one owner of the credential: one refresh timer, check-and-set write-back
// to OpenBao before the new token is used, the states, the 503 answer, and several
// owned logins side by side.
import { test } from "node:test";
import assert from "node:assert/strict";
import { loadConfig } from "../src/config.js";
import { Credential, DOCUMENT_KEY, PERSIST_RETRY_MS, KEY_MEMBER, LOOK_MS, MESSAGES_URL, RECHECK_MS, RETRY_LAST_MS, RETRY_MS, TOKEN_URL } from "../src/credential.js";
import { HttpError } from "../src/core.js";
import { OwnedLogin } from "../src/pool.js";

const SECRETS = ["acc-old-7f3a", "ref-old-91c2", "acc-new-55d0", "ref-new-0b8e", "sa-jwt-c4e1", "bao-tok-3a9f", "key-one-44b7", "key-two-e02d"];
const [ACCESS, REFRESH, NEW_ACCESS, NEW_REFRESH, JWT, BAO, KEY, KEY2] = SECRETS;
const T0 = Date.parse("2026-12-01T09:00:00Z");
const HOUR = 3600000;
const [CFG, SECOND] = loadConfig({ AXON_CREDENTIAL_LOGINS: "e1,e2" }).credentials;
const logs: string[] = [];
const doc = (expiresAt: number) => JSON.stringify({ [DOCUMENT_KEY]: { accessToken: ACCESS, refreshToken: REFRESH, expiresAt, scopes: ["user:inference"] } });

interface Call { url: string; method: string; headers: Record<string, string>; body: string }
type Answer = { status: number; body: unknown } | Promise<{ status: number; body: unknown }>;

/** A clock, the timers on it, and a fetch that answers the provider and OpenBao as scripted. */
function rig(first: string | undefined, script: { token?: Answer[]; write?: Answer[]; models?: string[] } = {}, cfg = CFG) {
  const clock = { t: T0 };
  const place = { text: first };
  /** What OpenBao holds, when it lets the document be read; and what the provider says to a key and a model. */
  const bao: { version: number; text?: string; versions?: Record<string, unknown>; down?: boolean } = { version: 3, text: first ?? "" };
  const provider: { says: (key: string, model: string) => Answer } = { says: () => ({ status: 200, body: {} }) };
  const timers: { fn: () => void; at: number }[] = [];
  const calls: Call[] = [];
  const answer = (a: Answer | undefined) => Promise.resolve(a ?? { status: 500, body: {} }).then(({ status, body }) => new Response(JSON.stringify(body), { status }));
  const fetch = (async (url: string, init: RequestInit = {}) => {
    calls.push({ url, method: init.method ?? "GET", headers: (init.headers ?? {}) as Record<string, string>, body: String(init.body ?? "") });
    if (url === TOKEN_URL) return answer(script.token?.shift());
    if (bao.down && !url.startsWith("https://console.") && url !== MESSAGES_URL) return answer({ status: 503, body: {} });
    if (url.endsWith("/v1/auth/kubernetes/login")) return answer({ status: 200, body: { auth: { client_token: BAO } } });
    if (url.includes("/metadata/")) return answer({ status: 200, body: { data: { current_version: bao.version, versions: bao.versions } } });
    if (url === MESSAGES_URL) return answer(provider.says((init.headers as Record<string, string>)["x-api-key"], JSON.parse(String(init.body)).model));
    if (init.method === undefined) return answer(bao.text === undefined ? undefined : { status: 200, body: { data: { data: { document: bao.text }, metadata: { version: bao.version } } } });
    return answer(script.write?.shift());
  }) as typeof globalThis.fetch;
  const credential = new Credential({
    ...cfg,
    models: script.models ?? [],
    fetch,
    now: () => clock.t,
    readFile: (path) => (path === cfg.file ? place.text : JWT),
    timers: { set: (fn, ms) => timers.push({ fn, at: clock.t + ms }) && timers[timers.length - 1], clear: (h) => void (timers.includes(h as never) && timers.splice(timers.indexOf(h as never), 1)) },
    log: (line) => logs.push(line),
  });
  /** Moves the clock to the first timer and runs it. */
  const fire = async () => {
    const next = timers.shift();
    assert.ok(next, "a timer is armed");
    clock.t = Math.max(clock.t, next.at);
    next.fn();
    await settle();
  };
  const of = (pred: (c: Call) => boolean) => calls.filter(pred);
  return { clock, place, bao, provider, timers, calls, credential, fire, asked: () => of((c) => c.url === MESSAGES_URL), tokenCalls: () => of((c) => c.url === TOKEN_URL), reads: () => of((c) => c.method === "GET" && c.url.endsWith(cfg.kvPath)), writes: () => of((c) => c.method === "POST" && c.url.endsWith(cfg.kvPath)) };
}

async function settle(): Promise<void> {
  for (let i = 0; i < 20; i++) await new Promise((resolve) => setImmediate(resolve));
}

function held<T>(value: T) {
  let release = () => {};
  const promise = new Promise<T>((resolve) => (release = () => resolve(value)));
  return { promise, release };
}

const tokenOk = { status: 200, body: { access_token: NEW_ACCESS, refresh_token: NEW_REFRESH, expires_in: 8 * 3600 } };
const writeOk = (version: number) => ({ status: 200, body: { data: { version } } });
const invalid = { status: 503, code: "simulation_credential_invalid" };

test("refresh happens once at the margin, with the same token endpoint, and the next one is armed for the new expiry", async () => {
  const r = rig(doc(T0 + HOUR), { token: [tokenOk], write: [writeOk(4)] });
  r.credential.load();
  await r.credential.start();
  assert.deepEqual(r.timers.map((t) => t.at - T0), [HOUR - CFG.refreshMarginMs]);
  await r.fire();
  assert.equal(r.tokenCalls().length, 1);
  const body = JSON.parse(r.tokenCalls()[0].body);
  assert.deepEqual([body.grant_type, body.refresh_token, typeof body.client_id], ["refresh_token", REFRESH, "string"]);
  assert.deepEqual(r.timers.map((t) => t.at), [r.clock.t + 8 * HOUR - CFG.refreshMarginMs]);
  assert.equal(r.credential.accessToken(), NEW_ACCESS);
});

test("a second timer never runs while one refresh is in flight", async () => {
  const token = held(tokenOk);
  const r = rig(doc(T0 + HOUR), { token: [token.promise], write: [writeOk(4)] });
  r.credential.load();
  await r.credential.start();
  await r.fire();
  assert.equal(r.timers.length, 0);
  await r.credential.start();
  assert.deepEqual([r.timers.length, r.calls.filter((c) => c.url.includes("/metadata/")).length], [0, 1]);
  token.release();
  await settle();
  assert.equal(r.tokenCalls().length, 1);
  assert.equal(r.timers.length, 1);
});

test("write-back with check-and-set happens before accessToken() returns the new value", async () => {
  const write = held(writeOk(4));
  const r = rig(doc(T0 + HOUR), { token: [tokenOk, tokenOk], write: [write.promise, writeOk(5)] });
  r.credential.load();
  await r.credential.start();
  await r.fire();
  assert.equal(r.writes().length, 1);
  assert.equal(r.credential.accessToken(), ACCESS);
  write.release();
  await settle();
  assert.equal(r.credential.accessToken(), NEW_ACCESS);
  const w = r.writes()[0];
  assert.equal(w.url, `${CFG.openbaoAddr}/v1/${CFG.kvPath}`);
  assert.equal(w.headers["x-vault-token"], BAO);
  const sent = JSON.parse(w.body);
  assert.equal(sent.options.cas, 3);
  assert.deepEqual(JSON.parse(sent.data.document)[DOCUMENT_KEY], { accessToken: NEW_ACCESS, refreshToken: NEW_REFRESH, expiresAt: r.clock.t + 8 * HOUR, scopes: ["user:inference"] });
  const login = JSON.parse(r.calls.find((c) => c.url.endsWith("/login"))!.body);
  assert.deepEqual(login, { role: CFG.role, jwt: JWT });
  await r.fire();
  assert.equal(JSON.parse(r.writes()[1].body).options.cas, 4);
  assert.equal(r.calls.filter((c) => c.url.includes("/metadata/")).length, 1);
  assert.equal(r.credential.state().state, "valid");
});

test("a check-and-set failure sets conflict and stops refreshing", async () => {
  const cas = { status: 400, body: { errors: ["check-and-set parameter did not match the current version"] } };
  const r = rig(doc(T0 + HOUR), { token: [tokenOk], write: [cas] });
  r.credential.load();
  await r.credential.start();
  await r.fire();
  assert.equal(r.credential.state().state, "conflict");
  assert.throws(() => r.credential.accessToken(), invalid);
  // the other writer's sign-in is not taken over, however often its place is looked at
  Object.assign(r.bao, { version: 9, text: doc(T0 + 100 * HOUR) });
  for (let i = 0; i < 3; i++) await r.fire();
  assert.deepEqual([r.credential.state().state, r.tokenCalls().length, r.writes().length, r.timers.length], ["conflict", 1, 1, 1]);
});

test("a provider 400 sets rejected, writes nothing and stops refreshing; a key that is stored then takes its place", async () => {
  const r = rig(doc(T0 + HOUR), { token: [{ status: 400, body: { error: "invalid_grant" } }] });
  r.credential.load();
  await r.credential.start();
  await r.fire();
  assert.equal(r.credential.state().state, "rejected");
  assert.throws(() => r.credential.accessToken(), invalid);
  await r.fire();
  assert.deepEqual([r.writes().length, r.tokenCalls().length, r.credential.state().state], [0, 1, "rejected"]);
  Object.assign(r.bao, { version: 4, text: keyDoc(KEY) });
  await r.fire();
  assert.deepEqual([r.credential.accessToken(), r.credential.state(), r.timers.length], [KEY, { state: "valid" }, 1]);
});

test("a failed refresh is retried after 60, 120, 240 s and then every 600 s; past expiry the state is expired", async () => {
  const r = rig(doc(T0 + 5 * 60000), { token: [{ status: 502, body: {} }, { status: 502, body: {} }, { status: 502, body: {} }, { status: 502, body: {} }, tokenOk], write: [writeOk(4)] });
  r.credential.load();
  await r.credential.start();
  await r.fire();
  const delays: number[] = [];
  const states: string[] = [];
  for (let i = 0; i < 4; i++) {
    delays.push(r.timers[0].at - r.clock.t);
    states.push(r.credential.state().state);
    if (i < 3) await r.fire();
  }
  assert.deepEqual(delays, [...RETRY_MS, RETRY_LAST_MS]);
  assert.deepEqual(states, ["valid", "valid", "valid", "expired"]);
  assert.throws(() => r.credential.accessToken(), invalid);
  await r.fire();
  assert.equal(r.tokenCalls().length, 5);
  assert.equal(r.credential.accessToken(), NEW_ACCESS);
});

test("a failed write-back keeps the new token in use and is retried every 30 s without a new refresh", async () => {
  const r = rig(doc(T0 + HOUR), { token: [tokenOk], write: [{ status: 500, body: {} }, writeOk(4)] });
  r.credential.load();
  await r.credential.start();
  await r.fire();
  assert.equal(r.credential.accessToken(), NEW_ACCESS);
  assert.equal(r.credential.state().lastPersistError, "write failed: HTTP 500");
  assert.deepEqual(r.timers.map((t) => t.at - r.clock.t), [PERSIST_RETRY_MS]);
  await r.fire();
  assert.deepEqual([r.tokenCalls().length, JSON.parse(r.writes()[1].body).options.cas], [1, 3]);
  assert.deepEqual([r.credential.state().lastPersistError, r.credential.state().lastPersistAt], ["", new Date(r.clock.t).toISOString()]);
});

test("an absent file sets absent and every use answers 503 simulation_credential_invalid", async () => {
  for (const file of [undefined, "", "null", '{"other":1}', `{"${DOCUMENT_KEY}":{"accessToken":"${ACCESS}"`, `{"${DOCUMENT_KEY}":{"accessToken":"${ACCESS}","refreshToken":"","expiresAt":1}}`]) {
    const r = rig(file);
    r.credential.load();
    await r.credential.start();
    assert.deepEqual(r.credential.state(), { state: "absent" });
    assert.deepEqual([r.writes().length, r.tokenCalls().length, r.timers.map((t) => t.at - T0)], [0, 0, [LOOK_MS]]);
    assert.throws(() => r.credential.accessToken(), (err) => err instanceof HttpError && err.status === 503 && err.code === "simulation_credential_invalid");
    assert.equal(new OwnedLogin("e1", r.credential).token(), undefined);
  }
});

test("a document that is stored later is found without a restart, a sign-in and a key alike, and no other text is told of twice", async () => {
  const r = rig("");
  delete r.bao.text;
  r.credential.load();
  await r.credential.start();
  await r.fire();
  const said = logs.length;
  assert.match(logs.at(-1)!, /document read failed: HTTP 500: a new document is found once the mount shows it/);
  await r.fire();
  assert.deepEqual([logs.length, r.credential.state().state, r.credential.stored, r.timers.length], [said, "absent", false, 1]);
  r.place.text = "half a docum";
  await r.fire();
  assert.deepEqual([logs.length, r.credential.state().state, r.credential.stored, r.timers.length], [said + 1, "absent", true, 1]);
  r.place.text = doc(r.clock.t + HOUR);
  const at = r.clock.t + LOOK_MS;
  await r.fire();
  assert.equal(r.credential.accessToken(), ACCESS);
  assert.deepEqual(r.timers.map((t) => t.at), [at + LOOK_MS]);
  // from here on as with a document of the start: its version is read, and one refresh is armed
  r.bao.text = r.place.text;
  await r.fire();
  assert.deepEqual(r.timers.map((t) => t.at), [at - LOOK_MS + HOUR - CFG.refreshMarginMs]);

  const k = rig(undefined);
  delete k.bao.text;
  k.credential.load();
  await k.credential.start();
  k.place.text = JSON.stringify({ [KEY_MEMBER]: { key: KEY } });
  await k.fire();
  assert.deepEqual([k.credential.accessToken(), k.timers.length], [KEY, 1]);

  const s = rig("");
  s.credential.load();
  await s.credential.start();
  s.credential.stop();
  assert.equal(s.timers.length, 0);
});

const keyDoc = (key: string) => JSON.stringify({ [KEY_MEMBER]: { key } });
const MODELS = ["model-a", "model-b"];

test("a key that is stored in OpenBao is found there and shown to the provider before the mount has it, and the older mount never comes back", async () => {
  const r = rig("", { models: MODELS });
  r.credential.load();
  await r.credential.start();
  await r.fire();
  assert.deepEqual([r.credential.state(), r.credential.stored, r.asked().length], [{ state: "absent" }, false, 0]);
  Object.assign(r.bao, { version: 4, text: keyDoc(KEY) });
  await r.fire();
  assert.equal(r.credential.accessToken(), KEY);
  assert.deepEqual(r.credential.state(), { state: "valid", lastRefreshAt: new Date(r.clock.t).toISOString() });
  assert.deepEqual(r.asked().map((c) => [c.headers["x-api-key"], JSON.parse(c.body).model, JSON.parse(c.body).max_tokens]), MODELS.map((m) => [KEY, m, 1]));
  const read = r.calls.find((c) => c.url.endsWith(CFG.kvPath))!;
  assert.deepEqual([read.method, read.headers["x-vault-token"]], ["GET", BAO]);

  // nothing new: the version alone is read; OpenBao that fails: the key stays, though the mount is still empty
  const reads = r.reads().length;
  await r.fire();
  delete r.bao.text;
  r.bao.version = 5;
  await r.fire();
  assert.deepEqual([r.credential.accessToken(), r.reads().length, r.asked().length], [KEY, reads + 1, 2]);
  assert.match(logs.at(-1)!, /document read failed: HTTP 500: the document in use stays/);

  // another key takes its place, and an empty document ends it
  Object.assign(r.bao, { version: 6, text: keyDoc(KEY2) });
  await r.fire();
  assert.deepEqual([r.credential.accessToken(), r.asked().length], [KEY2, 4]);
  Object.assign(r.bao, { version: 7, text: "" });
  await r.fire();
  assert.deepEqual([r.credential.state(), r.credential.stored], [{ state: "absent" }, false]);
  assert.equal(r.timers.length, 1);
});

test("a key that the provider refuses gets no run, is shown again later, and a new one replaces it without a restart", async () => {
  const noCredit = { status: 400, body: { type: "error", error: { type: "invalid_request_error", message: "Your credit balance is too low to access the API." } } };
  for (const no of [{ status: 401, body: { type: "error", error: { type: "authentication_error", message: "invalid x-api-key" } } }, noCredit, { status: 403, body: {} }]) {
    const r = rig(keyDoc(KEY), { models: MODELS });
    r.provider.says = (key) => (key === KEY ? no : { status: 200, body: {} });
    r.credential.load();
    await r.credential.start();
    assert.deepEqual(r.credential.state(), { state: "rejected", lastRefreshAt: new Date(T0).toISOString() });
    assert.throws(() => r.credential.accessToken(), invalid);
    assert.deepEqual([r.credential.stored, new OwnedLogin("e1", r.credential).token()], [true, undefined]);
    // not at each look, but each RECHECK_MS
    while (r.clock.t < T0 + RECHECK_MS - LOOK_MS) await r.fire();
    assert.equal(r.asked().length, 2);
    await r.fire();
    assert.equal(r.asked().length, 4);
    Object.assign(r.bao, { version: 4, text: keyDoc(KEY2) });
    await r.fire();
    assert.deepEqual([r.credential.accessToken(), r.credential.state().state], [KEY2, "valid"]);
  }
});

test("a provider that is busy, or that has not one of the models, refuses no key", async () => {
  const busy = rig(keyDoc(KEY), { models: MODELS });
  busy.provider.says = () => ({ status: 529, body: { error: { type: "overloaded_error" } } });
  busy.credential.load();
  await busy.credential.start();
  assert.deepEqual([busy.credential.accessToken(), busy.credential.state()], [KEY, { state: "valid" }]);
  busy.provider.says = () => ({ status: 200, body: {} });
  while (busy.clock.t < T0 + RECHECK_MS) await busy.fire();
  assert.deepEqual([busy.asked().length, busy.credential.state().lastRefreshAt], [4, new Date(busy.clock.t).toISOString()]);

  const one = rig(keyDoc(KEY), { models: MODELS });
  one.provider.says = (_, model) => ({ status: model === "model-b" ? 403 : 200, body: {} });
  one.credential.load();
  await one.credential.start();
  assert.deepEqual([one.credential.accessToken(), one.credential.state()], [KEY, { state: "valid" }], "it is not said that each model answered");
});

test("a container that starts again uses what OpenBao holds, not its older mount", async () => {
  const start = async (mount: string, version: number, store: string) => {
    const r = rig(mount, { token: [tokenOk], write: [writeOk(version + 1)] });
    Object.assign(r.bao, { version, text: store });
    r.credential.load();
    await r.credential.start();
    return r;
  };
  assert.equal((await start("", 4, keyDoc(KEY))).credential.accessToken(), KEY);
  assert.equal((await start(keyDoc(KEY), 5, keyDoc(KEY2))).credential.accessToken(), KEY2);
  const gone = await start(keyDoc(KEY), 6, "");
  assert.deepEqual([gone.credential.state(), gone.credential.stored], [{ state: "absent" }, false]);
  // a sign-in that was refreshed since the mount was made: the spent refresh token is never sent
  const newer = JSON.stringify({ [DOCUMENT_KEY]: { accessToken: NEW_ACCESS, refreshToken: NEW_REFRESH, expiresAt: T0 + 2 * HOUR } });
  const s = await start(doc(T0 + HOUR), 7, newer);
  assert.equal(s.credential.accessToken(), NEW_ACCESS);
  await s.fire();
  assert.deepEqual([JSON.parse(s.tokenCalls()[0].body).refresh_token, JSON.parse(s.writes()[0].body).options.cas], [NEW_REFRESH, 7]);
});

test("a sign-in of the mount is used, but not refreshed, until OpenBao has answered: its refresh token may be spent", async () => {
  const r = rig(doc(T0 + HOUR), { token: [tokenOk], write: [writeOk(6)] });
  r.bao.down = true;
  r.credential.load();
  await r.credential.start();
  assert.equal(r.credential.accessToken(), ACCESS);
  assert.match(logs.at(-1)!, /login failed: HTTP 503: the sign-in is not refreshed before it answers/);
  while (r.clock.t < T0 + HOUR) await r.fire();
  assert.deepEqual([r.credential.state().state, r.tokenCalls().length, r.timers.length], ["expired", 0, 1]);
  const newer = JSON.stringify({ [DOCUMENT_KEY]: { accessToken: "acc-5", refreshToken: NEW_REFRESH, expiresAt: r.clock.t + 1000 } });
  Object.assign(r.bao, { down: false, version: 5, text: newer });
  await r.fire();
  await r.fire();
  assert.deepEqual([r.credential.accessToken(), JSON.parse(r.tokenCalls()[0].body).refresh_token, JSON.parse(r.writes()[0].body).options.cas], [NEW_ACCESS, NEW_REFRESH, 5]);
});

test("a key that is deleted in OpenBao is out of use at the next look, and back when the deletion is taken back", async () => {
  const r = rig(keyDoc(KEY), { models: MODELS });
  const [past, ahead] = [new Date(T0).toISOString(), new Date(T0 + HOUR).toISOString()];
  r.credential.load();
  await r.credential.start();
  const looks: unknown[] = [];
  for (const v of [{ deletion_time: "", destroyed: false }, { deletion_time: past, destroyed: false }, { deletion_time: "", destroyed: false }, { deletion_time: ahead, destroyed: false }, { deletion_time: "", destroyed: true }]) {
    r.bao.versions = { 3: v };
    await r.fire();
    looks.push([r.credential.state().state, r.credential.stored, r.timers.length]);
  }
  const [used, out] = [["valid", true, 1], ["absent", false, 1]];
  assert.deepEqual(looks, [used, out, used, used, out]);
  // one that ends by itself
  r.bao.versions = { 3: { deletion_time: ahead } };
  await r.fire();
  assert.equal(r.credential.accessToken(), KEY);
  while (r.clock.t < T0 + HOUR) await r.fire();
  assert.equal(r.credential.state().state, "absent");
});

test("an answer about a key is as old as the question, so it is never taken for one about a key stored meanwhile", async () => {
  const r = rig(keyDoc(KEY), { models: ["model-a"] });
  const open = held({ status: 401, body: {} });
  r.provider.says = (key) => (key === KEY ? open.promise : { status: 200, body: {} });
  r.credential.load();
  const started = r.credential.start();
  await settle();
  r.clock.t += 5000;
  Object.assign(r.bao, { version: 4, text: keyDoc(KEY2) });
  open.release();
  await started;
  assert.deepEqual(r.credential.state(), { state: "rejected", lastRefreshAt: new Date(T0).toISOString() });
  await r.fire();
  assert.deepEqual(r.credential.state(), { state: "valid", lastRefreshAt: new Date(r.clock.t).toISOString() });
});

test("a key that is stored once more, or that a run has put in doubt, is shown to the provider again", async () => {
  const r = rig(keyDoc(KEY), { models: MODELS });
  r.credential.load();
  await r.credential.start();
  await r.fire();
  assert.deepEqual([r.asked().length, r.credential.acceptedAt()], [2, T0]);
  r.bao.version = 4;
  await r.fire();
  assert.deepEqual([r.asked().length, r.credential.acceptedAt()], [4, r.clock.t]);

  r.credential.doubt(KEY2);
  await r.fire();
  assert.equal(r.asked().length, 4, "another key's failure is not its own");
  r.provider.says = () => ({ status: 400, body: { error: { type: "invalid_request_error", message: "You have reached your specified API usage limits." } } });
  r.credential.doubt(KEY);
  await r.fire();
  assert.deepEqual([r.asked().length, r.credential.state().state, r.credential.acceptedAt()], [6, "rejected", undefined]);
  // a provider that is busy takes nothing back
  r.provider.says = () => ({ status: 529, body: {} });
  while (r.asked().length === 6) await r.fire();
  assert.equal(r.credential.state().state, "rejected");
});

test("a login of the pool gives the access token in use now, and its state", async () => {
  const r = rig(doc(T0 + HOUR), { token: [tokenOk], write: [writeOk(4)] });
  r.credential.load();
  await r.credential.start();
  const login = new OwnedLogin("e1", r.credential);
  assert.equal(login.token(), ACCESS);
  await r.fire();
  assert.equal(login.token(), NEW_ACCESS);
  const at = new Date(r.clock.t).toISOString();
  assert.deepEqual(login.state(), { state: "valid", expiresAt: new Date(r.clock.t + 8 * HOUR).toISOString(), lastRefreshAt: at, lastPersistAt: at, lastPersistError: "" });
});

test("two owned logins are refreshed apart, each written back to its own path, and one that is refused leaves the other alone", async () => {
  const first = rig(doc(T0 + HOUR), { token: [{ status: 400, body: { error: "invalid_grant" } }] });
  const second = rig(doc(T0 + HOUR), { token: [tokenOk], write: [writeOk(4)] }, SECOND);
  for (const r of [first, second]) {
    r.credential.load();
    await r.credential.start();
    await r.fire();
  }
  assert.deepEqual([first.credential.state().state, first.writes().length], ["rejected", 0]);
  assert.equal(second.credential.accessToken(), NEW_ACCESS);
  assert.deepEqual(second.writes().map((c) => c.url), [`${CFG.openbaoAddr}/v1/mounted/data/axon/sa/axon/model-credential/e2`]);
  assert.ok(!second.calls.some((c) => c.url.endsWith("/e1")));
});

test("a document with a key is valid as it stands: nothing refreshed, nothing written back, and its place is looked at for another", async () => {
  const aws = { platform: "aws", region: "eu-west-1", workspaceId: "wrkspc_01Ab" };
  for (const [more, place] of [[{}, { platform: "anthropic" }], [{ platform: "anthropic", region: "x" }, { platform: "anthropic" }], [aws, aws]] as const) {
    const r = rig(JSON.stringify({ [KEY_MEMBER]: { key: `${KEY}\n`, ...more } }));
    r.credential.load();
    await r.credential.start();
    const login = new OwnedLogin("e1", r.credential);
    assert.deepEqual([login.token(), login.key, login.state()], [KEY, place, { state: "valid" }]);
    assert.deepEqual([r.timers.map((t) => t.at - T0), r.tokenCalls().length, r.writes().length], [[LOOK_MS], 0, 0]);
  }
  const signIn = rig(doc(T0 + HOUR));
  signIn.credential.load();
  assert.equal(new OwnedLogin("e1", signIn.credential).key, undefined);
});

test("a key that cannot be used leaves the login absent, and the log says what is wrong", () => {
  const good = { key: KEY, platform: "aws", region: "eu-west-1", workspaceId: "wrkspc_01Ab" };
  for (const [more, wrong] of [
    [{ key: "" }, "key"], [{ key: undefined }, "key"], [{ key: `${KEY}\nx: y` }, "key"], [{ platform: "elsewhere" }, "platform"],
    [{ region: undefined }, "region"], [{ region: "evil.example/eu-west-1" }, "region"], [{ region: "eu-west-1.evil.example" }, "region"], [{ workspaceId: undefined }, "workspaceId"], [{ workspaceId: "a b" }, "workspaceId"],
  ] as [object, string][]) {
    const r = rig(JSON.stringify({ [KEY_MEMBER]: { ...good, ...more } }));
    r.credential.load();
    assert.deepEqual([r.credential.state(), r.credential.key], [{ state: "absent" }, undefined], JSON.stringify(more));
    assert.throws(() => r.credential.accessToken(), invalid);
    assert.match(logs.at(-1)!, new RegExp(`cannot be used \\(${wrong} `));
  }
  for (const whole of [KEY, null, 7]) {
    const r = rig(JSON.stringify({ [KEY_MEMBER]: whole }));
    r.credential.load();
    assert.deepEqual(r.credential.state(), { state: "absent" });
    assert.match(logs.at(-1)!, /it is no object with a member key/);
  }
});

test("no log line of these tests contains a token", () => {
  assert.ok(logs.length > 10);
  for (const line of logs) for (const secret of SECRETS) assert.ok(!line.includes(secret), `a log line holds ${secret.slice(0, 7)}`);
});
