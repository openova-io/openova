#!/usr/bin/env bash
# bp-agenity — every image can come from the registry of the Sovereign itself.
# Until now no template read global.imageRegistry, so a Pod that started after
# a Sovereign cut its tie to the outside still named an outside registry.
#
#   1. unset, each image keeps the name the values give it;
#   2. global.imageRegistry moves every image of every Pod to that registry, at
#      the path where the release puts it there: an image of ghcr.io outside
#      openova-io/openova/ lies under proxy-ghcr/;
#   3. every Pod names the pull secret ghcr-pull, in both cases;
#   4. an image the default render does not show stands in the Chart.yaml
#      annotation artifacthub.io/images, where the release looks for it, by its
#      public name.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"

fail() { echo "FAIL: $*" >&2; exit 1; }

render() {
  "$helm" template agenity "$chart_dir" --namespace acme \
    --set sovereignFqdn=acme.example.com \
    --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
    --set "oidcGate.allowedGroups[0]=acme" \
    --set image.tag=1.2.3 \
    --set oidcGate.image.tag=v4.5.6 \
    --api-versions cilium.io/v2 \
    --api-versions external-secrets.io/v1 \
    "$@"
}

# images: "<container>=<image>" of every container and init container, sorted.
images() {
  yq ea -N '[select(.kind == "StatefulSet" or .kind == "Deployment") | .spec.template.spec | ((.initContainers // []) + .containers) | .[] | .name + "=" + .image] | sort | join(" ")' -
}
# pulls: "<kind>=<pull secrets>" of every Pod template, sorted.
pulls() {
  yq ea -N '[select(.kind == "StatefulSet" or .kind == "Deployment") | .kind + "=" + ([.spec.template.spec.imagePullSecrets[].name] | join(","))] | sort | join(" ")' -
}
want() {
  echo "chepherd=$1/openova-io/agenity:1.2.3 oauth2-proxy=$2/proxy-quay/oauth2-proxy/oauth2-proxy:v4.5.6 tool-identity-init=$1/openova-io/agenity:1.2.3 tool-identity=$1/openova-io/agenity:1.2.3 workspace-home=$1/openova-io/agenity:1.2.3"
}

echo "[image-registry] Cases 1 and 3: unset, the names of the values"
r="$(render)"
got="$(images <<<"$r")"
[ "$got" = "$(want ghcr.io "$(yq .oidcGate.image.registryMirror "$chart_dir/values.yaml")")" ] || fail "got $got"
[ "$(pulls <<<"$r")" = "Deployment=ghcr-pull StatefulSet=ghcr-pull" ] || fail "pull secrets: $(pulls <<<"$r")"
echo "  PASS"

echo "[image-registry] Cases 2 and 3: global.imageRegistry moves every image"
r="$(render --set global.imageRegistry=registry.example.com)"
got="$(images <<<"$r")"
[ "$got" = "$(want registry.example.com/proxy-ghcr registry.example.com)" ] || fail "got $got"
got="$(render --set global.imageRegistry=registry.example.com --set image.repository=ghcr.io/openova-io/openova/agenity | images)"
[[ "$got" == "chepherd=registry.example.com/openova-io/openova/agenity:1.2.3 "* ]] || fail "an image of openova-io/openova/ keeps its path; got $got"
[ "$(pulls <<<"$r")" = "Deployment=ghcr-pull StatefulSet=ghcr-pull" ] || fail "pull secrets: $(pulls <<<"$r")"
echo "  PASS"

echo "[image-registry] Case 4: the release finds every image"
default="$("$helm" template agenity "$chart_dir" | yq ea -N '[.. | select(tag == "!!map" and has("image")) | .image] | unique | .[]' -)"
full="$("$helm" template agenity "$chart_dir" --namespace acme \
  --set sovereignFqdn=acme.example.com \
  --set "httpRoute.hostnames[0]=agenity.acme.example.com" \
  --set "oidcGate.allowedGroups[0]=acme" | yq ea -N '[.. | select(tag == "!!map" and has("image")) | .image] | unique | .[]' -)"
listed="$(yq '.annotations["artifacthub.io/images"] | from_yaml | .[].image' "$chart_dir/Chart.yaml")"
# public: the public name of an image that a proxy project serves.
public() { sed -E 's#^[^/]+/proxy-quay/#quay.io/#; s#^[^/]+/proxy-ghcr/#ghcr.io/#; s#^[^/]+/proxy-dockerhub/#docker.io/#' <<<"$1"; }
[ -n "$default" ] || fail "the default render names no image"
hidden=0
while read -r image; do
  grep -qxF -- "$image" <<<"$default" && continue
  hidden=$((hidden + 1))
  grep -qxF -- "$(public "$image")" <<<"$listed" || fail "$(public "$image") is neither in the default render nor in the Chart.yaml annotation artifacthub.io/images"
done <<<"$full"
[ "$hidden" = "$(grep -c . <<<"$listed")" ] || fail "the annotation lists an image no Pod uses: $listed"
echo "  PASS"

echo "[bp-agenity image-registry] All cases PASS"
