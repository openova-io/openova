#!/usr/bin/env bash
# bp-librechat: the chat is never open to a visitor before its sign-in is set.
#
# The public route exists from the first second of an install. So:
#   1. the route leads to the chat's Service and to nothing else;
#   2. the Pod mounts the configuration with OPENID_CLIENT_SECRET from OpenBao
#      as a volume that is not optional: without the stored secret the kubelet
#      does not start it, and the route has nobody to answer;
#   3. nobody can register a local account, with or without the sign-in: the
#      first local user of LibreChat becomes its administrator.
#
# Usage: closed-until-sign-in.sh [chart dir]. Needs helm and yq; no cluster.
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

fail() { echo "FAIL: $1" >&2; exit 1; }
is() { [ "$2" = "$3" ] || fail "$1: got '$2', want '$3'"; echo "  PASS  $1"; }

ISSUER=https://auth.sovereign.example/realms/acme
helm template chat . --set route.host=chat.acme.example --set identity.issuerURL="$ISSUER" > "$TMP/on.yaml"
helm template chat . --set route.host=chat.acme.example --set keycloak.enabled=false > "$TMP/off.yaml"

deployment='select(.kind == "Deployment")'
service="$(yq -N "$deployment | .metadata.name" "$TMP/on.yaml")"
is "the route leads to the chat only" \
  "$(yq -N 'select(.kind == "HTTPRoute") | .spec.rules[].backendRefs[].name' "$TMP/on.yaml")" "$service"

volume="$deployment | .spec.template.spec.volumes[] | select(.name == \"env\")"
is "the configuration comes from the Secrets Store driver" "$(yq -N "$volume | .csi.driver" "$TMP/on.yaml")" "secrets-store.csi.k8s.io"
class="$(yq -N "$volume | .csi.volumeAttributes.secretProviderClass" "$TMP/on.yaml")"
is "and its SecretProviderClass is rendered" \
  "$(yq -N 'select(.kind == "SecretProviderClass") | .metadata.name' "$TMP/on.yaml")" "$class"
is "the chat reads it as /app/.env" \
  "$(yq -N "$deployment | .spec.template.spec.containers[0].volumeMounts[] | select(.name == \"env\") | .mountPath" "$TMP/on.yaml")" "/app/.env"
is "the sign-in is the realm's" \
  "$(yq -N "$deployment | .spec.template.spec.containers[0].env[] | select(.name == \"OPENID_ISSUER\") | .value" "$TMP/on.yaml")" "$ISSUER"

for render in on off; do
  is "no local registration (sign-in $render)" \
    "$(yq -N "$deployment | .spec.template.spec.containers[0].env[] | select(.name == \"ALLOW_REGISTRATION\") | .value" "$TMP/$render.yaml")" "false"
done
echo "PASS: bp-librechat closed until its sign-in is set"
