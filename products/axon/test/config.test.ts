import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { loadConfig } from "../src/config.js";

const E1 = {
  name: "e1",
  file: "/var/run/secrets/openova/model-credential",
  kvPath: "mounted/data/axon/sa/axon/model-credential/e1",
  role: "axon-credential",
  openbaoAddr: "https://openbao.openbao.svc.cluster.local:8202",
  refreshMarginMs: 600000,
};
const refused = (env: NodeJS.ProcessEnv, what: RegExp) => assert.throws(() => loadConfig(env), what, JSON.stringify(env));

test("the defaults serve sim-default and sim-fast from the one owned login, with no caller key", () => {
  assert.deepEqual(loadConfig({}), {
    host: "0.0.0.0",
    port: 3000,
    adminPort: 3001,
    apiKeys: [],
    modelMap: { "sim-default": "claude-sonnet-4-6", "sim-fast": "claude-haiku-4-5-20251001" },
    defaultMaxTokens: 32000,
    cacheTtl: "5m",
    affinityMax: 10000,
    maxActive: 4,
    queueMax: 16,
    queueWaitMs: 30000,
    maxBufferBytes: 256 * 1024 * 1024,
    stepTimeoutMs: 1800000,
    standIn: false,
    warmMax: 2,
    warmIdleMs: 300000,
    responses: { stateDir: "", ttlMs: 86400000, maxBytes: 64 * 1024 * 1024 },
    credentials: [E1],
    pool: { strategy: "least-utilized", order: ["e1"], capFiveHour: 95, capWeek: 98, usagePollMs: 180000, loginsDir: "", loginFiles: [], exclude: [] },
  });
});

test("every number comes from its own variable", () => {
  const c = loadConfig({
    AXON_HOST: "127.0.0.1", AXON_PORT: "3100", AXON_ADMIN_PORT: "3101", AXON_DEFAULT_MAX_TOKENS: "8000", AXON_AFFINITY_MAX: "9",
    AXON_MAX_ACTIVE: "2", AXON_QUEUE_MAX: "5", AXON_QUEUE_WAIT_MS: "7000", AXON_MAX_BUFFER_MB: "3", AXON_STEP_TIMEOUT_MS: "9000", AXON_WARM_MAX: "0", AXON_WARM_IDLE_MS: "1000",
    AXON_CACHE_TTL: "1h", AXON_STATE_DIR: "/state", AXON_RESPONSE_TTL_MS: "2592000000", AXON_RESPONSE_STORE_MB: "1", AXON_MODEL_MAP: '{"sim-x":"claude-opus-4-6"}',
  });
  assert.deepEqual(
    [c.host, c.port, c.adminPort, c.defaultMaxTokens, c.affinityMax, c.maxActive, c.queueMax, c.queueWaitMs, c.stepTimeoutMs, c.warmMax, c.warmIdleMs, c.cacheTtl],
    ["127.0.0.1", 3100, 3101, 8000, 9, 2, 5, 7000, 9000, 0, 1000, "1h"],
  );
  assert.equal(c.maxBufferBytes, 3145728);
  assert.deepEqual(c.responses, { stateDir: "/state", ttlMs: 2592000000, maxBytes: 1048576 });
  assert.deepEqual(c.modelMap, { "sim-x": "claude-opus-4-6" });
});

test("a setting of the parked runs, which are gone, is ignored", () => {
  assert.deepEqual(loadConfig({ AXON_MAX_PARKED: "nonsense", AXON_PARK_TTL_MS: "0" }), loadConfig({}));
});

test("a malformed setting stops the start with its name", () => {
  const positive = ["AXON_MAX_ACTIVE", "AXON_QUEUE_MAX", "AXON_QUEUE_WAIT_MS", "AXON_STEP_TIMEOUT_MS", "AXON_WARM_IDLE_MS", "AXON_DEFAULT_MAX_TOKENS",
    "AXON_AFFINITY_MAX", "AXON_MAX_BUFFER_MB", "AXON_RESPONSE_TTL_MS", "AXON_RESPONSE_STORE_MB", "AXON_REFRESH_MARGIN_MS", "AXON_USAGE_POLL_MS", "AXON_PORT", "AXON_ADMIN_PORT"];
  for (const name of positive) for (const bad of ["0", "-1", "1.5", "1e3", "0x10", "", " ", "many", "NaN", "Infinity", "99999999999999999999"]) refused({ [name]: bad }, new RegExp(name));
  for (const bad of ["-1", "", "two", "0.5"]) refused({ AXON_WARM_MAX: bad }, /AXON_WARM_MAX must be a whole number, 0 or more/);
  // a longer delay would make setTimeout fire at once
  for (const name of ["AXON_QUEUE_WAIT_MS", "AXON_STEP_TIMEOUT_MS", "AXON_WARM_IDLE_MS", "AXON_USAGE_POLL_MS"]) refused({ [name]: "2147483648" }, new RegExp(`${name}.*at most 2147483647`));
  refused({ AXON_PORT: "65536" }, /AXON_PORT/);
  refused({ AXON_ADMIN_PORT: "3000" }, /AXON_ADMIN_PORT must differ/);
  for (const bad of ["30m", "5M", "1h "]) refused({ AXON_CACHE_TTL: bad }, /AXON_CACHE_TTL must be one of 5m, 1h/);
  for (const bad of ["not json", '["a"]', "null", "{}", '{"a":1}', '{"a":""}']) refused({ AXON_MODEL_MAP: bad }, /AXON_MODEL_MAP/);
});

test("the caller keys come from the variable and the file, each once", () => {
  const dir = mkdtempSync(join(tmpdir(), "axon-config-"));
  const file = join(dir, "keys");
  try {
    writeFileSync(file, "\uFEFFsk-two\r\nsk-three , sk-one\n\n");
    assert.deepEqual(loadConfig({ AXON_API_KEYS: "sk-one, sk-two," }).apiKeys, ["sk-one", "sk-two"]);
    assert.deepEqual(loadConfig({ AXON_API_KEYS: "sk-one", AXON_API_KEYS_FILE: file }).apiKeys, ["sk-one", "sk-two", "sk-three"]);
    // named but giving no key: never an open port
    refused({ AXON_API_KEYS: " , " }, /AXON_API_KEYS is set but holds no key/);
    writeFileSync(file, "\n \n");
    refused({ AXON_API_KEYS: "sk-one", AXON_API_KEYS_FILE: file }, /AXON_API_KEYS_FILE is set but holds no key/);
    refused({ AXON_API_KEYS_FILE: join(dir, "none") }, /AXON_API_KEYS_FILE cannot be read \(ENOENT\)/);
    refused({ AXON_API_KEYS_FILE: dir }, /AXON_API_KEYS_FILE cannot be read \(EISDIR\)/);
    for (const bad of ["sk secret", "sk-gehéim", "sk-\u0000x"]) {
      assert.throws(() => loadConfig({ AXON_API_KEYS: bad }), (err: Error) => /AXON_API_KEYS holds a key/.test(err.message) && !err.message.includes(bad));
    }
  } finally {
    rmSync(dir, { recursive: true });
  }
});

test("the pool settings come from the environment and are checked", () => {
  const pool = loadConfig({
    AXON_POOL_STRATEGY: "fill-first", AXON_POOL_ORDER: "b, a", AXON_POOL_CAP_FIVE_HOUR: "90", AXON_POOL_CAP_WEEK: "100",
    AXON_USAGE_POLL_MS: "60000", AXON_LOGINS_DIR: "/store", AXON_LOGIN_FILES: "/live.json", AXON_LOGINS_EXCLUDE: "c",
  }).pool;
  assert.deepEqual(pool, { strategy: "fill-first", order: ["b", "a"], capFiveHour: 90, capWeek: 100, usagePollMs: 60000, loginsDir: "/store", loginFiles: ["/live.json"], exclude: ["c"] });
  // the owned logins say nothing about a followed store
  assert.deepEqual(loadConfig({ AXON_LOGINS_DIR: "/store" }).pool.order, []);
  refused({ AXON_POOL_STRATEGY: "random" }, /AXON_POOL_STRATEGY must be one of least-utilized, fill-first, round-robin/);
  for (const bad of ["120", "0", "", "high"]) refused({ AXON_POOL_CAP_WEEK: bad }, /AXON_POOL_CAP_WEEK/);
  refused({ AXON_LOGIN_FILES: "/live.json" }, /AXON_LOGIN_FILES needs AXON_LOGINS_DIR/);
});

test("the credential settings come from the environment, and the write-back path must be a KV data path", () => {
  const env = { AXON_CREDENTIAL_FILE: "/f", AXON_CREDENTIAL_KV_PATH: "kv/data/a", AXON_CREDENTIAL_ROLE: "r", OPENBAO_ADDR: "http://b:8200/" };
  assert.deepEqual(loadConfig({ ...env, AXON_REFRESH_MARGIN_MS: "5000" }).credentials, [{ name: "e1", file: "/f", kvPath: "kv/data/a", role: "r", openbaoAddr: "http://b:8200", refreshMarginMs: 5000 }]);
  refused({ AXON_CREDENTIAL_KV_PATH: "kv/a" }, /AXON_CREDENTIAL_KV_PATH/);
});

test("each owned login has its own file and path, in the order given", () => {
  const c = loadConfig({ AXON_CREDENTIAL_LOGINS: "e2, e1,e10" });
  assert.deepEqual(c.credentials.map((x) => [x.name, x.file, x.kvPath]), [
    ["e2", `${E1.file}-e2`, "mounted/data/axon/sa/axon/model-credential/e2"],
    ["e1", E1.file, E1.kvPath],
    ["e10", `${E1.file}-e10`, "mounted/data/axon/sa/axon/model-credential/e10"],
  ]);
  assert.deepEqual(c.pool.order, ["e2", "e1", "e10"]);
  assert.deepEqual(loadConfig({ AXON_CREDENTIAL_LOGINS: "e1,e2", AXON_POOL_ORDER: "e2" }).pool.order, ["e2"]);
  for (const bad of [",", "../e2", "e1/e2", "E2", "e 2", "-e2", "e2-", "x".repeat(33), "e%2f"]) refused({ AXON_CREDENTIAL_LOGINS: bad }, /AXON_CREDENTIAL_LOGINS must list/);
  refused({ AXON_CREDENTIAL_LOGINS: "e2,e2" }, /two logins one document/);
  refused({ AXON_CREDENTIAL_LOGINS: "e1,e2", AXON_CREDENTIAL_KV_PATH: "kv/data/x/e2" }, /two logins one document/);
  refused({ AXON_CREDENTIAL_LOGINS: "e1,e2", AXON_LOGINS_DIR: "/store" }, /exclude each other/);
});
