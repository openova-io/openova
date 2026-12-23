// Uploaded files, for a later request to name by id. The provider keeps none: Axon does, in the
// store of the responses, and sends the content with each request that names the file.
import type { FastifyInstance, FastifyRequest } from "fastify";
import { HttpError } from "../core.js";
import type { ResponseStore } from "../store.js";
import { Listed, pageOf } from "./listed.js";
import { bad, isObject, type Json, newId, nowSeconds, organizationOf, type RouteDeps, storeOf } from "./shared.js";

/** As base64 this is the most the provider takes in one request: a larger file could be kept, but never used. */
export const MAX_FILE_BYTES = 24 * 1024 * 1024;
/** What the form adds around the file. */
const FORM_BYTES = 64 * 1024;
/** The form has four fields. Each part costs time to read, whatever is in it. */
const MAX_PARTS = 16;

const FILE_ID = /^file-[0-9a-f]{32}$/;
const PURPOSES = ["assistants", "batch", "fine-tune", "vision", "user_data", "evals"];

type FileObject = Json & { id: string; filename: string; purpose: string; expires_at?: number };
interface Kept { file: FileObject; type: string; data: string }

/** The type by the content: clients send any name and mostly application/octet-stream. */
function typeOf(b: Buffer): string {
  const head = b.subarray(0, 12).toString("latin1");
  if (head.startsWith("%PDF-")) return "application/pdf";
  if (head.startsWith("\x89PNG\r\n\x1a\n")) return "image/png";
  if (head.startsWith("\xff\xd8\xff")) return "image/jpeg";
  if (/^GIF8[79]a/.test(head)) return "image/gif";
  if (/^RIFF[^]{4}WEBP/.test(head)) return "image/webp";
  try {
    if (!new TextDecoder("utf-8", { fatal: true }).decode(b).includes("\0")) return "text/plain";
  } catch {
    // no text
  }
  return "application/octet-stream";
}

const missing = (id: unknown, param: string, status = 404) => new HttpError(status, "file_not_found", `No such File object: ${typeof id === "string" ? id.slice(0, 100) : "the id is no string"}`, undefined, param);

/** One for each store: the changes of a list wait for each other. */
const lists = new WeakMap<ResponseStore, Listed<FileObject>>();
function filesOf(deps: RouteDeps): Listed<FileObject> {
  const store = storeOf(deps);
  let files = lists.get(store);
  if (!files) lists.set(store, (files = new Listed<FileObject>(store, "files")));
  return files;
}

/** A kept file, counted against the memory of all requests: its text and what is read out of it. */
async function load(files: Listed<FileObject>, request: FastifyRequest, id: unknown): Promise<Kept | undefined> {
  if (typeof id !== "string" || !FILE_ID.test(id)) return undefined;
  const organization = organizationOf(request);
  const value = await files.get(organization, id);
  if (value === undefined) return undefined;
  request.reserve(value.length * 2);
  try {
    const kept = JSON.parse(value) as Kept;
    if ((kept.file.expires_at ?? Infinity) > nowSeconds()) return kept;
    await files.remove(organization, id);
  } catch {
    // A file cut short by a crash counts as lost.
  }
  return undefined;
}

/** The files one request has read, by their id: named twice, read once. */
export type Files = Map<unknown, { filename: string; url: string }>;

/** Puts the content of an uploaded file where a message of chat form names it by `file_id`. */
export async function withFiles(deps: RouteDeps, request: FastifyRequest, messages: unknown, found: Files = new Map()): Promise<void> {
  if (!Array.isArray(messages)) return;
  const files = filesOf(deps);
  for (const [i, m] of messages.entries()) {
    if (!isObject(m) || !Array.isArray(m.content)) continue;
    for (const [j, part] of m.content.entries()) {
      const kind = isObject(part) && (part.type === "file" || part.type === "image_url") ? part.type : undefined;
      const named = kind && (part as Json)[kind];
      if (!isObject(named) || named.file_id === undefined || named.file_id === null) continue;
      let file = found.get(named.file_id);
      if (!file) {
        const kept = await load(files, request, named.file_id);
        if (!kept) throw missing(named.file_id, `messages[${i}].content[${j}].${kind}.file_id`, 400);
        file = { filename: kept.file.filename, url: `data:${kept.type};base64,${kept.data}` };
        found.set(named.file_id, file);
      }
      m.content[j] = kind === "file" ? { type: kind, file: { filename: file.filename, file_data: file.url } } : { type: kind, image_url: { url: file.url, detail: named.detail } };
    }
  }
}

/** What stands between the parts of a form. */
const BOUNDARY = /;\s*boundary=(?:"([\w'()+,./:=? -]{1,70})"|([\w'()+,./:=?-]{1,70}))\s*(?:;|$)/i;

/** Whether a form has more parts than a file needs; told from its bytes, before any part is read. */
function crowded(body: Buffer, boundary: string): boolean {
  const mark = `--${boundary}`;
  let parts = 0;
  for (let at = body.indexOf(mark); at >= 0; at = body.indexOf(mark, at + mark.length)) if (++parts > MAX_PARTS) return true;
  return false;
}

/** The seconds a caller gives a file, as `expires_after[seconds]` of the form. */
function expiryOf(form: FormData): number | undefined {
  const [anchor, seconds] = ["anchor", "seconds"].map((k) => form.get(`expires_after[${k}]`));
  if (anchor === null && seconds === null) return undefined;
  const s = Number(seconds);
  if (anchor !== "created_at") throw bad("Invalid 'expires_after.anchor': expected 'created_at'.", "expires_after.anchor");
  if (!Number.isInteger(s) || s < 3600 || s > 2592000) throw bad("Invalid 'expires_after.seconds': expected an integer from 3600 to 2592000.", "expires_after.seconds");
  return s;
}

export async function filesRoute(app: FastifyInstance, deps: RouteDeps): Promise<void> {
  const files = filesOf(deps);

  const find = async (request: FastifyRequest): Promise<Kept> => {
    const { id } = request.params as { id: string };
    const kept = await load(files, request, id);
    if (!kept) throw missing(id, "id");
    return kept;
  };

  // A scope of its own: no other route takes a form.
  await app.register(async (scope) => {
    scope.addContentTypeParser("multipart/form-data", { parseAs: "buffer" }, (_request, body, done) => done(null, body));

    scope.post("/v1/files", { bodyLimit: MAX_FILE_BYTES + FORM_BYTES }, async (request) => {
      if (!Buffer.isBuffer(request.body)) throw bad("The request must be a form of type multipart/form-data, with 'file' and 'purpose'.", null);
      // The parsed form and the base64 text are held beside the body.
      request.reserve(request.body.length * 3);
      const named = BOUNDARY.exec(request.headers["content-type"] as string);
      const boundary = named?.[1] ?? named?.[2];
      if (boundary === undefined) throw bad("The form could not be read: expected multipart/form-data with a boundary.", null);
      if (crowded(request.body, boundary)) throw bad(`The form has more than ${MAX_PARTS} parts.`, null);
      // It is read with the boundary that was counted, whatever else the header says.
      const type = `multipart/form-data; boundary="${boundary}"`;
      let form: FormData;
      try {
        form = await new Response(new Uint8Array(request.body), { headers: { "content-type": type } }).formData();
      } catch {
        throw bad("The form could not be read: expected multipart/form-data with a boundary.", null);
      }
      const upload = form.get("file");
      if (upload === null || typeof upload === "string") throw bad("Missing required parameter: 'file'.", "file");
      const purpose = form.get("purpose");
      if (purpose === null) throw bad("Missing required parameter: 'purpose'.", "purpose");
      if (typeof purpose !== "string" || !PURPOSES.includes(purpose)) throw bad(`Invalid value for 'purpose': supported values are ${PURPOSES.map((p) => `'${p}'`).join(", ")}.`, "purpose");
      const seconds = expiryOf(form);
      const content = Buffer.from(await upload.arrayBuffer());
      if (content.length === 0) throw bad("The file is empty.", "file");
      if (content.length > MAX_FILE_BYTES) throw new HttpError(413, "request_too_large", `A file may have at most ${MAX_FILE_BYTES} bytes.`, undefined, "file");

      const created_at = nowSeconds();
      const file: FileObject = {
        id: newId("file-"),
        object: "file",
        bytes: content.length,
        created_at,
        ...(seconds !== undefined && { expires_at: created_at + seconds }),
        filename: upload.name.slice(0, 255),
        purpose,
        status: "processed",
        status_details: null,
      };
      const value = JSON.stringify({ file, type: typeOf(content), data: content.toString("base64") } satisfies Kept);
      if (!(await files.keep(organizationOf(request), file, value))) throw new HttpError(413, "request_too_large", "The file is larger than this server keeps.", undefined, "file");
      return file;
    });
  });

  app.get("/v1/files", async (request) => {
    const query = request.query as Json;
    const now = nowSeconds();
    const asked = (f: FileObject) => (query.purpose === undefined || f.purpose === query.purpose) && (f.expires_at ?? Infinity) > now;
    return pageOf(await files.all(organizationOf(request)), query, { limit: 10_000, max: 10_000, order: "desc" }, async (f) => (asked(f) ? f : undefined));
  });

  app.get("/v1/files/:id", async (request) => (await find(request)).file);

  app.get("/v1/files/:id/content", async (request, reply) => {
    const kept = await find(request);
    // As a download of no type of its own: what a caller stored is never shown as a page of this server.
    return reply.type("application/octet-stream").header("x-content-type-options", "nosniff").send(Buffer.from(kept.data, "base64"));
  });

  app.delete("/v1/files/:id", async (request) => {
    const { file } = await find(request);
    await files.remove(organizationOf(request), file.id);
    return { id: file.id, object: "file", deleted: true };
  });
}
