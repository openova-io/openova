#!/usr/bin/env bash
# bp-crossplane-claims: the NodePool definition (templates/xrds/nodepool.yaml)
# judged by a Kubernetes API server.
#
# Render case (helm and yq, no cluster):
#   1. tests/xrd-crd.yq derives the CustomResourceDefinition from the
#      rendered definition: nodepools.compose.openova.io, namespaced, with
#      metadata.name at most 20 characters (the module's pool_name), and the
#      bounds of spec are the definition's: flavor and replicas required;
#      zone, flavor, label values and taint values at most 63; flavor at least
#      1; replicas, minReplicas and maxReplicas integers from 0 to 100, the two
#      bounds not required; at most 32 labels and 16 taints;
#      taints a list map keyed by key and effect whose items require both;
#      taint keys at most 317; the three effects. The pattern of flavor
#      accepts the sizes of every pack, also a family with a dash
#      (m7i-flex.large) and the flavor of every NodePool fixture, and
#      refuses a name with a path, shell or interpolation character.
#
# With --apiserver as the second argument it installs that CRD on a
# throwaway API server, reached with the command in $KUBECTL (default
# kubectl; .github/workflows/intent-lock-apiserver.yaml sets it to a kubectl
# inside a k3s container and runs this in the check "intent lock on a real
# API server"). Files go to it on standard input. Any case that does not
# hold exits 1, which fails that check.
#   2. The API server accepts the CRD and reports it Established: the cost of
#      every rule fits its budget.
#   3. A pool that gives only flavor and replicas 0 is created with zone "",
#      labels {} and taints []; a pool with node.kubernetes.io/ and
#      kubelet.kubernetes.io/ labels, two taints of one key and different
#      effects and a PreferNoSchedule taint is created, and its taint without
#      a value has value "". A pool of a size with a dash is created.
#   4. Each create of the table below breaks one rule of the definition and is
#      refused with that rule's sentence: one row per rule, in the order of
#      the definition. A row that is created, or refused for another reason,
#      fails the case.
#   5. On update replicas changes, up to 100; a change of zone, flavor, labels
#      or taints is refused with the sentence that a pool has no rollout.
#   6. A pool with minReplicas and maxReplicas is created and its bounds
#      change; a pool cannot take bounds after its creation nor lose them.
#
# Usage: bash tests/nodepool-apiserver.sh [CHART_DIR] [--apiserver]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
"$CHART_DIR/../../../scripts/helm-dep.sh" build --skip-refresh "$CHART_DIR" > /dev/null
MODE="${2:-}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
cd "$CHART_DIR"

echo "[nodepool-apiserver] case 1: the CRD derived from the definition"
helm template crossplane-claims . --show-only templates/xrds/nodepool.yaml | yq --from-file tests/xrd-crd.yq > "$TMP/crd.yaml"
got="$(yq '[.metadata.name, .spec.scope, .spec.versions[0].schema.openAPIV3Schema.properties.metadata.properties.name.maxLength] | join(" ")' "$TMP/crd.yaml")"
[ "$got" = "nodepools.compose.openova.io Namespaced 20" ] || fail "the derived CRD is '$got', want 'nodepools.compose.openova.io Namespaced 20'"
got="$(yq '.spec.versions[0].schema.openAPIV3Schema.properties.spec | [
  (.required | join(",")), .properties.zone.maxLength,
  .properties.flavor.minLength, .properties.flavor.maxLength,
  .properties.replicas.type, .properties.replicas.minimum, .properties.replicas.maximum,
  .properties.minReplicas.type, .properties.minReplicas.minimum, .properties.minReplicas.maximum,
  .properties.maxReplicas.type, .properties.maxReplicas.minimum, .properties.maxReplicas.maximum,
  .properties.labels.maxProperties, .properties.labels.additionalProperties.maxLength,
  .properties.taints.maxItems, .properties.taints."x-kubernetes-list-type",
  (.properties.taints."x-kubernetes-list-map-keys" | join(",")),
  (.properties.taints.items.required | join(",")),
  .properties.taints.items.properties.key.maxLength,
  .properties.taints.items.properties.value.maxLength,
  (.properties.taints.items.properties.effect.enum | join(","))] | join(" ")' "$TMP/crd.yaml")"
want="flavor,replicas 63 1 63 integer 0 100 integer 0 100 integer 0 100 32 63 16 map key,effect key,effect 317 63 NoSchedule,PreferNoSchedule,NoExecute"
[ "$got" = "$want" ] || fail "the bounds of spec are '$got', want '$want'"
# flavor_matches NAME: whether the definition's pattern of flavor accepts NAME.
# yq and the API server judge a pattern by the same syntax (Go's regexp).
flavor_matches() {
  FLAVOR="$1" yq '.spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.flavor.pattern as $p | strenv(FLAVOR) | test($p)' "$TMP/crd.yaml"
}
for f in m7i-flex.large c7i-flex.large m7i.xlarge m7n.xlarge.8 small medium; do
  [ "$(flavor_matches "$f")" = true ] || fail "the pattern of flavor refuses '$f'"
done
# shellcheck disable=SC2016 # the interpolations are the text under test
for f in M7i-flex.large m7i_flex.large m7i/flex.large ../m7i.large 'm7i flex.large' 'm7i;x.large' '${x}.large' '$(x).large' m7i..large -m7i.large m7i-flex; do
  [ "$(flavor_matches "$f")" = false ] || fail "the pattern of flavor accepts '$f'"
done
for file in tests/fixtures/nodepool-*sample.yaml; do
  f="$(yq '.spec.flavor' "$file")"
  [ "$(flavor_matches "$f")" = true ] || fail "the pattern of flavor refuses '$f' of $file"
done
echo "  PASS"

[ "$MODE" = "--apiserver" ] || { echo "[nodepool-apiserver] render case passed; the API-server cases run with --apiserver"; exit 0; }

read -r -a KUBE <<<"${KUBECTL:-kubectl}"
k() { "${KUBE[@]}" "$@"; }
NS=nodepool-test
# pool NAME SPEC: one NodePool as JSON with the given spec object.
pool() { printf '{"apiVersion":"compose.openova.io/v1alpha1","kind":"NodePool","metadata":{"name":"%s","namespace":"%s"},"spec":%s}\n' "$1" "$NS" "$2"; }
# refused NAME SPEC TEXT: the create is refused and the answer holds TEXT.
refused() {
  local out
  if out="$(pool "$1" "$2" | k create -f - 2>&1)"; then fail "$1 was created: $2"; fi
  grep -qF -- "$3" <<<"$out" || fail "$1 was refused without '$3': $out"
}
# changed NAME PATCH TEXT: the merge patch is refused and the answer holds TEXT.
changed() {
  local out
  if out="$(k -n "$NS" patch nodepools.compose.openova.io "$1" --type merge -p "$2" 2>&1)"; then fail "the patch $2 of $1 was admitted"; fi
  grep -qF -- "$3" <<<"$out" || fail "the patch $2 of $1 was refused without '$3': $out"
}

echo "[nodepool-apiserver] case 2: the API server accepts the CRD"
k apply --server-side -f - < "$TMP/crd.yaml"
k wait --for=condition=Established crd/nodepools.compose.openova.io --timeout=60s
k create namespace "$NS" --dry-run=client -o yaml | k apply -f -
echo "  PASS"

echo "[nodepool-apiserver] case 3: pools that keep the rules are created"
pool plain '{"flavor":"small","replicas":0}' | k create -f -
got="$(k -n "$NS" get nodepools.compose.openova.io plain -o jsonpath='{.spec}')"
want='{"flavor":"small","labels":{},"replicas":0,"taints":[],"zone":""}'
[ "$got" = "$want" ] || fail "the pool that gives no zone, labels or taints is '$got', want '$want'"
pool gpu-a '{"flavor":"m7n.xlarge.8","replicas":2,"zone":"me-east-215a","labels":{"node.kubernetes.io/pool-class":"gpu","kubelet.kubernetes.io/pool-class":"gpu","workload.example.org/class":"gpu"},"taints":[{"key":"workload.example.org/class","value":"gpu","effect":"NoSchedule"},{"key":"workload.example.org/class","effect":"NoExecute"},{"key":"dedicated","effect":"PreferNoSchedule"}]}' | k create -f -
got="$(k -n "$NS" get nodepools.compose.openova.io gpu-a -o jsonpath='{.spec.taints[1]}')"
want='{"effect":"NoExecute","key":"workload.example.org/class","value":""}'
[ "$got" = "$want" ] || fail "the taint without a value is '$got', want '$want'"
pool flex-a '{"flavor":"m7i-flex.large","replicas":0}' | k create -f -
echo "  PASS"

echo "[nodepool-apiserver] case 4: creates that break a rule are refused"
# rep CHAR N: CHAR, N times.
rep() { printf "%${2}s" "" | tr ' ' "$1"; }
# A key of label-key shape, 318 characters: one over the 317 of a prefix of
# 253, the slash and a name of 63.
LONG_KEY="$(rep a 254)/$(rep b 63)"
LABELS="$(for i in $(seq 33); do printf '"l%d":"x",' "$i"; done)"
TAINTS="$(for i in $(seq 17); do printf '{"key":"t%d","effect":"NoSchedule"},' "$i"; done)"
# One row per rule of the definition, in its order; each row breaks that rule
# and no other.
refused abcdefghijklmnopqrstu '{"flavor":"small","replicas":1}' "metadata.name: Too long"
refused no-flavor '{"replicas":1}' "spec.flavor: Required value"
refused no-replicas '{"flavor":"small"}' "spec.replicas: Required value"
refused long-zone "{\"flavor\":\"small\",\"replicas\":1,\"zone\":\"$(rep a 64)\"}" "spec.zone: Too long"
refused bad-zone '{"flavor":"small","replicas":1,"zone":"me east"}' "spec.zone in body should match"
refused empty-flavor '{"flavor":"","replicas":1}' "spec.flavor in body should be at least 1 chars long"
refused long-flavor "{\"flavor\":\"a.$(rep a 62)\",\"replicas\":1}" "spec.flavor: Too long"
refused capital '{"flavor":"Small","replicas":1}' "spec.flavor in body should match"
refused underscore '{"flavor":"m7i_flex.large","replicas":1}' "spec.flavor in body should match"
refused path '{"flavor":"../m7i.large","replicas":1}' "spec.flavor in body should match"
refused interp-flavor '{"flavor":"${x}.large","replicas":1}' "spec.flavor in body should match"
refused no-size '{"flavor":"m7i-flex","replicas":1}' "spec.flavor in body should match"
refused fraction '{"flavor":"small","replicas":1.5}' "spec.replicas in body must be of type integer"
refused negative '{"flavor":"small","replicas":-1}' "spec.replicas in body should be greater than or equal to 0"
refused over-max '{"flavor":"small","replicas":101}' "spec.replicas in body should be less than or equal to 100"
refused min-alone '{"flavor":"m7i.xlarge","replicas":1,"minReplicas":1}' "minReplicas and maxReplicas are given together"
refused max-alone '{"flavor":"m7i.xlarge","replicas":1,"maxReplicas":2}' "minReplicas and maxReplicas are given together"
refused below-min '{"flavor":"m7i.xlarge","replicas":1,"minReplicas":2,"maxReplicas":3}' "replicas must lie between minReplicas and maxReplicas"
refused above-max '{"flavor":"m7i.xlarge","replicas":4,"minReplicas":2,"maxReplicas":3}' "replicas must lie between minReplicas and maxReplicas"
refused bounds-small '{"flavor":"small","replicas":1,"minReplicas":1,"maxReplicas":2}' "not offered for the flavors small and medium"
refused bounds-medium '{"flavor":"medium","replicas":1,"minReplicas":1,"maxReplicas":2}' "not offered for the flavors small and medium"
pool bounds-three '{"flavor":"m7n.xlarge.8","replicas":1,"minReplicas":1,"maxReplicas":2}' | k create -f - || fail "a pool with bounds and a flavor of three parts was refused"
refused max-over '{"flavor":"m7i.xlarge","replicas":1,"minReplicas":1,"maxReplicas":101}' "spec.maxReplicas in body should be less than or equal to 100"
refused min-negative '{"flavor":"m7i.xlarge","replicas":1,"minReplicas":-1,"maxReplicas":2}' "spec.minReplicas in body should be greater than or equal to 0"
refused many-labels "{\"flavor\":\"small\",\"replicas\":1,\"labels\":{${LABELS%,}}}" "spec.labels: Too many"
refused long-label-value "{\"flavor\":\"small\",\"replicas\":1,\"labels\":{\"a\":\"$(rep a 64)\"}}" "spec.labels.a: Too long"
# The Composition hands labels and taints to OpenTofu as JSON in a -var, which
# OpenTofu reads as HCL: no key or value may open an interpolation.
refused interp-label '{"flavor":"small","replicas":1,"labels":{"a":"${x}"}}' "spec.labels.a in body should match"
refused bad-key '{"flavor":"small","replicas":1,"labels":{"a/b/c":"x"}}' "every key of labels must be a label key"
refused interp-key '{"flavor":"small","replicas":1,"labels":{"${x}":"x"}}' "every key of labels must be a label key"
refused long-key "{\"flavor\":\"small\",\"replicas\":1,\"labels\":{\"$LONG_KEY\":\"x\"}}" "every key of labels must be a label key"
refused reserved-pool '{"flavor":"small","replicas":1,"labels":{"catalyst.openova.io/pool":"x"}}' "labels must not set catalyst.openova.io/pool"
refused reserved-role '{"flavor":"small","replicas":1,"labels":{"catalyst.openova.io/role":"x"}}' "labels must not set catalyst.openova.io/pool"
refused reserved-provider '{"flavor":"small","replicas":1,"labels":{"catalyst.openova.io/provider":"x"}}' "labels must not set catalyst.openova.io/pool"
refused reserved-region '{"flavor":"small","replicas":1,"labels":{"openova.io/region":"x"}}' "labels must not set catalyst.openova.io/pool"
refused kube-key '{"flavor":"small","replicas":1,"labels":{"node-role.kubernetes.io/worker":"x"}}' "labels must not set a key of the kubernetes.io or k8s.io namespaces"
refused kube-bare '{"flavor":"small","replicas":1,"labels":{"kubernetes.io/hostname":"x"}}' "labels must not set a key of the kubernetes.io or k8s.io namespaces"
refused k8s-key '{"flavor":"small","replicas":1,"labels":{"example.k8s.io/x":"x"}}' "labels must not set a key of the kubernetes.io or k8s.io namespaces"
refused many-taints "{\"flavor\":\"small\",\"replicas\":1,\"taints\":[${TAINTS%,}]}" "spec.taints: Too many"
refused dup '{"flavor":"small","replicas":1,"taints":[{"key":"a","effect":"NoSchedule"},{"key":"a","value":"b","effect":"NoSchedule"}]}' 'spec.taints[1]: Duplicate value'
refused no-key '{"flavor":"small","replicas":1,"taints":[{"effect":"NoSchedule"}]}' "spec.taints[0].key: Required value"
refused no-effect '{"flavor":"small","replicas":1,"taints":[{"key":"a"}]}' "spec.taints[0].effect: Required value"
refused long-taint-key "{\"flavor\":\"small\",\"replicas\":1,\"taints\":[{\"key\":\"$LONG_KEY\",\"effect\":\"NoSchedule\"}]}" "spec.taints[0].key: Too long"
refused interp-taint-key '{"flavor":"small","replicas":1,"taints":[{"key":"${x}","effect":"NoSchedule"}]}' "spec.taints[0].key in body should match"
refused long-taint-value "{\"flavor\":\"small\",\"replicas\":1,\"taints\":[{\"key\":\"a\",\"value\":\"$(rep a 64)\",\"effect\":\"NoSchedule\"}]}" "spec.taints[0].value: Too long"
refused interp-taint '{"flavor":"small","replicas":1,"taints":[{"key":"a","value":"%{x}","effect":"NoSchedule"}]}' "spec.taints[0].value in body should match"
refused effect '{"flavor":"small","replicas":1,"taints":[{"key":"a","effect":"Never"}]}' "spec.taints[0].effect: Unsupported value"
echo "  PASS"

echo "[nodepool-apiserver] case 5: only replicas changes"
k -n "$NS" patch nodepools.compose.openova.io gpu-a --type merge -p '{"spec":{"replicas":100}}'
[ "$(k -n "$NS" get nodepools.compose.openova.io gpu-a -o jsonpath='{.spec.replicas}')" = 100 ] || fail "replicas did not change to 100"
changed gpu-a '{"spec":{"zone":"me-east-215b"}}' "zone is fixed at creation"
changed gpu-a '{"spec":{"flavor":"m7n.2xlarge.8"}}' "flavor is fixed at creation"
changed gpu-a '{"spec":{"labels":{"extra":"x"}}}' "labels are fixed at creation"
changed gpu-a '{"spec":{"taints":[{"key":"workload.example.org/class","value":"gpu","effect":"NoSchedule"}]}}' "taints are fixed at creation"
changed gpu-a '{"spec":{"minReplicas":1,"maxReplicas":100}}' "a pool with a fixed number of nodes cannot take bounds"
changed flex-a '{"spec":{"minReplicas":0,"maxReplicas":2}}' "a pool with a fixed number of nodes cannot take bounds"
echo "  PASS"

echo "[nodepool-apiserver] case 6: the bounds of a pool change, having them does not"
pool scaled '{"flavor":"m7i.xlarge","replicas":1,"minReplicas":1,"maxReplicas":2}' | k create -f -
k -n "$NS" patch nodepools.compose.openova.io scaled --type merge -p '{"spec":{"replicas":0,"minReplicas":0,"maxReplicas":0}}'
[ "$(k -n "$NS" get nodepools.compose.openova.io scaled -o jsonpath='{.spec.maxReplicas}')" = 0 ] || fail "maxReplicas did not change to 0"
changed scaled '{"spec":{"minReplicas":null,"maxReplicas":null}}' "a pool with a fixed number of nodes cannot take bounds"
echo "  PASS"
echo "[nodepool-apiserver] all cases passed"
