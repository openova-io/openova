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
yq ea -o=json '[.]' "$TMP/default.yaml" > "$TMP/default.json"

# One line per broken rule, "FAIL: <what is wrong>"; without one, the line of the pass.
cat > "$TMP/rules.jq" <<'JQ'
def check(ok; text): if ok then empty else "FAIL: " + text end;
# A quantity in MiB, or null when it is not a whole number of Mi, Gi, MiB or GiB.
def mib:
  (tostring | capture("^(?<n>[0-9]+)(?<u>[MG])iB?$")
    | (.n | tonumber) * (if .u == "G" then 1024 else 1 end)) // null;

map(objects) as $docs
| [ $docs[] | . as $d
    | (if .kind == "Pod" then .spec else (.spec | objects | .template | objects | .spec) end)
    | objects | . as $pod | .containers[]?
    | select((.image // "") | test("(^|/)library/nats[:@]"))
    | {d: $d, pod: $pod, c: .} ] as $servers
| [ check(($servers | length) == 1; "\($servers | length) containers run library/nats, not 1"),
    ( $servers[:1][] | .d as $d | .pod as $pod | .c as $c
      | ([$c.image | capture("/library/nats:(?<a>[0-9]+)\\.(?<b>[0-9]+)\\.(?<c>[0-9]+)-alpine@sha256:[0-9a-f]{64}$")
          | [.a, .b, .c] | map(tonumber)] | first) as $v
      | ($d.spec.updateStrategy // {}) as $u
      | $c.startupProbe.httpGet.path as $start
      | ($c.lifecycle.preStop.exec.command // []) as $hook
      | $pod.terminationGracePeriodSeconds as $grace
      | [$docs[] | select(.kind == "PodDisruptionBudget") | .spec.maxUnavailable] as $budgets
      | ([$c.env[]? | select(.name == "GOMEMLIMIT") | .value] | last) as $soft
      | $c.resources.limits.memory as $hard
      | check($v != null; "the server image \($c.image) is not <version>-alpine@sha256:<digest>"),
        check($v == null or $v >= [2, 14, 0];
          "server \($v | map(tostring) | join(".")) skips new events for a consumer ahead of its stream; 2.14.0 is the first that does not"),
        check($d.kind == "StatefulSet" and $d.spec.replicas == 3; "the server is not a StatefulSet of 3 members"),
        check(($u.type // "RollingUpdate") == "RollingUpdate" and ($u.rollingUpdate.partition // 0) == 0;
          "the update strategy is \($u | tojson), not one member after another"),
        check($start == "/healthz";
          "the startup probe reads \($start | tojson), not /healthz, the answer that waits for the streams"),
        check(any($hook[]; tostring | contains("ldm")); "no lame-duck signal before the stop: \($hook | tojson)"),
        check(($grace | type) == "number" and $grace > 40;
          "the grace period \($grace | tojson) is not longer than the 40 s of the lame duck"),
        check($budgets == [1]; "the disruption budget is not one member"),
        check(($soft | mib) as $s | ($hard | mib) as $h | $s != null and $h != null and $s > 0 and $s < $h;
          "GOMEMLIMIT \($soft | tojson) is not below the memory limit \($hard | tojson)")
    ) ]
| if length > 0 then .[] else "server-version: \($servers[0].c.image), replaced one member at a time" end
JQ
jq -r -f "$TMP/rules.jq" "$TMP/default.json" > "$TMP/verdict"
cat "$TMP/verdict"
grep -q '^server-version: ' "$TMP/verdict"
