#!/usr/bin/env bash
# Step 05 (upstream-flip) runs under its own ServiceAccount with exactly the
# rights the step uses (SOV-240): it lists the Flux sources, HelmCharts and
# Crossplane packages and asks the HelmCharts to reconcile; it reads the
# registry's wildcard Secret in kube-system, writes the chain Secret, reads the
# release the Sovereign runs and restarts source-controller in flux-system; its init container reads the Gitea
# token. This test renders the chart and expands every rule bound to the
# ServiceAccount of the step's podSpec into one line per
# scope|group|resource|name|verb ("*" for a cluster scope or no resourceNames),
# then requires that set to equal the expected one EXACTLY: a wider verb, a
# lost resourceNames, another resource or another binding is RED. The names
# come from the step's source (core/cmd/sovereign-ops/internal/flip/flip.go)
# and from the rendered podSpec, never from a copy kept here.
#
# Proven able to fail: cases 4-6 widen the render three ways and require RED.
# Cases 7-9: the render refuses an upstreamFlip.waitSeconds that is not below
# stepTimeouts.upstreamFlipSeconds, including when the deadline is unset.
# Usage: bash tests/upstream-flip-rights.sh. Needs helm and yq.
set -uo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
REPO_ROOT="$(cd "${CHART_DIR}/../../.." && pwd)"
FQDN="hw296.omani.works"
NS="catalyst"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
FAILURES=0

fail() { echo "  FAIL — $*"; FAILURES=$((FAILURES + 1)); }
pass() { echo "  ok   — $*"; }

echo "== SOV-240 step 05 runs with exactly its own rights =="

helm template ssc "${CHART_DIR}" --namespace "${NS}" --set sovereign.fqdn="${FQDN}" >"${TMP}/render.yaml" 2>"${TMP}/render.err" || {
  echo "helm template failed:"; cat "${TMP}/render.err"; exit 1
}

# The names the step uses, from its source.
FLIP="${REPO_ROOT}/core/cmd/sovereign-ops/internal/flip/flip.go"
chain="$(sed -n -E 's/^[[:space:]]*chainSecret[[:space:]]*= "([^"]+)"$/\1/p' "${FLIP}")"
controller="$(sed -n -E 's#^[[:space:]]*controller[[:space:]]*= "/apis/apps/v1/namespaces/flux-system/deployments/([^"]+)"$#\1#p' "${FLIP}")"
prefix="$(sed -n -E 's/^[[:space:]]*src := "([^"]+)" \+ strings\.ReplaceAll\(fqdn, "\.", "-"\)$/\1/p' "${FLIP}")"
running="$(sed -n -E 's#^[[:space:]]*releasePath[[:space:]]*= "/api/v1/namespaces/flux-system/configmaps/([^"]+)"$#\1#p' "${FLIP}")"
if [ -z "${chain}" ] || [ -z "${controller}" ] || [ -z "${prefix}" ] || [ -z "${running}" ]; then
  echo "cannot read chainSecret [${chain}], controller [${controller}], releasePath [${running}] or the wildcard prefix [${prefix}] from ${FLIP}"; exit 1
fi

yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-05-upstream-flip") | .data.podSpec' "${TMP}/render.yaml" >"${TMP}/podspec.yaml"
SA="$(yq '.serviceAccountName' "${TMP}/podspec.yaml")"
patns="$(yq '.initContainers[] | select(.name == "gitea-token") | .env[] | select(.name == "PAT_NAMESPACE") | .value' "${TMP}/podspec.yaml")"
patsecret="$(yq '.initContainers[] | select(.name == "gitea-token") | .env[] | select(.name == "PAT_SECRET") | .value' "${TMP}/podspec.yaml")"

cat >"${TMP}/want.txt" <<EOF
*|pkg.crossplane.io|functions|*|list
*|pkg.crossplane.io|providers|*|list
*|source.toolkit.fluxcd.io|gitrepositories|*|list
*|source.toolkit.fluxcd.io|helmcharts|*|list
*|source.toolkit.fluxcd.io|helmcharts|*|patch
*|source.toolkit.fluxcd.io|helmrepositories|*|list
*|source.toolkit.fluxcd.io|ocirepositories|*|list
flux-system||configmaps|${running}|get
flux-system||secrets|*|create
flux-system||secrets|${chain}|get
flux-system||secrets|${chain}|update
flux-system|apps|deployments|${controller}|get
flux-system|apps|deployments|${controller}|patch
kube-system||secrets|${prefix}${FQDN//./-}|get
${patns}||secrets|${patsecret}|get
EOF
LC_ALL=C sort -u -o "${TMP}/want.txt" "${TMP}/want.txt"

# rights <render> <podSpec> -> the expanded rules bound to the podSpec's ServiceAccount, sorted.
rights() {
  local render="$1" sa kind bns rkind rname scope
  sa="$(yq '.serviceAccountName' "$2")"
  yq -N 'select((.kind == "ClusterRoleBinding" or .kind == "RoleBinding") and
      ([.subjects[] | select(.kind == "ServiceAccount" and .name == "'"${sa}"'" and .namespace == "'"${NS}"'")] | length) > 0) |
      .kind + " " + (.metadata.namespace // "-") + " " + .roleRef.kind + " " + .roleRef.name' "${render}" >"${TMP}/bindings.txt"
  while read -r kind bns rkind rname; do
    scope="*"; [ "${kind}" = "RoleBinding" ] && scope="${bns}"
    if [ "${rkind}" = "Role" ]; then
      sel='.kind == "Role" and .metadata.name == "'"${rname}"'" and .metadata.namespace == "'"${bns}"'"'
    else
      sel='.kind == "ClusterRole" and .metadata.name == "'"${rname}"'"'
    fi
    yq -N "select(${sel}) | .rules[] | .apiGroups[] as \$g | .resources[] as \$r | (.resourceNames // [\"*\"])[] as \$n | .verbs[] as \$v |
      \"${scope}|\" + \$g + \"|\" + \$r + \"|\" + \$n + \"|\" + \$v" "${render}"
  done <"${TMP}/bindings.txt" | LC_ALL=C sort -u
}

# ── Case 1 — the step has its own ServiceAccount ─────────────────────────────
# The shared runner is read from step 03, which runs as the chart's shared
# ServiceAccount. A name read as empty or null means the step is gone or no
# longer names one: the case then FAILS, because a comparison with nothing
# passes whatever step 05 runs as (and so would case 6).
yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-03-harbor-prewarm") | .data.podSpec' "${TMP}/render.yaml" >"${TMP}/runner.yaml"
runner="$(yq '.serviceAccountName' "${TMP}/runner.yaml")"
if [ -z "${runner}" ] || [ "${runner}" = "null" ]; then
  fail "the shared ServiceAccount read from cutover-step-03-harbor-prewarm is empty [${runner}]: nothing to compare step 05 with"
elif [ -n "${SA}" ] && [ "${SA}" != "null" ] && [ "${SA}" != "${runner}" ]; then
  pass "step 05 runs as ${SA}, not as the shared ${runner}"
else
  fail "step 05 runs as [${SA}], the shared ServiceAccount is [${runner}]"
fi
sacount="$(yq -N 'select(.kind == "ServiceAccount" and .metadata.name == "'"${SA}"'" and .metadata.namespace == "'"${NS}"'") | .metadata.name' "${TMP}/render.yaml")"
if [ "${sacount}" = "${SA}" ]; then pass "the chart renders ServiceAccount ${NS}/${SA} once"; else fail "ServiceAccount ${NS}/${SA} rendered as [${sacount}]"; fi

# ── Case 2 — the rights equal the expected set exactly ───────────────────────
rights "${TMP}/render.yaml" "${TMP}/podspec.yaml" >"${TMP}/got.txt"
if diff -u "${TMP}/want.txt" "${TMP}/got.txt" >"${TMP}/diff.txt"; then
  pass "the rights of ${SA} are exactly the $(wc -l <"${TMP}/want.txt") expected rules"
else
  fail "the rights of ${SA} differ from the expected set:"; cat "${TMP}/diff.txt"
fi

# ── Case 3 — vacuity: the expansion saw every binding ────────────────────────
nb="$(wc -l <"${TMP}/bindings.txt")"
if [ "${nb}" -eq 4 ]; then pass "4 bindings name ${SA}"; else fail "${nb} bindings name ${SA}, want 4"; cat "${TMP}/bindings.txt"; fi

# ── Cases 4-6 — a wider render goes RED ──────────────────────────────────────
# mutant <case> <description> <yq expression on the render> [podSpec]
mutant() {
  local ps="${4:-${TMP}/podspec.yaml}"
  yq "$3" "${TMP}/render.yaml" >"${TMP}/mutant.yaml"
  rights "${TMP}/mutant.yaml" "${ps}" >"${TMP}/mutant.txt"
  if cmp -s "${TMP}/want.txt" "${TMP}/mutant.txt"; then
    fail "case $1: $2 still equals the expected set — the check cannot fail"
  else
    pass "case $1: $2 is RED"
  fi
}
mutant 4 "a list verb on the kube-system Secret" \
  '(select(.kind == "Role" and .metadata.namespace == "kube-system" and .metadata.name == "'"${SA}"'-registry-chain") | .rules[0].verbs) += ["list"]'
mutant 5 "the chain Secret's rule without resourceNames" \
  'del(select(.kind == "Role" and .metadata.namespace == "flux-system") | .rules[] | select(.resourceNames[0] == "'"${chain}"'") | .resourceNames)'
mutant 6 "the step on the shared ServiceAccount" '.' "${TMP}/runner.yaml"

# ── Cases 7-9 — the render refuses a wait the deadline would cut short ───────
# refuses <case> <want in the error> <helm --set ...>
refuses() {
  local c="$1" want="$2"; shift 2
  if helm template ssc "${CHART_DIR}" --namespace "${NS}" --set sovereign.fqdn="${FQDN}" "$@" >/dev/null 2>"${TMP}/refuse.err"; then
    fail "case ${c}: the render accepted $*"
  elif grep -qF -- "${want}" "${TMP}/refuse.err"; then
    pass "case ${c}: $* is refused: ${want}"
  else
    fail "case ${c}: $* failed for another reason:"; cat "${TMP}/refuse.err"
  fi
}
refuses 7 "upstreamFlip.waitSeconds (2400) must be above 0 and below stepTimeouts.upstreamFlipSeconds (2400)" \
  --set upstreamFlip.waitSeconds=2400 --set stepTimeouts.upstreamFlipSeconds=2400
refuses 8 "upstreamFlip.waitSeconds (1800) must be above 0 and below stepTimeouts.upstreamFlipSeconds (0)" \
  --set stepTimeouts.upstreamFlipSeconds=null
refuses 9 "upstreamFlip.waitSeconds (0) must be above 0" --set upstreamFlip.waitSeconds=0

# ── Case 10 — a wait below the deadline renders both, unchanged ──────────────
helm template ssc "${CHART_DIR}" --namespace "${NS}" --set sovereign.fqdn="${FQDN}" \
  --set upstreamFlip.waitSeconds=2399 --set stepTimeouts.upstreamFlipSeconds=2400 >"${TMP}/ok.yaml" 2>"${TMP}/ok.err"
yq 'select(.kind == "ConfigMap" and .metadata.name == "cutover-step-05-upstream-flip") | .data.podSpec' "${TMP}/ok.yaml" >"${TMP}/okspec.yaml"
deadline="$(yq '.activeDeadlineSeconds' "${TMP}/okspec.yaml")"
timeout="$(yq '.containers[] | select(.name == "upstream-flip") | .args[] | select(test("^--timeout="))' "${TMP}/okspec.yaml")"
if [ "${deadline}" = "2400" ] && [ "${timeout}" = "--timeout=2399s" ]; then
  pass "case 10: waitSeconds 2399 under a 2400 deadline renders activeDeadlineSeconds 2400 and --timeout=2399s"
else
  fail "case 10: rendered activeDeadlineSeconds [${deadline}] and [${timeout}]"; cat "${TMP}/ok.err"
fi

echo
if [ "${FAILURES}" -eq 0 ]; then
  echo "All upstream-flip rights tests passed."
else
  echo "${FAILURES} upstream-flip rights test(s) FAILED."
  exit 1
fi
