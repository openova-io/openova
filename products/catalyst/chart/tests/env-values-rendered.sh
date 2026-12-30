#!/usr/bin/env bash
# bp-catalyst-platform — no environment value is template text (SVC-652).
#
# The chart is installed in two ways: Helm renders it on a Sovereign, and the
# parent applies the files templates/kustomization.yaml lists as they are.
# Nothing renders a Helm expression on the second way, and a quoted expression
# is valid YAML, so it reaches the program as its value without any error.
#
# Every form below is read whole: each entry of each `env` list of each object
# (containers, init containers, Jobs, CronJobs), and each ConfigMap key named
# like a variable (the ones envFrom hands on). A value with two opening braces
# is red, with the form, the object and the variable. A form in which
# catalyst-api carries no variable at all is red too, never a pass.
#
# Runs under helm and yq as installed by blueprint-release.yaml (yq v4.44.3).
#
# Usage: bash tests/env-values-rendered.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
helm dependency build --skip-refresh "$CHART_DIR" > /dev/null
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"
fail=0

# values FILE — one JSON object {object, name, value} per variable of FILE.
values() {
  yq -o=json -I=0 '
    select(.kind != null) | (.kind + "/" + .metadata.name) as $o |
    .. | select(tag == "!!map") | select(has("env")) | .env | select(tag == "!!seq") | .[] |
    {"object": $o, "name": .name, "value": (.value | tostring)}' "$1"
  yq -o=json -I=0 '
    select(.kind == "ConfigMap") | (.kind + "/" + .metadata.name) as $o |
    .data | select(tag == "!!map") | to_entries | .[] | select(.key | test("^[A-Z][A-Z0-9_]*$")) |
    {"object": $o, "name": .key, "value": (.value | tostring)}' "$1"
}

# judge LABEL FILE
judge() {
  values "$2" > "$TMP/values"
  if ! grep -q '"object":"Deployment/catalyst-api"' "$TMP/values"; then
    echo "FAIL: $1: Deployment catalyst-api carries no environment variable, so nothing was judged" >&2
    fail=1
    return
  fi
  if grep -F '{{' "$TMP/values" > "$TMP/hits"; then
    echo "FAIL: $1: the program would read template text as its value (SVC-652):" >&2
    sed 's/^/  /' "$TMP/hits" >&2
    fail=1
    return
  fi
  echo "  PASS $1: $(wc -l < "$TMP/values") environment values, none is template text"
}

echo "[env-values] Helm, default values"
helm template catalyst . --namespace catalyst-system > "$TMP/default.yaml"
judge "Helm, default values" "$TMP/default.yaml"

echo "[env-values] Helm, a Sovereign with its marketplace"
helm template catalyst . --namespace catalyst-system \
  --set global.sovereignFQDN=sovereign.example \
  --set ingress.marketplace.enabled=true > "$TMP/sovereign.yaml"
judge "Helm, a Sovereign" "$TMP/sovereign.yaml"

echo "[env-values] Helm, a parent (global.sovereignMode=mothership)"
helm template catalyst . --namespace catalyst-system \
  --set global.sovereignMode=mothership > "$TMP/mothership.yaml"
judge "Helm, a parent" "$TMP/mothership.yaml"

echo "[env-values] Kustomize, the files templates/kustomization.yaml lists"
yq '.resources[]' templates/kustomization.yaml > "$TMP/resources"
: > "$TMP/kustomize.yaml"
while IFS= read -r file; do
  printf -- '---\n' >> "$TMP/kustomize.yaml"
  cat "templates/$file" >> "$TMP/kustomize.yaml"
  printf '\n' >> "$TMP/kustomize.yaml"
done < "$TMP/resources"
judge "Kustomize, the parent" "$TMP/kustomize.yaml"

[ "$fail" -eq 0 ] || exit 1
echo "[env-values] ALL FORMS PASS"
