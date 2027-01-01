#!/usr/bin/env bash
# bp-catalyst-platform — the creators of repositories reach every follower
# region's Git server (CTL-801, decision record 0027 R2).
#
# Each region's Git server has its own database. The controllers and
# catalyst-api create every repository on each follower region's Git server,
# then the push mirror on the writer's (core/controllers/pkg/gitea/followers.go).
# They read the follower regions from SOVEREIGN_REPLICA_REGION (the ConfigMap
# sovereign-fqdn) and log in there with the admin credential
# (keys admin-username and admin-password of catalyst-gitea-token, which this chart
# fills in catalyst-system with a Helm lookup of gitea/gitea-admin-secret; one value in every region, a
# token of this region's database is refused there), and the policy
# baseline-default-deny lets them reach the Gitea Pods of every cluster.
#
# Cases:
#   1. the application, environment and organization controllers read
#      SOVEREIGN_REPLICA_REGION from sovereign-fqdn/replicaRegion (optional),
#      and they and catalyst-api read GITEA_ADMIN_USERNAME and
#      GITEA_ADMIN_PASSWORD from catalyst-gitea-token, keys admin-username and admin-password (optional)
#   2. baseline-default-deny has an egress rule to the Gitea Pods whose
#      selector names the cluster key with operator Exists, on TCP 3000 only
#   3. each of the four Deployments restarts when catalyst-gitea-token changes
#      (its secret reload annotation names it), and the organization-
#      controller reads the interval of the follower reconcile from the
#      chart: 10m by default, the value of
#      controllers.organization.giteaFollowerReconcileInterval when set
#   4. templates/catalyst-gitea-token-secret.yaml copies the keys username and
#      password of gitea/gitea-admin-secret into catalyst-gitea-token (admin-username, admin-password) of the
#      release namespace with a Helm lookup, kept on uninstall, and renders
#      nothing where the lookup finds no source (here: a render without a
#      cluster). The render with a source is shown by conformance-local: a
#      named follower without the copy stops catalyst-api.
#
# On main this fails at case 1. yq expressions use plain index access only
# (chart tests run under yq v4.44.3, .github/workflows/chart-tests-pr.yaml
# lines 5-34).

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

echo "[gitea-followers] Case 1: the creators read the follower regions and the admin credential"
for t in controllers/application-controller-deployment controllers/environment-controller-deployment controllers/organization-controller-deployment api-deployment; do
  helm template smoke "$chart_dir" --show-only "templates/$t.yaml" > "$tmp/d.yaml"
  env='select(.kind == "Deployment") | .spec.template.spec.containers[0].env[]'
  admin() { yq "$env | select(.name == \"$1\") | .valueFrom.secretKeyRef | .name + \"/\" + .key + \"/\" + (.optional | tostring)" "$tmp/d.yaml"; }
  [ "$(admin GITEA_ADMIN_USERNAME)" = "catalyst-gitea-token/admin-username/true" ] || fail "$t: GITEA_ADMIN_USERNAME is not catalyst-gitea-token/admin-username (optional): '$(admin GITEA_ADMIN_USERNAME)'"
  [ "$(admin GITEA_ADMIN_PASSWORD)" = "catalyst-gitea-token/admin-password/true" ] || fail "$t: GITEA_ADMIN_PASSWORD is not catalyst-gitea-token/admin-password (optional): '$(admin GITEA_ADMIN_PASSWORD)'"
  replica=$(yq "$env | select(.name == \"SOVEREIGN_REPLICA_REGION\") | .valueFrom.configMapKeyRef | .name + \"/\" + .key + \"/\" + (.optional | tostring)" "$tmp/d.yaml")
  [ "$replica" = "sovereign-fqdn/replicaRegion/true" ] || fail "$t: SOVEREIGN_REPLICA_REGION is not sovereign-fqdn/replicaRegion (optional): '$replica'"
done

echo "[gitea-followers] Case 2: baseline-default-deny reaches the Gitea Pods of every region"
helm template smoke "$chart_dir" --show-only templates/network-policies/baseline-catalyst-system.yaml > "$tmp/cnp.yaml"
rule='.spec.egress[] | select(.toEndpoints[0].matchLabels["k8s:io.kubernetes.pod.namespace"] == "gitea" and .toEndpoints[0].matchLabels["k8s:app.kubernetes.io/name"] == "gitea")'
[ "$(yq "[$rule] | length" "$tmp/cnp.yaml")" = "1" ] || fail "baseline-default-deny has $(yq "[$rule] | length" "$tmp/cnp.yaml") egress rules to the Gitea Pods, want 1"
[ "$(yq "$rule | .toEndpoints[0].matchExpressions[0].key" "$tmp/cnp.yaml")" = "io.cilium.k8s.policy.cluster" ] || fail "the rule to the Gitea Pods does not name the cluster key, so it admits this region's Gitea only"
[ "$(yq "$rule | .toEndpoints[0].matchExpressions[0].operator" "$tmp/cnp.yaml")" = "Exists" ] || fail "the cluster key of the rule to the Gitea Pods is not matched with Exists"
[ "$(yq "$rule | .toPorts[0].ports | length" "$tmp/cnp.yaml")" = "1" ] || fail "the rule to the Gitea Pods opens more than one port"
[ "$(yq "$rule | .toPorts[0].ports[0].port" "$tmp/cnp.yaml")" = "3000" ] || fail "the rule to the Gitea Pods does not open port 3000"
[ "$(yq "$rule | .toPorts[0].ports[0].protocol" "$tmp/cnp.yaml")" = "TCP" ] || fail "the rule to the Gitea Pods does not open TCP"

echo "[gitea-followers] Case 3: the creators restart on the admin credential; the reconcile interval comes from the chart"
for t in controllers/application-controller-deployment controllers/environment-controller-deployment controllers/organization-controller-deployment api-deployment; do
  helm template smoke "$chart_dir" --show-only "templates/$t.yaml" > "$tmp/d.yaml"
  watched=$(yq 'select(.kind == "Deployment") | .metadata.annotations["secret.reloader.stakater.com/reload"]' "$tmp/d.yaml")
  case ",$watched," in *,catalyst-gitea-token,*) ;; *) fail "$t: the secret reload annotation does not name catalyst-gitea-token: '$watched'" ;; esac
done
interval() {
  helm template smoke "$chart_dir" --show-only templates/controllers/organization-controller-deployment.yaml "$@" > "$tmp/o.yaml"
  yq 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "GITEA_FOLLOWER_RECONCILE_INTERVAL") | .value' "$tmp/o.yaml"
}
[ "$(interval)" = "10m" ] || fail "the organization-controller's follower reconcile interval is '$(interval)', want 10m by default"
[ "$(interval --set controllers.organization.giteaFollowerReconcileInterval=3m)" = "3m" ] || fail "the follower reconcile interval does not follow controllers.organization.giteaFollowerReconcileInterval"
source_id() {
  helm template smoke "$chart_dir" --show-only templates/controllers/organization-controller-deployment.yaml "$@" > "$tmp/o.yaml"
  yq 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "CATALYST_GITEA_SIGNIN_SOURCE_ID") | .value' "$tmp/o.yaml"
}
[ "$(source_id)" = "1" ] || fail "the sign-in source of the Git server is '$(source_id)', want 1 by default"
[ "$(source_id --set controllers.organization.giteaSignInSourceId=4)" = "4" ] || fail "the sign-in source does not follow controllers.organization.giteaSignInSourceId"

echo "[gitea-followers] Case 4: the chart copies the admin credential into catalyst-gitea-token"
copy="$chart_dir/templates/catalyst-gitea-token-secret.yaml"
[ ! -e "$chart_dir/templates/gitea-admin-credential.yaml" ] || fail "templates/gitea-admin-credential.yaml is back: a new Secret manifest (secret guard G3)"
need() { [ "$(grep -c -x -F -e "$1" "$copy")" = "1" ] || fail "templates/catalyst-gitea-token-secret.yaml lacks the line: $1"; }
need '{{- if and (index $giteaPlain.data "username") (index $giteaPlain.data "password") }}'
need '  admin-username: {{ index $giteaPlain.data "username" | quote }}'
need '  admin-password: {{ index $giteaPlain.data "password" | quote }}'
need '    helm.sh/resource-policy: keep'
helm template smoke "$chart_dir" > "$tmp/all.yaml"
[ "$(yq 'select(.kind == "Secret" and .metadata.name == "catalyst-gitea-token") | .metadata.name' "$tmp/all.yaml" | grep -c . || true)" = "0" ] || fail "catalyst-gitea-token renders without a source Secret"

echo "PASS: the controllers and catalyst-api reach every follower region's Git server with the admin credential"
