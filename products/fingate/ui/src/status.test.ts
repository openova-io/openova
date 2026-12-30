import { expect, test } from "vitest";
import { byTest, findAll, textOf } from "./dom.js";
import { linesOf, parseRequests, requestsView, type Registration, type Request } from "./status.js";

function request(over: Partial<Request> = {}): Request {
  return {
    id: 7,
    partnerId: "acme-pay",
    legalName: "Acme Payments LLC",
    application: { application: { id: "wallet", products: ["accounts"] } },
    state: "submitted",
    createdAt: "2026-12-01T09:30:00Z",
    decidedAt: null,
    ...over,
  };
}

function reg(over: Partial<Registration>): Registration {
  return { clientId: "acme-pay.wallet", client: "", clientMessage: "", certificate: "", certificateMessage: "", certificatePem: "", ...over };
}

const approved = (g?: Registration): Request => request({ state: "approved", decidedAt: "2026-12-02T10:00:00Z", ...(g ? { registrar: g } : {}) });
const texts = (r: Request): string[] => linesOf(r).map((l) => l.text);

test("the requests answer is the object the portal serves; a row of another shape is refused", () => {
  expect(parseRequests({ requests: [request()] })).toEqual([request()]);
  expect(parseRequests({ requests: [] })).toEqual([]);
  expect(() => parseRequests([request()])).toThrow("the portal's answer lists no requests");
  expect(() => parseRequests(null)).toThrow("the portal's answer lists no requests");
  expect(() => parseRequests({ requests: [{ ...request(), state: "pending" }] })).toThrow("the portal's answer holds a request that is not readable");
  expect(() => parseRequests({ requests: [{ ...request(), id: "7" }] })).toThrow("the portal's answer holds a request that is not readable");
});

test("each state of the decision and of the registrar is one line a developer acts on", () => {
  expect(texts(request())).toEqual(["Sent on 2026-12-01; waiting for the bank's decision."]);
  expect(texts(request({ state: "declined", decidedAt: "2026-12-03T08:00:00Z" }))).toEqual(["Declined by the bank on 2026-12-03."]);
  expect(texts(approved())).toEqual(["Approved by the bank on 2026-12-02.", "The registrar has not taken the client up yet."]);
  expect(texts(approved(reg({ client: "requested", certificate: "pending" })))).toEqual([
    "Approved by the bank on 2026-12-02.",
    "Client acme-pay.wallet is being registered.",
    "The certificate is being issued from the request.",
  ]);
  expect(texts(approved(reg({ client: "ready", certificate: "issued", certificatePem: "PEM" })))).toEqual([
    "Approved by the bank on 2026-12-02.",
    "Client acme-pay.wallet is registered and may sign in.",
    "The certificate is issued; copy it below.",
  ]);
  expect(texts(approved(reg({ client: "refused", clientMessage: "redirect address is not https", certificate: "refused" })))).toEqual([
    "Approved by the bank on 2026-12-02.",
    "The registrar refused client acme-pay.wallet: redirect address is not https.",
    "The certificate was refused: no reason given.",
  ]);
  expect(linesOf(approved(reg({ client: "refused" }))).map((l) => l.tone)).toEqual(["good", "error"]);
  const suspended = approved(reg({ clientId: "acme-pay.wallet.org-acme", client: "suspended", certificate: "issued", certificatePem: "PEM" }));
  expect(texts(suspended)).toEqual([
    "Approved by the bank on 2026-12-02.",
    "Client acme-pay.wallet.org-acme is suspended by the bank and may not sign in.",
    "The certificate is issued; copy it below.",
  ]);
  expect(linesOf(suspended).map((l) => l.tone)).toEqual(["good", "error", "good"]);
});

test("the list shows each request with its application and the issued certificate to copy", () => {
  expect(textOf(requestsView([]))).toBe("You have sent no request yet. Use Apply to register an application.");
  const issued = { ...approved(reg({ client: "ready", certificate: "issued", certificatePem: "-----BEGIN CERTIFICATE-----\nMIIC\n" })), id: 8 };
  const view = requestsView([request(), issued, request({ id: 9, state: "declined", decidedAt: "2026-12-04T00:00:00Z" })]);
  expect(findAll(view, (n) => n.tag === "article").map((n) => n.props["data-test"])).toEqual(["request-7", "request-8", "request-9"]);
  expect(findAll(view, (n) => n.tag === "h2").map(textOf)).toEqual([
    "Request 7: acme-pay.wallet Acme Payments LLC",
    "Request 8: acme-pay.wallet Acme Payments LLC",
    "Request 9: acme-pay.wallet Acme Payments LLC",
  ]);
  expect(findAll(view, (n) => n.tag === "pre").map((n) => [n.props["data-test"], textOf(n)])).toEqual([["certificate-8", "-----BEGIN CERTIFICATE-----\nMIIC\n"]]);
  expect(textOf(byTest(view, "request-9"))).toBe("Request 9: acme-pay.wallet Acme Payments LLCDeclined by the bank on 2026-12-04.");
});
