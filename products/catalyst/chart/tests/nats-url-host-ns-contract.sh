#!/usr/bin/env bash
# bp-catalyst-platform — NATS + Valkey host-ns render contract gate (#4368 / #4373).
#
# Verifies that on a Sovereign render every NATS *and* Valkey endpoint default
# resolves to its HOST namespace Service
#
#   nats://nats-jetstream.nats-system.svc.cluster.local:4222
#   valkey-primary.valkey.svc.cluster.local:6379
#
# and NEVER to a dead plane-vCluster-syncer-mangled name
#
#   nats://nats-jetstream-x-nats-system-x-mgmt-vcluster.mgmt.svc.cluster.local:4222
#   valkey-primary-x-valkey-x-rtz-vcluster.rtz.svc.cluster.local:6379
#
# WHY THIS GATE EXISTS (#4368 / #4373, live kom4dc/omantel.biz dep
# 4635277cae4ffed9, 2026-06-26):
#
# #3373/#2697 once placed bp-nats-jetstream INSIDE the mgmt vCluster, so the
# chart defaults pointed at the bp-mgmt-vcluster syncer-mangled host name
# `nats-jetstream-x-nats-system-x-mgmt-vcluster.mgmt.svc`. The de-vcluster
# re-home (#4325/#4347/#4348) moved bp-nats-jetstream BACK to the host
# `nats-system` namespace — the mgmt vCluster, its `mgmt` namespace, and the
# mangled syncer Service no longer exist on a Sovereign. The mangled defaults
# were NOT reverted in this chart, so on the live Sovereign:
#   - org-services-config ConfigMap NATS_URL = the mangled name → EVERY
#     Organization service (provisioning/auth/billing/tenant/domain/notification)
#     CrashLooped on `nats connect: dial tcp: lookup ...-mgmt-vcluster...
#     no such host`,
#   - which took the marketplace FUNNEL door (POST /tenant/orgs) DOWN → no Org
#     creation/cart, blocking every funnel walk (#4364 cart install, #4322).
#
# Nothing in CI rendered the chart and asserted the NATS default points at the
# live host-ns Service. This gate fills that hole so any future regression (a
# placement re-home that re-mangles the name, a values default reverted, a typo)
# fails Blueprint Release publish BEFORE the OCI artifact reaches a Sovereign.
#
# Case 2b holds the same contract for catalyst-api's CATALYST_ACCESS_BROKER_URL
# (ACC-204): the access controller's Service in the namespace of kit slot 52,
# on its internal port; Case 2c holds that the namespace baseline lets the
# forward through, and Case 3 that both twins set it by the same expression.
#
# Test framework: pure `helm template` + grep on rendered YAML, matching the
# established tests/sovereign-fqdn-lb-ip-contract.sh + tests/baseline-cnp-allowlist.sh
# pattern. Picked up automatically by .github/workflows/blueprint-release.yaml
# ("Run chart integration tests (chart/tests/*.sh)").
#
# Usage: bash tests/nats-url-host-ns-contract.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"

HOST_NATS="nats://nats-jetstream.nats-system.svc.cluster.local:4222"
DEAD_NATS="nats-jetstream-x-nats-system-x-mgmt-vcluster"
HOST_VALKEY="valkey-primary.valkey.svc.cluster.local:6379"
DEAD_VALKEY="valkey-primary-x-valkey-x-rtz-vcluster"

CM_TEMPLATE="templates/org-services/configmap.yaml"
API_TEMPLATE="templates/api-deployment.yaml"
API_KUSTOMIZE_TEMPLATE="templates/api-deployment-kustomize.yaml"

echo "[nats-url] Case 1: org-services-config ConfigMap NATS_URL renders the HOST-ns name on a Sovereign (#4368/#4373)"
helm template smoke . \
  --set global.sovereignFQDN=omantel.biz \
  --set ingress.marketplace.enabled=true \
  --show-only "${CM_TEMPLATE}" > "$TMP/cm.yaml"

if ! grep -qE '^[[:space:]]*NATS_URL:[[:space:]]*"'"${HOST_NATS}"'"' "$TMP/cm.yaml"; then
  echo "FAIL: org-services-config ConfigMap NATS_URL did not render '${HOST_NATS}' — org-services will CrashLoop 'nats connect: no such host' → funnel door (POST /tenant/orgs) DOWN (#4368/#4373)" >&2
  grep -E '^[[:space:]]*NATS_URL:' "$TMP/cm.yaml" >&2 || true
  exit 1
fi
if grep -q "${DEAD_NATS}" "$TMP/cm.yaml"; then
  echo "FAIL: org-services-config ConfigMap still references the DEAD mgmt-vcluster-mangled NATS name '${DEAD_NATS}' — NXDOMAIN after #4325 de-vcluster (#4368/#4373)" >&2
  grep "${DEAD_NATS}" "$TMP/cm.yaml" >&2 || true
  exit 1
fi
echo "  PASS (NATS_URL=${HOST_NATS}; no mgmt-vcluster-mangled name)"

echo "[nats-url] Case 1b: org-services-config ConfigMap VALKEY_ADDR renders the HOST-ns name (same de-vcluster fallout, same funnel-blocking ConfigMap — #4368/#4373)"
# auth (a funnel-door dependency) dials Valkey at boot; the #4325 de-vcluster
# re-homed bp-valkey from the rtz vCluster back to host ns `valkey`, leaving the
# rtz-vcluster-mangled name NXDOMAIN → auth CrashLoops on `dial tcp: lookup
# ...-rtz-vcluster... no such host` exactly like the NATS case.
if ! grep -qE '^[[:space:]]*VALKEY_ADDR:[[:space:]]*"'"${HOST_VALKEY}"'"' "$TMP/cm.yaml"; then
  echo "FAIL: org-services-config ConfigMap VALKEY_ADDR did not render '${HOST_VALKEY}' — org-services/auth will CrashLoop 'no such host' on the dead rtz-vcluster name (#4368/#4373)" >&2
  grep -E '^[[:space:]]*VALKEY_ADDR:' "$TMP/cm.yaml" >&2 || true
  exit 1
fi
if grep -q "${DEAD_VALKEY}" "$TMP/cm.yaml"; then
  echo "FAIL: org-services-config ConfigMap still references the DEAD rtz-vcluster-mangled Valkey name '${DEAD_VALKEY}' — NXDOMAIN after #4325 de-vcluster (#4368/#4373)" >&2
  grep "${DEAD_VALKEY}" "$TMP/cm.yaml" >&2 || true
  exit 1
fi
echo "  PASS (VALKEY_ADDR=${HOST_VALKEY}; no rtz-vcluster-mangled name)"

echo "[nats-url] Case 2: catalyst-api CATALYST_NATS_URL default renders the HOST-ns name (#4368/#4373)"
helm template smoke-api . \
  --set global.sovereignFQDN=omantel.biz \
  --show-only "${API_TEMPLATE}" > "$TMP/api.yaml"

if ! grep -qE "value:[[:space:]]*'?${HOST_NATS}'?" "$TMP/api.yaml"; then
  echo "FAIL: catalyst-api CATALYST_NATS_URL default did not render '${HOST_NATS}' (#4368/#4373)" >&2
  grep -A6 'name: CATALYST_NATS_URL' "$TMP/api.yaml" | grep -E 'value:' >&2 || true
  exit 1
fi
if grep -qE "value:.*${DEAD_NATS}" "$TMP/api.yaml"; then
  echo "FAIL: catalyst-api CATALYST_NATS_URL default still renders the DEAD mgmt-vcluster-mangled name '${DEAD_NATS}' (#4368/#4373)" >&2
  exit 1
fi
echo "  PASS (CATALYST_NATS_URL default → ${HOST_NATS})"

echo "[nats-url] Case 2b: catalyst-api CATALYST_ACCESS_BROKER_URL default renders the access controller's host-ns Service on its internal port (ACC-204)"
# catalyst-api forwards the disposition of a finding of a recorded session to
# the access controller's internal route; the default names bp-guacamole's
# Service access-controller (platform/guacamole/chart/templates/controller-service.yaml,
# port 8081 named internal) in the namespace of kit slot 52.
# The working folder is the chart since the cd above, and CHART_DIR may be relative.
REPO_ROOT="$(cd ../../.. && pwd)"
GUAC_NS="$(yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-guacamole") | .spec.targetNamespace' "$REPO_ROOT/clusters/_template/bootstrap-kit/52-bp-guacamole.yaml")"
GUAC_PORT="$(sed -n '/- name: internal/{n;s/^[[:space:]]*port: *//p;}' "$REPO_ROOT/platform/guacamole/chart/templates/controller-service.yaml")"
HOST_BROKER="http://access-controller.${GUAC_NS}.svc.cluster.local:${GUAC_PORT}"
if [ "$HOST_BROKER" != "http://access-controller.guacamole.svc.cluster.local:8081" ]; then
  echo "FAIL: the access controller's internal address read from slot 52 and its Service is '${HOST_BROKER}'" >&2
  exit 1
fi
BROKER="$(yq 'select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "catalyst-api") | .env[] | select(.name == "CATALYST_ACCESS_BROKER_URL") | .value' "$TMP/api.yaml")"
if [ "$BROKER" != "$HOST_BROKER" ]; then
  echo "FAIL: catalyst-api CATALYST_ACCESS_BROKER_URL default rendered '${BROKER}', want '${HOST_BROKER}' — every disposition of a finding fails (ACC-204)" >&2
  exit 1
fi
helm template smoke-api . --set global.sovereignFQDN=omantel.biz --set catalystApi.accessBrokerURL=http://broker.example:9 \
  --show-only "${API_TEMPLATE}" > "$TMP/api-broker.yaml"
BROKER="$(yq 'select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "catalyst-api") | .env[] | select(.name == "CATALYST_ACCESS_BROKER_URL") | .value' "$TMP/api-broker.yaml")"
if [ "$BROKER" != "http://broker.example:9" ]; then
  echo "FAIL: catalystApi.accessBrokerURL=http://broker.example:9 rendered CATALYST_ACCESS_BROKER_URL '${BROKER}'" >&2
  exit 1
fi
echo "  PASS (CATALYST_ACCESS_BROKER_URL default → ${HOST_BROKER}; catalystApi.accessBrokerURL moves it)"

echo "[nats-url] Case 2c: the namespace baseline lets catalyst-system reach the access controller on its internal port alone (ACC-204)"
# baseline-default-deny denies every egress of catalyst-system it does not name,
# and its rule 4 does not name guacamole: rule 3e is the one path of the forward.
helm template smoke-api . --set global.sovereignFQDN=omantel.biz \
  --show-only templates/network-policies/baseline-catalyst-system.yaml > "$TMP/cnp.yaml"
BROKER_RULE='select(.metadata.name == "baseline-default-deny") | .spec.egress[] | select(.toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] == "'"${GUAC_NS}"'")'
RULES="$(yq -o=json -I=0 "[${BROKER_RULE}]" "$TMP/cnp.yaml")"
WANT='[{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"'"${GUAC_NS}"'","k8s:app.kubernetes.io/name":"access-controller"}}],"toPorts":[{"ports":[{"port":"'"${GUAC_PORT}"'","protocol":"TCP"}]}]}]'
if [ "$RULES" != "$WANT" ]; then
  echo "FAIL: baseline-default-deny's egress to namespace ${GUAC_NS} is ${RULES}, want ${WANT} — the disposition forward is dropped (ACC-204)" >&2
  exit 1
fi
echo "  PASS (baseline-default-deny admits ${GUAC_NS}/access-controller on ${GUAC_PORT}/TCP and nothing else of ${GUAC_NS})"

echo "[nats-url] Case 2d: the organization controller's NATS_URL is the address of the services that hear it (SVC-649)"
# Without NATS_URL the controller announces the end of an Organization to nobody
# and says nothing about it.
org_nats() {
  helm template smoke-org . "$@" --show-only templates/controllers/organization-controller-deployment.yaml > "$TMP/org.yaml"
  yq 'select(.kind == "Deployment") | .spec.template.spec.containers[] | .env[] | select(.name == "NATS_URL") | .value' "$TMP/org.yaml"
}
want_org_nats() {
  local want="$1" got
  shift
  got="$(org_nats "$@")"
  if [ "$got" != "$want" ]; then
    echo "FAIL: the organization controller's NATS_URL is '${got}', want '${want}' with: $*" >&2
    exit 1
  fi
}
want_org_nats "$HOST_NATS" --set global.sovereignFQDN=sovereign.example
want_org_nats "nats://bus.example:4222" --set global.sovereignFQDN=sovereign.example --set orgServices.eventBus.natsURL=nats://bus.example:4222
want_org_nats "nats://own.example:4222" --set global.sovereignFQDN=sovereign.example --set controllers.organization.env.NATS_URL=nats://own.example:4222
want_org_nats "" --set global.sovereignFQDN=
echo "  PASS (default ${HOST_NATS}; orgServices.eventBus.natsURL moves it; set once)"

echo "[nats-url] Case 3: api-deployment-kustomize twin carries the same host-ns default (render-split parity)"
# The kustomize twin renders only on the kustomize path; assert the source
# default directly so a drift between the two api-deployment templates is caught
# even when the twin is not selected by --show-only on this values set.
if grep -qE "${DEAD_NATS}" "${API_KUSTOMIZE_TEMPLATE}"; then
  echo "FAIL: ${API_KUSTOMIZE_TEMPLATE} still hardcodes the DEAD mgmt-vcluster-mangled NATS default (#4368/#4373)" >&2
  grep -nE "${DEAD_NATS}" "${API_KUSTOMIZE_TEMPLATE}" >&2 || true
  exit 1
fi
if ! grep -qF "${HOST_NATS}" "${API_KUSTOMIZE_TEMPLATE}"; then
  echo "FAIL: ${API_KUSTOMIZE_TEMPLATE} does not carry the host-ns NATS default '${HOST_NATS}' — drift vs api-deployment.yaml (#4368/#4373)" >&2
  exit 1
fi
echo "  PASS (api-deployment-kustomize.yaml default → ${HOST_NATS})"
# The broker's address is set in both twins by the same expression (ACC-204).
broker_expr() { sed -n '/- name: CATALYST_ACCESS_BROKER_URL/{n;s/^[[:space:]]*//p;}' "$1"; }
HELM_BROKER="$(broker_expr "${API_TEMPLATE}")"
KUST_BROKER="$(broker_expr "${API_KUSTOMIZE_TEMPLATE}")"
if [ -z "$HELM_BROKER" ] || [ "$HELM_BROKER" != "$KUST_BROKER" ]; then
  echo "FAIL: CATALYST_ACCESS_BROKER_URL is '${HELM_BROKER}' in ${API_TEMPLATE} and '${KUST_BROKER}' in ${API_KUSTOMIZE_TEMPLATE}; the twins must carry the same expression (ACC-204)" >&2
  exit 1
fi
echo "  PASS (both twins: ${HELM_BROKER})"

echo "[nats-url] Case 4: no mangled NATS or Valkey default anywhere live in the chart source"
# Belt-and-braces: the whole chart source tree must carry ZERO live references
# to either mangled name. Comments documenting the HISTORY of the mangled names
# are allowed (they explain why the gate exists), so scope the scan to value
# lines (`url:`/`addr:`/`host:`/`value:`/`NATS_URL:`/`VALKEY_ADDR:`) rather than
# full-text.
SCAN_KEYS='(url|addr|host|value|NATS_URL|VALKEY_ADDR):'
if grep -rnE "${SCAN_KEYS}.*${DEAD_NATS}" templates/ values.yaml >/dev/null 2>&1; then
  echo "FAIL: a live chart value still points at the DEAD mgmt-vcluster-mangled NATS name (#4368/#4373)" >&2
  grep -rnE "${SCAN_KEYS}.*${DEAD_NATS}" templates/ values.yaml >&2 || true
  exit 1
fi
if grep -rnE "${SCAN_KEYS}.*${DEAD_VALKEY}" templates/ values.yaml >/dev/null 2>&1; then
  echo "FAIL: a live chart value still points at the DEAD rtz-vcluster-mangled Valkey name (#4368/#4373)" >&2
  grep -rnE "${SCAN_KEYS}.*${DEAD_VALKEY}" templates/ values.yaml >&2 || true
  exit 1
fi
echo "  PASS (no live mgmt-vcluster / rtz-vcluster mangled NATS or Valkey value in templates/ or values.yaml)"

echo "[nats-url] ALL CASES PASS — NATS + Valkey defaults resolve to their host-ns Services post-#4325 de-vcluster."
