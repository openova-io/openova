#!/usr/bin/env bash
# bp-catalyst-platform — SOV-699: the kubelet does not restart catalyst-api
# while its engine removes or creates an installation.
#
# The engine (tofu and one provider program per cloud) runs in the API's own
# container and shares its limits. Measured on a parent during the removal of an
# installation on two clouds: of 2 processors and 4Gi the engine used nearly all
# the processor time and most of the memory, the API answered nothing for 49 s,
# and a health check of 1 s and three misses restarted it in the middle of the
# removal.
#
# Judged on what the kubelet would do with each form of the Deployment, the one
# Helm renders and the literal one a parent applies without Helm (a field that is
# absent counts with the kubelet's default):
#   1. Liveness: one answer may take 5 s or more, and the container is restarted
#      only after a silence of at least twice the measured one, but within three
#      minutes, so that a hung process is still caught.
#   2. Readiness: one answer may take 5 s or more.
#   3. The limits are above what the engine used up: at least one processor and
#      1Gi more than 2 processors and 4Gi.
#   4. Both forms carry the same times and limits.
#   5. catalystApi.resources.limits reaches the Deployment.
#
# Usage: bash tests/api-stays-up-while-the-engine-works.sh [CHART_DIR]   (yq v4, helm v3)
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
# The chart depends on platform/secrets-lib (SEC-216): build it into charts/ before the first render.
"$helm" dependency build --skip-refresh "${chart_dir}" >/dev/null
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

SILENCE=49        # seconds without an answer, measured
USED_CPU=2000     # thousandths of a processor the container had then
USED_MEM=4096     # Mi the container had then
failures=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; failures=$((failures + 1)); }
hold() { if [ "$2" "$3" "$4" ]; then pass "$1 ($2 $3 $4)"; else fail "$1: not true: $2 $3 $4"; fi; }

# field <file> <path below the container> <default>
field() {
  local v
  v="$(yq ea "[select(.kind == \"Deployment\" and .metadata.name == \"catalyst-api\")] | .[0].spec.template.spec.containers[] | select(.name == \"catalyst-api\") | $2" "$1")"
  if [ -z "$v" ] || [ "$v" = null ]; then echo "$3"; else echo "$v"; fi
}
millicores() { case "$1" in *m) echo "${1%m}" ;; *) echo $(($1 * 1000)) ;; esac; }
mebibytes() {
  case "$1" in
    *Gi) echo $((${1%Gi} * 1024)) ;;
    *Mi) echo "${1%Mi}" ;;
    *) echo "a memory limit in Gi or Mi is expected, got [$1]" >&2; return 1 ;;
  esac
}
# figures <file>: what clause 4 compares.
figures() {
  local p k
  for p in livenessProbe readinessProbe; do
    for k in httpGet.path periodSeconds timeoutSeconds failureThreshold; do
      echo "$p.$k=$(field "$1" ".$p.$k" default)"
    done
  done
  echo "limits.cpu=$(field "$1" .resources.limits.cpu none)"
  echo "limits.memory=$(field "$1" .resources.limits.memory none)"
}
judge() {  # $1 = the form's name, $2 = the manifest
  local period timeout misses cpu mem
  if [ "$(field "$2" .livenessProbe.httpGet.path none)" != /healthz ]; then
    fail "$1: no liveness check on /healthz was read"; return
  fi
  period="$(field "$2" .livenessProbe.periodSeconds 10)"
  timeout="$(field "$2" .livenessProbe.timeoutSeconds 1)"
  misses="$(field "$2" .livenessProbe.failureThreshold 3)"
  # The first miss may fall at the very start of the silence: the shortest
  # silence that restarts the container lasts misses - 1 periods.
  hold "1 $1: seconds one liveness answer may take" "$timeout" -ge 5
  hold "1 $1: shortest silence in seconds that restarts the container" $((period * (misses - 1))) -ge $((2 * SILENCE))
  hold "1 $1: seconds until a hung process is restarted" $((period * misses + timeout)) -le 180
  hold "2 $1: seconds one readiness answer may take" "$(field "$2" .readinessProbe.timeoutSeconds 1)" -ge 5
  cpu="$(millicores "$(field "$2" .resources.limits.cpu 0)")"
  mem="$(mebibytes "$(field "$2" .resources.limits.memory 0Mi)")"
  hold "3 $1: processor limit in thousandths" "$cpu" -ge $((USED_CPU + 1000))
  hold "3 $1: memory limit in Mi" "$mem" -ge $((USED_MEM + 1024))
}

echo "[api-stays-up-while-the-engine-works] SOV-699"
"$helm" template smoke "${chart_dir}" --show-only templates/api-deployment.yaml >"${tmp}/helm.yaml"
judge "Helm form" "${tmp}/helm.yaml"

# .helmignore keeps the literal form out of a packaged chart.
literal="${chart_dir}/templates/api-deployment-kustomize.yaml"
if [ -f "${literal}" ]; then
  judge "literal form" "${literal}"
  figures "${tmp}/helm.yaml" >"${tmp}/helm.figures"
  figures "${literal}" >"${tmp}/literal.figures"
  if diff "${tmp}/helm.figures" "${tmp}/literal.figures"; then
    pass "4 both forms carry the same times and limits"
  else
    fail "4 the two forms differ (< Helm, > literal)"
  fi
else
  echo "  SKIP  the literal form is not in a packaged chart"
fi

"$helm" template smoke "${chart_dir}" --show-only templates/api-deployment.yaml \
  --set catalystApi.resources.limits.cpu=3500m --set catalystApi.resources.limits.memory=7Gi >"${tmp}/set.yaml"
got="$(field "${tmp}/set.yaml" .resources.limits.cpu none) $(field "${tmp}/set.yaml" .resources.limits.memory none)"
if [ "$got" = "3500m 7Gi" ]; then
  pass "5 catalystApi.resources.limits reaches the Deployment"
else
  fail "5 catalystApi.resources.limits does not reach the Deployment: got [$got]"
fi

if [ "${failures}" -ne 0 ]; then
  echo "[api-stays-up-while-the-engine-works] ${failures} case(s) failed"
  exit 1
fi
echo "[api-stays-up-while-the-engine-works] all cases passed"
