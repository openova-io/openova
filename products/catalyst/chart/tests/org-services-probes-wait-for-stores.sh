#!/usr/bin/env bash
# bp-catalyst-platform — a service that waits for its stores waits without a
# restart (gate check FND-G04).
#
# A service of core/services whose main.go imports shared/boot opens its port
# first and answers /healthz 503 until its databases, its cache and the event
# bus answer: after a node restart those are away for some time. That wait is a
# wait only while the probes of its Deployment are split:
#   1. readiness is httpGet /healthz, so the waiting Pod is not Ready;
#   2. liveness only opens the same port (tcpSocket, no httpGet): an httpGet
#      /healthz would restart the waiting Pod after 3 x 10 s, the restarts
#      FND-G04 counts;
#   3. no startupProbe, which would gate and kill the same way.
# The services come from the source, not from a list here: the Deployment of
# core/services/<dir> is the one that runs the image services-<dir>. The last
# cases run the same checks on a render with liveness put back to httpGet
# /healthz and on a service without a Deployment: both must fail.
#
# Usage: bash tests/org-services-probes-wait-for-stores.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
repo_root="$(cd "$(dirname "$0")/../../../.." && pwd)"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

helm template smoke "$CHART_DIR" \
  --set global.sovereignFQDN=omantel.biz \
  --set ingress.marketplace.enabled=true \
  --set 'ingress.hosts.marketplace.host=marketplace.omantel.biz' > "$TMP/r.yaml"
yq ea 'select(.kind == "Deployment" and .metadata.namespace == "org-services")' "$TMP/r.yaml" > "$TMP/d.yaml"

check() { # <container yaml> -> 0 when the probes let the Pod wait, else 1 with the reason on stderr
  local c="$1" port
  [ -s "$c" ] || { echo "no Deployment of namespace org-services runs its image" >&2; return 1; }
  [ "$(yq '.readinessProbe.httpGet.path' "$c")" = /healthz ] || { echo "readiness is not httpGet /healthz" >&2; return 1; }
  port="$(yq '.readinessProbe.httpGet.port' "$c")"
  [ "$(yq '.livenessProbe.httpGet' "$c")" = null ] || { echo "liveness is an httpGet: a /healthz 503 while the service waits would restart the Pod" >&2; return 1; }
  [ "$(yq '.livenessProbe.tcpSocket.port' "$c")" = "$port" ] || { echo "liveness does not open the port $port that readiness asks" >&2; return 1; }
  [ "$(yq '.startupProbe' "$c")" = null ] || { echo "a startupProbe would gate and kill the waiting Pod" >&2; return 1; }
}
container() { # <dir> -> the container of the render that runs services-<dir>
  IMAGE="/services-$1:" yq '.spec.template.spec.containers[] | select(.image | contains(strenv(IMAGE)))' "$TMP/d.yaml"
}

seen=0
for main in "${repo_root}"/core/services/*/main.go; do
  grep -q '"github.com/openova-io/openova/core/services/shared/boot"' "$main" || continue
  dir="$(basename "$(dirname "$main")")"
  container "$dir" > "$TMP/$dir.yaml"
  check "$TMP/$dir.yaml" || fail "core/services/$dir waits for its stores, and its probes restart it (FND-G04)"
  echo "  PASS $dir"
  last="$TMP/$dir.yaml"
  seen=$((seen + 1))
done
[ "$seen" -ge 7 ] || fail "$seen services import shared/boot, want at least 7: this test has lost what it judges"

yq '.livenessProbe = {"httpGet": {"path": "/healthz", "port": .readinessProbe.httpGet.port}}' "$last" > "$TMP/reverted.yaml"
if check "$TMP/reverted.yaml" 2>/dev/null; then fail "the checks accept liveness httpGet /healthz"; fi
container no-such-service > "$TMP/empty.yaml"
if check "$TMP/empty.yaml" 2>/dev/null; then fail "the checks accept a service without a Deployment"; fi

echo "org-services-probes-wait-for-stores: all cases passed ($seen services)"
