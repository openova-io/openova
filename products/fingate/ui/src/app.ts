// The developer portal's screens and what they do: the catalogue read from the documents, the
// application form, the status of the developer's own requests and the trial console. Every
// call that fails leaves a sentence on the screen; nothing waits without saying what it waits for.

import { catalogueView, parseCatalogue, productsOf, type Catalogue } from "./catalogue.js";
import type { Config } from "./config.js";
import { h, type VNode } from "./dom.js";
import { emptyDraft, formView, submissionOf, type Draft, type FormState } from "./form.js";
import { ApiError, callJSON, describe, type Fetch } from "./http.js";
import { editsOf, requestOf, trialView, send, type Sample, type TrialState } from "./trial.js";
import { parseRequests, requestsView, type Request } from "./status.js";
import { createAdmin, type AdminActions, type AdminState } from "./admin/admin.js";

export type Tab = "catalogue" | "apply" | "requests" | "trial" | "admin";
export const TABS: [Tab, string][] = [
  ["catalogue", "Catalogue"],
  ["apply", "Apply"],
  ["requests", "My requests"],
  ["trial", "Try it"],
  ["admin", "Bank admin"],
];

export interface Deps {
  fetch: Fetch;
  token: () => string;
  cfg: Config;
  redraw: () => void;
  signIn: () => void; // drops the session and sends the browser to the realm again
}

export interface State {
  tab: Tab;
  catalogue: Catalogue | null;
  catalogueError: string;
  requests: Request[] | null;
  requestsError: string;
  form: FormState;
  trial: TrialState | null;
}

export interface Actions {
  start: () => Promise<void>;
  show: (tab: Tab) => void;
  loadCatalogue: () => Promise<void>;
  loadRequests: () => Promise<void>;
  edit: (field: keyof Draft, value: string) => void;
  toggle: (product: string) => void;
  sendForm: () => Promise<void>;
  tryIt: (api: string, operationId: string) => Promise<void>;
  trialParam: (name: string, value: string) => void;
  trialEdit: (field: "headers" | "body", value: string) => void;
  trialSend: () => Promise<void>;
  signIn: () => void;
}

function initial(): State {
  return {
    tab: "catalogue",
    catalogue: null,
    catalogueError: "",
    requests: null,
    requestsError: "",
    form: { draft: emptyDraft(), products: [], sending: false, problems: [], refusal: "", sent: "" },
    trial: null,
  };
}

// signInLine is what a refused call says; an expired or refused sign-in asks for a new one.
function signInLine(err: unknown): string {
  if (err instanceof ApiError && err.status === 401) return "Your sign-in is no longer accepted; press Sign in again.";
  if (err instanceof ApiError && err.status === 403) return "Your account does not hold the partner-developer role of the open-banking realm.";
  return describe(err);
}

export function createApp(deps: Deps): {
  state: State;
  actions: Actions;
  view: () => VNode;
  admin: { state: AdminState; actions: AdminActions; view: () => VNode };
} {
  const s = initial();
  const api = <T>(url: string, init?: RequestInit): Promise<T> => callJSON<T>(deps.fetch, deps.token, url, init);
  // The bank-admin screens read nothing until their tab is first shown: a developer never calls them.
  const admin = createAdmin({ fetch: deps.fetch, token: deps.token, redraw: deps.redraw });

  const actions: Actions = {
    async start() {
      await Promise.all([actions.loadCatalogue(), actions.loadRequests()]);
    },
    show(tab) {
      s.tab = tab;
      if (tab === "admin") void admin.actions.start();
      deps.redraw();
    },
    async loadCatalogue() {
      s.catalogueError = "";
      try {
        s.catalogue = parseCatalogue(await api<unknown>("/portal/v1/catalogue"));
        s.form.products = productsOf(s.catalogue);
      } catch (err) {
        s.catalogue = null;
        s.catalogueError = `The catalogue cannot be read: ${signInLine(err)}`;
      }
      deps.redraw();
    },
    async loadRequests() {
      s.requestsError = "";
      try {
        s.requests = parseRequests(await api<unknown>("/portal/v1/requests"));
      } catch (err) {
        s.requests = null;
        s.requestsError = `Your requests cannot be read: ${signInLine(err)}`;
      }
      deps.redraw();
    },
    edit(field, value) {
      if (field === "products") return;
      s.form.draft[field] = value;
      s.form.sent = "";
      deps.redraw();
    },
    toggle(product) {
      const d = s.form.draft;
      d.products = d.products.includes(product) ? d.products.filter((p) => p !== product) : [...d.products, product];
      s.form.sent = "";
      deps.redraw();
    },
    async sendForm() {
      const f = s.form;
      if (f.sending) return;
      const built = submissionOf(f.draft);
      f.refusal = "";
      f.sent = "";
      if ("problems" in built) {
        f.problems = built.problems;
        deps.redraw();
        return;
      }
      f.problems = [];
      f.sending = true;
      deps.redraw();
      try {
        const created = await api<Request>("/portal/v1/requests", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(built.submission),
        });
        f.sent = String(created.id);
        f.draft = emptyDraft();
      } catch (err) {
        f.refusal = signInLine(err);
        f.problems = err instanceof ApiError ? err.rules : [];
      }
      f.sending = false;
      deps.redraw();
      if (f.sent !== "") await actions.loadRequests();
    },
    async tryIt(apiName, operationId) {
      const box: TrialState = {
        api: apiName,
        operationId,
        sample: null,
        edits: { params: {}, headers: "", body: "" },
        loadError: "",
        sending: false,
        answer: null,
        sendError: "",
      };
      s.trial = box;
      s.tab = "trial";
      deps.redraw();
      try {
        const sample = await api<Sample>(`/portal/v1/trial/${encodeURIComponent(apiName)}/${encodeURIComponent(operationId)}`);
        if (typeof sample?.method !== "string" || typeof sample.path !== "string" || typeof sample.headers !== "object") {
          throw new Error("the portal's sample request is not readable");
        }
        box.sample = sample;
        box.edits = editsOf(sample);
      } catch (err) {
        box.loadError = `The request cannot be built from the documents: ${signInLine(err)}`;
      }
      if (s.trial === box) deps.redraw();
    },
    trialParam(name, value) {
      if (!s.trial) return;
      s.trial.edits.params[name] = value;
      deps.redraw();
    },
    trialEdit(field, value) {
      if (!s.trial) return;
      s.trial.edits[field] = value;
      deps.redraw();
    },
    async trialSend() {
      const box = s.trial;
      if (!box?.sample || box.sending) return;
      const built = requestOf(deps.cfg.trialUrl, box.sample, box.edits);
      if (built.problems.length > 0) return;
      box.sending = true;
      box.answer = null;
      box.sendError = "";
      deps.redraw();
      try {
        // The trial address gets the partner's token from the headers, never the portal's sign-in.
        box.answer = await send(deps.fetch, built.request);
      } catch (err) {
        box.sendError = `The trial address did not answer: ${describe(err)}`;
      }
      box.sending = false;
      deps.redraw();
    },
    signIn() {
      deps.signIn();
    },
  };

  return { state: s, actions, view: () => shellView(s, actions, deps.cfg, admin.view), admin };
}

function waiting(error: string, what: string, test: string): VNode {
  return error !== "" ? h("p", { class: "error", "data-test": `${test}-error` }, error) : h("p", { class: "hint", "data-test": `${test}-loading` }, what);
}

function body(s: State, a: Actions, cfg: Config, admin: () => VNode): VNode {
  switch (s.tab) {
    case "admin":
      return admin();
    case "catalogue":
      return s.catalogue ? catalogueView(s.catalogue, (x, y) => void a.tryIt(x, y)) : waiting(s.catalogueError, "Reading the catalogue from the documents.", "catalogue");
    case "apply":
      return s.catalogue
        ? formView(s.form, { edit: a.edit, toggle: a.toggle, send: () => void a.sendForm() })
        : waiting(s.catalogueError, "Reading the products this installation releases.", "catalogue");
    case "requests":
      return h(
        "div",
        null,
        h("button", { "data-test": "refresh", onclick: () => void a.loadRequests() }, "Refresh"),
        s.requests ? requestsView(s.requests) : waiting(s.requestsError, "Reading your requests.", "requests"),
      );
    case "trial":
      return trialView(cfg.trialUrl, s.trial, {
        param: a.trialParam,
        edit: a.trialEdit,
        send: () => void a.trialSend(),
      });
  }
}

export function shellView(s: State, a: Actions, cfg: Config, admin: () => VNode): VNode {
  return h(
    "div",
    { "data-test": "portal" },
    h("header", null, h("h1", null, "Open banking developer portal"), h("button", { "data-test": "sign-in", onclick: a.signIn }, "Sign in again")),
    h(
      "nav",
      { role: "tablist" },
      TABS.map(([tab, label]) =>
        h("button", { key: tab, role: "tab", "data-test": `tab-${tab}`, "aria-selected": s.tab === tab ? "true" : "false", onclick: () => a.show(tab) }, label),
      ),
    ),
    h("main", null, body(s, a, cfg, admin)),
  );
}
