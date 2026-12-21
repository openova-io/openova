import Fastify, { type FastifyInstance } from "fastify";
import { pathToFileURL } from "node:url";
import { type Config, loadConfig } from "./config.js";
import { KitUpstream } from "./upstream.js";
import { Turns, type TurnManager } from "./turns.js";
import { modelsRoute } from "./routes/models.js";
import { chatCompletionsRoute } from "./routes/chat-completions.js";
import { Credential, guarded, type CredentialReport } from "./credential.js";
import { followedLogins, OwnedLogin, Pool, type Login, type PoolReport } from "./pool.js";

/** The longest a SIGTERM may take before the process exits anyway. */
export const SHUTDOWN_GRACE_MS = 10000;

/** model (AXON_PORT): /v1/* only, for meter pods. admin (AXON_ADMIN_PORT): /healthz, /health, /stats. */
export interface Servers { model: FastifyInstance; admin: FastifyInstance; listen(host: string): Promise<void> }

/** What /stats reads of the credential owner; without one the state is absent. */
export interface CredentialView { state(): CredentialReport }
const NO_OWNER: CredentialView = { state: () => ({ state: "absent" }) };

/** What the admin listener reads and changes of the pool. */
export interface PoolView { report(): PoolReport; setStrategy(strategy: string): string }

export async function servers(config: Config, turns: TurnManager, logger = false, credential = NO_OWNER, pool?: PoolView): Promise<Servers> {
  const model = Fastify({ logger });
  const admin = Fastify({ logger });
  let up = false;

  // Liveness: 200 while the event loop runs, whatever the upstream state. Issue #2203: without
  // the liveness / readiness split an upstream TLS/DNS blip caused 97 restarts in 6h08m.
  admin.get("/healthz", async () => ({ status: "alive" }));

  // Readiness — 200 once both listeners are up, whatever the credential state,
  // so that callers receive the precise error body and not a connection error.
  admin.get("/health", async (_request, reply) => (up ? { status: "ok" } : reply.code(503).send({ status: "starting" })));

  // No authentication: the network policy admits catalyst-api pods to this port and nothing else.
  admin.get("/stats", async () => ({
    credential: credential.state(),
    turns: { ...turns.stats(), maxActive: config.maxActive, maxParked: config.maxParked },
    counters: turns.counters(),
    ...(pool ? { pool: pool.report() } : {}),
  }));

  // The balancing rule of the pool, changed while running: {"strategy": "least-utilized" | "fill-first" | "round-robin"}.
  admin.post("/pool/strategy", async (request, reply) => {
    if (!pool) return reply.code(404).send({ error: { message: "no pool", type: "not_found", code: "not_found" } });
    try {
      return { strategy: pool.setStrategy(String((request.body as { strategy?: unknown } | null)?.strategy ?? "")) };
    } catch (err) {
      const e = err as { status?: number; code?: string; message: string };
      return reply.code(e.status ?? 400).send({ error: { message: e.message, type: "invalid_request_error", code: e.code ?? "invalid_request" } });
    }
  });

  // No caller keys: the network policy in front of Axon is the fence.
  await modelsRoute(model, config.modelMap);
  await chatCompletionsRoute(model, turns);

  return {
    model,
    admin,
    async listen(host: string) {
      await model.listen({ port: config.port, host });
      await admin.listen({ port: config.adminPort, host });
      up = true;
    },
  };
}

/** SIGTERM: stop accepting, close every chain (open requests get their error), exit; after graceMs exit anyway. */
export async function stop(
  s: Pick<Servers, "model" | "admin">,
  turns: TurnManager,
  exit: (code: number) => void,
  graceMs = SHUTDOWN_GRACE_MS,
): Promise<void> {
  let exited = false;
  const leave = (code: number) => {
    if (exited) return;
    exited = true;
    clearTimeout(timer);
    exit(code);
  };
  const timer = setTimeout(() => leave(1), graceMs);
  try {
    const closing = Promise.all([s.model.close(), s.admin.close()]);
    await turns.shutdown();
    await closing;
  } finally {
    leave(0);
  }
}

async function main(): Promise<void> {
  const config = loadConfig();
  const say = (tag: string) => (line: string) => console.log(`[${tag}] ${line}`);
  // Owned: the one refresher of its credential. Followed: renewed by another party, only read here.
  const owned: Credential[] = [];
  let logins: Login[];
  if (config.pool.loginsDir) {
    logins = followedLogins(config.pool.loginsDir, config.pool.loginFiles, config.pool.exclude);
    if (logins.length === 0) throw new Error(`no login in ${config.pool.loginsDir}`);
  } else {
    const credential = new Credential({ ...config.credential, log: say("credential") });
    credential.load();
    owned.push(credential);
    logins = [new OwnedLogin("e1", credential)];
  }
  const pool = new Pool(logins, { ...config.pool, log: say("pool") });
  // Each run gets the access token of the login the pool picks, alone.
  const turns = new Turns({ ...config, upstream: new KitUpstream(), logins: pool });
  const s = await servers(config, guarded(turns, { accessToken: () => (pool.check(), "") }), true, { state: () => pool.credentialSummary() }, pool);
  const log = s.model.log;
  log.info(`Models: ${Object.keys(config.modelMap).join(", ")}`);
  log.info(`Logins: ${pool.report().order.join(", ")} (${config.pool.loginsDir ? "followed" : "owned"}), strategy ${config.pool.strategy}`);
  for (const c of owned) void c.start();
  void pool.start();

  let stopping = false;
  const shutdown = () => {
    if (stopping) return;
    stopping = true;
    for (const c of owned) c.stop();
    pool.stop();
    void stop(s, turns, (code) => process.exit(code));
  };
  process.on("SIGTERM", shutdown);
  process.on("SIGINT", shutdown);

  try {
    await s.listen(config.host);
    log.info(`Axon listening on port ${config.port} (models) and ${config.adminPort} (admin)`);
  } catch (err) {
    log.error(err);
    process.exit(1);
  }
}

// Run only as the entry point: the tests import servers() and stop().
if (process.argv[1] !== undefined && import.meta.url === pathToFileURL(process.argv[1]).href) await main();
