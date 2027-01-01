#!/usr/bin/env bash
# bp-reflector: the copier's rights, lists and times (SOV-737).
#
#   R1  the render has one ClusterRole. It gives exactly the verbs the copier
#       sends, and it is bound to the account of the Deployment alone;
#   R2  the rules copier-own-copies and copier-mark refuse (Deny, Fail) and
#       name that account. What they judge is evaluated in
#       core/cmd/cert-manager-dynadot-webhook/remotekeyscope;
#   R3  the vendored chart's role, every verb on every Secret, cannot be
#       switched on again beside it;
#   L1  no first-boot Secret has a list that names the Secret's own namespace,
#       and its general pattern still names an Organization's namespace;
#   T1  two watch sessions of the copier fit into the time the signup of an
#       Organization waits for its access file.
#
# R1 and R2 are read with the chart's defaults and with the values of slot 05a.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
slot="$repo/clusters/_template/bootstrap-kit/05a-reflector.yaml"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0

# is <what> <got> <want>
is() {
  if [ "$2" = "$3" ]; then
    echo "  ok    $1"
  else
    printf '  FAIL  %s\n        got  %s\n        want %s\n' "$1" "$2" "$3"
    FAIL=1
  fi
}

# rights <name> <rendered file>
rights() {
  local account
  account="$(yq e -N 'select(.kind == "Deployment") | .spec.template.spec.serviceAccountName' "$2")"
  is "R1 $1: the role" \
    "$(yq e -N -o=json -I=0 'select(.kind == "ClusterRole") | .rules' "$2")" \
    '[{"apiGroups":[""],"resources":["configmaps","secrets"],"verbs":["get","list","watch","create","patch","delete"]},{"apiGroups":[""],"resources":["namespaces"],"verbs":["list","watch"]}]'
  is "R1 $1: no role in a namespace" "$(yq e -N 'select(.kind == "Role" or .kind == "RoleBinding") | .metadata.name' "$2")" ""
  is "R1 $1: the role is the account's" \
    "$(yq e -N 'select(.kind == "ClusterRoleBinding") | .roleRef.name + " " + (.subjects[] | .kind + "/" + .namespace + "/" + .name)' "$2")" \
    "$(yq e -N 'select(.kind == "ClusterRole") | .metadata.name' "$2") ServiceAccount/reflector/$account"
  is "R2 $1: the rules fail closed" \
    "$(yq e -N 'select(.kind == "ValidatingAdmissionPolicy") | .metadata.name + " " + .spec.failurePolicy' "$2" | paste -sd, -)" \
    "copier-own-copies Fail,copier-mark Fail"
  is "R2 $1: the rules are bound and refuse" \
    "$(yq e -N 'select(.kind == "ValidatingAdmissionPolicyBinding") | .spec.policyName + " " + (.spec.validationActions | join("+"))' "$2" | paste -sd, -)" \
    "copier-own-copies Deny,copier-mark Deny"
  is "R2 $1: the rules name the account" \
    "$(yq e -N 'select(.kind == "ValidatingAdmissionPolicy") | .spec.matchConditions[].expression' "$2" | grep -o "'system:serviceaccount:[^']*'" | paste -sd, -)" \
    "'system:serviceaccount:reflector:$account','system:serviceaccount:reflector:$account'"
}

"$helm" template reflector "$chart_dir" --namespace reflector > "$tmp/default.yaml"
rights "the chart's defaults" "$tmp/default.yaml"
yq e -N 'select(.kind == "HelmRelease") | .spec.values // {}' "$slot" > "$tmp/slot-values.yaml"
"$helm" template reflector "$chart_dir" --namespace reflector -f "$tmp/slot-values.yaml" > "$tmp/slot.yaml"
rights "the values of slot 05a" "$tmp/slot.yaml"

if "$helm" template reflector "$chart_dir" --namespace reflector --set reflector.rbac.enabled=true > /dev/null 2> "$tmp/err"; then
  is "R3 the vendored role is refused" "rendered" "refused"
else
  is "R3 the vendored role is refused" "$(grep -c 'every verb on every Secret' "$tmp/err")" 1
fi

# names <list> <namespace>: the first entry that names the namespace. An entry
# is a regular expression for the whole name; an empty list names every one.
names() {
  local entry entries
  if [ -z "$1" ]; then echo "(every namespace)"; return; fi
  IFS=, read -ra entries <<< "$1"
  for entry in "${entries[@]}"; do
    if grep -qxP -- "$entry" <<< "$2"; then echo "$entry"; return; fi
  done
}

is "L1 control: a general pattern names flux-system" "$(names 'gitea,[a-z][a-z0-9-]*' flux-system)" "[a-z][a-z0-9-]*"
R=reflector.v1.k8s.emberstack.com
lists=0
for f in "$repo"/clusters/_template/bootstrap-secrets/*.yaml; do
  yq e -N "select(.kind == \"Secret\") | select(.metadata.annotations[\"$R/reflection-auto-enabled\"] == \"true\")
    | [.metadata.namespace, .metadata.name, .metadata.annotations[\"$R/reflection-auto-namespaces\"] // \"\"] | join(\"|\")" "$f" > "$tmp/lists"
  while IFS='|' read -r ns name list; do
    [ -n "$name" ] || continue
    lists=$((lists + 1))
    is "L1 $ns/$name: its list leaves out $ns" "$(names "$list" "$ns")" ""
    if [ "$name" = ghcr-pull ]; then
      is "L1 $ns/$name: its list names an Organization" "$([ -n "$(names "$list" acme)" ] && echo yes)" yes
    fi
  done < "$tmp/lists"
done
is "L1 first-boot lists were read" "$([ "$lists" -ge 4 ] && echo yes)" yes

session="$(yq e -N 'select(.kind == "Deployment") | .spec.template.spec.containers[].env[] | select(.name == "ES_Reflector__Watcher__Timeout") | .value' "$tmp/slot.yaml")"
wait_minutes="$(sed -nE 's/^.*vclusterKubeconfigWaitTimeout += ([0-9]+) \* time\.Minute.*$/\1/p' "$repo/core/services/provisioning/handlers/handlers.go")"
if [[ "$wait_minutes" =~ ^[0-9]+$ ]] && [ $((2 * session)) -lt $((60 * wait_minutes)) ]; then
  echo "  ok    T1 two sessions of $session s fit into the wait of $wait_minutes min"
else
  echo "  FAIL  T1 two sessions of $session s do not fit into the wait of '$wait_minutes' min"
  FAIL=1
fi

[ "$FAIL" = 0 ] || exit 1
echo "[bp-reflector] copier-rights: PASS"
