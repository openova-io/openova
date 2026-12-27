#!/usr/bin/env bash
# Render test of the push mirror to the follower regions (CTL-801, decision
# record 0027 R2): templates/mirror-config.yaml, templates/mirror-backfill-job.yaml
# and the GITEA__migrations__ALLOWED_DOMAINS entry of values.yaml. CI runs every
# chart/tests/*.sh as `bash <script> <chart dir>`. It needs helm and yq; yq
# expressions use plain index access only (chart tests run under yq v4.44.3,
# .github/workflows/chart-tests-pr.yaml lines 5-34).
#
# Cases:
#   1. one region: allowedDomains is empty and no backfill CronJob renders
#   1b. one region as the kit delivers it: an empty Flux variable reaches the
#      chart as null, and the render is still that of case 1, without "<nil>"
#   2. the writer of two regions: allowedDomains names the follower's stub
#      Service, and one backfill CronJob renders in the shape below: it is
#      repeated until the followers are in step and never gives up (SOV-613)
#   2b. the script of case 2 against a stub of the two Git servers: a follower
#      that comes late fails one run and the next one fills it; a run with all in
#      step only reads; a follower that stays behind fails the run
#   3. three regions: one host per follower, comma separated
#   4. a follower (platformRepos.follower true): empty, no CronJob
#   5. a region that is not the writer (writerRegionId names another): no CronJob
#   6. the Gitea container reads ALLOWED_DOMAINS from the ConfigMap, optional
#   7. the admin credential (the Secret that ExternalSecret gitea-admin-secret
#      writes, SEC-233) is not reflected into catalyst-system: the
#      controllers and the API read the copy bp-catalyst-platform writes there
#      (products/catalyst/chart/templates/catalyst-gitea-token-secret.yaml, keys admin-username and admin-password)
#   8. the Gitea Deployment restarts when ConfigMap gitea-mirror changes, so a
#      changed follower list reaches ALLOWED_DOMAINS, which Gitea reads at start
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  helm dependency build >/dev/null
fi

render() {
  local out="$1"
  shift
  helm template gitea . --namespace gitea "$@" > "$out"
}
domains() { yq 'select(.kind == "ConfigMap" and .metadata.name == "gitea-mirror") | .data.allowedDomains' "$1"; }
jobs() { yq 'select(.kind == "CronJob" and .metadata.labels["catalyst.openova.io/component"] == "gitea-mirror-backfill") | .metadata.name' "$1" | grep -c . || true; }

echo "[mirror] Case 1: one region"
render "$TMP/one.yaml"
[ "$(domains "$TMP/one.yaml")" = "" ] || fail "one region: allowedDomains is '$(domains "$TMP/one.yaml")', want empty"
[ "$(jobs "$TMP/one.yaml")" = "0" ] || fail "one region: a backfill CronJob renders"

echo "[mirror] Case 1b: one region, with the null values the kit's empty variables become"
cat > "$TMP/null-values.yaml" <<'YAML'
platformRepos:
  regionId:
  writerRegionId:
mirror:
  followers:
YAML
render "$TMP/null.yaml" -f "$TMP/null-values.yaml"
[ "$(domains "$TMP/null.yaml")" = "" ] || fail "one region (null followers): allowedDomains is '$(domains "$TMP/null.yaml")', want empty"
[ "$(jobs "$TMP/null.yaml")" = "0" ] || fail "one region (null followers): a backfill CronJob renders and waits for a follower that does not exist"
if grep -q -F '<nil>' "$TMP/null.yaml"; then fail "one region (null followers): the render holds the text <nil>"; fi

echo "[mirror] Case 2: the writer of two regions"
render "$TMP/two.yaml" --set mirror.followers=hw-b-rtz-prod --set platformRepos.regionId=hw-a-rtz-prod --set platformRepos.writerRegionId=hw-a-rtz-prod
[ "$(domains "$TMP/two.yaml")" = "gitea-hw-b-rtz-prod.gitea.svc.cluster.local" ] || fail "two regions: allowedDomains is '$(domains "$TMP/two.yaml")'"
[ "$(jobs "$TMP/two.yaml")" = "1" ] || fail "two regions: want one backfill CronJob, have $(jobs "$TMP/two.yaml")"
yq 'select(.kind == "CronJob" and .metadata.labels["catalyst.openova.io/component"] == "gitea-mirror-backfill")' "$TMP/two.yaml" > "$TMP/job.yaml"
case "$(yq '.metadata.name' "$TMP/job.yaml")" in gitea-mirror-backfill-*) ;; *) fail "the CronJob is named $(yq '.metadata.name' "$TMP/job.yaml")" ;; esac
[ "$(yq '.metadata.annotations["helm.sh/hook"]' "$TMP/job.yaml")" = "null" ] || fail "the CronJob must not be a Helm hook (slot 10 installs with disableWait)"
[ "$(yq 'select(.kind == "Job" and .metadata.labels["catalyst.openova.io/component"] == "gitea-mirror-backfill") | .metadata.name' "$TMP/two.yaml" | grep -c .)" = "0" ] || fail "a Job that runs once renders: it ends for good when the follower comes late"
[ "$(yq '.spec.schedule' "$TMP/job.yaml")" = "*/10 * * * *" ] || fail "the schedule is $(yq '.spec.schedule' "$TMP/job.yaml")"
[ "$(yq '.spec.concurrencyPolicy' "$TMP/job.yaml")" = "Forbid" ] || fail "two runs may overlap"
[ "$(yq '.spec.suspend' "$TMP/job.yaml")" = "null" ] || fail "the CronJob is suspended"
[ "$(yq '.spec.jobTemplate.metadata.labels["app.kubernetes.io/managed-by"]' "$TMP/job.yaml")" = "flux" ] || fail "the Job of a run lacks the label Kyverno flux-managed reads"
[ "$(yq '.spec.jobTemplate.spec.backoffLimit' "$TMP/job.yaml")" = "0" ] || fail "a run repeats itself: the next run is the retry"
[ "$(yq '.spec.jobTemplate.spec.activeDeadlineSeconds' "$TMP/job.yaml")" = "4200" ] || fail "one run is not bounded by its waiting and an hour"
[ "$(yq '.spec.jobTemplate.spec.template.spec.restartPolicy' "$TMP/job.yaml")" = "Never" ] || fail "restartPolicy is not Never"
[ "$(yq '.spec.jobTemplate.spec.template.metadata.labels["app.kubernetes.io/name"]' "$TMP/job.yaml")" = "gitea-mirror-backfill" ] || fail "the Pod lacks the name the egress to the followers selects"
[ "$(yq '.spec.jobTemplate.spec.template.spec.securityContext.runAsNonRoot' "$TMP/job.yaml")" = "true" ] || fail "the Pod may run as root"
[ "$(yq '.spec.jobTemplate.spec.template.spec.containers[0].securityContext.readOnlyRootFilesystem' "$TMP/job.yaml")" = "true" ] || fail "the root filesystem is writable"
case "$(yq '.spec.jobTemplate.spec.template.spec.containers[0].image' "$TMP/job.yaml")" in */proxy-*) ;; *) fail "the image does not come through a proxy project" ;; esac
[ "$(yq '.spec.jobTemplate.spec.template.spec.containers[0].resources.requests.cpu' "$TMP/job.yaml")" != "null" ] || fail "no cpu request"
[ "$(yq '.spec.jobTemplate.spec.template.spec.containers[0].resources.requests.memory' "$TMP/job.yaml")" != "null" ] || fail "no memory request"
[ "$(yq '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "FOLLOWERS") | .value' "$TMP/job.yaml")" = "hw-b-rtz-prod" ] || fail "FOLLOWERS is not the follower"
[ "$(yq '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "INTERVAL") | .value' "$TMP/job.yaml")" = "8h0m0s" ] || fail "INTERVAL is not 8h0m0s"
[ "$(yq '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "SKIP_REPOS") | .value' "$TMP/job.yaml")" = "openova/openova" ] || fail "SKIP_REPOS is not openova/openova"
[ "$(yq '.spec.jobTemplate.spec.template.spec.volumes[] | select(.name == "gitea-admin") | .secret.secretName' "$TMP/job.yaml")" = "gitea-admin-secret" ] || fail "the CronJob does not mount gitea-admin-secret"
yq '.spec.jobTemplate.spec.template.spec.containers[0].args[0]' "$TMP/job.yaml" > "$TMP/script.sh"
for text in \
  'http://gitea-%s.gitea.svc.cluster.local:3000' \
  'auto_init: false' \
  '/repos/${full}/push_mirrors' \
  '/repos/$1/push_mirrors-sync' \
  'sync_on_commit: true' \
  'remote_username: $u, remote_password: $p' \
  '/repos/${full}/branches/${branch}'; do
  grep -q -F -- "$text" "$TMP/script.sh" || fail "the backfill script lacks: $text"
done
# The order: the repository on the follower before the mirror on the writer.
created=$(grep -n -F 'call "${fu}" POST "/orgs/${owner}/repos"' "$TMP/script.sh" | cut -d: -f1)
mirrored=$(grep -n -F 'call "${GITEA_URL}" POST "/repos/${full}/push_mirrors" /tmp/body' "$TMP/script.sh" | cut -d: -f1)
[ -n "$created" ] && [ -n "$mirrored" ] && [ "$created" -lt "$mirrored" ] || fail "the script must create the follower's repository before the writer's push mirror"
grep -q -E 'while (true|:)' "$TMP/script.sh" && fail "the backfill script holds an endless loop"
grep -q -E 'DELETE|PATCH' "$TMP/script.sh" && fail "the backfill must never change or delete a repository"
sh -n "$TMP/script.sh" || fail "the backfill script is not valid sh"

echo "[mirror] Case 2b: the script against a stub of the two Git servers"
BIN="$TMP/bin"; STATE="$TMP/state"; RUN="$TMP/run"
mkdir -p "$BIN" "$STATE" "$RUN/admin"
printf 'stub' > "$RUN/admin/username"
printf 'stub' > "$RUN/admin/password"
printf '#!/bin/sh\nexit 0\n' > "$BIN/sleep"
# One repository, acme/site. $STATE holds what exists: up (the follower
# answers), org, repo, mirror, copy (the follower holds the writer's head),
# stuck (a push carries nothing). Every call is written to calls.
cat > "$BIN/curl" <<'STUB'
#!/bin/sh
out=/dev/null; method=GET; url=
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift ;;
    -X) method=$2; shift ;;
    http://*) url=$1 ;;
  esac
  shift
done
say() { printf '%s' "$2" > "$out"; printf '%s' "$1"; exit 0; }
have() { if [ -e "$STATE/$1" ]; then say 200 "$2"; else say 404 '{}'; fi; }
echo "$method $url" >> "$STATE/calls"
case "$url" in
  http://gitea-b.*) [ -e "$STATE/up" ] || { printf 000; exit 7; }; side=follower ;;
  *) side=writer ;;
esac
case "$side $method ${url#*/api/v1}" in
  *" GET /user") say 200 '{}' ;;
  "writer GET /repos/search?limit=50&page=1") say 200 '{"data":[{"full_name":"acme/site","private":true,"owner":{"login":"acme"}}]}' ;;
  "writer GET /repos/search"*) say 200 '{"data":[]}' ;;
  "writer GET /orgs/acme") say 200 '{"visibility":"private"}' ;;
  "writer GET /repos/acme/site") say 200 '{"default_branch":"main"}' ;;
  "writer GET /repos/acme/site/branches/main") say 200 '{"commit":{"id":"c1"}}' ;;
  "writer GET /repos/acme/site/push_mirrors")
    if [ -e "$STATE/mirror" ]; then say 200 '[{"remote_address":"http://gitea-b.gitea.svc.cluster.local:3000/acme/site.git"}]'; else say 200 '[]'; fi ;;
  "writer POST /repos/acme/site/push_mirrors") : > "$STATE/mirror"; say 200 '{}' ;;
  "writer POST /repos/acme/site/push_mirrors-sync") [ -e "$STATE/stuck" ] || : > "$STATE/copy"; say 200 '{}' ;;
  "follower GET /orgs/acme") have org '{}' ;;
  "follower POST /orgs") : > "$STATE/org"; say 201 '{}' ;;
  "follower GET /repos/acme/site") have repo '{}' ;;
  "follower POST /orgs/acme/repos") : > "$STATE/repo"; say 201 '{}' ;;
  "follower GET /repos/acme/site/branches/main") have copy '{"commit":{"id":"c1"}}' ;;
  *) say 500 '{}' ;;
esac
STUB
chmod +x "$BIN/curl" "$BIN/sleep"
sed -e "s#/etc/gitea-admin#$RUN/admin#g" -e "s#/tmp/#$RUN/#g" "$TMP/script.sh" > "$TMP/stubbed.sh"
backfill() {
  : > "$STATE/calls"
  PATH="$BIN:$PATH" STATE="$STATE" GITEA_URL=http://gitea-http.gitea.svc.cluster.local:3000 FOLLOWERS=b \
    WAIT_ATTEMPTS=2 INTERVAL=8h0m0s SKIP_REPOS=openova/openova sh "$TMP/stubbed.sh" > "$TMP/run.log" 2>&1
}
writes() { grep -c '^POST ' "$STATE/calls" || true; }
if backfill; then fail "a run whose follower does not answer succeeds: $(cat "$TMP/run.log")"; fi
[ "$(writes)" = "0" ] || fail "a run whose follower does not answer writes: $(cat "$STATE/calls")"
: > "$STATE/up"
backfill || fail "the run after the follower came does not fill it: $(cat "$TMP/run.log")"
[ -e "$STATE/copy" ] || fail "the run after the follower came starts no push"
backfill || fail "a run with everything in step fails: $(cat "$TMP/run.log")"
[ "$(writes)" = "0" ] || fail "a run with everything in step writes: $(grep '^POST ' "$STATE/calls")"
rm "$STATE/copy"
backfill || fail "a run does not push to a follower whose copy is missing behind a mirror in place: $(cat "$TMP/run.log")"
rm "$STATE/copy"
: > "$STATE/stuck"
if backfill; then fail "a run that leaves a follower behind succeeds: $(cat "$TMP/run.log")"; fi
grep -q -F 'NOT DONE: 1 default branches' "$TMP/run.log" || fail "a run that leaves a follower behind does not say so: $(cat "$TMP/run.log")"

echo "[mirror] Case 3: three regions"
render "$TMP/three.yaml" --set 'mirror.followers=b c'
[ "$(domains "$TMP/three.yaml")" = "gitea-b.gitea.svc.cluster.local,gitea-c.gitea.svc.cluster.local" ] || fail "three regions: allowedDomains is '$(domains "$TMP/three.yaml")'"
[ "$(yq 'select(.kind == "CronJob") | .spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "FOLLOWERS") | .value' "$TMP/three.yaml" | grep -c -x 'b c')" = "1" ] || fail "three regions: FOLLOWERS is not 'b c'"

echo "[mirror] Case 4: a follower"
render "$TMP/follower.yaml" --set mirror.followers=hw-b-rtz-prod --set platformRepos.follower=true
[ "$(domains "$TMP/follower.yaml")" = "" ] || fail "a follower: allowedDomains is '$(domains "$TMP/follower.yaml")', want empty"
[ "$(jobs "$TMP/follower.yaml")" = "0" ] || fail "a follower renders a backfill CronJob"

echo "[mirror] Case 5: not the writer"
render "$TMP/other.yaml" --set mirror.followers=hw-b-rtz-prod --set platformRepos.regionId=hw-b-rtz-prod --set platformRepos.writerRegionId=hw-a-rtz-prod
[ "$(jobs "$TMP/other.yaml")" = "0" ] || fail "a region that is not the writer renders a backfill CronJob"

echo "[mirror] Case 6: Gitea reads ALLOWED_DOMAINS from the ConfigMap"
yq 'select(.kind == "Deployment" or .kind == "StatefulSet") | (.spec.template.spec.initContainers[], .spec.template.spec.containers[]) | (.env // [])[] | select(.name == "GITEA__migrations__ALLOWED_DOMAINS") | .valueFrom.configMapKeyRef | .name + "/" + .key + "/" + (.optional | tostring)' "$TMP/two.yaml" | sort -u > "$TMP/ref.txt"
[ "$(cat "$TMP/ref.txt")" = "gitea-mirror/allowedDomains/true" ] || fail "the Gitea pod does not read GITEA__migrations__ALLOWED_DOMAINS from gitea-mirror/allowedDomains (optional): $(cat "$TMP/ref.txt")"

echo "[mirror] Case 7: no reflection of the admin credential into catalyst-system"
render "$TMP/admin.yaml" --show-only templates/generated-secrets.yaml
ns=$(yq 'select(.kind == "ExternalSecret" and .metadata.name == "gitea-admin-secret") | .spec.target.template.metadata.annotations["reflector.v1.k8s.emberstack.com/reflection-auto-namespaces"]' "$TMP/admin.yaml")
[ "$ns" = "catalyst" ] || fail "gitea-admin-secret is auto-reflected into $ns, want catalyst only (catalyst-system reads the copy of bp-catalyst-platform)"

echo "[mirror] Case 8: Gitea restarts when the follower list changes"
cm=$(yq 'select(.kind == "Deployment" and .metadata.name == "gitea") | .metadata.annotations["configmap.reloader.stakater.com/reload"]' "$TMP/two.yaml")
case ",$cm," in *,gitea-mirror,*) ;; *) fail "the Gitea Deployment does not restart on a change of ConfigMap gitea-mirror: '$cm'" ;; esac
sec=$(yq 'select(.kind == "Deployment" and .metadata.name == "gitea") | .metadata.annotations["secret.reloader.stakater.com/reload"]' "$TMP/two.yaml")
[ "$sec" = "gitea-admin-secret" ] || fail "the Gitea Deployment no longer restarts on gitea-admin-secret: '$sec'"

echo "PASS: the push mirror renders for the writer of two or more regions only"
