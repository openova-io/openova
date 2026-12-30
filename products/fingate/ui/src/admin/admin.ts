// The bank-admin screens: the developers' requests with the decision on each, the pin of an issued
// certificate, and the deliveries the relay gave up on. Every change of the Application is made on
// its committed document (application.ts) with the admin's own token. Approving records the
// decision once, then commits the partner entry. Declining a request whose entry is committed
// removes the entry first and records the decline only once the removal is committed. A declined
// request whose entry is still committed is shown as such: the partner still has access, and one
// action removes the entry. A read that fails leaves its sentence on the screen and offers no
// action that depends on it; nothing waits without saying what it waits for.

import { h, type VNode } from "../dom.js";
import { ApiError, callJSON, describe, type Fetch } from "../http.js";
import { parseRequests, type Request } from "../status.js";
import { load, save, type Loaded, type Params } from "./application.js";

export interface Pin {
  sha256: string;
  notAfter: string;
}
// Partner and PartnerApp are entries of the definitions document as the Application holds them.
export interface Partner {
  id?: unknown;
  applications?: unknown;
  [k: string]: unknown;
}
interface PartnerApp {
  id?: unknown;
  certificates?: unknown;
  [k: string]: unknown;
}
export interface AdminRequest extends Request {
  submittedBy: string;
  decidedBy: string;
  entry?: Partner; // the partner entry an approval commits
  pin?: Pin; // the issued certificate an approved request may pin
  problem?: string; // why the entry or the pin cannot be shown
}
export interface Delivery {
  id: string;
  outboxId: string;
  type: string;
  clientId: string;
  attempt: number;
  statusCode: number | null; // null: the last attempt got no answer
  at: string;
}

// Target names the Application the portal forwards to: the platform, the Sovereign, the Application and its namespace.
export interface Target {
  platformUrl: string;
  sovereign: string;
  application: string;
  namespace: string;
}

export interface Line {
  text: string;
  tone: "good" | "error" | "hint";
}
export type Action = "approve" | "decline" | "pin" | "remove" | "commit";

export interface AdminDeps {
  fetch: Fetch;
  token: () => string;
  redraw: () => void;
}

export interface AdminState {
  target: Target | null;
  targetError: string;
  requests: AdminRequest[] | null;
  requestsError: string;
  app: Loaded | null; // the committed document: the base of the next change
  appError: string;
  deliveries: Delivery[] | null;
  deliveriesError: string;
  busy: string; // the action under way, "" when none
  notice: Line | null; // what the last action did
}

export interface AdminActions {
  start: () => Promise<void>;
  reload: () => Promise<void>;
  decide: (id: number, state: "approved" | "declined") => Promise<void>;
  remove: (id: number) => Promise<void>;
  commit: (id: number) => Promise<void>;
  pin: (id: number) => Promise<void>;
  replay: (id: string) => Promise<void>;
}

const day = (iso: string | null): string => (iso ?? "").slice(0, 10);
const appIdOf = (r: Request): string => r.application?.application?.id ?? "";

// definitionsOf reads the definitions document the parameters must hold (blueprint.yaml requires it).
function definitionsOf(p: Params): Params {
  const d = p.definitions;
  if (d === undefined || d === null) throw new Error("the Application's parameters hold no definitions");
  if (typeof d !== "object" || Array.isArray(d)) throw new Error("the Application's definitions are not a document");
  return d as Params;
}

// partnersOf reads definitions.partners; a list that is not one is not taken as empty.
function partnersOf(p: Params): Partner[] {
  const partners = definitionsOf(p).partners;
  if (partners === undefined || partners === null) return [];
  if (!Array.isArray(partners)) throw new Error("the Application's partners are not a list");
  return partners as Partner[];
}

const listOf = <T>(v: unknown): T[] => (Array.isArray(v) ? (v as T[]) : []);

function applicationIn(p: Params, partnerId: string, appId: string): PartnerApp | null {
  const partner = partnersOf(p).find((x) => x?.id === partnerId);
  return listOf<PartnerApp>(partner?.applications).find((a) => a?.id === appId) ?? null;
}

const withPartners = (p: Params, partners: Partner[]): Params => ({ ...p, definitions: { ...definitionsOf(p), partners } });

// withEntry adds the request's partner entry to definitions.partners; a partner already listed
// keeps its own fields and gains the application. An application already listed is not added twice.
export function withEntry(p: Params, entry: Partner): Params {
  const partners = [...partnersOf(p)];
  const i = partners.findIndex((x) => x?.id === entry.id);
  if (i < 0) return withPartners(p, [...partners, entry]);
  const have = listOf<PartnerApp>(partners[i].applications);
  const adding = listOf<PartnerApp>(entry.applications);
  const twice = adding.find((a) => have.some((b) => b?.id === a?.id));
  if (twice) throw new Error(`the application ${String(entry.id)}.${String(twice.id)} is already in the Application's partners`);
  partners[i] = { ...partners[i], applications: [...have, ...adding] };
  return withPartners(p, partners);
}

// withoutEntry removes the application from its partner in definitions.partners, and the partner
// with it when no application is left.
export function withoutEntry(p: Params, partnerId: string, appId: string): Params {
  if (!applicationIn(p, partnerId, appId)) throw new Error(`the application ${partnerId}.${appId} is no longer in the Application's partners`);
  const partners = partnersOf(p).flatMap((x) => {
    if (x?.id !== partnerId) return [x];
    const applications = listOf<PartnerApp>(x.applications).filter((a) => a?.id !== appId);
    return applications.length > 0 ? [{ ...x, applications }] : [];
  });
  return withPartners(p, partners);
}

// withPin adds the issued certificate to the application's certificates.
export function withPin(p: Params, partnerId: string, appId: string, pin: Pin): Params {
  const app = applicationIn(p, partnerId, appId);
  if (!app) throw new Error(`the application ${partnerId}.${appId} is no longer in the Application's partners`);
  const certificates = listOf<{ sha256?: unknown } | null>(app.certificates);
  if (certificates.some((c) => c?.sha256 === pin.sha256)) throw new Error(`the certificate ${pin.sha256} is already pinned to ${partnerId}.${appId}`);
  app.certificates = [...certificates, { sha256: pin.sha256, notAfter: pin.notAfter }];
  return p;
}

// standingOf says where a request stands and which actions the screen offers on it. An action is
// offered only when the Application was read: a failed read is unknown, never "not in Git".
export function standingOf(r: AdminRequest, app: Loaded | null, appError: string): { lines: Line[]; actions: Action[] } {
  const lines: Line[] = [];
  const by = (who: string, at: string | null): string => `${who !== "" ? who : "an unnamed user"} on ${day(at)}`;
  if (r.state === "submitted") lines.push({ text: `Sent by ${by(r.submittedBy, r.createdAt)}; waiting for the bank's decision.`, tone: "hint" });
  else if (r.state === "approved") lines.push({ text: `Approved by ${by(r.decidedBy, r.decidedAt)}.`, tone: "good" });
  else lines.push({ text: `Declined by ${by(r.decidedBy, r.decidedAt)}.`, tone: "error" });
  if (r.problem) lines.push({ text: `The stored request has a problem: ${r.problem}.`, tone: "error" });
  if (!app) {
    lines.push(appError !== "" ? { text: `No action is offered: ${appError}`, tone: "error" } : { text: "Reading the Application from the platform.", tone: "hint" });
    return { lines, actions: [] };
  }
  let inGit: PartnerApp | null;
  try {
    inGit = applicationIn(app.parameters, r.partnerId, appIdOf(r));
  } catch (err) {
    lines.push({ text: `No action is offered: ${describe(err)}.`, tone: "error" });
    return { lines, actions: [] };
  }
  const where = `${r.partnerId}.${appIdOf(r)}`;
  if (r.state === "declined") {
    if (!inGit) return { lines, actions: [] };
    lines.push({ text: `Declined, but the partner STILL HAS ACCESS: the application ${where} is in the Application's partners in Git.`, tone: "error" });
    return { lines, actions: ["remove"] };
  }
  if (r.state === "submitted") {
    if (inGit) {
      lines.push({ text: `The application ${where} is already in Git: approving records the decision; declining removes the entry first, then records the decline.`, tone: "hint" });
      return { lines, actions: ["approve", "decline"] };
    }
    return { lines, actions: r.entry ? ["approve", "decline"] : ["decline"] };
  }
  if (!inGit) {
    if (r.entry) {
      lines.push({ text: `Approved, but the partner entry is not committed: the application ${where} is not in the Application's partners.`, tone: "error" });
      return { lines, actions: ["commit"] };
    }
    lines.push({ text: `The application ${where} is not in the Application's partners, so nothing can be pinned.`, tone: "error" });
    return { lines, actions: [] };
  }
  const pin = r.pin;
  if (!pin) {
    if (r.registrar?.certificate !== "issued") lines.push({ text: "No certificate is issued yet; there is nothing to pin.", tone: "hint" });
    return { lines, actions: [] };
  }
  if (listOf<{ sha256?: unknown } | null>(inGit.certificates).some((c) => c?.sha256 === pin.sha256)) {
    lines.push({ text: `The issued certificate ${pin.sha256} is pinned.`, tone: "good" });
    return { lines, actions: [] };
  }
  lines.push({ text: `The issued certificate ${pin.sha256}, valid until ${pin.notAfter}, is not pinned yet.`, tone: "hint" });
  return { lines, actions: ["pin"] };
}

function parseTarget(raw: unknown): Target {
  const t = raw as Partial<Target> | null;
  for (const k of ["platformUrl", "sovereign", "application", "namespace"] as const) {
    if (typeof t?.[k] !== "string" || t[k] === "") throw new Error("the portal's answer names no Application");
  }
  return t as Target;
}

function parseDeliveries(raw: unknown): Delivery[] {
  const list = (raw as { deliveries?: unknown } | null)?.deliveries;
  if (!Array.isArray(list)) throw new Error("the portal's answer lists no deliveries");
  for (const d of list as Delivery[]) {
    if (typeof d?.id !== "string" || typeof d.attempt !== "number" || typeof d.at !== "string") {
      throw new Error("the portal's answer holds a delivery that is not readable");
    }
  }
  return list as Delivery[];
}

// lineOf is what a refused call to the portal says.
function lineOf(err: unknown): string {
  if (err instanceof ApiError && err.status === 401) return "Your sign-in is no longer accepted; press Sign in again.";
  if (err instanceof ApiError && err.status === 403) {
    return "Your account holds none of the bank-admin roles (application-admin, catalyst-admin, catalyst-owner) of the open-banking realm.";
  }
  return describe(err);
}

// Done is what an action did and the committed document a save answered (null: none, read it again).
type Done = [Line, Loaded | null];

export function createAdmin(deps: AdminDeps): { state: AdminState; actions: AdminActions; view: () => VNode } {
  const s: AdminState = {
    target: null,
    targetError: "",
    requests: null,
    requestsError: "",
    app: null,
    appError: "",
    deliveries: null,
    deliveriesError: "",
    busy: "",
    notice: null,
  };
  const api = <T>(url: string, init?: RequestInit): Promise<T> => callJSON<T>(deps.fetch, deps.token, url, init);
  const post = (url: string, body?: unknown): Promise<unknown> =>
    api(url, { method: "POST", headers: { "Content-Type": "application/json" }, body: body === undefined ? undefined : JSON.stringify(body) });
  const record = (r: AdminRequest, state: "approved" | "declined"): Promise<unknown> => post(`/portal/v1/admin/requests/${r.id}/decision`, { state });
  let started: Promise<void> | null = null;

  async function loadTarget(): Promise<void> {
    s.targetError = "";
    try {
      s.target = parseTarget(await api<unknown>("/portal/v1/admin/config"));
    } catch (err) {
      s.targetError = `The bank-admin screens cannot start: ${lineOf(err)}`;
    }
  }
  async function loadApp(): Promise<void> {
    s.appError = "";
    try {
      s.app = await load(deps.fetch, deps.token);
    } catch (err) {
      s.app = null;
      s.appError = `the Application cannot be read from the platform: ${describe(err)}.`;
    }
    deps.redraw();
  }
  async function loadRequests(): Promise<void> {
    s.requestsError = "";
    try {
      s.requests = parseRequests(await api<unknown>("/portal/v1/admin/requests")) as AdminRequest[];
    } catch (err) {
      s.requests = null;
      s.requestsError = `The requests cannot be read: ${lineOf(err)}`;
    }
    deps.redraw();
  }
  async function loadDeliveries(): Promise<void> {
    s.deliveriesError = "";
    try {
      s.deliveries = parseDeliveries(await api<unknown>("/portal/v1/admin/deliveries"));
    } catch (err) {
      s.deliveries = null;
      s.deliveriesError = `The delivery log cannot be read: ${lineOf(err)}`;
    }
    deps.redraw();
  }

  // offered returns the request when the screen offers the action on it and no other action is under way.
  function offered(id: number, act: Action): AdminRequest | null {
    const r = s.requests?.find((x) => x.id === id);
    if (!r || s.busy !== "" || !standingOf(r, s.app, s.appError).actions.includes(act)) return null;
    return r;
  }
  function begin(key: string, text: string): void {
    s.busy = key;
    s.notice = { text, tone: "hint" };
    deps.redraw();
  }
  // end shows what the action did and reads the requests and deliveries again. The committed
  // document a save answered is the next base; the Application is read again only without one.
  async function end([notice, base]: Done): Promise<void> {
    s.busy = "";
    s.notice = notice;
    if (base) {
      s.app = base;
      s.appError = "";
    }
    deps.redraw();
    await Promise.all([base ? null : loadApp(), loadRequests(), loadDeliveries()]);
  }

  // commitEntry commits the partner entry of an approved request.
  async function commitEntry(r: AdminRequest, app: Loaded, done: string): Promise<Done> {
    const entry = r.entry;
    if (!entry) return [{ text: `${done}, but the stored request holds no partner entry to commit.`, tone: "error" }, null];
    try {
      const base = await save(deps.fetch, deps.token, app, (p) => withEntry(p, entry));
      return [{ text: `${done} and its partner entry is committed to Git.`, tone: "good" }, base];
    } catch (err) {
      return [{ text: `${done}, but its partner entry is not committed: ${describe(err)}.`, tone: "error" }, null];
    }
  }
  // approve records the decision once, then commits the partner entry Git does not hold yet.
  async function approve(r: AdminRequest, app: Loaded): Promise<Done> {
    try {
      await record(r, "approved");
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        return [{ text: `Nothing was committed: request ${r.id} cannot be approved, because ${err.sentence}.`, tone: "error" }, null];
      }
      return [{ text: `Nothing was committed: the decision is not recorded: ${lineOf(err)}.`, tone: "error" }, null];
    }
    if (applicationIn(app.parameters, r.partnerId, appIdOf(r))) return [{ text: `Request ${r.id} is approved; its partner entry was already in Git.`, tone: "good" }, null];
    return commitEntry(r, app, `Request ${r.id} is approved`);
  }
  // decline removes a committed partner entry first and records the decline only once the removal is committed.
  async function decline(r: AdminRequest, app: Loaded): Promise<Done> {
    let base: Loaded | null = null;
    if (applicationIn(app.parameters, r.partnerId, appIdOf(r))) {
      try {
        base = await save(deps.fetch, deps.token, app, (p) => withoutEntry(p, r.partnerId, appIdOf(r)));
      } catch (err) {
        return [{ text: `Nothing was recorded: the partner entry is not removed: ${describe(err)}.`, tone: "error" }, null];
      }
    }
    const removed = base ? "The partner entry is removed from Git" : "";
    try {
      await record(r, "declined");
      return [{ text: base ? `${removed} and request ${r.id} is declined.` : `Request ${r.id} is declined.`, tone: "good" }, base];
    } catch (err) {
      return [{ text: `${base ? `${removed}, but the` : "The"} decline of request ${r.id} is not recorded: ${lineOf(err)}.`, tone: "error" }, base];
    }
  }

  const actions: AdminActions = {
    start() {
      // A configuration that could not be read is read again the next time the tab starts.
      started ??= loadTarget().then(() => {
        if (!s.target) started = null;
        return actions.reload();
      });
      return started;
    },
    async reload() {
      if (!s.target) {
        deps.redraw();
        return;
      }
      await Promise.all([loadApp(), loadRequests(), loadDeliveries()]);
    },
    async decide(id, state) {
      const r = offered(id, state === "approved" ? "approve" : "decline");
      const app = s.app;
      if (!r || !app) return;
      begin(`request-${id}`, state === "approved" ? `Approving request ${id}.` : `Declining request ${id}.`);
      await end(state === "approved" ? await approve(r, app) : await decline(r, app));
    },
    async remove(id) {
      const r = offered(id, "remove");
      const app = s.app;
      if (!r || !app) return;
      begin(`request-${id}`, `Removing the partner entry of request ${id}.`);
      const where = `${r.partnerId}.${appIdOf(r)}`;
      let done: Done;
      try {
        const base = await save(deps.fetch, deps.token, app, (p) => withoutEntry(p, r.partnerId, appIdOf(r)));
        done = [{ text: `The application ${where} is removed from the Application's partners in Git; its access ends once the commit is applied.`, tone: "good" }, base];
      } catch (err) {
        done = [{ text: `Nothing was removed: ${describe(err)}.`, tone: "error" }, null];
      }
      await end(done);
    },
    async commit(id) {
      const r = offered(id, "commit");
      const app = s.app;
      if (!r || !app) return;
      begin(`request-${id}`, `Committing the partner entry of request ${id}.`);
      await end(await commitEntry(r, app, `Request ${id} was approved`));
    },
    async pin(id) {
      const r = offered(id, "pin");
      const app = s.app;
      const pin = r?.pin;
      if (!r || !app || !pin) return;
      begin(`request-${id}`, `Pinning the certificate of request ${id}.`);
      let done: Done;
      try {
        const base = await save(deps.fetch, deps.token, app, (p) => withPin(p, r.partnerId, appIdOf(r), pin));
        done = [{ text: `The certificate ${pin.sha256} is pinned to ${r.partnerId}.${appIdOf(r)}.`, tone: "good" }, base];
      } catch (err) {
        done = [{ text: `Nothing was pinned: ${describe(err)}.`, tone: "error" }, null];
      }
      await end(done);
    },
    async replay(id) {
      if (s.busy !== "" || !s.deliveries?.some((d) => d.id === id)) return;
      begin(`delivery-${id}`, `Sending delivery ${id} again.`);
      let line: Line;
      try {
        await post(`/portal/v1/admin/deliveries/${encodeURIComponent(id)}/replay`);
        line = { text: `Delivery ${id} is sent again.`, tone: "good" };
      } catch (err) {
        line = { text: `Delivery ${id} is not sent again: ${lineOf(err)}.`, tone: "error" };
      }
      await end([line, null]);
    },
  };

  return { state: s, actions, view: () => adminView(s, actions) };
}

function waiting(error: string, what: string, test: string): VNode {
  return error !== "" ? h("p", { class: "error", "data-test": `${test}-error` }, error) : h("p", { class: "hint", "data-test": `${test}-loading` }, what);
}

const LABELS: Record<Action, string> = {
  approve: "Approve",
  decline: "Decline",
  pin: "Pin the certificate",
  remove: "Remove the partner entry",
  commit: "Commit the partner entry",
};

function requestView(r: AdminRequest, s: AdminState, a: AdminActions): VNode {
  const st = standingOf(r, s.app, s.appError);
  const run: Record<Action, () => void> = {
    approve: () => void a.decide(r.id, "approved"),
    decline: () => void a.decide(r.id, "declined"),
    pin: () => void a.pin(r.id),
    remove: () => void a.remove(r.id),
    commit: () => void a.commit(r.id),
  };
  return h(
    "article",
    { key: String(r.id), "data-test": `admin-request-${r.id}` },
    h("h3", null, `Request ${r.id}: ${r.partnerId}.${appIdOf(r)} `, h("span", { class: "muted" }, r.legalName)),
    st.lines.map((l) => h("p", { class: l.tone }, l.text)),
    st.actions.map((act) => h("button", { key: act, "data-test": `${act}-${r.id}`, disabled: s.busy !== "", onclick: run[act] }, LABELS[act])),
  );
}

function deliveryView(d: Delivery, s: AdminState, a: AdminActions): VNode {
  const answer = d.statusCode === null ? "got no answer" : `was answered HTTP ${d.statusCode}`;
  return h(
    "article",
    { key: d.id, "data-test": `delivery-${d.id}` },
    h("p", null, `Delivery ${d.id}: ${d.type} to client ${d.clientId}; attempt ${d.attempt} ${answer} at ${d.at}.`),
    h("button", { "data-test": `replay-${d.id}`, disabled: s.busy !== "", onclick: () => void a.replay(d.id) }, "Send again"),
  );
}

export function adminView(s: AdminState, a: AdminActions): VNode {
  if (s.targetError !== "") {
    return h(
      "div",
      null,
      h("p", { class: "error", "data-test": "admin-error" }, s.targetError),
      h("button", { "data-test": "admin-retry", onclick: () => void a.start() }, "Try again"),
    );
  }
  return h(
    "div",
    { "data-test": "admin" },
    h("button", { "data-test": "admin-refresh", disabled: s.busy !== "", onclick: () => void a.reload() }, "Refresh"),
    s.notice ? h("p", { class: s.notice.tone, "data-test": "admin-notice" }, s.notice.text) : null,
    h("h2", null, "Requests"),
    s.requests
      ? s.requests.length === 0
        ? h("p", { class: "hint", "data-test": "admin-no-requests" }, "No developer has sent a request yet.")
        : h("section", null, s.requests.map((r) => requestView(r, s, a)))
      : waiting(s.requestsError, "Reading the requests.", "admin-requests"),
    h("h2", null, "Deliveries the relay gave up on"),
    s.deliveries
      ? s.deliveries.length === 0
        ? h("p", { class: "hint", "data-test": "no-dead-deliveries" }, "No delivery is dead: the relay delivered every event or is still trying.")
        : h("section", null, s.deliveries.map((d) => deliveryView(d, s, a)))
      : waiting(s.deliveriesError, "Reading the delivery log.", "deliveries"),
  );
}
