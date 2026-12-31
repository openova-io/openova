#!/usr/bin/env bash
# Render test of templates/registry-retention-cronjob.yaml (SOV-623). CI runs
# every chart/tests/*.sh as `bash <script> <chart dir>`. The command itself is
# tested in core/cmd/sovereign-ops/internal/registryretention.
#   1 the default renders nothing of it, and no reader of the admin password
#   2 switched on: one CronJob, the declared state as its JSON, its password copy
#   3 a pull-through project is refused, however it is named
#   4 an incomplete declaration is refused
#   5 switched off again: one Job before the upgrade removes what the feature
#     wrote; the registry-wide collection is switched on and off by itself
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  helm dependency build >/dev/null
fi
render() { helm template harbor . --namespace harbor "$@"; }

# 1
render > "$TMP/off.yaml"
if grep -q 'registry-retention' "$TMP/off.yaml"; then
  fail "case 1: the default render names registry-retention"
fi
[ "$(yq '.registryRetention.enabled' values.yaml)" = "false" ] || fail "case 1: registryRetention.enabled is not false"
echo "ok 1: off by default"

# 2
cat > "$TMP/on.yaml" <<'EOF'
registryRetention:
  enabled: true
  projects: [openova-io, node-artifacts]
  releaseBills: [openova-io/release/catalyst-bom]
harbor:
  registry:
    upload_purging:
      enabled: true
      age: 24h
      interval: 24h
      dryrun: false
EOF
render -f "$TMP/on.yaml" > "$TMP/all.yaml"
JOB='select(.kind == "CronJob" and .metadata.name == "harbor-registry-retention")'
yq "$JOB" "$TMP/all.yaml" > "$TMP/job.yaml"
[ "$(yq '.spec.concurrencyPolicy' "$TMP/job.yaml")" = "Forbid" ] || fail "case 2: no CronJob, or two of its runs may overlap"
POD='.spec.jobTemplate.spec.template.spec'
[ "$(yq "$POD.containers[0].args[0]" "$TMP/job.yaml")" = "registry-retention" ] || fail "case 2: the wrong command"
[ "$(yq "$POD.automountServiceAccountToken" "$TMP/job.yaml")" = "false" ] || fail "case 2: the Pod mounts a token of the cluster"
yq "$POD.containers[0].env[] | select(.name == \"REGISTRY_RETENTION\") | .value" "$TMP/job.yaml" > "$TMP/state.json"
want() {
  local got
  got="$(yq -p json -o json -I 0 "$1" "$TMP/state.json")"
  [ "$got" = "$2" ] || fail "case 2: the declared state has $1 = $got, want $2"
}
want .projects '["openova-io","node-artifacts"]'
want .releaseBills '["openova-io/release/catalyst-bom"]'
want .releasesNamedByKeepTags false
want .keepTags '["stable","latest","sha256-*"]'
want .excludeRepositories '["release/**","release-candidates/**","provider-packs/**"]'
want .pulledWithinDays 90
want .pushedWithinDays 30
want .newestPerRepository 20
want .retentionCron '"0 0 1 * * *"'
want .collection '{"cron":"0 0 3 * * *","enabled":false,"workers":1}'
want '.proxyProjects | length > 0' true
yq 'select(.kind == "ConfigMap") | .data[]' "$TMP/all.yaml" > "$TMP/config.txt"
grep -A 4 'uploadpurging:' "$TMP/config.txt" > "$TMP/purging.txt" || fail "case 2: the registry's configuration has no uploadpurging block"
grep -q 'age: 24h' "$TMP/purging.txt" || fail "case 2: the registry's configuration does not purge uploads older than 24h"
[ "$(yq 'select(.kind == "SecretProviderClass" and .metadata.name == "harbor-registry-retention-admin") | .kind' "$TMP/all.yaml")" = "SecretProviderClass" ] \
  || fail "case 2: no class mounts the admin password"
echo "ok 2: switched on"

refused() { # <case> <words of the refusal> <values...>
  local name="$1" words="$2"
  shift 2
  if render -f "$TMP/on.yaml" "$@" > /dev/null 2> "$TMP/err"; then
    fail "$name: the render passes"
  fi
  grep -qF -- "$words" "$TMP/err" || fail "$name: refused for another reason: $(tail -n 2 "$TMP/err")"
}

# 3
first_proxy="$(yq -p json '.proxyProjects[0]' "$TMP/state.json")"
xpkg="$(yq '.registryProjects.xpkgPath' values.yaml)"
refused "case 3 (declared)" "a pull-through project" --set "registryRetention.projects={openova-io,$first_proxy}"
refused "case 3 (declared by JSON)" "a pull-through project" --set-json 'registryProjects.proxyProjectsJSON={"a.example":"mirror/a"}' --set 'registryRetention.projects={mirror}'
refused "case 3 (package cache)" "a pull-through project" --set "registryRetention.projects={${xpkg%%/*}}"
refused "case 3 (by name)" "a pull-through project" --set 'registryRetention.projects={proxy-new}'
refused "case 3 (a bill)" "a pull-through project" --set 'registryRetention.releaseBills={proxy-new/release/bom}'
echo "ok 3: a pull-through project is refused"

# 4
refused "case 4 (no project)" "needs registryRetention.projects" --set-json 'registryRetention.projects=[]'
refused "case 4 (no bill)" "needs either releaseBills" --set-json 'registryRetention.releaseBills=[]'
refused "case 4 (both)" "needs either releaseBills" --set registryRetention.releasesNamedByKeepTags=true
refused "case 4 (uploads kept a week)" "upload_purging" --set harbor.registry.upload_purging.age=168h
refused "case 4 (uploads never purged)" "upload_purging" --set harbor.registry.upload_purging.enabled=false
refused "case 4 (a dry run)" "upload_purging" --set harbor.registry.upload_purging.dryrun=true
refused "case 4 (keep tags that name no release)" "name no release" --set-json 'registryRetention.releaseBills=[]' --set registryRetention.releasesNamedByKeepTags=true
render -f "$TMP/on.yaml" --set-json 'registryRetention.releaseBills=[]' --set registryRetention.releasesNamedByKeepTags=true \
  --set 'registryRetention.keepTags={stable,latest,v*}' > /dev/null || fail "case 4: keep tags that name the releases are refused"
echo "ok 4: an incomplete declaration is refused"
# 5. `helm template` has no cluster, so a copy of the chart reads the CronJob that
# case 2 rendered in place of the one that `lookup` finds.
cp -r "$CHART_DIR" "$TMP/chart"
LOOKUP='lookup "batch/v1" "CronJob" .Release.Namespace $sa'
grep -qF "$LOOKUP" "$TMP/chart/templates/registry-retention-cronjob.yaml" || fail "case 5: the template does not look the CronJob up"
sed -i 's|lookup "batch/v1" "CronJob" .Release.Namespace $sa|.Files.Get "live.json" \| fromJson|' "$TMP/chart/templates/registry-retention-cronjob.yaml"
upgrade() { helm template harbor "$TMP/chart" --namespace harbor --is-upgrade "$@" > "$TMP/upgrade.yaml"; }
OFF='select(.kind == "Job" and .metadata.name == "harbor-registry-retention-off")'
off() { yq "$OFF | $1" "$TMP/upgrade.yaml"; }
live() { # <values...>: the CronJob now in the cluster
  render -f "$TMP/on.yaml" "$@" | yq -o json "$JOB" > "$TMP/chart/live.json"
  LIVE_STATE="$(yq -p json "$POD.containers[0].env[] | select(.name == \"REGISTRY_RETENTION\") | .value" "$TMP/chart/live.json")"
}
live
upgrade
[ "$(off '.metadata.annotations."helm.sh/hook"')" = "pre-upgrade" ] || fail "case 5: switching off runs nothing before the upgrade"
[ "$(off '.spec.template.spec.containers[0].args | join(" ")')" = "registry-retention withdraw" ] || fail "case 5: the Job does not withdraw"
[ "$(off '.spec.template.spec.containers[0].env[] | select(.name == "REGISTRY_RETENTION") | .value')" = "$LIVE_STATE" ] || fail "case 5: the Job does not get the state of the CronJob"
[ "$(off '.spec.template.spec.serviceAccountName')" = "harbor-registry-retention" ] || fail "case 5: the Job has another account"
[ "$(off '.spec.template.spec.volumes[0].csi.volumeAttributes.secretProviderClass')" = "harbor-registry-retention-admin" ] || fail "case 5: the Job reads another password copy"
[ -z "$(yq "$JOB" "$TMP/upgrade.yaml")" ] || fail "case 5: the CronJob stays"
upgrade -f "$TMP/on.yaml"
[ -z "$(off .kind)" ] || fail "case 5: an upgrade that leaves it on removes the rules"
live --set registryRetention.collection.enabled=true
upgrade -f "$TMP/on.yaml"
[ "$(off '.spec.template.spec.containers[0].args | join(" ")')" = "registry-retention withdraw-collection" ] || fail "case 5: the collection's schedule stays"
upgrade -f "$TMP/on.yaml" --set registryRetention.collection.enabled=true
[ -z "$(off .kind)" ] || fail "case 5: an upgrade that leaves the collection on removes its schedule"
echo "ok 5: switching off removes what the feature wrote"
echo "PASS: registry-retention"
