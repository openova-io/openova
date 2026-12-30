#!/usr/bin/env bash
# check-upstream-images.sh: every image a chart renders through the Harbor proxy
# is proven to exist: a third-party image by its upstream registry, here; a
# first-party image by the checks of the release, which this script names.
#
# Usage:
#   scripts/check-upstream-images.sh <image list> <values.yaml with the pin line>
#   scripts/check-upstream-images.sh --self-test      # no docker, no network
#
# The image list holds one reference per line. harbor.<...>/proxy-ghcr/<path> is
# ghcr.io/<path> and .../proxy-dockerhub/<path> is docker.io/<path>.
#
#   third-party   asked at the upstream registry, by its digest when it has one,
#                 else by its tag. One that does not resolve fails.
#   first-party   (ghcr.io/openova-io/...) is not upstream and is not public: a
#                 job that signs in nowhere cannot read it. It passes only as the
#                 sovereign-ops image at the tag of the `# sovereign-ops pin`
#                 line of the values file, and is printed with its proof:
#                   - tools/guards/cmd/sovereign-ops-pin, a guard of every
#                     release cut (CUT_GUARDS in scripts/release-candidate.sh):
#                     all pin lines name one commit of main with current code;
#                   - check 5 of scripts/check-train-coherent.sh, signed in, run
#                     by the same release: the image of that commit is at the
#                     origin, read from the bootstrap kit's own pin lines.
#                 Any other first-party image fails, also one with a digest:
#                 no check proves it for this chart.
#   anything else fails, and so does an empty list.
#
# UPSTREAM_IMAGE_RESOLVER names the program that is called with one reference
# and ends 0 when it resolves (default: HEAD of the manifest, image_head of
# scripts/lib/image-origin.sh).
#
# Exit: 0 every image is proven; 1 one is not; 2 usage or an unreadable input.
set -euo pipefail

ME="$(basename "$0")"
FIRST_PARTY_PREFIX="ghcr.io/openova-io/"
PINNED_IMAGE="ghcr.io/openova-io/openova/sovereign-ops"

# shellcheck source=scripts/lib/image-origin.sh
. "$(dirname "${BASH_SOURCE[0]:-$0}")/lib/image-origin.sh"

resolves() {
  local host repo at
  if [ -n "${UPSTREAM_IMAGE_RESOLVER:-}" ]; then
    "${UPSTREAM_IMAGE_RESOLVER}" "$1" < /dev/null
  else
    read -r host repo at < <(image_split "$1")
    [ "$(image_head https "${host}" "${repo}" "${at}")" = 200 ]
  fi
}

# The tag of the one pin line, in the form the guard sovereign-ops-pin reads.
pin_tag() {
  local tags
  tags="$(sed -n -E 's/^[[:space:]]*tag:[[:space:]]*"([0-9a-f]{7,40})"[[:space:]]+#[[:space:]]*sovereign-ops pin[[:space:]]*$/\1/p' "$1")"
  if [ "$(printf '%s' "${tags}" | grep -c . || true)" -eq 1 ]; then
    printf '%s' "${tags}"
  fi
}

check() {
  local list="$1" values="$2" failed=0 count=0 image path ref digest name pin
  pin="$(pin_tag "${values}")"
  while IFS= read -r image || [ -n "${image}" ]; do
    count=$((count + 1))
    # The host ends at the first slash; the proxy project is the segment after it.
    path="${image#*/}"
    case "${image%%/*} ${path}" in
      harbor.*" proxy-ghcr/"* | harbor.*" proxy-dockerhub/"*) ref="$(image_origin "${image%%/*}" "${path}")"; ref="${ref/ //}" ;;
      *) echo "::error::${image}: not a path of the Harbor proxy"; failed=1; continue ;;
    esac
    # The last path segment holds the tag and the digest.
    case "${ref##*/}" in
      *@sha256:*)
        # By the digest; a tag beside it is for the reader.
        digest="${ref##*@}"
        name="${ref%@*}"
        case "${name##*/}" in *:*) name="${name%:*}" ;; esac
        ref="${name}@${digest}"
        ;;
      *:*) ;;
      *) echo "::error::${image}: neither a tag nor a digest"; failed=1; continue ;;
    esac
    case "${ref}" in
      "${FIRST_PARTY_PREFIX}"*)
        if [ -n "${pin}" ] && [ "${ref}" = "${PINNED_IMAGE}:${pin}" ]; then
          echo "first-party, not asked here: ${image} (the sovereign-ops pin of ${values}; proven by tools/guards/cmd/sovereign-ops-pin and by check 5 of scripts/check-train-coherent.sh, both run by scripts/release-candidate.sh)"
        else
          echo "::error::${image}: a first-party image that is not the one sovereign-ops pin of ${values} (${pin:-no single pin line}): no check proves it"
          failed=1
        fi
        continue
        ;;
    esac
    if resolves "${ref}"; then
      echo "resolves: ${image} (${ref})"
    else
      echo "::error::${image}: ${ref} does not resolve upstream"
      failed=1
    fi
  done < "${list}"
  if [ "${count}" -eq 0 ]; then
    echo "::error::${list} names no image: nothing was checked"
    failed=1
  fi
  return "${failed}"
}

self_test() {
  local bad=0 proxy="harbor.example.test" digest
  # Not local: the trap runs after the function has returned.
  work="$(mktemp -d)"
  trap 'rm -rf "${work}"' EXIT
  digest="sha256:$(printf '%064d' 1)"

  # The stand-in registry knows two references and records what it was asked.
  cat > "${work}/resolver" <<EOF
#!/usr/bin/env bash
echo "\$1" >> "${work}/asked"
case "\$1" in ghcr.io/up/app:1.0|docker.io/up/app@${digest}) exit 0 ;; *) exit 1 ;; esac
EOF
  chmod +x "${work}/resolver"
  printf 'image:\n    tag: "abc1234"  # sovereign-ops pin\n' > "${work}/one.yaml"
  printf 'image:\n    tag: "abc1234"\n' > "${work}/none.yaml"
  printf '  tag: "abc1234"  # sovereign-ops pin\n  tag: "abc1235"  # sovereign-ops pin\n' > "${work}/two.yaml"

  # expect <exit code> <text of the output> <values> <label> <image>...
  expect() {
    local want="$1" text="$2" values="$3" label="$4" rc=0
    shift 4
    : > "${work}/list"
    if [ "$#" -gt 0 ]; then printf '%s\n' "$@" > "${work}/list"; fi
    UPSTREAM_IMAGE_RESOLVER="${work}/resolver" bash "$0" "${work}/list" "${work}/${values}" > "${work}/out" 2>&1 || rc=$?
    if [ "${rc}" -eq "${want}" ] && grep -q -F -e "${text}" "${work}/out"; then
      echo "ok   ${label}"
    else
      echo "FAIL ${label}: exit ${rc}, expected ${want} with '${text}'"
      sed 's/^/     | /' "${work}/out"
      bad=1
    fi
  }

  local own="${proxy}/proxy-ghcr/openova-io/openova"
  : > "${work}/asked"
  expect 0 "first-party, not asked here: ${own}/sovereign-ops:abc1234 " one.yaml "the pinned first-party image passes" "${own}/sovereign-ops:abc1234"
  expect 0 "/sovereign-ops-pin and by check 5 of " one.yaml "and is printed with its proving check" "${own}/sovereign-ops:abc1234"
  if [ -s "${work}/asked" ]; then
    echo "FAIL a first-party image was asked at the upstream registry"; bad=1
  else
    echo "ok   and is not asked at the upstream registry"
  fi
  expect 1 "that is not the one sovereign-ops pin" one.yaml "a first-party image at another tag fails" "${own}/sovereign-ops:def5678"
  expect 1 "that is not the one sovereign-ops pin" one.yaml "another first-party image fails" "${own}/other:abc1234"
  expect 1 "that is not the one sovereign-ops pin" one.yaml "a first-party digest no check reads fails" "${own}/other@${digest}"
  expect 1 "neither a tag nor a digest" one.yaml "a first-party image without tag or digest fails" "${own}/sovereign-ops"
  expect 1 "no single pin line" none.yaml "a tag the pin guard does not know fails" "${own}/sovereign-ops:abc1234"
  expect 1 "no single pin line" two.yaml "two pin lines fail" "${own}/sovereign-ops:abc1234"
  expect 0 "(ghcr.io/up/app:1.0)" one.yaml "a third-party tag that resolves passes" "${proxy}/proxy-ghcr/up/app:1.0"
  expect 0 "(docker.io/up/app@${digest})" one.yaml "a third-party digest is asked without its tag" "${proxy}/proxy-dockerhub/up/app:9@${digest}"
  expect 1 "ghcr.io/up/gone:1.0 does not resolve upstream" one.yaml "a third-party image that does not resolve fails" "${proxy}/proxy-ghcr/up/gone:1.0"
  expect 1 "ghcr.io/up/gone:1.0 does not resolve upstream" one.yaml "and still fails between good images" "${proxy}/proxy-ghcr/up/gone:1.0" "${own}/sovereign-ops:abc1234" "${proxy}/proxy-ghcr/up/app:1.0"
  expect 1 "ghcr.io/openova-iox/app:1.0 does not resolve upstream" one.yaml "a name that only looks first-party is asked upstream" "${proxy}/proxy-ghcr/openova-iox/app:1.0"
  expect 1 "docker.io/up/proxy-ghcr/openova-io/openova/sovereign-ops:abc1234 does not resolve upstream" one.yaml "a third-party path that contains the first-party one is asked upstream" "${proxy}/proxy-dockerhub/up/proxy-ghcr/openova-io/openova/sovereign-ops:abc1234"
  expect 1 "neither a tag nor a digest" one.yaml "a third-party image without tag or digest fails" "${proxy}/proxy-ghcr/up/app"
  expect 1 "not a path of the Harbor proxy" one.yaml "a line that is neither fails" "quay.io/up/app:1.0"
  expect 1 "names no image" one.yaml "an empty list fails"

  if [ "${bad}" -ne 0 ]; then
    echo "SELF-TEST FAILED"
    exit 1
  fi
  echo "self-test ok"
}

if [ "${1:-}" = "--self-test" ] && [ "$#" -eq 1 ]; then
  self_test
  exit 0
fi
if [ "$#" -ne 2 ]; then
  echo "usage: ${ME} <image list> <values.yaml> | --self-test" >&2
  exit 2
fi
for f in "$1" "$2"; do
  if [ ! -r "${f}" ]; then echo "${ME}: cannot read ${f}" >&2; exit 2; fi
done
check "$1" "$2"
