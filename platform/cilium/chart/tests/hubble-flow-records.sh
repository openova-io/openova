#!/usr/bin/env bash
# bp-cilium: a flow record holds no header value and no query, the proxy writes
# no record of a request, and of all pods only the Hubble page reaches the relay.
#
# The chart is rendered with its own values and, over them, the cilium values of
# bootstrap-kit slot 01, substituted the way Flux does for ${KEY:=default}: a
# setting lost in the chart and one turned off by the slot both fail here. The
# policy of the relay lives in bp-network-policies, the one chart that may hold
# a policy (scripts/check-network-guards.py, G2), so Case 5 renders that chart too.
#
# Cases:
#   1. The upstream chart still has the values this chart sets, by these names.
#   2. cilium-config turns the redaction on: every header value, the query and
#      the password of a request address. No list lets a header through.
#   3. cilium-config turns the proxy's request log off.
#   4. The relay serves over TLS and asks for a client certificate; the page has one.
#   5. The policy object baseline-hubble-relay selects the relay's pods as this
#      chart labels them, closes them, and lets in the page's pods on the
#      relay's port and the machine on the health port, nobody else.
#
# After them the known answers: eight broken inputs must each fail with their own
# message, in every run, so a test that cannot fail does not pass.
#
# Usage: bash hubble-flow-records.sh [CHART_DIR]
# Needs helm, yq (v4) and tar. Exit 0 pass, 1 fail.
set -euo pipefail
# The seven kinds templates/gateway-api-kinds-required.yaml refuses to render without.
GWAPI_V1_KINDS="gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy"
POLICY=baseline-hubble-relay

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# cases <chart dir> <slot file> <policy chart dir>: runs the cases in a subshell; exit 0 when all pass.
cases() (
  set -euo pipefail
  fail() { echo "FAIL: $1" >&2; exit 1; }
  out="$(mktemp -d "$TMP/cases.XXXXXX")"
  cd "$1"
  if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
    bash "$(cd ../../.. && pwd)/scripts/helm-dep.sh" build . >/dev/null
  fi

  echo "[hubble-flow-records] Case 1: the upstream values this chart sets"
  helm show values charts/cilium-*.tgz > "$out/upstream.yaml"
  for path in hubble.redact.enabled hubble.redact.http.urlQuery hubble.redact.http.userInfo \
    hubble.redact.http.headers.allow hubble.redact.http.headers.deny envoy.log.accessLogEnabled \
    hubble.relay.tls.server.enabled hubble.relay.tls.server.mtls; do
    [ "$(yq ".${path%.*} | has(\"${path##*.}\")" "$out/upstream.yaml")" = true ] || fail "the upstream chart has no $path"
  done
  echo "  PASS"

  yq 'select(.kind == "HelmRelease") | .spec.values.cilium | with_entries(select(.key == "hubble" or .key == "envoy")) | {"cilium": .}' \
    "$2" > "$out/raw.yaml"
  sed -E 's/\$\{[A-Z_0-9]+:=([^}]*)\}/\1/g' "$out/raw.yaml" > "$out/values.yaml"
  if grep -q '\${' "$out/values.yaml"; then fail "a substitution is left: $(grep '\${' "$out/values.yaml")"; fi
  helm template cilium . --api-versions "$GWAPI_V1_KINDS" --namespace kube-system -f "$out/values.yaml" > "$out/render.yaml"
  config() { yq ea "select(.kind == \"ConfigMap\" and .metadata.name == \"cilium-config\") | .data[\"$1\"]" "$out/render.yaml"; }

  echo "[hubble-flow-records] Case 2: no header value, no query, no password in a flow record"
  for key in hubble-redact-enabled hubble-redact-http-urlquery hubble-redact-http-userinfo; do
    [ "$(config $key)" = true ] || fail "$key is \"$(config $key)\", not true"
  done
  for key in hubble-redact-http-headers-allow hubble-redact-http-headers-deny; do
    [ "$(config $key)" = null ] || fail "$key is \"$(config $key)\": the value of a header would stay in a record"
  done
  echo "  PASS"

  echo "[hubble-flow-records] Case 3: the proxy writes no record of a request"
  [ "$(config envoy-access-log-enabled)" = false ] \
    || fail "envoy-access-log-enabled is \"$(config envoy-access-log-enabled)\", not false"
  echo "  PASS"

  echo "[hubble-flow-records] Case 4: the relay asks its caller for a certificate"
  yq ea 'select(.kind == "ConfigMap" and .metadata.name == "hubble-relay-config") | .data["config.yaml"]' "$out/render.yaml" > "$out/relay.yaml"
  [ "$(yq '."listen-address"' "$out/relay.yaml")" = ":4245" ] || fail "the relay is not in the render, or not on port 4245"
  [ "$(yq '."disable-server-tls"' "$out/relay.yaml")" = null ] || fail "the relay serves without TLS"
  [ "$(yq '."tls-relay-client-ca-files"' "$out/relay.yaml")" != null ] || fail "the relay asks for no client certificate"
  # pod <name>: the pod template of a Deployment of kube-system.
  pod() { yq ea "select(.kind == \"Deployment\" and .metadata.name == \"$1\") | .spec.template" "$out/render.yaml"; }
  pod hubble-ui > "$out/ui.yaml"
  pod hubble-relay > "$out/relay-pod.yaml"
  [ "$(yq '[.spec.containers[].env[] | select(.name == "TLS_RELAY_CLIENT_CERT_FILE")] | length' "$out/ui.yaml")" = 1 ] \
    || fail "the page has no client certificate for the relay"
  echo "  PASS"

  echo "[hubble-flow-records] Case 5: of all pods only the page reaches the relay"
  helm template network-policies "$3" --skip-tests > "$out/policies.yaml"
  yq ea "select(.kind == \"CiliumClusterwideNetworkPolicy\" and .metadata.name == \"$POLICY\") | .spec" "$out/policies.yaml" > "$out/spec.yaml"
  [ -s "$out/spec.yaml" ] || fail "the policy $POLICY is missing"
  [ "$(yq '.endpointSelector.matchLabels["io.kubernetes.pod.namespace"]' "$out/spec.yaml")" = kube-system ] \
    || fail "$POLICY does not select kube-system"
  [ "$(yq '.endpointSelector.matchLabels["k8s-app"]' "$out/spec.yaml")" = "$(yq '.metadata.labels["k8s-app"]' "$out/relay-pod.yaml")" ] \
    || fail "$POLICY does not select the relay by the label its pods carry"
  [ "$(yq '.enableDefaultDeny.ingress' "$out/spec.yaml")" = true ] || fail "$POLICY does not close the relay"
  yq -o=json -I=0 '.ingress' "$out/spec.yaml" > "$out/ingress"
  ui="$(yq '.metadata.labels["k8s-app"]' "$out/ui.yaml")"
  printf '%s\n' '[{"fromEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"kube-system","k8s-app":"'"$ui"'"}}],"toPorts":[{"ports":[{"port":"4245","protocol":"TCP"}]}]},{"fromEntities":["host"],"toPorts":[{"ports":[{"port":"4222","protocol":"TCP"}]}]}]' > "$out/want"
  cmp -s "$out/ingress" "$out/want" || fail "$POLICY admits other callers than the page and the machine: $(cat "$out/ingress")"
  [ "$(yq '.ingressDeny[0].fromEndpoints[0].matchExpressions[0].values[0]' "$out/spec.yaml")" = "$ui" ] \
    || fail "$POLICY does not deny the other pods of kube-system"
  echo "  PASS"
)

CHART="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$CHART/../../.." && pwd)"
SLOT="$ROOT/clusters/_template/bootstrap-kit/01-cilium.yaml"
POLICIES="$ROOT/platform/network-policies/chart"

cases "$CHART" "$SLOT" "$POLICIES"

echo "[hubble-flow-records] the known answers"
# must_fail <name> <slot file> <policy chart> <expected FAIL text>
must_fail() {
  if cases "$CHART" "$2" "$3" > "$TMP/$1.out" 2>&1; then
    echo "FAIL: known answer $1: the broken input passes the cases" >&2
    exit 1
  fi
  if ! grep -q -F "FAIL: $4" "$TMP/$1.out"; then
    echo "FAIL: known answer $1 failed for another reason:" >&2
    cat "$TMP/$1.out" >&2
    exit 1
  fi
  echo "  ok: $1 fails with \"$4\""
}
# broken <name> <yq edit of the slot's cilium values> <expected FAIL text>
broken() {
  yq "with(select(.kind == \"HelmRelease\") | .spec.values.cilium; $2)" "$SLOT" > "$TMP/$1.yaml"
  must_fail "$1" "$TMP/$1.yaml" "$POLICIES" "$3"
}
broken no-redaction '.hubble.redact.enabled = false' "hubble-redact-enabled is"
broken query-stays '.hubble.redact.http.urlQuery = false' "hubble-redact-http-urlquery is"
broken header-stays '.hubble.redact.http.headers.allow = ["cookie"]' "hubble-redact-http-headers-allow is"
broken request-log '.envoy.log.accessLogEnabled = true' "envoy-access-log-enabled is"
broken relay-plain '.hubble.relay.tls.server.enabled = false' "the relay serves without TLS"
broken relay-any-caller '.hubble.relay.tls.server.mtls = false' "the relay asks for no client certificate"
cp -R "$POLICIES" "$TMP/no-policy"
rm "$TMP/no-policy/templates/$POLICY.yaml"
must_fail no-policy "$SLOT" "$TMP/no-policy" "the policy $POLICY is missing"
cp -R "$POLICIES" "$TMP/wide-policy"
sed -i 's/^        - host$/        - cluster/' "$TMP/wide-policy/templates/$POLICY.yaml"
must_fail wide-policy "$SLOT" "$TMP/wide-policy" "$POLICY admits other callers"

echo "hubble-flow-records: all cases pass, 8 known answers fail as they must"
