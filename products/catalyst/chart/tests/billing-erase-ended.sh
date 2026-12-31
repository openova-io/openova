#!/usr/bin/env bash
# bp-catalyst-platform — BSS-639: billing's daily run over the records past
# their keeping time is one CronJob.
#
# Renders the chart with the marketplace on and asserts the values each clause
# names:
#   1. One CronJob org-services/billing-erase-ended: once a day in UTC, no two
#      runs at once, a missed start made up, a small history, a deadline.
#   2. It starts `erase-ended` with the image, service account and database
#      login of the billing Deployment, and has no other variable and no volume.
#   3. Its Pod is no endpoint of the billing Service.
#   4. The container's settings, requests and limits.
#   5. No Service of the render is of type NodePort.
#   6. With the marketplace off the CronJob does not render.
#
# Usage: bash tests/billing-erase-ended.sh [CHART_DIR]   (yq v4, helm v3)
set -uo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
"$helm" dependency build --skip-refresh "${chart_dir}" >/dev/null || { echo "helm dependency build failed"; exit 1; }
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
failures=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; failures=$((failures + 1)); }
check() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got [$2], want [$3]"; fi; }

base=(--namespace catalyst-system --set global.sovereignFQDN=t01.omani.works
  --set ingress.hosts.marketplace.host=marketplace.t01.omani.works)
render() {  # $1 = output file, the rest: helm flags
  local out="$1"; shift
  "$helm" template smoke "${chart_dir}" "${base[@]}" "$@" >"${out}" 2>"${tmp}/err" \
    || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }
}
render "${tmp}/on.yaml" --set ingress.marketplace.enabled=true
render "${tmp}/off.yaml" --set ingress.marketplace.enabled=false

q() { yq ea "$1" "${2:-${tmp}/on.yaml}"; }   # one expression over every document of a render, collected
cj='[select(.kind == "CronJob" and .metadata.name == "billing-erase-ended")]'
pod="${cj}"' | .[0].spec.jobTemplate.spec.template'
svc='[select(.kind == "Deployment" and .metadata.name == "billing" and .metadata.namespace == "org-services")] | .[0].spec.template'

echo "[billing-erase-ended] BSS-639"
check "1 one CronJob in org-services" "$(q "${cj}"' | map(.metadata.namespace) | join(",")')" org-services
check "1 schedule, policy, late start and history" \
  "$(q "${cj}"' | .[0].spec | .schedule + "|" + .timeZone + "|" + .concurrencyPolicy + "|" + (.startingDeadlineSeconds | tostring) + "|" + (.successfulJobsHistoryLimit | tostring) + "|" + (.failedJobsHistoryLimit | tostring)')" \
  "23 2 * * *|Etc/UTC|Forbid|43200|1|3"
check "1 the Job's deadline, retries and restart policy" \
  "$(q "${cj}"' | .[0].spec.jobTemplate.spec | (.activeDeadlineSeconds | tostring) + "|" + (.backoffLimit | tostring) + "|" + .template.spec.restartPolicy')" "1800|2|Never"
check "1 Job and Pod carry managed-by flux" \
  "$(q "${cj}"' | .[0].spec.jobTemplate | .metadata.labels["app.kubernetes.io/managed-by"] + "|" + .spec.template.metadata.labels["app.kubernetes.io/managed-by"]')" "flux|flux"

check "2 one container with the argument erase-ended" \
  "$(q "${pod}"' | .spec.containers | map((.command // [] | join(" ")) + "|" + (.args | join(" "))) | join(";")')" "|erase-ended"
for path in .spec.serviceAccountName .spec.automountServiceAccountToken .spec.imagePullSecrets \
            '.spec.containers[0].image' '.spec.containers[0].imagePullPolicy' '.metadata.labels["policy.cilium.io/enforced"]'; do
  want="$(q "${svc} | ${path} | ... comments=\"\"")"
  if [ -z "${want}" ] || [ "${want}" = null ]; then fail "2 billing has no ${path} to compare with"; continue; fi
  check "2 ${path} is billing's" "$(q "${pod} | ${path} | ... comments=\"\"")" "${want}"
done
db='.spec.containers[0].env | map(select(.name == "PG_USER" or .name == "PG_PASSWORD" or .name == "POSTGRES_HOST" or .name == "POSTGRES_PORT" or .name == "DATABASE_URL"))'
check "2 billing has the five database variables" "$(q "${svc} | ${db} | length")" 5
check "2 the environment is billing's database login and nothing else" \
  "$(q "${pod} | .spec.containers[0].env | ... comments=\"\"")" "$(q "${svc} | ${db} | ... comments=\"\"")"
check "2 no volume" "$(q "${pod}"' | .spec.volumes // [] | length')" 0

selector="$(q '[select(.kind == "Service" and .metadata.name == "billing" and .metadata.namespace == "org-services")] | .[0].spec.selector.app')"
check "3 the billing Service selects app" "${selector}" org-billing
check "3 the run's Pod has another app label" "$(q "${pod}"' | .metadata.labels.app')" org-billing-erase-ended

check "4 container settings" \
  "$(q "${pod}"' | .spec.containers[0].securityContext | (.allowPrivilegeEscalation | tostring) + "|" + (.readOnlyRootFilesystem | tostring) + "|" + (.runAsNonRoot | tostring) + "|" + (.runAsUser | tostring) + "|" + (.capabilities.drop | join(",")) + "|" + .seccompProfile.type')" \
  "false|true|true|65534|ALL|RuntimeDefault"
check "4 requests and limits" \
  "$(q "${pod}"' | .spec.containers[0].resources | .requests.cpu + "|" + .requests.memory + "|" + .limits.cpu + "|" + .limits.memory')" "100m|128Mi|100m|128Mi"

check "5 no Service of type NodePort" "$(q '[select(.kind == "Service" and .spec.type == "NodePort")] | length')" 0

check "6 marketplace off: the CronJob does not render" "$(q "${cj}"' | length' "${tmp}/off.yaml")" 0

if [ "${failures}" -ne 0 ]; then
  echo "[billing-erase-ended] ${failures} case(s) failed"
  exit 1
fi
echo "[billing-erase-ended] all cases passed"
