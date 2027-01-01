#!/usr/bin/env bash
# upgrade-guard.sh - what the chart does before it replaces a running registry of
# another Harbor version (templates/upgrade-guard.yaml, INF-638).
#
#   1. An install, `helm template` and an upgrade that keeps the version render
#      no part of it.
#   2. An upgrade from an older version renders one Backup of the registry's own
#      Cluster, and a Job that waits for its status `completed`; in the shared
#      database mode both name the shared Cluster in its namespace.
#   3. Without the Cluster, without an archive, and from a version before 2.14
#      the render fails and says why; upgradeBackup.enabled=false lets it pass.
#      In the second region of the shared mode they name the follower there.
#   4. A completed Backup for this version is used again for 24 hours; an older
#      one, one that failed, one of another version and one of another Cluster are
#      not. Neither is one whose label was taken off, which is how the guide ends a
#      way back; the Backup and the record both carry the label it selects them by.
#      The record of the way back is written last, and once.
#   5. The new image of the session store is run beside the running store, and
#      only when the image changes.
#   6. The Jobs hold what the admission policies of a Sovereign ask of a Pod: no
#      other render shows them, since `helm template` finds nothing to upgrade.
#   7. The hooks end inside the upgrade timeout of the kit's slot 19, and Valkey's
#      dump lies beside the old Redis's, not in its place.
#   8. What the way back depends on (INF-648): the engine repeats a failed upgrade
#      and never rolls it back; the record names the section of the guide; and every
#      object names its namespace, because `helm rollback` runs in the namespace of the
#      HelmRelease, where an object without one would land.
#
# A copy of the chart in which each read of the cluster is a value stands for the
# running installation: helm template has no cluster.
#
# Usage: bash tests/upgrade-guard.sh [CHART_DIR]   (helm 3, yq v4)
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail
chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
[ -d "$chart_dir/charts" ] || helm dependency build "$chart_dir" > /dev/null
slot="$(cd "$(dirname "$0")/../../../.." && pwd)/clusters/_template/bootstrap-kit/19-harbor.yaml"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failed=0
fail() { echo "FAIL: $*" >&2; failed=1; }
expect() { # <what> <want> <got>
  if [ "$2" = "$3" ]; then echo "PASS: $1"; else fail "$1: want '$2', got '$3'"; fi
}

target="$(yq '.harbor.core.image.tag' "$chart_dir/values.yaml")"
store="$(yq '.harbor.redis.internal.image | .repository + ":" + .tag' "$chart_dir/values.yaml")"
old=v2.14.6
old_store=r/goharbor/redis-photon:$old
guard="$tmp/chart/templates/upgrade-guard.yaml"

swap() { # <lookup expression> <value>
  [ "$(grep -c -F -- "$1" "$guard")" = 1 ] || { echo "FAIL: not one line holds: $1" >&2; exit 1; }
  sed -i "s|$1|$2|" "$guard"
}
# The running installation: <core tag> <store image> <namespace/name of its
# Cluster, or none> <archive: yes or no> <Backup: label (- for a Backup without it)
# cluster phase hours since its end, or none> [name of the ConfigMap that is there]
running() {
  local archive='(dict)' backups='(dict)' spec ended labels='(dict)'
  [ "$4" = no ] || archive='(dict "barmanObjectStore" (dict "serverName" "x"))'
  if [ "$5" != none ]; then
    read -r label cluster phase hours <<< "$5"
    ended="$(jq -nr --argjson h "$hours" 'now - $h * 3600 | floor | todate')"
    [ "$label" = - ] || labels="(dict \"catalyst.openova.io/before-harbor\" \"$label\")"
    spec="(dict \"cluster\" (dict \"name\" \"$cluster\"))"
    backups="(dict \"items\" (list (dict \"metadata\" (dict \"name\" \"earlier\" \"labels\" $labels) \"spec\" $spec \"status\" (dict \"phase\" \"$phase\" \"stoppedAt\" \"$ended\"))))"
  fi
  rm -rf "$tmp/chart"; cp -r "$chart_dir" "$tmp/chart"
  swap 'lookup "apps/v1" "Deployment" $ns (printf "%s-core" $full)' \
    "(dict \"spec\" (dict \"template\" (dict \"spec\" (dict \"containers\" (list (dict \"name\" \"core\" \"image\" \"r/goharbor/harbor-core:$1\"))))))"
  swap 'lookup "apps/v1" "StatefulSet" $ns (printf "%s-redis" $full)' \
    "(dict \"spec\" (dict \"template\" (dict \"spec\" (dict \"containers\" (list (dict \"name\" \"redis\" \"image\" \"$2\"))))))"
  swap '$live := lookup "postgresql.cnpg.io/v1" "Cluster" $dbNs $dbName' \
    "\$live := (ternary (dict \"spec\" (dict \"backup\" $archive)) (dict) (eq (printf \"%s/%s\" \$dbNs \$dbName) \"$3\"))"
  swap '(lookup "postgresql.cnpg.io/v1" "Cluster" $dbNs $dbName)' "(eq (printf \"%s/%s\" \$dbNs \$dbName) \"$3\")"
  swap '(lookup "postgresql.cnpg.io/v1" "Cluster" $dbNs $replica)' "(eq (printf \"%s/%s\" \$dbNs \$replica) \"$3\")"
  swap '(lookup "v1" "ConfigMap" $ns $backup)' "(eq \$backup \"${6:-}\")"
  swap 'lookup "postgresql.cnpg.io/v1" "Backup" $dbNs ""' "$backups"
}
render() { # <chart> [flags]: the documents of the guard
  local c="$1"; shift
  # Helm ends 1 when the shown template is empty; a render that fails says why.
  if helm template harbor "$c" -n harbor --is-upgrade --api-versions postgresql.cnpg.io/v1 \
    --show-only templates/upgrade-guard.yaml "$@" > "$tmp/out.yaml" 2> "$tmp/err"; then return 0; fi
  if grep -q 'could not find template templates/upgrade-guard.yaml in chart' "$tmp/err"; then : > "$tmp/out.yaml"; return 0; fi
  return 1
}
kinds() { yq -N '.kind + "/" + .metadata.name' "$tmp/out.yaml" | sed '/^\/*$/d' | sort | paste -sd ' '; }
refused() { # <what> <words of the message> [flags]
  local what="$1" words="$2"; shift 2
  if render "$tmp/chart" "$@"; then fail "$what: the render passes"
  elif grep -qF "$words" "$tmp/err"; then echo "PASS: $what"
  else fail "$what: refused for another reason: $(tail -1 "$tmp/err")"; fi
}
q() { yq -N "$1" "$tmp/out.yaml" | sed '/^null$/d;/^$/d'; }

echo "Case 1: nothing to guard"
render "$chart_dir"; expect "no running registry, nothing rendered" "" "$(kinds)"
running "$target" "$store" none no none
render "$tmp/chart"; expect "the version stays, nothing rendered" "" "$(kinds)"

echo "Case 2: an upgrade asks for a backup and waits until it is completed"
slug="${target//./-}"
backup="harbor-before-$slug-r1"
all="Backup/$backup ConfigMap/$backup Job/harbor-session-store-image Job/harbor-upgrade-backup Role/harbor-upgrade-backup RoleBinding/harbor-upgrade-backup ServiceAccount/harbor-upgrade-backup"
check_backup() { # <namespace> <Cluster>
  expect "the objects" "$all" "$(kinds)"
  expect "the Backup's Cluster" "$1/$2 barmanObjectStore" \
    "$(q 'select(.kind == "Backup") | .metadata.namespace + "/" + .spec.cluster.name + " " + .spec.method')"
  expect "the Job waits for the end of the Backup, well or not" \
    "kubectl wait --namespace=$1 --for=jsonpath={.status.reconciliationTerminatedAt} --timeout=600s backups.postgresql.cnpg.io/$backup" \
    "$(q 'select(.metadata.name == "harbor-upgrade-backup" and .kind == "Job") | .spec.template.spec.initContainers[0].command | join(" ")')"
  expect "then it judges the Backup's own status, at once" \
    "kubectl wait --namespace=$1 --for=jsonpath={.status.phase}=completed --timeout=10s backups.postgresql.cnpg.io/$backup" \
    "$(q 'select(.metadata.name == "harbor-upgrade-backup" and .kind == "Job") | .spec.template.spec.containers[0].command | join(" ")')"
  expect "the record names the Backup, its Cluster and where the time stands" \
    "$backup $1/$2 metadata.creationTimestamp of this ConfigMap" \
    "$(q 'select(.kind == "ConfigMap") | .data | .backup + " " + .namespace + "/" + .cluster + " " + .targetTime')"
  expect "the Job may read this one Backup and nothing else" \
    "$1 [{\"apiGroups\":[\"postgresql.cnpg.io\"],\"resources\":[\"backups\"],\"resourceNames\":[\"$backup\"],\"verbs\":[\"get\",\"list\",\"watch\"]}]" \
    "$(q 'select(.kind == "Role") | .metadata.namespace') $(yq -N -o=json -I=0 'select(.kind == "Role") | .rules' "$tmp/out.yaml")"
}
running "$old" "$old_store" harbor/harbor-pg yes none
render "$tmp/chart" || fail "the upgrade from $old does not render: $(cat "$tmp/err")"
check_backup harbor harbor-pg
expect "every object is a pre-upgrade hook" "pre-upgrade" "$(q '.metadata.annotations."helm.sh/hook"' | sort -u | paste -sd ' ')"
expect "the order: rights and Backup, wait, image of the store, record" \
  "-20 $backup -20 harbor-upgrade-backup -15 harbor-upgrade-backup -10 harbor-session-store-image -5 $backup" \
  "$(q '.metadata.annotations."helm.sh/hook-weight" + " " + .metadata.name' | sort -k1,1n -k2 -u | paste -sd ' ')"
expect "the Backup and the record outlive the hook" "before-hook-creation before-hook-creation" \
  "$(q 'select(.kind == "Backup" or .kind == "ConfigMap") | .metadata.annotations."helm.sh/hook-delete-policy"' | paste -sd ' ')"
expect "a Job that failed is not repeated by itself" "0" "$(q 'select(.metadata.name == "harbor-upgrade-backup" and .kind == "Job") | .spec.backoffLimit')"
shared=(--set postgres.cluster.enabled=false --set postgres.databaseSecretSync.enabled=false)
running "$old" "$old_store" shared-data/shared-pg yes none
render "$tmp/chart" "${shared[@]}" || fail "the shared mode does not render: $(cat "$tmp/err")"
check_backup shared-data shared-pg
running "$old" "$old_store" shared-data/shared-pg-replica yes none
render "$tmp/chart" "${shared[@]}" || fail "the second region does not render: $(cat "$tmp/err")"
check_backup shared-data shared-pg-replica

echo "Case 3: no backup, no upgrade"
running "$old" "$old_store" none no none
refused "no Cluster" "no CloudNativePG Cluster harbor-pg in the namespace harbor"
render "$tmp/chart" --set upgradeBackup.enabled=false || fail "a backup by hand does not let the upgrade pass"
expect "with a backup by hand only the image is prepared" "Job/harbor-session-store-image" "$(kinds)"
running "$old" "$old_store" harbor/harbor-pg no none
refused "a Cluster without an archive" "harbor/harbor-pg has no archive"
refused "and the step that gives it one is named" "install the newest one with Harbor 2.14 first"
running "$old" "$old_store" shared-data/shared-pg-replica no none
refused "a follower without an archive" "shared-data/shared-pg-replica has no archive" "${shared[@]}"
running "$old" "$old_store" none no none
refused "a region without the shared Cluster" "no CloudNativePG Cluster shared-pg or shared-pg-replica in the namespace shared-data" "${shared[@]}"
running "$old" "$old_store" harbor/harbor-pg-replica yes none
refused "the registry's own Cluster has no follower" "no CloudNativePG Cluster harbor-pg in the namespace harbor"
running v2.13.4 "$old_store" harbor/harbor-pg yes none
refused "a version upstream has no step from" "only from 2.14.0 on"
running latest "$old_store" harbor/harbor-pg yes none
render "$tmp/chart" || fail "an image without a version does not render: $(cat "$tmp/err")"
expect "a version that cannot be read counts as another one" "$all" "$(kinds)"

echo "Case 4: a second attempt keeps the backup of the first"
only="ConfigMap/earlier Job/harbor-session-store-image"
for case in "$slug harbor-pg completed 1|$only" "$slug harbor-pg completed 23|$only" "$slug harbor-pg completed 25|$all" "$slug harbor-pg completed 900|$all" \
  "$slug harbor-pg failed 1|$all" "v2-15-0 harbor-pg completed 1|$all" "$slug other-pg completed 1|$all" "- harbor-pg completed 1|$all"; do
  running "$old" "$old_store" harbor/harbor-pg yes "${case%|*}"
  render "$tmp/chart" || fail "does not render: $(cat "$tmp/err")"
  expect "a Backup '${case%|*}' hours ago" "${case#*|}" "$(kinds)"
done
running "$old" "$old_store" harbor/harbor-pg yes "$slug harbor-pg completed 1" earlier
render "$tmp/chart" || fail "does not render: $(cat "$tmp/err")"
expect "the record of the first attempt keeps its time" "Job/harbor-session-store-image" "$(kinds)"

running "$old" "$old_store" harbor/harbor-pg yes none
render "$tmp/chart"
expect "the label that the guide takes off finds the Backup and the record" "Backup/$backup ConfigMap/$backup" \
  "$(q 'select(.metadata.labels | has("catalyst.openova.io/before-harbor")) | .kind + "/" + .metadata.name' | sort | paste -sd ' ')"

echo "Case 5: the image of the session store"
job='select(.metadata.name == "harbor-session-store-image")'
expect "the new image, started once" "$store valkey-server --version" "$(q "$job | .spec.template.spec.containers[0] | .image + \" \" + (.command | join(\" \"))")"
want="$(helm template harbor "$chart_dir" -n harbor --show-only charts/harbor/templates/redis/statefulset.yaml | yq -o=json -I=0 '.spec.selector.matchLabels | to_entries | sort_by(.key)')"
got="$(yq -N -o=json -I=0 "$job | .spec.template.spec.affinity.podAffinity.requiredDuringSchedulingIgnoredDuringExecution[0].labelSelector.matchLabels | to_entries | sort_by(.key)" "$tmp/out.yaml")"
expect "on the node of the running store" "$want" "$got"
render "$tmp/chart" --set harbor.redis.type=external
if [[ "$(kinds)" == *session-store* ]]; then fail "a store of another region gets a Job"; else echo "PASS: no store here, no Job"; fi

echo "Case 6: what the admission policies ask of the Jobs"
running "$old" "$old_store" harbor/harbor-pg yes none
render "$tmp/chart"
proxy="$(yq '.harbor.core.image.repository | split("/") | .[0]' "$chart_dir/values.yaml")"
yq -o=json -I=0 'select(.kind == "Job")' "$tmp/out.yaml" > "$tmp/jobs.json"
expect "both Jobs are judged" "2" "$(jq -s length "$tmp/jobs.json")"
expect "a hook gets no label of Flux: each Job states managed-by flux" "flux flux" "$(jq -r '.metadata.labels["app.kubernetes.io/managed-by"]' "$tmp/jobs.json" | paste -sd ' ')"
expect "no container breaks a rule" "" "$(jq -r --arg proxy "$proxy/" '
  .metadata.name as $job | .spec.template.spec as $pod
  | ($pod.initContainers // []) + $pod.containers | .[]
  | select(((.image | startswith($proxy)) and (.image | test(":[^:/]+$")) and (.image | endswith(":latest") | not)
      and .resources.requests.cpu and .resources.requests.memory and .resources.limits.cpu and .resources.limits.memory
      and .securityContext.allowPrivilegeEscalation == false and .securityContext.readOnlyRootFilesystem
      and .securityContext.capabilities.drop == ["ALL"] and $pod.securityContext.runAsNonRoot
      and $pod.securityContext.seccompProfile.type == "RuntimeDefault") | not)
  | $job + "/" + .name' "$tmp/jobs.json" | paste -sd ' ')"

echo "Case 7: the time, and the way back of the store"
[ "$(yq 'select(.kind == "HelmRelease") | .spec.upgrade.timeout' "$slot")" = 15m ] || fail "slot 19 has another upgrade timeout than 15m: judge the hooks again"
longest="$(q 'select(.kind == "Job") | .spec.activeDeadlineSeconds' | sort -n | tail -1)"
if [ "$longest" -lt 900 ]; then echo "PASS: the longest hook ends after $longest s"; else fail "a hook may run $longest s, the upgrade ends after 900 s"; fi
expect "Valkey keeps its dump in its own directory" "valkey" \
  "$(helm template harbor "$chart_dir" -n harbor --show-only charts/harbor/templates/redis/statefulset.yaml | yq '.spec.template.spec.containers[0].volumeMounts[] | select(.mountPath == "/var/lib/redis") | .subPath')"

echo "Case 8: what the way back depends on"
expect "the engine repeats a failed upgrade and never rolls it back" "RetryOnFailure 10m -1" \
  "$(yq 'select(.kind == "HelmRelease") | .spec.upgrade | .strategy.name + " " + .strategy.retryInterval + " " + (.remediation.retries | tostring)' "$slot")"
running "$old" "$old_store" harbor/harbor-pg yes none
render "$tmp/chart"
expect "the record names the section of the guide" "2.43" \
  "$(q 'select(.kind == "ConfigMap") | .data.steps' | sed -n 's/^.*RUNBOOKS.md \([0-9.]*\) of the platform repository$/\1/p')"
helm template harbor "$tmp/chart" -n harbor --is-upgrade --api-versions postgresql.cnpg.io/v1 \
  --api-versions external-secrets.io/v1 --api-versions gateway.networking.k8s.io/v1 \
  --set objectStorage.enabled=true --set gateway.enabled=true --set gateway.host=registry.example.com > "$tmp/whole.yaml"
expect "the whole chart is judged" "yes" "$([ "$(yq -N '.kind' "$tmp/whole.yaml" | grep -cv '^null$')" -gt 30 ] && echo yes)"
expect "every object names its namespace" "" \
  "$(yq -N 'select(.kind != null and .metadata.namespace == null) | .kind + "/" + .metadata.name' "$tmp/whole.yaml" | paste -sd ' ')"

[ "$failed" -eq 0 ] && echo "PASS: upgrade-guard"
exit "$failed"
