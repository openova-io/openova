#!/usr/bin/env bash
# image-architectures.sh - every image this chart can start exists for linux/amd64
# and for linux/arm64 (INF-638): a Sovereign whose only server is an ARM machine
# has its own registry.
#
# The chart is rendered with every optional component on (scanner, metrics
# exporter, internal database, the database Cluster, the Jobs), and the manifest
# of each image is read at the registry it comes from. No layer is fetched.
#
# An image that lacks one of the two fails, and so does an image whose manifest
# was not read: no answer is not a pass. The platform's own images
# (ghcr.io/openova-io/...) cannot be read without a login; they are named and not
# judged here (INF-633 builds them for both architectures).
#
# Usage: bash tests/image-architectures.sh [CHART_DIR]
#   (helm 3, yq v4, jq, curl; reads auth.docker.io, registry-1.docker.io, ghcr.io)
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail
chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
[ -d "$chart_dir/charts" ] || helm dependency build "$chart_dir" > /dev/null
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failed=0
fail() { echo "FAIL: $*" >&2; failed=1; }

# Prints "amd64 arm64" for the manifest in file $1, or what of the two it has.
platforms() {
  jq -r '[.manifests[]? | select(.platform.os == "linux") | .platform.architecture]
    | unique | map(select(. == "amd64" or . == "arm64")) | join(" ")' "$1"
}

# The judge itself, on two manifests that must be told apart.
echo '{"config":{"digest":"sha256:0"},"layers":[]}' > "$tmp/one"
echo '{"manifests":[{"platform":{"os":"linux","architecture":"arm64"}},{"platform":{"os":"linux","architecture":"amd64"}},{"platform":{"os":"unknown","architecture":"unknown"}}]}' > "$tmp/both"
if [ "$(platforms "$tmp/one")" != "" ] || [ "$(platforms "$tmp/both")" != "amd64 arm64" ]; then
  echo "FAIL: the judge does not tell an index of both architectures from a single image" >&2
  exit 1
fi

render() { helm template harbor "$chart_dir" -n harbor --set gateway.host=registry.sov.example "$@"; }
{
  render --api-versions postgresql.cnpg.io/v1 --set crossRegion.regionLocal=true \
    --set harbor.trivy.enabled=true --set harbor.metrics.enabled=true --set releaseSyncLogin.enabled=true
  echo '---'
  render --set harbor.database.type=internal
} > "$tmp/render.yaml"
# An image of a Pod, the database image of a Cluster, and the image
# of the Jobs that only render on a Sovereign or beside a running registry.
{
  yq -N '.. | select(tag == "!!map") | (.image, .imageName) | select(tag == "!!str")' "$tmp/render.yaml"
  yq -N '.pullRobot.image' "$chart_dir/values.yaml"
} | sed '/^$/d;s/^docker\.io\///' | sort -u > "$tmp/images"
for part in core portal jobservice registryctl exporter db; do
  grep -q "goharbor/harbor-$part:" "$tmp/images" || fail "the render does not hold harbor-$part: it would go unread"
done
grep -q "goharbor/trivy-adapter-photon:" "$tmp/images" || fail "the render does not hold the scanner: it would go unread"

accept='Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json'
get() { curl -fsS --max-time 30 --retry 4 --retry-delay 5 --retry-all-errors "$@"; }

while read -r image; do
  case "$image" in
    */openova-io/*) echo "SKIP: $image is the platform's own (INF-633)"; continue ;;
    */proxy-dockerhub/*) host=registry-1.docker.io path="${image#*/proxy-dockerhub/}" ;;
    */proxy-ghcr/*) host=ghcr.io path="${image#*/proxy-ghcr/}" ;;
    *) fail "$image is not pulled through the proxy cache: this check does not know where it comes from"; continue ;;
  esac
  case "$path" in
    *@*) reference="${path#*@}" name="${path%%@*}" name="${name%%:*}" ;;
    *:*) reference="${path##*:}" name="${path%:*}" ;;
    *) fail "$image names no version"; continue ;;
  esac
  case "$host:$name" in
    ghcr.io:*) auth="https://ghcr.io/token?scope=repository:$name:pull" ;;
    *:*/*) auth="https://auth.docker.io/token?service=registry.docker.io&scope=repository:$name:pull" ;;
    *) name="library/$name" auth="https://auth.docker.io/token?service=registry.docker.io&scope=repository:$name:pull" ;;
  esac
  if ! get "$auth" | jq -r '"header = \"Authorization: Bearer \(.token)\""' > "$tmp/pass" ||
    ! get --config "$tmp/pass" -H "$accept" "https://$host/v2/$name/manifests/$reference" > "$tmp/manifest"; then
    fail "$image: its manifest was not read at $host"
    continue
  fi
  got="$(platforms "$tmp/manifest")"
  if [ "$got" = "amd64 arm64" ]; then echo "PASS: $image"
  elif [ -z "$got" ]; then fail "$image: one image of one architecture, no index of both"
  else fail "$image: only $got"; fi
done < "$tmp/images"

[ "$failed" -eq 0 ] && echo "PASS: image-architectures"
exit "$failed"
