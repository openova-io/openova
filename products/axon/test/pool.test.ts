// The pool: followed logins read from an account store (never refreshed here), the meters,
// the three strategies, the caps, rate-limited and rejected logins, and the retry of a new run.
import { test } from "node:test";
import assert from "node:assert/strict";
import Fastify from "fastify";
import { loadConfig } from "../src/config.js";
import { DOCUMENT_KEY } from "../src/credential.js";
import { servers } from "../src/index.js";
import { followedLogins, FollowedLogin, Pool, USAGE_URL, type FileSystem, type Login } from "../src/pool.js";
import { chatCompletionsRoute } from "../src/routes/chat-completions.js";
import { Turns } from "../src/turns.js";
import { FakeUpstream } from "./fake-upstream.js";

const T0 = Date.parse("2026-12-21T10:00:00Z");
const HOUR = 3600000;
const doc = (accessToken: string, expiresAt: number, accountUuid?: string) =>
  JSON.stringify({ [DOCUMENT_KEY]: { accessToken, refreshToken: `r-${accessToken}`, expiresAt, ...(accountUuid ? { accountUuid } : {}) } });

/** An in-memory account store: path -> text. */
function store(files: Record<string, string>): FileSystem & { files: Record<string, string> } {
  const versions = new Map<string, number>();
  return {
    files,
    read: (p) => files[p],
    version: (p) => (p in files ? `${files[p].length}:${versions.get(p) ?? 0}:${files[p]}` : undefined),
    folders: (dir) => [...new Set(Object.keys(files).filter((p) => p.startsWith(dir + "/")).map((p) => p.slice(dir.length + 1).split("/")[0]).filter((n) => !n.includes(".")))].sort(),
  };
}

/** A login with a fixed token. */
const fixed = (name: string, token: string | null = `tok-${name}`): Login => ({
  name,
  token: () => token ?? undefined,
  state: () => ({ state: token ? "valid" : "expired" }),
  account: () => undefined,
});

/** Meters by token: percentages of the five-hour and the seven-day window. */
function meters(by: Record<string, { five?: number | null; week?: number; status?: number }>) {
  const calls: { url: string; auth: string }[] = [];
  const fetch = (async (url: string, init: RequestInit = {}) => {
    const auth = ((init.headers ?? {}) as Record<string, string>).authorization ?? "";
    calls.push({ url, auth });
    const m = by[auth.replace("Bearer ", "")];
    if (!m) return new Response("{}", { status: 401 });
    if (m.status) return new Response("{}", { status: m.status });
    const win = (u: number | null | undefined, h: number) => (u === null || u === undefined ? null : { utilization: u, resets_at: new Date(T0 + h * HOUR).toISOString() });
    return new Response(JSON.stringify({ five_hour: win(m.five, 2), seven_day: win(m.week ?? 0, 48) }), { status: 200 });
  }) as typeof globalThis.fetch;
  return { fetch, calls };
}

const pool = (logins: Login[], strategy: "least-utilized" | "fill-first" | "round-robin", fetch: typeof globalThis.fetch, extra: object = {}) =>
  new Pool(logins, { strategy, capFiveHour: 95, capWeek: 98, usagePollMs: 60000, fetch, now: () => T0, ...extra });

test("followed logins: one per account of the store; a second folder and the live file join it; the newest document wins", () => {
  const fs = store({
    "/s/acct-1/.credentials.json": doc("a1-old", T0 + HOUR, "uuid-a"),
    "/s/acct-2/.credentials.json": doc("b1", T0 + 2 * HOUR, "uuid-b"),
    "/s/new-a/.credentials.json": doc("a1-new", T0 + 3 * HOUR, "uuid-a"),
    "/s/broken/.credentials.json": "not json",
    "/live.json": doc("b-live", T0 + 5 * HOUR, "uuid-b"),
  });
  const logins = followedLogins("/s", ["/live.json"], [], fs, () => T0);
  assert.deepEqual(logins.map((l) => [l.name, l.account()]), [["acct-1", "uuid-a"], ["acct-2", "uuid-b"]]);
  assert.equal(logins[0].token(), "a1-new");
  assert.equal(logins[1].token(), "b-live");
  // the host's live sign-in moves to another account: it no longer counts for acct-2
  fs.files["/live.json"] = doc("a-live", T0 + 9 * HOUR, "uuid-a");
  assert.equal(logins[1].token(), "b1");
  assert.equal(logins[0].token(), "a-live");
  assert.deepEqual(followedLogins("/s", [], ["acct-2"], fs, () => T0).map((l) => l.name), ["acct-1"]);
});

test("a followed login is never refreshed: an expired document is reported, and a renewed file is picked up", () => {
  const fs = store({ "/s/acct-1/.credentials.json": doc("old", T0 - 1, "u") });
  let now = T0;
  const login = new FollowedLogin("acct-1", ["/s/acct-1/.credentials.json"], "u", fs, () => now);
  assert.equal(login.token(), undefined);
  assert.equal(login.state().state, "expired");
  fs.files["/s/acct-1/.credentials.json"] = doc("renewed", T0 + HOUR, "u");
  assert.equal(login.token(), "renewed");
  now = T0 + HOUR;
  assert.equal(login.state().state, "expired");
});

test("least-utilized picks the login with the most room, reading both windows against their caps", async () => {
  const { fetch } = meters({ "tok-a": { five: 80, week: 10 }, "tok-b": { five: 5, week: 60 }, "tok-c": { five: null, week: 40 } });
  const p = pool([fixed("a"), fixed("b"), fixed("c")], "least-utilized", fetch);
  await p.poll();
  assert.equal(p.acquire().name, "c");
  const r = p.report().logins.find((l) => l.name === "c");
  assert.equal(r?.fiveHour, undefined);
  assert.equal(r?.week, 40);
});

test("least-utilized spreads a burst between equal logins before the meters are read again", async () => {
  const { fetch } = meters({ "tok-a": { week: 10 }, "tok-b": { week: 10 } });
  const p = pool([fixed("a"), fixed("b")], "least-utilized", fetch);
  await p.poll();
  assert.deepEqual([p.acquire().name, p.acquire().name, p.acquire().name, p.acquire().name], ["a", "b", "a", "b"]);
});

test("fill-first keeps to the first login of the order until it reaches a cap, then moves on", async () => {
  const by = { "tok-a": { five: 10, week: 50 }, "tok-b": { five: 0, week: 0 } };
  const { fetch } = meters(by);
  const p = pool([fixed("b"), fixed("a")], "fill-first", fetch, { order: ["a", "b"] });
  await p.poll();
  assert.deepEqual([p.acquire().name, p.acquire().name], ["a", "a"]);
  by["tok-a"].week = 98;
  await p.poll();
  assert.equal(p.acquire().name, "b");
  assert.equal(p.report().logins[0].reason, "week at 98%");
});

test("round-robin takes the usable logins in turn and skips one at its cap", async () => {
  const { fetch } = meters({ "tok-a": { week: 1 }, "tok-b": { five: 96 }, "tok-c": { week: 1 } });
  const p = pool([fixed("a"), fixed("b"), fixed("c")], "round-robin", fetch);
  await p.poll();
  assert.deepEqual([1, 2, 3, 4].map(() => p.acquire().name), ["a", "c", "a", "c"]);
  assert.equal(p.setStrategy("fill-first"), "fill-first");
  assert.throws(() => p.setStrategy("random"), /strategy must be one of/);
});

test("a rate-limited login rests and the next run goes elsewhere; a rejected token is passed over until it changes", async () => {
  const { fetch } = meters({ "tok-a": { week: 1 }, "tok-b": { week: 50 } });
  let token = "tok-a";
  const a: Login = { ...fixed("a"), token: () => token };
  const p = pool([a, fixed("b")], "least-utilized", fetch);
  await p.poll();
  assert.equal(p.acquire().name, "a");
  p.failed("a", "tok-a", 429);
  assert.equal(p.acquire().name, "b");
  assert.equal(p.report().logins[0].reason, "rate limited");
  const later = pool([a, fixed("b")], "least-utilized", fetch);
  await later.poll();
  later.failed("a", "tok-a", 401);
  assert.equal(later.acquire().name, "b");
  token = "tok-a2"; // the store renewed it
  assert.equal(later.acquire().name, "a");
});

test("no valid credential answers 503; every login at its limit answers 429 with the time to the first reset", async () => {
  assert.throws(() => pool([fixed("a", null)], "least-utilized", meters({}).fetch).acquire(), (e: { status: number; code: string }) => e.status === 503 && e.code === "simulation_credential_invalid");
  const { fetch } = meters({ "tok-a": { five: 100, week: 20 } });
  const p = pool([fixed("a")], "least-utilized", fetch);
  await p.poll();
  assert.throws(() => p.acquire(), (e: { status: number; retryAfter: number }) => e.status === 429 && e.retryAfter === 7200);
});

test("the meter is read with each login's own token, and a login without a valid token is not read", async () => {
  const { fetch, calls } = meters({ "tok-a": { week: 3 } });
  const p = pool([fixed("a"), fixed("b", null)], "least-utilized", fetch);
  await p.poll();
  assert.deepEqual(calls, [{ url: USAGE_URL, auth: "Bearer tok-a" }]);
  assert.ok(!JSON.stringify(p.report()).includes("tok-"), "the report carries no token");
});

test("a new run that hits the rate limit before any output is run again on another login, and the caller gets the answer", async () => {
  const { fetch } = meters({ "tok-a": { week: 1 }, "tok-b": { week: 2 } });
  const p = pool([fixed("a"), fixed("b")], "least-utilized", fetch);
  await p.poll();
  const upstream = new FakeUpstream([{ steps: [], error: { status: 429, message: "limit" } }, { steps: [{ text: "hello" }] }]);
  const turns = new Turns({ upstream, modelMap: { "sim-fast": "claude-haiku-4-5" }, parkTtlMs: 600000, logins: p });
  const app = Fastify();
  await chatCompletionsRoute(app, turns);
  const res = await app.inject({ method: "POST", url: "/v1/chat/completions", payload: { model: "sim-fast", messages: [{ role: "user", content: "hi" }] } });
  assert.equal(res.statusCode, 200);
  assert.equal(res.json().choices[0].message.content, "hello");
  assert.deepEqual(upstream.runs.map((r) => r.options.accessToken), ["tok-a", "tok-b"]);
  assert.equal(p.report().logins[0].rateLimited, 1);
});

test("the rate limit of the last login reaches the caller as 429", async () => {
  const { fetch } = meters({ "tok-a": { week: 1 } });
  const p = pool([fixed("a")], "least-utilized", fetch);
  await p.poll();
  const upstream = new FakeUpstream([{ steps: [], error: { status: 429, message: "limit" } }]);
  const turns = new Turns({ upstream, modelMap: { "sim-fast": "claude-haiku-4-5" }, parkTtlMs: 600000, logins: p });
  const app = Fastify();
  await chatCompletionsRoute(app, turns);
  const res = await app.inject({ method: "POST", url: "/v1/chat/completions", payload: { model: "sim-fast", messages: [{ role: "user", content: "hi" }] } });
  assert.equal(res.statusCode, 429);
});

test("the admin listener reports the pool and changes its strategy", async () => {
  const { fetch } = meters({ "tok-a": { five: 12, week: 34 } });
  const p = pool([fixed("a")], "least-utilized", fetch);
  await p.poll();
  const turns = new Turns({ upstream: new FakeUpstream([]), modelMap: { "sim-fast": "x" }, parkTtlMs: 600000, logins: p });
  const s = await servers(loadConfig({}), turns, false, { state: () => p.credentialSummary() }, p);
  const stats = (await s.admin.inject({ method: "GET", url: "/stats" })).json();
  assert.equal(stats.credential.state, "valid");
  assert.deepEqual([stats.pool.strategy, stats.pool.logins[0].name, stats.pool.logins[0].fiveHour, stats.pool.logins[0].week, stats.pool.logins[0].usable], ["least-utilized", "a", 12, 34, true]);
  const ok = await s.admin.inject({ method: "POST", url: "/pool/strategy", payload: { strategy: "round-robin" } });
  assert.deepEqual([ok.statusCode, ok.json()], [200, { strategy: "round-robin" }]);
  const bad = await s.admin.inject({ method: "POST", url: "/pool/strategy", payload: { strategy: "random" } });
  assert.equal(bad.statusCode, 400);
});
