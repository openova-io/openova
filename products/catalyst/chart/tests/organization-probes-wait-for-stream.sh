#!/usr/bin/env bash
# bp-catalyst-platform — the organizations Pod waits for its stream without
# a restart (gate check FND-G04).
#
# hw307, 29 Nov 2026: after a node restart the Organization stream answered
# "stream is offline" (err_code 10118) for some seconds; the organizations
# service (core/services/tenant) exited on it and was restarted 3 times. The
# service now waits on a bounded back-off (core/services/tenant/main.go start,
# held by main_test.go) and answers /healthz 503 until it is bound. That wait
# is a wait only while the probes are split:
#   1. readiness is httpGet /healthz on the service port, so the waiting Pod
#      is not Ready;
#   2. liveness only opens the port (tcpSocket, no httpGet), so the 503 is
#      not a kubelet kill: liveness httpGet /healthz would restart the waiting
#      Pod after 3 x 10 s, the restarts FND-G04 counts;
#   3. no startupProbe, which would gate and kill the same way.
# Case 4 runs the same checks on a render with liveness put back to httpGet
# /healthz, and on an empty render: both must fail, so the checks cannot pass
# vacuously.
#
# Usage: bash tests/organization-probes-wait-for-stream.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

cd "$CHART_DIR"
helm template smoke . \
  --set global.sovereignFQDN=omantel.biz \
  --set ingress.marketplace.enabled=true \
  --set 'ingress.hosts.marketplace.host=marketplace.omantel.biz' \
  --show-only templates/org-services/organization.yaml > "$TMP/r.yaml"
yq ea 'select(.kind == "Deployment" and .metadata.name == "organizations")' "$TMP/r.yaml" \
  | yq '.spec.template.spec.containers[] | select(.name == "organizations")' > "$TMP/c.yaml"

check() { # <container yaml> -> 0 when the probes let the Pod wait, else 1 with the reason on stderr
  local c="$1" ready_port live_port
  [ -s "$c" ] || { echo "the render holds no container organizations in Deployment organizations" >&2; return 1; }
  [ "$(yq '.readinessProbe.httpGet.path' "$c")" = /healthz ] || { echo "readiness is not httpGet /healthz" >&2; return 1; }
  ready_port="$(yq '.readinessProbe.httpGet.port' "$c")"
  [ "$ready_port" = 8083 ] || { echo "readiness asks port $ready_port, the service listens on 8083" >&2; return 1; }
  [ "$(yq '.livenessProbe.httpGet' "$c")" = null ] || { echo "liveness is an httpGet: a /healthz 503 while the service waits would restart the Pod" >&2; return 1; }
  live_port="$(yq '.livenessProbe.tcpSocket.port' "$c")"
  [ "$live_port" = "$ready_port" ] || { echo "liveness opens port $live_port, want the service port $ready_port" >&2; return 1; }
  [ "$(yq '.startupProbe' "$c")" = null ] || { echo "a startupProbe would gate and kill the waiting Pod" >&2; return 1; }
}

echo "[organization-probes] Cases 1-3: readiness /healthz, liveness a TCP open on 8083, no startupProbe"
check "$TMP/c.yaml" || fail "the organizations probes restart a Pod that waits for its stream (FND-G04)"

echo "[organization-probes] Case 4: the checks fail on liveness httpGet /healthz and on an empty render"
yq '.livenessProbe = {"httpGet": {"path": "/healthz", "port": 8083}}' "$TMP/c.yaml" > "$TMP/reverted.yaml"
if check "$TMP/reverted.yaml" 2>/dev/null; then fail "the checks accept liveness httpGet /healthz"; fi
: > "$TMP/empty.yaml"
if check "$TMP/empty.yaml" 2>/dev/null; then fail "the checks accept an empty render"; fi

echo "organization-probes-wait-for-stream: all cases passed"
