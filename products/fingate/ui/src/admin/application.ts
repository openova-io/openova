// The bp-fingate Application as its file in Git holds it, read and written through the portal's
// route /portal/v1/admin/application: the portal forwards each call to the platform's Application
// route with the signed-in admin's own token, so the commit in Git is the admin's, and the browser
// calls no other origin. The parameters are {bindings, definitions}: the partners sit in
// definitions.partners; bindings are written by the install route and go back exactly as read.
// The read is the COMMITTED document with its version (ETag), never the live cluster object. Every
// write is made on a committed document and carries that version in If-Match. A 200 and a 202 both
// answer the new version with the committed parameters: they are the base of the next edit. A 412,
// or a 409 conflict, reads the committed document again and applies the same change once more; a
// change that no longer applies says why.

import type { Fetch } from "../http.js";

export type Params = Record<string, unknown>;

export const APPLICATION = "/portal/v1/admin/application";

export interface Loaded {
  parameters: Params; // spec.parameters as the file in Git holds them
  etag: string; // the file's version; it goes back in If-Match
}

// PlatformError is a refusal: the platform's {"error": "<code>", "message" or "detail": "<text>"},
// or the portal's {"error": "<sentence>"} when it cannot reach the platform.
export class PlatformError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly detail: string,
  ) {
    super(`the platform answered HTTP ${status}${code !== "" ? ` ${code}` : ""}${detail !== "" ? `: ${detail}` : ""}`);
  }
}

// Conflict is a save another writer won twice: current is the committed document as it is now.
export class Conflict extends Error {
  constructor(
    readonly current: Loaded,
    readonly changed: string[],
  ) {
    super(`the Application changed since it was read (another writer saved first)${changed.length > 0 ? `: ${changed.join("; ")}` : ""}`);
  }
}

const isObject = (v: unknown): v is Params => typeof v === "object" && v !== null && !Array.isArray(v);

async function send(fetchFn: Fetch, token: () => string, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers);
  headers.set("Authorization", `Bearer ${token()}`);
  const res = await fetchFn(APPLICATION, { ...init, headers });
  if (res.ok) return res;
  let code = "";
  let detail = "";
  try {
    const body = (await res.json()) as { error?: unknown; detail?: unknown; message?: unknown };
    if (typeof body.error === "string") code = body.error;
    if (typeof body.detail === "string") detail = body.detail;
    else if (typeof body.message === "string") detail = body.message;
  } catch {
    // a body that is not JSON leaves the status alone
  }
  throw new PlatformError(res.status, code, detail);
}

// committedOf is the committed document an answer carries: its parameters and its version, or null
// when it lacks either.
async function committedOf(res: Response): Promise<Loaded | null> {
  let body: unknown = null;
  try {
    body = await res.json();
  } catch {
    return null;
  }
  const parameters = (body as { parameters?: unknown } | null)?.parameters;
  const etag = res.headers.get("ETag") ?? "";
  return isObject(parameters) && etag !== "" ? { parameters, etag } : null;
}

// load reads the committed document.
export async function load(fetchFn: Fetch, token: () => string): Promise<Loaded> {
  const got = await committedOf(await send(fetchFn, token));
  // A save sends the parameters whole on their version: a read without either is the base of none.
  if (!got) throw new Error("the Application route answered without the committed parameters and their version, so nothing can be saved");
  return got;
}

const lost = (err: unknown): boolean => err instanceof PlatformError && (err.status === 412 || (err.status === 409 && err.code === "conflict"));

async function put(fetchFn: Fetch, token: () => string, base: Loaded, edit: (p: Params) => Params): Promise<Loaded> {
  const next: Params = { ...edit(structuredClone(base.parameters)) };
  if ("bindings" in base.parameters) next.bindings = structuredClone(base.parameters.bindings);
  else delete next.bindings;
  const headers = { "Content-Type": "application/json", "If-Match": base.etag };
  const res = await send(fetchFn, token, { method: "PUT", headers, body: JSON.stringify({ parameters: next }) });
  // An answer without the committed document (a change that changed nothing) is followed by the committed read.
  return (await committedOf(res)) ?? (await load(fetchFn, token));
}

// save applies edit to the committed document read, sends it with read's version and returns the
// committed document the answer carries (200 and 202 alike): the next edit starts from it. When
// another writer committed first it reads the committed document again and applies edit once more;
// edit throws when the change no longer applies, and its reason is what the save says. A second
// loss throws Conflict, a refusal PlatformError; nothing is saved then.
export async function save(fetchFn: Fetch, token: () => string, read: Loaded, edit: (p: Params) => Params): Promise<Loaded> {
  try {
    return await put(fetchFn, token, read, edit);
  } catch (err) {
    if (!lost(err)) throw err;
  }
  try {
    return await put(fetchFn, token, await load(fetchFn, token), edit);
  } catch (err) {
    if (!lost(err)) throw err;
  }
  const current = await load(fetchFn, token);
  throw new Conflict(current, changes(read.parameters, current.parameters));
}

const same = (a: unknown, b: unknown): boolean => JSON.stringify(a) === JSON.stringify(b);

const keysOf = (a: Params, b: Params): string[] => [...new Set([...Object.keys(a), ...Object.keys(b)])].sort();

// changes names what differs between two readings: each partner of definitions.partners by its id,
// every other key of definitions and of the parameters by name.
export function changes(before: Params, after: Params): string[] {
  const out: string[] = [];
  for (const k of keysOf(before, after)) {
    const a = before[k];
    const b = after[k];
    if (same(a, b)) continue;
    if (k !== "definitions" || !isObject(a) || !isObject(b)) {
      out.push(`${k} changed`);
      continue;
    }
    for (const d of keysOf(a, b)) {
      const x = a[d];
      const y = b[d];
      if (same(x, y)) continue;
      if (d !== "partners" || !Array.isArray(x) || !Array.isArray(y)) {
        out.push(`definitions.${d} changed`);
        continue;
      }
      const byId = (list: unknown[]): Map<string, unknown> => new Map(list.map((p) => [String((p as { id?: unknown } | null)?.id), p]));
      const was = byId(x);
      const now = byId(y);
      for (const id of [...new Set([...was.keys(), ...now.keys()])].sort()) {
        if (!now.has(id)) out.push(`partner ${id} removed`);
        else if (!was.has(id)) out.push(`partner ${id} added`);
        else if (!same(was.get(id), now.get(id))) out.push(`partner ${id} changed`);
      }
    }
  }
  return out;
}
