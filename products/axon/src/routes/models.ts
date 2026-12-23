import type { FastifyInstance } from "fastify";
import { readFileSync } from "node:fs";
import { HttpError } from "../core.js";
import type { RouteDeps } from "./shared.js";

const DEFAULT_MODEL_LEN = 200000;

/** The served model names: the keys of the model map. The real name behind one is not told. */
export async function modelsRoute(app: FastifyInstance, deps: Pick<RouteDeps, "ctx" | "maxModelLen">): Promise<void> {
  const model = (id: string) => ({
    id,
    object: "model",
    created: 1700000000,
    owned_by: "openova",
    root: id,
    parent: null,
    max_model_len: deps.maxModelLen ?? DEFAULT_MODEL_LEN,
  });
  app.get("/v1/models", async () => ({ object: "list", data: Object.keys(deps.ctx.modelMap).map(model) }));
  // A wildcard, because a served name may hold a slash.
  app.get<{ Params: { "*": string } }>("/v1/models/*", async (request) => {
    const id = request.params["*"];
    if (id === "" || !Object.hasOwn(deps.ctx.modelMap, id)) {
      throw new HttpError(404, "model_not_found", `The model '${id.slice(0, 200)}' does not exist or you do not have access to it.`, undefined, "model");
    }
    return model(id);
  });
}

/** This package's version; one level above dist/ and src/ alike. */
export const VERSION: string = (() => {
  try {
    return String(JSON.parse(readFileSync(new URL("../../package.json", import.meta.url), "utf8")).version);
  } catch {
    return "0.0.0";
  }
})();

/** What a vLLM server answers beside /v1, for the probes of its clients. */
export async function healthRoute(app: FastifyInstance): Promise<void> {
  for (const path of ["/health", "/ping"]) app.get(path, async (_request, reply) => reply.code(200).send());
  app.post("/ping", async (_request, reply) => reply.code(200).send());
  app.get("/version", async () => ({ version: VERSION }));
}

const UNSUPPORTED = [
  "/v1/embeddings", "/v1/audio/*", "/v1/images/*", "/v1/moderations", "/v1/rerank", "/v1/score",
  "/v1/batches", "/v1/batches/*", "/v1/realtime", "/v1/realtime/*",
  "/v1/responses/input_tokens", "/v1/responses/compact",
  "/v1/uploads", "/v1/uploads/*", "/v1/vector_stores", "/v1/vector_stores/*", "/v1/containers", "/v1/containers/*", "/v1/videos", "/v1/videos/*",
  "/v1/fine_tuning/*", "/v1/evals", "/v1/evals/*", "/v1/assistants", "/v1/assistants/*", "/v1/threads", "/v1/threads/*",
  "/tokenize", "/detokenize", "/pooling", "/classify", "/rerank", "/score", "/v2/rerank",
];

/** Known endpoints of OpenAI and vLLM that Axon does not serve: a clear 404 rather than an unknown URL. */
export async function unsupportedRoute(app: FastifyInstance): Promise<void> {
  for (const path of UNSUPPORTED) {
    app.all(path, {
      // Before the body is read: an upload is refused for its endpoint, not for its content type.
      onRequest: async (request) => {
        throw new HttpError(404, "unsupported_endpoint", `${request.method} ${path.replace(/\/\*$/, "")} is not supported: this server serves chat completions, completions, responses, files and models.`);
      },
    }, async () => undefined);
  }
}
