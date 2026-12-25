// Prometheus text: the names a vLLM dashboard or autoscaler reads, and Axon's own as axon_*.
import type { FastifyInstance } from "fastify";
import { createHash } from "node:crypto";
import { type Answer, Disconnected, type Engine, HttpError } from "./core.js";
import { tokensOf } from "./routes/shared.js";

/** One login as the pool reports it (utilization in percent). */
export interface LoginGauge { name: string; usable: boolean; inflight?: number; fiveHour?: number; week?: number; runs?: number; rateLimited?: number }

export interface MetricsOptions {
  engine: Pick<Engine, "stats">;
  logins?: () => LoginGauge[];
  now?: () => number;
}

/** One request, from its start to its answer or failure. */
export interface Measure {
  first(): void;
  answered(answers: Answer[]): void;
  failed(err: unknown): void;
}

// vLLM's own bounds, so that its dashboards work unchanged.
const TTFT = [0.001, 0.005, 0.01, 0.02, 0.04, 0.06, 0.08, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10, 20, 40, 80, 160, 640, 2560];
const E2E = [0.3, 0.5, 0.8, 1, 1.5, 2, 2.5, 5, 10, 15, 20, 30, 40, 50, 60, 120, 240, 480, 960, 1920, 7680];

type Labels = Record<string, string>;

const escape = (value: string) => value.replace(/\\/g, "\\\\").replace(/"/g, '\\"').replace(/\n/g, "\\n");
const labelled = (name: string, labels: Labels) => {
  const parts = Object.entries(labels).map(([k, v]) => `${k}="${escape(v)}"`);
  return parts.length > 0 ? `${name}{${parts.join(",")}}` : name;
};

class Family {
  private values = new Map<string, number>();
  constructor(private name: string, private type: "counter" | "gauge", private help: string) {}

  add(labels: Labels, by: number): this {
    const key = labelled(this.name, labels);
    if (Number.isFinite(by)) this.values.set(key, (this.values.get(key) ?? 0) + by);
    return this;
  }

  lines(): string[] {
    return [`# HELP ${this.name} ${this.help}`, `# TYPE ${this.name} ${this.type}`, ...[...this.values].map(([k, v]) => `${k} ${v}`)];
  }
}

class Histogram {
  private series = new Map<string, { counts: number[]; sum: number; count: number }>();
  constructor(private name: string, private bounds: number[], private help: string) {}

  observe(model: string, seconds: number): void {
    let s = this.series.get(model);
    if (!s) this.series.set(model, (s = { counts: this.bounds.map(() => 0), sum: 0, count: 0 }));
    s.sum += seconds;
    s.count++;
    const i = this.bounds.findIndex((b) => seconds <= b);
    if (i >= 0) s.counts[i]++;
  }

  lines(): string[] {
    const out = [`# HELP ${this.name} ${this.help}`, `# TYPE ${this.name} histogram`];
    for (const [model_name, s] of this.series) {
      let total = 0;
      this.bounds.forEach((le, i) => out.push(`${labelled(`${this.name}_bucket`, { model_name, le: String(le) })} ${(total += s.counts[i])}`));
      out.push(`${labelled(`${this.name}_bucket`, { model_name, le: "+Inf" })} ${s.count}`);
      out.push(`${labelled(`${this.name}_sum`, { model_name })} ${s.sum}`, `${labelled(`${this.name}_count`, { model_name })} ${s.count}`);
    }
    return out;
  }
}

/** A login may be named by an e-mail address or an account id: shown as a short digest then. */
function loginLabel(name: string): string {
  return /^[A-Za-z0-9._-]{1,24}$/.test(name) ? name : `login-${createHash("sha256").update(name).digest("hex").slice(0, 8)}`;
}

export class Metrics {
  private prompt = new Family("vllm:prompt_tokens_total", "counter", "Prompt tokens of answered requests, cached ones included.");
  private generated = new Family("vllm:generation_tokens_total", "counter", "Tokens generated.");
  private queries = new Family("vllm:prefix_cache_queries_total", "counter", "Prompt tokens looked up in the prompt cache.");
  private hits = new Family("vllm:prefix_cache_hits_total", "counter", "Prompt tokens read from the prompt cache.");
  private success = new Family("vllm:request_success_total", "counter", "Answers by finish reason.");
  private failures = new Family("axon_request_failures_total", "counter", "Failed requests by error code.");
  private ttft = new Histogram("vllm:time_to_first_token_seconds", TTFT, "Time to the first token in seconds.");
  private e2e = new Histogram("vllm:e2e_request_latency_seconds", E2E, "Time to the whole answer in seconds.");

  constructor(private o: MetricsOptions) {}

  /** model is a served name, checked before: it becomes a label. */
  begin(model: string): Measure {
    const now = this.o.now ?? (() => performance.now());
    const start = now();
    const seconds = () => Math.max(0, now() - start) / 1000;
    const m = { model_name: model };
    let first = false;
    return {
      first: () => {
        if (first) return;
        first = true;
        this.ttft.observe(model, seconds());
      },
      answered: (answers) => {
        const t = tokensOf(answers);
        this.prompt.add(m, t.prompt);
        this.queries.add(m, t.prompt);
        this.hits.add(m, t.cached);
        this.generated.add(m, t.completion);
        for (const a of answers) this.success.add({ ...m, finished_reason: a.finishReason }, 1);
        this.e2e.observe(model, seconds());
      },
      failed: (err) => {
        if (err instanceof Disconnected) this.success.add({ ...m, finished_reason: "abort" }, 1);
        else this.failures.add({ ...m, code: err instanceof HttpError ? err.code : "internal_error" }, 1);
      },
    };
  }

  text(): string {
    const s = this.o.engine.stats();
    const one = (name: string, type: "counter" | "gauge", help: string, value: number) => new Family(name, type, help).add({}, value);
    const tokens = new Family("axon_tokens_total", "counter", "Provider tokens by kind, failed and aborted runs included.");
    for (const [kind, value] of Object.entries(s.tokens)) tokens.add({ kind }, value);

    const usable = new Family("axon_login_usable", "gauge", "1 when the login takes new runs.");
    const inflight = new Family("axon_login_inflight", "gauge", "Runs in flight on the login.");
    const used = new Family("axon_login_utilization_percent", "gauge", "Use of the login's window in percent.");
    const runs = new Family("axon_login_runs_since_meter_read", "gauge", "Runs started on the login since its meter was read.");
    const limited = new Family("axon_login_rate_limited_total", "counter", "Rate-limit answers of the login.");
    for (const l of this.o.logins?.() ?? []) {
      const login = loginLabel(l.name);
      usable.add({ login }, l.usable ? 1 : 0);
      inflight.add({ login }, l.inflight ?? 0);
      if (l.fiveHour !== undefined) used.add({ login, window: "five_hour" }, l.fiveHour);
      if (l.week !== undefined) used.add({ login, window: "seven_day" }, l.week);
      runs.add({ login }, l.runs ?? 0);
      limited.add({ login }, l.rateLimited ?? 0);
    }

    const families = [
      one("vllm:num_requests_running", "gauge", "Runs generating now.", s.active),
      one("vllm:num_requests_waiting", "gauge", "Runs waiting for a slot.", s.queued),
      this.prompt, this.generated, this.queries, this.hits, this.success, this.ttft, this.e2e,
      one("axon_max_active", "gauge", "Runs that may generate at once.", s.maxActive),
      one("axon_requests_total", "counter", "Requests taken by the engine.", s.requests),
      one("axon_answered_total", "counter", "Requests answered.", s.answered),
      one("axon_rejected_total", "counter", "Requests refused because the queue was full or too slow.", s.rejected429),
      one("axon_upstream_errors_total", "counter", "Errors of the provider.", s.upstreamErrors),
      one("axon_failovers_total", "counter", "Runs repeated on another login.", s.failovers),
      one("axon_warm_children", "gauge", "Warm children waiting.", s.warm),
      one("axon_warm_hits_total", "counter", "Runs served by a warm child.", s.warmHits),
      one("axon_cold_starts_total", "counter", "Runs that started their child.", s.coldStarts),
      one("axon_affinity_hits_total", "counter", "Requests sent to the login that holds their cache.", s.affinityHits),
      one("axon_affinity_misses_total", "counter", "Requests with no login known to hold their cache.", s.affinityMisses),
      tokens, this.failures, usable, inflight, used, runs, limited,
    ];
    return families.flatMap((f) => f.lines()).join("\n") + "\n";
  }
}

/** For both ports; like vLLM's it asks for no key. */
export async function metricsRoute(app: FastifyInstance, metrics: Metrics): Promise<void> {
  app.get("/metrics", async (_request, reply) => reply.type("text/plain; version=0.0.4; charset=utf-8").send(metrics.text()));
}
