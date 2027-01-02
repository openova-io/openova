#!/usr/bin/env bash
# render.sh — what bp-machine-operations renders.
#
#   bash render.sh [CHART_DIR]   check the chart (default: the chart above this folder)
#   bash render.sh --self-test   prove that each rule below can fail
#
# The chart is rendered ten times, into release namespace machine-ops: at its
# defaults; with enabled=true and no image; with enabled=true, an image, a
# runner image and an evidence endpoint and region ("switched on"); switched
# on with sources.nodes.enabled=false; switched on with
# defaults.nodeScan.enabled=false; switched on with
# defaults.vmScan.enabled=false; switched on with each of runner.image,
# evidence.endpoint and evidence.region set empty, one at a time; and switched
# on with vulnerabilityDb.repository set.
#
# Rules:
#   R1  At the defaults the chart renders nothing.
#   R2  Switched on without an image, the render fails and names .Values.image.
#   R3  Switched on, the render holds exactly the objects of EXPECTED below,
#       each once. The renders leave out the test hooks (--skip-tests); the
#       function test is judged by tests/function-test-render.sh.
#   R4  The Deployment machine-controller-inventory: one replica, strategy
#       Recreate, service account machine-controller-inventory, one container
#       with the given image, the command
#       /usr/local/bin/machine-controller --controllers=inventory, liveness on
#       /healthz and readiness on /readyz, both on container port 8081.
#   R5  No rule of a ClusterRole or Role names the resource secrets, the
#       resource * or the verb *: the controller has no verb on Secrets.
#   R6  The ClusterRole and the Role grant exactly the rules of CLUSTER_RULES
#       and ROLE_RULES below.
#   R7  Each binding binds its role to the service account
#       machine-controller-inventory of the release namespace.
#   R8  At the defaults the MachineSources catalyst-infra/nodes and
#       catalyst-infra/declared are rendered, with the specs {type: nodes} and
#       {type: declared}; with sources.nodes.enabled=false and
#       sources.declared.enabled=false no MachineSource is rendered.
#   R9  The Deployment machine-controller-operations: one replica, strategy
#       Recreate, service account machine-controller-operations, one container
#       with the given image and exactly the command OPS_COMMAND below, and the
#       CSI volume evidence-store (driver secrets-store.csi.k8s.io, class
#       evidence-store, read-only) mounted read-only at
#       /var/run/secrets/evidence-store; with openbao.address set (the
#       default), also the projected token openbao-token (audience openbao,
#       600 s, path token) mounted read-only at /var/run/secrets/openova-token,
#       which erases the credential of an enrol run (INF-460), and the
#       ConfigMap openbao-listener-ca mounted read-only at
#       /etc/openbao-listener-ca (SEC-330); no other volume and no other mount. The command passes the NATS server of the
#       stream CATALYST_ORG last, whose migration phases hold a machine under
#       migration from every Job (INF-495).
#   R10 The operations ClusterRole and Role grant exactly the rules of
#       OPS_CLUSTER_RULES and OPS_ROLE_RULES below: the Job and Pod verbs are
#       in the Role of the release namespace only.
#   R11 Each operations binding binds its role to the service account
#       machine-controller-operations of the release namespace.
#   R12 The service account mr-node of the runner Jobs mounts no token, and no
#       binding names it.
#   R13 Switched on with runner.image, evidence.endpoint or evidence.region
#       empty, the render fails and names that value.
#   R14 The ScanPolicy and the HardeningBaseline catalyst-infra/nodes have the
#       specs SCAN_POLICY and BASELINE below, and with
#       defaults.nodeScan.enabled=false neither is rendered.
#   R15 Switched on with vulnerabilityDb.repository set and events.natsURL
#       empty, the command of the operations controller is OPS_COMMAND without
#       its last flag --nats-url, with that repository passed last as
#       --vulnerability-db-repository; switched on without it, the flag is
#       absent (R9). Without --nats-url no machine is held for a migration
#       (INF-495).
#   R16 Every file of crds/ parses as YAML. helm template leaves crds/ out, so
#       a description holding an unquoted ': ' passed R1 to R15 and still made
#       the chart impossible to install.
#   R17 Switched on, judged with yq before R1 to R15: the Role
#       catalyst-infra/machine-controller-inventory-access grants exactly
#       create on configmaps and get and update on the ConfigMap
#       machine-access and get on the ConfigMap etcd-snapshot-key, and its
#       RoleBinding binds it to the service account
#       machine-controller-inventory of the release namespace only; each
#       Deployment passes the OpenBao address of the defaults once, and its
#       container names the listener CA in CATALYST_OPENBAO_CA_FILE and mounts
#       the optional ConfigMap openbao-listener-ca read-only at
#       /etc/openbao-listener-ca, the CA it trusts the store with; the rules
#       of the operations roles that name serviceaccounts,
#       ciliumnetworkpolicies or machinesources grant exactly create and get
#       on serviceaccounts and create, get, patch and delete on
#       ciliumnetworkpolicies (Role) and get on machinesources (ClusterRole).
#       R17 then takes these objects, flags and rules out of the renders, and
#       R3 to R15 judge the rest.
#   R18 Switched on, judged with yq before R1 to R15: the ScanPolicy and the
#       HardeningBaseline catalyst-infra/virtual-machines have exactly the
#       fields of r18 below: the policy selects the class virtual-machine,
#       runs inventory, hardening and vulnerability on the baseline
#       virtual-machines daily with two hours of jitter, and fires on
#       machine-created; the baseline holds Ubuntu 22.04 and 24.04, RHEL 9 and
#       AlmaLinux 9. With defaults.vmScan.enabled=false neither is rendered and
#       the two objects catalyst-infra/nodes stay; with
#       defaults.nodeScan.enabled=false both stay. R18 then takes the two
#       objects out of the renders, and R3 to R15 judge the rest.
#   R19 Switched on, judged with jq before R1 to R15: the Service
#       machine-controller-inventory is rendered once, a ClusterIP with the one
#       port 8082 and no node port, which reaches the pods of the Deployment of
#       the same name, and of no other, at a container port 8082. R19 then takes
#       the Service out of the render, and R3 to R15 judge the rest.
#   R20 Switched on, judged with jq before R1 to R15: the controller join-tokens
#       (ADR-0079) is one Deployment with an account of its own, whose Roles
#       grant exactly the rules listed there (in kube-system: create and delete
#       Secrets, and read none) and bind no other account, and the admission
#       policy machine-join-token-scope refuses for that account. R20 then takes
#       these objects out of the renders, and R3 to R15 judge the rest.
#
# Tools: bash, helm, yq, jq, python3 with PyYAML. Exit 0 = pass, 1 = a rule failed.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
mode=check
chart="$here/.."
case "${1:-}" in
  --self-test) mode=self-test ;;
  "") ;;
  *) chart="$1" ;;
esac
chart="$(cd "$chart" && pwd)"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# R16
crds=0
for f in "$chart"/crds/*.yaml; do
  if ! yq eval-all '.' "$f" > /dev/null 2> "$tmp/crd.err"; then
    echo "FAIL R16: crds/${f##*/} is not valid YAML: $(head -1 "$tmp/crd.err")"
    exit 1
  fi
  crds=$((crds + 1))
done
[ "$crds" -gt 0 ] || { echo "FAIL R16: no file in crds/"; exit 1; }
echo "R16: the $crds files of crds/ parse"

ns=machine-ops
image=registry.example/catalyst-api:test
helm template mo "$chart" --namespace "$ns" > "$tmp/default.yaml"
noimage_rc=0
helm template mo "$chart" --namespace "$ns" --set enabled=true \
  > /dev/null 2> "$tmp/noimage.err" || noimage_rc=$?
runner=registry.example/machine-runner:test
# worker-render.sh judges the flag --hosted-rewrites; it is off here, so OPS_COMMAND holds the rest.
on=(--skip-tests --set workers.hostedRewrites=null --set enabled=true --set image="$image" --set runner.image="$runner"
    --set evidence.endpoint=https://objects.example --set evidence.region=example-1)
helm template mo "$chart" --namespace "$ns" "${on[@]}" > "$tmp/on.yaml"
helm template mo "$chart" --namespace "$ns" "${on[@]}" \
  --set sources.nodes.enabled=false --set sources.declared.enabled=false > "$tmp/nosource.yaml"
for v in runner.image evidence.endpoint evidence.region; do
  rc=0
  helm template mo "$chart" --namespace "$ns" "${on[@]}" --set "$v=" \
    > /dev/null 2> "$tmp/no-$v.err" || rc=$?
  echo "$rc" > "$tmp/no-$v.rc"
done
helm template mo "$chart" --namespace "$ns" "${on[@]}" \
  --set defaults.nodeScan.enabled=false > "$tmp/nodefaults.yaml"
helm template mo "$chart" --namespace "$ns" "${on[@]}" \
  --set defaults.vmScan.enabled=false > "$tmp/novm.yaml"
helm template mo "$chart" --namespace "$ns" "${on[@]}" \
  --set vulnerabilityDb.repository=registry.example/trivy-db:2 --set events.natsURL= > "$tmp/db.yaml"

# R20
join=machine-controller-join-tokens
# What the controller join-tokens (ADR-0079) is made of; printed as one line per
# fact, so that one more right or one more object is a difference.
r20() { # $1: a render switched on; prints a line per difference and fails on one
  local want got
  want="$(printf '%s\n' "object ServiceAccount $ns" "object Deployment $ns" \
    "object Role kube-system" "object Role catalyst-infra" "object Role $ns" \
    "binding kube-system Role $join: ServiceAccount $ns $join" "binding catalyst-infra Role $join: ServiceAccount $ns $join" \
    "binding $ns Role $join: ServiceAccount $ns $join" \
    "object ValidatingAdmissionPolicy null" "object ValidatingAdmissionPolicyBinding null" \
    "policy Fail system:serviceaccount:$ns:$join" "enforced machine-join-token-scope Deny" \
    "pod $join 1 65534 true /usr/local/bin/machine-controller --controllers=join-tokens --openbao-address=https://openbao.openbao.svc.cluster.local:8202" \
    "token openbao 600" "ca openbao-listener-ca true /etc/openbao-listener-ca/ca.crt" \
    "rule kube-system |secrets|"{create,delete}"|" \
    "rule catalyst-infra |secrets|"{get,update,delete}"|k3s-join-pools" "rule catalyst-infra |configmaps|"{get,update}"|join-tokens" \
    "rule catalyst-infra |secrets|create|" "rule catalyst-infra |configmaps|create|" \
    "rule catalyst-infra opentofu.m.upbound.io|workspaces|list|" \
    "rule catalyst-infra machines.openova.io|machineworkers|"{get,list,watch}"|" \
    "rule catalyst-infra machines.openova.io|machineworkers/status|update|" \
    "rule "{catalyst-infra,"$ns"}" |events|"{create,patch}"|" \
    "rule $ns coordination.k8s.io|leases|create|" "rule $ns coordination.k8s.io|leases|"{get,update}"|$join" \
    | LC_ALL=C sort)"
  got="$(yq -o=json -I=0 '.' "$1" | jq -rs --arg join "$join" '
    map(select(. != null and (.metadata.name == $join or .metadata.name == "machine-join-token-scope"
      or ((.subjects // []) | any(.name == $join))))) | .[]
    | . as $d | (.metadata.namespace | tostring) as $at
    | if .kind == "RoleBinding" or .kind == "ClusterRoleBinding" then
        "binding \($at) \(.roleRef.kind) \(.roleRef.name): \([.subjects[] | "\(.kind) \(.namespace) \(.name)"] | join(", "))"
      else "object \(.kind) \($at)" end,
      (select(.kind == "ValidatingAdmissionPolicy") | "policy \(.spec.failurePolicy) \(.spec.matchConditions | map(.expression | capture("== .(?<who>system:[^ ]+).$").who) | join(","))"),
      (select(.kind == "ValidatingAdmissionPolicyBinding") | "enforced \(.spec.policyName) \(.spec.validationActions | join(","))"),
      (select(.kind == "Deployment") | .spec.template.spec as $p | $p.containers[0] as $c
        | "pod \($p.serviceAccountName) \(.spec.replicas) \($p.securityContext.runAsUser) \($c.securityContext.readOnlyRootFilesystem) \($c.command | join(" "))",
          ($p.volumes[] | select(.projected) | .projected.sources[] | "token \(.serviceAccountToken.audience) \(.serviceAccountToken.expirationSeconds)"),
          ($p.volumes[] | select(.configMap) | "ca \(.configMap.name) \(.configMap.optional) \($c.env[0].value)")),
      (select(.kind == "Role" or .kind == "ClusterRole") | .rules[] | . as $r | .apiGroups[] as $g | $r.resources[] as $s | $r.verbs[] as $v
        | ($r.resourceNames // [""])[] as $n | "rule \($at) \($g)|\($s)|\($v)|\($n)")' | LC_ALL=C sort)"
  [ "$got" != "$want" ] || return 0
  diff <(echo "$want") <(echo "$got") | sed -n 's/^< /FAIL R20: lacks /p; s/^> /FAIL R20: has more: /p'
  return 1
}
r20 "$tmp/on.yaml" || exit 1
if [ "$mode" = self-test ]; then
  bad=0
  case20() { # $1: the case, $2: a yq edit of the render switched on
    join="$join" yq "$2" "$tmp/on.yaml" > "$tmp/case.yaml"
    if r20 "$tmp/case.yaml" > /dev/null; then echo "FAIL R20: did not fail when $1"; bad=1
    else echo "ok   R20: fails when $1"; fi
  }
  case20 "the controller may read the Secrets of kube-system" \
    '(select(.kind == "Role" and .metadata.name == env(join) and .metadata.namespace == "kube-system") | .rules[0].verbs) += ["get"]'
  case20 "the controller may read every Secret of catalyst-infra" \
    'del(select(.kind == "Role" and .metadata.name == env(join) and .metadata.namespace == "catalyst-infra") | .rules[0].resourceNames)'
  case20 "the operations controller is bound to the Role too" \
    '(select(.kind == "RoleBinding" and .metadata.name == env(join)) | .subjects) += [{"kind": "ServiceAccount", "name": "machine-controller-operations", "namespace": "machine-ops"}]'
  case20 "the policy is missing" 'select(.kind != "ValidatingAdmissionPolicy")'
  case20 "the policy only warns" '(select(.kind == "ValidatingAdmissionPolicyBinding") | .spec.validationActions) = ["Warn"]'
  case20 "the policy lets a request through that it cannot judge" '(select(.kind == "ValidatingAdmissionPolicy") | .spec.failurePolicy) = "Ignore"'
  [ "$bad" = 0 ] || exit 1
fi
for f in on nosource nodefaults novm db; do
  [ -s "$tmp/$f.yaml" ] || continue
  join="$join" yq -i 'select(.metadata.name != env(join) and .metadata.name != "machine-join-token-scope")' "$tmp/$f.yaml"
done
echo "R20: the controller join-tokens holds"
# R17
export acc=machine-controller-inventory-access ops=machine-controller-operations
export ob=--openbao-address=https://openbao.openbao.svc.cluster.local:8202
added='((.resources // []) | any_c(. == "serviceaccounts" or . == "ciliumnetworkpolicies" or . == "machinesources"))'
r17() { # $1: a render switched on; prints a line per difference and fails on one
  local want got
  want="$(printf '%s\n' "object Role catalyst-infra" "object RoleBinding catalyst-infra" \
    "binding Role $acc: ServiceAccount $ns machine-controller-inventory" \
    "openbao machine-controller-inventory 1" "openbao $ops 1" "listener-ca machine-controller-inventory 1 1" "listener-ca $ops 1 1" \
    "rule ClusterRole $ops machines.openova.io|machinesources|get|" \
    "rule Role $acc |configmaps|create|" "rule Role $acc |configmaps|get|machine-access" \
    "rule Role $acc |configmaps|get|etcd-snapshot-key" \
    "rule Role $acc |configmaps|update|machine-access" "rule Role $ops |serviceaccounts|create|" \
    "rule Role $ops |serviceaccounts|get|" "rule Role $ops cilium.io|ciliumnetworkpolicies|"{create,get,patch,delete}"|" \
    | LC_ALL=C sort)"
  got="$(yq -N '(select(.metadata.name == env(acc)) | "object " + .kind + " " + .metadata.namespace),
    (select(.kind == "RoleBinding" and .metadata.name == env(acc)) | "binding " + .roleRef.kind + " " + .roleRef.name
      + ": " + ([.subjects[] | .kind + " " + .namespace + " " + .name] | join(", "))),
    (select(.kind == "Deployment") | "openbao " + .metadata.name + " "
      + ([.spec.template.spec.containers[].command[] | select(. == env(ob))] | length | tostring)),
    (select(.kind == "Deployment") | "listener-ca " + .metadata.name + " "
      + ([.spec.template.spec.containers[] | select((.env // []) | any_c(.name == "CATALYST_OPENBAO_CA_FILE"
          and .value == "/etc/openbao-listener-ca/ca.crt")) | select((.volumeMounts // []) | any_c(.name == "openbao-listener-ca"
          and .mountPath == "/etc/openbao-listener-ca" and .readOnly == true))] | length | tostring) + " "
      + ([.spec.template.spec.volumes[] | select(.name == "openbao-listener-ca" and .configMap.name == "openbao-listener-ca"
          and .configMap.optional == true)] | length | tostring)),
    (select(.kind == "Role" or .kind == "ClusterRole") | . as $d | .rules[]
      | select($d.metadata.name == env(acc) or ($d.metadata.name == env(ops) and '"$added"'))
      | . as $r | .apiGroups[] as $g | $r.resources[] as $s | $r.verbs[] as $v | ($r.resourceNames // [""])[] as $n
      | "rule " + $d.kind + " " + $d.metadata.name + " " + $g + "|" + $s + "|" + $v + "|" + $n)' "$1" | LC_ALL=C sort)"
  [ "$got" != "$want" ] || return 0
  diff <(echo "$want") <(echo "$got") | sed -n 's/^< /FAIL R17: lacks /p; s/^> /FAIL R17: has more: /p'
  return 1
}
r17 "$tmp/on.yaml" || exit 1
if [ "$mode" = self-test ]; then
  bad=0
  case17() { # $1: the case, $2: a yq edit of the render switched on
    yq "$2" "$tmp/on.yaml" > "$tmp/case.yaml"
    if r17 "$tmp/case.yaml" > /dev/null; then echo "FAIL R17: did not fail when $1"; bad=1
    else echo "ok   R17: fails when $1"; fi
  }
  case17 "the access Role may update every ConfigMap" \
    'del(select(.kind == "Role" and .metadata.name == env(acc)) | .rules[].resourceNames)'
  case17 "the access RoleBinding binds mr-node" \
    '(select(.kind == "RoleBinding" and .metadata.name == env(acc)) | .subjects[0].name) = "mr-node"'
  case17 "the access RoleBinding is missing" 'select(.kind != "RoleBinding" or .metadata.name != env(acc))'
  case17 "the inventory gets no OpenBao address" \
    'del(select(.metadata.name == "machine-controller-inventory") | .spec.template.spec.containers[0].command[2])'
  case17 "the operations Role may delete a service account" \
    '(select(.kind == "Role" and .metadata.name == env(ops)) | .rules[] | select(.resources[0] == "serviceaccounts") | .verbs) += ["delete"]'
  case17 "the operations ClusterRole may list MachineSources" \
    '(select(.kind == "ClusterRole" and .metadata.name == env(ops)) | .rules[] | select(.resources[0] == "machinesources") | .verbs) += ["list"]'
  [ "$bad" = 0 ] || exit 1
fi
for f in on nosource nodefaults db; do
  yq -i 'select(.metadata.name != env(acc))
    | del(select(.kind == "Deployment") | .spec.template.spec.containers[].command[] | select(. == env(ob)))
    | del(select(.metadata.name == env(ops)) | .rules[] | select('"$added"'))' "$tmp/$f.yaml"
done
echo "R17: the access Role, the OpenBao address and the added operations rules hold"

# R18
export vm=virtual-machines
scan='(.kind == "ScanPolicy" or .kind == "HardeningBaseline") and .metadata.namespace == "catalyst-infra"'
r18() { # $1: a folder with on.yaml, novm.yaml and nodefaults.yaml; prints a line per difference and fails on one
  local want got b="HardeningBaseline spec" s="ScanPolicy spec" p=xccdf_org.ssgproject.content_profile_cis
  want="$(printf '%s\n' "$b.content.source=complianceascode" "$b.content.release=0.1.82" \
    "$b.profiles."{0,1}".osFamily=ubuntu" "$b.profiles.0.osVersion=22.04" "$b.profiles.1.osVersion=24.04" \
    "$b.profiles."{0,1}".profileId=${p}_level1_server" "$b.profiles.2.osFamily=rhel" \
    "$b.profiles.3.osFamily=almalinux" "$b.profiles."{2,3}".osVersion=9" "$b.profiles."{2,3}".profileId=${p}_server_l1" \
    "$s.machineSelector.matchLabels.machines.openova.io/class=virtual-machine" "$s.profiles.0=inventory" \
    "$s.profiles.1=hardening" "$s.profiles.2=vulnerability" "$s.hardeningBaselineRef.name=$vm" \
    "$s.schedule=0 3 * * *" "$s.jitter=2h" "$s.triggers.0=machine-created" \
    "vmScan off: "{ScanPolicy,HardeningBaseline}" nodes" "nodeScan off: "{ScanPolicy,HardeningBaseline}" $vm" \
    | LC_ALL=C sort)"
  got="$( { yq -N '(select('"$scan"' and .metadata.name == env(vm)) | . as $d | .spec | ..
      | select(tag != "!!map" and tag != "!!seq") | $d.kind + " " + (path | map(tostring) | join(".")) + "=" + tostring)' "$1/on.yaml"
    yq -N 'select('"$scan"') | "vmScan off: " + .kind + " " + .metadata.name' "$1/novm.yaml"
    yq -N 'select('"$scan"') | "nodeScan off: " + .kind + " " + .metadata.name' "$1/nodefaults.yaml"
  } | LC_ALL=C sort)"
  [ "$got" != "$want" ] || return 0
  diff <(echo "$want") <(echo "$got") | sed -n 's/^< /FAIL R18: lacks /p; s/^> /FAIL R18: has more: /p'
  return 1
}
r18 "$tmp" || exit 1
if [ "$mode" = self-test ]; then
  bad=0
  mkdir "$tmp/case"
  case18() { # $1: the case; $2: the render it replaces, made with the yq edit $4 of the render $3
    cp "$tmp"/{on,novm,nodefaults}.yaml "$tmp/case/"
    yq "$4" "$tmp/$3.yaml" > "$tmp/case/$2.yaml"
    if r18 "$tmp/case" > /dev/null; then echo "FAIL R18: did not fail when $1"; bad=1
    else echo "ok   R18: fails when $1"; fi
  }
  case18 "the virtual machines are not scanned when created" on on \
    '(select(.kind == "ScanPolicy" and .metadata.name == env(vm)) | .spec.triggers) = []'
  case18 "the policy of the virtual machines does not harden" on on \
    'del(select(.kind == "ScanPolicy" and .metadata.name == env(vm)) | .spec.profiles[1])'
  case18 "the baseline of the virtual machines lacks a profile" on on \
    'del(select(.kind == "HardeningBaseline" and .metadata.name == env(vm)) | .spec.profiles[3])'
  case18 "the policy of the virtual machines is missing" on on \
    'select(.kind != "ScanPolicy" or .metadata.name != env(vm))'
  case18 "the switched-off scan of the virtual machines still renders" novm on '.'
  case18 "the switch of the virtual machines leaves out the nodes" novm novm 'select(.metadata.name != "nodes")'
  case18 "the switch of the nodes leaves out the virtual machines" nodefaults nodefaults \
    'select(.metadata.name != env(vm))'
  [ "$bad" = 0 ] || exit 1
fi
for f in on nosource nodefaults db; do
  yq -i 'select(('"$scan"' and .metadata.name == env(vm)) | not)' "$tmp/$f.yaml"
done
echo "R18: the scan of the virtual machines and its switch hold"

# R19
r19() { # $1: a render switched on; prints a line per difference and fails on one
  local got
  got="$(yq -o=json -I=0 '.' "$1" | jq -rs --arg ns "$ns" --arg name machine-controller-inventory '
    def named($kind): map(select(. != null and .kind == $kind and .metadata.namespace == $ns and .metadata.name == $name));
    named("Service") as $svc | named("Deployment") as $dep
    | if ($svc | length) != 1 or ($dep | length) != 1
      then "\($svc | length) Services and \($dep | length) Deployments \($name), want one of each"
      else $svc[0].spec as $s | $dep[0].spec.template as $pod | ($pod.metadata.labels // {}) as $labels
      | ($s.selector // {}) as $chosen
      | [$pod.spec.containers[].ports[]? | select(.name != null)] as $named
      | [$s.ports[]? | . as $p | [.port, ($named | map(select(.name == $p.targetPort)) | last | .containerPort), .nodePort]] as $ports
      | (select(($s.type // "ClusterIP") != "ClusterIP" or $ports != [[8082, 8082, null]])
          | "the Service is \($s.type) with [port, container port, node port] \($ports), want ClusterIP with [[8082,8082,null]]"),
        (select($chosen["app.kubernetes.io/component"] != "inventory" or ($chosen | to_entries | any(.value != $labels[.key])))
          | "the Service selects \($chosen), not the pods of the inventory controller alone")
      end')" || { echo "FAIL R19: the render cannot be read"; return 1; }
  [ -n "$got" ] || return 0
  sed 's/^/FAIL R19: /' <<< "$got"
  return 1
}
r19 "$tmp/on.yaml" || exit 1
if [ "$mode" = self-test ]; then
  bad=0
  case19() { # $1: the case, $2: the words of its failure, $3: a yq edit of the render switched on
    yq "$3" "$tmp/on.yaml" > "$tmp/case.yaml"
    if r19 "$tmp/case.yaml" > "$tmp/case.out"; then echo "FAIL R19: did not fail when $1"; bad=1
    elif ! grep -q -F "$2" "$tmp/case.out"; then echo "FAIL R19: another failure when $1: $(cat "$tmp/case.out")"; bad=1
    else echo "ok   R19: fails when $1"; fi
  }
  case19 "the Service reaches the health port" "[[8082,8081,null]]" \
    '(select(.kind == "Service") | .spec.ports[0].targetPort) = "health"'
  case19 "the Service has a node port" "[[8082,8082,30082]]" '(select(.kind == "Service") | .spec.ports[0].nodePort) = 30082'
  case19 "the Service is a LoadBalancer" "the Service is LoadBalancer" '(select(.kind == "Service") | .spec.type) = "LoadBalancer"'
  case19 "the Service selects both controllers" "the Service selects" \
    'del(select(.kind == "Service") | .spec.selector["app.kubernetes.io/component"])'
  case19 "the Service selects a label the pods do not carry" "the Service selects" \
    '(select(.kind == "Service") | .spec.selector["app.kubernetes.io/instance"]) = "another"'
  case19 "the Service is missing" "0 Services" 'select(.kind != "Service")'
  [ "$bad" = 0 ] || exit 1
fi
yq -i 'select((.kind == "Service" and .metadata.name == "machine-controller-inventory") | not)' "$tmp/on.yaml"
echo "R19: the Service of the inventory controller holds"

python3 - "$mode" "$tmp" "$noimage_rc" "$ns" "$image" "$runner" <<'PY'
import copy, os, sys
import yaml

mode, tmp, noimage_rc, NS, IMAGE = sys.argv[1], sys.argv[2], int(sys.argv[3]), sys.argv[4], sys.argv[5]
RUNNER = sys.argv[6]
REQUIRED = ("runner.image", "evidence.endpoint", "evidence.region")
OPS = "machine-controller-operations"
NAME = "machine-controller-inventory"
ROLE = NAME + "-leader-election"

EXPECTED = {
    ("Deployment", NS, NAME), ("SecretProviderClass", NS, "machine-controller-bus-e1"),
    ("ServiceAccount", NS, NAME),
    ("ClusterRole", None, NAME),
    ("ClusterRoleBinding", None, NAME),
    ("Role", NS, ROLE),
    ("RoleBinding", NS, ROLE),
    ("MachineSource", "catalyst-infra", "nodes"), ("MachineSource", "catalyst-infra", "declared"),
    ("Deployment", NS, OPS),
    ("ServiceAccount", NS, OPS),
    ("ServiceAccount", NS, "mr-node"),
    ("ClusterRole", None, OPS),
    ("ClusterRoleBinding", None, OPS),
    ("Role", NS, OPS),
    ("RoleBinding", NS, OPS),
    ("ScanPolicy", "catalyst-infra", "nodes"),
    ("HardeningBaseline", "catalyst-infra", "nodes"),
}
M = "machines.openova.io"
OPS_CLUSTER_RULES = {
    (M, "machines", "get", ""), (M, "machines", "list", ""), (M, "machines", "watch", ""),
    (M, "machines/status", "patch", ""), ("compose.openova.io", "virtualmachines", "get", ""), (M, "machineworkers", "update", ""), *{("", "nodes", v, "") for v in ("get", "list", "watch", "patch", "delete")}, ("", "pods", "list", ""), ("", "pods/eviction", "create", ""), ("apps", "daemonsets", "list", ""), ("networking.k8s.io", "servicecidrs", "list", ""), ("discovery.k8s.io", "endpointslices", "get", "kubernetes"), ("", "configmaps", "get", "sovereign-variables"), ("", "configmaps", "get", "cilium-config"), ("cilium.io", "ciliumnodes", "list", ""),
    (M, "machineruns/status", "get", ""), (M, "machineruns/status", "update", ""),
    (M, "machineruns/status", "patch", ""), *{("compose.openova.io", "virtualmachinesnapshots", v, "") for v in ("get", "list", "create", "delete")},
} |{(M, r + "/status", v, "") for r in ("scanpolicies", "patchpolicies", "maintenancewindows", "testscopes", "machineworkers") for v in ("update", "patch")} \
  | {(M, r, v, "") for r in ("scanpolicies", "hardeningbaselines", "patchpolicies", "maintenancewindows", "testscopes", "machineworkers") for v in ("get", "list", "watch")} \
  | {(g, res, v, "") for g, res in ((M, "machineruns"), ("wgpolicyk8s.io", "policyreports"))
     for v in ("get", "list", "watch", "create", "update", "patch", "delete")}
OPS_ROLE_RULES = {("batch", "jobs", v, "") for v in ("create", "get", "list", "watch", "delete")} | {
    ("", "pods", "get", ""), ("", "pods", "list", ""), ("", "pods", "watch", ""),
    ("coordination.k8s.io", "leases", "create", ""),
    ("coordination.k8s.io", "leases", "get", OPS),
    ("coordination.k8s.io", "leases", "update", OPS),
    ("", "events", "create", ""),
    ("", "events", "patch", ""),
}
OPS_COMMAND = ["/usr/local/bin/machine-controller", "--controllers=operations", "--job-namespace=" + NS,
               "--runner-image=" + RUNNER, "--evidence-endpoint=https://objects.example",
               "--evidence-region=example-1", "--evidence-bucket=machine-evidence", "--runs-retention=720h",
               "--rematch-schedule=30 3 * * *", "--testing-enabled=false", "--nats-url=nats://nats-jetstream.nats-system.svc.cluster.local:4222"]
DB_FLAG = "--vulnerability-db-repository=registry.example/trivy-db:2"
SCAN_POLICY = {"machineSelector": {"matchLabels": {"machines.openova.io/class": "node"}},
               "profiles": ["inventory", "hardening", "vulnerability"], "hardeningBaselineRef": {"name": "nodes"},
               "schedule": "0 2 * * *", "jitter": "2h"}
VOLUMES = [("evidence-store", {"driver": "secrets-store.csi.k8s.io", "readOnly": True, "volumeAttributes": {"secretProviderClass": "evidence-store"}}, None),
           ("openbao-token", None, {"sources": [{"serviceAccountToken": {"audience": "openbao", "expirationSeconds": 600, "path": "token"}}]}), ("openbao-listener-ca", None, None), ("bus-password", {"driver": "secrets-store.csi.k8s.io", "readOnly": True, "volumeAttributes": {"secretProviderClass": "machine-controller-bus-e1"}}, None)]
MOUNTS = [("evidence-store", "/var/run/secrets/evidence-store", True), ("openbao-token", "/var/run/secrets/openova-token", True), ("openbao-listener-ca", "/etc/openbao-listener-ca", True), ("bus-password", "/var/run/secrets/openova-bus", True)]
PROFILE = "xccdf_org.ssgproject.content_profile_cis_level1_server"
BASELINE = {"content": {"source": "complianceascode", "release": "0.1.82"},
            "profiles": [{"osFamily": "ubuntu", "osVersion": v, "profileId": PROFILE} for v in ("22.04", "24.04")]}
CLUSTER_RULES = {
    ("", "nodes", "get", ""), ("", "nodes", "list", ""), ("", "nodes", "watch", ""),
    ("", "configmaps", "get", "infrastructure-facts"),
} | {(g, res, v, "") for g, res, verbs in (
    ("machines.openova.io", "machinesources", ("get", "list", "watch")),
    ("machines.openova.io", "machinesources/status", ("update", "patch")),
    ("machines.openova.io", "machines/status", ("get", "update", "patch")),
    ("compose.openova.io", "virtualmachines", ("get", "list", "watch")),
    ("machines.openova.io", "machines", ("get", "list", "watch", "create", "update", "patch", "delete"))) for v in verbs}
ROLE_RULES = {
    ("coordination.k8s.io", "leases", "create", ""),
    ("coordination.k8s.io", "leases", "get", NAME),
    ("coordination.k8s.io", "leases", "update", NAME),
    ("", "events", "create", ""),
    ("", "events", "patch", ""),
}
COMMAND = ["/usr/local/bin/machine-controller", "--controllers=inventory"]


def docs_of(path):
    with open(path, encoding="utf-8") as f:
        return [d for d in yaml.safe_load_all(f) if isinstance(d, dict)]


def load():
    with open(os.path.join(tmp, "default.yaml"), encoding="utf-8") as f:
        default = f.read()
    with open(os.path.join(tmp, "noimage.err"), encoding="utf-8") as f:
        err = f.read()
    missing = {}
    for v in REQUIRED:
        with open(os.path.join(tmp, "no-" + v + ".rc"), encoding="utf-8") as f:
            rc = int(f.read().strip())
        with open(os.path.join(tmp, "no-" + v + ".err"), encoding="utf-8") as f:
            missing[v] = (rc, f.read())
    return {"default": default, "noimage_rc": noimage_rc, "noimage_err": err,
            "on": docs_of(os.path.join(tmp, "on.yaml")),
            "nosource": docs_of(os.path.join(tmp, "nosource.yaml")),
            "missing": missing,
            "nodefaults": docs_of(os.path.join(tmp, "nodefaults.yaml")),
            "db": docs_of(os.path.join(tmp, "db.yaml"))}


def key(d):
    m = d.get("metadata") or {}
    return (d.get("kind"), m.get("namespace"), m.get("name"))


def find(docs, k):
    found = [d for d in docs if key(d) == k]
    return found[0] if len(found) == 1 else None


def triples(rules):
    out = set()
    for r in rules or []:
        names = r.get("resourceNames") or [""]
        for g in r.get("apiGroups") or []:
            for res in r.get("resources") or []:
                for v in r.get("verbs") or []:
                    for n in names:
                        out.add((g, res, v, n))
    return out


def port_of(container, probe):
    p = ((container.get(probe) or {}).get("httpGet") or {})
    port = p.get("port")
    for cp in container.get("ports") or []:
        if cp.get("name") == port:
            port = cp.get("containerPort")
    return p.get("path"), port


def check(r):
    fails = []
    on = r["on"]
    # R1
    if r["default"].strip():
        fails.append("R1: the default render is not empty")
    # R2
    if r["noimage_rc"] == 0:
        fails.append("R2: enabled=true without an image rendered")
    elif ".Values.image is empty" not in r["noimage_err"]:
        fails.append("R2: the failed render does not name .Values.image")
    # R3
    keys = [key(d) for d in on]
    for k in sorted(EXPECTED - set(keys), key=str):
        fails.append(f"R3: missing {k}")
    for k in sorted(set(keys) - EXPECTED, key=str):
        fails.append(f"R3: unexpected {k}")
    for k in sorted({k for k in keys if keys.count(k) > 1}, key=str):
        fails.append(f"R3: rendered more than once: {k}")
    # R4
    dep = find(on, ("Deployment", NS, NAME))
    if dep:
        spec = dep.get("spec") or {}
        pod = (spec.get("template") or {}).get("spec") or {}
        cs = pod.get("containers") or []
        if spec.get("replicas") != 1:
            fails.append("R4: replicas is not 1")
        if (spec.get("strategy") or {}).get("type") != "Recreate":
            fails.append("R4: strategy is not Recreate")
        if pod.get("serviceAccountName") != NAME:
            fails.append("R4: the service account is not " + NAME)
        if len(cs) != 1:
            fails.append(f"R4: {len(cs)} containers, want 1")
        else:
            c = cs[0]
            if c.get("image") != IMAGE:
                fails.append(f"R4: image is {c.get('image')!r}, want {IMAGE!r}")
            if c.get("command") != COMMAND or c.get("args"):
                fails.append(f"R4: command is {c.get('command')} {c.get('args') or ''}, want {COMMAND}")
            if port_of(c, "livenessProbe") != ("/healthz", 8081):
                fails.append(f"R4: liveness probe is {port_of(c, 'livenessProbe')}, want ('/healthz', 8081)")
            if port_of(c, "readinessProbe") != ("/readyz", 8081):
                fails.append(f"R4: readiness probe is {port_of(c, 'readinessProbe')}, want ('/readyz', 8081)")
    # R5
    for d in on:
        if d.get("kind") not in ("ClusterRole", "Role"):
            continue
        for g, res, v, n in sorted(triples(d.get("rules"))):
            if res == "secrets" or res == "*" or v == "*":
                fails.append(f"R5: {d['kind']} {d['metadata']['name']} grants {v} on {res!r} of group {g!r}")
    # R6
    for k, want in ((("ClusterRole", None, NAME), CLUSTER_RULES), (("Role", NS, ROLE), ROLE_RULES)):
        role = find(on, k)
        if role:
            have = triples(role.get("rules"))
            for t in sorted(want - have):
                fails.append(f"R6: {k[0]} {k[2]} lacks {t}")
            for t in sorted(have - want):
                fails.append(f"R6: {k[0]} {k[2]} grants more: {t}")
    # R7
    for k, kind, ref in ((("ClusterRoleBinding", None, NAME), "ClusterRole", NAME),
                         (("RoleBinding", NS, ROLE), "Role", ROLE)):
        b = find(on, k)
        if b:
            rr = b.get("roleRef") or {}
            if (rr.get("kind"), rr.get("name")) != (kind, ref):
                fails.append(f"R7: {k[0]} {k[2]} refers to {rr.get('kind')} {rr.get('name')}")
            subjects = [(s.get("kind"), s.get("namespace"), s.get("name")) for s in b.get("subjects") or []]
            if subjects != [("ServiceAccount", NS, NAME)]:
                fails.append(f"R7: {k[0]} {k[2]} binds {subjects}")
    # R8
    for t, src in ((t, find(on, ("MachineSource", "catalyst-infra", t))) for t in ("nodes", "declared")):
        if src is None or src.get("spec") != {"type": t}:
            fails.append(f"R8: the spec of MachineSource {t} is {src and src.get('spec')}, want {{'type': {t!r}}}")
    if any(d.get("kind") == "MachineSource" for d in r["nosource"]):
        fails.append("R8: with sources.nodes and sources.declared switched off a MachineSource is still rendered")
    # R9
    dep = find(on, ("Deployment", NS, OPS))
    if dep:
        spec = dep.get("spec") or {}
        pod = (spec.get("template") or {}).get("spec") or {}
        cs = pod.get("containers") or []
        if spec.get("replicas") != 1 or (spec.get("strategy") or {}).get("type") != "Recreate":
            fails.append("R9: replicas is not 1 or strategy is not Recreate")
        if pod.get("serviceAccountName") != OPS:
            fails.append("R9: the service account is not " + OPS)
        if len(cs) != 1 or cs[0].get("image") != IMAGE or cs[0].get("command") != OPS_COMMAND or cs[0].get("args"):
            fails.append(f"R9: the container is {[(c.get('image'), c.get('command'), c.get('args')) for c in cs]}")
        got = ([(v.get("name"), v.get("csi"), v.get("projected")) for v in pod.get("volumes") or []], [(m.get("name"), m.get("mountPath"), m.get("readOnly")) for c in cs for m in c.get("volumeMounts") or []])
        if got != (VOLUMES, MOUNTS):
            fails.append(f"R9: the (volumes, mounts) are {got}, want {(VOLUMES, MOUNTS)}")
    # R10
    for k, want in ((("ClusterRole", None, OPS), OPS_CLUSTER_RULES), (("Role", NS, OPS), OPS_ROLE_RULES)):
        role = find(on, k)
        if role:
            have = triples(role.get("rules"))
            for t in sorted(want - have):
                fails.append(f"R10: {k[0]} {k[2]} lacks {t}")
            for t in sorted(have - want):
                fails.append(f"R10: {k[0]} {k[2]} grants more: {t}")
    # R11
    for k, kind in ((("ClusterRoleBinding", None, OPS), "ClusterRole"), (("RoleBinding", NS, OPS), "Role")):
        b = find(on, k)
        if b:
            rr = b.get("roleRef") or {}
            subjects = [(s.get("kind"), s.get("namespace"), s.get("name")) for s in b.get("subjects") or []]
            if (rr.get("kind"), rr.get("name")) != (kind, OPS) or subjects != [("ServiceAccount", NS, OPS)]:
                fails.append(f"R11: {k[0]} {k[2]} binds {rr.get('kind')} {rr.get('name')} to {subjects}")
    # R12
    sa = find(on, ("ServiceAccount", NS, "mr-node"))
    if sa and sa.get("automountServiceAccountToken") is not False:
        fails.append("R12: the service account mr-node mounts a token")
    for d in on:
        if d.get("kind") in ("ClusterRoleBinding", "RoleBinding") and any(
                s.get("name") == "mr-node" for s in d.get("subjects") or []):
            fails.append(f"R12: {d['kind']} {d['metadata']['name']} binds mr-node")
    # R13
    for v in REQUIRED:
        rc, err = r["missing"][v]
        if rc == 0:
            fails.append(f"R13: a render with {v} empty succeeded")
        elif f".Values.{v} is empty" not in err:
            fails.append(f"R13: the render with {v} empty does not name .Values.{v}")
    # R14
    for kind, want in (("ScanPolicy", SCAN_POLICY), ("HardeningBaseline", BASELINE)):
        d = find(on, (kind, "catalyst-infra", "nodes"))
        if d and d.get("spec") != want:
            fails.append(f"R14: the spec of {kind} nodes is {d.get('spec')}")
        if any(x.get("kind") == kind for x in r["nodefaults"]):
            fails.append(f"R14: defaults.nodeScan.enabled=false still renders a {kind}")
    # R15
    dep = find(r["db"], ("Deployment", NS, OPS))
    cs = ((((dep or {}).get("spec") or {}).get("template") or {}).get("spec") or {}).get("containers") or [{}]
    if cs[0].get("command") != OPS_COMMAND[:-1] + [DB_FLAG]:
        fails.append(f"R15: with vulnerabilityDb.repository set and events.natsURL empty the command is {cs[0].get('command')}, want OPS_COMMAND without --nats-url and with {DB_FLAG}")
    return fails


def self_test(r):
    base = check(r)
    if base:
        print("self-test: the chart itself fails, so the cases below prove nothing:")
        for f in base:
            print("  " + f)
        return 1

    def changed(**kw):
        out = copy.deepcopy(r)
        out.update(kw)
        return out

    def edit(k, fn):
        docs = copy.deepcopy(r["on"])
        for d in docs:
            if key(d) == k:
                fn(d)
        return changed(on=docs)

    dep = ("Deployment", NS, NAME)
    crole = ("ClusterRole", None, NAME)
    role = ("Role", NS, ROLE)
    crb = ("ClusterRoleBinding", None, NAME)
    src = ("MachineSource", "catalyst-infra", "declared")

    def container(d):
        return d["spec"]["template"]["spec"]["containers"][0]

    extra = copy.deepcopy(find(r["on"], ("ServiceAccount", NS, NAME)))
    extra["metadata"]["name"] = "another"
    cases = [
        ("R1", "the default render holds an object", changed(default="kind: ServiceAccount\n")),
        ("R2", "a render without an image succeeds", changed(noimage_rc=0)),
        ("R2", "the error does not name the value", changed(noimage_err="Error: something else")),
        ("R3", "the Role is missing", changed(on=[d for d in r["on"] if key(d) != role])),
        ("R3", "an unexpected object is rendered", changed(on=r["on"] + [extra])),
        ("R4", "the strategy is RollingUpdate", edit(dep, lambda d: d["spec"].update(strategy={"type": "RollingUpdate"}))),
        ("R4", "the command runs the API", edit(dep, lambda d: container(d).update(command=["/catalyst-api"]))),
        ("R4", "the readiness probe uses /healthz", edit(dep, lambda d: container(d)["readinessProbe"]["httpGet"].update(path="/healthz"))),
        ("R5", "the ClusterRole reads Secrets", edit(crole, lambda d: d["rules"].append({"apiGroups": [""], "resources": ["secrets"], "verbs": ["get"]}))),
        ("R5", "the Role grants every verb", edit(role, lambda d: d["rules"].append({"apiGroups": [""], "resources": ["configmaps"], "verbs": ["*"]}))),
        ("R6", "the ClusterRole may delete a MachineSource", edit(crole, lambda d: d["rules"].append({"apiGroups": ["machines.openova.io"], "resources": ["machinesources"], "verbs": ["delete"]}))),
        ("R6", "the Lease rule is not limited by name", edit(role, lambda d: [x.pop("resourceNames", None) for x in d["rules"]])),
        ("R7", "the ClusterRoleBinding binds another namespace", edit(crb, lambda d: d["subjects"][0].update(namespace="default"))),
        ("R8", "the source is suspended", edit(src, lambda d: d["spec"].update(suspended=True))),
        ("R8", "the switched-off source still renders", changed(nosource=copy.deepcopy(r["on"]))),
        ("R3", "the operations Deployment is missing", changed(on=[d for d in r["on"] if key(d) != ("Deployment", NS, OPS)])),
        ("R9", "the operations controller runs the inventory", edit(("Deployment", NS, OPS), lambda d: container(d)["command"].__setitem__(1, "--controllers=inventory"))),
        ("R9", "the evidence bucket is not passed", edit(("Deployment", NS, OPS), lambda d: container(d)["command"].remove("--evidence-bucket=machine-evidence"))),
        ("R5", "the operations ClusterRole reads Secrets", edit(("ClusterRole", None, OPS), lambda d: d["rules"].append({"apiGroups": [""], "resources": ["secrets"], "verbs": ["list"]}))),
        ("R10", "the Job verbs are in the ClusterRole", edit(("ClusterRole", None, OPS), lambda d: d["rules"].append({"apiGroups": ["batch"], "resources": ["jobs"], "verbs": ["create"]}))),
        ("R10", "the Role may not delete a Job", edit(("Role", NS, OPS), lambda d: d["rules"][0]["verbs"].remove("delete"))),
        ("R11", "the RoleBinding binds mr-node", edit(("RoleBinding", NS, OPS), lambda d: d["subjects"][0].update(name="mr-node"))),
        ("R12", "mr-node mounts a token", edit(("ServiceAccount", NS, "mr-node"), lambda d: d.pop("automountServiceAccountToken"))),
        ("R9", "the evidence volume is not read-only", edit(("Deployment", NS, OPS), lambda d: d["spec"]["template"]["spec"]["volumes"][0]["csi"].update(readOnly=False))),
        ("R9", "the evidence volume is not mounted", edit(("Deployment", NS, OPS), lambda d: container(d).pop("volumeMounts"))),
        ("R9", "the token is for another audience", edit(("Deployment", NS, OPS), lambda d: d["spec"]["template"]["spec"]["volumes"][1]["projected"]["sources"][0]["serviceAccountToken"].update(audience="kubernetes"))),
        ("R9", "the token is not mounted", edit(("Deployment", NS, OPS), lambda d: container(d)["volumeMounts"].pop(1))),
        ("R13", "a render without the runner image succeeds", changed(missing=dict(r["missing"], **{"runner.image": (0, "")}))),
        ("R13", "a render without the evidence endpoint succeeds", changed(missing=dict(r["missing"], **{"evidence.endpoint": (0, "")}))),
        ("R13", "the failed render without the region names another value", changed(missing=dict(r["missing"], **{"evidence.region": (1, r["missing"]["evidence.endpoint"][1])}))),
        ("R14", "the policy does not scan for vulnerabilities", edit(("ScanPolicy", "catalyst-infra", "nodes"), lambda d: d["spec"]["profiles"].remove("vulnerability"))),
        ("R9", "the rematch schedule is not passed", edit(("Deployment", NS, OPS), lambda d: container(d)["command"].remove("--rematch-schedule=30 3 * * *"))),
        ("R15", "the database repository is not passed", changed(db=copy.deepcopy(r["on"]))),
        ("R14", "the switched-off defaults still render", changed(nodefaults=copy.deepcopy(r["on"]))),
    ]
    bad = 0
    for rule, what, case in cases:
        got = check(case)
        if any(f.startswith(rule + ":") for f in got):
            print(f"ok   {rule}: fails when {what}")
        else:
            print(f"FAIL {rule}: did not fail when {what}; got {got}")
            bad += 1
    if bad:
        return 1
    print(f"self-test passed: {len(cases)} cases")
    return 0


r = load()
if mode == "self-test":
    sys.exit(self_test(r))
fails = check(r)
for f in fails:
    print("FAIL " + f)
if fails:
    sys.exit(1)
print(f"render contract: {len(r['on'])} objects switched on; R1 to R15 hold")
PY
