#!/usr/bin/env bash
# bp-catalyst-platform — catalyst-api OIDC-broker-secret Reloader watch contract gate (#5277).
#
# Guards the cold-broker SSO 404 root cause diagnosed on hw278 (cutoverComplete=true):
# ten UAT rows (harbor 32/111/181, openbao 33/113/183, guacamole 35/115,
# pdns-admin 36, hubble 39) failed SSO identically — the cold catalyst-pin OIDC
# broker roundtrip to api.<fqdn>/oidc/* returned HTTP 404, so Keycloak rendered
# "Unexpected error when authenticating with identity provider". WARM SSO (an
# existing realm session, which skips the broker) worked.
#
# Mechanism: catalyst-api mounts the `catalyst-pin-broker` Secret (read from the
# store by templates/catalyst-api-pin-broker.yaml, SEC-224) as an `optional: true`
# volume at /var/run/secrets/pin-broker. main.go (cmd/api/main.go) reads the
# file client-secret ONCE at process start and registers the /oidc/* provider
# routes ONLY when it is non-empty. When catalyst-api boots — or is rolled by the
# cutover catalyst-api-env-patch step — before the Secret lands in
# catalyst-system, the file is absent and the routes are silently skipped for the
# Pod's lifetime, permanently 404-ing the cold broker path. The secret is never
# an environment variable.
#
# The self-heal is Stakater Reloader: the Pod-template `secret.reloader.stakater.com/reload`
# annotation must list `catalyst-pin-broker` so the Deployment rolls when the
# Secret lands (identical idiom already used for handover-jwt-public — the
# SOVEREIGN_FQDN race, otech62 — and provisioning-github-token — #3122, hw104).
# It was omitted once; this gate makes any future drop of that watch (or of the
# mount it protects) fail Blueprint Release publish BEFORE the OCI artifact
# reaches a Sovereign.
#
# Test framework: pure `helm template` + grep on rendered YAML, matching the
# established tests/sovereign-fqdn-lb-ip-contract.sh pattern. Picked up
# automatically by .github/workflows/blueprint-release.yaml.
#
# Usage: bash tests/oidc-broker-secret-reloader-contract.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"

API_TEMPLATE="templates/api-deployment.yaml"
PIN_SECRET="catalyst-pin-broker"

helm template smoke . \
  --set global.sovereignFQDN=omantel.biz \
  --show-only "${API_TEMPLATE}" > "$TMP/api.yaml"

echo "[oidc-broker-reloader] Case 1: secret.reloader watch lists ${PIN_SECRET} (#5277)"
RELOAD_LINE="$(grep -E '^[[:space:]]*secret\.reloader\.stakater\.com/reload:' "$TMP/api.yaml" | sed -n 1p)"
if [ -z "${RELOAD_LINE}" ]; then
  echo "FAIL: catalyst-api Pod template carries NO secret.reloader.stakater.com/reload annotation — the boot-race self-heal for optional valueFrom secrets is gone (#5277 / #3122)" >&2
  exit 1
fi
if ! tr ',"' '  ' <<<"${RELOAD_LINE##*reload:}" | tr ' ' '\n' | grep -x "${PIN_SECRET}" >/dev/null; then
  echo "FAIL: secret.reloader watch omits ${PIN_SECRET} — catalyst-api that booted before the pin-broker Secret was reflected will NEVER roll, so /oidc/* stays unwired and Keycloak's cold catalyst-pin broker 404s (hw278 SSO)" >&2
  echo "  rendered: ${RELOAD_LINE}" >&2
  exit 1
fi
echo "  PASS (${RELOAD_LINE##*reload: })"

echo "[oidc-broker-reloader] Case 2: the existing boot-race watches are NOT regressed by the additive fix"
for SECRET in handover-jwt-public provisioning-github-token; do
  if ! grep -q "${SECRET}" <<<"${RELOAD_LINE}"; then
    echo "FAIL: secret.reloader watch dropped ${SECRET} — a pre-existing boot-race self-heal (SOVEREIGN_FQDN / gitops-token) regressed" >&2
    echo "  rendered: ${RELOAD_LINE}" >&2
    exit 1
  fi
done
echo "  PASS (handover-jwt-public + provisioning-github-token still watched)"

echo "[oidc-broker-reloader] Case 3: the watched Secret is the SAME one the pin-broker volume mounts (lockstep — no drift)"
# The volume's secretName must be the SAME secret the Reloader watches, or the
# self-heal targets the wrong resource and the cold-broker 404 reappears silently.
if ! grep -A2 -E '^[[:space:]]*- name: pin-broker$' "$TMP/api.yaml" | grep -E "^[[:space:]]*secretName: ${PIN_SECRET}$" >/dev/null; then
  echo "FAIL: no pin-broker volume sources from ${PIN_SECRET} — volume/Reloader-watch names drifted; the #5277 self-heal watches a Secret the Pod does not read" >&2
  exit 1
fi
if ! grep -A1 -E '^[[:space:]]*- name: pin-broker$' "$TMP/api.yaml" | grep -E '^[[:space:]]*mountPath: /var/run/secrets/pin-broker$' >/dev/null; then
  echo "FAIL: the pin-broker volume is not mounted at /var/run/secrets/pin-broker — main.go reads the broker client secret from that directory" >&2
  exit 1
fi
echo "  PASS (volume pin-broker ← ${PIN_SECRET} at /var/run/secrets/pin-broker, matches the Reloader watch)"

echo "[oidc-broker-reloader] Case 4: the broker client secret is NOT an environment variable (SEC-224)"
if grep -v -E '^[[:space:]]*#' "$TMP/api.yaml" | grep 'CATALYST_PIN_BROKER_CLIENT_SECRET' >/dev/null; then
  echo "FAIL: catalyst-api still wires CATALYST_PIN_BROKER_CLIENT_SECRET — a credential passes through the environment; it must be read from the mounted file" >&2
  exit 1
fi
echo "  PASS (no CATALYST_PIN_BROKER_CLIENT_SECRET env)"

echo "[oidc-broker-reloader] Case 5: ${PIN_SECRET} is only READ from the store, at bp-keycloak's epoch; a mothership renders none (SEC-224)"
helm template smoke . \
  --set global.sovereignFQDN=omantel.biz \
  --show-only templates/catalyst-api-pin-broker.yaml > "$TMP/pin.yaml"
# The store's trust of the OpenBao listener (SEC-330) is a Certificate whose
# Secret holds only ca.crt; it carries no value of the broker, so it is left out.
KINDS="$(yq -r 'select(.metadata.labels."app.kubernetes.io/component" != "openbao-listener-trust") | .kind' "$TMP/pin.yaml" | grep -v -E '^(---|null)?$' | sort -u | tr '\n' ' ')"
if [ "${KINDS}" != "ExternalSecret SecretStore ServiceAccount " ]; then
  echo "FAIL: the reader template renders [${KINDS}] — it must only read (ExternalSecret + its store), never generate or push the value" >&2
  exit 1
fi
PIN_ES="select(.kind == \"ExternalSecret\" and .metadata.name == \"${PIN_SECRET}\")"
ES_NS="$(yq -r "${PIN_ES} | .metadata.namespace" "$TMP/pin.yaml")"
ES_TARGET="$(yq -r "${PIN_ES} | .spec.target.name" "$TMP/pin.yaml")"
ES_KEY="$(yq -r "${PIN_ES} | .spec.data[0].remoteRef.key" "$TMP/pin.yaml")"
if [ "${ES_NS}" != "catalyst-system" ] || [ "${ES_TARGET}" != "${PIN_SECRET}" ]; then
  echo "FAIL: the ExternalSecret writes ${ES_NS}/${ES_TARGET}, not catalyst-system/${PIN_SECRET} that the Pod mounts" >&2
  exit 1
fi
# The working directory is the chart (cd above); CHART_DIR may be relative, as CI passes it.
KC_VALUES="${PWD}/../../../platform/keycloak/chart/values.yaml"
KC_EPOCH="$(yq -r '.generatedSecrets["catalyst-pin-broker"].epoch' "${KC_VALUES}")"
if [ "${ES_KEY}" != "openova/apps/catalyst-system/${PIN_SECRET}/e${KC_EPOCH}" ]; then
  echo "FAIL: the reader reads ${ES_KEY}; bp-keycloak's seed Job writes openova/apps/catalyst-system/${PIN_SECRET}/e${KC_EPOCH} — the epochs drifted" >&2
  exit 1
fi
helm template smoke . \
  --set global.sovereignFQDN=omantel.biz --set global.sovereignMode=mothership \
  > "$TMP/mothership.yaml"
if yq -r 'select(.kind == "ExternalSecret") | .metadata.name' "$TMP/mothership.yaml" | grep -x "${PIN_SECRET}" >/dev/null; then
  echo "FAIL: a mothership renders the ${PIN_SECRET} reader — it has no bp-keycloak seed Job writing the value" >&2
  exit 1
fi
echo "  PASS (ExternalSecret catalyst-system/${PIN_SECRET} ← ${ES_KEY}; none on a mothership)"

echo "[oidc-broker-reloader] All gates green."
