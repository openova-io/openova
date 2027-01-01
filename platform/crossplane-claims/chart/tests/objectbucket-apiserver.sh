#!/usr/bin/env bash
# bp-crossplane-claims: the ObjectBucket definition
# (templates/xrds/objectbucket.yaml) judged by a Kubernetes API server.
#
# Render case (helm and yq, no cluster):
#   1. tests/xrd-crd.yq derives the CustomResourceDefinition from the
#      rendered definition: objectbuckets.compose.openova.io, namespaced, with
#      metadata.name at most 63 characters (the module's bucket_name), and the
#      bounds of spec are the definition's: binding required and its path
#      required, of the pattern of a binding path; versioning a boolean,
#      default false; retentionDays an integer from 0 to 255, default 0; the
#      one rule across fields, versioning true with retentionDays above 0.
#
# With --apiserver as the second argument it installs that CRD on a
# throwaway API server, reached with the command in $KUBECTL (default
# kubectl; .github/workflows/intent-lock-apiserver.yaml sets it to a kubectl
# inside a k3s container and runs this in the check "intent lock on a real
# API server"). Files go to it on standard input. Any case that does not
# hold exits 1, which fails that check.
#   2. The API server accepts the CRD and reports it Established: the cost of
#      every rule fits its budget.
#   3. A bucket that gives only its binding path is created with versioning
#      false and retentionDays 0; the sample fixture is created as written.
#   4. Each create of the table below breaks one rule of the definition and is
#      refused with that rule's sentence: one row per rule, in the order of
#      the definition. A row that is created, or refused for another reason,
#      fails the case.
#   5. On update every field changes: a new binding path, versioning,
#      retentionDays; an update to versioning true with retentionDays above 0
#      is refused with the rule's sentence.
#
# Usage: bash tests/objectbucket-apiserver.sh [CHART_DIR] [--apiserver]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
"$CHART_DIR/../../../scripts/helm-dep.sh" build --skip-refresh "$CHART_DIR" > /dev/null
MODE="${2:-}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
cd "$CHART_DIR"

echo "[objectbucket-apiserver] case 1: the CRD derived from the definition"
helm template crossplane-claims . --show-only templates/xrds/objectbucket.yaml | yq --from-file tests/xrd-crd.yq > "$TMP/crd.yaml"
got="$(yq '[.metadata.name, .spec.scope, .spec.versions[0].schema.openAPIV3Schema.properties.metadata.properties.name.maxLength] | join(" ")' "$TMP/crd.yaml")"
[ "$got" = "objectbuckets.compose.openova.io Namespaced 63" ] || fail "the derived CRD is '$got', want 'objectbuckets.compose.openova.io Namespaced 63'"
got="$(yq '.spec.versions[0].schema.openAPIV3Schema.properties.spec | [
  (.required | join(",")), (.properties.binding.required | join(",")),
  .properties.binding.properties.path.type,
  .properties.versioning.type, .properties.versioning.default,
  .properties.retentionDays.type, .properties.retentionDays.default,
  .properties.retentionDays.minimum, .properties.retentionDays.maximum,
  (."x-kubernetes-validations" | length), ."x-kubernetes-validations"[0].rule] | join(" ")' "$TMP/crd.yaml")"
want="binding path string boolean false integer 0 0 255 1 !(self.versioning && self.retentionDays > 0)"
[ "$got" = "$want" ] || fail "the bounds of spec are '$got', want '$want'"
got="$(yq '.spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.binding.properties.path.pattern' "$TMP/crd.yaml")"
want='^mounted/data/[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?/(shared|backup)/binding-[a-z][a-z0-9-]{0,30}/e[1-9][0-9]*$'
[ "$got" = "$want" ] || fail "the pattern of the binding path is '$got', want '$want'"
echo "  PASS"

[ "$MODE" = "--apiserver" ] || { echo "[objectbucket-apiserver] render case passed; the API-server cases run with --apiserver"; exit 0; }

read -r -a KUBE <<<"${KUBECTL:-kubectl}"
k() { "${KUBE[@]}" "$@"; }
NS=objectbucket-test
RES=objectbuckets.compose.openova.io
# bucket NAME SPEC: one ObjectBucket as JSON with the given spec object.
bucket() { printf '{"apiVersion":"compose.openova.io/v1alpha1","kind":"ObjectBucket","metadata":{"name":"%s","namespace":"%s"},"spec":%s}\n' "$1" "$NS" "$2"; }
# refused NAME SPEC TEXT: the create is refused and the answer holds TEXT.
refused() {
  local out
  if out="$(bucket "$1" "$2" | k create -f - 2>&1)"; then fail "$1 was created: $2"; fi
  grep -qF -- "$3" <<<"$out" || fail "$1 was refused without '$3': $out"
}
# changed NAME PATCH TEXT: the merge patch is refused and the answer holds TEXT.
changed() {
  local out
  if out="$(k -n "$NS" patch "$RES" "$1" --type merge -p "$2" 2>&1)"; then fail "the patch $2 of $1 was admitted"; fi
  grep -qF -- "$3" <<<"$out" || fail "the patch $2 of $1 was refused without '$3': $out"
}
P=mounted/data/o1/shared/binding-media/e1
RULE="retentionDays with versioning true is not offered by the in-cluster implementation"

echo "[objectbucket-apiserver] case 2: the API server accepts the CRD"
k apply --server-side -f - < "$TMP/crd.yaml"
k wait --for=condition=Established "crd/$RES" --timeout=60s
k create namespace "$NS" --dry-run=client -o yaml | k apply -f -
echo "  PASS"

echo "[objectbucket-apiserver] case 3: buckets that keep the rules are created"
bucket plain "{\"binding\":{\"path\":\"$P\"}}" | k create -f -
got="$(k -n "$NS" get "$RES" plain -o jsonpath='{.spec}')"
want="{\"binding\":{\"path\":\"$P\"},\"retentionDays\":0,\"versioning\":false}"
[ "$got" = "$want" ] || fail "the bucket that gives only its binding path is '$got', want '$want'"
yq -o json ".metadata.namespace = \"$NS\"" tests/fixtures/objectbucket-sample.yaml | k create -f -
got="$(k -n "$NS" get "$RES" o1-media -o jsonpath='{.spec}')"
want="{\"binding\":{\"path\":\"$P\"},\"retentionDays\":30,\"versioning\":false}"
[ "$got" = "$want" ] || fail "the sample is '$got', want '$want'"
echo "  PASS"

echo "[objectbucket-apiserver] case 4: creates that break a rule are refused"
# rep CHAR N: CHAR, N times.
rep() { printf "%${2}s" "" | tr ' ' "$1"; }
# One row per rule of the definition, in its order; each row breaks that rule
# and no other.
refused "$(rep a 64)" "{\"binding\":{\"path\":\"$P\"}}" "metadata.name: Too long"
refused no-binding '{}' "spec.binding: Required value"
refused no-path '{"binding":{}}' "spec.binding.path: Required value"
# The pattern: the mount mounted and its data/, a namespace of DNS-label
# shape and at most 63, the class shared or backup, binding- and an alias that starts
# with a letter, at most 31, then an epoch from e1.
bucket of-a-backup '{"binding":{"path":"mounted/data/o1/backup/binding-media/e1"}}' | k create -f -
refused other-mount '{"binding":{"path":"secret/data/o1/shared/binding-media/e1"}}' "spec.binding.path in body should match"
refused no-data '{"binding":{"path":"mounted/o1/shared/binding-media/e1"}}' "spec.binding.path in body should match"
refused bad-namespace '{"binding":{"path":"mounted/data/O1/shared/binding-media/e1"}}' "spec.binding.path in body should match"
refused long-namespace "{\"binding\":{\"path\":\"mounted/data/$(rep a 64)/shared/binding-media/e1\"}}" "spec.binding.path in body should match"
refused sa-class '{"binding":{"path":"mounted/data/o1/sa/x/binding-media/e1"}}' "spec.binding.path in body should match"
refused not-binding '{"binding":{"path":"mounted/data/o1/shared/user-db/e1"}}' "spec.binding.path in body should match"
refused digit-alias '{"binding":{"path":"mounted/data/o1/shared/binding-1media/e1"}}' "spec.binding.path in body should match"
refused long-alias "{\"binding\":{\"path\":\"mounted/data/o1/shared/binding-$(rep a 32)/e1\"}}" "spec.binding.path in body should match"
refused epoch-zero '{"binding":{"path":"mounted/data/o1/shared/binding-media/e0"}}' "spec.binding.path in body should match"
refused no-epoch '{"binding":{"path":"mounted/data/o1/shared/binding-media"}}' "spec.binding.path in body should match"
refused trailing '{"binding":{"path":"mounted/data/o1/shared/binding-media/e1/x"}}' "spec.binding.path in body should match"
refused versioning-text "{\"binding\":{\"path\":\"$P\"},\"versioning\":\"yes\"}" "spec.versioning in body must be of type boolean"
refused fraction "{\"binding\":{\"path\":\"$P\"},\"retentionDays\":1.5}" "spec.retentionDays in body must be of type integer"
refused negative "{\"binding\":{\"path\":\"$P\"},\"retentionDays\":-1}" "spec.retentionDays in body should be greater than or equal to 0"
refused over-max "{\"binding\":{\"path\":\"$P\"},\"retentionDays\":256}" "spec.retentionDays in body should be less than or equal to 255"
refused both "{\"binding\":{\"path\":\"$P\"},\"versioning\":true,\"retentionDays\":30}" "$RULE"
echo "  PASS"

echo "[objectbucket-apiserver] case 5: every field changes"
k -n "$NS" patch "$RES" o1-media --type merge -p '{"spec":{"binding":{"path":"mounted/data/o1/shared/binding-media/e2"}}}'
[ "$(k -n "$NS" get "$RES" o1-media -o jsonpath='{.spec.binding.path}')" = mounted/data/o1/shared/binding-media/e2 ] || fail "the binding path did not change to epoch 2"
k -n "$NS" patch "$RES" o1-media --type merge -p '{"spec":{"retentionDays":255}}'
[ "$(k -n "$NS" get "$RES" o1-media -o jsonpath='{.spec.retentionDays}')" = 255 ] || fail "retentionDays did not change to 255"
changed o1-media '{"spec":{"versioning":true}}' "$RULE"
k -n "$NS" patch "$RES" o1-media --type merge -p '{"spec":{"versioning":true,"retentionDays":0}}'
[ "$(k -n "$NS" get "$RES" o1-media -o jsonpath='{.spec.versioning}')" = true ] || fail "versioning did not change to true"
changed o1-media '{"spec":{"retentionDays":1}}' "$RULE"
echo "  PASS"
echo "[objectbucket-apiserver] all cases passed"
