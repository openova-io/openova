// The function test of ioGrid (templates/tests/function-test.yaml). It uses the product the way the
// website does and needs nothing outside the namespace. Everything it writes belongs to one fixed person, and
// each run leaves two rows behind: an API key that is revoked and an alarm that is closed. The two arguments are
// the beginnings of the last line.
"use strict";
const { randomUUID } = require("node:crypto");
const { readFileSync } = require("node:fs");
const net = require("node:net");
const [passLine, failLine] = process.argv.slice(-2);
const files = "/var/run/secrets/iogrid";
const person = "function-test@iogrid.invalid";
let token;
const address = (name, port = 8080) => `http://${process.env.RELEASE}-${name}:${port}`;
const pause = (ms) => new Promise((done) => setTimeout(done, ms));

async function call(method, url, { body, as, admin, secret, outside } = {}) {
  const headers = {};
  if (body) headers["content-type"] = "application/json";
  if (as || secret) headers.authorization = `Bearer ${token}`;
  if (as) headers["x-iogrid-user-id"] = as;
  if (admin) headers["x-iogrid-user-roles"] = "ADMIN"; // as the console does for somebody on its list
  if (outside) headers["x-iogrid-from-outside"] = "1"; // as the public routes do (templates/httproutes.yaml)
  const answer = await fetch(url, {
    method, headers, body: body && JSON.stringify(body), redirect: "manual", signal: AbortSignal.timeout(10_000),
  });
  const text = await answer.text();
  let json;
  try { json = JSON.parse(text); } catch { /* not every answer is JSON */ }
  return { status: answer.status, json, text };
}

function expect(what, good, answer) {
  if (!good) throw new Error(`${what}: ${answer ? `answer ${answer.status}` : "not so"}`);
  console.log(`ok   ${what}`);
}

// Every process is there, and has reached its own database. Ends 60 seconds before a run has to end.
async function ready() {
  const end = Date.now() + 240_000;
  const names = ["identity-svc", "providers-svc", "workloads-svc", "vpn-svc", "vpn-gateway", "billing-svc", "antiabuse-svc", "gateway-bff"];
  const urls = [...names.map((n) => `${address(n)}/readyz`), `${address("web", 3000)}/readyz`, `${address("admin", 3000)}/readyz`];
  await Promise.all(urls.map(async (url) => {
    for (;;) {
      const status = await call("GET", url).then((a) => a.status, (e) => e.cause?.code || e.name);
      if (status === 200) return;
      if (Date.now() > end) throw new Error(`${url} is not ready: ${status}`);
      await pause(2000);
    }
  }));
  console.log("ok   every service is ready");
}

// One question to the cache, after signing in there: the line that it answers with.
function cached(...words) {
  const [host, port] = process.env.CACHE.split(":");
  const send = (all) => `*${all.length}\r\n${all.map((w) => "$" + `${Buffer.byteLength(w)}\r\n${w}\r\n`).join("")}`;
  return new Promise((done, fail) => {
    const socket = net.connect(Number(port), host);
    let got = "";
    socket.setTimeout(10_000, () => socket.destroy(new Error("the cache does not answer")));
    socket.on("error", (error) => fail(new Error(`cache: ${error.message}`)));
    socket.on("close", () => fail(new Error("cache: it ends the connection")));
    socket.on("connect", () => socket.write(send(["AUTH", readFileSync(process.env.CACHE_FILE, "utf8").trim()]) + send(words)));
    socket.on("data", (data) => {
      const lines = (got += data).split("\r\n");
      const refused = lines.find((line) => line.startsWith("-"));
      if (refused) return socket.destroy(new Error(`it refuses: ${refused.slice(1)}`));
      if (lines.length < 3) return;
      done(lines[1]);
      socket.end();
    });
  });
}

// One question to the event server: how many messages a stream holds.
function stored(stream) {
  const [host, port] = process.env.EVENTS.split(":");
  const login = { user: process.env.EVENTS_USER, pass: readFileSync(process.env.EVENTS_FILE, "utf8").trim() };
  return new Promise((done, fail) => {
    const socket = net.connect(Number(port), host);
    let got = "";
    let asked = false;
    socket.setTimeout(10_000, () => socket.destroy(new Error("the event server does not answer")));
    socket.on("error", fail);
    socket.on("data", (data) => {
      got += data;
      if (!asked && got.includes("\r\n")) {
        asked = true;
        socket.write(`CONNECT ${JSON.stringify({ ...login, verbose: false, pedantic: false, lang: "node", version: "1", protocol: 1 })}\r\n`
          + `SUB answer 1\r\nPUB $JS.API.STREAM.INFO.${stream} answer 0\r\n\r\n`);
      }
      const refused = got.match(/^-ERR (.*)\r$/m);
      const message = got.match(/^MSG answer 1 (\d+)\r\n/m);
      if (refused) socket.destroy(new Error(`the event server refuses: ${refused[1]}`));
      if (!message) return;
      const from = message.index + message[0].length;
      if (Buffer.byteLength(got.slice(from)) < Number(message[1])) return;
      const answer = JSON.parse(got.slice(from).split("\r\n")[0]);
      socket.end();
      if (answer.error) fail(new Error(`stream ${stream}: ${answer.error.description}`));
      else done(answer.state.messages);
    });
  });
}

// The Job knows no end of a single run, so the run ends itself: 300 seconds are the bound of docs/RUNBOOKS.md 4.5.
const bound = AbortSignal.timeout(290_000);
bound.addEventListener("abort", () => {
  console.log(`${failLine}the run did not end within 290 seconds`);
  process.exit(1);
});

async function main() {
  token = readFileSync(`${files}/service-token`, "utf8").trim();
  await ready();
  const identity = address("identity-svc"), api = `${address("gateway-bff")}/api/v1`;

  let a = await cached("PING");
  expect("cache: it answers", a === "+PONG");
  // identity-svc that did not reach the cache at its start goes on without it, and says that it is ready. So ask for
  // a challenge, for the address that is all zeros and nobody's, and look for it in the cache.
  const nobody = "1".repeat(32);
  a = await call("POST", `${identity}/v1/auth/siws/start`, { body: { wallet_address: nobody } });
  expect("accounts: a sign-in challenge is given out", a.status === 200, a);
  if (await cached("EXISTS", `iogrid:identity:siws:${nobody}`) !== ":1") {
    throw new Error("cache: identity-svc keeps its sign-in challenges in memory, it did not reach the cache when it started: restart it");
  }
  console.log("ok   cache: the challenge is in it");

  for (const app of ["web", "admin"]) {
    const page = await call("GET", `${address(app, 3000)}/account`);
    expect(`${app}: the sign-in page answers`, page.status === 200, page);
    const csrf = await call("GET", `${address(app, 3000)}/api/auth/csrf`);
    expect(`${app}: a sign-in can be started`, csrf.status === 200 && !!csrf.json?.csrfToken, csrf);
  }

  const signIn = (options) => call("POST", `${identity}/internal/v1/users/sign-in`,
    { ...options, body: { kind: "magic_link", email: person, email_verified: true } });
  a = await signIn();
  expect("accounts: a sign-in without the service token is refused", a.status === 401, a);
  a = await signIn({ secret: true, outside: true });
  expect("accounts: the service token does not count from outside", a.status === 401, a);
  a = await signIn({ secret: true });
  const me = a.json?.id;
  expect("accounts: the person is written", a.status === 200 && !!me, a);
  a = await signIn({ secret: true });
  expect("accounts: the same person is found again", a.status === 200 && a.json.id === me && !a.json.created, a);

  a = await call("GET", `${api}/me`);
  expect("API: nobody gets in without a token", a.status === 401, a);
  a = await call("GET", `${api}/me`, { as: me, outside: true });
  expect("API: the service token does not count from outside", a.status === 401, a);
  a = await call("GET", `${api}/me`, { as: me });
  expect("API: the person is known", a.status === 200 && a.text.includes(me), a);

  const theirs = (list) => (list.json?.workspaces || []).find((w) => w.name === "function-test");
  a = await call("GET", `${api}/workspaces`, { as: me });
  expect("accounts: the workspaces are read", a.status === 200, a);
  if (!theirs(a)) {
    a = await call("POST", `${api}/workspaces`, { as: me, body: { name: "function-test", plan: "free" } });
    expect("accounts: a workspace is written", a.status === 201, a);
    a = await call("GET", `${api}/workspaces`, { as: me });
  }
  const found = theirs(a)?.id, workspace = found?.value || found;
  expect("accounts: the workspace is read back", a.status === 200 && !!workspace, a);

  const keys = `${api}/customer/api-keys`, of = `?workspace_id=${workspace}`;
  a = await call("POST", keys, { as: me, body: { workspace_id: workspace, label: "function-test" } });
  const key = a.json?.id;
  expect("billing: an API key is written", a.status === 201 && !!key, a);
  a = await call("GET", keys + of, { as: me });
  expect("billing: the API key is read back", a.status === 200 && a.json.keys.some((k) => k.id === key), a);
  a = await call("DELETE", `${keys}/${key}${of}`, { as: me });
  expect("billing: the API key is taken back", a.status < 300, a);

  // An alarm, raised as a service does it, seen and closed as the console does it. A mail about it can go out when
  // the minute of the mails falls between the two.
  const raise = `${address("billing-svc")}/v1/alarms`, desk = `${api}/admin`;
  const alarm = { kind: "function-test", reference: randomUUID(), text: "The function test raised this alarm and closes it itself. There is nothing to do." };
  a = await call("POST", raise, { body: alarm });
  if (a.status === 404) throw new Error("alarms: billing-svc is older than this chart and knows none (README.md, Needed from the images)");
  expect("alarms: none is raised without the service token", a.status === 401, a);
  a = await call("POST", raise, { secret: true, outside: true, body: alarm });
  expect("alarms: the service token does not count from outside", a.status === 401, a);
  a = await call("POST", raise, { secret: true, body: alarm });
  expect("alarms: one is raised", a.status === 200, a);
  a = await call("GET", `${desk}/alarms`, { as: me });
  expect("alarms: only an administrator sees them", a.status === 403, a);
  const open = (list) => (list.json?.alarms || []).filter((x) => x.kind === alarm.kind);
  a = await call("GET", `${desk}/alarms`, { as: me, admin: true });
  expect("alarms: the console sees it", a.status === 200 && open(a).some((x) => x.reference === alarm.reference), a);
  for (const { id } of open(a)) { // also one of a run that was cut
    const closed = await call("POST", `${desk}/alarms/${id}/close`, { as: me, admin: true, body: {} });
    expect("alarms: the console closes it", closed.status === 200, closed);
  }
  a = await call("GET", `${desk}/alarms`, { as: me, admin: true });
  expect("alarms: it is gone", a.status === 200 && Array.isArray(a.json?.alarms) && open(a).length === 0, a);
  a = await call("GET", `${desk}/credit`, { as: me, admin: true });
  expect("credit: the console reads the balances", a.status === 200 && Array.isArray(a.json?.accounts), a);

  const providers = `${address("providers-svc")}/iogrid.providers.v1.ProviderRegistrationService`;
  const owner = { owner_user_id: { value: me } };
  a = await call("POST", `${providers}/IssuePairingToken`, { body: owner });
  expect("machines: no pairing without the service token", a.status === 401, a);
  a = await call("POST", `${providers}/IssuePairingToken`, { as: me, body: owner, outside: true });
  expect("machines: the service token does not count from outside", a.status === 401, a);
  a = await call("POST", `${providers}/IssuePairingToken`, { as: me, body: owner });
  expect("machines: a pairing token is written", a.status === 200, a);
  a = await call("POST", `${providers}/ListProviders`, { as: me, body: owner });
  expect("machines: the list is read", a.status === 200, a);

  a = await call("POST", `${address("workloads-svc")}/iogrid.workloads.v1.WorkloadSubmissionService/ListWorkloads`,
    { secret: true, outside: true, body: {} });
  expect("jobs: the service token does not count from outside", a.status === 401, a);
  a = await call("GET", `${api}/customer/workloads${of}`, { as: me });
  expect("jobs: the list is read", a.status === 200, a);
  a = await call("GET", `${address("vpn-svc")}/v1/vpn/customers/${me}/sessions`, { secret: true, outside: true });
  expect("VPN: the service token does not count from outside", a.status === 401, a);
  a = await call("GET", `${api}/customer/vpn/sessions${of}`, { as: me });
  expect("VPN: the list is read", a.status === 200, a);

  if (process.env.BUILDS === "off") {
    a = await call("GET", `${address("gateway-bff")}/v1/xcode-versions`, { outside: true });
    expect("builds: their address says that they are not switched on", a.status === 403 && a.json?.error === "builds_off", a);
  }

  const before = await stored("AUDIT");
  a = await call("POST", `${address("antiabuse-svc")}/iogrid.antiabuse.v1.AbuseFilterService/CheckDomain`,
    { secret: true, body: { domain: "function-test.invalid", port: 443 } });
  expect("abuse checks: a destination is checked", a.status === 200, a);
  for (let i = 0; i < 15 && (await stored("AUDIT")) <= before; i++) await pause(1000);
  expect("events: the check is stored", (await stored("AUDIT")) > before);
  expect("events: the stream of the metering exists", (await stored("BILLING")) >= 0);
}

main().then(
  () => { console.log(`${passLine}cache, sign-in, accounts, keys, alarms, credit, machines, jobs, VPN, abuse checks and events work`); },
  (error) => { console.log(`${failLine}${error.message}`); process.exitCode = 1; },
);
