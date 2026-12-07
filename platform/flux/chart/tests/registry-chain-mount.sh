#!/usr/bin/env bash
# Slot 03 gives source-controller the registry's own chain beside the system
# roots (SOV-240). The cutover step upstream-flip writes the chain to the Secret
# flux-system/cutover-harbor-ca and restarts source-controller; no source
# carries a certSecretRef. This test renders the bp-flux chart with the values
# of clusters/_template/bootstrap-kit/03-flux.yaml and applies the slot's
# post-render patches as Flux does (kubectl kustomize), then asserts that
# source-controller, and no other controller:
#   1. mounts the Secret the step writes (the name of flip.go), optional, read-only;
#   2. sets SSL_CERT_DIR to exactly two directories: the image's roots
#      /etc/ssl/certs first, then the mount of the chain.
# Usage: bash tests/registry-chain-mount.sh. Needs helm, yq and kubectl (CI: the
# versions of .github/workflows/blueprint-release.yaml).

set -euo pipefail

chart_dir="$(cd "$(dirname "$0")/.." && pwd)"
repo_root="$(cd "$chart_dir/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL: $*"; exit 1; }
# same <what> <got> <want>
same() {
  [ "$2" = "$3" ] || fail "$1 is [$2], want [$3]"
  echo "PASS: $1 is [$3]"
}

if [ ! -d "$chart_dir/charts" ] || [ -z "$(ls -A "$chart_dir/charts" 2>/dev/null)" ]; then
  bash "$repo_root/scripts/helm-dep.sh" build "$chart_dir" > "$TMP/dep.log" 2>&1 || { cat "$TMP/dep.log"; fail "helm dependency build"; }
fi

# The name the step writes, read from the step's source.
flip="$repo_root/core/cmd/sovereign-ops/internal/flip/flip.go"
secret="$(sed -n -E 's/^[[:space:]]*chainSecret[[:space:]]*= "([^"]+)"$/\1/p' "$flip")"
[ -n "$secret" ] || fail "no chainSecret constant in $flip"

mkdir "$TMP/slot"
sed -e 's/\${SOVEREIGN_FQDN}/t1.omani.works/g' -e 's/\${[A-Za-z_][A-Za-z0-9_]*:[=-]\([^}]*\)}/\1/g' \
  "$repo_root/clusters/_template/bootstrap-kit/03-flux.yaml" | yq 'select(.kind == "HelmRelease")' > "$TMP/slot/hr.yaml"
yq '.spec.values' "$TMP/slot/hr.yaml" > "$TMP/values.yaml"
helm template flux "$chart_dir" --namespace flux-system -f "$TMP/values.yaml" > "$TMP/slot/all.yaml" 2> "$TMP/render.err" ||
  { cat "$TMP/render.err"; fail "the bp-flux chart does not render with the values of slot 03"; }
yq '{"resources": ["all.yaml"], "patches": .spec.postRenderers[0].kustomize.patches}' "$TMP/slot/hr.yaml" > "$TMP/slot/kustomization.yaml"
kubectl kustomize "$TMP/slot" > "$TMP/render.yaml" || fail "the post-render patches of slot 03 do not apply"

deployment() { yq -o=json -I=0 "select(.kind == \"Deployment\" and .metadata.name == \"$1\")" "$TMP/render.yaml"; }
sc="$(deployment source-controller)"
[ -n "$sc" ] || fail "no source-controller Deployment in the render"

# 1. The Secret, optional: before the cutover it does not exist.
same "the chain volume of source-controller" \
  "$(yq -o=json -I=0 '[.spec.template.spec.volumes[] | select(.secret.secretName == "'"$secret"'")]' <<< "$sc")" \
  "[{\"name\":\"registry-chain\",\"secret\":{\"optional\":true,\"secretName\":\"$secret\"}}]"
same "the chain mount of the manager container" \
  "$(yq -o=json -I=0 '[.spec.template.spec.containers[] | select(.name == "manager") | .volumeMounts[] | select(.name == "registry-chain")]' <<< "$sc")" \
  '[{"mountPath":"/etc/ssl/registry","name":"registry-chain","readOnly":true}]'

# 2. Both directories, the image's roots first and the mount second.
same "SSL_CERT_DIR of the manager container" \
  "$(yq -o=json -I=0 '[.spec.template.spec.containers[] | select(.name == "manager") | .env[] | select(.name == "SSL_CERT_DIR")]' <<< "$sc")" \
  '[{"name":"SSL_CERT_DIR","value":"/etc/ssl/certs:/etc/ssl/registry"}]'

# Only source-controller pulls charts: the other controllers get neither.
others="$(yq -N 'select(.kind == "Deployment" and .metadata.name != "source-controller") |
  select((.spec.template.spec.volumes // [] | map(select(.name == "registry-chain")) | length) > 0 or
         (.spec.template.spec.containers // [] | map(.env // [] | map(select(.name == "SSL_CERT_DIR"))) | flatten | length) > 0) | .metadata.name' "$TMP/render.yaml")"
same "the other controllers with the chain" "$others" ""

echo "All registry-chain tests passed."
