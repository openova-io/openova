#!/bin/sh
# job-tools - prints the version of every tool the job image holds, one line each.
#
# In the image: job-tools. It exits 1 and names the tool when one is missing or answers with
# another version than versions.env pins, and when a package of packages.txt is not installed.
# build-ci-job-image.yaml runs it in the image before it publishes it; in a job Pod it is the
# proof that the job stands on the tools of the commit the image was built from.
set -eu
here="$(dirname "$(readlink -f "$0")")"
# shellcheck source=scripts/ci-runner/versions.env
. "$here/versions.env"
bad=0

tool() { # pinned-version command [args]: the command's output must hold exactly that version
  want="${1#v}"
  shift
  re="(^|[^0-9.])$(printf '%s' "$want" | sed 's/[.]/[.]/g')([^0-9.]|\$)"
  if ! path="$(command -v "$1")"; then
    echo "job-tools: $1 is missing, $want is pinned" >&2
    bad=1
  elif ! out="$("$@" 2>&1)" || ! printf '%s\n' "$out" | grep -q -E -- "$re"; then
    echo "job-tools: $path is not the pinned $want: $(printf '%s' "$out" | head -n 3 | tr '\n' ' ')" >&2
    bad=1
  else
    printf '%-18s %-12s %s\n' "${path##*/}" "$want" "$path"
  fi
}

tool "$YQ_VERSION" yq --version
tool "$YQ_SECOND_VERSION" "yq-$YQ_SECOND_VERSION" --version
tool "$KUBECTL_VERSION" kubectl version --client
tool "$HELM_VERSION" helm version --short
tool "$KIND_VERSION" kind version
tool "$KIND_SECOND_VERSION" "kind-$KIND_SECOND_VERSION" version
tool "$KYVERNO_VERSION" kyverno version
tool "$KYVERNO_SECOND_VERSION" "kyverno-$KYVERNO_SECOND_VERSION" version
tool "$COSIGN_VERSION" cosign version
tool "$ORAS_VERSION" oras version
tool "$GH_VERSION" gh.real --version
tool "$GO_VERSION" go version

# The packages: fixed by APT_SNAPSHOT and the digest of the base image.
for p in $(sed '/^#/d;/^$/d' "$here/packages.txt"); do
  # shellcheck disable=SC2016 # the fields are dpkg-query's
  if v="$(dpkg-query -W -f '${db:Status-Status} ${Version}' "$p" 2> /dev/null)" && [ "${v%% *}" = installed ]; then
    printf '%-18s %s\n' "$p" "${v#* }"
  else
    echo "job-tools: the package $p is not installed" >&2
    bad=1
  fi
done
exit "$bad"
