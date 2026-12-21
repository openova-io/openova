import { STRATEGIES, type Strategy } from "./pool.js";

export interface Config {
  /** The address both listeners bind (a lab host binds 127.0.0.1). */
  host: string;
  /** The model listener (/v1/* only) and the admin listener (/healthz, /health, /stats). */
  port: number;
  adminPort: number;
  /** Upstream model name to the kit's model value; a name outside the map is not served. */
  modelMap: Record<string, string>;
  /** Runs generating at once; runs waiting for tool results (beyond it the oldest is closed). */
  maxActive: number;
  maxParked: number;
  /** Requests waiting for an active slot (beyond it 429 at once), and the longest wait before 429. */
  queueMax: number;
  queueWaitMs: number;
  /** Longest wait for tool results before a parked run is closed. */
  parkTtlMs: number;
  /** Longest single model step before 504. */
  stepTimeoutMs: number;
  /** The simulation credential and its one owner (src/credential.ts). */
  credential: CredentialConfig;
  /** The logins behind this Axon and the rule that picks one per run (src/pool.ts). */
  pool: PoolConfig;
}

/**
 * Without loginsDir the pool is the one owned credential above. With it, every folder of
 * loginsDir holding a .credentials.json is a followed login (renewed by another party, never
 * by Axon); loginFiles join the login of the account they hold (a host's live sign-in).
 */
export interface PoolConfig {
  strategy: Strategy;
  order: string[];
  capFiveHour: number;
  capWeek: number;
  usagePollMs: number;
  loginsDir: string;
  loginFiles: string[];
  exclude: string[];
}

/** The document mounted by CSI (read once at start), where refreshed documents are written back
 * (`<mount>/data/<path>` of OpenBao's KV store), the Kubernetes-auth role of that write, and the refresh margin. */
export interface CredentialConfig {
  file: string;
  kvPath: string;
  role: string;
  openbaoAddr: string;
  refreshMarginMs: number;
}

/** The start values. A Sovereign changes them through the environment, never here. */
export const DEFAULTS = {
  port: 3000,
  adminPort: 3001,
  maxActive: 4,
  maxParked: 8,
  queueMax: 16,
  queueWaitMs: 30000,
  parkTtlMs: 600000,
  stepTimeoutMs: 1800000,
  refreshMarginMs: 600000,
  strategy: "least-utilized",
  capFiveHour: 95,
  capWeek: 98,
  usagePollMs: 180000,
} as const;

const DEFAULT_MODEL_MAP = '{"sim-default":"claude-sonnet-4-6","sim-fast":"claude-haiku-4-5-20251001"}';

function positiveInt(name: string, value: string): number {
  const n = Number(value);
  if (!Number.isInteger(n) || n <= 0) throw new Error(`${name} must be a positive whole number`);
  return n;
}

function percent(name: string, value: string): number {
  const n = Number(value);
  if (!Number.isFinite(n) || n <= 0 || n > 100) throw new Error(`${name} must be a percentage above 0, at most 100`);
  return n;
}

const list = (value: string | undefined) => (value ?? "").split(",").map((v) => v.trim()).filter(Boolean);

function strategy(value: string): Strategy {
  if (!(STRATEGIES as readonly string[]).includes(value)) throw new Error(`AXON_POOL_STRATEGY must be one of ${STRATEGIES.join(", ")}`);
  return value as Strategy;
}

function modelMap(value: string): Record<string, string> {
  let map: unknown;
  try {
    map = JSON.parse(value);
  } catch {
    throw new Error("AXON_MODEL_MAP must be a JSON object");
  }
  if (typeof map !== "object" || map === null || Array.isArray(map)) {
    throw new Error("AXON_MODEL_MAP must be a JSON object");
  }
  const entries = Object.entries(map);
  if (entries.length === 0 || entries.some(([, v]) => typeof v !== "string" || v === "")) {
    throw new Error("AXON_MODEL_MAP must map at least one name to a model");
  }
  return Object.fromEntries(entries) as Record<string, string>;
}

export function loadConfig(env: NodeJS.ProcessEnv = process.env): Config {
  const int = (name: string, fallback: number) => positiveInt(name, env[name] ?? String(fallback));
  const config: Config = {
    host: env.AXON_HOST || "0.0.0.0",
    port: int("AXON_PORT", DEFAULTS.port),
    adminPort: int("AXON_ADMIN_PORT", DEFAULTS.adminPort),
    modelMap: modelMap(env.AXON_MODEL_MAP ?? DEFAULT_MODEL_MAP),
    maxActive: int("AXON_MAX_ACTIVE", DEFAULTS.maxActive),
    maxParked: int("AXON_MAX_PARKED", DEFAULTS.maxParked),
    queueMax: int("AXON_QUEUE_MAX", DEFAULTS.queueMax),
    queueWaitMs: int("AXON_QUEUE_WAIT_MS", DEFAULTS.queueWaitMs),
    parkTtlMs: int("AXON_PARK_TTL_MS", DEFAULTS.parkTtlMs),
    stepTimeoutMs: int("AXON_STEP_TIMEOUT_MS", DEFAULTS.stepTimeoutMs),
    credential: {
      file: env.AXON_CREDENTIAL_FILE || "/var/run/secrets/openova/model-credential",
      kvPath: env.AXON_CREDENTIAL_KV_PATH || "mounted/data/axon/sa/axon/model-credential/e1",
      role: env.AXON_CREDENTIAL_ROLE || "axon-credential",
      openbaoAddr: (env.OPENBAO_ADDR || "https://openbao.openbao.svc.cluster.local:8202").replace(/\/+$/, ""),
      refreshMarginMs: int("AXON_REFRESH_MARGIN_MS", DEFAULTS.refreshMarginMs),
    },
    pool: {
      strategy: strategy(env.AXON_POOL_STRATEGY || DEFAULTS.strategy),
      order: list(env.AXON_POOL_ORDER),
      capFiveHour: percent("AXON_POOL_CAP_FIVE_HOUR", env.AXON_POOL_CAP_FIVE_HOUR ?? String(DEFAULTS.capFiveHour)),
      capWeek: percent("AXON_POOL_CAP_WEEK", env.AXON_POOL_CAP_WEEK ?? String(DEFAULTS.capWeek)),
      usagePollMs: int("AXON_USAGE_POLL_MS", DEFAULTS.usagePollMs),
      loginsDir: env.AXON_LOGINS_DIR || "",
      loginFiles: list(env.AXON_LOGIN_FILES),
      exclude: list(env.AXON_LOGINS_EXCLUDE),
    },
  };
  if (config.pool.loginFiles.length > 0 && !config.pool.loginsDir) throw new Error("AXON_LOGIN_FILES needs AXON_LOGINS_DIR");
  if (config.adminPort === config.port) throw new Error("AXON_ADMIN_PORT must differ from AXON_PORT");
  if (!/^[^/]+\/data\/[^/]/.test(config.credential.kvPath)) {
    throw new Error("AXON_CREDENTIAL_KV_PATH must be <mount>/data/<path>");
  }
  return config;
}
