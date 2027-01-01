#!/usr/bin/env bash
# bp-postgres — the owner roles once the consumers log in as static roles
# (SEC-292, templates/cluster.yaml, templates/role-secrets.yaml and the
# helpers bp-postgres.rolesRetired and bp-postgres.staticRoles).
#
#   R1  one table, side (primary, or a replica side without the pair: a
#       pre-flip secondary) x rolePasswords.retired x a static
#       entry or none: the managed roles of the Cluster (name, login, member
#       of, password Secret), the Secret bootstrap.initdb names, the binder
#       Jobs, the role Secrets and hub copies the ExternalSecrets write, and the
#       Secrets the replica's hub sentinel expects. Retired, no owner logs in,
#       no role names a password Secret, nor does initdb, nothing is written
#       and the sentinel expects nothing; the static role stays, a member of
#       its owner. A pre-flip secondary renders no Cluster (SOV-649), so no
#       role, no initdb and no binder; its sentinel still expects the Secrets.
#   R2  kit slots 16a, 16c and 16d (their values, the shared database on),
#       retired: each owner of the slot's databases is declared login false,
#       no role of the Cluster names a password Secret, initdb names none, and
#       each static entry of the slot is a login role, a member of the owner
#       of its database in the slot's databases (its setRole equals that
#       owner, its role is <owner>_app), and the function test's role
#       (databaseCredentials.functionTest) is a login role of no membership.
#   R3  one region (no pair), a static entry of another namespace: the
#       binder's copies of it, into vault-region1 and into vault-<peer> for each
#       peer of secretRegions on the primary side; none on a pre-flip
#       secondary; vault-region1 only with one region id or none.
#   R4  kit slots 16a, 16c and 16d x side x retired x regions: which slot
#       renders ServiceAccount eso-reader and ConfigMap openbao-listener-trust,
#       with which the namespace's login to a peer region is minted (SEC-640).
#       With a peer slot 16a renders both, retired or not, on both sides, and
#       never two slots; in the primary region the slots still push to the
#       peer once retired, so the login is needed then. Without a peer the
#       retired slots render neither.
#
# Usage: bash tests/owner-roles-retired.sh [CHART_DIR] (after the chart's
# dependencies are built). Needs: helm, yq v4 (plain selections, one document
# at a time). No cluster.
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
kit="$(cd "$chart_dir/../../.." && pwd)/clusters/_template/bootstrap-kit"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
one() { yq e "$2" "$1" | grep -v -x -e '---' -e '' || true; }
roles='select(.kind == "Cluster") | (.spec.managed.roles // []) | map(.name + ":" + (.login | tostring) + ":" + ((.inRoles // []) | join(",")) + ":" + (.passwordSecret.name // "-")) | join(" ")'
# initof <render>: the Secret bootstrap.initdb of the Cluster names, "-" for
# none (yq's alternative operator after select answers for every document).
initof() { one "$1" 'select(.kind == "Cluster") | .spec.bootstrap.initdb.secret.name' | sed 's/^null$/-/'; }

cat > "$tmp/base.yaml" <<'YAML'
instance: {name: shared-pg, namespace: shared-data}
databases:
  - {name: app, owner: app, reflect: {secretName: app-database-secret, namespaces: [appns]}}
  - {name: rep, owner: rep_o}
  - {name: app2, owner: app}
YAML
cat > "$tmp/entries.yaml" <<'YAML'
databaseCredentials:
  static:
    - {serviceAccount: app, database: app, role: app_user, setRole: app}
YAML

echo "[bp-postgres] R1: side x retired x entry"
# side retired entry | managed roles | initdb Secret | binder Jobs | Secrets
# the ExternalSecrets write | EXPECTED_SECRETS of the replica's hub sentinel
# ("-": no sentinel renders)
while IFS='|' read -r row want_roles want_init want_bind want_es want_sent; do
  read -r side ret entry <<< "$row"
  args=(--namespace shared-data --api-versions postgresql.cnpg.io/v1 -f "$tmp/base.yaml" --set "topology.side=$side" --set "rolePasswords.retired=$ret")
  [ "$entry" = entry ] && args+=(-f "$tmp/entries.yaml")
  if ! helm template shared-pg "$chart_dir" "${args[@]}" > "$tmp/r.yaml" 2> "$tmp/r.err"; then
    fail "$row: the chart does not render: $(tail -n 1 "$tmp/r.err")"; continue
  fi
  want_cluster=shared-pg; [ "$side" = primary ] || want_cluster=""
  got_cluster="$(one "$tmp/r.yaml" 'select(.kind == "Cluster") | .metadata.name')"
  [ "$got_cluster" = "$want_cluster" ] || { fail "$row: the render holds the Cluster '$got_cluster', want '$want_cluster'"; continue; }
  got_roles="$(one "$tmp/r.yaml" "$roles")"
  got_init="$(initof "$tmp/r.yaml")"
  got_bind="$(one "$tmp/r.yaml" 'select(.kind == "Job") | .metadata.name' | grep -c '^openbao-db-bind-' || true)"
  got_es="$(one "$tmp/r.yaml" 'select(.kind == "ExternalSecret") | .spec.target.name' | sort | tr '\n' ' ' | sed 's/ $//')"
  got_sent="$(one "$tmp/r.yaml" 'select(.kind == "Deployment" and .metadata.name == "shared-pg-replica-hub-sentinel") | .spec.template.spec.containers[0].env[] | select(.name == "EXPECTED_SECRETS") | .value')"
  [ -n "$(one "$tmp/r.yaml" 'select(.kind == "Deployment" and .metadata.name == "shared-pg-replica-hub-sentinel") | .metadata.name')" ] || got_sent="-"
  [ "$got_roles" = "$want_roles" ] || fail "$row: the Cluster declares the roles '$got_roles', want '$want_roles'"
  [ "$got_init" = "$want_init" ] || fail "$row: bootstrap.initdb names the Secret '$got_init', want '$want_init'"
  [ "$got_bind" = "$want_bind" ] || fail "$row: $got_bind binder Jobs render, want $want_bind"
  [ "$got_es" = "$want_es" ] || fail "$row: the ExternalSecrets write '$got_es', want '$want_es'"
  [ "$got_sent" = "$want_sent" ] || fail "$row: the hub sentinel expects the Secrets '$got_sent', want '$want_sent'"
  if [ "$got_roles" = "$want_roles" ] && [ "$got_init" = "$want_init" ] && [ "$got_bind" = "$want_bind" ] && [ "$got_es" = "$want_es" ] && [ "$got_sent" = "$want_sent" ]; then
    pass "$row: $want_roles; initdb $want_init; $want_bind binder; writes '$want_es'; the sentinel expects '$want_sent'"
  fi
done <<'ROWS'
primary false none|app:true::shared-pg-app rep_o:true::shared-pg-rep-o|shared-pg-app|0|app-database-secret shared-pg-app shared-pg-rep-o|-
primary false entry|app:true::shared-pg-app rep_o:true::shared-pg-rep-o app_user:true:app:-|shared-pg-app|1|app-database-secret shared-pg-app shared-pg-rep-o|-
primary true none|app:false::- rep_o:false::-|-|0||-
primary true entry|app:false::- rep_o:false::- app_user:true:app:-|-|1||-
replica false none|||0||app-database-secret shared-pg-app shared-pg-rep-o
replica false entry|||0||app-database-secret shared-pg-app shared-pg-rep-o
replica true none|||0||
replica true entry|||0||
ROWS

echo "[bp-postgres] R2: kit slots 16a, 16c and 16d, retired"
for s in 16a-bp-postgres-shared 16c-bp-postgres-shared-b 16d-bp-postgres-shared-c; do
  n="${s#*-}"
  N="$n" yq e 'select(.kind == "HelmRelease" and .metadata.name == strenv(N)) | .spec.values' "$kit/$s.yaml" \
    | sed 's/\${SOVEREIGN_ENABLE_SHARED_PG:=false}/true/g; s/\${[A-Z_0-9]*:[=-]\([^}]*\)}/\1/g' > "$tmp/$n.values.yaml"
  rel="$(N="$n" yq e 'select(.kind == "HelmRelease" and .metadata.name == strenv(N)) | .spec.releaseName' "$kit/$s.yaml")"
  owners="$(one "$tmp/$n.values.yaml" '.databases[].owner' | awk '!seen[$0]++' | sed 's/$/:false::-/' | tr '\n' ' ' | sed 's/ $//')"
  # the member-of each static role must have is the owner of the entry's
  # database in this slot's databases, not the slot's own setRole
  statics="$(one "$tmp/$n.values.yaml" '. as $v | ((.databaseCredentials.static // [])[] | . as $e | .role + ":true:" + ([$v.databases[] | select(.name == $e.database) | .owner] | join(",")) + ":-"), (select(.databaseCredentials.functionTest == true) | "function_test:true::-")' | tr '\n' ' ' | sed 's/ $//')"
  odd="$(one "$tmp/$n.values.yaml" '. as $v | (.databaseCredentials.static // [])[] | . as $e | ([$v.databases[] | select(.name == $e.database) | .owner] | join(",")) as $o | select(.setRole != $o or .role != $o + "_app") | .namespace + ":" + .role + ":" + (.setRole // "-") + ":" + $o' | tr '\n' ' ' | sed 's/ $//')"
  [ -z "$odd" ] && pass "$s: each static entry has setRole the owner of its database and role <owner>_app" \
    || fail "$s: static entries whose setRole is not the owner of their database or whose role is not <owner>_app (namespace:role:setRole:owner): $odd"
  want="$(printf '%s %s' "$owners" "$statics" | sed 's/ $//')"
  [ -n "$owners" ] || { fail "$s: the slot lists no database owner"; continue; }
  if ! helm template "$rel" "$chart_dir" --namespace shared-data --api-versions postgresql.cnpg.io/v1 -f "$tmp/$n.values.yaml" --set rolePasswords.retired=true > "$tmp/$n.yaml" 2> "$tmp/$n.err"; then
    fail "$s: the slot's values do not render retired: $(tail -n 1 "$tmp/$n.err")"; continue
  fi
  got="$(one "$tmp/$n.yaml" "$roles")"
  [ "$got" = "$want" ] && pass "$s retired declares $want" || fail "$s retired declares the roles '$got', want '$want'"
  ps="$(one "$tmp/$n.yaml" 'select(.kind == "Cluster") | .. | select(has("passwordSecret")) | .name' | grep -c . || true)"
  [ "$ps" = 0 ] && pass "$s retired: no role names a password Secret" || fail "$s retired: $ps roles still name a password Secret"
  init="$(initof "$tmp/$n.yaml")"
  [ "$init" = "-" ] && pass "$s retired: bootstrap.initdb names no Secret" || fail "$s retired: bootstrap.initdb names Secret '$init', which nothing writes once the owners are retired"
done

echo "[bp-postgres] R3: one region, the peers of secretRegions"
# side regions | the copy PushSecrets of the binder, name>store, sorted ("-":
# none). The entry's consumer is of another namespace, so the binder copies its
# static role into this region's store and, in one region, into each peer's.
cat > "$tmp/copy.yaml" <<'YAML'
databaseCredentials:
  static:
    - {serviceAccount: app, namespace: appns, database: app, role: app_user, setRole: app}
YAML
c=shared-pg-db-copy-8697ac04d6
while IFS='|' read -r row want; do
  read -r side regions <<< "$row"
  args=(--namespace shared-data --api-versions postgresql.cnpg.io/v1 -f "$tmp/base.yaml" -f "$tmp/copy.yaml" --set "topology.side=$side")
  [ "$regions" = none ] || args+=(--set-json "secretRegions={\"selfRegion\":\"r1\",\"regions\":$regions}")
  if ! helm template shared-pg "$chart_dir" "${args[@]}" > "$tmp/c.yaml" 2> "$tmp/c.err"; then
    fail "$row: the chart does not render: $(tail -n 1 "$tmp/c.err")"; continue
  fi
  got="$(one "$tmp/c.yaml" 'select(.kind == "PushSecret" and .metadata.labels."app.kubernetes.io/name" == "openbao-db-copy") | .metadata.name + ">" + (.spec.secretStoreRefs | map(.name) | join(","))' | sort | tr '\n' ' ' | sed 's/ $//')"
  [ -n "$got" ] || got="-"
  [ "$got" = "$want" ] && pass "$row: the copies $want" || fail "$row: the copies are '$got', want '$want'"
done <<ROWS
primary ["r1","r2"]|$c-r2>vault-r2 $c>vault-region1
replica ["r1","r2"]|-
primary ["r1"]|$c>vault-region1
primary none|$c>vault-region1
ROWS

echo "[bp-postgres] R4: the reader of the namespace, kit slots, side x retired x regions"
# side retired regions | slots that render eso-reader | slots that render the
# CA mirror | a PushSecret into the peer's store renders (yes, no)
while IFS='|' read -r row want; do
  read -r side ret regions <<< "$row"
  readers=""; trusts=""; pushes=no
  for s in 16a-bp-postgres-shared 16c-bp-postgres-shared-b 16d-bp-postgres-shared-c; do
    n="${s#*-}"
    rel="$(N="$n" yq e 'select(.kind == "HelmRelease" and .metadata.name == strenv(N)) | .spec.releaseName' "$kit/$s.yaml")"
    if ! helm template "$rel" "$chart_dir" --namespace shared-data --api-versions postgresql.cnpg.io/v1 -f "$tmp/$n.values.yaml" \
      --set "topology.side=$side" --set "rolePasswords.retired=$ret" --set-json "secretRegions={\"selfRegion\":\"r1\",\"regions\":$regions}" > "$tmp/w.yaml" 2> "$tmp/w.err"; then
      fail "$row: $s does not render: $(tail -n 1 "$tmp/w.err")"; continue
    fi
    [ -z "$(one "$tmp/w.yaml" 'select(.kind == "ServiceAccount" and .metadata.name == "eso-reader" and .metadata.namespace == "shared-data") | .metadata.name')" ] || readers="$readers${s%%-*} "
    [ -z "$(one "$tmp/w.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "openbao-listener-trust" and .metadata.namespace == "shared-data") | .metadata.name')" ] || trusts="$trusts${s%%-*} "
    [ -z "$(one "$tmp/w.yaml" 'select(.kind == "PushSecret") | .spec.secretStoreRefs[].name' | grep -x vault-r2 || true)" ] || pushes=yes
  done
  got="$(echo "${readers:-- }|${trusts:-- }|$pushes" | sed 's/ |/|/g')"
  [ "$got" = "$want" ] && pass "$row: eso-reader|CA mirror|pushes to the peer = $want" || fail "$row: eso-reader|CA mirror|pushes to the peer = '$got', want '$want'"
done <<'ROWS'
primary false ["r1","r2"]|16a|16a|yes
primary true ["r1","r2"]|16a|16a|yes
replica false ["r1","r2"]|16a|16a|no
replica true ["r1","r2"]|16a|16a|no
primary false ["r1"]|16a|16a|no
primary true ["r1"]|-|-|no
ROWS

[ "$FAIL" -eq 0 ] || { echo "[bp-postgres] owner-roles-retired: FAILED"; exit 1; }
echo "[bp-postgres] owner-roles-retired: all checks passed"
