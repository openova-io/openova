#!/usr/bin/env bash
# Render test of the push mirror to the follower regions (CTL-801, decision
# record 0027 R2): templates/mirror-config.yaml, templates/mirror-backfill-job.yaml
# and the two GITEA__migrations__ entries of values.yaml. CI runs every
# chart/tests/*.sh as `bash <script> <chart dir>`. It needs helm and yq; yq
# expressions use plain index access only (chart tests run under yq v4.44.3,
# .github/workflows/chart-tests-pr.yaml lines 5-34).
#
# Cases:
#   1. one region: allowedDomains is empty and no backfill CronJob renders
#   1b. one region as the kit delivers it: an empty Flux variable reaches the
#      chart as null, and the render is still that of case 1, without "<nil>"
#   2. the writer of two regions: allowedDomains names the follower's stub
#      Service, and one backfill renders: it is repeated until the followers
#      are in step and never gives up (SOV-613)
#   2b. what the rendered object does, against a stub of the two Git servers: a
#      follower that comes late fails one run and a later one fills it; a run
#      with all in step only reads; a follower that stays behind fails the run
#   2c. no push over a commit that only the follower holds: a follower ahead of
#      the writer, and a writer installed anew against a follower with history,
#      keep their commits and fail the run; the other repositories are filled
#   2d. an archived repository (423) is left out and one that fails does not stop
#      the run: the repositories after them are filled
#   2e. the shape of the CronJob and the text of its script
#   3. three regions: one host per follower, comma separated
#   4. a follower (platformRepos.follower true): empty, no CronJob
#   5. a region that is not the writer (writerRegionId names another): no CronJob
#   6. the Gitea container reads ALLOWED_DOMAINS and ALLOW_LOCALNETWORKS from the
#      ConfigMap, optional; the second is "true" only where there is a follower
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
yq 'select((.kind == "CronJob" or .kind == "Job") and .metadata.labels["catalyst.openova.io/component"] == "gitea-mirror-backfill")' "$TMP/two.yaml" > "$TMP/job.yaml"
kind="$(yq '.kind' "$TMP/job.yaml")"
case "$kind" in
  CronJob) yq '.spec.jobTemplate.spec.template.spec.containers[0].args[0]' "$TMP/job.yaml" > "$TMP/script.sh" ;;
  Job) yq '.spec.template.spec.containers[0].args[0]' "$TMP/job.yaml" > "$TMP/script.sh" ;;
  *) fail "two regions: want one backfill, have '$kind'" ;;
esac

echo "[mirror] Case 2b: a follower that comes late, against a stub of the two Git servers"
BIN="$TMP/bin"; STATE="$TMP/state"; RUN="$TMP/run"
mkdir -p "$BIN" "$RUN/admin"
printf 'stub' > "$RUN/admin/username"
printf 'stub' > "$RUN/admin/password"
printf '#!/bin/sh\nexit 0\n' > "$BIN/sleep"
# The repositories of the organisation acme. $STATE holds: up (the follower
# answers), org (it has the organisation), names (the writer's repositories in
# the order of its search), writer/<name> and follower/<name> (the commits of main,
# the head last; an empty file is a repository without a commit), mirror/<name>,
# archived/<name>, broken/<name> (its mirrors answer 500), stuck (a push carries
# nothing). A push is forced: the follower's commits become the writer's. Every
# call is written to calls.
cat > "$BIN/curl" <<'STUB'
#!/bin/sh
out=/dev/null; method=GET; url=; data=
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift ;;
    -X) method=$2; shift ;;
    --data) data=${2#@}; shift ;;
    http://*) url=$1 ;;
  esac
  shift
done
say() { printf '%s' "$2" > "$out"; printf '%s' "$1"; exit 0; }
echo "$method $url" >> "$STATE/calls"
case "$url" in
  http://gitea-b.*) [ -e "$STATE/up" ] || { printf 000; exit 7; }; side=follower ;;
  *) side=writer ;;
esac
path=${url#*/api/v1}
case "$side $method $path" in
  *" GET /user") say 200 '{}' ;;
  "writer GET /repos/search?limit=50&page=1")
    all=
    for n in $(cat "$STATE/names"); do
      a=false; [ ! -e "$STATE/archived/$n" ] || a=true
      all="$all${all:+,}{\"full_name\":\"acme/$n\",\"private\":true,\"archived\":$a,\"default_branch\":\"main\",\"owner\":{\"login\":\"acme\"}}"
    done
    say 200 "{\"data\":[$all]}" ;;
  "writer GET /repos/search"*) say 200 '{"data":[]}' ;;
  "writer GET /orgs/acme") say 200 '{"visibility":"private"}' ;;
  "follower GET /orgs/acme") if [ -e "$STATE/org" ]; then say 200 '{}'; else say 404 '{}'; fi ;;
  "follower POST /orgs") : > "$STATE/org"; say 201 '{}' ;;
  "follower POST /orgs/acme/repos") : > "$STATE/follower/$(jq -r .name "$data")"; say 201 '{}' ;;
  *" /repos/acme/"*) ;;
  *) say 500 '{}' ;;
esac
n=${path#/repos/acme/}; rest=${n#"${n%%/*}"}; n=${n%%/*}
[ -e "$STATE/$side/$n" ] || say 404 '{}'
case "$side $method $rest" in
  *" GET ") say 200 '{"default_branch":"main"}' ;;
  *" GET /branches/main")
    [ -s "$STATE/$side/$n" ] || say 404 '{}'
    say 200 "{\"commit\":{\"id\":\"$(tail -n 1 "$STATE/$side/$n")\"}}" ;;
  "writer GET /git/commits/"*)
    c=${rest#/git/commits/}
    if grep -q -x "${c%%\?*}" "$STATE/writer/$n"; then say 200 '{}'; else say 404 '{}'; fi ;;
  "writer "*" /push_mirrors"*) [ ! -e "$STATE/broken/$n" ] || say 500 '{}' ;;
esac
case "$side $method $rest" in
  "writer GET /push_mirrors")
    if [ -e "$STATE/mirror/$n" ]; then say 200 "[{\"remote_address\":\"http://gitea-b.gitea.svc.cluster.local:3000/acme/$n.git\"}]"; else say 200 '[]'; fi ;;
  "writer POST /push_mirrors"*)
    [ ! -e "$STATE/archived/$n" ] || say 423 '{}'
    if [ "$rest" = /push_mirrors ]; then : > "$STATE/mirror/$n"; say 201 '{}'; fi
    [ -e "$STATE/stuck" ] || [ ! -e "$STATE/mirror/$n" ] || cp "$STATE/writer/$n" "$STATE/follower/$n"
    say 200 '{}' ;;
  *) say 500 '{}' ;;
esac
STUB
chmod +x "$BIN/curl" "$BIN/sleep"
# /tmp/ first: $RUN itself may lie under /tmp, and must not be rewritten again
sed -e "s#/tmp/#$RUN/#g" -e "s#/etc/gitea-admin#$RUN/admin#g" "$TMP/script.sh" > "$TMP/stubbed.sh"
# servers <name>...: two new servers, the follower without a copy; every
# repository of the writer has the commits c1 and c2
servers() {
  rm -rf "$STATE"
  mkdir -p "$STATE/writer" "$STATE/follower" "$STATE/mirror" "$STATE/archived" "$STATE/broken"
  echo "$@" > "$STATE/names"
  for n in "$@"; do printf 'c1\nc2\n' > "$STATE/writer/$n"; done
}
backfill() {
  : > "$STATE/calls"
  PATH="$BIN:$PATH" STATE="$STATE" GITEA_URL=http://gitea-http.gitea.svc.cluster.local:3000 FOLLOWERS=b \
    WAIT_ATTEMPTS=2 INTERVAL=8h0m0s SKIP_REPOS=openova/openova sh "$TMP/stubbed.sh" > "$TMP/run.log" 2>&1
}
# later: what happens after a run has ended. Kubernetes starts a CronJob again;
# a Job that has ended stays ended.
later() {
  if [ "$kind" = Job ]; then echo "nothing runs any more: the Job has ended" > "$TMP/run.log"; return 1; fi
  backfill
}
writes() { grep -c '^POST ' "$STATE/calls" || true; }
in_step() { cmp -s "$STATE/writer/$1" "$STATE/follower/$1"; }
servers site
if backfill; then fail "a run whose follower does not answer succeeds: $(cat "$TMP/run.log")"; fi
[ "$(writes)" = "0" ] || fail "a run whose follower does not answer writes: $(cat "$STATE/calls")"
: > "$STATE/up"
later || fail "a follower that comes after the first run has ended is never filled: $(cat "$TMP/run.log")"
in_step site || fail "the run after the follower came starts no push"
later || fail "a run with everything in step fails: $(cat "$TMP/run.log")"
[ "$(writes)" = "0" ] || fail "a run with everything in step writes: $(grep '^POST ' "$STATE/calls")"
echo c1 > "$STATE/follower/site"
later || fail "a run does not push to a follower that is behind a mirror in place: $(cat "$TMP/run.log")"
in_step site || fail "a follower that is behind is not pushed to"
: > "$STATE/follower/site"
: > "$STATE/stuck"
if later; then fail "a run that leaves a follower behind succeeds: $(cat "$TMP/run.log")"; fi
grep -q -F 'NOT DONE: 1 default branches' "$TMP/run.log" || fail "a run that leaves a follower behind does not say so: $(cat "$TMP/run.log")"

echo "[mirror] Case 2c: no push over a commit that only the follower holds"
# kept <case>: after a run, site keeps the commit own of the follower, the run
# failed and named both, and the repository after it is filled
kept() {
  if backfill; then fail "$1: the run succeeds: $(cat "$TMP/run.log")"; fi
  grep -q -x own "$STATE/follower/site" || fail "$1: the commit that only the follower holds is gone: $(cat "$TMP/run.log")"
  if grep -q '^POST .*/acme/site/push_mirrors' "$STATE/calls"; then fail "$1: a mirror or a push is started: $(grep '^POST ' "$STATE/calls")"; fi
  grep -q 'acme/site.*commit own' "$TMP/run.log" || fail "$1: the repository and the commit are not named: $(cat "$TMP/run.log")"
  in_step next || fail "$1: the repository after it is not filled: $(cat "$TMP/run.log")"
}
servers site next
: > "$STATE/up"; : > "$STATE/org"; : > "$STATE/mirror/site"
printf 'c1\nc2\nown\n' > "$STATE/follower/site"
kept "a follower ahead"
servers site next
: > "$STATE/up"; : > "$STATE/org"
echo readme > "$STATE/writer/site"
printf 'c1\nc2\nown\n' > "$STATE/follower/site"
kept "a writer installed anew"

echo "[mirror] Case 2d: an archived repository and a failing one do not stop the run"
servers old site
: > "$STATE/up"; : > "$STATE/archived/old"
backfill || fail "an archived repository fails the run: $(cat "$TMP/run.log")"
in_step site || fail "the repository after an archived one is not filled: $(cat "$TMP/run.log")"
[ ! -e "$STATE/follower/old" ] || fail "an archived repository is not left out"
servers bad site
: > "$STATE/up"; : > "$STATE/broken/bad"
if backfill; then fail "a run with a failing repository succeeds: $(cat "$TMP/run.log")"; fi
in_step site || fail "the repository after a failing one is not filled: $(cat "$TMP/run.log")"
grep -q 'FAILED: acme/bad' "$TMP/run.log" || fail "the failing repository is not named: $(cat "$TMP/run.log")"

echo "[mirror] Case 2e: the CronJob"
[ "$(jobs "$TMP/two.yaml")" = "1" ] || fail "two regions: want one backfill CronJob, have $(jobs "$TMP/two.yaml")"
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
for text in \
  'http://gitea-%s.gitea.svc.cluster.local:3000' \
  'auto_init: false' \
  '/repos/${full}/push_mirrors' \
  '/repos/${full}/push_mirrors-sync' \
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
yq 'select(.kind == "Deployment" or .kind == "StatefulSet") | (.spec.template.spec.initContainers[], .spec.template.spec.containers[]) | (.env // [])[] | select(.name == "GITEA__migrations__ALLOW_LOCALNETWORKS") | .valueFrom.configMapKeyRef | .name + "/" + .key + "/" + (.optional | tostring)' "$TMP/two.yaml" | sort -u > "$TMP/ref.txt"
[ "$(cat "$TMP/ref.txt")" = "gitea-mirror/allowLocalNetworks/true" ] || fail "the Gitea pod does not read GITEA__migrations__ALLOW_LOCALNETWORKS from gitea-mirror/allowLocalNetworks (optional): $(cat "$TMP/ref.txt")"
for want in one=false null=false two=true three=true follower=false; do
  got=$(yq 'select(.kind == "ConfigMap" and .metadata.name == "gitea-mirror") | .data.allowLocalNetworks' "$TMP/${want%=*}.yaml")
  [ "$got" = "${want#*=}" ] || fail "render ${want%=*}: allowLocalNetworks is '$got', want ${want#*=}"
done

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
