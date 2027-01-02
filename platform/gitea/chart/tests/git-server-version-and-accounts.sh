#!/usr/bin/env bash
# The Git server's version and who may make an account or an organization on it. CI runs every
# chart/tests/*.sh as `bash <script> <chart dir>`. It needs helm and yq.
#
# Cases:
#   1. every container of the Gitea Deployment that runs Gitea and the bundle
#      CronJob run one image, a rootless Gitea of WANT
#   2. app.ini as the kit delivers it: an account is made by single sign-on
#      only, the sign-on makes it by itself, an organization is made by an
#      administrator only, and links keep the public address
#   3. the call of the upstream init script that writes app.ini reaches
#      `gitea config edit-ini` with the options that command has
set -euo pipefail

# Without the registry host, which is not what this test is about.
WANT="proxy-dockerhub/gitea/gitea:1.27.3-rootless"
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  helm dependency build >/dev/null
fi
# The two server keys are those kit slot 10 sets over the chart's.
helm template gitea . --namespace gitea \
  --set gitea.gitea.config.server.DOMAIN=gitea.example.test \
  --set gitea.gitea.config.server.ROOT_URL=https://gitea.example.test \
  --set gitBundle.objectStore.bucket=bkt \
  --set gitBundle.objectStore.endpoint=https://obs.example.test > "$TMP/all.yaml"
yq 'select(.kind == "Deployment" and .metadata.name == "gitea")' "$TMP/all.yaml" > "$TMP/deploy.yaml"

echo "[git-server] Case 1: one image, $WANT"
yq '(.spec.template.spec.initContainers[], .spec.template.spec.containers[]) | .name + " " + .image' "$TMP/deploy.yaml" > "$TMP/images"
[ "$(grep -c . "$TMP/images")" = 4 ] || fail "want three init containers and the Gitea container, have: $(cat "$TMP/images")"
while read -r name image; do
  [ "${image#*/}" = "$WANT" ] || fail "container $name of the Gitea Deployment runs $image, want $WANT"
done < "$TMP/images"
bundle=$(yq 'select(.kind == "CronJob" and .spec.jobTemplate.spec.template.metadata.labels["catalyst.openova.io/component"] == "git-bundle") | .spec.jobTemplate.spec.template.spec.containers[0].image' "$TMP/all.yaml")
[ "${bundle#*/}" = "$WANT" ] || fail "the bundle CronJob runs '$bundle', want $WANT"

echo "[git-server] Case 2: accounts and links"
# has <section> <line>: the inline configuration holds the line.
has() {
  s="$1" yq 'select(.kind == "Secret" and .metadata.name == "gitea-inline-config") | .stringData[strenv(s)]' "$TMP/all.yaml" > "$TMP/section"
  grep -q -x -F -- "$2" "$TMP/section" || fail "app.ini [$1] lacks $2, it holds: $(tr '\n' ' ' < "$TMP/section")"
}
has service ALLOW_ONLY_EXTERNAL_REGISTRATION=true
has service REQUIRE_SIGNIN_VIEW=true
if grep -q DISABLE_REGISTRATION "$TMP/section"; then fail "app.ini [service] sets DISABLE_REGISTRATION"; fi
has oauth2_client ENABLE_AUTO_REGISTRATION=true
has admin DISABLE_REGULAR_ORG_CREATION=true
has server PUBLIC_URL_DETECTION=legacy
has server ROOT_URL=https://gitea.example.test

echo "[git-server] Case 3: the command that writes app.ini"
yq 'select(.kind == "Secret" and .metadata.name == "gitea") | .stringData["config_environment.sh"]' "$TMP/all.yaml" > "$TMP/config_environment.sh"
call=$(grep -E '^ *environment-to-ini ' "$TMP/config_environment.sh") || fail "the upstream script no longer calls environment-to-ini: templates/app-ini-command.yaml can go"
mkdir "$TMP/bin"
yq 'select(.kind == "ConfigMap" and .metadata.name == "gitea-app-ini-command") | .data["environment-to-ini"]' "$TMP/all.yaml" > "$TMP/bin/environment-to-ini"
printf '#!/bin/sh\necho "$*"\n' > "$TMP/bin/gitea"
chmod 0755 "$TMP/bin/environment-to-ini" "$TMP/bin/gitea"
echo "$call" > "$TMP/call.sh"
got=$(PATH="$TMP/bin:$PATH" GITEA_APP_INI=/data/app.ini sh "$TMP/call.sh") || fail "the call '$call' fails"
[ "$got" = "config edit-ini --apply-env --config /data/app.ini --out /data/app.ini" ] || fail "the call '$call' runs: gitea $got"
mounts=$(yq '.spec.template.spec.initContainers[] | select(.name == "init-app-ini") | .volumeMounts[] | select(.name == "app-ini-command") | .mountPath + " " + .subPath' "$TMP/deploy.yaml")
[ "$mounts" = "/usr/local/bin/environment-to-ini environment-to-ini" ] || fail "init-app-ini mounts the command at '$mounts'"
v='.spec.template.spec.volumes[] | select(.name == "app-ini-command") | .configMap'
[ "$(yq "$v | .name" "$TMP/deploy.yaml")" = "gitea-app-ini-command" ] || fail "the volume app-ini-command is not its ConfigMap"
mode=$(yq "$v | .defaultMode" "$TMP/deploy.yaml")
case "$mode" in 365|0555|0o555) ;; *) fail "the command is mounted with mode $mode, want 0555" ;; esac

echo "PASS: the Git server runs $WANT and accounts are made by single sign-on only, organizations by the platform"
