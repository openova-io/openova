// The catalogue: what the interface documents of the installation's profile offer, as the portal
// reads them from the profile folder. Nothing here is typed in by hand: a new document is a new
// entry the next time the portal starts.

import { h, type VNode } from "./dom.js";

export interface Operation {
  operationId: string;
  method: string;
  path: string;
  summary: string;
  signed: boolean;
  offered: boolean;
}
export interface API {
  api: string;
  title: string;
  version: string;
  family: string; // empty: the bank calls the partner on it
  released: boolean;
  server: string;
  operations: Operation[];
}
export interface Catalogue {
  profile: string;
  apis: API[];
}

const text = (v: unknown): v is string => typeof v === "string";

// parseCatalogue checks the answer of /portal/v1/catalogue; a field of the wrong kind is named.
export function parseCatalogue(raw: unknown): Catalogue {
  const c = (raw ?? {}) as { profile?: unknown; apis?: unknown };
  if (!text(c.profile) || c.profile === "") throw new Error("the catalogue names no profile");
  if (!Array.isArray(c.apis)) throw new Error("the catalogue lists no interfaces");
  for (const a of c.apis as API[]) {
    for (const k of ["api", "title", "version", "family", "server"] as const) {
      if (!text(a?.[k])) throw new Error(`the catalogue: an interface has no ${k}`);
    }
    if (typeof a.released !== "boolean" || !Array.isArray(a.operations)) throw new Error(`the catalogue: interface ${a.api} is not readable`);
    for (const o of a.operations) {
      if (!text(o?.operationId) || !text(o.method) || !text(o.path) || typeof o.offered !== "boolean") {
        throw new Error(`the catalogue: an operation of ${a.api} is not readable`);
      }
    }
  }
  return c as Catalogue;
}

// productsOf is what a developer may ask for: the released families a partner calls, once each.
export function productsOf(c: Catalogue): string[] {
  return [...new Set(c.apis.filter((a) => a.released && a.family !== "").map((a) => a.family))].sort();
}

function familyLine(a: API): string {
  if (a.family === "") return "The bank calls the partner on this interface; a partner does not call it.";
  return a.released ? `Product ${a.family}: released, a partner may ask for it.` : `Product ${a.family}: not released; a partner cannot ask for it yet.`;
}

function action(a: API, o: Operation, tryIt: (api: string, operationId: string) => void): VNode {
  if (!o.offered) return h("span", { class: "muted" }, "not offered to partners");
  if (!a.released) return h("span", { class: "muted" }, "not released");
  return h("button", { "data-test": `try-${a.api}-${o.operationId}`, onclick: () => tryIt(a.api, o.operationId) }, "Try it");
}

export function catalogueView(c: Catalogue, tryIt: (api: string, operationId: string) => void): VNode {
  return h(
    "section",
    { "data-test": "catalogue" },
    h("p", { class: "hint" }, `The documents of profile ${c.profile}: ${c.apis.length} interface(s).`),
    c.apis.map((a) =>
      h(
        "article",
        { key: a.api, "data-test": `api-${a.api}` },
        h("h2", null, `${a.title} `, h("span", { class: "muted" }, a.version)),
        h("p", { class: "hint", "data-test": `family-${a.api}` }, familyLine(a)),
        h(
          "table",
          null,
          h("thead", null, h("tr", null, h("th", null, "Method"), h("th", null, "Path"), h("th", null, "What it does"), h("th", null, ""))),
          h(
            "tbody",
            null,
            a.operations.map((o) =>
              h(
                "tr",
                { key: o.operationId, "data-test": `op-${a.api}-${o.operationId}` },
                h("td", null, h("code", null, o.method)),
                h("td", null, h("code", null, a.server + o.path)),
                h("td", null, o.summary, o.signed ? h("span", { class: "hint" }, " (signed body)") : null),
                h("td", null, action(a, o, tryIt)),
              ),
            ),
          ),
        ),
      ),
    ),
  );
}
