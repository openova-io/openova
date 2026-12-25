#!/usr/bin/env bash
# The version of bp-vcluster is named in four places, and every Organization's
# virtual cluster fetches exactly the version the controller names. A release's
# bill lists the version of blueprint.yaml, so any other version is absent from
# the registry a Sovereign runs on after its sovereignty cutover.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO_ROOT="$(cd "${CHART_DIR}/../../.." && pwd)"
fail() { echo "FAIL: $1" >&2; exit 1; }

want="$(yq '.version' "${CHART_DIR}/Chart.yaml")"
[ -n "${want}" ] && [ "${want}" != "null" ] || fail "Chart.yaml names no version"

same() { # same <where> <version>
  [ "$2" = "${want}" ] || fail "$1 names [$2], Chart.yaml ${want}"
  echo "ok: $1 names ${want}"
}
same "blueprint.yaml" "$(yq '.spec.version' "${CHART_DIR}/../blueprint.yaml")"
same "the umbrella's controllers.organization.vclusterChartVersion" \
  "$(yq '.controllers.organization.vclusterChartVersion' "${REPO_ROOT}/products/catalyst/chart/values.yaml")"
same "the Organization controller's default" \
  "$(sed -n -E 's/.*envOr\("CATALYST_VCLUSTER_CHART_VERSION", "([^"]*)"\).*/\1/p' "${REPO_ROOT}/core/controllers/organization/cmd/main.go")"

# Helm knows every Organization's release by the chart name vcluster: another
# name uninstalls the virtual clusters that exist (Chart.yaml says why).
[ "$(yq '.name' "${CHART_DIR}/Chart.yaml")" = "vcluster" ] || fail "Chart.yaml is not named vcluster"
[ "$(yq '.spec.manifests.chart' "${CHART_DIR}/../blueprint.yaml")" = "vcluster" ] \
  || fail "blueprint.yaml manifests.chart is not the chart name vcluster: the release's bill would list another address"
echo "ok: the chart name is vcluster"

# The DNS server of the virtual cluster is on a release's bill only through the
# annotation, so the annotation, the default and the controller name one image.
dns="$(yq '.vcluster.controlPlane.coredns.deployment.image' "${CHART_DIR}/values.yaml")"
[ "$(yq '.annotations["artifacthub.io/images"] | from_yaml | .[] | select(.name == "coredns") | .image' "${CHART_DIR}/Chart.yaml")" = "${dns}" ] \
  || fail "the annotation artifacthub.io/images does not list ${dns}"
grep -q -F "/proxy-dockerhub/${dns#docker.io/}" "${REPO_ROOT}/core/controllers/organization/internal/gitops/manifests.go" \
  || fail "the Organization controller does not run ${dns}"
echo "ok: the bill lists ${dns}"

# This chart has the upstream chart's name, so its version is never one of the
# upstream's: the source controller reuses a stored chart of the same name and
# version (Chart.yaml says why and gives the rule this holds).
dep="$(yq '.dependencies[] | select(.name == "vcluster") | .version' "${CHART_DIR}/Chart.yaml")"
[[ "${dep}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "the wrapped upstream chart is [${dep}], not one exact version"
[[ "${want}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "the version ${want} is not MAJOR.MINOR.PATCH"
[ "${dep%.*}" = "${want%.*}" ] || fail "the wrapped upstream chart is ${dep}, not in the minor line of ${want}"
revision=$(( ${want##*.} - ${dep##*.} * 100 ))
[ "${revision}" -ge 1 ] && [ "${revision}" -le 99 ] \
  || fail "the version ${want} is not the upstream patch ${dep##*.} times 100 plus an own revision of 1 to 99: a stored upstream chart could be taken for this one"
echo "ok: ${want} is revision ${revision} over the upstream chart ${dep}"
echo "version-lockstep: all cases passed"
