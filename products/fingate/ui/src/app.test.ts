import { expect, test } from "vitest";
import { createApp } from "./app.js";
import { byTest, mount, textOf } from "./dom.js";
import { catalogue, CFG, fakeFetch, FakePage, json, type FakeNode, type Seen } from "./fakes.js";
import type { Sample } from "./trial.js";

const CSR = "-----BEGIN CERTIFICATE REQUEST-----\nMIIB\n-----END CERTIFICATE REQUEST-----";
const SAMPLE: Sample = {
  method: "GET",
  path: "/open-banking/v4.0/aisp/accounts/{AccountId}",
  headers: { authorization: "Bearer <access token>" },
};
const STORED = {
  id: 12,
  partnerId: "acme-pay",
  legalName: "Acme Payments LLC",
  application: { application: { id: "wallet" } },
  state: "submitted",
  createdAt: "2026-12-01T09:30:00Z",
  decidedAt: null,
};

type Route = (req: Seen) => Response | undefined;

// portal answers like the portal: the catalogue, the developer's requests, a stored request and a
// sample; a route of the test answers first.
function portal(first: Route = () => undefined) {
  let stored = false;
  return fakeFetch((req) => {
    const own = first(req);
    if (own) return own;
    if (req.url === "/portal/v1/catalogue") return json(200, catalogue());
    if (req.url === "/portal/v1/requests" && req.method === "POST") {
      stored = true;
      return json(201, STORED);
    }
    if (req.url === "/portal/v1/requests") return json(200, { requests: stored ? [STORED] : [] });
    if (req.url.startsWith("/portal/v1/trial/")) return json(200, SAMPLE);
    if (req.url.startsWith(CFG.trialUrl)) return json(200, { Data: { Account: [] } });
    return json(404, { error: `no route ${req.url}` });
  });
}

function app(f: { fetch: typeof fetch }, trialUrl = CFG.trialUrl) {
  let draws = 0;
  let signIns = 0;
  const a = createApp({ fetch: f.fetch, token: () => "portal-tok", cfg: { ...CFG, trialUrl }, redraw: () => draws++, signIn: () => signIns++ });
  return { ...a, draws: () => draws, signIns: () => signIns };
}

function fill(a: ReturnType<typeof app>): void {
  a.actions.edit("partnerId", "acme-pay");
  a.actions.edit("legalName", "Acme Payments LLC");
  a.actions.edit("contacts", "dev@acme.example");
  a.actions.edit("applicationId", "wallet");
  a.actions.edit("redirectUris", "https://acme.example/cb");
  a.actions.toggle("accounts");
  a.actions.edit("pem", CSR);
}

test("the portal starts by reading the catalogue and the developer's requests with the sign-in token", async () => {
  const f = portal();
  const a = app(f);
  expect(textOf(byTest(a.view(), "catalogue-loading"))).toBe("Reading the catalogue from the documents.");
  await a.actions.start();
  expect(f.seen.map((r) => `${r.method} ${r.url} ${r.headers.get("Authorization")}`).sort()).toEqual([
    "GET /portal/v1/catalogue Bearer portal-tok",
    "GET /portal/v1/requests Bearer portal-tok",
  ]);
  expect(a.state.form.products).toEqual(["accounts"]);
  expect(textOf(byTest(a.view(), "family-account-information"))).toBe("Product accounts: released, a partner may ask for it.");
  a.actions.show("requests");
  const view = a.view();
  expect(byTest(view, "tab-requests").props["aria-selected"]).toBe("true");
  expect(byTest(view, "tab-catalogue").props["aria-selected"]).toBe("false");
  expect(textOf(byTest(view, "no-requests"))).toBe("You have sent no request yet. Use Apply to register an application.");
  (byTest(view, "sign-in").props.onclick as () => void)();
  expect(a.signIns()).toBe(1);
});

test("a refused sign-in says what to do instead of waiting", async () => {
  const f = portal((req) => (req.url === "/portal/v1/catalogue" ? json(401, { error: "the token is not valid" }) : req.url === "/portal/v1/requests" ? json(403, { error: "not a developer" }) : undefined));
  const a = app(f);
  await a.actions.start();
  expect(textOf(byTest(a.view(), "catalogue-error"))).toBe("The catalogue cannot be read: Your sign-in is no longer accepted; press Sign in again.");
  a.actions.show("apply");
  expect(textOf(byTest(a.view(), "catalogue-error"))).toBe("The catalogue cannot be read: Your sign-in is no longer accepted; press Sign in again.");
  a.actions.show("requests");
  expect(textOf(byTest(a.view(), "requests-error"))).toBe("Your requests cannot be read: Your account does not hold the partner-developer role of the open-banking realm.");
  const down = portal((req) => (req.url === "/portal/v1/requests" ? json(503, { error: "the registrar's tables cannot be read" }) : undefined));
  const b = app(down);
  await b.actions.loadRequests();
  expect(b.state.requestsError).toBe("Your requests cannot be read: Refused: the registrar's tables cannot be read");
});

test("sending the form stores one request, empties the form and shows the request in the list", async () => {
  const f = portal();
  const a = app(f);
  await a.actions.start();
  a.actions.show("apply");
  await a.actions.sendForm();
  expect(a.state.form.problems).toContain("give the partner id");
  expect(f.seen.filter((r) => r.method === "POST")).toHaveLength(0);

  fill(a);
  // Before approval the form names no client id: only that the registrar issues it at approval.
  expect(textOf(byTest(a.view(), "client-id"))).toContain("issued by the bank's registrar when the bank approves the request");
  expect(textOf(byTest(a.view(), "apply"))).not.toContain("acme-pay.wallet");
  await a.actions.sendForm();
  const posts = f.seen.filter((r) => r.method === "POST");
  expect(posts).toHaveLength(1);
  expect(posts[0].url).toBe("/portal/v1/requests");
  expect(posts[0].headers.get("Content-Type")).toBe("application/json");
  expect(posts[0].headers.get("Authorization")).toBe("Bearer portal-tok");
  expect(JSON.parse(String(posts[0].body))).toEqual({
    partnerId: "acme-pay",
    legalName: "Acme Payments LLC",
    contacts: ["dev@acme.example"],
    application: { id: "wallet", clientAuth: "tls_client_auth", redirectUris: ["https://acme.example/cb"], products: ["accounts"], webhook: "", certificateRequest: `${CSR}\n` },
  });
  expect(textOf(byTest(a.view(), "sent"))).toBe("Request 12 is stored and waits for the bank's decision.");
  expect(a.state.form.draft.partnerId).toBe("");
  expect(a.state.form.draft.products).toEqual([]);
  expect(a.state.requests?.map((r) => r.id)).toEqual([12]);
  expect(f.seen.at(-1)?.url).toBe("/portal/v1/requests");
});

test("a request the portal refuses keeps the draft and lists every broken rule", async () => {
  const f = portal((req) =>
    req.method === "POST" ? json(422, { error: "the request breaks 1 rule(s)", errors: ["application.redirectUris[0]: an https address is required"] }) : undefined,
  );
  const a = app(f);
  await a.actions.start();
  fill(a);
  await a.actions.sendForm();
  expect(a.state.form.refusal).toBe("Refused: the request breaks 1 rule(s)");
  expect(a.state.form.problems).toEqual(["application.redirectUris[0]: an https address is required"]);
  expect(a.state.form.sending).toBe(false);
  expect(a.state.form.draft.partnerId).toBe("acme-pay");
  a.actions.show("apply");
  expect(textOf(byTest(a.view(), "problems"))).toBe("application.redirectUris[0]: an https address is required");
});

test("the trial console sends the request built from the documents with the partner's token, never the sign-in", async () => {
  const f = portal();
  const a = app(f);
  await a.actions.start();
  (byTest(a.view(), "try-account-information-GetAccounts").props.onclick as () => void)();
  await new Promise((r) => setTimeout(r, 0));
  expect(a.state.tab).toBe("trial");
  expect(f.seen.at(-1)?.url).toBe("/portal/v1/trial/account-information/GetAccounts");
  expect(a.state.trial?.edits).toEqual({ params: { AccountId: "" }, headers: "authorization: Bearer <access token>", body: "" });
  await a.actions.trialSend();
  expect(f.seen.filter((r) => r.url.startsWith(CFG.trialUrl))).toHaveLength(0);

  a.actions.trialParam("AccountId", "acc-1");
  a.actions.trialEdit("headers", "authorization: Bearer partner-tok");
  expect(byTest(a.view(), "trial-send").props.disabled).toBe(false);
  await a.actions.trialSend();
  const sent = f.seen.at(-1) as Seen;
  expect(sent.url).toBe("https://trial.bank.example/open-banking/v4.0/aisp/accounts/acc-1");
  expect(sent.headers.get("authorization")).toBe("Bearer partner-tok");
  expect(textOf(byTest(a.view(), "trial-answer"))).toBe('HTTP 200{"Data":{"Account":[]}}');
});

test("a sample that cannot be read and a trial that does not answer leave a sentence", async () => {
  const f = portal((req) => (req.url.startsWith("/portal/v1/trial/") ? json(404, { error: "no operation GetNothing in account-information" }) : undefined));
  const a = app(f);
  await a.actions.tryIt("account-information", "GetNothing");
  expect(textOf(byTest(a.view(), "trial-error"))).toBe("The request cannot be built from the documents: Refused: no operation GetNothing in account-information");

  const broken = fakeFetch((req) => (req.url.startsWith("/portal/") ? json(200, SAMPLE) : Promise.reject(new TypeError("Failed to fetch"))));
  const b = app(broken);
  await b.actions.tryIt("account-information", "GetAccount");
  b.actions.trialParam("AccountId", "acc-1");
  b.actions.trialEdit("headers", "authorization: Bearer partner-tok");
  await b.actions.trialSend();
  expect(textOf(byTest(b.view(), "trial-send-error"))).toBe("The trial address did not answer: Failed to fetch");
  expect(b.state.trial?.sending).toBe(false);
});

test("an operation chosen after another wins even when the first answer comes last", async () => {
  let release: (r: Response) => void = () => undefined;
  const late = new Promise<Response>((r) => (release = r));
  const f = fakeFetch((req) => (req.url.endsWith("/First") ? late : json(200, { ...SAMPLE, path: "/second" })));
  const a = app(f);
  const first = a.actions.tryIt("account-information", "First");
  await a.actions.tryIt("account-information", "Second");
  release(json(200, { ...SAMPLE, path: "/first" }));
  await first;
  expect(a.state.trial?.operationId).toBe("Second");
  expect(a.state.trial?.sample?.path).toBe("/second");
});

test("on the page, a field keeps its element while typing and is empty again once the request is stored", async () => {
  const f = portal();
  const page = new FakePage();
  const root = page.root();
  let redraw = (): void => undefined;
  const a = createApp({ fetch: f.fetch, token: () => "portal-tok", cfg: CFG, redraw: () => redraw(), signIn: () => undefined });
  redraw = mount(root, a.view);
  await a.actions.start();
  const top = root as unknown as FakeNode;
  top.one("data-test", "tab-apply").dispatch("click");
  const partner = top.one("data-test", "field-partnerId");
  partner.value = "acme-pay";
  partner.dispatch("input");
  expect(top.one("data-test", "field-partnerId")).toBe(partner);
  for (const [name, value] of [["legalName", "Acme"], ["contacts", "dev@acme.example"], ["applicationId", "wallet"], ["redirectUris", "https://acme.example/cb"], ["pem", CSR]]) {
    const el = top.one("data-test", `field-${name}`);
    el.value = value;
    el.dispatch("input");
  }
  // The page's text holds no client id: the registrar issues it at approval.
  expect(top.one("data-test", "apply").textContent).not.toContain("acme-pay.wallet");
  expect(top.one("data-test", "client-auth").textContent).toContain("mutual TLS (tls_client_auth)");
  const box = top.one("data-test", "product-accounts");
  box.checked = true;
  box.dispatch("change");
  top.one("data-test", "send").dispatch("click");
  await new Promise((r) => setTimeout(r, 0));
  await new Promise((r) => setTimeout(r, 0));
  expect(top.one("data-test", "sent").textContent).toBe("Request 12 is stored and waits for the bank's decision.");
  expect(top.one("data-test", "field-partnerId").value).toBe("");
  expect(top.one("data-test", "product-accounts").checked).toBe(false);
});
