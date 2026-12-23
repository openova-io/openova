#!/usr/bin/env bash
# daemon-data-on-the-volume.sh: the daemon keeps its data on the persistent
# volume, so a restart of the Pod keeps it (found by AIP-159).
#
# It renders the chart and asserts:
#   1. the workspace container starts the daemon with --state-dir, once, and
#      that folder is the mount of the claim `state`, not a folder of the
#      container's own filesystem;
#   2. no container sets CHEPHERD_STATE_DIR, which the daemon does not read;
#   3. the daemon starts with --cwd, once, on the mount of the claim `repo`, so
#      agents may start others there.
# Needs helm, yq and bash; no cluster.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
fail() { echo "FAIL: $*" >&2; exit 1; }

sts="$("$helm" template agenity "$chart_dir" --namespace acme \
  --set sovereignFqdn=acme.omani.homes \
  --set "httpRoute.hostnames[0]=agenity.acme.omani.homes" \
  --set oidcGate.issuerHost=t99.omani.works \
  --set "oidcGate.allowedGroups[0]=acme" 2>/dev/null | yq 'select(.kind == "StatefulSet")')"
[ -n "$sts" ] || fail "no StatefulSet rendered"
chepherd='.spec.template.spec.containers[] | select(.name == "chepherd")'

echo "[daemon-data] 1. the state folder is the volume"
[ "$(yq "[$chepherd | .args[] | select(. == \"--state-dir\")] | length" <<<"$sts")" = 1 ] || fail "the daemon is not started with one --state-dir"
dir="$(yq "$chepherd | .args | .[(to_entries[] | select(.value == \"--state-dir\") | .key) + 1]" <<<"$sts")"
[ "$(yq "$chepherd | .volumeMounts[] | select(.mountPath == \"$dir\") | .name + \" \" + (.subPath // \"\")" <<<"$sts")" = "state " ] || fail "$dir is not the mount of the claim state"
[ "$(yq '[.spec.volumeClaimTemplates[] | select(.metadata.name == "state")] | length' <<<"$sts")" = 1 ] || fail "state is not a volume claim"

echo "[daemon-data] 2. no setting that nothing reads"
[ "$(yq '[(.spec.template.spec.initContainers[], .spec.template.spec.containers[]) | .env[]? | select(.name == "CHEPHERD_STATE_DIR")] | length' <<<"$sts")" = 0 ] || fail "a container sets CHEPHERD_STATE_DIR"

echo "[daemon-data] 3. the code folder is a volume"
[ "$(yq "[$chepherd | .args[] | select(. == \"--cwd\")] | length" <<<"$sts")" = 1 ] || fail "the daemon is not started with one --cwd"
dir="$(yq "$chepherd | .args | .[(to_entries[] | select(.value == \"--cwd\") | .key) + 1]" <<<"$sts")"
[ "$(yq "$chepherd | .volumeMounts[] | select(.mountPath == \"$dir\") | .name + \" \" + (.subPath // \"\")" <<<"$sts")" = "repo " ] || fail "$dir is not the mount of the claim repo"
[ "$(yq '[.spec.volumeClaimTemplates[] | select(.metadata.name == "repo")] | length' <<<"$sts")" = 1 ] || fail "repo is not a volume claim"

echo "[daemon-data] PASS"
