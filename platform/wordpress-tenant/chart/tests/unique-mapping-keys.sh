#!/usr/bin/env bash
# bp-wordpress-tenant - no rendered document holds a mapping key twice
# (SVC-610).
#
# The delivery engine parses a rendered chart strictly before it applies a
# post-render patch: a mapping key that stands twice is an error there
# (`mapping key "app.kubernetes.io/managed-by" already defined at line ...`)
# and the whole release fails. `helm template`, `helm lint` and a plain YAML
# load accept the same document and keep the last value, so nothing else in
# this chart's tests sees it.
#
# Cases:
#   K0  the strict parser (`kubectl kustomize`, no cluster) refuses a planted duplicate and accepts the same
#       document without it (a check that accepts both checks nothing);
#   K1  every render of the value sets below holds each mapping key once, at
#       every depth of every document;
#   K2  each hook Job carries `app.kubernetes.io/managed-by: flux`, the value
#       the cluster's `flux-managed` admission policy asks for, wherever the
#       chart renders the Job; every other object keeps the release service's
#       name (`Helm`).
#
# Usage: bash tests/unique-mapping-keys.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

if [ "$(find charts -mindepth 1 -maxdepth 1 2>/dev/null | wc -l)" -lt 2 ]; then
  helm dependency build >/dev/null
fi

fails=0
pass() { printf '  PASS  %s\n' "$1"; }
fail() { printf '  FAIL  %s\n' "$1"; fails=$((fails + 1)); }

for tool in helm kubectl yq; do
  command -v "$tool" >/dev/null 2>&1 || { echo "unique-mapping-keys: $tool is not on the PATH"; exit 2; }
done

# strict <render>: reads it as the one resource of a kustomization. That is the
# parser the delivery engine's post-render step uses; it reaches no cluster.
strict() {
  mkdir -p "$TMP/k"
  cp "$1" "$TMP/k/render.yaml"
  printf 'resources:\n  - render.yaml\n' > "$TMP/k/kustomization.yaml"
  kubectl kustomize "$TMP/k" 2>&1 >"$TMP/k.out"
}

# One line for each document: kind, name, hook, blueprint label, managed-by label.
FIELDS='[.kind // "none", .metadata.name // "none", .metadata.annotations["helm.sh/hook"] // "none",
  .metadata.labels["catalyst.openova.io/blueprint"] // "none",
  .metadata.labels["app.kubernetes.io/managed-by"] // "none"] | join(" ")'

# K0: the parser itself.
printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: p\n  labels:\n    a: x\n    b: y\n' > "$TMP/one.yaml"
{ cat "$TMP/one.yaml"; printf '    a: z\n'; } > "$TMP/two.yaml"
if ! strict "$TMP/one.yaml" > "$TMP/found"; then
  fail "K0 the parser refuses a document without a duplicate: $(cat "$TMP/found")"
elif strict "$TMP/two.yaml" > "$TMP/found"; then
  fail "K0 the parser accepts a mapping key that stands twice"
elif ! grep -q 'mapping key "a" already defined' "$TMP/found"; then
  fail "K0 the parser failed for another reason: $(cat "$TMP/found")"
else
  pass "K0 the parser refuses a mapping key that stands twice"
fi

check() { # <name> "<hook Job suffixes that must be there>" <helm args...>
  local name="$1" want="$2" bad suffix; shift 2
  if ! helm template blog . --namespace acme "$@" > "$TMP/out.yaml" 2> "$TMP/err"; then
    fail "K1 $name: the render failed: $(cat "$TMP/err")"
    return
  fi
  if ! strict "$TMP/out.yaml" > "$TMP/found"; then
    fail "K1 $name"
    sed 's/^/          /' "$TMP/found"
    return
  fi
  yq -N "$FIELDS" "$TMP/out.yaml" > "$TMP/fields"
  bad=$(awk '
    $1 == "Job" && $3 != "none" { if ($5 != "flux") print $1 "/" $2 ": managed-by is " $5 ", a hook Job needs flux"; next }
    $4 == "bp-wordpress-tenant" { n++; if ($5 != "Helm") print $1 "/" $2 ": managed-by is " $5 ", not the release service" }
    END { if (!n) print "no object with this chart'"'"'s labels in the render" }' "$TMP/fields")
  for suffix in $want; do
    grep -Eq -- "^Job [^ ]*-$suffix [^ ]+ bp-wordpress-tenant flux\$" "$TMP/fields" ||
      bad+=$'\n'"no hook Job *-$suffix with flux in this render"
  done
  if [ -z "$bad" ]; then
    pass "K1/K2 $name"
  else
    fail "K2 $name"
    printf '%s\n' "$bad" | sed 's/^/          /'
  fi
}

MAIL=(--set adminUser.email=admin@acme.example.local)
API=(--api-versions postgresql.cnpg.io/v1 --api-versions cilium.io/v2 --api-versions cert-manager.io/v1
  --api-versions external-secrets.io/v1 --api-versions external-secrets.io/v1alpha1
  --api-versions gateway.networking.k8s.io/v1)
BASE=("${MAIL[@]}" "${API[@]}")
APP=(--set openova.application.name=blog --set openova.application.namespace=acme)
P=database.topology.promotion
A="region-a"
B="region-b"
PRIMARY=(--set "openova.topology.self=$A" --set "openova.topology.primary=$A" --set "openova.topology.peers={$B}")
STANDBY=(--set "openova.topology.self=$B" --set "openova.topology.primary=$A" --set "openova.topology.peers={$A}")
HOT=(--set openova.topology.mode=active-hot-standby --set "$P.mechanism=manual")
PASSIVE=(--set openova.topology.mode=active-passive --set "$P.mechanism=manual")
IDENTITY=(--set openova.identity.realm=acme --set openova.identity.issuerURL=https://auth.example.test/realms/acme
  --set openova.identity.idpHint=broker)
JOBS="oidc-config admin-user"

check "default values" ""
check "default values, database operator present" "" --api-versions postgresql.cnpg.io/v1
check "administrator mail" "$JOBS" "${MAIL[@]}"
check "every optional API present" "$JOBS" "${BASE[@]}"
check "sign-in by the oidc values" "$JOBS" "${BASE[@]}" --set oidc.issuerURL=https://auth.example.test/realms/acme \
  --set oidc.clientId=wordpress --set oidc.clientSecretName=wordpress-oidc --set oidc.defaultRole=editor
check "sign-in by the older keycloak values" "$JOBS" "${BASE[@]}" --set keycloak.realmURL=https://auth.example.test/realms/acme \
  --set keycloak.clientID=wordpress --set keycloak.clientSecretName=wordpress-oidc
check "sign-in by the platform's identity contract" "$JOBS" "${BASE[@]}" "${APP[@]}" "${IDENTITY[@]}"
check "sign-in off" "admin-user" "${BASE[@]}" --set oidc.enabled=false
check "web address" "$JOBS" "${BASE[@]}" --set gateway.host=blog.example.test
check "network policies off" "$JOBS" "${BASE[@]}" --set networkPolicy.enabled=false
check "own image registry" "$JOBS" "${BASE[@]}" --set global.imageRegistry=registry.example.test/proxy
check "media on a volume" "$JOBS" "${BASE[@]}" --set media.store=pvc
check "media migration" "$JOBS media-migrate" "${BASE[@]}" --set media.migrateLegacyPvc=always
check "dynamic database credentials" "$JOBS" "${BASE[@]}" \
  --set-json 'databaseCredentials.dynamic=[{"serviceAccount":"reports","database":"wordpress","mode":"ro","ttl":"2m"}]'
check "two regions, hot standby, primary" "$JOBS media-migrate" "${BASE[@]}" "${APP[@]}" "${HOT[@]}" "${PRIMARY[@]}" \
  --set media.migrateLegacyPvc=always
check "two regions, hot standby, primary with identity contract" "$JOBS" "${BASE[@]}" "${APP[@]}" "${HOT[@]}" "${PRIMARY[@]}" "${IDENTITY[@]}"
check "two regions, hot standby, standby" "" "${BASE[@]}" "${APP[@]}" "${HOT[@]}" "${STANDBY[@]}"
check "two regions, active-passive, primary" "$JOBS" "${BASE[@]}" "${APP[@]}" "${PASSIVE[@]}" "${PRIMARY[@]}"
check "two regions, active-passive, standby" "" "${BASE[@]}" "${APP[@]}" "${PASSIVE[@]}" "${STANDBY[@]}"

if [ "$fails" -gt 0 ]; then
  echo "unique-mapping-keys: $fails failed"
  exit 1
fi
echo "unique-mapping-keys: all passed"
