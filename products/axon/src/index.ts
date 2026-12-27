// Axon put together: the logins, the pool, the engine on the agent kit, and the two listeners.
import Fastify, { type FastifyInstance } from "fastify";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { type Config, loadConfig } from "./config.js";
import type { Engine, Upstream } from "./core.js";
import { Credential } from "./credential.js";
import { AxonEngine } from "./engine.js";
import { HTTP_OPTIONS, registerHttp } from "./http.js";
import { Metrics, metricsRoute } from "./metrics.js";
import { followedLogins, OwnedLogin, Pool } from "./pool.js";
import { chatCompletionsRoute } from "./routes/chat-completions.js";
import { completionsRoute } from "./routes/completions.js";
import { filesRoute } from "./routes/files.js";
import { healthRoute, modelsRoute, unsupportedRoute } from "./routes/models.js";
import { responsesRoute } from "./routes/responses.js";
import type { RouteDeps } from "./routes/shared.js";
import { NO_LOGINS, StandIn } from "./stand-in.js";
import { LruStore } from "./store.js";
import { KitUpstream } from "./upstream.js";

/** The longest a SIGTERM may take before the process exits anyway. */
export const SHUTDOWN_GRACE_MS = 10000;

/** What a test replaces; none of it is a setting. */
export interface Parts {
  /** The provider; the agent kit by default. */
  upstream?: Upstream;
  /** Reads the usage meters and renews the owned credentials. */
  fetch?: typeof fetch;
  /** Fastify's request log. */
  logger?: boolean;
  log?: (tag: string, line: string) => void;
}

export interface Axon {
  /** AXON_PORT: the API of the callers. */
  model: FastifyInstance;
  /** AXON_ADMIN_PORT: /healthz, /health, /stats, /metrics, /pool/strategy. */
  admin: FastifyInstance;
  pool: Pool;
  engine: Engine;
  listen(): Promise<void>;
  /**
   * Stops accepting, ends the open requests with their error and every child, and gives the exit
   * code: 0, or 1 when that took longer than the grace.
   */
  stop(graceMs?: number): Promise<number>;
}

export async function createAxon(config: Config, parts: Parts = {}): Promise<Axon> {
  const { logger = false, log = () => {} } = parts;
  const say = (tag: string) => (line: string) => log(tag, line);
  const outside = parts.fetch ? { fetch: parts.fetch } : {};

  // Owned: Axon is the one refresher of each. Followed: renewed by another party, only read here;
  // a folder that joins or leaves the store does so without a restart.
  const { loginsDir, loginFiles, exclude } = config.pool;
  const source = loginsDir ? () => followedLogins(loginsDir, loginFiles, exclude) : undefined;
  const owned = source ? [] : config.credentials.map((c) => ({ name: c.name, credential: new Credential({ ...c, models: [...new Set(Object.values(config.modelMap))], ...outside, log: say(`credential ${c.name}`) }) }));
  // An empty document stops nothing: its login takes no run until there is one.
  for (const { credential } of owned) credential.load();
  const logins = source ? source() : owned.map((o) => new OwnedLogin(o.name, o.credential));
  const pool = new Pool(logins, { ...config.pool, ...outside, source, log: say("pool") });

  const { maxActive, queueMax, queueWaitMs, stepTimeoutMs, affinityMax } = config;
  const limits = { maxActive, queueMax, queueWaitMs, stepTimeoutMs, affinityMax };
  const runner = new AxonEngine({ upstream: parts.upstream ?? new KitUpstream({ warmMax: config.warmMax, warmIdleMs: config.warmIdleMs }), logins: pool, ...limits });
  // The same engine and the same limits, so a product meets what it will meet later.
  const standIn = new StandIn();
  const understudy = new AxonEngine({ upstream: standIn, logins: NO_LOGINS, ...limits });
  /** Only while nothing is stored: when a login fails or cannot be read, a made-up answer would hide it. Never for followed logins. */
  const standsIn = () => config.standIn && owned.length > 0 && !owned.some((o) => o.credential.stored);
  const engine: Engine = {
    async generate(g, sink, signal) {
      if (standsIn()) {
        g.emulated.push("model");
        standIn.check(g.spec);
        return understudy.generate(g, sink, signal);
      }
      // Without a valid login the 503 comes at once, not after a wait in the queue.
      pool.check();
      return runner.generate(g, sink, signal);
    },
    stats: () => runner.stats(),
    shutdown: async () => void (await Promise.all([runner.shutdown(), understudy.shutdown()])),
  };

  const metrics = new Metrics({ engine, logins: () => pool.report().logins });
  const { stateDir, ttlMs, maxBytes } = config.responses;
  const store = new LruStore({ ttlMs, maxBytes, dir: stateDir ? join(stateDir, "responses") : undefined, log: say("responses") });
  const deps: RouteDeps = {
    engine,
    ctx: { modelMap: config.modelMap, cacheTtl: config.cacheTtl, defaultMaxTokens: config.defaultMaxTokens },
    store,
    metrics,
  };

  const model = Fastify({ logger, ...HTTP_OPTIONS });
  registerHttp(model, { apiKeys: config.apiKeys, maxBufferBytes: config.maxBufferBytes });
  await chatCompletionsRoute(model, deps);
  await completionsRoute(model, deps);
  await filesRoute(model, deps);
  await responsesRoute(model, deps);
  await modelsRoute(model, deps);
  await healthRoute(model);
  await unsupportedRoute(model);
  await metricsRoute(model, metrics);

  // No keys here: the network policy admits catalyst-api to this port and nothing else, and a lab host binds the loopback.
  const admin = Fastify({ logger, ...HTTP_OPTIONS });
  registerHttp(admin);
  let up = false;

  // Liveness: 200 while the event loop runs, whatever the upstream state. Issue #2203: without
  // the liveness / readiness split an upstream TLS/DNS blip caused 97 restarts in 6h08m.
  admin.get("/healthz", async () => ({ status: "alive" }));

  // Readiness: 200 once both listeners are up, whatever the credential state,
  // so that callers receive the precise error body and not a connection error.
  admin.get("/health", async (_request, reply) => (up ? { status: "ok" } : reply.code(503).send({ status: "starting" })));

  // catalyst-api reads `credential`, whose state is one of the five of src/credential.ts.
  // `standIn` counts apart: nothing it answers has reached a provider.
  admin.get("/stats", async () => ({ credential: pool.credentialSummary(), engine: engine.stats(), pool: pool.report(), standIn: { answers: standsIn(), ...understudy.stats() } }));

  // The balancing rule of the pool, changed while running: {"strategy": "least-utilized" | "fill-first" | "round-robin"}.
  admin.post("/pool/strategy", async (request) => ({ strategy: pool.setStrategy(String((request.body as { strategy?: unknown } | null | undefined)?.strategy ?? "")) }));

  await metricsRoute(admin, metrics);

  let stopping: Promise<number> | undefined;
  return {
    model,
    admin,
    pool,
    engine,
    async listen() {
      for (const { credential } of owned) void credential.start();
      void pool.start();
      await model.listen({ port: config.port, host: config.host });
      await admin.listen({ port: config.adminPort, host: config.host });
      up = true;
    },
    stop(graceMs = SHUTDOWN_GRACE_MS) {
      return (stopping ??= (async () => {
        up = false;
        for (const { credential } of owned) credential.stop();
        pool.stop();
        let timer: ReturnType<typeof setTimeout> | undefined;
        const late = new Promise<number>((resolve) => (timer = setTimeout(() => resolve(1), graceMs)));
        const clean = Promise.all([model.close(), admin.close(), engine.shutdown()]).then(() => 0, () => 1);
        return Promise.race([clean, late]).finally(() => clearTimeout(timer));
      })());
    },
  };
}

async function main(): Promise<void> {
  const config = loadConfig();
  const axon = await createAxon(config, { logger: true, log: (tag, line) => console.log(`[${tag}] ${line}`) });
  const log = axon.model.log;

  const shutdown = () => void axon.stop().then((code) => process.exit(code));
  process.on("SIGTERM", shutdown);
  process.on("SIGINT", shutdown);

  log.info(`Models: ${Object.keys(config.modelMap).join(", ")}`);
  log.info(`Logins: ${axon.pool.report().order.join(", ") || "none yet"} (${config.pool.loginsDir ? "followed" : "owned"}), strategy ${config.pool.strategy}`);
  if (config.standIn) log.info("While no login is stored, the stand-in answers: no model is asked");
  log.info(config.apiKeys.length > 0 ? `Caller keys: ${config.apiKeys.length}` : "Caller keys: none, /v1 is open to whoever reaches the port");
  try {
    await axon.listen();
    log.info(`Axon listening on port ${config.port} (models) and ${config.adminPort} (admin)`);
  } catch (err) {
    log.error(err);
    process.exit(1);
  }
}

// Run only as the entry point: the tests import createAxon().
if (process.argv[1] !== undefined && import.meta.url === pathToFileURL(process.argv[1]).href) await main();
