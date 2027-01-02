#!/usr/bin/env bash
# bp-plane-isolation — machine-ops may reach OpenBao (INF-460).
#
# The controllers of bp-machine-operations, which kit slot 64 installs, log in
# at OpenBao: the operations controller destroys the version of an enrolment
# credential (an admin's password) once its run ends, and the runner Jobs of
# the same namespace read that version. NetworkPolicy openbao-default-deny of
# this chart, rendered with the values of kit slot 26b (it sets no
# `components`, so the chart's own list is the one a Sovereign gets), admits
# only the namespaces it lists. Without that namespace the read is dropped and
# the enrolment fails, and the erase is dropped and the password stays held,
# on a Sovereign of one region too.
#
#   O1  the operations controller, rendered with the values of kit slot 64 in
#       the namespace that slot installs it into, is given the Service openbao
#       of namespace openbao on the TLS listener port 8202.
#   O2  openbao-default-deny, in namespace openbao, has an ingress rule that
#       admits exactly that namespace on 8202 (a rule without ports, or one
#       whose ports hold 8202).
#   O3  the check of O2 can fail: the same render with that namespace taken
#       out of the openbao entry is refused.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
mops_chart="$repo/platform/machine-operations/chart"
kit="$repo/clusters/_template/bootstrap-kit"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
# A chart needs its dependencies built to render; a lock this build wrote is
# removed again, so the chart is left as found (as openbao-ingress.sh).
for c in "$chart_dir" "$mops_chart"; do
  if ! ls "$c"/charts/*.tgz >/dev/null 2>&1; then
    had_lock=0; [ ! -e "$c/Chart.lock" ] || had_lock=1
    helm dependency build "$c" >/dev/null
    [ "$had_lock" = 1 ] || rm -f "$c/Chart.lock"
  fi
done

echo "[bp-plane-isolation] O1: who dials OpenBao from machine-ops"
yq ea -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-machine-operations")' "$kit/64-bp-machine-operations.yaml" > "$tmp/slot64.yaml"
mops_ns="$(yq '.spec.targetNamespace' "$tmp/slot64.yaml")"
[ -n "$mops_ns" ] && [ "$mops_ns" != null ] || die "kit slot 64 names no targetNamespace for bp-machine-operations"
# The kit leaves the listener stage to the cluster variable; unset is stage tls.
yq '.spec.values' "$tmp/slot64.yaml" | sed 's|\${OPENBAO_LISTENER_STAGE:=both-clients-plain}||g' > "$tmp/slot64-values.yaml"
helm template machine-operations "$mops_chart" --namespace "$mops_ns" --skip-tests -f "$tmp/slot64-values.yaml" > "$tmp/mops.yaml"
got="$(yq ea -N 'select(.kind == "Deployment" and .spec.template.metadata.labels["app.kubernetes.io/component"] == "operations") | .spec.template.spec.containers[] | ((.command // []) + (.args // []))[] | select(test("^--openbao-address="))' "$tmp/mops.yaml")"
[ "$got" = "--openbao-address=https://openbao.openbao.svc.cluster.local:8202" ] && pass "the operations controller of $mops_ns dials openbao.openbao:8202" || fail "the operations controller is given: '$got'"

# admitted <render file>: the namespaces openbao-default-deny admits on 8202, one per line.
admitted() {
  yq ea -N 'select(.kind == "NetworkPolicy" and .metadata.name == "openbao-default-deny" and .metadata.namespace == "openbao") | .spec.ingress[] | select(.ports == null or ([.ports[] | select(.port == 8202)] | length) > 0) | .from[] | .namespaceSelector.matchLabels["kubernetes.io/metadata.name"]' "$1" | grep -v -x -F null || true
}

echo "[bp-plane-isolation] O2: openbao-default-deny admits $mops_ns on 8202"
yq ea -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-plane-isolation") | .spec.values' "$kit/26b-bp-plane-isolation.yaml" | sed 's|\${OPENBAO_LISTENER_STAGE:=both-clients-plain}||g' > "$tmp/slot-values.yaml"
n="$(yq '.components | length' "$tmp/slot-values.yaml")"
[ "$n" = 0 ] || die "kit slot 26b sets $n components of its own; this test reads the chart's"
helm template plane-isolation "$chart_dir" --api-versions cilium.io/v2 --skip-tests -f "$tmp/slot-values.yaml" > "$tmp/render.yaml"
admitted "$tmp/render.yaml" > "$tmp/admitted"
[ -s "$tmp/admitted" ] || die "the render has no NetworkPolicy openbao-default-deny in namespace openbao"
grep -qxF "$mops_ns" "$tmp/admitted" && pass "openbao-default-deny admits $mops_ns on 8202" || fail "openbao-default-deny does not admit $mops_ns on 8202; it admits: $(tr '\n' ' ' < "$tmp/admitted")"

echo "[bp-plane-isolation] O3: the check can fail"
NS="$mops_ns" yq '(.components[] | select(.namespace == "openbao") | .allowIngressFrom) |= map(select(. != strenv(NS)))' "$chart_dir/values.yaml" > "$tmp/without.yaml"
helm template plane-isolation "$chart_dir" --api-versions cilium.io/v2 --skip-tests -f "$tmp/without.yaml" > "$tmp/render-without.yaml"
admitted "$tmp/render-without.yaml" > "$tmp/admitted-without"
if [ -s "$tmp/admitted-without" ] && ! grep -qxF "$mops_ns" "$tmp/admitted-without"; then
  pass "without $mops_ns in the openbao entry the check refuses the render"
else
  fail "without $mops_ns in the openbao entry the check still sees: $(tr '\n' ' ' < "$tmp/admitted-without")"
fi

[ "$FAIL" = 0 ] || { echo "FAIL: bp-plane-isolation openbao ingress of machine-ops"; exit 1; }
echo "PASS: bp-plane-isolation openbao ingress of machine-ops"
