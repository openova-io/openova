#!/usr/bin/env bash
# bp-plane-isolation — the provider-opentofu pod may reach OpenBao (CLD-171).
#
# The DeploymentRuntimeConfig of provider-opentofu
# (clusters/_template/infrastructure/providers/base/provider-opentofu.yaml)
# sets TF_ENCRYPTION, whose key provider openbao asks OpenBao for a data key on
# every tofu run of the pod: the namespaced Workspaces' and the adoption
# Workspaces' alike. Crossplane runs the pod in the namespace kit slot 04
# installs bp-crossplane into. NetworkPolicy openbao-default-deny of this chart,
# rendered with the values of kit slot 26b, admits only the namespaces it
# lists; without that namespace every tofu run of the pod times out.
#
#   O1  the key provider of TF_ENCRYPTION dials the Service openbao in
#       namespace openbao: its address is OPENBAO_CLIENT_ADDRESS, which
#       bp-openbao writes for its own release at the listener stage (SEC-330,
#       platform/openbao/chart/templates/client-vars.yaml), kit slot 08
#       releases it as openbao into openbao, and Crossplane runs in the
#       namespace of kit slot 04;
#   O2  openbao-default-deny, in namespace openbao, has an ingress rule that
#       admits exactly that namespace on every port;
#   O3  the check of O2 can fail: the same render with that namespace taken
#       out of the openbao entry is refused.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3); only plain selections and index access are used.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
kit="$repo/clusters/_template/bootstrap-kit"
runtime="$repo/clusters/_template/infrastructure/providers/base/provider-opentofu.yaml"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
# The chart needs its dependency built to render; a lock this build wrote is
# removed again, so the chart is left as found (as tests/openbao-ingress.sh).
if ! ls "$chart_dir"/charts/*.tgz >/dev/null 2>&1; then
  had_lock=0; [ ! -e "$chart_dir/Chart.lock" ] || had_lock=1
  helm dependency build "$chart_dir" >/dev/null
  [ "$had_lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi

echo "[bp-plane-isolation] O1: who dials OpenBao for the state key"
xp_ns="$(yq ea -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-crossplane") | .spec.targetNamespace' "$kit/04-crossplane.yaml")"
[ -n "$xp_ns" ] && [ "$xp_ns" != null ] || die "kit slot 04 names no targetNamespace for bp-crossplane"
yq ea -N 'select(.kind == "DeploymentRuntimeConfig" and .metadata.name == "provider-opentofu") | .spec.deploymentTemplate.spec.template.spec.containers[] | select(.name == "package-runtime") | .env[] | select(.name == "TF_ENCRYPTION") | .value' "$runtime" > "$tmp/tf-encryption.hcl"
[ -s "$tmp/tf-encryption.hcl" ] || die "the DeploymentRuntimeConfig provider-opentofu sets no TF_ENCRYPTION on container package-runtime"
addr="$(sed -n -E 's/^[[:space:]]*address[[:space:]]*=[[:space:]]*"([^"]*)"[[:space:]]*$/\1/p' "$tmp/tf-encryption.hcl")"
[ "$addr" = '${OPENBAO_CLIENT_ADDRESS}' ] && pass "the key provider dials the address of bp-openbao from $xp_ns" || fail "the key provider's address is '$addr'"
bao_at="$(yq ea -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-openbao") | .spec.releaseName + "." + .spec.targetNamespace' "$kit/08-openbao.yaml")"
[ "$bao_at" = openbao.openbao ] && pass "kit slot 08 releases bp-openbao as openbao into openbao" || fail "kit slot 08 releases bp-openbao at '$bao_at'"

# admitted <render file>: the namespaces openbao-default-deny admits on every port, one per line.
admitted() {
  yq ea -N 'select(.kind == "NetworkPolicy" and .metadata.name == "openbao-default-deny" and .metadata.namespace == "openbao") | .spec.ingress[] | select(.ports == null) | .from[] | .namespaceSelector.matchLabels["kubernetes.io/metadata.name"]' "$1" | grep -v -x -F null || true
}

echo "[bp-plane-isolation] O2: openbao-default-deny admits $xp_ns"
# The kit leaves the listener stage to the cluster variable; unset is stage tls.
yq ea -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-plane-isolation") | .spec.values' "$kit/26b-bp-plane-isolation.yaml" | sed 's|\${OPENBAO_LISTENER_STAGE:=both-clients-plain}||g' > "$tmp/slot-values.yaml"
n="$(yq '.components | length' "$tmp/slot-values.yaml")"
[ "$n" = 0 ] || die "kit slot 26b sets $n components of its own; this test reads the chart's"
helm template plane-isolation "$chart_dir" --api-versions cilium.io/v2 --skip-tests -f "$tmp/slot-values.yaml" > "$tmp/render.yaml"
admitted "$tmp/render.yaml" > "$tmp/admitted"
[ -s "$tmp/admitted" ] || die "the render has no NetworkPolicy openbao-default-deny in namespace openbao"
grep -qxF "$xp_ns" "$tmp/admitted" && pass "openbao-default-deny admits $xp_ns on every port" || fail "openbao-default-deny does not admit $xp_ns; it admits: $(tr '\n' ' ' < "$tmp/admitted")"

echo "[bp-plane-isolation] O3: the check can fail"
NS="$xp_ns" yq '(.components[] | select(.namespace == "openbao") | .allowIngressFrom) |= map(select(. != strenv(NS)))' "$chart_dir/values.yaml" > "$tmp/without.yaml"
helm template plane-isolation "$chart_dir" --api-versions cilium.io/v2 --skip-tests -f "$tmp/without.yaml" > "$tmp/render-without.yaml"
admitted "$tmp/render-without.yaml" > "$tmp/admitted-without"
if [ -s "$tmp/admitted-without" ] && ! grep -qxF "$xp_ns" "$tmp/admitted-without"; then
  pass "without $xp_ns in the openbao entry the check refuses the render"
else
  fail "without $xp_ns in the openbao entry the check still sees: $(tr '\n' ' ' < "$tmp/admitted-without")"
fi

[ "$FAIL" = 0 ] || { echo "FAIL: bp-plane-isolation openbao ingress of the provider pod"; exit 1; }
echo "PASS: bp-plane-isolation openbao ingress of the provider pod"
