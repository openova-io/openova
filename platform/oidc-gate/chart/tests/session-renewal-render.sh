#!/usr/bin/env bash
# bp-oidc-gate: every gate asks Keycloak for new tokens before the one it holds
# ends. Without that the proxy's cookie, which lives for a week, keeps a person
# signed in who has signed out.

set -euo pipefail

chart_dir="$(cd "$(dirname "$0")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cat >"$tmp/values.yaml" <<'YAML'
sovereignFQDN: t1.omani.works
realm: sovereign
instances:
  - {name: one, enabled: true, clientId: one, upstream: "http://one.default.svc.cluster.local:80"}
  - {name: two, enabled: true, clientId: two, upstream: "http://two.default.svc.cluster.local:80"}
YAML
"${HELM_BIN:-helm}" template oidc-gate "$chart_dir" -f "$tmp/values.yaml" >"$tmp/render.yaml"
for gate in one two; do
  refresh="$(G="oidc-gate-$gate" yq -N 'select(.kind == "Deployment" and .metadata.name == strenv(G)) | .spec.template.spec.containers[0].args[]
    | select(test("^--cookie-refresh="))' "$tmp/render.yaml")"
  life="$(G="$gate" yq -N 'select(.kind == "ConfigMap" and .data["client.json"] != null) | .data["client.json"] | from_json
    | select(.clientId == strenv(G)) | .attributes["access.token.lifespan"]' "$tmp/render.yaml")"
  [[ "$refresh" =~ ^--cookie-refresh=([1-9][0-9]*)m$ ]] || { echo "FAIL: gate $gate renews its session '${refresh:-never}'"; exit 1; }
  [ $((BASH_REMATCH[1] * 120)) -lt "$life" ] || { echo "FAIL: gate $gate: $refresh leaves no second try within the token's $life seconds"; exit 1; }
  echo "PASS: gate $gate: $refresh, the token lives $life seconds"
done
