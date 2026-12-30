#!/usr/bin/env bash
# bp-powerdns — an account that an ordinary workload runs as is no Helm hook.
#
# Helm deletes a hook object and makes it again on every upgrade (delete policy
# before-hook-creation, which is also what Helm does when a hook names none).
# A token belongs to the one account object it was issued for. A pod of an
# ordinary workload lives across the upgrade, so with a hooked account it keeps
# a token of an account that is gone, and whoever it presents it to refuses it.
#
#   H1 no ServiceAccount of any render is a hook while a workload that is no
#      hook runs as it, and neither is a RoleBinding or ClusterRoleBinding of
#      such an account, nor the Role or ClusterRole that binding names;
#   H2 with two regions the ordinary Job of each side (powerdns-zone-writer,
#      powerdns-zone-replica) is there and runs as powerdns-zone-bootstrap;
#   H3 every hook Job finds its account: an ordinary object of the release, when
#      the Job runs only after those are applied (post-install, post-upgrade,
#      post-rollback), or a hook of a lower weight;
#   H4 the check itself sees each of the five kinds as a hook, and passes the
#      same objects when they are ordinary ones; and it sees a hook Job that
#      runs before its account is there;
#   H5 the pod of the ordinary Job of each side says that its account is an
#      object of the release (annotation zone-account). The Job's name is the
#      hash of its spec, so this is what makes the upgrade from a release with
#      the hooked account replace a Job whose pod holds the token of an account
#      that is gone.
#
# Renders: the values of kit slot 11 with one region, the writer of two regions,
# the secondary of two and the writer before the registry of the regions exists;
# and the chart's own defaults.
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

# The values of the slot, its substitutes filled in as Flux does (see
# service-endpoints-render.sh).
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

# What both checks read of a render: its objects as one JSON list.
cat > "$tmp/lib.jq" <<'JQ'
def hook: .metadata.annotations["helm.sh/hook"] // "";
def weight: (.metadata.annotations["helm.sh/hook-weight"] // "0") | tonumber;
def id: .kind + "/" + .metadata.name;
def ns: .metadata.namespace // "powerdns";
def account: .kind == "ServiceAccount";
def binding: .kind == "RoleBinding" or .kind == "ClusterRoleBinding";
# Every account a workload runs as, wherever its pod template lies.
def runs_as: ns as $n | [.. | objects | .serviceAccountName? // empty | strings | $n + "/" + .] | unique;
JQ
objects() { yq -o=json -I=0 'select(. != null)' "$1" | jq -s '.' > "$tmp/objects.json"; }

# hooked <render>: a line "Kind/name: Kind/name" for each hooked account, binding
# or role of an ordinary workload, and that workload.
hooked() {
  objects "$1"
  cat "$tmp/lib.jq" - > "$tmp/hooked.jq" <<'JQ'
. as $all
| $all[] | select(hook == "") | . as $w | runs_as[] as $a
| $all[]
| select(account or binding or .kind == "Role" or .kind == "ClusterRole")
| select(hook != "")
| . as $o
| def binds($account): ns as $n | binding
    and any(.subjects[]?; .kind == "ServiceAccount" and ((.namespace // $n) + "/" + .name) == $account);
  select(
    (account and (ns + "/" + .metadata.name) == $a)
    or binds($a)
    or any($all[]; binds($a) and .roleRef.kind == $o.kind and .roleRef.name == $o.metadata.name
        and ($o.kind == "ClusterRole" or ns == ($o | ns))))
| ($o | id) + ": " + ($w | id)
JQ
  jq -r -f "$tmp/hooked.jq" "$tmp/objects.json" | sort -u
}

# H4 first: a check that sees nothing proves nothing. The probe is one ordinary
# Deployment whose account, roles and bindings are hooks, beside a Job that is a
# hook with a hooked account of its own, which is allowed.
probe() { # <the field that stands for HOOK: annotations (a hook) or labels (none)>
  sed "s/HOOK/$1/" > "$tmp/probe.yaml" <<'YAML'
kind: Deployment
metadata: {name: web}
spec: {template: {spec: {serviceAccountName: used}}}
---
kind: Job
metadata: {name: once, annotations: {"helm.sh/hook": post-install}}
spec: {template: {spec: {serviceAccountName: own}}}
---
kind: ServiceAccount
metadata: {name: own, annotations: {"helm.sh/hook": post-install}}
---
kind: ServiceAccount
metadata: {name: used, HOOK: {"helm.sh/hook": post-install}}
---
kind: Role
metadata: {name: reads, HOOK: {"helm.sh/hook": post-install}}
---
kind: RoleBinding
metadata: {name: reads, HOOK: {"helm.sh/hook": post-install}}
subjects: [{kind: ServiceAccount, name: used}]
roleRef: {kind: Role, name: reads}
---
kind: ClusterRole
metadata: {name: sees, HOOK: {"helm.sh/hook": post-install}}
---
kind: ClusterRoleBinding
metadata: {name: sees, HOOK: {"helm.sh/hook": post-install}}
subjects: [{kind: ServiceAccount, name: used, namespace: powerdns}]
roleRef: {kind: ClusterRole, name: sees}
YAML
  hooked "$tmp/probe.yaml"
}
printf '%s: Deployment/web\n' ClusterRole/sees ClusterRoleBinding/sees Role/reads RoleBinding/reads ServiceAccount/used \
  | sort > "$tmp/faults"
found="$(probe annotations)"
[ "$(sort <<<"$found")" = "$(cat "$tmp/faults")" ] || fail "H4: the check does not see the five faults of the probe, and only them: $found"
found="$(probe labels)"
[ -z "$found" ] || fail "H4: the check names an object of the probe that is no hook: $found"
pass "H4: the check sees a hooked account, role and binding of an ordinary workload"

# late: a line for each hook Job of objects.json that runs before its account is
# there.
cat "$tmp/lib.jq" - > "$tmp/late.jq" <<'JQ'
def after_release: hook | split(",") | all(test("^ *post-(install|upgrade|rollback) *$"));
. as $all
| $all[] | select(.kind == "Job" and hook != "" and (hook | test("^test") | not)) | . as $j | runs_as[] as $a
| select(any($all[]; account and (ns + "/" + .metadata.name) == $a
    and ((hook == "" and ($j | after_release)) or (hook != "" and hook == ($j | hook) and weight < ($j | weight)))) | not)
| ($j | id) + ": " + $a
JQ
late() { jq -r -f "$tmp/late.jq" "$tmp/objects.json"; }

when() { # <the hooks of a Job whose account is an ordinary object>
  sed "s/HOOKS/$1/" > "$tmp/probe.yaml" <<'YAML'
kind: Job
metadata: {name: once, annotations: {"helm.sh/hook": "HOOKS"}}
spec: {template: {spec: {serviceAccountName: used}}}
---
kind: ServiceAccount
metadata: {name: used}
YAML
  objects "$tmp/probe.yaml"
  late
}
for hooks in pre-install pre-install,pre-upgrade post-install,pre-upgrade post-delete; do
  [ "$(when "$hooks")" = "Job/once: powerdns/used" ] || fail "H4: the check does not see that a $hooks Job has no ordinary account yet"
done
for hooks in post-install post-install,post-upgrade; do
  found="$(when "$hooks")"
  [ -z "$found" ] || fail "H4: the check refuses a $hooks Job with an ordinary account: $found"
done
pass "H4: the check sees a hook Job that runs before its account is there"

runs() { # <render> <prefix of the Job's name>
  objects "$tmp/$1.yaml"
  cat "$tmp/lib.jq" - > "$tmp/runs.jq" <<'JQ'
[.[] | select(.kind == "Job" and hook == "" and (.metadata.name | startswith($p))) | runs_as[]] == ["powerdns/powerdns-zone-bootstrap"]
JQ
  [ "$(jq --arg p "$2" -f "$tmp/runs.jq" "$tmp/objects.json")" = true ] \
    || fail "H2: the render $1 has no ordinary Job $2 that runs as powerdns-zone-bootstrap"
  [ "$(jq -r --arg p "$2" '.[] | select(.kind == "Job" and (.metadata.name | startswith($p)))
      | .spec.template.metadata.annotations["catalyst.openova.io/zone-account"] // "none"' "$tmp/objects.json")" = release ] \
    || fail "H5: the pod of the Job $2 of the render $1 does not say zone-account: release, so the upgrade keeps a Job whose pod holds the token of an account that is gone"
}
runs writer powerdns-zone-writer
runs early powerdns-zone-writer
runs secondary powerdns-zone-replica
pass "H2: the ordinary Job of each side runs as powerdns-zone-bootstrap"
pass "H5: the Job of each side is a new one to a release that had the account as a hook"

bad=0
for r in one-region writer secondary early defaults; do
  hooked "$tmp/$r.yaml" > "$tmp/found"
  while IFS=: read -r object workload; do
    [ -n "$object" ] || continue
    echo "FAIL: H1: $r: $object is a hook, so an upgrade deletes it under$workload, which is none" >&2
    bad=1
  done < "$tmp/found"
  yq -N 'select(.kind == "Job") | .metadata.name' "$tmp/$r.yaml" > "$tmp/names"
  grep -Fxq powerdns-zone-bootstrap "$tmp/names" || fail "H3: the render $r has no Job powerdns-zone-bootstrap"
  late > "$tmp/found"
  while IFS= read -r line; do
    echo "FAIL: H3: $r: the account of the hook $line is not there when it runs" >&2
    bad=1
  done < "$tmp/found"
done
[ "$bad" = 0 ] || exit 1
pass "H1: no account, role or binding of an ordinary workload is a hook"
pass "H3: every hook Job finds its account"
