# shellcheck shell=bash
# image-origin.sh: the one way a shell check asks a registry about an image.
# Sourced, never run. The Go checks use core/controllers/pkg/imageorigin; the
# rule is the same, and tools/guards/cmd/registry-asks holds every caller to it.
#
# The parent registry holds pull-through projects. A read of a manifest below
# one makes it fetch the whole image by itself. So a check asks the registry the
# image is published on, by HEAD of the manifest, and image_head refuses the
# parent and every project proxy-* before a request is sent.

# The host of the parent: ParentRegistry of the Go package fluxsource. A script
# that cannot read it ends here and asks nothing.
IMAGE_PARENT_REGISTRY="$(sed -n 's/^const ParentRegistry = "\([^"]*\)"$/\1/p' "$(dirname "${BASH_SOURCE[0]}")/../../core/controllers/pkg/fluxsource/fluxsource.go")"
[ -n "$IMAGE_PARENT_REGISTRY" ] || { echo "image-origin.sh: ParentRegistry is not in core/controllers/pkg/fluxsource/fluxsource.go" >&2; exit 2; }

# image_split <reference>: "<host> <repository> <digest or tag>", as a node
# reads it: docker.io and library/ when they are not written, latest without a tag.
image_split() {
  local host="${1%%/*}" rest="${1#*/}" at="latest"
  case "$1" in */*) ;; *) host="" ;; esac
  case "$host" in *.*|*:*|localhost) ;; *) host="docker.io"; rest="$1" ;; esac
  case "$rest" in *@*) at="${rest#*@}"; rest="${rest%%@*}" ;; esac
  case "${rest##*/}" in *:*) [ "$at" != latest ] || at="${rest##*:}"; rest="${rest%:*}" ;; esac
  if [ "$host" = docker.io ]; then case "$rest" in */*) ;; *) rest="library/$rest" ;; esac; fi
  printf '%s %s %s\n' "$host" "$rest" "$at"
}

# image_origin <host> <repository>: "<host> <repository>" where the image is
# published. 1, and nothing printed, for one of the parent or below a
# pull-through project that no registry is known to publish.
image_origin() {
  case "$2" in
    proxy-dockerhub/*) echo "docker.io ${2#*/}" ;;
    proxy-ghcr/*)      echo "ghcr.io ${2#*/}" ;;
    proxy-quay/*)      echo "quay.io ${2#*/}" ;;
    proxy-gcr/*)       echo "gcr.io ${2#*/}" ;;
    proxy-k8s/*)       echo "registry.k8s.io ${2#*/}" ;;
    proxy-xpkg/*)      echo "xpkg.upbound.io ${2#*/}" ;;
    proxy-ecr/*)       echo "public.ecr.aws ${2#*/}" ;;
    proxy-*)           return 1 ;;
    *)
      case "${1%%:*}" in
        "$IMAGE_PARENT_REGISTRY") case "$2" in openova-io/*) echo "ghcr.io $2" ;; *) return 1 ;; esac ;;
        *) echo "$1 $2" ;;
      esac ;;
  esac
}

# image_ask <curl arguments>: one request without its body, asked again with
# backoff on 408, 429 and 5xx (curl honours Retry-After).
image_ask() {
  local -a tls=()
  [ -z "${IMAGE_INSECURE:-}" ] || tls=(-k)
  curl -s "${tls[@]}" --max-time 30 --retry 3 --retry-max-time 60 "$@" 2>/dev/null
}

# image_head <scheme> <host> <repository> <digest or tag>: the HTTP status of a
# HEAD of the manifest, 000 without an answer; 2 when it is refused, which
# stderr says. A Bearer challenge is answered with a token: with
# IMAGE_USERNAME and IMAGE_PASSWORD when both are set, else anonymously.
# IMAGE_HOLDS names a registry of an installation, which holds the images of a
# release below proxy-* itself and fetches none.
image_head() {
  local scheme="$1" host="$2" repo="$3" at="$4" serve="$2" url code challenge realm service token
  local accept='Accept: application/vnd.oci.image.index.v1+json,application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.list.v2+json,application/vnd.docker.distribution.manifest.v2+json'
  local -a login=()
  case "${host%%:*} $repo" in
    "$IMAGE_PARENT_REGISTRY "*) echo "refused: $host/$repo: the parent registry fetches what it is asked for; a check asks the origin of an image" >&2; return 2 ;;
    *" proxy-"*) if [ "$host" != "${IMAGE_HOLDS:-}" ]; then echo "refused: $host/$repo: a pull-through project fetches what it is asked for; a check asks the origin of an image" >&2; return 2; fi ;;
  esac
  [ "$host" != docker.io ] || serve="registry-1.docker.io"
  if [ -n "${IMAGE_USERNAME:-}" ] && [ -n "${IMAGE_PASSWORD:-}" ]; then login=(-u "${IMAGE_USERNAME}:${IMAGE_PASSWORD}"); fi
  url="${scheme}://${serve}/v2/${repo}/manifests/${at}"
  code="$(image_ask --head -o /dev/null -w '%{http_code}' -H "$accept" "$url")" || code=000
  if [ "$code" = 401 ] || [ "$code" = 403 ]; then
    challenge="$(image_ask --head -H "$accept" "$url" | tr -d '\r' | sed -n 's/^[Ww][Ww][Ww]-[Aa]uthenticate:[[:space:]]*//p' | sed -n 1p)"
    realm="$(sed -n 's/.*realm="\([^"]*\)".*/\1/p' <<< "$challenge")"
    service="$(sed -n 's/.*service="\([^"]*\)".*/\1/p' <<< "$challenge")"
    token=""
    case "$realm" in
      "") ;;
      *"://$IMAGE_PARENT_REGISTRY"*) echo "refused: $host names the parent registry as its token service" >&2; return 2 ;;
      *) token="$(image_ask "${login[@]}" "${realm}?service=${service}&scope=repository:${repo}:pull" | sed -n 's/.*"\(token\|access_token\)":[[:space:]]*"\([^"]*\)".*/\2/p' | sed -n 1p)" ;;
    esac
    if [ -n "$token" ]; then
      code="$(image_ask --head -o /dev/null -w '%{http_code}' -H "$accept" -H "Authorization: Bearer ${token}" "$url")" || code=000
    elif [ "${#login[@]}" -gt 0 ]; then
      code="$(image_ask --head -o /dev/null -w '%{http_code}' -H "$accept" "${login[@]}" "$url")" || code=000
    fi
  fi
  echo "$code"
}
