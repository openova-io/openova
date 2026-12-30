#!/usr/bin/env bash
# org-tenants-retired.sh — CTL-208: the org-tenants Flux source is retired. The chart sources
# of the Organizations' Applications live in the bootstrap kit, the cutover repoints them there,
# and the egress gate names no org-tenants.
#
# Before: the Kustomization flux-system/org-tenants applied, besides each Organization's tree,
# the HelmRepositories bp-wordpress-tenant, bp-openclaw, bp-stalwart-tenant and bp-agenity that
# the API's HelmReleases name. Step 08 waited for that Kustomization and skipped it, silently,
# when it was absent; so with the source gone the gate went on passing while a fresh Sovereign
# had none of the four sources.
#
# Evidence, each part able to fail:
#   (a) the render names no org-tenants: no ORG_TENANTS_* variable, no wait for it, HOST_KS_NAMES
#       is "bootstrap-kit sovereign-tls" and HOST_KS_OPTIONAL_NAMES is empty; the ClusterRole
#       grants no update or patch of Kustomizations (only that wait used it);
#   (b) control: a render with org-tenants set back as an optional name is reported by (a);
#   (c) every HelmRepository an Organization's HelmRelease names (the API's handler and the
#       organization-controller's gitops) is a HelmRepository of a file the kit's
#       kustomization.yaml lists, in the namespace the HelmRelease names;
#   (d) the four are in the form step 05 repoints: url oci://${REGISTRY_HOST:=ghcr.io}/... and
#       the pull secret ${REGISTRY_PULL_SECRET:=ghcr-pull}; the Kustomization that applies the kit
#       substitutes from sovereign-variables, the document whose REGISTRY_HOST step 05 sets;
#   (e) controls: a sourceRef the kit lacks is reported by (c); a url written with ghcr.io
#       instead of REGISTRY_HOST is reported by (d).
#
# Usage: bash tests/org-tenants-retired.sh [CHART_DIR]
set -uo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)}"
CHART_DIR="$(cd "${CHART_DIR}" && pwd)"
REPO="$(cd "${CHART_DIR}/../../.." && pwd)"
KIT="${REPO}/clusters/_template/bootstrap-kit"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0
fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }

render() { # render <out> [--set ...]
  local out="$1"; shift
  helm template ssc "${CHART_DIR}" --namespace catalyst --set sovereign.fqdn=sov.example.test "$@" >"${out}" 2>"${out}.err" \
    || { echo "helm template failed:"; cat "${out}.err"; exit 1; }
}
# gate_names_org_tenants <render>: prints each place the render still names the retired source.
gate_names_org_tenants() {
  grep -n -E 'org-tenants|ORG_TENANTS' "$1" | cut -c1-160
  grep -A1 -F -- '- name: HOST_KS_NAMES' "$1" | grep -F 'value: "bootstrap-kit sovereign-tls"' >/dev/null \
    || echo "HOST_KS_NAMES is not \"bootstrap-kit sovereign-tls\""
  grep -A1 -F -- '- name: HOST_KS_OPTIONAL_NAMES' "$1" | grep -F 'value: ""' >/dev/null \
    || echo "HOST_KS_OPTIONAL_NAMES is not empty"
  yq -r 'select(.kind == "ClusterRole") | .rules[]
    | select((.resources // []) | any_c(. == "kustomizations"))
    | select((.verbs // []) | any_c(. == "update" or . == "patch")) | "ClusterRole grants " + (.verbs | join(","))' "$1" \
    | grep -v '^---$'
}
# kit_sources <kit dir>: "name namespace url secret" per HelmRepository of a listed file.
kit_sources() {
  local f
  for f in $(yq -r '.resources[]' "$1/kustomization.yaml"); do
    [ -f "$1/${f}" ] || continue
    yq -r 'select(.kind == "HelmRepository") | .metadata.name + " " + .metadata.namespace + " " + .spec.url + " " + (.spec.secretRef.name // "-")' "$1/${f}"
  done | grep -v '^---$'
}
# consumed <files...>: "name namespace" per HelmRepository sourceRef in the Go sources.
consumed() {
  awk '/kind: HelmRepository$/ { want = 2; next }
       want == 2 && /name:/ { n = $2; want = 1; next }
       want == 1 && /namespace:/ { print n " " $2; want = 0; next }
       want == 1 { print n " flux-system"; want = 0 }' "$@" | grep -v '{{' | sort -u
}
missing_in_kit() { # missing_in_kit <kit sources> <consumed>: the consumed refs the kit lacks
  local name ns
  while read -r name ns; do
    awk -v n="${name}" -v s="${ns}" '$1 == n && $2 == s { found = 1 } END { exit !found }' "$1" || echo "${ns}/${name}"
  done <"$2"
}
FOUR="bp-wordpress-tenant bp-openclaw bp-stalwart-tenant bp-agenity"
# NAMED: the three of the four that the API still names in an Organization's HelmRelease. The
# funnel stopped installing bp-openclaw per Organization (AIP-181); the kit still holds its source.
NAMED="bp-wordpress-tenant bp-stalwart-tenant bp-agenity"
wrong_form() { # wrong_form <kit sources>: each of the four not in the form step 05 repoints
  local name line
  for name in ${FOUR}; do
    line=$(awk -v n="${name}" '$1 == n' "$1")
    [ "$(printf '%s\n' "${line}" | grep -c .)" = 1 ] || { echo "${name}: $(printf '%s\n' "${line}" | grep -c .) objects"; continue; }
    [ "${line}" = "${name} flux-system oci://\${REGISTRY_HOST:=ghcr.io}/\${REGISTRY_PATH_CHARTS:=openova-io} \${REGISTRY_PULL_SECRET:=ghcr-pull}" ] \
      || echo "${name}: ${line}"
  done
}

echo "[org-tenants-retired] (a) the render names no org-tenants"
render "${TMP}/render.yaml"
gate_names_org_tenants "${TMP}/render.yaml" >"${TMP}/a.out"
[ ! -s "${TMP}/a.out" ] && pass "no org-tenants, the gate's names are bootstrap-kit and sovereign-tls, no Kustomization patch" \
  || fail "the render still names the retired source: $(head -3 "${TMP}/a.out" | tr '\n' ';')"

echo "[org-tenants-retired] (b) control: org-tenants set back as an optional name is reported"
render "${TMP}/control.yaml" --set 'egressTest.hostKustomizationGate.optionalNames={org-tenants}'
gate_names_org_tenants "${TMP}/control.yaml" >"${TMP}/b.out"
grep -q -F 'org-tenants' "${TMP}/b.out" && grep -q -F 'HOST_KS_OPTIONAL_NAMES is not empty' "${TMP}/b.out" \
  && pass "the check reports it" || fail "the check missed org-tenants set back: $(tr '\n' ';' <"${TMP}/b.out")"

echo "[org-tenants-retired] (c) every chart source an Organization's HelmRelease names is in the kit"
kit_sources "${KIT}" >"${TMP}/kit.txt"
consumed "${REPO}/products/catalyst/bootstrap/api/internal/handler/organization_gitops.go" \
  "${REPO}/core/controllers/organization/internal/gitops/org_tenant.go" >"${TMP}/consumed.txt"
for name in ${NAMED}; do
  grep -q "^${name} flux-system$" "${TMP}/consumed.txt" || fail "the API no longer names ${name} (this test reads the wrong file)"
done
missing_in_kit "${TMP}/kit.txt" "${TMP}/consumed.txt" >"${TMP}/c.out"
[ ! -s "${TMP}/c.out" ] && pass "$(grep -c . "${TMP}/consumed.txt") sources named, each in the kit" \
  || fail "named but not in the kit: $(tr '\n' ' ' <"${TMP}/c.out")"

echo "[org-tenants-retired] (d) the four are in the form step 05 repoints"
wrong_form "${TMP}/kit.txt" >"${TMP}/d.out"
[ ! -s "${TMP}/d.out" ] && pass "REGISTRY_HOST url and REGISTRY_PULL_SECRET pull secret, once each" \
  || fail "not in the repointed form: $(tr '\n' ';' <"${TMP}/d.out")"
KS="${REPO}/clusters/_template/root/base-primary/bootstrap-kit.yaml"
[ "$(yq -r '.spec.path' "${KS}")" = "./clusters/_template/bootstrap-kit" ] \
  && yq -r '.spec.postBuild.substituteFrom[].name' "${KS}" | grep -x 'sovereign-variables' >/dev/null \
  && pass "the kit's Kustomization substitutes from sovereign-variables" \
  || fail "the Kustomization of ./clusters/_template/bootstrap-kit does not substitute from sovereign-variables"
FLIP="${REPO}/core/cmd/sovereign-ops/internal/flip/flip.go"
grep -q -E '^[[:space:]]*keyHost[[:space:]]*= "REGISTRY_HOST"' "${FLIP}" && grep -q -F 'variables    = "sovereign-variables.yaml"' "${FLIP}" \
  && pass "step 05 sets REGISTRY_HOST in sovereign-variables" || fail "step 05 does not set REGISTRY_HOST of sovereign-variables (${FLIP})"

echo "[org-tenants-retired] (e) controls"
cp "${TMP}/consumed.txt" "${TMP}/consumed-extra.txt"
echo "bp-not-in-the-kit flux-system" >>"${TMP}/consumed-extra.txt"
missing_in_kit "${TMP}/kit.txt" "${TMP}/consumed-extra.txt" | grep -x 'flux-system/bp-not-in-the-kit' >/dev/null \
  && pass "a source the kit lacks is reported" || fail "a source the kit lacks is not reported"
sed 's|^bp-openclaw flux-system oci://${REGISTRY_HOST:=ghcr.io}|bp-openclaw flux-system oci://ghcr.io|' "${TMP}/kit.txt" >"${TMP}/kit-pinned.txt"
wrong_form "${TMP}/kit-pinned.txt" | grep '^bp-openclaw: ' >/dev/null \
  && pass "a url pinned to ghcr.io is reported" || fail "a url pinned to ghcr.io is not reported"

if [ "${FAILURES}" -gt 0 ]; then
  echo "[org-tenants-retired] ${FAILURES} failure(s)"
  exit 1
fi
echo "[org-tenants-retired] all checks passed"
