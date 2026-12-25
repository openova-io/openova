import assert from "node:assert/strict";
import { test } from "node:test";
import { Disconnected, HttpError } from "../src/core.js";
import { Metrics } from "../src/metrics.js";
import { answer, FakeEngine, fails, serve } from "./fake-engine.js";

test("vLLM's names over real requests, and the pool's gauges without an account's name", async () => {
  const s = await serve({ logins: () => [{ name: "e1", usable: true, inflight: 2, fiveHour: 41.5, runs: 3 }, { name: "someone@example.com", usable: false }] });
  const chat = { model: "sim-default", messages: [{ role: "user", content: "hi" }] };
  try {
    await (await s.post("/v1/chat/completions", chat)).text();
    await (await s.post("/v1/chat/completions", { ...chat, stream: true })).text();
    s.engine.script = fails(new HttpError(429, "rate_limit_exceeded", "busy"));
    await (await s.post("/v1/chat/completions", chat)).text();
    await (await s.post("/v1/chat/completions", { ...chat, model: 'evil"} 1' })).text();
    const r = await fetch(`${s.url}/metrics`);
    assert.match(r.headers.get("content-type")!, /^text\/plain; version=0\.0\.4/);
    const lines = (await r.text()).split("\n");
    for (const line of [
      "vllm:num_requests_running 0", "vllm:num_requests_waiting 3",
      'vllm:prompt_tokens_total{model_name="sim-default"} 190', 'vllm:generation_tokens_total{model_name="sim-default"} 14',
      'vllm:prefix_cache_queries_total{model_name="sim-default"} 190', 'vllm:prefix_cache_hits_total{model_name="sim-default"} 160',
      'vllm:request_success_total{model_name="sim-default",finished_reason="stop"} 2',
      'vllm:time_to_first_token_seconds_count{model_name="sim-default"} 2', 'vllm:e2e_request_latency_seconds_bucket{model_name="sim-default",le="+Inf"} 2',
      'axon_request_failures_total{model_name="sim-default",code="rate_limit_exceeded"} 1',
      "axon_warm_children 2", "axon_failovers_total 4", "axon_affinity_hits_total 9", 'axon_tokens_total{kind="cacheRead"} 80',
      'axon_login_usable{login="e1"} 1', 'axon_login_inflight{login="e1"} 2', 'axon_login_runs_since_meter_read{login="e1"} 3', 'axon_login_utilization_percent{login="e1",window="five_hour"} 41.5',
    ]) assert.ok(lines.includes(line), line);
    assert.doesNotMatch(lines.join("\n"), /someone|example|evil/);
    // every sample line is well formed
    for (const l of lines) if (l !== "" && !l.startsWith("#")) assert.match(l, /^[a-z_:0-9]+(\{([a-z_]+="[^"\n]*",?)+\})? [0-9.e+-]+$/i);
  } finally {
    await s.close();
  }
});

test("the histogram is cumulative and takes the first delta once; an abort is its own reason", () => {
  let now = 0;
  const m = new Metrics({ engine: new FakeEngine(), now: () => now });
  const a = m.begin("m");
  now = 90;
  a.first();
  now = 2000;
  a.first();
  a.answered([answer()]);
  m.begin("m").failed(new Disconnected());
  const text = m.text();
  assert.match(text, /time_to_first_token_seconds_bucket\{model_name="m",le="0\.08"\} 0\n/);
  assert.match(text, /time_to_first_token_seconds_bucket\{model_name="m",le="0\.1"\} 1\n/);
  assert.match(text, /time_to_first_token_seconds_bucket\{model_name="m",le="2560"\} 1\n/);
  assert.match(text, /time_to_first_token_seconds_sum\{model_name="m"\} 0\.09\n/);
  assert.match(text, /e2e_request_latency_seconds_sum\{model_name="m"\} 2\n/);
  assert.match(text, /finished_reason="abort"\} 1\n/);
});
