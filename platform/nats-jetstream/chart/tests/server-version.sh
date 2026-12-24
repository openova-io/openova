#!/usr/bin/env bash
# The NATS server the chart runs, and what a move of a running cluster to a new
# server version needs from the render:
#
#   1. the server container and nothing else runs library/nats, at a version
#      written in values.yaml with the digest of its image index;
#   2. the version is one that keeps a consumer whose position is ahead of its
#      stream: 2.14.0 or newer (values.yaml, nats.container.image);
#   3. the members are replaced one at a time and a member counts as started
#      only once its streams are current: RollingUpdate without a partition,
#      startupProbe on /healthz with no query, a disruption budget of one, the
#      lame-duck signal before the stop and a grace period longer than it;
#   4. GOMEMLIMIT lies below the memory limit.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi
helm template nats-jetstream . --namespace nats-system > "$TMP/default.yaml"

python3 - "$TMP/default.yaml" <<'PY'
import re, sys
import yaml

docs = [d for d in yaml.safe_load_all(open(sys.argv[1], encoding="utf-8")) if isinstance(d, dict)]
fails = []


def check(ok, text):
    if not ok:
        fails.append(text)


def mib(q):
    m = re.fullmatch(r"(\d+)(Mi|Gi|MiB|GiB)", str(q))
    return int(m[1]) * (1024 if m[2].startswith("G") else 1) if m else None


servers = []
for d in docs:
    pod = d if d.get("kind") == "Pod" else (d.get("spec") or {}).get("template") or {}
    spec = pod.get("spec") if isinstance(pod, dict) else None
    for c in (spec or {}).get("containers") or []:
        if re.search(r"(^|/)library/nats[:@]", c.get("image", "")):
            servers.append((d, spec, c))
check(len(servers) == 1, "%d containers run library/nats, not 1" % len(servers))
for d, spec, c in servers[:1]:
    m = re.search(r"/library/nats:(\d+)\.(\d+)\.(\d+)-alpine@sha256:[0-9a-f]{64}$", c["image"])
    check(m, "the server image %s is not <version>-alpine@sha256:<digest>" % c["image"])
    if m:
        v = tuple(int(x) for x in m.groups())
        check(v >= (2, 14, 0), "server %d.%d.%d skips new events for a consumer ahead of its stream; 2.14.0 is the first that does not" % v)
    s = d["spec"]
    check(d["kind"] == "StatefulSet" and s.get("replicas") == 3, "the server is not a StatefulSet of 3 members")
    u = s.get("updateStrategy") or {}
    check(u.get("type", "RollingUpdate") == "RollingUpdate" and not (u.get("rollingUpdate") or {}).get("partition"),
          "the update strategy is %r, not one member after another" % u)
    start = (c.get("startupProbe") or {}).get("httpGet") or {}
    check(start.get("path") == "/healthz", "the startup probe reads %r, not /healthz, the answer that waits for the streams" % start.get("path"))
    hook = (((c.get("lifecycle") or {}).get("preStop") or {}).get("exec") or {}).get("command") or []
    check(any("ldm" in x for x in hook), "no lame-duck signal before the stop: %r" % hook)
    check((spec.get("terminationGracePeriodSeconds") or 0) > 40, "the grace period %r is not longer than the 40 s of the lame duck" % spec.get("terminationGracePeriodSeconds"))
    budgets = [b for b in docs if b.get("kind") == "PodDisruptionBudget"]
    check([b["spec"].get("maxUnavailable") for b in budgets] == [1], "the disruption budget is not one member")
    env = {e["name"]: e.get("value") for e in c.get("env") or []}
    soft, hard = mib(env.get("GOMEMLIMIT")), mib(c["resources"]["limits"].get("memory"))
    check(soft and hard and soft < hard, "GOMEMLIMIT %r is not below the memory limit %r" % (env.get("GOMEMLIMIT"), c["resources"]["limits"].get("memory")))
for f in fails:
    print("FAIL: " + f)
if fails:
    sys.exit(1)
print("server-version: %s, replaced one member at a time" % servers[0][2]["image"])
PY
