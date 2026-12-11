#!/usr/bin/env bash
# bp-crossplane-claims: the PostgresInstance definition
# (templates/xrds/postgresinstance.yaml) judged by a Kubernetes API server.
#
# Render case (helm and yq, no cluster):
#   1. tests/xrd-crd.yq derives the CustomResourceDefinition from the
#      rendered definition: postgresinstances.compose.openova.io, namespaced,
#      with metadata.name at most 63 characters (the module's instance_name),
#      the default Composition postgresinstance-native, and the bounds of spec
#      are the module's (infra/providers/huawei/day2/postgresinstance/variables.tf):
#      version 15, 16 or 17, default 17; size small, medium or large, default
#      small; storageGiB from 10 to 4000, default 40; highAvailability default
#      false; backupRetentionDays from 1 to 35, default 7; region default
#      empty; databases a list keyed by name whose items require name, owner
#      and binding, with the patterns of a database name, of an extension and
#      of a binding path. The status holds what the Composition
#      postgresinstance-native writes from the module's outputs and CLD-G19
#      reads: host (a string), port (an integer or a string) and databases,
#      a list of name, owner and bindingPath.
#
# With --apiserver as the second argument it installs that CRD on a
# throwaway API server, reached with the command in $KUBECTL (default
# kubectl; .github/workflows/intent-lock-apiserver.yaml sets it to a kubectl
# inside a k3s container and runs this in the check "intent lock on a real
# API server"). Files go to it on standard input. Any case that does not
# hold exits 1, which fails that check.
#   2. The API server accepts the CRD and reports it Established: the cost of
#      every rule fits its budget.
#   3. An instance that gives no field is created with the module's defaults;
#      the sample fixture is created as written.
#   4. Each create of the table below breaks one rule of the definition and is
#      refused with that rule's sentence: one row per rule, in the order of
#      the definition. A row that is created, or refused for another reason,
#      fails the case.
#   5. On update what the cloud changes in place changes (size, a larger
#      volume, highAvailability false to true, backupRetentionDays, a
#      database added or taken out, a new binding path, extensions), and what
#      it cannot is refused with the rule's sentence: version, region, a
#      smaller volume, highAvailability true to false, a database's owner.
#
# Usage: bash tests/postgresinstance-apiserver.sh [CHART_DIR] [--apiserver]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
"$CHART_DIR/../../../scripts/helm-dep.sh" build --skip-refresh "$CHART_DIR" > /dev/null
MODE="${2:-}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
cd "$CHART_DIR"

echo "[postgresinstance-apiserver] case 1: the CRD derived from the definition"
helm template crossplane-claims . --show-only templates/xrds/postgresinstance.yaml > "$TMP/xrd.yaml"
got="$(yq '.spec.defaultCompositionRef.name' "$TMP/xrd.yaml")"
[ "$got" = postgresinstance-native ] || fail "the default Composition is '$got', want 'postgresinstance-native'"
yq --from-file tests/xrd-crd.yq "$TMP/xrd.yaml" > "$TMP/crd.yaml"
got="$(yq '[.metadata.name, .spec.scope, .spec.versions[0].schema.openAPIV3Schema.properties.metadata.properties.name.maxLength] | join(" ")' "$TMP/crd.yaml")"
[ "$got" = "postgresinstances.compose.openova.io Namespaced 63" ] || fail "the derived CRD is '$got', want 'postgresinstances.compose.openova.io Namespaced 63'"
got="$(yq '.spec.versions[0].schema.openAPIV3Schema.properties.spec.properties | [
  (.version.enum | join(",")), .version.default,
  (.size.enum | join(",")), .size.default,
  .storageGiB.minimum, .storageGiB.maximum, .storageGiB.default,
  .highAvailability.type, .highAvailability.default,
  .backupRetentionDays.minimum, .backupRetentionDays.maximum, .backupRetentionDays.default,
  .region.default == "",
  .databases."x-kubernetes-list-type", (.databases."x-kubernetes-list-map-keys" | join(",")),
  (.databases.items.required | join(",")), .databases.maxItems] | join(" ")' "$TMP/crd.yaml")"
want="15,16,17 17 small,medium,large small 10 4000 40 boolean false 1 35 7 true map name name,owner,binding 64"
[ "$got" = "$want" ] || fail "the bounds of spec are '$got', want '$want'"
got="$(yq '.spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.databases.items.properties | [
  .name.pattern, .owner.pattern, .extensions.items.pattern, .binding.properties.path.pattern] | join(" ")' "$TMP/crd.yaml")"
want='^[a-z_][a-z0-9_]{0,62}$ ^[a-z_][a-z0-9_]{0,62}$ ^[a-z][a-z0-9_-]{0,62}$ ^mounted/data/[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?/shared/binding-[a-z][a-z0-9-]{0,30}/e[1-9][0-9]*$'
[ "$got" = "$want" ] || fail "the patterns of a database are '$got', want '$want'"
got="$(yq '.spec.versions[0].schema.openAPIV3Schema.properties.status.properties | [
  (keys | join(",")), .host.type, .port."x-kubernetes-int-or-string",
  .databases.type, (.databases.items.properties | keys | join(",")),
  .databases.items.properties.name.type, .databases.items.properties.owner.type, .databases.items.properties.bindingPath.type] | join(" ")' "$TMP/crd.yaml")"
want="host,port,databases,conditions string true array name,owner,bindingPath string string string"
[ "$got" = "$want" ] || fail "the status is '$got', want '$want'"
echo "  PASS"

[ "$MODE" = "--apiserver" ] || { echo "[postgresinstance-apiserver] render case passed; the API-server cases run with --apiserver"; exit 0; }

read -r -a KUBE <<<"${KUBECTL:-kubectl}"
k() { "${KUBE[@]}" "$@"; }
NS=postgresinstance-test
RES=postgresinstances.compose.openova.io
# instance NAME SPEC: one PostgresInstance as JSON with the given spec object.
instance() { printf '{"apiVersion":"compose.openova.io/v1alpha1","kind":"PostgresInstance","metadata":{"name":"%s","namespace":"%s"},"spec":%s}\n' "$1" "$NS" "$2"; }
# refused NAME SPEC TEXT: the create is refused and the answer holds TEXT.
refused() {
  local out
  if out="$(instance "$1" "$2" | k create -f - 2>&1)"; then fail "$1 was created: $2"; fi
  grep -qF -- "$3" <<<"$out" || fail "$1 was refused without '$3': $out"
}
# changed NAME PATCH TEXT: the merge patch is refused and the answer holds TEXT.
changed() {
  local out
  if out="$(k -n "$NS" patch "$RES" "$1" --type merge -p "$2" 2>&1)"; then fail "the patch $2 of $1 was admitted"; fi
  grep -qF -- "$3" <<<"$out" || fail "the patch $2 of $1 was refused without '$3': $out"
}
# patched NAME PATCH PATH WANT: the merge patch is admitted and PATH reads WANT.
patched() {
  k -n "$NS" patch "$RES" "$1" --type merge -p "$2" > /dev/null
  local got
  got="$(k -n "$NS" get "$RES" "$1" -o jsonpath="$3")"
  [ "$got" = "$4" ] || fail "after the patch $2 of $1, $3 is '$got', want '$4'"
}
# db NAME OWNER ALIAS [EXTENSIONS]: one database as JSON, binding at epoch 1.
db() { printf '{"name":"%s","owner":"%s","extensions":[%s],"binding":{"path":"mounted/data/o1/shared/binding-%s/e1"}}' "$1" "$2" "${4:-}" "$3"; }
# rep CHAR N: CHAR, N times.
rep() { printf "%${2}s" "" | tr ' ' "$1"; }
D="$(db orders orders orders)"

echo "[postgresinstance-apiserver] case 2: the API server accepts the CRD"
k apply --server-side -f - < "$TMP/crd.yaml"
k wait --for=condition=Established "crd/$RES" --timeout=60s
k create namespace "$NS" --dry-run=client -o yaml | k apply -f -
echo "  PASS"

echo "[postgresinstance-apiserver] case 3: instances that keep the rules are created"
instance plain '{}' | k create -f -
got="$(k -n "$NS" get "$RES" plain -o jsonpath='{.spec}')"
want='{"backupRetentionDays":7,"databases":[],"highAvailability":false,"region":"","size":"small","storageGiB":40,"version":"17"}'
[ "$got" = "$want" ] || fail "the instance that gives no field is '$got', want '$want'"
instance no-extensions "{\"databases\":[{\"name\":\"a\",\"owner\":\"a\",\"binding\":{\"path\":\"mounted/data/o1/shared/binding-a/e1\"}}]}" | k create -f -
got="$(k -n "$NS" get "$RES" no-extensions -o jsonpath='{.spec.databases}')"
want='[{"binding":{"path":"mounted/data/o1/shared/binding-a/e1"},"extensions":[],"name":"a","owner":"a"}]'
[ "$got" = "$want" ] || fail "the database that gives no extensions is '$got', want '$want'"
yq -o json ".metadata.namespace = \"$NS\"" tests/fixtures/postgresinstance-sample.yaml | k create -f -
got="$(k -n "$NS" get "$RES" pg-shop -o jsonpath='{.spec}')"
want='{"backupRetentionDays":14,"databases":[{"binding":{"path":"mounted/data/o1/shared/binding-orders/e1"},"extensions":["pgcrypto"],"name":"orders_1a2b3c4d","owner":"orders_1a2b3c4d"}],"highAvailability":false,"region":"","size":"medium","storageGiB":100,"version":"17"}'
[ "$got" = "$want" ] || fail "the sample is '$got', want '$want'"
echo "  PASS"

echo "[postgresinstance-apiserver] case 4: creates that break a rule are refused"
# One row per rule of the definition, in its order; each row breaks that rule
# and no other.
refused "$(rep a 64)" '{}' "metadata.name: Too long"
refused v14 '{"version":"14"}' 'spec.version: Unsupported value: "14"'
refused v-number '{"version":17}' "spec.version in body must be of type string"
refused huge '{"size":"huge"}' 'spec.size: Unsupported value: "huge"'
refused small-volume '{"storageGiB":9}' "spec.storageGiB in body should be greater than or equal to 10"
refused big-volume '{"storageGiB":4001}' "spec.storageGiB in body should be less than or equal to 4000"
refused fraction-volume '{"storageGiB":40.5}' "spec.storageGiB in body must be of type integer"
refused ha-text '{"highAvailability":"yes"}' "spec.highAvailability in body must be of type boolean"
refused no-backup '{"backupRetentionDays":0}' "spec.backupRetentionDays in body should be greater than or equal to 1"
refused long-backup '{"backupRetentionDays":36}' "spec.backupRetentionDays in body should be less than or equal to 35"
refused region-case '{"region":"Me-1"}' "spec.region in body should match"
refused region-dash '{"region":"me-"}' "spec.region in body should match"
refused region-long "{\"region\":\"$(rep a 64)\"}" "spec.region: Too long"
many=""
for i in $(seq 1 65); do many="$many${many:+,}$(db "d$i" "o$i" "a$i")"; done
refused too-many "{\"databases\":[$many]}" "spec.databases: Too many"
refused same-owner "{\"databases\":[$(db a shared a),$(db b shared b)]}" "two databases have one owner"
refused same-path "{\"databases\":[$(db a a one),$(db b b one)]}" "two databases have one binding.path"
refused same-name "{\"databases\":[$(db a a a),$(db a b b)]}" "Duplicate value"
refused no-name '{"databases":[{"owner":"a","binding":{"path":"mounted/data/o1/shared/binding-a/e1"}}]}' "spec.databases[0].name: Required value"
refused no-owner '{"databases":[{"name":"a","binding":{"path":"mounted/data/o1/shared/binding-a/e1"}}]}' "spec.databases[0].owner: Required value"
refused no-binding '{"databases":[{"name":"a","owner":"a"}]}' "spec.databases[0].binding: Required value"
refused name-case "{\"databases\":[$(db Orders orders orders)]}" "spec.databases[0].name in body should match"
refused name-digit "{\"databases\":[$(db 1orders orders orders)]}" "spec.databases[0].name in body should match"
refused name-dash "{\"databases\":[$(db my-orders orders orders)]}" "spec.databases[0].name in body should match"
refused name-long "{\"databases\":[$(db "$(rep a 64)" orders orders)]}" "spec.databases[0].name: Too long"
refused name-pg "{\"databases\":[$(db pgorders orders orders)]}" "a database name does not start with pg"
refused name-postgres "{\"databases\":[$(db postgres orders orders)]}" "a database name does not start with pg"
refused name-template0 "{\"databases\":[$(db template0 orders orders)]}" "a database name does not start with pg"
refused name-template "{\"databases\":[$(db template1 orders orders)]}" "a database name does not start with pg"
refused owner-case "{\"databases\":[$(db orders Orders orders)]}" "spec.databases[0].owner in body should match"
refused owner-long "{\"databases\":[$(db orders "$(rep a 64)" orders)]}" "spec.databases[0].owner: Too long"
refused owner-pg "{\"databases\":[$(db orders pg_orders orders)]}" "an owner does not start with pg"
refused owner-root "{\"databases\":[$(db orders root orders)]}" "an owner does not start with pg"
for role in rdsadmin rdsmetric rdsbackup rdsrepl rdsproxy; do
  refused "owner-$role" "{\"databases\":[$(db orders "$role" orders)]}" "an owner does not start with pg"
done
refused extension-digit "{\"databases\":[$(db orders orders orders '"1x"')]}" "spec.databases[0].extensions[0] in body should match"
refused extension-twice "{\"databases\":[$(db orders orders orders '"pgcrypto","pgcrypto"')]}" "Duplicate value"
refused path-mount '{"databases":[{"name":"a","owner":"a","binding":{"path":"secret/data/o1/shared/binding-a/e1"}}]}' "spec.databases[0].binding.path in body should match"
refused path-class '{"databases":[{"name":"a","owner":"a","binding":{"path":"mounted/data/o1/sa/x/binding-a/e1"}}]}' "spec.databases[0].binding.path in body should match"
refused path-alias '{"databases":[{"name":"a","owner":"a","binding":{"path":"mounted/data/o1/shared/binding-1a/e1"}}]}' "spec.databases[0].binding.path in body should match"
refused path-epoch '{"databases":[{"name":"a","owner":"a","binding":{"path":"mounted/data/o1/shared/binding-a/e0"}}]}' "spec.databases[0].binding.path in body should match"
refused path-long "{\"databases\":[{\"name\":\"a\",\"owner\":\"a\",\"binding\":{\"path\":\"mounted/data/o1/shared/binding-a/e1$(rep 0 150)\"}}]}" "spec.databases[0].binding.path: Too long"
echo "  PASS"

echo "[postgresinstance-apiserver] case 5: what the cloud changes in place changes, the rest is refused"
patched pg-shop '{"spec":{"size":"large"}}' '{.spec.size}' large
patched pg-shop '{"spec":{"storageGiB":200}}' '{.spec.storageGiB}' 200
patched pg-shop '{"spec":{"backupRetentionDays":35}}' '{.spec.backupRetentionDays}' 35
patched pg-shop '{"spec":{"highAvailability":true}}' '{.spec.highAvailability}' true
changed pg-shop '{"spec":{"highAvailability":false}}' "highAvailability cannot go from true to false"
changed pg-shop '{"spec":{"storageGiB":199}}' "storageGiB only grows"
changed pg-shop '{"spec":{"version":"16"}}' "version cannot change"
changed pg-shop '{"spec":{"region":"me-1"}}' "region cannot change"
patched pg-shop "{\"spec\":{\"databases\":[$(db orders_1a2b3c4d orders_1a2b3c4d orders '"pgcrypto"'),$(db stock stock stock)]}}" '{.spec.databases[*].name}' "orders_1a2b3c4d stock"
changed pg-shop "{\"spec\":{\"databases\":[$(db orders_1a2b3c4d other orders '"pgcrypto"'),$(db stock stock stock)]}}" "the owner of a database cannot change"
patched pg-shop "{\"spec\":{\"databases\":[{\"name\":\"stock\",\"owner\":\"stock\",\"extensions\":[\"citext\"],\"binding\":{\"path\":\"mounted/data/o1/shared/binding-stock/e2\"}}]}}" '{.spec.databases}' '[{"binding":{"path":"mounted/data/o1/shared/binding-stock/e2"},"extensions":["citext"],"name":"stock","owner":"stock"}]'
echo "  PASS"
echo "[postgresinstance-apiserver] all cases passed"
