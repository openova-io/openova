#!/usr/bin/env bash
# bp-powerdns — a Service of this release has the Pods of one workload behind
# it and no others.
#
# A Service takes every Ready Pod whose labels its selector matches, and a Pod
# without a readiness probe is Ready as soon as it runs. The Pod of the Job
# powerdns-zone-bootstrap carried the name and instance labels of the name
# server, so it became an address of the Service powerdns although it listens
# on nothing. While the name server still waited for its database it was the
# only address, and queries and API calls went to it.
#
# The selectors are read from the rendered Services, never typed here:
#   E1 the Service powerdns selects the Deployment powerdns and no other Pod
#      template; the Service dnsdist selects the workload dnsdist and no other;
#   E2 the same for every other Service and every PodDisruptionBudget of the
#      render: one Deployment, DaemonSet or StatefulSet, never a Job, a CronJob
#      or a bare Pod (a hook or a chart test);
#   E3 no Pod template carries a label of cnpg.io: the Services of the database
#      are made by its operator and select by those labels;
#   E4 the renders hold every Job of this chart, so E1 to E3 have judged each.
#
# Renders: the values of kit slot 11 with one region, the writer of two regions,
# the secondary of two and the writer before the registry of the regions exists
# (early); and the chart's own defaults, with the public Service of dnsdist
# switched on.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` under the yq of
# the release (v4.44.3).
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
root="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
slot="$root/clusters/_template/bootstrap-kit/11-powerdns.yaml"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
pass() { echo "PASS: $1"; }

# Subcharts: built only when they are missing, as the chart's other tests do. A
# Chart.lock this build writes is removed again.
if [ -z "$(ls -A "$chart_dir/charts" 2>/dev/null)" ]; then
  lock=0
  [ ! -f "$chart_dir/Chart.lock" ] || lock=1
  "$helm" dependency build "$chart_dir" >/dev/null
  [ "$lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
fi

# The values of the slot, its substitutes filled in as Flux does: the ones a
# Sovereign with its own zone sets, then the slot's defaults (one may hold
# another, so twice).
release="$(yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-powerdns") | .spec.releaseName' "$slot")"
yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-powerdns") | .spec.values | ... comments=""' "$slot" \
  | sed -e 's/\${PARENT_DOMAINS_YAML}/[{name: "sov.test", role: "primary"}]/' \
    -e 's/\${SOVEREIGN_FQDN}/t1.sov.test/' \
    -e 's/\${WILDCARD_CERT_ISSUER:=}/letsencrypt-dns01-prod-own-zone/' \
    -e 's/\${POWERDNS_DNSDIST_HOSTPORT:=false}/true/' \
    -e 's/\${SOVEREIGN_LB_IP:=}/192.0.2.10/' \
    -e 's/\${SOVEREIGN_CONSOLE_LB_IP:=}/192.0.2.11/' \
    -e 's/\${[A-Z0-9_]*:[=-]\([^{}]*\)}/\1/g' \
    -e 's/\${[A-Z0-9_]*:[=-]\([^{}]*\)}/\1/g' > "$tmp/kit.yaml"
if grep -F '${' "$tmp/kit.yaml"; then fail "a substitute of slot 11 has no value here"; fi

printf '%s' '[{"cloudRegion":"a"},{"cloudRegion":"b"}]' > "$tmp/two.json"
printf '%s' '{"regions":[{"meshEndpoint":{"ips":["10.1.0.5"]},"edgeAddress":"192.0.2.21"},{"meshEndpoint":{"ips":["10.2.0.5"]},"edgeAddress":"192.0.2.22"}]}' > "$tmp/registry.json"
render() { "$helm" template "$release" "$chart_dir" -n powerdns --api-versions postgresql.cnpg.io/v1 "$@"; }
two() { render -f "$tmp/kit.yaml" --set-file "regions.json=$tmp/two.json" --set-file "regions.registry=$tmp/registry.json" "$@"; }
render -f "$tmp/kit.yaml" > "$tmp/one-region.yaml"
two --set regions.self=a > "$tmp/writer.yaml"
two --set regions.role=secondary --set regions.self=b > "$tmp/secondary.yaml"
render -f "$tmp/kit.yaml" --set-file "regions.json=$tmp/two.json" --set regions.self=a > "$tmp/early.yaml"
render --set 'zones[0].name=t1.sov.test' --set anycast.enabled=true > "$tmp/defaults.yaml"

# pods <render>: a line "Kind/name key=value key=value ... " for each Pod
# template, its labels each between blanks.
pods() {
  yq -N '(select(.kind == "Deployment" or .kind == "DaemonSet" or .kind == "StatefulSet" or .kind == "ReplicaSet" or .kind == "Job")
      | .kind + "/" + .metadata.name + " " + (.spec.template.metadata.labels // {} | to_entries | map(.key + "=" + .value) | join(" ")) + " "),
    (select(.kind == "CronJob")
      | .kind + "/" + .metadata.name + " " + (.spec.jobTemplate.spec.template.metadata.labels // {} | to_entries | map(.key + "=" + .value) | join(" ")) + " "),
    (select(.kind == "Pod")
      | .kind + "/" + .metadata.name + " " + (.metadata.labels // {} | to_entries | map(.key + "=" + .value) | join(" ")) + " ")' "$1"
}
# selectors <render>: a line "Kind/name key=value ..." for each Service and
# each PodDisruptionBudget that selects Pods.
selectors() {
  yq -N '(select(.kind == "Service" and .spec.selector != null)
      | .kind + "/" + .metadata.name + " " + (.spec.selector | to_entries | map(.key + "=" + .value) | join(" "))),
    (select(.kind == "PodDisruptionBudget")
      | .kind + "/" + .metadata.name + " " + (.spec.selector.matchLabels | to_entries | map(.key + "=" + .value) | join(" ")))' "$1"
}
# selected <pods file> <key=value>...: the Pod templates that carry every pair.
selected() {
  local file="$1" line pair all
  shift
  while IFS= read -r line; do
    all=yes
    for pair in "$@"; do
      case "$line" in *" $pair "*) ;; *) all=no ;; esac
    done
    [ "$all" = no ] || printf '%s ' "${line%% *}"
  done < "$file"
}

bad=0
: > "$tmp/seen"
for r in one-region writer secondary early defaults; do
  pods "$tmp/$r.yaml" > "$tmp/pods"
  selectors "$tmp/$r.yaml" > "$tmp/selectors"
  sed 's/ .*//' "$tmp/pods" "$tmp/selectors" >> "$tmp/seen"
  if grep ' [^ =]*cnpg\.io/' "$tmp/pods"; then
    echo "FAIL: E3 $r: the Pod template above carries a label of the database's operator" >&2; bad=1
  fi
  while read -r owner pairs; do
    # shellcheck disable=SC2086 # one word for each pair
    got="$(selected "$tmp/pods" $pairs)"
    case "$owner" in
      Service/powerdns) rule=E1; want='^Deployment/powerdns $' ;;
      Service/dnsdist) rule=E1; want='^(Deployment|DaemonSet)/dnsdist $' ;;
      *) rule=E2; want='^(Deployment|DaemonSet|StatefulSet)/[^ ]+ $' ;;
    esac
    if [[ "$got" =~ $want ]]; then
      echo "  $r: $owner selects ${got% }"
    else
      echo "FAIL: $rule $r: $owner ($pairs) selects '${got% }', want the Pods of its one workload" >&2; bad=1
    fi
  done < "$tmp/selectors"
  grep -qx 'Service/powerdns' <(sed 's/ .*//' "$tmp/selectors") || fail "E1 $r renders no Service powerdns with a selector"
done
grep -qx 'Service/dnsdist' "$tmp/seen" || fail "E1 no render holds the Service dnsdist"
for j in '^Job/powerdns-zone-bootstrap$' '^Job/powerdns-region-names-' '^Job/powerdns-zone-writer-' '^Job/powerdns-zone-replica-'; do
  grep -q "$j" "$tmp/seen" || fail "E4 no render holds a Job $j"
done
[ "$bad" = 0 ] || exit 1
pass "each Service and disruption budget of the release selects the Pods of one workload; no Job, hook or test Pod is among them"
