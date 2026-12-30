#!/usr/bin/env bash
# bp-cilium refuses to render when the cluster does not serve the Gateway API
# kinds Cilium 1.20 needs at v1 (NET-310).
#
# Cilium 1.20.4's operator runs its Gateway API controller only when the
# cluster serves gateway.networking.k8s.io/v1 for seven kinds (`RequiredGVKs`,
# operator/pkg/gateway-api/helpers/schemes.go:22-30); otherwise it logs
# "Required GatewayAPI resources are not found" and programs no Gateway.
# templates/gateway-api-kinds-required.yaml fails such a render first.
#
# Cases:
#   1. Without --api-versions the render fails with the sentence, naming all
#      seven kinds.
#   2. Leaving out one kind fails the render and names exactly that kind.
#   3. The four kinds Gateway API v1.3.0 serves at v1 fail with the sentence
#      naming TLSRoute, ReferenceGrant and BackendTLSPolicy.
#   4. All seven render.
#   5. With cilium.gatewayAPI.enabled=false the render needs none.
#   6. The watchdog waits for the same seven definitions (REQUIRED_CRDS).
# Needs helm. Exit 0 pass, 1 fail.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

KINDS="GatewayClass Gateway HTTPRoute GRPCRoute TLSRoute ReferenceGrant BackendTLSPolicy"
PLURALS="gatewayclasses gateways httproutes grpcroutes tlsroutes referencegrants backendtlspolicies"
sentence() {
  echo "bp-cilium: Cilium 1.20 needs gateway.networking.k8s.io/v1 for $1, which this cluster does not serve; upgrade bp-gateway-api first."
}
# api_versions <kind...>: the --api-versions value serving each kind at v1.
api_versions() {
  local k out=""
  for k in "$@"; do out="${out:+$out,}gateway.networking.k8s.io/v1/$k"; done
  echo "$out"
}
# refused <name> <expected kinds, comma-separated> [helm args...]
refused() {
  local name=$1 want=$2
  shift 2
  if helm template cilium . --namespace kube-system "$@" > "$TMP/$name.yaml" 2> "$TMP/$name.err"; then
    fail "$name: the render succeeded; it must refuse"
  fi
  grep -q -F "$(sentence "$want")" "$TMP/$name.err" || { cat "$TMP/$name.err" >&2; fail "$name: the render failed without the sentence naming $want"; }
}

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2> /dev/null)" ]; then
  bash "$ROOT/scripts/helm-dep.sh" build . > /dev/null
fi

echo "[gateway-api-kinds] Case 1: no served kinds, the render refuses naming all seven"
# shellcheck disable=SC2086
refused none "$(echo $KINDS | sed 's/ /, /g')"
echo "  PASS"

echo "[gateway-api-kinds] Case 2: each kind left out is named alone"
for k in $KINDS; do
  # shellcheck disable=SC2086
  refused "without-$k" "$k" --api-versions "$(api_versions $(echo " $KINDS " | sed "s/ $k / /"))"
done
echo "  PASS"

echo "[gateway-api-kinds] Case 3: the kinds v1.3.0 serves at v1 are refused"
refused v130 "TLSRoute, ReferenceGrant, BackendTLSPolicy" \
  --api-versions "$(api_versions GatewayClass Gateway HTTPRoute GRPCRoute)"
echo "  PASS"

echo "[gateway-api-kinds] Case 4: all seven served, the render succeeds"
# shellcheck disable=SC2086
helm template cilium . --namespace kube-system --api-versions "$(api_versions $KINDS)" > "$TMP/all.yaml" \
  || fail "the render with all seven kinds failed"
grep -q '^kind: DaemonSet' "$TMP/all.yaml" || fail "the render with all seven kinds holds no DaemonSet"
echo "  PASS"

echo "[gateway-api-kinds] Case 5: the Gateway API controller off, no kind is needed"
helm template cilium . --namespace kube-system --set cilium.gatewayAPI.enabled=false > "$TMP/off.yaml" \
  || fail "the render with cilium.gatewayAPI.enabled=false failed"
grep -q '^kind: DaemonSet' "$TMP/off.yaml" || fail "the render with the controller off holds no DaemonSet"
echo "  PASS"

echo "[gateway-api-kinds] Case 6: the watchdog waits for the same seven definitions"
want="$(for p in $PLURALS; do echo "$p.gateway.networking.k8s.io"; done | sort)"
got="$(sed -n -E 's/^REQUIRED_CRDS="\$\{WATCHDOG_REQUIRED_CRDS:-([^}]*)\}"$/\1/p' files/gateway-api-controller-watchdog.sh | tr ' ' '\n' | sort)"
[ "$got" = "$want" ] || fail "the watchdog's REQUIRED_CRDS differs from the seven: got [$(echo $got)]"
grep -q -F '{.spec.versions[?(@.name=="v1")].served}' files/gateway-api-controller-watchdog.sh \
  || fail "the watchdog's probe does not ask whether version v1 is served"
grep -q -F '= "True/true" ]' files/gateway-api-controller-watchdog.sh \
  || fail "the watchdog does not require the definition Established with v1 served"
echo "  PASS"
