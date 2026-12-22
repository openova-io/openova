// What every route shares on the wire: the OpenAI error body for every failure, the response
// headers of the OpenAI API, and the API keys.
import type { FastifyError, FastifyInstance, FastifyReply, FastifyRequest, FastifyServerOptions } from "fastify";
import { createHash, randomUUID, timingSafeEqual } from "node:crypto";
import type { Socket } from "node:net";
import { Transform } from "node:stream";
import { Disconnected, HttpError } from "./core.js";

declare module "fastify" {
  interface FastifyRequest {
    /** Counts bytes this request keeps in memory until its answer is written; throws when there is no room. */
    reserve(bytes: number): void;
  }
}

export interface ErrorBody { error: { message: string; type: string; param: string | null; code: string } }

export function errorType(status: number): string {
  if (status === 401) return "authentication_error";
  if (status === 429) return "rate_limit_error";
  return status < 500 ? "invalid_request_error" : "server_error";
}

export function errorBody(err: HttpError): ErrorBody {
  return { error: { message: err.message, type: errorType(err.status), param: err.param, code: err.code } };
}

/** Any thrown value as the error the caller sees; the text of an unexpected one stays in the log. */
export function toHttpError(err: unknown): HttpError {
  if (err instanceof HttpError) return err;
  const e = err as Partial<FastifyError> | null;
  switch (e?.code) {
    case "FST_ERR_CTP_BODY_TOO_LARGE":
      return new HttpError(413, "request_too_large", "The request body is larger than the server accepts.");
    case "FST_ERR_CTP_INVALID_MEDIA_TYPE":
      return new HttpError(415, "unsupported_media_type", "Unsupported media type: send the body with the header 'Content-Type: application/json'.");
    case "FST_ERR_BAD_URL":
    case "FST_ERR_MAX_PARAM_LENGTH":
      return new HttpError(400, "invalid_request", "The request URL is malformed.");
  }
  // A body nested thousands of levels deep overflows the recursion of JSON.stringify.
  if (err instanceof RangeError && /call stack/i.test(err.message)) return new HttpError(400, "invalid_request", "The request body is nested too deeply.");
  if (typeof e?.statusCode === "number" && e.statusCode >= 400 && e.statusCode < 500) {
    return new HttpError(e.statusCode, "invalid_request", "The request could not be read.");
  }
  return new HttpError(500, "internal_error", "The server had an error while processing your request.");
}

/**
 * About what the text costs once parsed, over its own bytes: an object of two characters takes far more
 * memory than they do. The figures cover what the routes build from it too.
 */
function parsedCost(text: string): number {
  let cost = 0;
  for (let i = 0; i < text.length; i++) {
    const c = text.charCodeAt(i);
    if (c === 0x7b || c === 0x5b) cost += 256; // { [
    else if (c === 0x2c) cost += 32; // ,
    else if (c === 0x3a) cost += 48; // : a key of its own costs more than its text
  }
  return cost;
}

const REQUEST_ID = /^[A-Za-z0-9._-]{1,128}$/;

/** The caller's x-request-id when it is safe to repeat in a header and a log line, else a new one. */
function requestId(header: unknown): string {
  return typeof header === "string" && REQUEST_ID.test(header) ? header : `req_${randomUUID().replaceAll("-", "")}`;
}

function baseHeaders(request: FastifyRequest, reply: FastifyReply): void {
  reply.header("x-request-id", request.id);
  reply.header("openai-version", "2020-10-01");
}

/** Answers a failure that came before the response started. */
function sendError(error: unknown, request: FastifyRequest, reply: FastifyReply): void {
  if (error instanceof Disconnected) {
    reply.hijack();
    reply.raw.destroy();
    return;
  }
  const err = toHttpError(error);
  if (err.status >= 500 && !(error instanceof HttpError)) request.log.error(error);
  if (err.retryAfter !== undefined) reply.header("retry-after", String(Math.max(1, Math.ceil(err.retryAfter))));
  if (err.status === 401) reply.header("www-authenticate", "Bearer");
  void reply.code(err.status).type("application/json; charset=utf-8").send(errorBody(err));
}

/** Bytes that are not HTTP never reach a route; Node would answer them without a body. */
function clientError(error: NodeJS.ErrnoException, socket: Socket): void {
  if (error.code === "ECONNRESET" || socket.destroyed) return;
  if (!socket.writable) return void socket.destroy();
  const status = error.code === "HPE_HEADER_OVERFLOW" ? 431 : error.code === "ERR_HTTP_REQUEST_TIMEOUT" ? 408 : 400;
  const reason = { 400: "Bad Request", 408: "Request Timeout", 431: "Request Header Fields Too Large" }[status];
  const body = JSON.stringify(errorBody(new HttpError(status, "invalid_request", `The request could not be read: ${reason}.`)));
  socket.end(`HTTP/1.1 ${status} ${reason}\r\ncontent-type: application/json; charset=utf-8\r\ncontent-length: ${Buffer.byteLength(body)}\r\nconnection: close\r\n\r\n${body}`);
}

/** The longest a request may take to arrive; the time of the answer does not count. Node's own limit for the headers is 60 s. */
export const RECEIVE_TIMEOUT_MS = 120_000;

/** Options only the constructor takes: `Fastify({ logger, ...HTTP_OPTIONS })`. */
export const HTTP_OPTIONS = {
  requestTimeout: RECEIVE_TIMEOUT_MS,
  // Fastify answers these two in its own shape otherwise.
  frameworkErrors: (error: FastifyError, request: FastifyRequest, reply: FastifyReply) => {
    baseHeaders(request, reply);
    sendError(error, request, reply);
  },
  return503OnClosing: false,
  clientErrorHandler: clientError as FastifyServerOptions["clientErrorHandler"],
  genReqId: (raw: { headers: Record<string, unknown> }) => requestId(raw.headers["x-request-id"]),
} satisfies FastifyServerOptions;

export interface HttpOptions {
  /** Accepted bearer keys of /v1/*; none = open (the network policy is the fence). */
  apiKeys?: string[];
  /** Bytes all open requests may hold together. */
  maxBufferBytes?: number;
}

const pathOf = (url: string) => url.split(/[?#]/, 1)[0].slice(0, 200);

/** True when a real path fits a route pattern (`:x` one segment, a last `*` the rest). */
function fits(pattern: string[], path: string[]): boolean {
  const open = pattern.at(-1) === "*";
  if (open ? path.length < pattern.length : path.length !== pattern.length) return false;
  return pattern.every((p, i) => p === "*" || (p.startsWith(":") ? path[i] !== "" : p === path[i]));
}

/** Call it before the routes are added: it watches them to tell 405 from 404. */
export function registerHttp(app: FastifyInstance, o: HttpOptions = {}): void {
  const digest = (key: string) => createHash("sha256").update(key).digest();
  const keys = (o.apiKeys ?? []).filter((k) => k !== "").map(digest);
  const known: { methods: string[]; pattern: string[] }[] = [];

  const maxBuffer = o.maxBufferBytes ?? 256 * 1024 * 1024;
  let buffered = 0;
  const account = (request: FastifyRequest, reply: FastifyReply) => {
    let own = 0;
    let closed = false;
    reply.raw.once("close", () => {
      closed = true;
      buffered -= own;
    });
    request.reserve = (bytes) => {
      if (closed) throw new Disconnected();
      if (own + bytes > maxBuffer) throw new HttpError(413, "request_too_large", "The request is larger than the server accepts.");
      if (buffered + bytes > maxBuffer) throw new HttpError(429, "rate_limit_exceeded", "The server holds too many large requests at the moment.", 5);
      own += bytes;
      buffered += bytes;
    };
  };

  app.setGenReqId((raw) => requestId(raw.headers["x-request-id"]));
  app.addHook("onRoute", (route) => {
    known.push({ methods: [route.method].flat(), pattern: route.url.split("/") });
  });

  const authorize = (request: FastifyRequest) => {
    if (keys.length === 0) return;
    // The matched pattern decides, not the raw URL: the router also decodes /%76%31/models.
    if (!(request.routeOptions.url ?? pathOf(request.url)).startsWith("/v1")) return;
    const given = /^Bearer +(\S+) *$/i.exec(request.headers.authorization ?? "")?.[1];
    if (given === undefined) {
      throw new HttpError(401, "invalid_api_key", "You didn't provide an API key. You need to provide your API key in an Authorization header using Bearer auth (i.e. Authorization: Bearer YOUR_KEY).");
    }
    const mine = digest(given);
    let ok = false;
    for (const key of keys) ok = timingSafeEqual(key, mine) || ok;
    if (!ok) throw new HttpError(401, "invalid_api_key", "Incorrect API key provided.");
  };

  const unknown = (request: FastifyRequest, reply: FastifyReply): HttpError => {
    const path = pathOf(request.url);
    const parts = path.split("/");
    const methods = [...new Set(known.filter((r) => fits(r.pattern, parts)).flatMap((r) => r.methods))];
    if (methods.length === 0) return new HttpError(404, "unknown_url", `Unknown request URL: ${request.method} ${path}`);
    reply.header("allow", methods.join(", "));
    return new HttpError(405, "method_not_supported", `Not allowed to ${request.method} on ${path}. (HINT: Perhaps you meant to use a different HTTP method?)`);
  };

  app.decorateRequest("reserve", () => {});
  app.addHook("onRequest", async (request, reply) => {
    baseHeaders(request, reply);
    authorize(request);
    // Here, before the body is read: an unknown URL is a 404 whatever its content type.
    if (request.is404) throw unknown(request, reply);
    account(request, reply);
    // A body declared over the route's limit is refused unread.
    const declared = Number(request.headers["content-length"]);
    if (declared <= request.routeOptions.bodyLimit) request.reserve(declared);
  });
  // A body of undeclared length is counted as it comes.
  app.addHook("preParsing", (request, _reply, payload, done) => {
    if (request.headers["transfer-encoding"] === undefined) return done(null, payload);
    const counted = new Transform({
      transform(chunk: Buffer, _encoding, next) {
        try {
          request.reserve(chunk.length);
          next(null, chunk);
        } catch (err) {
          next(err as Error);
        }
      },
    });
    payload.once("error", (err) => counted.destroy(err));
    // Fastify stops listening once it has refused a body; the rest is read away.
    counted.on("error", () => void payload.unpipe(counted).resume());
    done(null, payload.pipe(counted));
  });
  app.addHook("onSend", async (_request, reply) => {
    reply.header("openai-processing-ms", String(Math.round(reply.elapsedTime)));
  });
  app.setNotFoundHandler((request, reply) => sendError(unknown(request, reply), request, reply));
  app.setErrorHandler((error, request, reply) => sendError(error, request, reply));

  // JSON only. An empty body is let through: the SDKs send DELETE with a JSON content type and no body.
  const parse = app.getDefaultJsonParser("error", "error");
  app.removeContentTypeParser(["application/json", "text/plain"]);
  app.addContentTypeParser("application/json", { parseAs: "string" }, (request, text, done) => {
    if (text === "") return done(null, undefined);
    try {
      request.reserve(parsedCost(text as string));
    } catch (err) {
      return done(err as Error);
    }
    void parse(request, text as string, (err, body) => {
      if (!err) return done(null, body);
      done(new HttpError(400, "invalid_request", "We could not parse the JSON body of your request. The server expects a valid JSON object, sent with the header 'Content-Type: application/json'."));
    });
  });
}
