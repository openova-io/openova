// Every setting of Axon, read from the environment once at start. A wrong value stops the start with
// the name of its variable: a typing error never becomes a silent default. No message quotes a key.
import { readFileSync } from "node:fs";
import type { CacheTtl } from "./core.js";
import { STRATEGIES, type Strategy } from "./pool.js";

export interface Config {
  /** The address both listeners bind (a lab host binds 127.0.0.1). */
  host: string;
  /** The model listener (/v1/*) and the admin listener (/healthz, /health, /stats). */
  port: number;
  adminPort: number;
  /** Caller keys (Authorization: Bearer) of /v1/*; empty: open, and the network is the fence. */
  apiKeys: string[];
  /** Served model name to the provider's model; a name outside the map is not served. */
  modelMap: Record<string, string>;
  /** The output limit of a request that names none. */
  defaultMaxTokens: number;
  /** How long the provider keeps a prompt prefix, unless a request says otherwise. */
  cacheTtl: CacheTtl;
  /** How many conversation keys are remembered with the login that holds their cache. */
  affinityMax: number;
  /** Runs generating at once. */
  maxActive: number;
  /** Requests waiting for an active slot (beyond it 429 at once), and the longest wait before 429. */
  queueMax: number;
  queueWaitMs: number;
  /** Request bodies, and the kept conversations they name, held at once; beyond it 429. */
  maxBufferBytes: number;
  /** Longest single answer before 504. */
  stepTimeoutMs: number;
  /** While no login is stored, a stand-in answers in the place of a model (src/stand-in.ts), instead of the 503. */
  standIn: boolean;
  /** Children started ahead of the next request (0: none), and how long an unused one lives. */
  warmMax: number;
  warmIdleMs: number;
  /** Stored answers of /v1/responses. */
  responses: ResponsesConfig;
  /** The logins Axon owns, in order (src/credential.ts); unused when pool.loginsDir is set. */
  credentials: OwnedLoginConfig[];
  /** The logins behind this Axon and the rule that picks one per run (src/pool.ts). */
  pool: PoolConfig;
}

export interface ResponsesConfig {
  /** Folder of the stored answers; empty: memory only, lost at a restart. */
  stateDir: string;
  ttlMs: number;
  /** Beyond it the least recently used answers leave the memory. */
  maxBytes: number;
}

/**
 * Without loginsDir the pool is the owned logins (credentials). With it, every folder of
 * loginsDir holding a .credentials.json is a followed login (renewed by another party, never
 * by Axon); loginFiles join the login of the account they hold (a host's live sign-in).
 */
export interface PoolConfig {
  strategy: Strategy;
  /** Fill-first order; owned logins default to the order they are listed in. */
  order: string[];
  capFiveHour: number;
  capWeek: number;
  usagePollMs: number;
  loginsDir: string;
  loginFiles: string[];
  exclude: string[];
}

/** The document mounted by CSI (read at start, and until there is one), where refreshed documents are written back
 * (`<mount>/data/<path>` of OpenBao's KV store), the Kubernetes-auth role of that write, and the refresh margin. */
export interface CredentialConfig {
  file: string;
  kvPath: string;
  role: string;
  openbaoAddr: string;
  refreshMarginMs: number;
}
/** One owned login. Its document has this one refresher. */
export interface OwnedLoginConfig extends CredentialConfig { name: string }

/** The start values. A Sovereign changes them through the environment, never here. */
export const DEFAULTS = {
  port: 3000,
  adminPort: 3001,
  defaultMaxTokens: 32000,
  cacheTtl: "5m",
  affinityMax: 10000,
  maxActive: 4,
  queueMax: 16,
  queueWaitMs: 30000,
  maxBufferMb: 256,
  stepTimeoutMs: 1800000,
  warmMax: 2,
  warmIdleMs: 300000,
  responseTtlMs: 86400000,
  responseStoreMb: 64,
  refreshMarginMs: 600000,
  strategy: "least-utilized",
  capFiveHour: 95,
  capWeek: 98,
  usagePollMs: 180000,
} as const;

/** The first owned login: its file and path are the settings themselves, every other login's derive from them. */
export const FIRST_LOGIN = "e1";

const DEFAULT_MODEL_MAP = '{"sim-default":"claude-sonnet-4-6","sim-fast":"claude-haiku-4-5-20251001"}';
/** setTimeout fires at once beyond this delay, so no waiting time may exceed it. */
const MAX_TIMER_MS = 2147483647;

function whole(name: string, value: string, min: number, max: number): number {
  const n = /^\d+$/.test(value.trim()) ? Number(value) : NaN;
  if (!(n >= min && n <= max)) {
    const what = min === 0 ? "a whole number, 0 or more" : "a positive whole number";
    throw new Error(`${name} must be ${what}${max < Number.MAX_SAFE_INTEGER ? `, at most ${max}` : ""}`);
  }
  return n;
}

function percent(name: string, value: string): number {
  const n = Number(value);
  if (!Number.isFinite(n) || n <= 0 || n > 100) throw new Error(`${name} must be a percentage above 0, at most 100`);
  return n;
}

const list = (value: string | undefined) => (value ?? "").split(",").map((v) => v.trim()).filter(Boolean);

function oneOf<T extends string>(name: string, value: string, allowed: readonly T[]): T {
  if (!(allowed as readonly string[]).includes(value)) throw new Error(`${name} must be one of ${allowed.join(", ")}`);
  return value as T;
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

/**
 * The caller keys of both sources. No key at all means an open port, so a source that is
 * named but gives none (an empty or missing file, a lone comma) stops the start instead.
 */
function apiKeys(env: NodeJS.ProcessEnv): string[] {
  const read = (name: string, text: string) => {
    const keys = text.replace(/^\uFEFF/, "").split(/[,\r\n]/).map((k) => k.trim()).filter(Boolean);
    if (keys.length === 0) throw new Error(`${name} is set but holds no key`);
    if (keys.some((k) => !/^[\x21-\x7e]+$/.test(k))) throw new Error(`${name} holds a key that is not printable ASCII without spaces`);
    return keys;
  };
  const keys = env.AXON_API_KEYS ? read("AXON_API_KEYS", env.AXON_API_KEYS) : [];
  if (env.AXON_API_KEYS_FILE) {
    let text: string;
    try {
      text = readFileSync(env.AXON_API_KEYS_FILE, "utf-8");
    } catch (err) {
      throw new Error(`AXON_API_KEYS_FILE cannot be read (${(err as NodeJS.ErrnoException).code})`);
    }
    keys.push(...read("AXON_API_KEYS_FILE", text));
  }
  return [...new Set(keys)];
}

/**
 * The owned logins. e1 is AXON_CREDENTIAL_FILE and AXON_CREDENTIAL_KV_PATH as they stand; any
 * other login is the file with -<name> appended and the path with <name> as its last part.
 */
function credentials(env: NodeJS.ProcessEnv, refreshMarginMs: number): OwnedLoginConfig[] {
  const file = env.AXON_CREDENTIAL_FILE || "/var/run/secrets/openova/model-credential";
  const kvPath = env.AXON_CREDENTIAL_KV_PATH || `mounted/data/axon/sa/axon/model-credential/${FIRST_LOGIN}`;
  if (!/^[^/]+\/data\/[^/]/.test(kvPath)) throw new Error("AXON_CREDENTIAL_KV_PATH must be <mount>/data/<path>");
  const names = env.AXON_CREDENTIAL_LOGINS ? list(env.AXON_CREDENTIAL_LOGINS) : [FIRST_LOGIN];
  if (names.length === 0 || names.some((n) => !/^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$/.test(n))) {
    throw new Error("AXON_CREDENTIAL_LOGINS must list login names of lower-case letters, digits and hyphens");
  }
  const all = names.map((name) => ({
    name,
    file: name === FIRST_LOGIN ? file : `${file}-${name}`,
    kvPath: name === FIRST_LOGIN ? kvPath : kvPath.replace(/[^/]*$/, name),
    role: env.AXON_CREDENTIAL_ROLE || "axon-credential",
    openbaoAddr: (env.OPENBAO_ADDR || "https://openbao.openbao.svc.cluster.local:8202").replace(/\/+$/, ""),
    refreshMarginMs,
  }));
  // two owners of one document would each spend the other's refresh token
  if (new Set(all.map((c) => c.kvPath)).size < all.length) throw new Error("AXON_CREDENTIAL_LOGINS gives two logins one document");
  return all;
}

export function loadConfig(env: NodeJS.ProcessEnv = process.env): Config {
  const int = (name: string, fallback: number, min = 1, max: number = Number.MAX_SAFE_INTEGER) => whole(name, env[name] ?? String(fallback), min, max);
  const ms = (name: string, fallback: number) => int(name, fallback, 1, MAX_TIMER_MS);
  const loginsDir = env.AXON_LOGINS_DIR || "";
  const owned = credentials(env, int("AXON_REFRESH_MARGIN_MS", DEFAULTS.refreshMarginMs));
  const order = list(env.AXON_POOL_ORDER);
  const config: Config = {
    host: env.AXON_HOST || "0.0.0.0",
    port: int("AXON_PORT", DEFAULTS.port, 1, 65535),
    adminPort: int("AXON_ADMIN_PORT", DEFAULTS.adminPort, 1, 65535),
    apiKeys: apiKeys(env),
    modelMap: modelMap(env.AXON_MODEL_MAP ?? DEFAULT_MODEL_MAP),
    defaultMaxTokens: int("AXON_DEFAULT_MAX_TOKENS", DEFAULTS.defaultMaxTokens),
    cacheTtl: oneOf("AXON_CACHE_TTL", env.AXON_CACHE_TTL || DEFAULTS.cacheTtl, ["5m", "1h"] as const),
    affinityMax: int("AXON_AFFINITY_MAX", DEFAULTS.affinityMax),
    maxActive: int("AXON_MAX_ACTIVE", DEFAULTS.maxActive),
    queueMax: int("AXON_QUEUE_MAX", DEFAULTS.queueMax),
    queueWaitMs: ms("AXON_QUEUE_WAIT_MS", DEFAULTS.queueWaitMs),
    maxBufferBytes: int("AXON_MAX_BUFFER_MB", DEFAULTS.maxBufferMb, 1, 65536) * 1024 * 1024,
    stepTimeoutMs: ms("AXON_STEP_TIMEOUT_MS", DEFAULTS.stepTimeoutMs),
    standIn: oneOf("AXON_STAND_IN", env.AXON_STAND_IN || "false", ["true", "false"] as const) === "true",
    warmMax: int("AXON_WARM_MAX", DEFAULTS.warmMax, 0),
    warmIdleMs: ms("AXON_WARM_IDLE_MS", DEFAULTS.warmIdleMs),
    responses: {
      stateDir: env.AXON_STATE_DIR || "",
      ttlMs: int("AXON_RESPONSE_TTL_MS", DEFAULTS.responseTtlMs),
      maxBytes: int("AXON_RESPONSE_STORE_MB", DEFAULTS.responseStoreMb, 1, 65536) * 1024 * 1024,
    },
    credentials: owned,
    pool: {
      strategy: oneOf("AXON_POOL_STRATEGY", env.AXON_POOL_STRATEGY || DEFAULTS.strategy, STRATEGIES),
      order: order.length > 0 || loginsDir ? order : owned.map((c) => c.name),
      capFiveHour: percent("AXON_POOL_CAP_FIVE_HOUR", env.AXON_POOL_CAP_FIVE_HOUR ?? String(DEFAULTS.capFiveHour)),
      capWeek: percent("AXON_POOL_CAP_WEEK", env.AXON_POOL_CAP_WEEK ?? String(DEFAULTS.capWeek)),
      usagePollMs: ms("AXON_USAGE_POLL_MS", DEFAULTS.usagePollMs),
      loginsDir,
      loginFiles: list(env.AXON_LOGIN_FILES),
      exclude: list(env.AXON_LOGINS_EXCLUDE),
    },
  };
  if (config.pool.loginFiles.length > 0 && !loginsDir) throw new Error("AXON_LOGIN_FILES needs AXON_LOGINS_DIR");
  if (loginsDir && env.AXON_CREDENTIAL_LOGINS) throw new Error("AXON_CREDENTIAL_LOGINS (owned) and AXON_LOGINS_DIR (followed) exclude each other");
  if (config.adminPort === config.port) throw new Error("AXON_ADMIN_PORT must differ from AXON_PORT");
  return config;
}
