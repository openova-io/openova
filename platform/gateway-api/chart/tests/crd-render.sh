#!/usr/bin/env bash
# bp-gateway-api chart integration test (issue #503).
#
# Verifies, in order:
#   1. `helm template` renders without error.
#   2. The render contains exactly 13 CustomResourceDefinitions — the
#      experimental channel of the pinned v1.6.1 bundle (the experimental
#      channel is required: cilium-operator needs TLSRoute, which the
#      standard channel does not ship):
#      - backendtlspolicies.gateway.networking.k8s.io
#      - gatewayclasses.gateway.networking.k8s.io
#      - gateways.gateway.networking.k8s.io
#      - grpcroutes.gateway.networking.k8s.io
#      - httproutes.gateway.networking.k8s.io
#      - listenersets.gateway.networking.k8s.io
#      - referencegrants.gateway.networking.k8s.io
#      - tcproutes.gateway.networking.k8s.io
#      - tlsroutes.gateway.networking.k8s.io
#      - udproutes.gateway.networking.k8s.io
#      - xbackends.gateway.networking.x-k8s.io
#      - xbackendtrafficpolicies.gateway.networking.x-k8s.io
#      - xmeshes.gateway.networking.x-k8s.io
#   3. Each CRD carries `helm.sh/resource-policy: keep` so a Helm
#      uninstall does NOT delete it (Gateway API CRDs are foundational —
#      deleting them on uninstall would orphan every HTTPRoute on the
#      cluster).
#   4. Each CRD's `gateway.networking.k8s.io/bundle-version` annotation
#      matches the `catalyst.openova.io/upstream-gateway-api-version`
#      pin in Chart.yaml (proves no drift between the metadata pin and
#      what's actually vendored under templates/).
#   5. The kinds cilium-operator 1.20 requires at start-up (GatewayClass,
#      Gateway, HTTPRoute, GRPCRoute, TLSRoute, ReferenceGrant,
#      BackendTLSPolicy — operator/pkg/gateway-api/cell.go, checkCRDs) plus
#      ListenerSet each serve version v1. Without it the operator logs
#      "Required GatewayAPI resources are not found" and leaves its
#      Gateway API controller off (v1.3.0 served TLSRoute, BackendTLSPolicy
#      and ReferenceGrant only at alpha/beta versions).
#   6. TLSRoute keeps v1alpha2 served next to v1 (the experimental
#      definition), so TLSRoute objects stored at v1alpha2 stay readable.
#   7. The safe-upgrades ValidatingAdmissionPolicy and its binding render
#      once each, Deny and Fail, with exactly the bundle's two annotations:
#      no keep (an uninstall removes them with the release) and no hook.
#   8. Helm applies the definitions before the policy: the install order
#      Helm sorts by (which `helm template` prints) puts every
#      CustomResourceDefinition before the first ValidatingAdmissionPolicy.
#   9. kubeVersion refuses a 1.31 cluster and accepts 1.32.
#
# This is the canonical CI gate — `chart/scripts/regenerate.sh` (sibling
# directory) is a developer tool, not a test.

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
chart_yaml="$CHART_DIR/Chart.yaml"

for tool in helm yq; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "::error::$tool not on PATH"
    exit 1
  fi
done

upstream_ver="$(awk -F'"' '/catalyst.openova.io\/upstream-gateway-api-version:/ {print $2}' "$chart_yaml")"
if [ -z "$upstream_ver" ]; then
  echo "::error::Could not read catalyst.openova.io/upstream-gateway-api-version from $chart_yaml"
  exit 1
fi
echo "Pinned upstream gateway-api version: $upstream_ver"

# (1) helm template render — write to a tempfile so subsequent greps don't
# trip `set -o pipefail` on SIGPIPE from the ~1.4 MB render piped into
# `grep -q` (grep exits early on first match, the upstream echo gets
# SIGPIPE → status 141 → pipeline fails).
render_file="$(mktemp)"
trap 'rm -f "$render_file" "$render_file.old"' EXIT
helm template smoke-bp-gateway-api "$CHART_DIR" --namespace smoke > "$render_file" 2>&1
if [ ! -s "$render_file" ]; then
  echo "::error::helm template produced empty output"
  exit 1
fi

# (2) exactly 13 CRDs (v1.6.1 experimental channel).
expected_crds=(
  backendtlspolicies.gateway.networking.k8s.io
  gatewayclasses.gateway.networking.k8s.io
  gateways.gateway.networking.k8s.io
  grpcroutes.gateway.networking.k8s.io
  httproutes.gateway.networking.k8s.io
  listenersets.gateway.networking.k8s.io
  referencegrants.gateway.networking.k8s.io
  tcproutes.gateway.networking.k8s.io
  tlsroutes.gateway.networking.k8s.io
  udproutes.gateway.networking.k8s.io
  xbackends.gateway.networking.x-k8s.io
  xbackendtrafficpolicies.gateway.networking.x-k8s.io
  xmeshes.gateway.networking.x-k8s.io
)
want="${#expected_crds[@]}"
crd_count="$(grep -c '^kind: CustomResourceDefinition$' "$render_file" || true)"
if [ "$crd_count" -ne "$want" ]; then
  echo "::error::expected exactly $want CRDs (v1.6.1 experimental channel), got $crd_count"
  grep -A 3 '^kind: CustomResourceDefinition$' "$render_file" | sed -n '1,60p'
  exit 1
fi
echo "  ✓ $want CRDs rendered (experimental channel)"

# (3) each expected CRD is present and has helm.sh/resource-policy: keep
for name in "${expected_crds[@]}"; do
  if ! grep -qE "^  name: $name\$" "$render_file"; then
    echo "::error::CRD $name missing from render"
    exit 1
  fi
  echo "  ✓ $name present"
done

keep_count="$(grep -c '^    helm.sh/resource-policy: keep$' "$render_file" || true)"
if [ "$keep_count" -ne "$want" ]; then
  echo "::error::expected $want helm.sh/resource-policy: keep annotations, got $keep_count"
  exit 1
fi
echo "  ✓ all $want CRDs annotated helm.sh/resource-policy: keep"

# (4) bundle-version annotation matches Chart.yaml pin
bundle_ver_lines="$(grep '^    gateway.networking.k8s.io/bundle-version:' "$render_file" || true)"
if [ -z "$bundle_ver_lines" ]; then
  echo "::error::no bundle-version annotation found in render"
  exit 1
fi
while IFS= read -r line; do
  ver="$(echo "$line" | awk '{print $2}')"
  if [ "$ver" != "$upstream_ver" ]; then
    echo "::error::bundle-version drift — Chart.yaml pin=$upstream_ver, vendored CRD=$ver"
    echo "    line: $line"
    exit 1
  fi
done <<< "$bundle_ver_lines"
echo "  ✓ all CRD bundle-version annotations match Chart.yaml pin ($upstream_ver)"

# (5) the kinds cilium-operator 1.20 requires serve v1
for name in \
    gatewayclasses.gateway.networking.k8s.io \
    gateways.gateway.networking.k8s.io \
    httproutes.gateway.networking.k8s.io \
    grpcroutes.gateway.networking.k8s.io \
    tlsroutes.gateway.networking.k8s.io \
    referencegrants.gateway.networking.k8s.io \
    backendtlspolicies.gateway.networking.k8s.io \
    listenersets.gateway.networking.k8s.io ; do
  served="$(yq -N "select(.kind == \"CustomResourceDefinition\" and .metadata.name == \"$name\") | .spec.versions[] | select(.name == \"v1\" and .served == true) | .name" "$render_file")"
  if [ "$served" != "v1" ]; then
    echo "::error::CRD $name does not serve version v1 — cilium-operator 1.20 leaves its Gateway API controller off"
    exit 1
  fi
  echo "  ✓ $name serves v1"
done

# (6) TLSRoute also keeps v1alpha2 served (the experimental definition):
# TLSRoute objects stored at v1alpha2 stay readable after the upgrade.
served="$(yq -N 'select(.kind == "CustomResourceDefinition" and .metadata.name == "tlsroutes.gateway.networking.k8s.io") | .spec.versions[] | select(.name == "v1alpha2" and .served == true) | .name' "$render_file")"
if [ "$served" != "v1alpha2" ]; then
  echo "::error::CRD tlsroutes.gateway.networking.k8s.io does not serve v1alpha2 — stored TLSRoute objects become unreadable"
  exit 1
fi
echo "  ✓ tlsroutes.gateway.networking.k8s.io keeps v1alpha2 served"

# (7) the safe-upgrades policy and its binding: no keep, no hook
policy=safe-upgrades.gateway.networking.k8s.io
for kind in ValidatingAdmissionPolicy ValidatingAdmissionPolicyBinding; do
  n="$(yq -N "select(.kind == \"$kind\" and .metadata.name == \"$policy\") | .metadata.name" "$render_file" | grep -c . || true)"
  if [ "$n" -ne 1 ]; then
    echo "::error::expected one $kind $policy in the render, got $n"
    exit 1
  fi
  keys="$(yq -N "select(.kind == \"$kind\") | .metadata.annotations | keys | join(\",\")" "$render_file")"
  if [ "$keys" != "gateway.networking.k8s.io/bundle-version,gateway.networking.k8s.io/channel" ]; then
    echo "::error::$kind $policy carries annotations [$keys]; only the bundle's two belong there (no keep, no hook)"
    exit 1
  fi
  echo "  ✓ $kind $policy rendered, without keep or hook"
done
actions="$(yq -N 'select(.kind == "ValidatingAdmissionPolicyBinding") | .spec.policyName + " " + (.spec.validationActions | join(","))' "$render_file")"
if [ "$actions" != "$policy Deny" ]; then
  echo "::error::the binding reads [$actions], not [$policy Deny]"
  exit 1
fi
failure="$(yq -N 'select(.kind == "ValidatingAdmissionPolicy") | .spec.failurePolicy' "$render_file")"
if [ "$failure" != "Fail" ]; then
  echo "::error::the policy's failurePolicy is [$failure], not Fail"
  exit 1
fi
echo "  ✓ the binding denies and the policy fails closed"

# (8) the definitions come before the policy in Helm's install order
last_crd="$(grep -n '^kind: CustomResourceDefinition$' "$render_file" | tail -n 1 | cut -d: -f1)"
first_vap="$(grep -n '^kind: ValidatingAdmissionPolicy$' "$render_file" | sed -n 1p | cut -d: -f1)"
if [ -z "$last_crd" ] || [ -z "$first_vap" ] || [ "$last_crd" -gt "$first_vap" ]; then
  echo "::error::Helm would apply a definition after the policy (last CustomResourceDefinition at line ${last_crd:-none}, first ValidatingAdmissionPolicy at line ${first_vap:-none})"
  exit 1
fi
echo "  ✓ every definition is applied before the policy"

# (9) kubeVersion: 1.31 refused, 1.32 accepted
if helm template smoke-bp-gateway-api "$CHART_DIR" --namespace smoke --kube-version v1.31.0 > "$render_file.old" 2>&1; then
  echo "::error::the chart renders for Kubernetes 1.31, whose API server rejects the v1.6.1 definitions"
  exit 1
fi
if ! grep -q -F 'chart requires kubeVersion: >=1.32.0-0' "$render_file.old"; then
  echo "::error::the 1.31 render failed for another reason:"
  cat "$render_file.old"
  exit 1
fi
if ! helm template smoke-bp-gateway-api "$CHART_DIR" --namespace smoke --kube-version v1.32.0 > "$render_file.old" 2>&1; then
  echo "::error::the chart does not render for Kubernetes 1.32:"
  cat "$render_file.old"
  exit 1
fi
rm -f "$render_file.old"
echo "  ✓ kubeVersion refuses 1.31 and accepts 1.32"

echo ""
echo "bp-gateway-api chart-test passed."
