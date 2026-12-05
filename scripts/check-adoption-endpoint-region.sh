#!/usr/bin/env bash
# check-adoption-endpoint-region.sh — CI guard that the Crossplane
# cloudadoption module composes its Huawei API endpoint hosts from the
# REAL cloud region and the installation's API domain, and that both are
# required inputs of the chart.
#
# History (#5270, the class this guard kills): an installation that mimics
# two regions with two isolated networks in one cloud region gives each
# network a Kubernetes-side PSEUDO-region `<region>-a` / `<region>-b`. That
# value is correct for placement/labels/region-affinity — but the cloud
# publishes API DNS ONLY for the real region:
#   {iam,ecs,vpc,elb}.<region>.<domain>   resolves
#   {iam,ecs,vpc,elb}.<region>-a.<domain> NXDOMAIN
# The adoption Workspaces inherited the claim's pseudo-region into their
# endpoint URLs, so 16/24 adoptions could never Observe (live-proven
# hw278, 2026-07-19, UAT rows 206/207/239). Chart 1.3.4 maps mimic->real
# via `local.hw_api_region` (strip a trailing -a/-b after a digit-ending
# base) and builds every endpoint host from it.
#
# The domain and the default region are the chart values cloudApi.domain
# and cloudApi.region (slot 14 gives them from the Sovereign's variables
# CLOUD_API_DOMAIN and CLOUD_REGION); neither has a default. This guard
# renders with the neutral values example-cloud.test and region-1.
#
# Phase 1 (structural) — render the chart with both values, extract the
#   inline OpenTofu module from the cloudadoption Composition, assert every
#   huaweicloud endpoint host is `<service>.${local.hw_api_region}.<domain>`
#   (and none is built from `local.hw_region`), that the hw_api_region local
#   + output exist, and that the region default is the chart's region.
# Phase 1b (inputs) — the refusals, each case its own render:
#   a value that is not a DNS name (or a cloudApi that is not a map) makes
#   `helm template` fail with the sentence that names it; an absent or empty
#   value renders a `cloud` variable whose validation names exactly the
#   values that are missing, and no validation when both are given.
# Phase 2 (hermetic evaluation) — lift the EXACT hw_region/hw_api_region
#   expressions out of the rendered module into a minimal provider-less
#   OpenTofu config and evaluate them with the real tofu runtime, offline:
#     region-1-a -> region-1     (mimic zone a)
#     region-1-b -> region-1     (mimic zone b)
#     region-1   -> region-1     (real region — unchanged)
#     region-9   -> region-9     (another real region — unchanged)
#     ""         -> region-1     (var-empty: the chart's cloudApi.region)
#   and lift the rendered `cloud` variable of the render without values:
#   a huawei adoption is refused with the sentence, a hetzner one is not;
#   the `cloud` variable of the render with both values refuses neither.
#   This evaluates the shipped text itself, not a copy — if the blocks are
#   renamed/moved the extraction fails loudly (exit 2).
# Phase 3 (full-module validate, network) — `tofu init` + `tofu validate`
#   the complete extracted module (downloads the huaweicloud + hcloud
#   providers). Kills the #4739 class (OpenTofu rejecting single-line
#   multi-argument blocks) that a YAML-only lint can never see.
#   Skippable for offline runs: OFFLINE=1 ./scripts/check-adoption-endpoint-region.sh
#
# Usage:  scripts/check-adoption-endpoint-region.sh
# Needs:  helm, yq (v4), tofu
# Exit:   0 = clean, 1 = a regression, 2 = setup/extraction error.

set -euo pipefail

ROOT="${ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
CHART="${ROOT}/platform/crossplane-claims/chart"
COMPOSITION="opentofu-cloud-adoption.compose.openova.io"
TEMPLATE="templates/compositions/cloudadoption.yaml"
DOMAIN="example-cloud.test"
REGION="region-1"

for tool in helm yq tofu; do
  command -v "${tool}" >/dev/null 2>&1 || { echo "ERROR: ${tool} not installed" >&2; exit 2; }
done
[ -d "${CHART}" ] || { echo "ERROR: chart not found at ${CHART}" >&2; exit 2; }

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

EXIT=0
fail() {
  echo "FAIL: $1" >&2
  EXIT=1
}

# module <render> <out>: the inline module of the Composition of <render>; exit 2 when absent.
module() {
  yq ea "select(.kind == \"Composition\" and .metadata.name == \"${COMPOSITION}\") \
    | .spec.pipeline[].input.resources[] | select(.name == \"adoption-workspace\") \
    | .base.spec.forProvider.module" "$1" > "$2"
  if [ ! -s "$2" ] || [ "$(head -c4 "$2")" = "null" ]; then
    echo "ERROR: could not extract the inline module from Composition ${COMPOSITION} of $1" >&2
    exit 2
  fi
}

# cloud_block <module> <out>: the rendered `variable "cloud"` block of <module> (one line or a
# multi-line block); exit 2 when absent.
cloud_block() {
  awk '/^variable "cloud" *\{ type = string \}$/ { print; exit } /^variable "cloud" \{$/ { f = 1 } f { print } f && /^\}$/ { exit }' "$1" > "$2"
  [ -s "$2" ] || { echo "ERROR: could not extract the cloud variable from $1" >&2; exit 2; }
}

# ─── Phase 1 — render + structural assertions ────────────────────────────
echo "== Phase 1: render chart + extract the cloudadoption inline module =="
# The chart includes the library kube-access-lib (file://); charts/ is gitignored.
"$(dirname "${BASH_SOURCE[0]}")/helm-dep.sh" build "${CHART}" >/dev/null
helm template adoption-region-check "${CHART}" \
  --set "cloudApi.domain=${DOMAIN}" --set "cloudApi.region=${REGION}" > "${WORK}/rendered.yaml"
module "${WORK}/rendered.yaml" "${WORK}/module.tf"

# No pipe into `grep -q` under pipefail: grep stops at its first match and the writer dies of SIGPIPE.
sed 's/^ *//' "${WORK}/module.tf" > "${WORK}/module.trimmed"
for svc in iam ecs vpc elb; do
  if ! grep -Fqx "${svc} = \"https://${svc}.\${local.hw_api_region}.${DOMAIN}\"" "${WORK}/module.trimmed"; then
    fail "endpoint host for '${svc}' is not ${svc}.\${local.hw_api_region}.${DOMAIN} (#5270 regression, or the domain is not the chart's cloudApi.domain)"
  fi
done
if grep -Eq '\.\$\{local\.hw_region\}\.' "${WORK}/module.tf"; then
  fail "an endpoint host is built from local.hw_region (the claim/mimic region) — must use local.hw_api_region"
fi
grep -Eq '^\s*hw_api_region\s+=' "${WORK}/module.tf" \
  || fail "module no longer defines the hw_api_region local"
grep -Eq '^output "hw_api_region"' "${WORK}/module.tf" \
  || fail "module no longer exposes the hw_api_region output (Phase-2 hook + live debuggability)"
[ "$(awk '/^variable "huawei_region" \{$/ { f = 1 } f && /^  default = / { print; exit }' "${WORK}/module.tf")" = "  default = \"${REGION}\"" ] \
  || fail "the default of variable huawei_region is not the chart's cloudApi.region"

# ─── Phase 1b — the inputs: refused when malformed, named when missing ───
echo "== Phase 1b: cloudApi.domain and cloudApi.region are required inputs =="
render_refused() { # render_refused <case> <text the error carries> <helm flags...>
  local name="$1" want="$2"
  shift 2
  if helm template adoption-region-check "${CHART}" --show-only "${TEMPLATE}" "$@" > "${WORK}/refused.out" 2>&1; then
    fail "${name}: the render was not refused"
  elif grep -Fq -- "${want}" "${WORK}/refused.out"; then
    echo "  PASS  ${name}: refused"
  else
    fail "${name}: refused without the sentence '${want}': $(grep -v '^WARNING' "${WORK}/refused.out" | head -2 | tr '\n' ' ')"
  fi
}
for bad in "https://${DOMAIN}" "Example-Cloud.test" "example_cloud.test" "example-cloud" ".${DOMAIN}" "example..test" \
  "-example.test" "example-.test" "${DOMAIN}." '${CLOUD_API_DOMAIN}' "example cloud.test"; do
  render_refused "domain '${bad}'" "cloudApi.domain \"${bad}\" (the Sovereign's variable CLOUD_API_DOMAIN) is not a domain name" \
    --set-string "cloudApi.domain=${bad}" --set "cloudApi.region=${REGION}"
done
for bad in "Region-1" "region_1" "-region-1" "region-1-" "region.1" '${CLOUD_REGION}' "region 1"; do
  render_refused "region '${bad}'" "cloudApi.region \"${bad}\" (the Sovereign's variable CLOUD_REGION) is not a cloud region name" \
    --set "cloudApi.domain=${DOMAIN}" --set-string "cloudApi.region=${bad}"
done
render_refused "cloudApi a text" "cloudApi must be a map with the keys domain and region" --set-string "cloudApi=x"

NO_DOMAIN="no cloudApi.domain (the Sovereign's variable CLOUD_API_DOMAIN, the API domain of the installation)"
NO_REGION="no cloudApi.region (the Sovereign's variable CLOUD_REGION, the cloud region of the installation)"
missing_case() { # missing_case <case> <want: both|domain|region|none> <helm flags...>
  local name="$1" want="$2" n=0
  shift 2
  helm template adoption-region-check "${CHART}" "$@" > "${WORK}/missing.yaml"
  module "${WORK}/missing.yaml" "${WORK}/missing.tf"
  cloud_block "${WORK}/missing.tf" "${WORK}/missing-cloud.tf"
  case "${want}" in
    both) grep -Fq "given ${NO_DOMAIN} and ${NO_REGION}. There is no default." "${WORK}/missing-cloud.tf" || n=1 ;;
    domain) grep -Fq "given ${NO_DOMAIN}. There is no default." "${WORK}/missing-cloud.tf" || n=1 ;;
    region) grep -Fq "given ${NO_REGION}. There is no default." "${WORK}/missing-cloud.tf" || n=1 ;;
    none) [ "$(cat "${WORK}/missing-cloud.tf")" = 'variable "cloud"         { type = string }' ] || n=1 ;;
  esac
  if [ "${n}" = 0 ]; then echo "  PASS  ${name}: the cloud variable names ${want}"; else fail "${name}: the cloud variable does not name ${want}: $(tr '\n' ' ' < "${WORK}/missing-cloud.tf")"; fi
}
missing_case "no values" both
missing_case "both empty" both --set-string "cloudApi.domain=" --set-string "cloudApi.region="
missing_case "cloudApi null" both --set "cloudApi=null"
missing_case "domain absent" domain --set "cloudApi.region=${REGION}"
missing_case "domain empty" domain --set-string "cloudApi.domain=" --set "cloudApi.region=${REGION}"
missing_case "region absent" region --set "cloudApi.domain=${DOMAIN}"
missing_case "region empty" region --set "cloudApi.domain=${DOMAIN}" --set-string "cloudApi.region="
missing_case "both given" none --set "cloudApi.domain=${DOMAIN}" --set "cloudApi.region=${REGION}"

# ─── Phase 2 — hermetic evaluation of the shipped expressions ────────────
echo "== Phase 2: evaluate the mimic->real region mapping with tofu (offline) =="
mkdir -p "${WORK}/eval"
HW_REGION_LINE="$(grep -E '^\s*hw_region\s+=' "${WORK}/module.tf" || true)"
HW_API_REGION_LINE="$(grep -E '^\s*hw_api_region\s+=' "${WORK}/module.tf" || true)"
if [ -z "${HW_REGION_LINE}" ] || [ -z "${HW_API_REGION_LINE}" ]; then
  echo "ERROR: could not extract the hw_region/hw_api_region locals from the rendered module" >&2
  exit 2
fi
{
  echo 'variable "huawei_region" { type = string }'
  echo 'locals {'
  echo "${HW_REGION_LINE}"
  echo "${HW_API_REGION_LINE}"
  echo '}'
  echo 'output "hw_api_region" { value = local.hw_api_region }'
} > "${WORK}/eval/main.tf"

( cd "${WORK}/eval" && tofu init -backend=false -input=false >/dev/null )

check_case() {
  local input="$1" want="$2" got
  ( cd "${WORK}/eval" && tofu apply -auto-approve -input=false -var "huawei_region=${input}" >/dev/null )
  got="$(cd "${WORK}/eval" && tofu output -raw hw_api_region)"
  if [ "${got}" = "${want}" ]; then
    echo "  PASS  huawei_region='${input}' -> '${got}'"
  else
    fail "huawei_region='${input}' -> '${got}' (want '${want}')"
  fi
}

check_case "${REGION}-a" "${REGION}"   # mimic zone a
check_case "${REGION}-b" "${REGION}"   # mimic zone b
check_case "${REGION}"   "${REGION}"   # real region — pass-through
check_case "region-9"    "region-9"    # another real region — pass-through
check_case ""            "${REGION}"   # var-empty: the chart's cloudApi.region

echo "== Phase 2b: evaluate the refusal of the cloud variable with tofu (offline) =="
refusal_case() { # refusal_case <helm flags file> <cloud> <want: refused|accepted>
  local dir="${WORK}/refusal-$1-$2" rc=0
  mkdir -p "${dir}"
  cp "${WORK}/cloud-$1.tf" "${dir}/main.tf"
  ( cd "${dir}" && tofu init -backend=false -input=false >/dev/null )
  ( cd "${dir}" && tofu plan -input=false -no-color -var "cloud=$2" > "${dir}/plan.out" 2>&1 ) || rc=$?
  tr '\n' ' ' < "${dir}/plan.out" | tr -s ' ' > "${dir}/plan.line"
  if [ "$3" = refused ] && [ "${rc}" != 0 ] && grep -Fq "The adoption of a huawei resource is refused" "${dir}/plan.line"; then
    echo "  PASS  $1 values, cloud=$2: refused with the sentence"
  elif [ "$3" = accepted ] && [ "${rc}" = 0 ]; then
    echo "  PASS  $1 values, cloud=$2: accepted"
  else
    fail "$1 values, cloud=$2: want $3, tofu plan exit ${rc}: $(tr '\n' ' ' < "${dir}/plan.out" | cut -c1-300)"
  fi
}
helm template adoption-region-check "${CHART}" > "${WORK}/none.yaml"
module "${WORK}/none.yaml" "${WORK}/none.tf"
cloud_block "${WORK}/none.tf" "${WORK}/cloud-no.tf"
cloud_block "${WORK}/module.tf" "${WORK}/cloud-both.tf"
refusal_case no huawei refused
refusal_case no hetzner accepted
refusal_case both huawei accepted

# ─── Phase 3 — full-module validate (needs provider downloads) ───────────
if [ "${OFFLINE:-0}" = "1" ]; then
  echo "== Phase 3: SKIPPED (OFFLINE=1) =="
else
  echo "== Phase 3: tofu validate the complete inline module =="
  for m in module none; do
    mkdir -p "${WORK}/full-${m}"
    cp "${WORK}/${m}.tf" "${WORK}/full-${m}/main.tf"
    ( cd "${WORK}/full-${m}" && tofu init -backend=false -input=false >/dev/null && tofu validate ) \
      || fail "full-module tofu validate failed for the render ${m} (#4739 class: module syntax broken)"
  done
fi

if [ "${EXIT}" -eq 0 ]; then
  echo "OK: adoption endpoints are <service>.<real region>.<cloudApi.domain> (mimic -a/-b stripped, real regions untouched); cloudApi.domain and cloudApi.region are required."
fi
exit "${EXIT}"
