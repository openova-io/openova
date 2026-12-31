#!/usr/bin/env bash
# bp-oidc-gate: a person who does not get in reads what happened, and the
# sign-in page can name the application.
#
# For each gate of the render: a sign-in may take an hour, the proxy reads its
# page from the mounted ConfigMap, that ConfigMap holds the page of this chart,
# a changed page starts the proxy again, and the sign-in client is registered
# with the name of the application. The page is the same as in the chart of the
# network observer's gate (bp-cilium).
#
# Usage: gate-page-render.sh [chart dir]
# Needs helm, yq (v4) and bash; no cluster.
set -euo pipefail
chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
helm="${HELM_BIN:-helm}"
fail() { echo "[gate-page] FAIL: $*" >&2; exit 1; }

render="$("$helm" template oidc-gate "$chart_dir" -f - <<'YAML'
sovereignFQDN: smoke.example.com
instances:
  - name: two-words
    upstream: http://one.default.svc.cluster.local:80
  - name: other
    displayName: The "Other" Application
    upstream: http://two.default.svc.cluster.local:80
YAML
)"
page="$chart_dir/files/gate-error.html"
cmp -s "$page" "$chart_dir/../../cilium/chart/files/gate-error.html" || fail "the page differs from the one of bp-cilium"

gate() { deployment="$1" yq "select(.kind == \"Deployment\" and .metadata.name == strenv(deployment)) | .spec.template | $2" <<<"$render"; }
mapfile -t gates < <(yq -N 'select(.kind == "Deployment") | .metadata.name' <<<"$render")
[ "${#gates[@]}" = 2 ] || fail "the render has ${#gates[@]} gates, expected 2"
for g in "${gates[@]}"; do
  args="$(gate "$g" '.spec.containers[0].args[]')"
  grep -qx -- '--cookie-csrf-expire=1h' <<<"$args" || fail "$g: a sign-in may not take an hour"
  dir="$(sed -n 's/^--custom-templates-dir=//p' <<<"$args")"
  volume="$(dir="$dir" gate "$g" '.spec.containers[0].volumeMounts[] | select(.mountPath == strenv(dir)) | .name')"
  [ -n "$dir" ] && [ -n "$volume" ] || fail "$g: nothing is mounted where the proxy looks for its page ('$dir')"
  map="$(volume="$volume" gate "$g" '.spec.volumes[] | select(.name == strenv(volume)) | .configMap.name')"
  got="$(map="$map" yq 'select(.kind == "ConfigMap" and .metadata.name == strenv(map)) | .data["error.html"]' <<<"$render")"
  [ "$got" = "$(cat "$page")" ] || fail "$g: the ConfigMap '$map' does not hold the page of the chart"
  [ "$(gate "$g" '.metadata.annotations["checksum/pages"]')" = "$(sha256sum <"$page" | cut -d' ' -f1)" ] \
    || fail "$g: a changed page does not start the proxy again"
done

names="$(yq -N 'select(.kind == "ConfigMap" and .data["client.json"] != null) | .data["client.json"] | from_json | .name' <<<"$render" | sort)"
[ "$names" = $'The "Other" Application\nTwo Words' ] || fail "the sign-in clients are registered as: $names"
echo "[gate-page] PASS"
