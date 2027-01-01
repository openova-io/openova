#!/usr/bin/env bash
# org-git-client-peers.sh — the organization-controller can find the Git clients
# products declare and keep their secrets in the OpenBao of every region (SVC-638),
# and only where controllers.organization.gitClients.enabled is true. The way to
# the OpenBao of every region is always open to it: it keeps the registrar of
# each Organization's realm there (ADR-0069).
#
#   0. The default render has the reconciler off (CATALYST_GIT_CLIENTS_ENABLED,
#      which cmd/main.go reads) and no configmaps rule in the ClusterRole. Cases
#      1 to 3 switch it on.
#   1. Its ClusterRole lets it list and watch ConfigMaps, and nothing more: the
#      declarations lie in Organization namespaces that come at run time.
#   2. Its Pod mounts the ConfigMap openbao-listener-peer-ca (the listener CA of
#      every region, reflected into catalyst-system by bp-openbao) at the folder
#      iacbootstrap.PeerCAFile names, optional, so a Pod without it starts.
#   3. The policy baseline-default-deny lets this workload alone reach the
#      OpenBao Pods of every cluster, on 8200 and 8202 over TCP and nothing else,
#      by default and with the realms of Organizations off as well.
#
# helm and yq (plain index access) only.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
repo_root="$(cd "$chart_dir/../../.." && pwd)"
bash "$repo_root/scripts/helm-dep.sh" build "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }
render() { local t="$1"; shift; helm template smoke "$chart_dir" --namespace catalyst-system --show-only "templates/$t" "$@"; }
on=(--set controllers.organization.gitClients.enabled=true)
configmaps='[.rules[] | select(.resources[0] == "configmaps")]'
rule='.specs[] | select(.endpointSelector.matchLabels["app.kubernetes.io/name"] == "organization-controller")'
switch='.spec.template.spec.containers[0].env[] | select(.name == "CATALYST_GIT_CLIENTS_ENABLED") | .value'

render controllers/organization-controller-clusterrole.yaml > "$tmp/role-off.yaml"
render controllers/organization-controller-deployment.yaml | yq 'select(.kind == "Deployment")' > "$tmp/deploy-off.yaml"
render network-policies/baseline-catalyst-system.yaml > "$tmp/cnp-default.yaml"
render network-policies/baseline-catalyst-system.yaml --set controllers.organization.perOrgRealmEnabled=false > "$tmp/cnp-off.yaml"
render controllers/organization-controller-clusterrole.yaml "${on[@]}" > "$tmp/role.yaml"
render controllers/organization-controller-deployment.yaml "${on[@]}" | yq 'select(.kind == "Deployment")' > "$tmp/deploy.yaml"
render network-policies/baseline-catalyst-system.yaml "${on[@]}" > "$tmp/cnp.yaml"

echo "[org-git-client-peers] Case 0: off by default, and no right; on with the value"
[ "$(yq -r "$switch" "$tmp/deploy-off.yaml")" = "false" ] || fail "the default render does not switch the reconciler off"
[ "$(yq -r "$switch" "$tmp/deploy.yaml")" = "true" ] || fail "the value does not switch the reconciler on"
grep -qF 'if envBoolDefaultFalse("CATALYST_GIT_CLIENTS_ENABLED") {' "$repo_root/core/controllers/organization/cmd/main.go" || fail "cmd/main.go does not start the reconciler behind CATALYST_GIT_CLIENTS_ENABLED"
[ "$(yq '.rules | length > 5' "$tmp/role-off.yaml")" = "true" ] || fail "the default ClusterRole has no rules: the case would compare nothing"
got="$(yq -o=json -I=0 "$configmaps" "$tmp/role-off.yaml")"
[ "$got" = "[]" ] || fail "the default ClusterRole grants configmaps: $got"

echo "[org-git-client-peers] Case 1: ConfigMaps are listed and watched, never written"
got="$(yq -o=json -I=0 "$configmaps" "$tmp/role.yaml")"
[ "$got" = '[{"apiGroups":[""],"resources":["configmaps"],"verbs":["list","watch"]}]' ] || fail "the ClusterRole's configmaps rules are $got"

echo "[org-git-client-peers] Case 2: the CA of the peers' listeners is mounted where the controller reads it"
want="$(sed -n 's/^\tPeerCAFile = "\(.*\)\/ca\.crt"$/\1/p' "$repo_root/core/controllers/organization/internal/iacbootstrap/git_client_store.go")"
[ -n "$want" ] || fail "git_client_store.go names no PeerCAFile: the case would compare nothing"
got="$(yq -r '.spec.template.spec.containers[0].volumeMounts[] | select(.name == "openbao-listener-peer-ca") | .mountPath' "$tmp/deploy.yaml")"
[ "$got" = "$want" ] || fail "openbao-listener-peer-ca is mounted at '$got', the controller reads $want"
got="$(yq -o=json -I=0 '.spec.template.spec.volumes[] | select(.name == "openbao-listener-peer-ca") | .configMap' "$tmp/deploy.yaml")"
[ "$got" = '{"name":"openbao-listener-peer-ca","optional":true}' ] || fail "the volume openbao-listener-peer-ca is $got"

echo "[org-git-client-peers] Case 3: only this workload reaches every region's OpenBao, on its two ports"
[ "$(yq "[$rule] | length" "$tmp/cnp.yaml")" = "1" ] || fail "the policy has not exactly one entry for the organization-controller"
[ "$(yq -r '.spec.template.metadata.labels["app.kubernetes.io/name"]' "$tmp/deploy.yaml")" = "organization-controller" ] || fail "the entry selects no Pod of the Deployment"
got="$(yq -o=json -I=0 "$rule | .egress" "$tmp/cnp.yaml")"
for f in cnp-default cnp-off; do
  [ "$(yq -o=json -I=0 "$rule | .egress" "$tmp/$f.yaml")" = "$got" ] || fail "$f: the entry differs from the one with the Git clients on"
done
[ "$got" = '[{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"openbao","k8s:app.kubernetes.io/name":"openbao"},"matchExpressions":[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]}],"toPorts":[{"ports":[{"port":"8200","protocol":"TCP"},{"port":"8202","protocol":"TCP"}]}]}]' ] || fail "the egress of the entry is $got"

echo "org-git-client-peers: PASS"
