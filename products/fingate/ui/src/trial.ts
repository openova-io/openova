// The trial console: the portal builds a request from the interface document (method, path,
// headers and an example body), the developer fills in the path's parameters and the partner's
// own access token, and the browser sends it to the installation's trial address. The portal's
// sign-in token is never sent there: that gateway answers the partner's client, not the developer.

import { h, type VNode } from "./dom.js";

export interface Sample {
  method: string;
  path: string;
  headers: Record<string, string>;
  body?: unknown;
}

export interface Edits {
  params: Record<string, string>;
  headers: string; // "Name: value", one header per line
  body: string;
}

// A path holds {name} for a path parameter and, after "?", name=<name> for a required query one.
const PARAM = /\{([^}]+)\}|=<([^>]+)>/g;

// paramsOf lists the parameters of a path, once each, in order.
export function paramsOf(path: string): string[] {
  return [...new Set([...path.matchAll(PARAM)].map((m) => m[1] ?? m[2]))];
}

// fill puts the values into the path; a value is encoded so it stays one segment or one value.
export function fill(path: string, values: Record<string, string>): string {
  return path.replace(PARAM, (_, inPath: string | undefined, inQuery: string | undefined) =>
    inPath !== undefined ? encodeURIComponent(values[inPath] ?? "") : `=${encodeURIComponent(values[inQuery ?? ""] ?? "")}`,
  );
}

export function headersText(headers: Record<string, string>): string {
  return Object.entries(headers)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}: ${v}`)
    .join("\n");
}

// parseHeaders reads "Name: value" lines; a line without a colon is a problem, not a header.
export function parseHeaders(text: string): { headers: Record<string, string>; problems: string[] } {
  const headers: Record<string, string> = {};
  const problems: string[] = [];
  text.split("\n").forEach((raw, i) => {
    const line = raw.trim();
    if (line === "") return;
    const at = line.indexOf(":");
    if (at <= 0) problems.push(`header line ${i + 1} is not "Name: value"`);
    else headers[line.slice(0, at).trim()] = line.slice(at + 1).trim();
  });
  return { headers, problems };
}

export function editsOf(s: Sample): Edits {
  return {
    params: Object.fromEntries(paramsOf(s.path).map((p) => [p, ""])),
    headers: headersText(s.headers),
    body: s.body === undefined ? "" : JSON.stringify(s.body, null, 2),
  };
}

export interface Built {
  url: string;
  method: string;
  headers: Record<string, string>;
  body?: string;
}

// requestOf builds the request as the console would send it and names what stops it from being
// sent: an empty parameter, a header line that is not one, a placeholder left in a header, a body
// that is not JSON, or no trial address. The request is built in every case, so the command
// line shows what is there so far.
export function requestOf(trialUrl: string, s: Sample, e: Edits): { request: Built; problems: string[] } {
  const problems: string[] = [];
  if (trialUrl === "") problems.push("no trial address is configured for this installation");
  for (const p of paramsOf(s.path)) if ((e.params[p] ?? "").trim() === "") problems.push(`give a value for ${p}`);
  const parsed = parseHeaders(e.headers);
  problems.push(...parsed.problems);
  for (const [name, value] of Object.entries(parsed.headers)) {
    if (/<[^>]+>/.test(value)) problems.push(`replace the placeholder in header ${name}`);
  }
  let body: string | undefined;
  if (e.body.trim() !== "") {
    try {
      body = JSON.stringify(JSON.parse(e.body));
    } catch {
      body = e.body;
      problems.push("the body is not JSON");
    }
  }
  const base = trialUrl === "" ? "https://<trial address>" : trialUrl;
  const request: Built = { url: base + fill(s.path, e.params), method: s.method, headers: parsed.headers, ...(body !== undefined ? { body } : {}) };
  return { request, problems };
}

const quote = (s: string): string => `'${s.replace(/'/g, `'\\''`)}'`;

// curlOf is the same request as a command line, so a developer can send it from a shell.
export function curlOf(b: Built): string {
  const parts = ["curl", "-X", b.method, quote(b.url)];
  for (const [k, v] of Object.entries(b.headers)) parts.push("-H", quote(`${k}: ${v}`));
  if (b.body !== undefined) parts.push("--data", quote(b.body));
  return parts.join(" ");
}

export interface Answer {
  status: number;
  body: string;
}

// send sends the built request with fetch and keeps the status and the body as text.
export async function send(fetchFn: typeof fetch, b: Built): Promise<Answer> {
  const res = await fetchFn(b.url, { method: b.method, headers: b.headers, ...(b.body !== undefined ? { body: b.body } : {}) });
  return { status: res.status, body: await res.text() };
}

export interface TrialState {
  api: string;
  operationId: string;
  sample: Sample | null;
  edits: Edits;
  loadError: string;
  sending: boolean;
  answer: Answer | null;
  sendError: string;
}

export interface TrialHandlers {
  param: (name: string, value: string) => void;
  edit: (field: "headers" | "body", value: string) => void;
  send: () => void;
}

const valueOf = (e: Event): string => (e.target as HTMLInputElement).value;

export function trialView(trialUrl: string, s: TrialState | null, on: TrialHandlers): VNode {
  if (s === null) return h("p", { class: "hint", "data-test": "trial-empty" }, "Choose an operation in the catalogue and press Try it.");
  if (s.loadError !== "") return h("p", { class: "error", "data-test": "trial-error" }, s.loadError);
  if (s.sample === null) return h("p", { class: "hint", "data-test": "trial-loading" }, `Reading ${s.api} ${s.operationId} from the documents.`);
  const built = requestOf(trialUrl, s.sample, s.edits);
  return h(
    "section",
    { "data-test": "trial" },
    h("h2", null, `${s.sample.method} `, h("code", null, s.sample.path)),
    trialUrl === ""
      ? h("p", { class: "error", "data-test": "no-trial" }, "No trial address is configured for this installation; the command below shows the request.")
      : h("p", { class: "hint" }, `Sent to ${trialUrl} with the partner's access token, never with your sign-in.`),
    paramsOf(s.sample.path).map((p) =>
      h("label", { key: p }, p, h("input", { name: `param-${p}`, "data-test": `param-${p}`, value: s.edits.params[p] ?? "", oninput: (e: Event) => on.param(p, valueOf(e)) })),
    ),
    h("label", null, "Headers", h("textarea", { name: "headers", "data-test": "headers", rows: 6, value: s.edits.headers, oninput: (e: Event) => on.edit("headers", valueOf(e)) })),
    h("label", null, "Body", h("textarea", { name: "body", "data-test": "body", rows: 10, value: s.edits.body, oninput: (e: Event) => on.edit("body", valueOf(e)) })),
    h("pre", { "data-test": "curl" }, curlOf(built.request)),
    built.problems.length > 0 ? h("ul", { class: "hint", "data-test": "trial-problems" }, built.problems.map((p) => h("li", null, p))) : null,
    h("button", { class: "primary", "data-test": "trial-send", disabled: s.sending || built.problems.length > 0, onclick: on.send }, s.sending ? "Sending" : "Send the request"),
    s.sendError !== "" ? h("p", { class: "error", "data-test": "trial-send-error" }, s.sendError) : null,
    s.answer !== null
      ? h("div", { "data-test": "trial-answer" }, h("p", { class: s.answer.status < 400 ? "good" : "error" }, `HTTP ${s.answer.status}`), h("pre", null, s.answer.body))
      : null,
  );
}
