#!/usr/bin/env bash
# Render check of the capability Contexts of contract postgres v1 (SVC-320,
# platform/_capabilities/postgres.yaml): an entry of databases[] that carries
# `capability` gets its own login role (managed, no passwordSecret), its own
# database and one Job that runs `capability-probe bind`, which writes the
# contract keys to the Context's binding path in OpenBao. No Secret, no
# ExternalSecret and no role Secret is rendered for it; the entries of the
# chart's own keep their meaning. Every failure state names the entry.
# helm template has no cluster, so the removal Jobs (lookup) are not rendered here.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm and yq v4.
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
count() { yq ea "[$2] | length" "$1"; }
digest() { printf '%s' "$1" | sha256sum | cut -c1-8; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi
API=(--api-versions postgresql.cnpg.io/v1)
TAG=(--set capabilityBinding.image.tag=abc1234)
KEY=shared-data/shop/database
ROLE="shop_$(digest "$KEY")"
RES="shared-pg-shop-$(digest "$KEY")"
JOB='select(.kind == "Job" and .metadata.labels."app.kubernetes.io/component" == "postgres-binding-bind")'

cat > "$TMP/ctx.values.yaml" <<'YAML'
instance: { name: shared-pg, namespace: shared-data }
databases:
  - name: shop
    capability: postgres
    contract: v1
    alias: database
    consumer: { blueprint: bp-shop, application: shop, namespace: shared-data, mode: shared }
    binding: { path: mounted/data/shared-data/shared/binding-database/e1 }
  - name: registry
    owner: harbor
YAML

echo "[capability-contexts] Case 1: no Context renders no binding Job, no list and no binding identity"
helm template shared-pg . --namespace shared-data "${API[@]}" --set instance.name=shared-pg > "$TMP/none.yaml"
[ "$(count "$TMP/none.yaml" "$JOB")" = 0 ] || fail "a binding Job without a Context"
[ "$(count "$TMP/none.yaml" 'select(.metadata.name == "shared-pg-contexts" or .metadata.name == "shared-pg-postgres-binding")')" = 0 ] \
  || fail "the list or the binding identity without a Context"

echo "[capability-contexts] Case 2: a Context beside a database of the chart's own"
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" > "$TMP/ctx.yaml"
[ "$(count "$TMP/ctx.yaml" "$JOB")" = 1 ] || fail "want one binding Job, got $(count "$TMP/ctx.yaml" "$JOB")"
yq ea "$JOB | .spec.template.spec.containers[0].args[]" "$TMP/ctx.yaml" > "$TMP/args.txt"
for want in bind "--context=$KEY" --binding-path=mounted/data/shared-data/shared/binding-database/e1 \
  --cluster=shared-pg --namespace=shared-data "--database=$ROLE" "--role=$ROLE" \
  --host=shared-pg-rw.shared-data.svc.cluster.local --port=5432 --sslmode=require --provider=bp-postgres \
  --openbao-addr=https://openbao.openbao.svc.cluster.local:8202 --openbao-auth-path=kubernetes \
  --openbao-role=postgres-binding --wait=8m; do
  grep -q -x -F -- "$want" "$TMP/args.txt" || fail "the binding Job lacks the argument $want"
done
[ "$(yq ea "$JOB | .spec.template.spec.containers[0].image" "$TMP/ctx.yaml")" = ghcr.io/openova-io/openova/capability-probe:abc1234 ] \
  || fail "the binding Job does not run the pinned capability-probe image"
[ "$(yq ea "$JOB | .spec.template.spec.serviceAccountName" "$TMP/ctx.yaml")" = shared-pg-postgres-binding ] || fail "the binding Job's ServiceAccount"
[ "$(yq ea "$JOB | .spec.template.spec.automountServiceAccountToken" "$TMP/ctx.yaml")" = false ] || fail "the binding Job mounts the default token"
[ "$(yq ea "$JOB | .spec.template.spec.volumes[] | select(.name == \"openbao-token\") | .projected.sources[0].serviceAccountToken.audience" "$TMP/ctx.yaml")" = openbao ] \
  || fail "the OpenBao token is not of audience openbao"
[ "$(yq ea "$JOB | .spec.template.spec.containers[0].securityContext.readOnlyRootFilesystem" "$TMP/ctx.yaml")" = true ] || fail "the binding Job's root filesystem is writable"
[ "$(yq ea "$JOB | .metadata.annotations.\"helm.sh/hook\" // \"none\"" "$TMP/ctx.yaml")" = none ] || fail "the binding Job is a hook"

ROLES='select(.kind == "Cluster") | .spec.managed.roles[]'
[ "$(yq ea "[$ROLES | select(.name == \"$ROLE\" and .login == true and .ensure == \"present\")] | length" "$TMP/ctx.yaml")" = 1 ] \
  || fail "the Context's login role $ROLE is not managed"
[ "$(yq ea "$ROLES | select(.name == \"$ROLE\") | has(\"passwordSecret\")" "$TMP/ctx.yaml")" = false ] \
  || fail "the Context's role takes its password from a Secret"
[ "$(yq ea "$ROLES | select(.name == \"harbor\") | .passwordSecret.name" "$TMP/ctx.yaml")" = shared-pg-harbor ] \
  || fail "the owner of the chart's own database lost its role Secret"
[ "$(yq ea '[select(.kind == "Cluster") | .spec.managed.roles[] | select(.name == "shop" or .name == null)] | length' "$TMP/ctx.yaml")" = 0 ] \
  || fail "the Context is read as a database of the chart's own (a role named after the entry or without a name)"
[ "$(yq ea 'select(.kind == "Cluster") | .spec.bootstrap.initdb.database' "$TMP/ctx.yaml")" = registry ] \
  || fail "the bootstrap database is not the first database of the chart's own"

DB="select(.kind == \"Database\" and .metadata.name == \"$RES\")"
[ "$(yq ea "$DB | [.spec.name, .spec.owner, .spec.databaseReclaimPolicy, .spec.cluster.name] | join(\",\")" "$TMP/ctx.yaml")" = "$ROLE,$ROLE,retain,shared-pg" ] \
  || fail "the Context's Database $RES"
[ "$(count "$TMP/ctx.yaml" 'select(.kind == "Database")')" = 2 ] || fail "want two Databases (the Context's and registry)"
[ "$(yq ea "[select(.kind == \"Secret\" or .kind == \"ExternalSecret\") | select((. | tostring) | test(\"$ROLE|shop\"))] | length" "$TMP/ctx.yaml")" = 0 ] \
  || fail "a Secret or an ExternalSecret carries the Context"

CM='select(.kind == "ConfigMap" and .metadata.name == "shared-pg-contexts")'
[ "$(yq ea "$CM | .data.\"$RES\" | from_json | [.key, .path, .role] | join(\",\")" "$TMP/ctx.yaml")" = "$KEY,mounted/data/shared-data/shared/binding-database/e1,$ROLE" ] \
  || fail "the list does not hold the Context"
[ "$(yq ea "$CM | .data | length" "$TMP/ctx.yaml")" = 1 ] || fail "the list holds more than the Context"
# Exec is a POST to pods/exec: the verb that matters is create, not that a rule names the resource.
[ "$(yq ea '[select(.kind == "Role" and .metadata.name == "shared-pg-postgres-binding") | .rules[] | select(.apiGroups[0] == "" and .resources[0] == "pods/exec") | .verbs[] | select(. == "create")] | length' "$TMP/ctx.yaml")" = 1 ] \
  || fail "the binding Role does not allow create on pods/exec (exec into the primary)"
[ "$(yq ea '[select(.kind == "Role" and .metadata.name == "shared-pg-postgres-binding") | .rules[] | select(.apiGroups[0] == "" and .resources[0] == "pods") | .verbs[] | select(. == "get" or . == "list")] | length' "$TMP/ctx.yaml")" = 2 ] \
  || fail "the binding Role does not allow get and list on pods (finding the primary)"
[ "$(count "$TMP/ctx.yaml" 'select(.kind == "RoleBinding" and .subjects[0].name == "shared-pg-postgres-binding")')" = 1 ] || fail "the binding RoleBinding"

echo "[capability-contexts] Case 3: the Job name follows the Context and the whole rendered Job, and only them"
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" > "$TMP/again.yaml"
N1="$(yq ea "$JOB | .metadata.name" "$TMP/ctx.yaml")"
[ "$N1" = "$(yq ea "$JOB | .metadata.name" "$TMP/again.yaml")" ] || fail "the same values render another Job name"
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" \
  --set 'databases[0].binding.path=mounted/data/shared-data/shared/binding-database/e2' > "$TMP/e2.yaml"
[ "$N1" != "$(yq ea "$JOB | .metadata.name" "$TMP/e2.yaml")" ] || fail "a new binding version keeps the Job name"
helm template shared-pg . --namespace shared-data "${API[@]}" --set capabilityBinding.image.tag=def5678 -f "$TMP/ctx.values.yaml" > "$TMP/tag.yaml"
[ "$N1" != "$(yq ea "$JOB | .metadata.name" "$TMP/tag.yaml")" ] || fail "a new binder image keeps the Job name"
# The bind Job is not a hook and its pod template carries the chart version
# (label helm.sh/chart): the next chart version must render a new Job name, or the
# upgrade patches the immutable template of the finished Job and fails.
cp -r "$CHART_DIR" "$TMP/bumped"
yq -i '.version = .version + "-next.1"' "$TMP/bumped/Chart.yaml"
helm template shared-pg "$TMP/bumped" --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" > "$TMP/bumped.yaml"
helm template shared-pg "$TMP/bumped" --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" > "$TMP/bumped-again.yaml"
N2="$(yq ea "$JOB | .metadata.name" "$TMP/bumped.yaml")"
[ "$(yq ea "$JOB | .spec.template.metadata.labels.\"helm.sh/chart\"" "$TMP/bumped.yaml")" != "$(yq ea "$JOB | .spec.template.metadata.labels.\"helm.sh/chart\"" "$TMP/ctx.yaml")" ] \
  || fail "the bumped chart renders the same pod template (the case tests nothing)"
[ "$N1" != "$N2" ] || fail "a new chart version keeps the Job name $N1: the upgrade would patch the template of a finished Job"
[ "$N2" = "$(yq ea "$JOB | .metadata.name" "$TMP/bumped-again.yaml")" ] || fail "one chart version renders two Job names"

echo "[capability-contexts] Case 4: only Contexts: no role Secret, the bootstrap database stays neutral"
yq e 'del(.databases[1])' "$TMP/ctx.values.yaml" > "$TMP/only.values.yaml"
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/only.values.yaml" > "$TMP/only.yaml"
[ "$(count "$TMP/only.yaml" "$JOB")" = 1 ] || fail "only Contexts: want one binding Job"
[ "$(count "$TMP/only.yaml" 'select(.kind == "ExternalSecret" or .kind == "Secret")')" = 0 ] || fail "only Contexts: a role Secret is rendered"
[ "$(yq ea 'select(.kind == "Cluster") | .spec.bootstrap.initdb.database' "$TMP/only.yaml")" = app ] || fail "only Contexts: the bootstrap database is not app"
[ "$(yq ea "[$ROLES | .name] | join(\",\")" "$TMP/only.yaml")" = "$ROLE" ] || fail "only Contexts: the managed roles are not exactly the Context's"

echo "[capability-contexts] Case 5: a member that is not the writer lists the Context and runs no Job"
R="--set topology.mode=active-hot-standby --set topology.primary.region=ha --set topology.replica.region=hb"
for args in "--set topology.side=replica --set topology.primary.region=ha --set topology.replica.region=hb" "$R --set topology.side=replica" "$R --set topology.demoted=true" "--set enabled=true"; do
  extra=("${API[@]}")
  [ "$args" = "--set enabled=true" ] && extra=()
  # shellcheck disable=SC2086
  helm template shared-pg . --namespace shared-data "${extra[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" $args > "$TMP/nw.yaml"
  [ "$(count "$TMP/nw.yaml" "$JOB")" = 0 ] || fail "$args ${extra[*]}: a binding Job on a member that is not the writer"
  [ "$(yq ea "$CM | .data | length" "$TMP/nw.yaml")" = 1 ] || fail "$args ${extra[*]}: the Context is not listed"
done

echo "[capability-contexts] Case 6: an active-hot-standby primary writes the ClusterMesh write host"
# shellcheck disable=SC2086
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" $R > "$TMP/ahs.yaml"
# Into a file first: `yq | grep -q` under pipefail fails when grep stops reading early.
yq ea "$JOB | .spec.template.spec.containers[0].args[]" "$TMP/ahs.yaml" > "$TMP/ahsargs.txt"
grep -q -x -F -- --host=shared-pg-mesh-rw.shared-data.svc.cluster.local "$TMP/ahsargs.txt" \
  || fail "the active-hot-standby primary does not write the -mesh-rw host"

echo "[capability-contexts] Case 7: enabled=false renders nothing of a Context"
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" --set enabled=false > "$TMP/off.yaml"
[ "$(count "$TMP/off.yaml" 'select(.kind != null)')" = 0 ] || fail "enabled=false renders objects"

echo "[capability-contexts] Case 8: every failure state fails the render and names the entry"
expect_fail() { # <reason> <expected text> <helm arguments...>
  local why="$1" text="$2"; shift 2
  if helm template shared-pg . --namespace shared-data "${API[@]}" "$@" > "$TMP/f.yaml" 2> "$TMP/f.err"; then
    fail "$why: the render passed"
  fi
  grep -q -F -- "$text" "$TMP/f.err" || { cat "$TMP/f.err" >&2; fail "$why: the error does not say: $text"; }
}
V=(-f "$TMP/ctx.values.yaml")
# The empty tag is set here: the chart's default is the pin the capability-probe build writes.
expect_fail "empty tag" "capabilityBinding.image.tag is empty" "${V[@]}" --set capabilityBinding.image.tag=
expect_fail "capability" 'databases[0]: capability "redis", want postgres' "${TAG[@]}" "${V[@]}" --set 'databases[0].capability=redis'
expect_fail "contract" 'databases[0]: contract "v2", want v1' "${TAG[@]}" "${V[@]}" --set 'databases[0].contract=v2'
expect_fail "alias" 'databases[0]: alias "Data" is not an alias' "${TAG[@]}" "${V[@]}" --set 'databases[0].alias=Data'
expect_fail "name" 'databases[0]: name "Shop" is not an Application name' "${TAG[@]}" "${V[@]}" --set 'databases[0].name=Shop'
expect_fail "consumer namespace" 'databases[0]: consumer.namespace "shop" is not shared-data' "${TAG[@]}" "${V[@]}" --set 'databases[0].consumer.namespace=shop'
expect_fail "consumer map" 'databases[0]: consumer is not a map' "${TAG[@]}" "${V[@]}" --set 'databases[0].consumer=x'
expect_fail "binding map" 'databases[0]: binding is not a map' "${TAG[@]}" "${V[@]}" --set 'databases[0].binding=x'
expect_fail "path of another namespace" 'is not mounted/data/shared-data/shared/binding-database/e<N>' "${TAG[@]}" "${V[@]}" \
  --set 'databases[0].binding.path=mounted/data/shop/shared/binding-database/e1'
expect_fail "path of another alias" 'is not mounted/data/shared-data/shared/binding-database/e<N>' "${TAG[@]}" "${V[@]}" \
  --set 'databases[0].binding.path=mounted/data/shared-data/shared/binding-cache/e1'
expect_fail "version 0" 'is not mounted/data/shared-data/shared/binding-database/e<N>' "${TAG[@]}" "${V[@]}" \
  --set 'databases[0].binding.path=mounted/data/shared-data/shared/binding-database/e0'
yq e '.databases += [.databases[0]]' "$TMP/ctx.values.yaml" > "$TMP/twice.values.yaml"
expect_fail "listed twice" "databases[2]: the Context $KEY is listed twice" "${TAG[@]}" -f "$TMP/twice.values.yaml"
yq e '.databases += [.databases[0] | .name = "blog" | .binding.path = "mounted/data/shared-data/shared/binding-database/e2"]' "$TMP/ctx.values.yaml" > "$TMP/onepath.values.yaml"
expect_fail "one binding path" "databases[2]: the Context shared-data/blog/database is bound to mounted/data/shared-data/shared/binding-database, the binding of the Context $KEY" \
  "${TAG[@]}" -f "$TMP/onepath.values.yaml"
expect_fail "role taken" "databases[0]: role and database $ROLE of the Context $KEY is a database or owner" "${TAG[@]}" "${V[@]}" \
  --set "databases[1].owner=$ROLE"

echo "[capability-contexts] Case 11: two Contexts of two aliases each get their own path and Job"
yq e '.databases += [.databases[0] | .name = "blog" | .alias = "cache" | .binding.path = "mounted/data/shared-data/shared/binding-cache/e1"]' "$TMP/ctx.values.yaml" > "$TMP/two.values.yaml"
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/two.values.yaml" > "$TMP/two.yaml"
yq ea "[$JOB | .spec.template.spec.containers[0].args[] | select(test(\"^--binding-path=\"))] | .[]" "$TMP/two.yaml" | sort > "$TMP/twopaths.txt"
printf '%s\n' --binding-path=mounted/data/shared-data/shared/binding-cache/e1 --binding-path=mounted/data/shared-data/shared/binding-database/e1 \
  | cmp -s - "$TMP/twopaths.txt" || fail "two aliases: want one binding Job on each path, got $(tr '\n' ' ' < "$TMP/twopaths.txt")"

echo "[capability-contexts] Case 12: two aliases of ONE Application each get their own path, role and Job on one server"
yq e '.databases += [.databases[0] | .alias = "cache" | .binding.path = "mounted/data/shared-data/shared/binding-cache/e1"]' "$TMP/ctx.values.yaml" > "$TMP/onebuyer.values.yaml"
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/onebuyer.values.yaml" > "$TMP/onebuyer.yaml"
for f in binding-path role database; do
  got="$(yq ea "[$JOB | .spec.template.spec.containers[0].args[] | select(test(\"^--$f=\"))] | .[]" "$TMP/onebuyer.yaml" | sort -u | grep -c .)"
  [ "$got" = 2 ] || fail "two aliases of one Application: want 2 different --$f, got $got"
done

echo "[capability-contexts] Case 9: a name that starts with a digit gets the prefix c_"
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" \
  --set 'databases[0].name=7shop' > "$TMP/digit.yaml"
want="c_7shop_$(digest shared-data/7shop/database)"
[ "$(yq ea "$JOB | .spec.template.spec.containers[0].args[]" "$TMP/digit.yaml" | grep -c -x -F -e "--role=$want" -e "--database=$want")" = 2 ] \
  || fail "the role of 7shop is not $want"

echo "[capability-contexts] Case 10: a Context gone from databases[] gets a removal Job (lookup replaced by a value in a copy)"
# helm template has no cluster, so lookup returns nothing. A copy of the chart
# reads the list of the previous revision from .Values.previousContexts instead;
# everything else is the chart's own code. The swap must hit exactly one line.
cp -r "$CHART_DIR" "$TMP/chart"
SEAM='lookup "v1" "ConfigMap" $ns (printf "%s-contexts" .Release.Name)'
[ "$(grep -c -F -- "$SEAM" "$TMP/chart/templates/capability-contexts.yaml")" = 1 ] || fail "the lookup of the previous list is not one line"
sed -i 's|lookup "v1" "ConfigMap" \$ns (printf "%s-contexts" .Release.Name)|(dict "data" (.Values.previousContexts \| default dict))|' \
  "$TMP/chart/templates/capability-contexts.yaml"
GONE_ROLE="gone_$(digest shared-data/gone/database)"
GONE_RES="shared-pg-gone-$(digest shared-data/gone/database)"
gone_json() { # <namespace> <path> <resource>
  printf '{"alias":"database","key":"shared-data/gone/database","name":"gone","namespace":"%s","path":"%s","resource":"%s","role":"%s"}' \
    "$1" "$2" "$3" "$GONE_ROLE"
}
previous() { # <file> <json of gone>
  { echo "previousContexts:"
    printf '  %s: %s\n' "$RES" "$(yq ea "$CM | .data.\"$RES\" | @json" "$TMP/ctx.yaml")"
    printf '  %s: %s\n' "$GONE_RES" "$(printf '%s' "$2" | yq -o=json -I=0 '@json' -)"; } > "$1"
}
previous "$TMP/prev.values.yaml" "$(gone_json shared-data mounted/data/shared-data/shared/binding-database/e3 "$GONE_RES")"
RM='select(.kind == "Job" and .metadata.labels."app.kubernetes.io/component" == "postgres-binding-remove")'
helm template shared-pg "$TMP/chart" --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" -f "$TMP/prev.values.yaml" > "$TMP/rm.yaml"
[ "$(count "$TMP/rm.yaml" "$RM")" = 1 ] || fail "want one removal Job (for gone only), got $(count "$TMP/rm.yaml" "$RM")"
yq ea "$RM | .spec.template.spec.containers[0].args[]" "$TMP/rm.yaml" > "$TMP/rmargs.txt"
for want in remove --context=shared-data/gone/database --binding-path=mounted/data/shared-data/shared/binding-database/e3 \
  --cluster=shared-pg --namespace=shared-data "--database=$GONE_ROLE" "--role=$GONE_ROLE" --openbao-role=postgres-binding; do
  grep -q -x -F -- "$want" "$TMP/rmargs.txt" || fail "the removal Job lacks the argument $want"
done
! grep -q -e '^--host=' -e '^--provider=' "$TMP/rmargs.txt" || fail "the removal Job carries the bind arguments"
[ "$(yq ea "$RM | .metadata.annotations.\"helm.sh/hook\"" "$TMP/rm.yaml")" = pre-upgrade ] || fail "the removal Job does not run before the upgrade"
[ "$(count "$TMP/rm.yaml" "$JOB")" = 1 ] || fail "the kept Context lost its binding Job"
[ "$(yq ea "$CM | .data | keys | join(\",\")" "$TMP/rm.yaml")" = "$RES" ] || fail "the list still holds the removed Context"
# A member that is not the writer keeps the removed Context listed and removes nothing.
helm template shared-pg "$TMP/chart" --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" -f "$TMP/prev.values.yaml" \
  --set topology.mode=active-hot-standby --set topology.primary.region=ha --set topology.replica.region=hb --set topology.side=replica > "$TMP/rm-nw.yaml"
[ "$(count "$TMP/rm-nw.yaml" "$RM")" = 0 ] || fail "a member that is not the writer removes a binding"
[ "$(yq ea "$CM | .data | length" "$TMP/rm-nw.yaml")" = 2 ] || fail "a member that is not the writer dropped the removed Context from the list"
# The last Context removed: the removal still runs, and the list goes.
yq e 'del(.databases[0])' "$TMP/ctx.values.yaml" > "$TMP/legacy.values.yaml"
helm template shared-pg "$TMP/chart" --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/legacy.values.yaml" -f "$TMP/prev.values.yaml" > "$TMP/rm-all.yaml"
[ "$(count "$TMP/rm-all.yaml" "$RM")" = 2 ] || fail "removing every Context: want two removal Jobs"
[ "$(count "$TMP/rm-all.yaml" "$CM")" = 0 ] || fail "removing every Context keeps the list"
# An entry of the list that this chart cannot have written fails the render.
for bad in "shop|mounted/data/shared-data/shared/binding-database/e3|$GONE_RES" \
           "shared-data|mounted/data/shop/shared/binding-database/e3|$GONE_RES" \
           "shared-data|mounted/data/shared-data/shared/binding-database/e3|other"; do
  IFS='|' read -r bns bpath bres <<< "$bad"
  previous "$TMP/bad.values.yaml" "$(gone_json "$bns" "$bpath" "$bres")"
  if helm template shared-pg "$TMP/chart" --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" -f "$TMP/bad.values.yaml" > /dev/null 2> "$TMP/bad.err"; then
    fail "a foreign list entry ($bad) renders"
  fi
  grep -q -F "holds a Context $GONE_RES that is not a Context of this chart" "$TMP/bad.err" || { cat "$TMP/bad.err" >&2; fail "the foreign entry ($bad) is not named"; }
done

echo "[capability-contexts] Case 12: a Job that dials OpenBao's TLS listener verifies it with the listener's CA"
CA=shared-pg-postgres-binding-openbao-ca
trust_of() { # <file> <select of the Job>: address, CA file, mount and ConfigMap key the Job uses
  yq ea "$2 | .spec.template.spec | [
    (.containers[0].args[] | select(test(\"^--openbao-(addr|ca-file)=\"))),
    (.containers[0].volumeMounts[] | select(.name == \"openbao-listener-ca\") | .mountPath + \" ro=\" + (.readOnly | tostring)),
    (.volumes[] | select(.name == \"openbao-listener-ca\") | .configMap.name + \"/\" + .configMap.items[0].key)] | join(\" \")" "$1"
}
mirrors() { yq ea '[select(.kind == "ConfigMap" and .metadata.annotations."reflector.v1.k8s.emberstack.com/reflects" == "openbao/openbao-listener-ca" and (.metadata.name | test("postgres-binding"))) | .metadata.namespace + "/" + .metadata.name + "=" + (.metadata.annotations."helm.sh/hook" // "none")] | sort | join(" ")' "$1"; }
PLAIN=--openbao-addr=http://openbao.openbao.svc.cluster.local:8200
TLS="--openbao-addr=https://openbao.openbao.svc.cluster.local:8202 --openbao-ca-file=/etc/openbao-listener-ca/ca.crt /etc/openbao-listener-ca ro=true"
for stage in "" tls both-clients-tls both-clients-plain; do
  helm template shared-pg "$TMP/chart" --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" -f "$TMP/prev.values.yaml" \
    --set "global.openbaoListenerStage=$stage" > "$TMP/stage.yaml"
  bind="$TLS $CA/ca.crt" remove="$TLS $CA-hook/ca.crt" cms="shared-data/$CA-hook=pre-upgrade shared-data/$CA=none"
  if [ "$stage" = both-clients-plain ]; then bind="$PLAIN" remove="$PLAIN" cms=""; fi
  got="$(trust_of "$TMP/stage.yaml" "$JOB")"; [ "$got" = "$bind" ] || fail "stage '$stage', bind Job: got '$got', want '$bind'"
  got="$(trust_of "$TMP/stage.yaml" "$RM")"; [ "$got" = "$remove" ] || fail "stage '$stage', removal Job: got '$got', want '$remove'"
  got="$(mirrors "$TMP/stage.yaml")"; [ "$got" = "$cms" ] || fail "stage '$stage', CA mirrors: got '$got', want '$cms'"
done
# An address of the caller's own: its CA is not the listener's.
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" \
  --set capabilityBinding.openbao.addr=https://store.example.com:8200 > "$TMP/addr.yaml"
got="$(trust_of "$TMP/addr.yaml" "$JOB")$(mirrors "$TMP/addr.yaml")"
[ "$got" = --openbao-addr=https://store.example.com:8200 ] || fail "an address of the caller's own: got '$got'"

echo "[capability-contexts] Case 13: every container of every Job of the chart, the function test too, names its CPU and memory limit"
# The baseline policy resource-limits (platform/kyverno-policies) reads the Job
# object, so a default that a LimitRange gives the Pod does not count.
unlimited() { # <file>: one line "Kind/name container resource" per limit that is not named
  yq ea -o=json -I=0 'select(.kind == "Job" or .kind == "CronJob" or .kind == "Pod")' "$1" | jq -r '
    (.kind + "/" + .metadata.name) as $o
    | (.spec.jobTemplate.spec.template.spec // .spec.template.spec // .spec)
    | (.containers + (.initContainers // []))[] | . as $c | ("cpu", "memory")
    | select(($c.resources.limits[.] // "") == "") | "\($o) \($c.name) \(.)"'
}
cat > "$TMP/gate.values.yaml" <<'YAML'
enabled: false
retireGate:
  enabled: true
  consumers:
    - { namespace: shop, kind: Deployment, name: shop, secrets: [shop-db], static: shop-static }
YAML
helm template shared-pg-retire . --namespace shared-data "${API[@]}" -f "$TMP/gate.values.yaml" > "$TMP/gate.yaml"
helm template shared-pg . --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" \
  --set databaseCredentials.functionTest=true > "$TMP/login.yaml"
# rm.yaml holds the binding Job, the removal Job and the function test, gate.yaml
# the retire gate, login.yaml the Job that declares the database logins in OpenBao.
for f in rm gate login; do
  got="$(unlimited "$TMP/$f.yaml")"; [ -z "$got" ] || fail "a container names no limit: $got"
done
[ "$(count "$TMP/gate.yaml" 'select(.kind == "Job")')" = 1 ] || fail "the retire gate's Job is not rendered (the case misses it)"
[ "$(count "$TMP/login.yaml" 'select(.kind == "Job")')" -ge 2 ] || fail "the Job of the database logins is not rendered (the case misses it)"
[ "$(count "$TMP/rm.yaml" 'select(.kind == "Job" and .metadata.annotations."helm.sh/hook" == "test")')" -ge 1 ] || fail "the function test's Job is not rendered (the case misses it)"
# Control: without the CPU limit both binding Jobs are named.
helm template shared-pg "$TMP/chart" --namespace shared-data "${API[@]}" "${TAG[@]}" -f "$TMP/ctx.values.yaml" -f "$TMP/prev.values.yaml" \
  --set capabilityBinding.resources.limits.cpu=null > "$TMP/nolimit.yaml"
[ "$(unlimited "$TMP/nolimit.yaml" | grep -c '^Job/.* binding cpu$')" = 2 ] \
  || fail "without the CPU limit the case does not name the binding Job and the removal Job: $(unlimited "$TMP/nolimit.yaml")"

echo "[capability-contexts] Case 14: a binding for one service account has its own path and login; role and database stay (SEC-622)"
render() { # <chart> <out> <helm arguments...>
  local c="$1" o="$2"; shift 2
  helm template shared-pg "$c" --namespace shared-data "${API[@]}" "${TAG[@]}" "$@" > "$o"
}
SHARED=mounted/data/shared-data/shared/binding-database/e1
OWN=mounted/data/shared-data/sa/shop-api/binding-database/e2
LOGIN="shop_$(digest "$KEY|shop-api")"
LRES="shared-pg-shop-$(digest "$KEY|shop-api")"
yq e ".databases[0].consumer.serviceAccount = \"shop-api\" | .databases[0].binding.path = \"$OWN\"" "$TMP/ctx.values.yaml" > "$TMP/own.values.yaml"
yq e ".databases[0].binding.previous = \"$SHARED\"" "$TMP/own.values.yaml" > "$TMP/move.values.yaml"
jobs_of() { yq ea "$2 | .spec.template.spec.containers[0].args | [.[] | select(test(\"^--(binding-path|database|role|owner)=\"))] | join(\" \")" "$1" | grep '^--[a-z]' | sort; }
roles_of() { yq ea "[$ROLES | select(.name != \"harbor\") | .name + \":\" + (.login | tostring) + \":\" + ((.inRoles // []) | join(\"+\")) + \":\" + (has(\"passwordSecret\") | tostring)] | sort | join(\" \")" "$1"; }
dbs_of() { yq ea '[select(.kind == "Database" and .spec.name != "registry") | .metadata.name + ":" + .spec.name + ":" + .spec.owner] | join(" ")' "$1"; }
OWNJOB="--binding-path=$OWN --database=$ROLE --role=$LOGIN --owner=$ROLE"
SHAREDJOB="--binding-path=$SHARED --database=$ROLE --role=$ROLE"
ROLESBOTH="$(printf '%s\n' "$ROLE:true::false" "$LOGIN:true:$ROLE:false" | sort | paste -sd' ' -)"
render . "$TMP/own.yaml" -f "$TMP/own.values.yaml"
[ "$(jobs_of "$TMP/own.yaml" "$JOB")" = "$OWNJOB" ] || fail "one account: binding Jobs $(jobs_of "$TMP/own.yaml" "$JOB")"
[ "$(roles_of "$TMP/own.yaml")" = "$ROLESBOTH" ] || fail "one account: managed roles $(roles_of "$TMP/own.yaml")"
[ "$(dbs_of "$TMP/own.yaml")" = "$RES:$ROLE:$ROLE" ] || fail "one account: Databases $(dbs_of "$TMP/own.yaml")"
[ "$(yq ea "$CM | .data | keys | join(\",\")" "$TMP/own.yaml")" = "$LRES" ] || fail "one account: the list"

echo "[capability-contexts] Case 15: a move has both logins until binding.previous goes, then removes the old login alone"
render . "$TMP/move.yaml" -f "$TMP/move.values.yaml"
[ "$(jobs_of "$TMP/move.yaml" "$JOB")" = "$(printf '%s\n' "$OWNJOB" "$SHAREDJOB" | sort)" ] || fail "move: binding Jobs $(jobs_of "$TMP/move.yaml" "$JOB")"
[ "$(roles_of "$TMP/move.yaml")" = "$ROLESBOTH" ] || fail "move: managed roles $(roles_of "$TMP/move.yaml")"
[ "$(dbs_of "$TMP/move.yaml")" = "$RES:$ROLE:$ROLE" ] || fail "move: Databases $(dbs_of "$TMP/move.yaml")"
grep -q -x -F -- "$N1" <<<"$(yq ea "$JOB | .metadata.name" "$TMP/move.yaml")" || fail "move: the Job of the running login got a new name, so its binding is written again"
list_as_previous() { { echo previousContexts:; yq ea "$CM | .data" "$1" | sed 's/^/  /'; } > "$2"; }
list_as_previous "$TMP/ctx.yaml" "$TMP/prev-shared.yaml"
list_as_previous "$TMP/move.yaml" "$TMP/prev-move.yaml"
list_as_previous "$TMP/own.yaml" "$TMP/prev-own.yaml"
render "$TMP/chart" "$TMP/start.yaml" -f "$TMP/move.values.yaml" -f "$TMP/prev-shared.yaml"
[ "$(count "$TMP/start.yaml" "$RM")" = 0 ] || fail "the start of a move removes a login"
render "$TMP/chart" "$TMP/finish.yaml" -f "$TMP/own.values.yaml" -f "$TMP/prev-move.yaml"
[ "$(jobs_of "$TMP/finish.yaml" "$RM")" = "$SHAREDJOB" ] || fail "the end of a move removes $(jobs_of "$TMP/finish.yaml" "$RM")"
[ "$(dbs_of "$TMP/finish.yaml")" = "$RES:$ROLE:$ROLE" ] || fail "the end of a move changes the Database"
render "$TMP/chart" "$TMP/back.yaml" -f "$TMP/ctx.values.yaml" -f "$TMP/prev-own.yaml"
[ "$(jobs_of "$TMP/back.yaml" "$RM")" = "$OWNJOB" ] || fail "a removed account login: $(jobs_of "$TMP/back.yaml" "$RM")"
# Two parts of one Application may each hold a binding of one alias name; two consumers never one account's path.
yq e ".databases += [.databases[0] | .name = \"blog\"]" "$TMP/own.values.yaml" > "$TMP/sameown.values.yaml"
expect_fail "one account path twice" "is bound to mounted/data/shared-data/sa/shop-api/binding-database, the binding of the Context $KEY" "${TAG[@]}" -f "$TMP/sameown.values.yaml"
expect_fail "account without its path" 'is not mounted/data/shared-data/sa/shop-api/binding-database/e<N>' "${TAG[@]}" "${V[@]}" --set 'databases[0].consumer.serviceAccount=shop-api'
expect_fail "another account's path" 'is not mounted/data/shared-data/sa/other/binding-database/e<N>' "${TAG[@]}" -f "$TMP/own.values.yaml" --set 'databases[0].consumer.serviceAccount=other'
expect_fail "account path without an account" 'is not mounted/data/shared-data/shared/binding-database/e<N>' "${TAG[@]}" "${V[@]}" --set "databases[0].binding.path=$OWN"
expect_fail "account name" 'consumer.serviceAccount "a/b" is not a service account name' "${TAG[@]}" "${V[@]}" --set 'databases[0].consumer.serviceAccount=a/b'
expect_fail "previous of another namespace" 'is not a binding path of alias database in shared-data' "${TAG[@]}" -f "$TMP/own.values.yaml" --set 'databases[0].binding.previous=mounted/data/shop/shared/binding-database/e1'
expect_fail "previous is path" 'is the binding of binding.path' "${TAG[@]}" -f "$TMP/own.values.yaml" --set 'databases[0].binding.previous=mounted/data/shared-data/sa/shop-api/binding-database/e1'

echo "[capability-contexts] PASS"
