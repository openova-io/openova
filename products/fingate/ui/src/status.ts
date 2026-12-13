// The status of the developer's own requests: the bank's decision on each row and, once approved,
// what the registrar did with it (the client and the certificate it issues from a request).

import { h, type VNode } from "./dom.js";

export interface Registration {
  clientId: string;
  client: "" | "suspended" | "requested" | "ready" | "refused";
  clientMessage: string;
  certificate: "" | "pending" | "issued" | "refused";
  certificateMessage: string;
  certificatePem: string;
}
export interface Request {
  id: number;
  partnerId: string;
  legalName: string;
  application: { application?: { id?: string; products?: string[] } };
  state: "submitted" | "approved" | "declined";
  createdAt: string;
  decidedAt: string | null;
  registrar?: Registration;
}

const STATES = new Set(["submitted", "approved", "declined"]);

// parseRequests checks the answer of GET /portal/v1/requests.
export function parseRequests(raw: unknown): Request[] {
  const list = (raw as { requests?: unknown } | null)?.requests;
  if (!Array.isArray(list)) throw new Error("the portal's answer lists no requests");
  for (const r of list as Request[]) {
    if (typeof r?.id !== "number" || typeof r.partnerId !== "string" || !STATES.has(r.state) || typeof r.createdAt !== "string") {
      throw new Error("the portal's answer holds a request that is not readable");
    }
  }
  return list as Request[];
}

const day = (iso: string | null): string => (iso ?? "").slice(0, 10);

// lines says, in order, where a request stands. Each line is one fact a developer acts on.
export function linesOf(r: Request): { text: string; tone: "good" | "error" | "hint" }[] {
  if (r.state === "submitted") return [{ text: `Sent on ${day(r.createdAt)}; waiting for the bank's decision.`, tone: "hint" }];
  if (r.state === "declined") return [{ text: `Declined by the bank on ${day(r.decidedAt)}.`, tone: "error" }];
  const out: { text: string; tone: "good" | "error" | "hint" }[] = [{ text: `Approved by the bank on ${day(r.decidedAt)}.`, tone: "good" }];
  const g = r.registrar;
  if (!g || g.client === "") out.push({ text: "The registrar has not taken the client up yet.", tone: "hint" });
  else if (g.client === "suspended") out.push({ text: `Client ${g.clientId} is suspended by the bank and may not sign in.`, tone: "error" });
  else if (g.client === "requested") out.push({ text: `Client ${g.clientId} is being registered.`, tone: "hint" });
  else if (g.client === "ready") out.push({ text: `Client ${g.clientId} is registered and may sign in.`, tone: "good" });
  else out.push({ text: `The registrar refused client ${g.clientId}: ${g.clientMessage || "no reason given"}.`, tone: "error" });
  if (g?.certificate === "pending") out.push({ text: "The certificate is being issued from the request.", tone: "hint" });
  else if (g?.certificate === "issued") out.push({ text: "The certificate is issued; copy it below.", tone: "good" });
  else if (g?.certificate === "refused") out.push({ text: `The certificate was refused: ${g.certificateMessage || "no reason given"}.`, tone: "error" });
  return out;
}

function appOf(r: Request): string {
  return r.application?.application?.id ?? "";
}

export function requestsView(list: Request[]): VNode {
  if (list.length === 0) return h("p", { class: "hint", "data-test": "no-requests" }, "You have sent no request yet. Use Apply to register an application.");
  return h(
    "section",
    { "data-test": "requests" },
    list.map((r) =>
      h(
        "article",
        { key: String(r.id), "data-test": `request-${r.id}` },
        h("h2", null, `Request ${r.id}: ${r.partnerId}.${appOf(r)} `, h("span", { class: "muted" }, r.legalName)),
        linesOf(r).map((l) => h("p", { class: l.tone }, l.text)),
        r.registrar?.certificate === "issued" && r.registrar.certificatePem !== ""
          ? h("pre", { "data-test": `certificate-${r.id}` }, r.registrar.certificatePem)
          : null,
      ),
    ),
  );
}
