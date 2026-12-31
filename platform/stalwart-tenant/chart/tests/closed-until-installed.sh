#!/usr/bin/env bash
# bp-stalwart-tenant: the public routes never lead to a mail server in its open
# set-up mode.
#
# The routes exist from the first second of an install. A Stalwart that finds no
# configuration starts in a set-up mode that anyone who reaches it can finish. So:
#   1. the server is started with the configuration of this chart, a ConfigMap
#      that is not optional;
#   2. its container takes ADMIN_PASSWORD from a Secret that is not optional:
#      until the store has the value, the kubelet does not start it;
#   3. the routes lead to the webmail and to the mail server's web port, and to
#      nothing else; without a domain there is no route.
#
# Usage: closed-until-installed.sh [chart dir]. Needs helm and yq; no cluster.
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

helm template mail . --set domain.primary=acme.example > "$TMP/all.yaml"
helm template mail . > "$TMP/none.yaml"
q() { yq -N "$1" "$2"; }

server='select(.kind == "StatefulSet") | .spec.template.spec.containers[] | select(.name == "stalwart")'
is "the server starts with a configuration file" "$(q "$server | .args[]" "$TMP/all.yaml")" "$(printf '%s\n' --config /opt/stalwart/etc/config.toml)"
config="$(q 'select(.kind == "ConfigMap" and .data["config.toml"] != null) | .metadata.name' "$TMP/all.yaml")"
[ -n "$config" ] || fail "no ConfigMap holds config.toml"
volume="$(q "select(.kind == \"StatefulSet\") | .spec.template.spec.volumes[] | select(.configMap.name == \"$config\") | .name" "$TMP/all.yaml")"
[ -n "$volume" ] || fail "the Pod has no volume of ConfigMap $config"
is "that ConfigMap is not optional" \
  "$(q "select(.kind == \"StatefulSet\") | .spec.template.spec.volumes[] | select(.name == \"$volume\" and .configMap.optional == true) | .name" "$TMP/all.yaml")" ""
q "$server | .volumeMounts[] | select(.name == \"$volume\") | .mountPath" "$TMP/all.yaml" > "$TMP/mounts"
grep -F '/opt/stalwart/etc' "$TMP/mounts" >/dev/null || fail "the configuration is not mounted where the server reads it"
echo "  PASS  the configuration is mounted where the server reads it"

password="$server | .env[] | select(.name == \"ADMIN_PASSWORD\") | .valueFrom.secretKeyRef"
is "the administrator's password comes from its Secret" "$(q "$password | .name" "$TMP/all.yaml")" "stalwart-admin"
is "and the server does not start without it" "$(q "$password | select(.optional == true) | .name" "$TMP/all.yaml")" ""

q 'select(.kind == "HTTPRoute") | .spec.rules[].backendRefs[].name' "$TMP/all.yaml" | sort -u > "$TMP/backends"
[ -s "$TMP/backends" ] || fail "no route rendered: the test proves nothing"
is "the routes lead to the webmail and the web port only" "$(grep -v -x -E 'mail-bp-stalwart-tenant-web(mail)?' "$TMP/backends" || true)" ""
is "no domain, no route" "$(q 'select(.kind == "HTTPRoute" or .kind == "Ingress") | .metadata.name' "$TMP/none.yaml")" ""
echo "PASS: bp-stalwart-tenant closed until installed"
