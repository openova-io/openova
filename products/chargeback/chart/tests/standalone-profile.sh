#!/usr/bin/env bash
# bp-chargeback — the stand-alone profile (README "Standalone installation"):
# the chart rendered with chart/values-standalone.yaml ALONE, the one source of
# the profile, must carry no trace of the Catalyst platform anywhere in the
# result, must carry the file's values by value into the objects that use them,
# and the README's table must name exactly the file's keys.
#
# The scan below proves it can fail: one loop injects each token into a copy of
# the render, split by a line break, and expects the scan to name it; the API
# group and cluster-scoped RBAC cases are injected the same way. Three
# counter-renders (the adapter on, a bus address, the Sovereign's Gateway) must
# each be found by the scan.
#
# The API port must admit the Gateway alone. That check fails on a
# counter-render with the `cluster` entity on, on one with the Gateway entity
# off (then no ingress policy renders and Cilium admits every pod), and on a
# copy of the render with a rule that names no caller.
#
# The engine still needs a secret store of the OpenBao kind: the file names its
# address, and the checks assert that every consumer reads that address.
#
# Usage: tests/standalone-profile.sh [chart_dir]
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../../../.." && pwd)"
chart_dir="$(cd "${1:-$here/..}" && pwd)"
values="$chart_dir/values-standalone.yaml"
readme="$repo/products/chargeback/README.md"
helm="${HELM_BIN:-helm}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
[ -f "$values" ] || fail "no values file $values"
[ -f "$readme" ] || fail "no README $readme"

# ── Dependencies: every one in Chart.yaml, at its version ──────────────────────
deps_missing() { # prints each dependency whose archive is not in charts/
  local name version
  while read -r name version; do
    [ -f "$chart_dir/charts/$name-$version.tgz" ] || echo "$name-$version"
  done < <(yq '.dependencies[] | .name + " " + .version' "$chart_dir/Chart.yaml")
}
[ "$(yq '.dependencies | length' "$chart_dir/Chart.yaml")" -gt 0 ] || fail "Chart.yaml lists no dependency"
if [ -n "$(deps_missing)" ]; then
  had_lock=0; [ ! -e "$chart_dir/Chart.lock" ] || had_lock=1
  HELM_BIN="$helm" bash "$repo/scripts/helm-dep.sh" build "$chart_dir" >/dev/null || fail "could not resolve the dependencies of $chart_dir"
  [ "$had_lock" = 1 ] || rm -f "$chart_dir/Chart.lock"
  missing="$(deps_missing)"
  [ -z "$missing" ] || fail "the dependency build left out: $(tr '\n' ' ' <<<"$missing")"
fi

# ── Render with the file alone ─────────────────────────────────────────────────
# The capabilities a cluster without the platform still has: CloudNativePG
# (the engine's database), Cilium (its network policies) and the Gateway API.
caps=(--api-versions postgresql.cnpg.io/v1 --api-versions cilium.io/v2 --api-versions gateway.networking.k8s.io/v1)
render() { # out-file, helm args...
  local out="$1"; shift
  "$helm" template chargeback "$chart_dir" --namespace chargeback "${caps[@]}" "$@" > "$out" \
    || fail "the chart does not render: helm template $*"
}
render "$TMP/standalone.yaml" -f "$values"

# ── The scan ───────────────────────────────────────────────────────────────────
# Names of the platform: its namespaces, its bus, its storefront, its registry
# and pull Secret, its Gateway and its sign-in gate. Matched without regard to
# case in the render with ALL whitespace removed, so a line break (a folded
# value, a wrapped comment) cannot hide one; the HTTPRoute's Gateway is added
# as namespace/name, the form a parentRef never spells on one line.
tokens=(org-services org-billing catalyst-system flux-system nats-system 'nats://' NATS_URL marketplace
  harbor.openova.io ghcr-pull kube-system/cilium-gateway cilium-gateway oidc-gate)

scan() { # rendered-file -> one line per trace of the platform; nothing when none
  local f="$1" flat tok rbac
  flat="$( { cat "$f"; yq ea 'select(.kind == "HTTPRoute") | .spec.parentRefs[]? | (.namespace // "") + "/" + .name' "$f"; } | tr -d '[:space:]')"
  for tok in "${tokens[@]}"; do
    if grep -qiF -- "$tok" <<<"$flat"; then echo "names $tok"; fi
  done
  # An API group of the platform, in an object's apiVersion or in an RBAC or
  # reference field. The engine defines no API group of its own, so every
  # openova.io group is the platform's. Label and annotation KEYS under
  # catalyst.openova.io and secrets.openova.io are no API group and are not read.
  yq -N '.. | select(tag == "!!map") | (.apiVersion, .apiGroup, .group, .apiGroups[]?) | select(tag == "!!str") | select(test("openova\\.io(/|$)")) | "API group " + .' "$f"
  rbac="$(yq ea '[select(.kind == "ClusterRole" or .kind == "ClusterRoleBinding") | .kind + "/" + .metadata.name] | join(",")' "$f")"
  if [ -n "$rbac" ]; then echo "cluster-scoped RBAC $rbac"; fi
}

# expect_found file, line: the scan of file must print exactly that line.
expect_found() {
  grep -qxF -- "$2" <<<"$(scan "$1")" || fail "the scan does not see '$2' in $(basename "$1"): $(scan "$1" | tr '\n' ';')"
}

found="$(scan "$TMP/standalone.yaml")"
[ -z "$found" ] || fail "the stand-alone render carries the platform: $(tr '\n' ';' <<<"$found")"

# The scan can fail on every token: a copy of the render with the token split
# by a line break inside an annotation of the engine's Deployment (mid-render).
inject() { # out-file, annotation value
  V="$2" yq '(select(.kind == "Deployment" and .metadata.name == "chargeback") | .metadata.annotations.injected) = strenv(V)' \
    "$TMP/standalone.yaml" > "$1"
}
inject "$TMP/control.yaml" $'harmless\nvalue'
[ -z "$(scan "$TMP/control.yaml")" ] || fail "the scan flags an injected value that names nothing: $(scan "$TMP/control.yaml" | tr '\n' ';')"
grep -q '^ *injected: |' "$TMP/control.yaml" || fail "the injection does not write a block value across lines"
for tok in "${tokens[@]}"; do
  half=$(( ${#tok} / 2 ))
  inject "$TMP/token.yaml" "see ${tok:0:half}"$'\n'"${tok:half}"
  expect_found "$TMP/token.yaml" "names $tok"
  echo "scan fails on: $tok"
done
{ cat "$TMP/standalone.yaml"; printf -- '---\napiVersion: orgs.openova.io/v1alpha1\nkind: Organization\nmetadata:\n  name: injected\n'; } > "$TMP/group.yaml"
expect_found "$TMP/group.yaml" "API group orgs.openova.io/v1alpha1"
echo "scan fails on: an openova.io apiVersion"
{ cat "$TMP/standalone.yaml"; printf -- '---\napiVersion: rbac.authorization.k8s.io/v1\nkind: Role\nmetadata:\n  name: injected\nrules:\n  - apiGroups: ["compose.openova.io"]\n    resources: ["virtualmachines"]\n    verbs: ["get"]\n'; } > "$TMP/rules.yaml"
expect_found "$TMP/rules.yaml" "API group compose.openova.io"
echo "scan fails on: an openova.io group in RBAC rules"
{ cat "$TMP/standalone.yaml"; printf -- '---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: injected\nrules: []\n'; } > "$TMP/clusterrole.yaml"
expect_found "$TMP/clusterrole.yaml" "cluster-scoped RBAC ClusterRole/injected"
echo "scan fails on: a ClusterRole"

# ── The file's values reach the objects that use them ──────────────────────────
val() { yq "$1" "$values"; }
pod='select(.kind == "Deployment" and .metadata.name == "chargeback") | .spec.template.spec'
env_of() { # rendered-file, env name -> value ("" when absent)
  yq ea "$pod | .containers[] | select(.name == \"chargeback\") | .env[] | select(.name == \"$2\") | .value" "$1"
}
same() { # what, got, want
  [ "$2" = "$3" ] || fail "$1 is '$2', want '$3'"
}
s="$TMP/standalone.yaml"
same "the engine's Deployment" "$(yq ea 'select(.kind == "Deployment" and .metadata.name == "chargeback") | .metadata.name' "$s")" chargeback

# The profile itself: fixed by this test, not only copied from the file.
same "config.profile in the file" "$(val .config.profile)" operator-central
same "config.defaultOffer in the file" "$(val .config.defaultOffer)" false
same "adapter.enabled in the file" "$(val .adapter.enabled)" false
same "enforcement.transport in the file" "$(val .enforcement.transport)" none
same "adapter.billingHook.walletProvider in the file" "$(val .adapter.billingHook.walletProvider)" internal
same "generatedSecrets.app-encryption-key.sharedAcrossRegions in the file" "$(val '.generatedSecrets["app-encryption-key"].sharedAcrossRegions')" false
same PROFILE "$(env_of "$s" PROFILE)" operator-central
same DEFAULT_OFFER "$(env_of "$s" DEFAULT_OFFER)" false
same ENFORCEMENT_TRANSPORT "$(env_of "$s" ENFORCEMENT_TRANSPORT)" none
same WALLET_PROVIDER "$(env_of "$s" WALLET_PROVIDER)" internal
same "ADAPTER_ENABLED (absent with the adapter off)" "$(env_of "$s" ADAPTER_ENABLED)" ""
same "NATS_URL (absent with no bus)" "$(env_of "$s" NATS_URL)" ""
same "the pod's automountServiceAccountToken" "$(yq ea "$pod | .automountServiceAccountToken" "$s")" false

# The installer's values.
same PUBLIC_URL "$(env_of "$s" PUBLIC_URL)" "$(val .config.publicUrl)"
same OPERATOR_EMAILS "$(env_of "$s" OPERATOR_EMAILS)" "$(val .config.operatorEmails)"
same CLOUD_API_ENDPOINT_TEMPLATE "$(env_of "$s" CLOUD_API_ENDPOINT_TEMPLATE)" "$(val .config.cloudApiEndpointTemplate)"
same "the engine's mail relay Secret" "$(yq ea "$pod | .containers[] | select(.name == \"chargeback\") | .envFrom[0].secretRef.name" "$s")" "$(val .smtp.existingSecret)"
same "the pod's image pull Secret" "$(yq ea "$pod | [.imagePullSecrets[].name] | join(\",\")" "$s")" "$(val '[.imagePullSecrets[].name] | join(",")')"
same "the HTTPRoute's hostname and Gateway" \
  "$(yq ea 'select(.kind == "HTTPRoute") | .spec.hostnames[0] + " " + .spec.parentRefs[0].namespace + "/" + .spec.parentRefs[0].name' "$s")" \
  "$(val '.httpRoute.hostnames[0] + " " + .httpRoute.parentRef.namespace + "/" + .httpRoute.parentRef.name')"

# The database: the image the file sets, for the Cluster and the init container.
db_image="$(val .cnpg.cluster.imageName)"
same "the CNPG Cluster's apiVersion" "$(yq ea 'select(.kind == "Cluster") | .apiVersion' "$s")" postgresql.cnpg.io/v1
same "the CNPG Cluster's image" "$(yq ea 'select(.kind == "Cluster") | .spec.imageName' "$s")" "$db_image"
same "the init container's image" "$(yq ea "$pod | .initContainers[] | select(.name == \"wait-for-database\") | .image" "$s")" "$db_image"

# The secret store: every consumer reads the file's address, and peer trust is off.
bao="$(val .openova.secrets.openbaoAddress)"
job='select(.kind == "Job" and .metadata.labels."app.kubernetes.io/name" == '
same OPENBAO_ADDR "$(env_of "$s" OPENBAO_ADDR)" "$bao"
same "the SecretProviderClass's address and role" \
  "$(yq ea 'select(.kind == "SecretProviderClass") | .spec.parameters.openbaoAddress + " " + .spec.parameters.roleName' "$s")" "$bao workload"
same "BAO_ADDR of the two Jobs" "$(yq ea '[select(.kind == "Job") | .spec.template.spec.containers[].env[]? | select(.name == "BAO_ADDR") | .value] | unique | join(",")' "$s")" "$bao"
same "the birth Job's image" "$(yq ea "[$job\"secrets-birth\") | .spec.template.spec.containers[].image] | unique | join(\",\")" "$s")" "$(val .openova.secrets.birthImage)"
same "the binder Job's image" "$(yq ea "[$job\"openbao-db-binder\") | .spec.template.spec.containers[].image] | unique | join(\",\")" "$s")" "$(val .openova.secrets.dbBinderImage)"
same "the birth Job's PEERS (peer trust off)" "$(yq ea "$job\"secrets-birth\") | .spec.template.spec.containers[].env[] | select(.name == \"PEERS\") | \"[\" + .value + \"]\"" "$s")" "[]"
same "the namespace the egress policy opens port 8200 to" \
  "$(yq ea '[select(.kind == "CiliumNetworkPolicy") | .spec.egress[]? | select(.toPorts[]?.ports[]?.port == "8200") | .toEndpoints[]?.matchLabels."k8s:io.kubernetes.pod.namespace"] | unique | join(",")' "$s")" \
  "$(val .openova.secrets.openbaoNamespace)"

# ── The API port admits the Gateway alone ──────────────────────────────────────
# The ingress policy must exist, and every rule of it on the API port (a rule
# with no port is on every port) must name its callers: no entity but `ingress`
# (Cilium's Gateway proxy), no rule without an endpoint or entity selector, and
# no endpoint selector that selects every pod.
api_port="$(yq ea 'select(.kind == "Service" and .metadata.name == "chargeback") | .spec.ports[] | select(.name == "http") | .port' "$s")"
[ -n "$api_port" ] || fail "the engine's Service has no http port"
cnp='select(.kind == "CiliumNetworkPolicy" and .metadata.name == "chargeback-ingress")'
api_open() { # rendered-file -> one line per caller the API port admits beyond the Gateway; nothing when none
  local f="$1" n i j e ports ents eps
  [ -n "$(yq ea -N "$cnp | .metadata.name" "$f")" ] || { echo "no ingress policy"; return 0; }
  # One plain query per rule and per selector: yq misreads a select that
  # combines `//`, `+` and `length` in one expression.
  q() { yq ea -N "$cnp | $1" "$f"; }
  n="$(q '[.spec.ingress[]?] | length')"
  for ((i = 0; i < n; i++)); do
    ports="$(q "[.spec.ingress[$i].toPorts[]?.ports[]?.port | tostring] | join(\" \")")"
    [ -z "$ports" ] || [[ " $ports " == *" $api_port "* ]] || continue
    while read -r e; do
      [ -z "$e" ] || [ "$e" = ingress ] || echo "entity $e"
    done <<<"$(q ".spec.ingress[$i].fromEntities[]?")"
    ents="$(q "[.spec.ingress[$i].fromEntities[]?] | length")"
    eps="$(q "[.spec.ingress[$i].fromEndpoints[]?] | length")"
    [ "$ents" != 0 ] || [ "$eps" != 0 ] || echo "a rule without a selector"
    for ((j = 0; j < eps; j++)); do
      [ "$(q "[.spec.ingress[$i].fromEndpoints[$j].matchLabels[]?] | length")" != 0 ] ||
        [ "$(q "[.spec.ingress[$i].fromEndpoints[$j].matchExpressions[]?] | length")" != 0 ] ||
        echo "an endpoint selector of every pod"
    done
  done
}
expect_open() { # file, line: the policy check of file must print that line
  grep -qxF -- "$2" <<<"$(api_open "$1")" || fail "the policy check does not see '$2' in $(basename "$1"): $(api_open "$1" | tr '\n' ';')"
}
open="$(api_open "$s")"
[ -z "$open" ] || fail "the stand-alone ingress policy admits more than the Gateway at port $api_port: $(tr '\n' ';' <<<"$open")"
same "the entities the ingress policy admits" "$(yq ea -N "[$cnp | .spec.ingress[].fromEntities[]?] | join(\",\")" "$s")" ingress
P="$api_port" yq "($cnp | .spec.ingress) += [{\"toPorts\": [{\"ports\": [{\"port\": strenv(P), \"protocol\": \"TCP\"}]}]}]" "$s" > "$TMP/open.yaml"
expect_open "$TMP/open.yaml" "a rule without a selector"
echo "the API port $api_port admits: fromEntities [ingress]"

# ── The README's table names exactly the file's keys ───────────────────────────
yq '.. | select(tag != "!!map") | path | select(all_c(tag == "!!str")) | join(".")' "$values" | sort > "$TMP/file-keys"
# The backticks are the README's code marks, matched literally (no expansion).
# shellcheck disable=SC2016
awk '/^## Standalone installation/ {s = 1; next} /^## / {s = 0} s' "$readme" \
  | sed -n 's/^| `\([^`]*\)` |.*/\1/p' | sort > "$TMP/readme-keys"
[ -s "$TMP/file-keys" ] || fail "no key read from $values"
diff "$TMP/file-keys" "$TMP/readme-keys" > "$TMP/keys.diff" \
  || fail "the README's stand-alone table and $(basename "$values") name different keys (< file only, > README only): $(tr '\n' ' ' < "$TMP/keys.diff")"

# ── Counter-renders: the scan finds the platform where it is ───────────────────
render "$TMP/adapter.yaml" -f "$values" --set adapter.enabled=true
same "ADAPTER_ENABLED with the adapter on" "$(env_of "$TMP/adapter.yaml" ADAPTER_ENABLED)" true
same "automountServiceAccountToken with the adapter on" "$(yq ea "$pod | .automountServiceAccountToken" "$TMP/adapter.yaml")" true
expect_found "$TMP/adapter.yaml" "API group orgs.openova.io"
grep -q '^cluster-scoped RBAC ClusterRole/' <<<"$(scan "$TMP/adapter.yaml")" || fail "the scan does not see the adapter's ClusterRole"
render "$TMP/bus.yaml" -f "$values" --set nats.url=nats://bus.example.test:4222
expect_found "$TMP/bus.yaml" "names NATS_URL"
render "$TMP/gateway.yaml" -f "$values" --set httpRoute.parentRef.name=cilium-gateway --set httpRoute.parentRef.namespace=kube-system
expect_found "$TMP/gateway.yaml" "names kube-system/cilium-gateway"
render "$TMP/cluster.yaml" -f "$values" --set networkPolicy.ingress.allowClusterEntity=true
expect_open "$TMP/cluster.yaml" "entity cluster"
echo "the policy check fails on: allowClusterEntity=true (entity cluster)"
render "$TMP/nopolicy.yaml" -f "$values" --set networkPolicy.ingress.allowGatewayEntity=false
expect_open "$TMP/nopolicy.yaml" "no ingress policy"

echo "PASS: chargeback renders for the standalone option (operator-central, adapter off) from values-standalone.yaml alone, with no trace of the Catalyst platform; $(wc -l < "$TMP/file-keys") keys match the README"
