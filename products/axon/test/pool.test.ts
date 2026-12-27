// The pool: followed logins read from an account store (never refreshed here), the meters,
// the three strategies, the caps, rate-limited and rejected logins, and the retry of a new run.
import { test } from "node:test";
import assert from "node:assert/strict";
import { DOCUMENT_KEY, USAGE_URL } from "../src/credential.js";
import { followedLogins, FollowedLogin, FORBIDDEN_MS, KEY_COOL_MS, KEY_SPENT_MS, Pool, STICKY_RUNS, type FileSystem, type Login } from "../src/pool.js";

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

test("a key takes a run only when no sign-in can, and gives it back when one can again", async () => {
  const key: Login = { ...fixed("a-key"), key: { platform: "anthropic" } };
  for (const strategy of ["least-utilized", "fill-first", "round-robin"] as const) {
    const { fetch, calls } = meters({ "tok-b": { five: 90 }, "tok-c": { five: 90 } });
    const clock = { t: T0 };
    const p = pool([key, fixed("b"), fixed("c")], strategy, fetch, { now: () => clock.t });
    await p.poll();
    assert.deepEqual(calls.map((c) => c.auth).sort(), ["Bearer tok-b", "Bearer tok-c"], "a key has no meter");
    assert.deepEqual(new Set([1, 2, 3, 4].map(() => p.acquire().name)).has("a-key"), false);
    assert.equal(p.acquire({ prefer: "a-key" }).name === "a-key", false, "not for its cache either");
    p.failed("b", "tok-b", 429);
    p.failed("c", "tok-c", 429);
    assert.deepEqual(p.acquire(), { name: "a-key", token: "tok-a-key", key: { platform: "anthropic" } });
    clock.t += 61000;
    const back = p.acquire({ prefer: "a-key" });
    assert.deepEqual([back.name === "a-key", "key" in back], [false, false]);
  }
});

test("a limited key rests shortly; one whose account has spent its month is tried again now and then", () => {
  const clock = { t: T0 };
  const key: Login = { ...fixed("k"), key: { platform: "aws", region: "eu-west-1", workspaceId: "w" } };
  const p = pool([key], "least-utilized", meters({}).fetch, { now: () => clock.t });
  const wait = () => { try { p.acquire(); return 0; } catch (e) { return (e as { retryAfter: number }).retryAfter; } };
  p.failed("k", "tok-k", 429);
  assert.equal(wait(), KEY_COOL_MS / 1000);
  clock.t += KEY_COOL_MS;
  assert.equal(wait(), 0);
  p.failed("k", "tok-k", 429, "m", { spentUntil: T0 + 100 * HOUR });
  assert.equal(wait(), KEY_SPENT_MS / 1000);
  assert.deepEqual([p.report().logins[0].key, p.report().logins[0].reason], ["aws", "rate limited"]);
  clock.t += KEY_SPENT_MS;
  assert.equal(wait(), 0);
  p.failed("k", "tok-k", 429, "m", { spentUntil: clock.t + 60000 });
  assert.equal(wait(), 60, "no longer than the provider said");
  clock.t += 60000;
  p.failed("k", "tok-k", 429, "m", { spentUntil: Infinity });
  assert.equal(wait(), KEY_SPENT_MS / 1000, "it named no time");
});

test("a refused key is tried again, a refused sign-in only with a new token; meanwhile the state says so", () => {
  const clock = { t: T0 };
  const key: Login = { ...fixed("k"), key: { platform: "anthropic" } };
  const usable = (p: Pool) => { try { p.acquire(); return true; } catch (e) { assert.equal((e as { status: number }).status, 503); return false; } };
  for (const [login, status, rest] of [[key, 401, FORBIDDEN_MS], [key, 403, FORBIDDEN_MS], [fixed("s"), 401, Infinity], [fixed("s"), 403, FORBIDDEN_MS]] as const) {
    const said: string[] = [];
    const p = pool([login], "least-utilized", meters({}).fetch, { now: () => clock.t, log: (m: string) => said.push(m) });
    p.failed(login.name, login.token()!, status, "m", { doubtful: true, said: "why\nnot" });
    assert.deepEqual([usable(p), said.pop()], [true, `login ${login.name}: the provider refused a request with ${status} ("why\\nnot"); the login goes on`]);
    p.failed(login.name, login.token()!, status, "m");
    // what heals a sign-in is its own renewal, and its state is of that
    const state = login.key ? "rejected" : "valid";
    assert.deepEqual([usable(p), p.credentialSummary().state, p.report().logins[0].credential.state, p.report().logins[0].reason], [false, state, state, "credential rejected"]);
    clock.t += Math.min(rest, 100 * HOUR) - 1;
    assert.equal(usable(p), false);
    clock.t += 1;
    assert.deepEqual([usable(p), p.credentialSummary().state], [rest !== Infinity, "valid"]);
  }
});

test("what a key rests for ends with that key, and when the provider has accepted it since", () => {
  const clock = { t: T0 };
  for (const [status, why] of [[429, { spentUntil: Infinity }], [401, {}], [403, {}]] as const) {
    let token = "key-1";
    let accepted: number | undefined;
    const doubts: string[] = [];
    const key: Login = { ...fixed("k"), key: { platform: "anthropic" }, token: () => token, acceptedAt: () => accepted, doubt: (k) => void doubts.push(k) };
    const p = pool([key], "least-utilized", meters({}).fetch, { now: () => clock.t });
    const usable = () => { try { p.release(p.acquire().name); return true; } catch { return false; } };
    p.failed("k", "key-1", status, "m", why);
    assert.deepEqual([usable(), doubts], [false, ["key-1"]]);
    token = "key-2";
    assert.equal(usable(), true);
    p.failed("k", "key-1", status, "m", why);
    assert.deepEqual([usable(), doubts.length], [true, 1], "a late failure of the old key");
    p.failed("k", "key-2", status, "m", why);
    accepted = clock.t;
    assert.equal(usable(), false, "accepted before it failed");
    clock.t += 30000;
    accepted = clock.t;
    assert.deepEqual([usable(), p.report().logins[0].usable], [true, true]);
  }
});

test("a key that takes the place of a sign-in inherits none of its windows, nor does a sign-in after a key", async () => {
  const clock = { t: T0 };
  const place: { key?: Login["key"]; token: string } = { token: "tok-s" };
  const login: Login = { ...fixed("e1"), token: () => place.token, get key() { return place.key; } };
  const p = pool([login], "least-utilized", meters({ "tok-s": { five: 20, week: 100 } }).fetch, { now: () => clock.t });
  const take = () => { try { return p.acquire().token; } catch (e) { return (e as { status: number }).status; } };
  await p.poll();
  p.observe("e1", { window: "week", rejected: true, resetsAt: (T0 + 50 * HOUR) / 1000 });
  assert.equal(take(), 429);
  Object.assign(place, { key: { platform: "anthropic" }, token: "key-1" });
  assert.equal(take(), "key-1");
  p.observe("e1", { window: "week", rejected: true, resetsAt: (T0 + 50 * HOUR) / 1000 });
  assert.deepEqual([take(), p.report().logins[0].week], ["key-1", undefined], "a late word of the sign-in's run");
  p.failed("e1", "key-1", 429, "m", { spentUntil: Infinity });
  assert.equal(take(), 429);
  Object.assign(place, { key: undefined, token: "tok-s2" });
  assert.equal(take(), "tok-s2");
});

test("the wait is that of the first login to be back, a refused one included", async () => {
  const key: Login = { ...fixed("k"), key: { platform: "anthropic" } };
  const p = pool([fixed("a"), key], "least-utilized", meters({ "tok-a": { five: 100 } }).fetch);
  const wait = (exclude?: Set<string>) => { try { return p.acquire({ exclude }).name; } catch (e) { return (e as { retryAfter?: number }).retryAfter; } };
  await p.poll();
  assert.equal(wait(), "k");
  assert.equal(wait(new Set(["k"])), 7200);
  p.failed("k", "tok-k", 401);
  assert.equal(wait(), FORBIDDEN_MS / 1000);
  assert.equal(pool([key], "least-utilized", meters({}).fetch).acquire().name, "k");
  assert.throws(() => pool([key], "least-utilized", meters({}).fetch).acquire({ exclude: new Set(["k"]) }), (e: { status: number; retryAfter?: number }) => e.status === 429 && e.retryAfter === undefined);
});

test("only a key is taken when only a key may, and the runs of a key are counted from anew at each poll", async () => {
  const key: Login = { ...fixed("k"), key: { platform: "anthropic" } };
  const p = pool([fixed("a"), key], "least-utilized", meters({ "tok-a": { five: 1 } }).fetch);
  await p.poll();
  assert.deepEqual([p.acquire().name, p.acquire({ keysOnly: true }).name], ["a", "k"]);
  assert.throws(() => p.acquire({ keysOnly: true, exclude: new Set(["k"]) }), (e: { status: number }) => e.status === 429);
  for (let i = 0; i < 3; i++) p.release(p.acquire({ keysOnly: true }).name);
  assert.equal(p.report().logins[1].runs, 4);
  await p.poll();
  assert.equal(p.report().logins[1].runs, 1, "the one in flight");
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

// ---- What a run says, and where it goes

const free = (p: Pool, o?: Parameters<Pool["acquire"]>[0]) => {
  const l = p.acquire(o);
  p.release(l.name);
  return l.name;
};
const row = (p: Pool, name: string) => p.report().logins.find((l) => l.name === name)!;
const none = meters({}).fetch;

test("the preferred login is taken while it is usable and not tried; a tried one is never given", async () => {
  const { fetch } = meters({ "tok-a": { five: 0 }, "tok-b": { five: 90 } });
  const p = pool([fixed("a"), fixed("b")], "least-utilized", fetch);
  await p.poll();
  assert.equal(free(p, { prefer: "b" }), "b");
  assert.equal(free(p, { prefer: "b", exclude: new Set(["b"]) }), "a");
  assert.equal(free(p, { prefer: "unknown" }), "a");
  p.failed("b", "tok-b", 429);
  assert.equal(free(p, { prefer: "b" }), "a");
  assert.throws(() => p.acquire({ exclude: new Set(["a"]) }), (e: { status: number; retryAfter: number }) => e.status === 429 && e.retryAfter === 60);
});

test("a loose preference holds only while its login is level with the others", async () => {
  const { fetch } = meters({ "tok-a": { week: 90 }, "tok-b": { week: 0 }, "tok-c": { week: 0 } });
  const p = pool([fixed("a"), fixed("b"), fixed("c")], "least-utilized", fetch);
  await p.poll();
  assert.equal(free(p, { prefer: "a" }), "a");
  assert.notEqual(free(p, { prefer: "a", loose: true }), "a", "it is nearly full");
  assert.equal(free(p, { prefer: "c", loose: true }), "c");
  assert.equal(p.acquire({ prefer: "c", loose: true }).name, "c");
  assert.equal(p.acquire({ prefer: "c", loose: true }).name, "b", "it is busy");
  p.release("c");
  p.release("b");
  // one after the other, all with the same key: it moves on as its login fills
  let home = "c";
  const names = Array.from({ length: 300 }, () => (home = free(p, { prefer: home, loose: true })));
  const share = names.filter((n) => n === "b").length;
  assert.ok(share > 100 && share < 200, `${share} of 300`);
});

test("a loose preference does not go against the strategy, and is bounded where no meter is known", () => {
  const b = { prefer: "b", loose: true };
  assert.deepEqual(Array.from({ length: 3 }, () => free(pool([fixed("a"), fixed("b")], "fill-first", none), b)), ["a", "a", "a"]);
  const turns = pool([fixed("a"), fixed("b"), fixed("c")], "round-robin", none);
  assert.deepEqual(Array.from({ length: 4 }, () => free(turns, b)), ["a", "b", "c", "a"]);
  const p = pool([fixed("a"), fixed("b"), fixed("c")], "least-utilized", none);
  let home = "a";
  const names = Array.from({ length: 300 }, () => (home = free(p, { prefer: home, loose: true })));
  assert.deepEqual(names.slice(0, 9), ["a", "a", "a", "a", "a", "a", "a", "a", "b"]);
  for (const name of ["a", "b", "c"]) assert.ok(Math.abs(names.filter((n) => n === name).length - 100) <= 10, name);
});

test("a login taken for its cache does not move the turn of round-robin", () => {
  const p = pool([fixed("a"), fixed("b"), fixed("c")], "round-robin", none);
  assert.deepEqual([free(p), free(p, { prefer: "a" }), free(p, { prefer: "c" }), free(p), free(p), free(p)], ["a", "a", "c", "b", "c", "a"]);
});

test("within two points of pressure the runs in flight decide, then the runs; beyond, the pressure alone", async () => {
  const { fetch } = meters({ "tok-a": { week: 10 }, "tok-b": { week: 11 }, "tok-c": { week: 20 } });
  const p = pool([fixed("a"), fixed("b"), fixed("c")], "least-utilized", fetch);
  await p.poll();
  assert.deepEqual([p.acquire().name, p.acquire().name, p.acquire().name], ["a", "b", "a"]);
  p.release("a");
  p.release("a");
  assert.equal(p.acquire().name, "a"); // nothing in flight, though more runs
  assert.deepEqual([row(p, "a").inflight, row(p, "b").inflight, row(p, "c").inflight], [1, 1, 0]);
  p.release("a");
  p.release("a");
  p.release("nobody");
  assert.equal(row(p, "a").inflight, 0);
});

test("a rejected window rests the login until the provider's reset, and a 429 after it does not shorten that", () => {
  let now = T0;
  const p = pool([fixed("a"), fixed("b")], "fill-first", none, { now: () => now });
  p.observe("a", { window: "five_hour", utilization: 1, resetsAt: (T0 + HOUR) / 1000, rejected: true });
  p.failed("a", "tok-a", 429);
  assert.equal(row(p, "a").coolingUntil, new Date(T0 + HOUR).toISOString());
  assert.equal(row(p, "a").fiveHour, 100);
  assert.equal(free(p), "b");
  now = T0 + HOUR - 1;
  assert.equal(free(p), "b");
  now = T0 + HOUR;
  assert.equal(free(p), "a");
  assert.equal(row(p, "a").fiveHour, 0);
});

test("an observed use counts at once, and a window whose reset has passed counts as empty", () => {
  let now = T0;
  const p = pool([fixed("a"), fixed("b")], "least-utilized", none, { now: () => now });
  p.observe("a", { window: "seven_day", utilization: 0.99, resetsAt: T0 + HOUR, rejected: false });
  assert.equal(row(p, "a").reason, "week at 99%");
  assert.throws(() => p.acquire({ exclude: new Set(["b"]) }), (e: { retryAfter: number }) => e.retryAfter === 3600);
  now = T0 + HOUR + 1;
  assert.equal(row(p, "a").usable, true);
  // a new reset time without a use must not bring the old use back
  p.observe("a", { window: "seven_day", resetsAt: now + 48 * HOUR, rejected: false });
  assert.equal(row(p, "a").week, 0);
});

test("senseless limits do no harm", () => {
  const p = pool([fixed("a")], "least-utilized", none);
  p.observe("a", { window: "five_hour", utilization: NaN, resetsAt: Infinity, rejected: false });
  p.observe("a", { window: "five_hour", utilization: -4, resetsAt: -1, rejected: false });
  assert.equal(row(p, "a").usable, true);
  p.observe("a", { window: "five_hour", resetsAt: T0 * 1000, rejected: true });
  assert.equal(row(p, "a").coolingUntil, new Date(T0 + 5 * HOUR).toISOString());
  const q = pool([fixed("a")], "least-utilized", none);
  q.observe("a", { window: "seven_day", resetsAt: 1, rejected: true });
  assert.equal(row(q, "a").coolingUntil, new Date(T0 + 60000).toISOString());
  q.observe("nobody", { window: "seven_day", rejected: true });
  q.failed("nobody", "x", 429);
});

test("a refusal with 403 sets the token aside for a while, one with 401 until it changes", () => {
  let now = T0;
  const p = pool([fixed("a"), fixed("b")], "fill-first", none, { now: () => now });
  p.failed("a", "tok-a", 403);
  assert.equal(free(p), "b");
  p.failed("b", "tok-b", 401);
  assert.throws(() => p.acquire(), (e: { status: number }) => e.status === 503);
  now += 300000;
  assert.equal(free(p), "a");
  now += 1000 * HOUR;
  assert.equal(row(p, "b").reason, "credential rejected");
});

test("a token in its last minute gets no new run while another login can take it", () => {
  const ending: Login = { ...fixed("a"), state: () => ({ state: "valid", expiresAt: new Date(T0 + 59000).toISOString() }) };
  const p = pool([ending, fixed("b")], "fill-first", none);
  assert.equal(free(p), "b");
  assert.equal(free(p, { prefer: "a" }), "b");
  p.failed("b", "tok-b", 429);
  assert.equal(free(p), "a");
});

test("a failed meter read keeps the last values, and the usage endpoint's own 429 is backed off", async () => {
  let now = T0;
  let answer = () => new Response(JSON.stringify({ five_hour: { utilization: 42, resets_at: new Date(T0 + 40 * HOUR).toISOString() }, seven_day: null }));
  let calls = 0;
  const fetch = (async () => (calls++, answer())) as unknown as typeof globalThis.fetch;
  const p = pool([fixed("a")], "least-utilized", fetch, { now: () => now });
  await p.poll();
  for (const [bad, error] of [
    [() => new Response("oops", { status: 500 }), "HTTP 500"],
    [() => new Response("null"), "the meter answered something else"],
    [() => new Response("<html>"), "the meter answered something else"],
    [() => new Response("[]"), "the meter answered something else"],
    [() => { throw new Error("ECONNREFUSED"); }, "the meter was not reached"],
    [() => new Response("{}", { status: 429, headers: { "retry-after": "120" } }), "HTTP 429"],
  ] as [() => Response, string][]) {
    answer = bad;
    await p.poll();
    assert.deepEqual([row(p, "a").fiveHour, row(p, "a").meterError], [42, error]);
  }
  const asked = async (at: number) => {
    now = at;
    const before = calls;
    await p.poll();
    return calls > before;
  };
  assert.equal(await asked(T0 + 119000), false);
  answer = () => new Response("{}", { status: 429 });
  const t = T0 + 120000;
  assert.equal(await asked(t), true); // refused again without a time: 5 minutes, then 10
  assert.equal(await asked(t + 299000), false);
  assert.equal(await asked(t + 300000), true);
  assert.equal(await asked(t + 899000), false);
  assert.equal(await asked(t + 900000), true);
});

test("a folder added to the store joins at the next poll, and a removed one leaves, without losing what is known", async () => {
  const fs = store({ "/s/a/.credentials.json": doc("tok-a", T0 + 9 * HOUR, "ua"), "/s/b/.credentials.json": doc("tok-b", T0 + 9 * HOUR, "ub") });
  const { fetch } = meters({ "tok-a": { five: 10 }, "tok-b": { five: 20 }, "tok-c": { five: 5 } });
  const source = () => followedLogins("/s", [], [], fs, () => T0);
  const p = pool(source(), "least-utilized", fetch, { source });
  await p.poll();
  p.failed("b", "tok-b", 429);
  const running = p.acquire().name;
  assert.equal(running, "a");
  fs.files["/s/c/.credentials.json"] = doc("tok-c", T0 + 9 * HOUR, "uc");
  await p.poll();
  assert.deepEqual([p.size, free(p), row(p, "b").reason, row(p, "a").inflight], [3, "c", "rate limited", 1]);
  // a file caught in the middle of a write: out of use, not forgotten
  fs.files["/s/b/.credentials.json"] = "{";
  await p.poll();
  assert.equal(row(p, "b").reason, "credential absent");
  fs.files["/s/b/.credentials.json"] = doc("tok-b", T0 + 9 * HOUR, "ub");
  await p.poll();
  assert.equal(row(p, "b").rateLimited, 1);
  // removed while a run is on it: it leaves when the run has ended
  delete fs.files["/s/a/.credentials.json"];
  await p.poll();
  await p.poll();
  assert.deepEqual([row(p, "a").usable, row(p, "a").inflight], [false, 1]);
  p.release("a");
  await p.poll();
  assert.deepEqual(p.report().order, ["b", "c"]);
});

test("a login found under another name keeps its state and its runs; a folder with a new account starts anew", async () => {
  let list = [{ ...fixed("old", "tok-a"), account: () => "ua" }];
  const { fetch } = meters({ "tok-a": { five: 10 }, "tok-z": { five: 1 } });
  const p = pool(list, "least-utilized", fetch, { source: () => list });
  p.acquire();
  p.failed("old", "tok-a", 429);
  list = [{ ...fixed("new", "tok-a"), account: () => "ua" }];
  await p.poll();
  assert.deepEqual([p.size, row(p, "new").reason, row(p, "new").inflight], [1, "rate limited", 1]);
  p.release("old");
  assert.equal(row(p, "new").inflight, 0);
  list = [{ ...fixed("new", "tok-z"), account: () => "uz" }];
  await p.poll();
  assert.deepEqual([row(p, "new").usable, row(p, "new").fiveHour], [true, 1]);
});

test("a source that throws keeps the known logins; an empty pool with a source answers 503 until one appears", async () => {
  const p = pool([fixed("a")], "fill-first", none, { source: () => { throw new Error("EACCES"); } });
  await p.poll();
  assert.equal(p.size, 1);
  let list: Login[] = [];
  const q = pool([], "fill-first", none, { source: () => list });
  assert.throws(() => q.acquire(), (e: { status: number }) => e.status === 503);
  assert.equal(q.credentialSummary().state, "absent");
  list = [fixed("a")];
  await q.poll();
  assert.equal(free(q), "a");
  assert.throws(() => pool([], "fill-first", none), /at least one login/);
});

test("nothing the pool logs or reports holds a token", async () => {
  const lines: string[] = [];
  const { fetch } = meters({ "tok-a": { five: 10 } });
  const p = pool([fixed("a"), fixed("b")], "fill-first", fetch, { log: (l: string) => lines.push(l), source: () => [fixed("a"), fixed("c")] });
  await p.poll();
  for (const s of [401, 403, 429]) p.failed("a", "tok-a", s);
  p.observe("a", { window: "seven_day", rejected: true });
  assert.ok(lines.length > 4);
  assert.ok(!(lines.join("\n") + JSON.stringify(p.report())).includes("tok-"));
});

// ---- The promised distribution: 200 requests, 10 at a time, each using half a point of the five-hour window

async function simulate(strategy: "least-utilized" | "fill-first" | "round-robin", start: Record<string, number>, reject?: string) {
  const by = Object.fromEntries(Object.entries(start).map(([n, five]) => [`tok-${n}`, { five }]));
  const { fetch } = meters(by);
  const p = pool(Object.keys(start).map((n) => fixed(n)), strategy, fetch);
  await p.poll();
  const served: string[] = [];
  let running: string[] = [];
  for (let i = 0; i < 200; i++) {
    let l = p.acquire();
    if (l.name === reject) {
      p.failed(l.name, l.token, 429);
      p.release(l.name);
      l = p.acquire({ exclude: new Set([reject]) });
      assert.notEqual(l.name, reject);
    }
    served.push(l.name);
    by[l.token].five += 0.5;
    running.push(l.name);
    if (running.length === 10) {
      running.forEach((n) => p.release(n));
      running = [];
      await p.poll();
    }
  }
  const count = (n: string) => served.filter((s) => s === n).length;
  assert.ok(p.report().logins.every((l) => l.inflight === 0));
  return { served, by, count };
}

test("200 requests: round-robin shares them evenly", async () => {
  const { count } = await simulate("round-robin", { a: 0, b: 30, c: 0, d: 10 });
  assert.deepEqual(["a", "b", "c", "d"].map(count), [50, 50, 50, 50]);
});

test("200 requests: fill-first keeps to the first until its cap, then the next", async () => {
  const { served } = await simulate("fill-first", { a: 45, b: 20, c: 0 });
  // a: 50 points to the cap of 95 are 100 runs; b: the other 100
  assert.ok(served.slice(0, 100).every((n) => n === "a"));
  assert.ok(served.slice(100).every((n) => n === "b"));
});

test("200 requests: least-utilized levels the meters", async () => {
  const { by } = await simulate("least-utilized", { a: 40, b: 0, c: 20 });
  // 60 points and 100 more over three logins: 53 each
  for (const m of Object.values(by)) assert.ok(Math.abs(m.five - 160 / 3) <= 5, JSON.stringify(by));
});

test("200 requests: every strategy goes on without a login that is refused", async () => {
  for (const strategy of ["least-utilized", "fill-first", "round-robin"] as const) {
    const { count } = await simulate(strategy, { a: 0, b: 0, c: 0 }, "a");
    assert.equal(count("a"), 0);
    assert.equal(count("b") + count("c"), 200);
  }
});

// ---- Load, stickiness and rests

const at = (now: { t: number }, fetch: typeof globalThis.fetch, names: string[], strategy: "least-utilized" | "fill-first" | "round-robin" = "least-utilized") =>
  pool(names.map((n) => fixed(n)), strategy, fetch, { now: () => now.t });
const tally = (names: string[]) => Object.fromEntries([...new Set(names)].sort().map((n) => [n, names.filter((x) => x === n).length]));

test("a login whose meter cannot be read is not taken for an empty one", async () => {
  const { fetch } = meters({ "tok-a": { status: 403 }, "tok-b": { five: 10 }, "tok-c": { five: 10 } });
  const p = pool([fixed("a"), fixed("b"), fixed("c")], "least-utilized", fetch);
  const served: string[] = [];
  for (let i = 0; i < 90; i++) {
    if (i % 30 === 0) await p.poll();
    served.push(free(p));
  }
  const n = tally(served);
  assert.ok(n.a >= 20 && n.a <= 40, JSON.stringify(n));
});

test("a login whose window has ended while its meter fails is not taken for an empty one", async () => {
  const now = { t: T0 };
  const by: Record<string, { five: number; status?: number }> = { "tok-a": { five: 40 }, "tok-b": { five: 40 } };
  const { fetch } = meters(by);
  const p = at(now, fetch, ["a", "b"]);
  await p.poll();
  by["tok-a"].status = 500;
  now.t = T0 + HOUR;
  await p.poll();
  // the window of a ends; b, still read, has 40% of its new one
  now.t = T0 + 2 * HOUR;
  p.observe("b", { window: "five_hour", utilization: 0.4, resetsAt: T0 + 7 * HOUR, rejected: false });
  const n = tally(Array.from({ length: 20 }, () => free(p)));
  assert.ok(n.a <= 12 && n.b >= 8, JSON.stringify(n));
});

test("the runs since the meter was read count: one interval does not go to a single login", async () => {
  const by = { "tok-a": { five: 10 }, "tok-b": { five: 14 }, "tok-c": { five: 14 } };
  const p = pool([fixed("a"), fixed("b"), fixed("c")], "least-utilized", meters(by).fetch);
  const going: string[] = [];
  for (let interval = 0; interval < 4; interval++) {
    await p.poll();
    const served: string[] = [];
    for (let i = 0; i < 60; i++) {
      if (going.length === 20) p.release(going.shift()!);
      const l = p.acquire();
      going.push(l.name);
      served.push(l.name);
      by[l.token as keyof typeof by].five += 0.3;
    }
    const n = tally(served);
    assert.ok(["a", "b", "c"].every((x) => n[x] >= 8 && n[x] <= 36), `${interval} ${JSON.stringify(n)}`);
  }
});

test("runs still going at a poll stay counted", async () => {
  const p = pool([fixed("a"), fixed("b")], "least-utilized", meters({ "tok-a": {}, "tok-b": {} }).fetch);
  p.acquire();
  free(p);
  await p.poll();
  assert.deepEqual([row(p, "a").runs, row(p, "b").runs], [1, 0]);
});

test("a login back from a rate limit does not get all the traffic", async () => {
  const now = { t: T0 };
  const p = at(now, meters({ "tok-a": { five: 10 }, "tok-b": { five: 10 }, "tok-c": { five: 10 } }).fetch, ["a", "b", "c"]);
  await p.poll();
  for (let i = 0; i < 90; i++) free(p);
  p.failed("a", "tok-a", 429);
  await new Promise((r) => setImmediate(r)); // its meter is read again
  now.t += 61000;
  assert.deepEqual(tally(Array.from({ length: 30 }, () => free(p))), { a: 10, b: 10, c: 10 });
});

test("a preferred login is kept until it is far busier than the others", () => {
  for (const strategy of ["least-utilized", "round-robin"] as const) {
    const p = pool([fixed("a"), fixed("b"), fixed("c")], strategy, none);
    const names = Array.from({ length: 30 }, () => p.acquire({ prefer: "a" }).name);
    assert.deepEqual(names.slice(0, STICKY_RUNS), Array(STICKY_RUNS).fill("a"));
    const n = tally(names);
    assert.ok(n.a - Math.min(n.b, n.c) <= STICKY_RUNS, JSON.stringify(n));
  }
  // nobody else can take it: it stays
  const p = pool([fixed("a"), fixed("b")], "least-utilized", none);
  p.failed("b", "tok-b", 401);
  assert.deepEqual(tally(Array.from({ length: 9 }, () => p.acquire({ prefer: "a" }).name)), { a: 9 });
});

test("the used-up week of one model family rests the login for its models alone", async () => {
  const now = { t: T0 };
  const by: Record<string, object> = {};
  const fetch = (async () => new Response(JSON.stringify({ five_hour: null, seven_day: { utilization: 5 }, ...by }))) as unknown as typeof globalThis.fetch;
  const p = at(now, fetch, ["a", "b"], "fill-first");
  await p.poll();
  p.observe("a", { window: "seven_day", family: "opus", utilization: 0.9, resetsAt: T0 + 9 * HOUR, rejected: false });
  assert.equal(free(p, { model: "claude-opus-5-6" }), "a");
  p.observe("a", { window: "seven_day", family: "opus", utilization: 1, resetsAt: T0 + 50 * HOUR, rejected: true });
  p.failed("a", "tok-a", 429, "claude-opus-5-6");
  assert.equal(free(p, { model: "claude-opus-5-6", prefer: "a" }), "b");
  assert.equal(free(p, { model: "claude-sonnet-5-5" }), "a");
  assert.deepEqual([row(p, "a").usable, row(p, "a").week, row(p, "a").families], [true, 5, { opus: new Date(T0 + 50 * HOUR).toISOString() }]);
  assert.throws(() => p.acquire({ model: "claude-opus-5-6", exclude: new Set(["b"]) }), (e: { status: number; retryAfter: number }) => e.status === 429 && e.retryAfter === 50 * 3600);
  // a later meter says the family has room again
  by.seven_day_opus = { utilization: 3 };
  now.t += HOUR;
  await p.poll();
  assert.equal(free(p, { model: "claude-opus-5-6" }), "a");
});

test("a dated rest ends when a later meter shows room in its window; a fresh or an undated one stands", async () => {
  const now = { t: T0 };
  const by = { "tok-a": { five: 5, week: 99 } };
  const p = at(now, meters(by).fetch, ["a"]);
  p.observe("a", { window: "seven_day", utilization: 1, resetsAt: T0 + 120 * HOUR, rejected: true });
  now.t += HOUR;
  await p.poll();
  assert.equal(row(p, "a").reason, "rate limited"); // the meter agrees
  by["tok-a"].week = 20;
  await p.poll();
  assert.equal(row(p, "a").usable, true);
  p.observe("a", { window: "seven_day", resetsAt: now.t + 9 * HOUR, rejected: true });
  await p.poll();
  assert.equal(row(p, "a").reason, "rate limited"); // the meter may lag
  now.t += 10 * HOUR;
  p.failed("a", "tok-a", 429);
  await p.poll();
  assert.equal(row(p, "a").reason, "rate limited");
});

test("folders that swap their accounts during a run: the count and the failure stay with the account", async () => {
  const acct = (name: string, id: string): Login => ({ ...fixed(name, `tok-${id}`), account: () => id });
  let list = [acct("e1", "A"), acct("e2", "B")];
  const p = pool(list, "fill-first", meters({ "tok-A": {}, "tok-B": {} }).fetch, { source: () => list });
  await p.poll();
  const run = p.acquire();
  assert.deepEqual(run, { name: "e1", token: "tok-A" });
  list = [acct("e1", "B"), acct("e2", "A")];
  await p.poll();
  p.observe("e1", { window: "five_hour", utilization: 0.5, rejected: false });
  p.failed("e1", "tok-A", 429);
  p.release("e1");
  assert.deepEqual([row(p, "e2").inflight, row(p, "e1").inflight], [0, 0]);
  assert.deepEqual([row(p, "e2").reason, row(p, "e2").fiveHour, row(p, "e1").usable], ["rate limited", 50, true]);
});

test("a token that ends between two looks is never handed out", () => {
  for (let good = 0; good < 5; good++) {
    let looks = 0;
    const p = pool([{ ...fixed("a"), token: () => (looks++ < good ? "tok-a" : undefined) }], "fill-first", none);
    try {
      assert.equal(p.acquire().token, "tok-a");
    } catch (e) {
      assert.ok([429, 503].includes((e as { status: number }).status), String(e));
    }
  }
});
