import { expect, test } from "vitest";
import { createApp } from "../app.js";
import { byTest, findAll, textOf, type Handler, type VNode } from "../dom.js";
import { catalogue, CFG, fakeFetch, json, type Seen } from "../fakes.js";
import { createAdmin, standingOf, type AdminRequest } from "./admin.js";
import { changes, save, type Loaded } from "./application.js";

const TARGET = { platformUrl: "https://console.t07.omani.works/", sovereign: "t07", application: "fingate", namespace: "fingate" };
// APP is the portal's own route: the browser never calls the platform's origin.
const APP = "/portal/v1/admin/application";
const WALLET = { id: "wallet", clientAuth: "private_key_jwt", redirectUris: ["https://acme.omani.homes/cb"], certificates: [], products: ["accounts"] };
const ENTRY = { id: "acme-pay", legalName: "Acme Payments LLC", contacts: ["ops@acme.omani.homes"], state: "approved", applications: [WALLET] };
// GO_ENTRY is, byte for byte, the entry the portal's Go side stores for a request without a jwksUri
// or a webhook (bareEntry in internal/portal/admin_test.go): the empty keys are not there.
const GO_ENTRY = JSON.parse(
  '{"id":"zeta","legalName":"Zeta Pay","contacts":["ops@zeta.example"],"state":"approved","applications":[{"id":"wallet","clientAuth":"private_key_jwt","redirectUris":["https://zeta.example/cb"],"certificates":[],"products":["payments"]}]}',
) as Raw;
const OTHER = { id: "beta-bank", legalName: "Beta Payments", contacts: ["ops@beta.omani.homes"], state: "approved", applications: [{ id: "app", certificates: [] }] };
const GAMMA = { id: "gamma-pay", legalName: "Gamma Pay", contacts: ["ops@gamma.omani.homes"], state: "approved", applications: [] };
const BINDINGS = { database: { secret: "fingate-db" } };
// defs is the definitions document of bp-fingate's parameters, which holds the partners.
const defs = (partners: unknown[]): Raw => ({
  profile: "obie-3.1",
  host: "fingate.bank.omani.homes",
  ledger: { target: "dns:///ledger.core:7443", serverName: "ledger.core" },
  partners,
});
const PIN = { sha256: "AbC123", notAfter: "2027-12-01" };
const ISSUED = { client: "registered", clientId: "acme-wallet", clientMessage: "", certificate: "issued", certificateMessage: "", certificatePem: "PEM" };
const DEAD = [
  { id: "d-1", outboxId: "o-9", type: "consent.revoked", clientId: "acme-wallet", attempt: 8, statusCode: 503, at: "2026-12-02T08:00:00Z" },
  { id: "d-2", outboxId: "o-10", type: "payment.settled", clientId: "acme-wallet", attempt: 3, statusCode: null, at: "2026-12-02T08:05:00Z" },
];
const DECISION = "/portal/v1/admin/requests/12/decision";

type Raw = Record<string, unknown>;
function request(over: Raw = {}): Raw {
  return {
    id: 12,
    partnerId: "acme-pay",
    legalName: "Acme Payments LLC",
    application: { application: { id: "wallet" } },
    state: "submitted",
    createdAt: "2026-12-01T09:30:00Z",
    decidedAt: null,
    submittedBy: "dev@acme.omani.homes",
    decidedBy: "",
    entry: ENTRY,
    ...over,
  };
}
const ZETA = (): Raw => request({ id: 13, partnerId: "zeta", legalName: "Zeta Pay", submittedBy: "user-5", entry: GO_ENTRY });
const APPROVED = { state: "approved", decidedBy: "admin@bank.omani.homes", decidedAt: "2026-12-02T10:00:00Z" };
const DECLINED = { state: "declined", decidedBy: "admin@bank.omani.homes", decidedAt: "2026-12-02T10:00:00Z" };
const LOST = (): Response => json(412, { error: "precondition-failed", detail: "the version does not match" });

interface World {
  params: Raw; // the committed document: what Git holds
  version: number;
  lag: boolean; // the read lags the commit: it keeps answering the document as it was first read
  requests: Raw[];
  deliveries: Raw[];
}
type Route = (req: Seen) => Response | undefined;

// bank answers like the portal and, behind its Application route, the platform: every read answers
// its version (ETag), a write without If-Match is refused with 428, one whose If-Match is not the
// committed version with 412, and a commit answers 200 (202 when the read lags) with the new version
// and the committed parameters. A decision is recorded once: another decision is a 409.
function bank(w: Partial<World> = {}, first: Route = () => undefined) {
  const world: World = { params: { bindings: BINDINGS, definitions: defs([OTHER]) }, version: 1, lag: false, requests: [request()], deliveries: [], ...w };
  const stale = { params: structuredClone(world.params), version: world.version };
  const f = fakeFetch((r) => {
    const own = first(r);
    if (own) return own;
    if (r.url === "/portal/v1/admin/config" && r.method === "GET") return json(200, TARGET);
    if (r.url === "/portal/v1/admin/requests" && r.method === "GET") return json(200, { requests: world.requests });
    if (r.url === "/portal/v1/admin/deliveries" && r.method === "GET") return json(200, { deliveries: world.deliveries });
    const decided = /^\/portal\/v1\/admin\/requests\/(\d+)\/decision$/.exec(r.url);
    if (decided && r.method === "POST") {
      const { state } = JSON.parse(String(r.body)) as { state: string };
      const it = world.requests.find((x) => x.id === Number(decided[1]));
      if (!it) return json(404, { error: "no such request" });
      if (it.state !== "submitted" && it.state !== state) return json(409, { error: `the request is already ${String(it.state)}` });
      Object.assign(it, { state, decidedBy: "admin@bank.omani.homes", decidedAt: "2026-12-02T10:00:00Z" });
      return json(200, { id: it.id, state });
    }
    const replayed = /^\/portal\/v1\/admin\/deliveries\/([^/]+)\/replay$/.exec(r.url);
    if (replayed && r.method === "POST") {
      world.deliveries = world.deliveries.filter((d) => d.id !== replayed[1]);
      return json(200, { id: replayed[1], state: "pending" });
    }
    if (r.url === APP && r.method === "GET") {
      const read = world.lag ? stale : world;
      return json(200, { kind: "Application", name: "fingate", namespace: "fingate", parameters: read.params }, { ETag: `"v${read.version}"` });
    }
    if (r.url === APP && r.method === "PUT") {
      const match = r.headers.get("If-Match");
      if (match === null) return json(428, { error: "precondition-required", detail: "a write carries If-Match" });
      if (match !== `"v${world.version}"`) return LOST();
      world.params = (JSON.parse(String(r.body)) as { parameters: Raw }).parameters;
      world.version++;
      return json(world.lag ? 202 : 200, { name: "fingate", parameters: world.params }, { ETag: `"v${world.version}"` });
    }
    return json(404, { error: `no route ${r.method} ${r.url}` });
  });
  return { ...f, world };
}

async function started(w: Partial<World> = {}, first: Route = () => undefined) {
  const b = bank(w, first);
  const admin = createAdmin({ fetch: b.fetch, token: () => "admin-token", redraw: () => undefined });
  await admin.actions.start();
  return { ...b, admin };
}

const buttons = (v: VNode): string[] => findAll(v, (n) => n.tag === "button").map((n) => String(n.props["data-test"]));
const calls = (seen: Seen[], from = 0): string[] => seen.slice(from).map((s) => `${s.method} ${s.url}`);
const puts = (seen: Seen[], from = 0): Seen[] => seen.slice(from).filter((s) => s.method === "PUT");
const sent = (s: Seen | undefined): unknown => JSON.parse(String(s?.body));
const notice = (v: VNode): string => textOf(byTest(v, "admin-notice"));
const AFTER = ["GET /portal/v1/admin/requests", "GET /portal/v1/admin/deliveries"];

test("approve records the decision once, then commits the entry on the committed document with its version", async () => {
  const t = await started();
  expect(buttons(t.admin.view())).toEqual(["admin-refresh", "approve-12", "decline-12"]);
  const from = t.seen.length;
  await t.admin.actions.decide(12, "approved");
  // The commit's answer is the next base: the Application is not read again.
  expect(calls(t.seen, from)).toEqual([`POST ${DECISION}`, `PUT ${APP}`, ...AFTER]);
  expect(sent(t.seen[from])).toEqual({ state: "approved" });
  const put = t.seen[from + 1];
  expect(put.headers.get("If-Match")).toBe('"v1"');
  expect(put.headers.get("Authorization")).toBe("Bearer admin-token");
  expect(sent(put)).toEqual({ parameters: { bindings: BINDINGS, definitions: defs([OTHER, ENTRY]) } });
  const v = t.admin.view();
  expect(notice(v)).toBe("Request 12 is approved and its partner entry is committed to Git.");
  expect(buttons(v)).toEqual(["admin-refresh"]);
  expect(textOf(byTest(v, "admin-request-12"))).toContain("Approved by admin@bank.omani.homes on 2026-12-02.No certificate is issued yet; there is nothing to pin.");
});

test("the platform answers 202 and its read lags the commit: approving A then B commits both", async () => {
  const t = await started({ lag: true, requests: [request(), ZETA()] });
  const from = t.seen.length;
  await t.admin.actions.decide(12, "approved");
  await t.admin.actions.decide(13, "approved");
  expect(puts(t.seen, from).map((p) => p.headers.get("If-Match"))).toEqual(['"v1"', '"v2"']);
  expect(t.world.params).toEqual({ bindings: BINDINGS, definitions: defs([OTHER, ENTRY, GO_ENTRY]) });
  // Each 202 carried the new version and the committed parameters; the lagging read was never a base.
  expect(calls(t.seen, from)).not.toContain(`GET ${APP}`);
  expect(notice(t.admin.view())).toBe("Request 13 is approved and its partner entry is committed to Git.");
});

test("the partner entry the portal's Go side stores is carried to the PUT unchanged", async () => {
  const t = await started({ requests: [ZETA()] });
  const from = t.seen.length;
  await t.admin.actions.decide(13, "approved");
  const [put] = puts(t.seen, from);
  expect(sent(put)).toEqual({ parameters: { bindings: BINDINGS, definitions: defs([OTHER, GO_ENTRY]) } });
  expect(String(put.body)).not.toMatch(/jwksUri|webhook/);
});

test("another writer commits between the read and the PUT: the screen reads again and applies the change once", async () => {
  const t = await started();
  t.world.params = { bindings: BINDINGS, definitions: defs([OTHER, GAMMA]) };
  t.world.version = 2;
  const from = t.seen.length;
  await t.admin.actions.decide(12, "approved");
  expect(calls(t.seen, from)).toEqual([`POST ${DECISION}`, `PUT ${APP}`, `GET ${APP}`, `PUT ${APP}`, ...AFTER]);
  expect(puts(t.seen, from).map((p) => p.headers.get("If-Match"))).toEqual(['"v1"', '"v2"']);
  expect(t.world.params).toEqual({ bindings: BINDINGS, definitions: defs([OTHER, GAMMA, ENTRY]) });
  expect(notice(t.admin.view())).toBe("Request 12 is approved and its partner entry is committed to Git.");
});

test("another writer wins twice: the entry is not committed, what changed is named, and the commit action commits it", async () => {
  const answers: [string, () => Response][] = [
    ["412", LOST],
    ["409 conflict", () => json(409, { error: "conflict", message: "the object has been modified" })],
  ];
  for (const [name, answer] of answers) {
    let lose = true;
    const t = await started({}, (r) => (lose && r.method === "PUT" ? answer() : undefined));
    t.world.params = { bindings: BINDINGS, definitions: defs([OTHER, GAMMA]) };
    t.world.version = 2;
    const from = t.seen.length;
    await t.admin.actions.decide(12, "approved");
    expect(puts(t.seen, from), name).toHaveLength(2);
    expect(t.world.params, name).toEqual({ bindings: BINDINGS, definitions: defs([OTHER, GAMMA]) });
    expect(t.world.requests[0].state, name).toBe("approved");
    const v = t.admin.view();
    expect(notice(v), name).toBe(
      "Request 12 is approved, but its partner entry is not committed: the Application changed since it was read (another writer saved first): partner gamma-pay added.",
    );
    expect(textOf(byTest(v, "admin-request-12")), name).toContain("Approved, but the partner entry is not committed: the application acme-pay.wallet is not in the Application's partners.");
    expect(buttons(v), name).toEqual(["admin-refresh", "commit-12"]);
    lose = false;
    const again = t.seen.length;
    await t.admin.actions.commit(12);
    expect(calls(t.seen, again), name).toEqual([`PUT ${APP}`, ...AFTER]);
    expect(t.world.params, name).toEqual({ bindings: BINDINGS, definitions: defs([OTHER, GAMMA, ENTRY]) });
    expect(notice(t.admin.view()), name).toBe("Request 12 was approved and its partner entry is committed to Git.");
  }
});

test("approve adds the application to a partner already in Git and keeps the partner's own fields", async () => {
  const listed = { id: "acme-pay", legalName: "Acme Payments LLC (as the bank wrote it)", state: "approved", applications: [{ id: "pos", certificates: [] }] };
  const t = await started({ params: { definitions: defs([listed]) } });
  const from = t.seen.length;
  await t.admin.actions.decide(12, "approved");
  expect(sent(puts(t.seen, from)[0])).toEqual({ parameters: { definitions: defs([{ ...listed, applications: [{ id: "pos", certificates: [] }, WALLET] }]) } });
});

test("an entry already in Git: approving only records, declining removes the entry first", async () => {
  const t = await started({ params: { definitions: defs([OTHER, ENTRY]), bindings: BINDINGS } });
  const v = t.admin.view();
  expect(buttons(v)).toEqual(["admin-refresh", "approve-12", "decline-12"]);
  expect(textOf(byTest(v, "admin-request-12"))).toContain(
    "The application acme-pay.wallet is already in Git: approving records the decision; declining removes the entry first, then records the decline.",
  );
  const from = t.seen.length;
  await t.admin.actions.decide(12, "approved");
  expect(calls(t.seen, from)[0]).toBe(`POST ${DECISION}`);
  expect(puts(t.seen, from)).toEqual([]);
  expect(notice(t.admin.view())).toBe("Request 12 is approved; its partner entry was already in Git.");
});

test("decline of a committed entry removes the entry, then records the decline", async () => {
  const t = await started({ params: { definitions: defs([OTHER, ENTRY]), bindings: BINDINGS } });
  const from = t.seen.length;
  await t.admin.actions.decide(12, "declined");
  expect(calls(t.seen, from)).toEqual([`PUT ${APP}`, `POST ${DECISION}`, ...AFTER]);
  expect(t.seen[from].headers.get("If-Match")).toBe('"v1"');
  expect(sent(t.seen[from])).toEqual({ parameters: { definitions: defs([OTHER]), bindings: BINDINGS } });
  expect(sent(t.seen[from + 1])).toEqual({ state: "declined" });
  const v = t.admin.view();
  expect(notice(v)).toBe("The partner entry is removed from Git and request 12 is declined.");
  expect(buttons(v)).toEqual(["admin-refresh"]);
});

test("a removal that is not committed records no decline", async () => {
  const t = await started({ params: { definitions: defs([OTHER, ENTRY]) } }, (r) => (r.method === "PUT" ? json(403, { error: "forbidden", detail: "no role" }) : undefined));
  await t.admin.actions.decide(12, "declined");
  expect(calls(t.seen)).not.toContain(`POST ${DECISION}`);
  expect(t.world.requests[0].state).toBe("submitted");
  expect(notice(t.admin.view())).toBe("Nothing was recorded: the partner entry is not removed: the platform answered HTTP 403 forbidden: no role.");
  // Another writer removed the entry meanwhile: the removal no longer applies, and says so.
  const u = await started({ params: { definitions: defs([OTHER, ENTRY]) } });
  u.world.params = { definitions: defs([OTHER]) };
  u.world.version = 2;
  await u.admin.actions.decide(12, "declined");
  expect(puts(u.seen)).toHaveLength(1);
  expect(calls(u.seen)).not.toContain(`POST ${DECISION}`);
  expect(notice(u.admin.view())).toBe("Nothing was recorded: the partner entry is not removed: the application acme-pay.wallet is no longer in the Application's partners.");
  expect(buttons(u.admin.view())).toEqual(["admin-refresh", "approve-12", "decline-12"]);
  // The removal is committed but the record is refused: the screen says both.
  const w = await started({ params: { definitions: defs([OTHER, ENTRY]) } }, (r) => (r.url === DECISION ? json(409, { error: "the request is already approved" }) : undefined));
  await w.admin.actions.decide(12, "declined");
  expect(w.world.params).toEqual({ definitions: defs([OTHER]) });
  expect(notice(w.admin.view())).toBe("The partner entry is removed from Git, but the decline of request 12 is not recorded: Refused: the request is already approved.");
});

test("declined while the entry is committed: the partner still has access, and one action removes the entry", async () => {
  const t = await started({ params: { definitions: defs([OTHER, ENTRY]), bindings: BINDINGS }, requests: [request(DECLINED)] });
  const v = t.admin.view();
  expect(buttons(v)).toEqual(["admin-refresh", "remove-12"]);
  expect(textOf(byTest(v, "remove-12"))).toBe("Remove the partner entry");
  expect(textOf(byTest(v, "admin-request-12"))).toContain(
    "Declined by admin@bank.omani.homes on 2026-12-02.Declined, but the partner STILL HAS ACCESS: the application acme-pay.wallet is in the Application's partners in Git.",
  );
  const from = t.seen.length;
  await t.admin.actions.remove(12);
  expect(calls(t.seen, from)).toEqual([`PUT ${APP}`, ...AFTER]);
  expect(t.seen[from].headers.get("If-Match")).toBe('"v1"');
  expect(sent(t.seen[from])).toEqual({ parameters: { definitions: defs([OTHER]), bindings: BINDINGS } });
  const after = t.admin.view();
  expect(notice(after)).toBe("The application acme-pay.wallet is removed from the Application's partners in Git; its access ends once the commit is applied.");
  expect(buttons(after)).toEqual(["admin-refresh"]);
});

test("decline records without a commit when Git holds no entry", async () => {
  const t = await started();
  const from = t.seen.length;
  await t.admin.actions.decide(12, "declined");
  expect(calls(t.seen, from)).toEqual([`POST ${DECISION}`, `GET ${APP}`, ...AFTER]);
  expect(sent(t.seen[from])).toEqual({ state: "declined" });
  expect(notice(t.admin.view())).toBe("Request 12 is declined.");
  expect(buttons(t.admin.view())).toEqual(["admin-refresh"]);
});

// The combination table: where a request stands × what is known of the Application → the actions.
// A failed read of the Application is unknown: it offers nothing, never "not in Git".
test("the combination table of request state, Application reading and Git", () => {
  const read = (partners: unknown): Loaded => ({ parameters: { definitions: { partners } }, etag: '"v1"' });
  const pinned = { ...ENTRY, applications: [{ ...WALLET, certificates: [{ sha256: "AbC123", notAfter: "2027-12-01" }] }] };
  const access = "Declined, but the partner STILL HAS ACCESS: the application acme-pay.wallet is in the Application's partners in Git.";
  const rows: [string, Raw, Loaded | null, string, string[], string][] = [
    ["submitted, entry, not in Git", {}, read([OTHER]), "", ["approve", "decline"], "Sent by dev@acme.omani.homes on 2026-12-01; waiting for the bank's decision."],
    ["submitted, no entry, not in Git", { entry: undefined, problem: "the stored request has no application" }, read([OTHER]), "", ["decline"], "The stored request has a problem: the stored request has no application."],
    ["submitted, in Git", {}, read([ENTRY]), "", ["approve", "decline"], "The application acme-pay.wallet is already in Git"],
    ["submitted, Application not read yet", {}, null, "", [], "Reading the Application from the platform."],
    ["submitted, Application unknown", {}, null, "the Application cannot be read from the platform: Refused.", [], "No action is offered: the Application cannot be read from the platform: Refused."],
    ["submitted, partners unknown", {}, read({ "acme-pay": ENTRY }), "", [], "No action is offered: the Application's partners are not a list."],
    ["submitted, partners outside definitions", {}, { parameters: { partners: [ENTRY] }, etag: '"v1"' }, "", [], "No action is offered: the Application's parameters hold no definitions."],
    ["approved, pin not pinned", { ...APPROVED, pin: PIN, registrar: ISSUED }, read([ENTRY]), "", ["pin"], "The issued certificate AbC123, valid until 2027-12-01, is not pinned yet."],
    ["approved, pin pinned", { ...APPROVED, pin: PIN, registrar: ISSUED }, read([pinned]), "", [], "The issued certificate AbC123 is pinned."],
    ["approved, no certificate", APPROVED, read([ENTRY]), "", [], "No certificate is issued yet; there is nothing to pin."],
    ["approved, entry not committed", { ...APPROVED, pin: PIN }, read([OTHER]), "", ["commit"], "Approved, but the partner entry is not committed: the application acme-pay.wallet is not in the Application's partners."],
    ["approved, no entry, not in Git", { ...APPROVED, pin: PIN, entry: undefined }, read([OTHER]), "", [], "The application acme-pay.wallet is not in the Application's partners, so nothing can be pinned."],
    ["approved, Application unknown", { ...APPROVED, pin: PIN }, null, "the Application cannot be read.", [], "No action is offered: the Application cannot be read."],
    ["declined, in Git", DECLINED, read([ENTRY]), "", ["remove"], `Declined by admin@bank.omani.homes on 2026-12-02. | ${access}`],
    ["declined, certificate issued, in Git, not pinned", { ...DECLINED, pin: PIN, registrar: ISSUED }, read([ENTRY]), "", ["remove"], access],
    ["declined, not in Git", DECLINED, read([OTHER]), "", [], "Declined by admin@bank.omani.homes on 2026-12-02."],
    ["declined, Application unknown", { state: "declined", decidedBy: "", decidedAt: "2026-12-01T12:00:00Z" }, null, "the Application cannot be read.", [], "Declined by an unnamed user on 2026-12-01. | No action is offered: the Application cannot be read."],
  ];
  for (const [name, over, app, appError, actions, line] of rows) {
    const r = request(over) as unknown as AdminRequest;
    const st = standingOf(r, app, appError);
    expect(st.actions, name).toEqual(actions);
    expect(st.lines.map((l) => l.text).join(" | "), name).toContain(line);
  }
});

test("a commit the platform refuses after the record says so, and leaves the commit action", async () => {
  const rows: [() => Response, string][] = [
    [() => json(403, { error: "forbidden", detail: "the token holds no role on the Application" }), "the platform answered HTTP 403 forbidden: the token holds no role on the Application."],
    [() => json(409, { error: "invalid", detail: "partner acme-pay is listed twice" }), "the platform answered HTTP 409 invalid: partner acme-pay is listed twice."],
    [
      () => json(422, { error: "schema-invalid", message: "definitions.partners.1.applications.0.webhook does not match ^https://" }),
      "the platform answered HTTP 422 schema-invalid: definitions.partners.1.applications.0.webhook does not match ^https://.",
    ],
    [() => new Response("bad gateway", { status: 502 }), "the platform answered HTTP 502."],
  ];
  for (const [answer, why] of rows) {
    const t = await started({}, (r) => (r.method === "PUT" ? answer() : undefined));
    await t.admin.actions.decide(12, "approved");
    expect(notice(t.admin.view())).toBe(`Request 12 is approved, but its partner entry is not committed: ${why}`);
    expect(puts(t.seen)).toHaveLength(1);
    expect(t.world.params).toEqual({ bindings: BINDINGS, definitions: defs([OTHER]) });
    expect(t.world.requests[0].state).toBe("approved");
    expect(buttons(t.admin.view())).toEqual(["admin-refresh", "commit-12"]);
  }
});

test("a decision that is not recorded commits nothing; 'already declined' says so plainly", async () => {
  let failed = 0;
  const t = await started({}, (r) => (r.url === DECISION && failed++ === 0 ? json(500, { error: "the database refused the update" }) : undefined));
  await t.admin.actions.decide(12, "approved");
  expect(puts(t.seen)).toEqual([]);
  expect(t.world.requests[0].state).toBe("submitted");
  expect(notice(t.admin.view())).toBe("Nothing was committed: the decision is not recorded: Refused: the database refused the update.");
  expect(buttons(t.admin.view())).toEqual(["admin-refresh", "approve-12", "decline-12"]);
  await t.admin.actions.decide(12, "approved");
  expect(puts(t.seen)).toHaveLength(1);
  expect(notice(t.admin.view())).toBe("Request 12 is approved and its partner entry is committed to Git.");
  // Another admin declined the request after the screen read it.
  const u = await started();
  u.world.requests[0].state = "declined";
  const from = u.seen.length;
  await u.admin.actions.decide(12, "approved");
  expect(calls(u.seen, from)).toEqual([`POST ${DECISION}`, `GET ${APP}`, ...AFTER]);
  expect(u.world.params).toEqual({ bindings: BINDINGS, definitions: defs([OTHER]) });
  const line = notice(u.admin.view());
  expect(line).toBe("Nothing was committed: request 12 cannot be approved, because the request is already declined.");
  expect(line.toLowerCase()).not.toContain("approve again");
});

test("a refused decline without a commit says the decline is not recorded", async () => {
  const t = await started({}, (r) => (r.url === DECISION ? json(409, { error: "the request is already approved" }) : undefined));
  await t.admin.actions.decide(12, "declined");
  expect(notice(t.admin.view())).toBe("The decline of request 12 is not recorded: Refused: the request is already approved.");
});

test("pin adds the issued certificate to the application's certificates", async () => {
  const old = { sha256: "0ld", notAfter: "2026-01-01" };
  const inGit = { ...ENTRY, applications: [{ ...WALLET, certificates: [old] }] };
  const t = await started({ params: { definitions: defs([OTHER, inGit]), bindings: BINDINGS }, requests: [request({ ...APPROVED, pin: PIN, registrar: ISSUED })] });
  expect(buttons(t.admin.view())).toEqual(["admin-refresh", "pin-12"]);
  const from = t.seen.length;
  await t.admin.actions.pin(12);
  expect(calls(t.seen, from)).toEqual([`PUT ${APP}`, ...AFTER]);
  expect(t.seen[from].headers.get("If-Match")).toBe('"v1"');
  expect(sent(t.seen[from])).toEqual({
    parameters: { definitions: defs([OTHER, { ...ENTRY, applications: [{ ...WALLET, certificates: [old, { sha256: "AbC123", notAfter: "2027-12-01" }] }] }]), bindings: BINDINGS },
  });
  const v = t.admin.view();
  expect(notice(v)).toBe("The certificate AbC123 is pinned to acme-pay.wallet.");
  expect(textOf(byTest(v, "admin-request-12"))).toContain("The issued certificate AbC123 is pinned.");
  expect(buttons(v)).toEqual(["admin-refresh"]);
});

test("a pin that meets a 412 or a 409: applied once more on the new document, or nothing is pinned", async () => {
  const pinned = (others: unknown[]): Raw => ({ definitions: defs([{ ...ENTRY, applications: [{ ...WALLET, certificates: [PIN] }] }, ...others]) });
  const t = await started({ params: { definitions: defs([ENTRY]) }, requests: [request({ ...APPROVED, pin: PIN, registrar: ISSUED })] });
  t.world.params = { definitions: defs([ENTRY, GAMMA]) };
  t.world.version = 2;
  await t.admin.actions.pin(12);
  expect(puts(t.seen).map((p) => p.headers.get("If-Match"))).toEqual(['"v1"', '"v2"']);
  expect(t.world.params).toEqual(pinned([GAMMA]));
  const rows: [() => Response, number, string][] = [
    [() => json(403, { error: "forbidden", detail: "no role" }), 1, "Nothing was pinned: the platform answered HTTP 403 forbidden: no role."],
    [() => json(409, { error: "conflict", message: "the object has been modified" }), 2, "Nothing was pinned: the Application changed since it was read (another writer saved first)."],
    [LOST, 2, "Nothing was pinned: the Application changed since it was read (another writer saved first)."],
  ];
  for (const [answer, sends, line] of rows) {
    const u = await started({ params: { definitions: defs([ENTRY]) }, requests: [request({ ...APPROVED, pin: PIN, registrar: ISSUED })] }, (r) =>
      r.method === "PUT" ? answer() : undefined,
    );
    await u.admin.actions.pin(12);
    expect(puts(u.seen), line).toHaveLength(sends);
    expect(notice(u.admin.view())).toBe(line);
    expect(u.world.params).toEqual({ definitions: defs([ENTRY]) });
    expect(buttons(u.admin.view())).toEqual(["admin-refresh", "pin-12"]);
  }
});

test("no definitions, no committed document or a refused read: nothing is offered", async () => {
  const rows: [Partial<World>, Route, string][] = [
    [{ params: { partners: [OTHER], bindings: BINDINGS } }, () => undefined, "the Application's parameters hold no definitions"],
    [
      {},
      (r) => (r.url === APP ? json(200, { name: "fingate" }, { ETag: '"v1"' }) : undefined),
      "the Application cannot be read from the platform: the Application route answered without the committed parameters and their version, so nothing can be saved",
    ],
    [
      {},
      (r) => (r.url === APP ? json(200, { name: "fingate", parameters: { definitions: defs([OTHER]) } }) : undefined),
      "the Application cannot be read from the platform: the Application route answered without the committed parameters and their version, so nothing can be saved",
    ],
    [
      {},
      (r) => (r.url === APP ? json(404, { error: "application-not-found", detail: "the Application fingate is not in Git" }) : undefined),
      "the Application cannot be read from the platform: the platform answered HTTP 404 application-not-found: the Application fingate is not in Git",
    ],
  ];
  for (const [w, first, why] of rows) {
    const t = await started(w, first);
    const v = t.admin.view();
    expect(buttons(v)).toEqual(["admin-refresh"]);
    expect(textOf(byTest(v, "admin-request-12"))).toContain(`No action is offered: ${why}.`);
    const from = t.seen.length;
    await t.admin.actions.decide(12, "approved");
    await t.admin.actions.decide(12, "declined");
    expect(calls(t.seen, from)).toEqual([]);
  }
});

test("a refused read after a good one forgets the Application read before", async () => {
  let refuse = false;
  const t = await started({}, (r) => (refuse && r.url === APP ? json(502, { error: "bad-gateway", detail: "the platform is restarting" }) : undefined));
  expect(buttons(t.admin.view())).toEqual(["admin-refresh", "approve-12", "decline-12"]);
  refuse = true;
  await t.admin.actions.reload();
  const v = t.admin.view();
  expect(buttons(v)).toEqual(["admin-refresh"]);
  expect(textOf(byTest(v, "admin-request-12"))).toContain(
    "No action is offered: the Application cannot be read from the platform: the platform answered HTTP 502 bad-gateway: the platform is restarting.",
  );
});

test("a second click while an action is under way does nothing", async () => {
  const t = await started({ deliveries: structuredClone(DEAD) });
  const first = t.admin.actions.decide(12, "approved");
  expect(byTest(t.admin.view(), "approve-12").props.disabled).toBe(true);
  expect(byTest(t.admin.view(), "admin-refresh").props.disabled).toBe(true);
  await Promise.all([first, t.admin.actions.decide(12, "approved"), t.admin.actions.decide(12, "declined"), t.admin.actions.replay("d-1")]);
  expect(calls(t.seen).filter((c) => !c.startsWith("GET"))).toEqual([`POST ${DECISION}`, `PUT ${APP}`]);
  expect(t.admin.state.busy).toBe("");
});

test("replay sends a dead delivery again", async () => {
  const t = await started({ deliveries: structuredClone(DEAD) });
  const v = t.admin.view();
  expect(textOf(byTest(v, "delivery-d-1"))).toBe("Delivery d-1: consent.revoked to client acme-wallet; attempt 8 was answered HTTP 503 at 2026-12-02T08:00:00Z.Send again");
  expect(textOf(byTest(v, "delivery-d-2"))).toContain("attempt 3 got no answer at 2026-12-02T08:05:00Z.");
  const from = t.seen.length;
  await t.admin.actions.replay("d-1");
  expect(calls(t.seen, from)[0]).toBe("POST /portal/v1/admin/deliveries/d-1/replay");
  const after = t.admin.view();
  expect(notice(after)).toBe("Delivery d-1 is sent again.");
  expect(findAll(after, (n) => n.props["data-test"] === "delivery-d-1")).toEqual([]);
  expect(buttons(after)).toContain("replay-d-2");
  await t.admin.actions.replay("d-9");
  expect(calls(t.seen).filter((c) => c.includes("d-9"))).toEqual([]);
});

test("a refused replay says why", async () => {
  const t = await started({ deliveries: structuredClone(DEAD) }, (r) => (r.url.endsWith("/replay") ? json(404, { error: "no dead delivery d-1" }) : undefined));
  await t.admin.actions.replay("d-1");
  expect(notice(t.admin.view())).toBe("Delivery d-1 is not sent again: Refused: no dead delivery d-1.");
});

test("an unreadable list is a sentence, never an empty list", async () => {
  const log = "the delivery log does not exist yet: the relay that keeps it is not installed";
  const t = await started({}, (r) =>
    r.url === "/portal/v1/admin/deliveries" ? json(503, { error: log }) : r.url === "/portal/v1/admin/requests" ? json(500, { error: "the database is unreachable" }) : undefined,
  );
  const v = t.admin.view();
  expect(textOf(byTest(v, "deliveries-error"))).toBe(`The delivery log cannot be read: Refused: ${log}`);
  expect(textOf(byTest(v, "admin-requests-error"))).toBe("The requests cannot be read: Refused: the database is unreachable");
  expect(findAll(v, (n) => n.props["data-test"] === "no-dead-deliveries" || n.props["data-test"] === "admin-no-requests")).toEqual([]);
  const empty = await started({ requests: [] });
  expect(textOf(byTest(empty.admin.view(), "no-dead-deliveries"))).toBe("No delivery is dead: the relay delivered every event or is still trying.");
  expect(textOf(byTest(empty.admin.view(), "admin-no-requests"))).toBe("No developer has sent a request yet.");
});

test("the gate: a user without a bank-admin role or with an expired sign-in reads nothing more, and the next start reads again", async () => {
  const rows: [number, string][] = [
    [403, "The bank-admin screens cannot start: Your account holds none of the bank-admin roles (application-admin, catalyst-admin, catalyst-owner) of the open-banking realm."],
    [401, "The bank-admin screens cannot start: Your sign-in is no longer accepted; press Sign in again."],
  ];
  for (const [status, line] of rows) {
    let refuse = true;
    const t = await started({}, (r) => (refuse && r.url.startsWith("/portal/v1/admin/") ? json(status, { error: "refused" }) : undefined));
    expect(textOf(byTest(t.admin.view(), "admin-error"))).toBe(line);
    expect(calls(t.seen)).toEqual(["GET /portal/v1/admin/config"]);
    refuse = false;
    await t.admin.actions.start();
    expect(calls(t.seen)[1]).toBe("GET /portal/v1/admin/config");
    expect(findAll(t.admin.view(), (n) => n.props["data-test"] === "admin-error")).toEqual([]);
    expect(buttons(t.admin.view())).toEqual(["admin-refresh", "approve-12", "decline-12"]);
  }
});

test("a first read of the configuration that failed offers Try again, which reads it again", async () => {
  let down = true;
  const t = await started({}, (r) => {
    if (down && r.url === "/portal/v1/admin/config") throw new TypeError("Failed to fetch");
    return undefined;
  });
  const v = t.admin.view();
  expect(textOf(byTest(v, "admin-error"))).toBe("The bank-admin screens cannot start: Failed to fetch");
  expect(buttons(v)).toEqual(["admin-retry"]);
  down = false;
  (byTest(v, "admin-retry").props.onclick as Handler)({} as Event);
  await t.admin.actions.start();
  expect(calls(t.seen).filter((c) => c === "GET /portal/v1/admin/config")).toHaveLength(2);
  expect(buttons(t.admin.view())).toEqual(["admin-refresh", "approve-12", "decline-12"]);
});

test("the bank-admin tab reads nothing until it is shown, and starts once", async () => {
  const b = bank({}, (r) =>
    r.url === "/portal/v1/catalogue" ? json(200, catalogue()) : r.url === "/portal/v1/requests" ? json(200, { requests: [] }) : undefined,
  );
  const app = createApp({ fetch: b.fetch, token: () => "admin-token", cfg: CFG, redraw: () => undefined, signIn: () => undefined });
  await app.actions.start();
  expect(calls(b.seen)).toEqual(["GET /portal/v1/catalogue", "GET /portal/v1/requests"]);
  expect(textOf(byTest(app.view(), "tab-admin"))).toBe("Bank admin");
  app.actions.show("admin");
  expect(calls(b.seen, 2)).toEqual(["GET /portal/v1/admin/config"]);
  app.actions.show("catalogue");
  app.actions.show("admin");
  await app.admin.actions.start();
  expect(calls(b.seen, 2).filter((c) => c === "GET /portal/v1/admin/config")).toEqual(["GET /portal/v1/admin/config"]);
  expect(buttons(byTest(app.view(), "admin"))).toEqual(["admin-refresh", "approve-12", "decline-12"]);
});

test("save sends bindings exactly as read, carries If-Match and returns the answer's committed document", async () => {
  const f = fakeFetch((r) => json(200, { parameters: (JSON.parse(String(r.body)) as { parameters: Raw }).parameters }, { ETag: '"v4"' }));
  const kept = await save(f.fetch, () => "tok", { parameters: { definitions: defs([]), bindings: BINDINGS }, etag: '"v3"' }, (p) => ({ ...p, bindings: { database: { secret: "other" } } }));
  await save(f.fetch, () => "tok", { parameters: { definitions: defs([]) }, etag: '"v3"' }, (p) => ({ ...p, bindings: { database: { secret: "added" } } }));
  expect(calls(f.seen)).toEqual([`PUT ${APP}`, `PUT ${APP}`]);
  expect(f.seen[0].headers.get("If-Match")).toBe('"v3"');
  expect(sent(f.seen[0])).toEqual({ parameters: { definitions: defs([]), bindings: BINDINGS } });
  expect(sent(f.seen[1])).toEqual({ parameters: { definitions: defs([]) } });
  expect(kept).toEqual({ parameters: { definitions: defs([]), bindings: BINDINGS }, etag: '"v4"' });
  // An answer without the committed document (a change that changed nothing) is followed by the committed read.
  const g = fakeFetch((r) => (r.method === "PUT" ? json(200, {}) : json(200, { parameters: { definitions: defs([]) } }, { ETag: '"v5"' })));
  expect(await save(g.fetch, () => "tok", { parameters: { definitions: defs([]) }, etag: '"v5"' }, (p) => p)).toEqual({ parameters: { definitions: defs([]) }, etag: '"v5"' });
  expect(calls(g.seen)).toEqual([`PUT ${APP}`, `GET ${APP}`]);
});

test("changes names each partner by its id and every other key by name", () => {
  const a = { id: "a" };
  const b = { id: "b", state: "approved" };
  const before = { bindings: 1, definitions: { host: "h", partners: [a, b], products: ["x"] } };
  const after = { bindings: 2, definitions: { host: "h", partners: [{ ...b, state: "suspended" }, { id: "c" }], products: ["y"] } };
  expect(changes(before, after)).toEqual(["bindings changed", "partner a removed", "partner b changed", "partner c added", "definitions.products changed"]);
});
