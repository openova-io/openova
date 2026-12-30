#!/usr/bin/env bash
# bp-postgres — the role passwords are born in OpenBao (SEC-231).
#
# templates/role-secrets.yaml renders, through platform/secrets-lib, one value
# per binding owner and an ExternalSecret for every Secret that carries it; no
# Secret document, no lookup, no random value in the chart.
#
#   S1  one region, primary: per owner ExternalSecret <instance>-<owner> (type
#       kubernetes.io/basic-auth, labels cnpg.io/reload and binding, keys
#       username and password, register id shared-pg-role-passwords, store key
#       openova/apps/shared-data/<role>/e1); each hub Secret and vc-mgmt copy an
#       ExternalSecret of the owner's value with its reflector annotations; the
#       seed Job seeds each value from its role Secret, key password, here only;
#       no Password, no PushSecret, no Secret document.
#   S2  primary of two regions: per owner PushSecret <role>-e1 from Secret
#       <role> into ClusterSecretStore vault-<peer>; the seed Job still writes
#       this region only (pushToPeers: no Job logs in at a peer).
#   S3  replica side of two regions: the same ExternalSecrets, reading the same
#       store keys; nothing births a value (no Job, Password, PushSecret).
#   S4  replica side without a peer: nothing of the role passwords renders.
#   S5  rolePasswords.epoch 2 moves every store key, the seed and the push to e2.
#   S6  refused: generatedSecrets set by hand; a region id that is no DNS label;
#       two region ids without self (a Hetzner label against cloudRegion ids);
#       region ids with an empty self (one id, two ids). No silent empty: each
#       message names self and the ids.
#   S7  kit slots 16a, 16c and 16d give secretRegions from the inputs slot 15a
#       gives bp-external-secrets-stores, and wait for bp-external-secrets-stores;
#       16c and 16d set rolePasswords.namespaceStores false, 16a leaves it on.
#   S8  three releases in namespace shared-data, as kit slots 16a, 16c and 16d:
#       no kind and name is rendered by two releases (Helm refuses an object
#       another release owns); one SecretStore, slot 16a's, which the
#       ExternalSecrets of the other two read.
#   S9  one region id (self that id, or self another label) and an empty
#       regions with a self keep the one-region shape: the kinds and
#       ExternalSecrets of S1, no PushSecret.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` after
# `helm dependency build`, under the yq of the release (v4.44.3); only plain
# selections and index access are used, one document at a time.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
kit="$repo/clusters/_template/bootstrap-kit"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
PW='{{ .password }}'

# get <file> <kind> <name> <path>: one field of one document ("null" when absent).
get() { K="$2" N="$3" yq e -N "select(.kind == strenv(K) and .metadata.name == strenv(N)) | $4" "$1"; }
# names <file> <kind>: the names of the documents of a kind, sorted, space-separated.
names() { local n; n="$(K="$2" yq e -N 'select(.kind == strenv(K)) | .metadata.name' "$1")" || return 1; printf '%s\n' "$n" | sort | tr '\n' ' '; }
# kinds <file>: every kind of the render, sorted and unique, space-separated.
kinds() { local n; n="$(yq e -N '.kind' "$1")" || return 1; printf '%s\n' "$n" | sort -u | tr '\n' ' '; }
render() { # render <out> <helm args...>: the role-secrets template alone
  local out="$1"; shift
  helm template shared-pg "$chart_dir" --namespace shared-data --api-versions postgresql.cnpg.io/v1 \
    -f "$tmp/bindings.yaml" --show-only templates/role-secrets.yaml "$@" > "$out"
}

cat > "$tmp/bindings.yaml" <<'YAML'
instance: { name: shared-pg, namespace: shared-data }
topology: { mode: singleton, instances: 1 }
databases:
  - name: registry
    owner: harbor
    reflect: { secretName: harbor-database-secret, namespaces: [harbor], mangledTarget: { vclusterNamespace: harbor } }
  - name: org_auth
    owner: org
    reflect: { secretName: org-database-secret, namespaces: [org-services], passwordAliases: [ORG_DB_PASSWORD] }
  - name: org_billing
    owner: org
YAML
cat > "$tmp/two.yaml" <<'YAML'
secretRegions:
  selfRegion: hw-me-east-215-a-rtz-prod
  regions: '[{"cloudRegion":"hw-me-east-215-a-rtz-prod"},{"cloudRegion":"hw-me-east-215-b-rtz-prod"}]'
topology:
  primary: { region: hw-me-east-215-a-rtz-prod }
  replica: { region: hw-me-east-215-b-rtz-prod }
YAML
sed 's/selfRegion: hw-me-east-215-a-rtz-prod/selfRegion: hw-me-east-215-b-rtz-prod/' "$tmp/two.yaml" > "$tmp/two-b.yaml"

echo "[bp-postgres] S1: one region, primary"
render "$tmp/one.yaml"
k="$(kinds "$tmp/one.yaml")"
[ "$k" = "ConfigMap ExternalSecret Job Role RoleBinding SecretStore ServiceAccount " ] && pass "kinds: $k" || fail "kinds are '$k' (no Secret, Password or PushSecret may render)"
es="$(names "$tmp/one.yaml" ExternalSecret)"
[ "$es" = "harbor-database-secret harbor-database-secret-x-harbor-x-mgmt-vcluster org-database-secret shared-pg-harbor shared-pg-org " ] \
  && pass "one ExternalSecret per role Secret (one per owner) and per hub copy" || fail "ExternalSecrets are '$es'"
for o in harbor org; do
  r="shared-pg-$o"
  got="$(get "$tmp/one.yaml" ExternalSecret "$r" '.spec.target.template.type + "|" + .spec.target.template.metadata.labels["cnpg.io/reload"] + "|" + .spec.target.template.metadata.labels["catalyst.openova.io/binding"] + "|" + .spec.target.template.data.username + "|" + .spec.target.template.data.password + "|" + .metadata.annotations["secrets.openova.io/register-id"] + "|" + .spec.data[0].remoteRef.key')"
  want="kubernetes.io/basic-auth|true|$o|$o|$PW|shared-pg-role-passwords|openova/apps/shared-data/$r/e1"
  [ "$got" = "$want" ] && pass "role Secret $r: $want" || fail "role Secret $r is '$got', want '$want'"
done
for c in harbor-database-secret:shared-pg-harbor:harbor harbor-database-secret-x-harbor-x-mgmt-vcluster:shared-pg-harbor:mgmt org-database-secret:shared-pg-org:org-services; do
  IFS=: read -r hub role ns <<< "$c"
  got="$(get "$tmp/one.yaml" ExternalSecret "$hub" '.spec.data[0].remoteRef.key + "|" + .spec.target.template.data.password + "|" + .spec.target.template.metadata.annotations["reflector.v1.k8s.emberstack.com/reflection-auto-namespaces"] + "|" + .spec.target.template.type')"
  want="openova/apps/shared-data/$role/e1|$PW|$ns|Opaque"
  [ "$got" = "$want" ] && pass "hub copy $hub reads $role's value, reflected into $ns" || fail "hub copy $hub is '$got', want '$want'"
done
got="$(get "$tmp/one.yaml" ExternalSecret org-database-secret '.spec.target.template.data.ORG_DB_PASSWORD + "|" + .spec.target.template.data.uri')"
[ "$got" = "$PW|postgresql://org:$PW@shared-pg-rw.shared-data.svc.cluster.local:5432/org_auth" ] \
  && pass "the alias and the uri carry the owner's value" || fail "alias and uri are '$got'"
plan="$(yq e -N 'select(.kind == "ConfigMap" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$"))) | .data.plan' "$tmp/one.yaml")"
want_plan="openova/apps/shared-data/shared-pg-harbor/e1 32 0 seed:shared-pg-harbor/password self
openova/apps/shared-data/shared-pg-org/e1 32 0 seed:shared-pg-org/password self"
[ "$plan" = "$want_plan" ] && pass "the seed Job seeds each value from its role Secret, here only" || fail "the seed plan is '$plan'"
seeds="$(get "$tmp/one.yaml" Role shared-pg-secrets-birth-seed '.rules[0].resourceNames | join(",")')"
[ "$seeds" = "shared-pg-harbor,shared-pg-org" ] && pass "the seed Job may read only the role Secrets" || fail "the seed Role reads '$seeds'"

echo "[bp-postgres] S2: primary of two regions"
render "$tmp/two-a.yaml" -f "$tmp/two.yaml"
ps="$(names "$tmp/two-a.yaml" PushSecret)"
[ "$ps" = "shared-pg-harbor-e1 shared-pg-org-e1 " ] && pass "one PushSecret per owner" || fail "PushSecrets are '$ps'"
for r in shared-pg-harbor shared-pg-org; do
  got="$(get "$tmp/two-a.yaml" PushSecret "$r-e1" '.spec.secretStoreRefs[0].kind + "/" + .spec.secretStoreRefs[0].name + "|" + (.spec.secretStoreRefs | length) + "|" + .spec.selector.secret.name + "|" + .spec.data[0].match.secretKey + "|" + .spec.data[0].match.remoteRef.remoteKey + "|" + .spec.updatePolicy')"
  want="ClusterSecretStore/vault-hw-me-east-215-b-rtz-prod|1|$r|password|openova/apps/shared-data/$r/e1|IfNotExists"
  [ "$got" = "$want" ] && pass "PushSecret $r-e1 writes Secret $r into the peer's store" || fail "PushSecret $r-e1 is '$got', want '$want'"
done
plan="$(yq e -N 'select(.kind == "ConfigMap" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$"))) | .data.plan' "$tmp/two-a.yaml")"
[ "$plan" = "$want_plan" ] && pass "the seed Job still writes this region only" || fail "the seed plan with a peer is '$plan'"

echo "[bp-postgres] S3: replica side of two regions"
render "$tmp/two-b-out.yaml" -f "$tmp/two-b.yaml" --set topology.side=secondary
k="$(kinds "$tmp/two-b-out.yaml")"
[ "$k" = "ConfigMap ExternalSecret SecretStore ServiceAccount " ] && pass "kinds: $k (nothing births a value)" || fail "replica kinds are '$k'"
es_b="$(names "$tmp/two-b-out.yaml" ExternalSecret)"
[ "$es_b" = "$es" ] && pass "the same ExternalSecrets as the primary" || fail "replica ExternalSecrets are '$es_b'"
got="$(get "$tmp/two-b-out.yaml" ExternalSecret org-database-secret '.spec.data[0].remoteRef.key + "|" + .spec.target.template.data.host')"
[ "$got" = "openova/apps/shared-data/shared-pg-org/e1|shared-pg-mesh-rw.shared-data.svc.cluster.local" ] \
  && pass "a hub reads the owner's pushed value and names the -mesh-rw write alias" || fail "replica hub is '$got'"

echo "[bp-postgres] S4: replica side without a peer"
rc=0
helm template shared-pg "$chart_dir" --namespace shared-data --api-versions postgresql.cnpg.io/v1 \
  -f "$tmp/bindings.yaml" --set topology.side=secondary > "$tmp/lone.yaml" 2> "$tmp/lone.err" || rc=$?
[ "$rc" = 0 ] || { cat "$tmp/lone.err"; fail "the replica render without a peer errored"; }
k="$(kinds "$tmp/lone.yaml")"
case " $k" in
  *" ExternalSecret "*|*" SecretStore "*|*" PushSecret "*|*" Password "*|*" Secret "*) fail "a replica side without a peer renders '$k'";;
  *) pass "none of the role passwords renders";;
esac

echo "[bp-postgres] S5: rolePasswords.epoch 2"
render "$tmp/e2.yaml" -f "$tmp/two.yaml" --set rolePasswords.epoch=2
got="$(get "$tmp/e2.yaml" ExternalSecret harbor-database-secret '.spec.data[0].remoteRef.key')|$(names "$tmp/e2.yaml" PushSecret)"
[ "$got" = "openova/apps/shared-data/shared-pg-harbor/e2|shared-pg-harbor-e2 shared-pg-org-e2 " ] \
  && pass "every key and push moves to e2" || fail "epoch 2 renders '$got'"

echo "[bp-postgres] S6: refused inputs"
rc=0
render "$tmp/f1.yaml" --set generatedSecrets.x.epoch=1 2> "$tmp/f1.err" || rc=$?
[ "$rc" = 1 ] && grep -q -F 'bp-postgres: generatedSecrets is computed from databases and rolePasswords (SEC-231' "$tmp/f1.err" \
  && pass "generatedSecrets set by hand is refused" || fail "generatedSecrets by hand: exit $rc, $(cat "$tmp/f1.err")"
rc=0
render "$tmp/f2.yaml" --set secretRegions.selfRegion=a --set 'secretRegions.regions[0]=Not_A_Label' 2> "$tmp/f2.err" || rc=$?
[ "$rc" = 1 ] && grep -q -F 'bp-postgres: secretRegions.regions: region id "Not_A_Label" is not a DNS label' "$tmp/f2.err" \
  && pass "a region id that is no DNS label is refused" || fail "bad region id: exit $rc, $(cat "$tmp/f2.err")"
cat > "$tmp/hz.yaml" <<'YAML'
secretRegions:
  selfRegion: hz-nbg-rtz-prod
  regions: '[{"cloudRegion":"fsn1"},{"cloudRegion":"nbg1"}]'
YAML
rc=0
render "$tmp/f3.yaml" -f "$tmp/hz.yaml" --set topology.side=secondary 2> "$tmp/f3.err" || rc=$?
[ "$rc" = 1 ] && grep -q -F 'bp-postgres: secretRegions.selfRegion "hz-nbg-rtz-prod" is none of the region ids fsn1, nbg1 of secretRegions.regions' "$tmp/f3.err" \
  && pass "two region ids without self are refused, not rendered as no peer" || fail "self outside two regions: exit $rc, $(cat "$tmp/f3.err")"
# empty_self <case> <ids as the message names them> <regions>: refused, the message names both.
empty_self() {
  printf 'secretRegions:\n  selfRegion: ""\n  regions: %s\n' "'$3'" > "$tmp/$1-in.yaml"
  rc=0
  render "$tmp/$1.yaml" -f "$tmp/$1-in.yaml" 2> "$tmp/$1.err" || rc=$?
  [ "$rc" = 1 ] && grep -q -F "bp-postgres: secretRegions.selfRegion \"\" is empty while secretRegions.regions holds the region ids $2: the own id of this region must be one of them (SEC-231)" "$tmp/$1.err" \
    && pass "region ids $2 with an empty self are refused, not rendered as no peer" || fail "empty self with ids $2: exit $rc, $(cat "$tmp/$1.err")"
}
empty_self f4 fsn1 '[{"cloudRegion":"fsn1"}]'
empty_self f5 'fsn1, nbg1' '[{"cloudRegion":"fsn1"},{"cloudRegion":"nbg1"}]'

echo "[bp-postgres] S7: kit slots 16a, 16c and 16d"
stores="$(yq e -N 'select(.kind == "HelmRelease") | .spec.values.peerStores.selfRegion + "|" + .spec.values.peerStores.regions' "$kit/15a-external-secrets-stores.yaml")"
[ "$stores" = '${SOVEREIGN_REGION_CANONICAL_LABEL:-}|${SOVEREIGN_REGIONS_JSON:-}' ] || fail "slot 15a's peer store inputs are '$stores'"
for s in 16a-bp-postgres-shared 16c-bp-postgres-shared-b 16d-bp-postgres-shared-c; do
  got="$(yq e -N "select(.kind == \"HelmRelease\" and .metadata.name == \"${s#*-}\")"' | .spec.values.secretRegions.selfRegion + "|" + .spec.values.secretRegions.regions' "$kit/$s.yaml")"
  [ "$got" = "$stores" ] && pass "$s gives secretRegions from slot 15a's inputs" || fail "$s secretRegions are '$got', slot 15a gives '$stores'"
  dep="$(yq e -N "select(.kind == \"HelmRelease\" and .metadata.name == \"${s#*-}\")"' | .spec.dependsOn[] | select(.name == "bp-external-secrets-stores") | .namespace' "$kit/$s.yaml")"
  [ "$dep" = flux-system ] && pass "$s waits for bp-external-secrets-stores" || fail "$s does not depend on flux-system/bp-external-secrets-stores ('$dep')"
done
for s in 16a-bp-postgres-shared:null 16c-bp-postgres-shared-b:false 16d-bp-postgres-shared-c:false; do
  f="${s%%:*}"; want="${s##*:}"
  got="$(yq e -N "select(.kind == \"HelmRelease\" and .metadata.name == \"${f#*-}\")"' | .spec.values.rolePasswords.namespaceStores' "$kit/$f.yaml")"
  [ "$got" = "$want" ] && pass "$f: rolePasswords.namespaceStores is $want" || fail "$f: rolePasswords.namespaceStores is '$got', want '$want' (slot 16a alone renders the reader of shared-data)"
done

echo "[bp-postgres] S8: three releases in one namespace, as kit slots 16a, 16c and 16d"
for r in shared-pg:harbor:true shared-pg-b:grafana:false shared-pg-c:org:false; do
  IFS=: read -r rel own st <<< "$r"
  helm template "$rel" "$chart_dir" --namespace shared-data --api-versions postgresql.cnpg.io/v1 \
    --set instance.name="$rel" --set "databases[0].name=db_$own" --set "databases[0].owner=$own" \
    --set "databases[0].reflect.secretName=$own-database-secret" --set "databases[0].reflect.namespaces[0]=$own" \
    --set rolePasswords.namespaceStores="$st" > "$tmp/ns-$rel.yaml"
  awk '/^kind: /{k=$2; m=0} /^metadata:/{m=1} m && /^  name: /{n=$2; gsub(/"/, "", n); print k " " n; m=0}' "$tmp/ns-$rel.yaml" | sort -u > "$tmp/ns-$rel.ids"
done
dups="$(cat "$tmp/ns-shared-pg.ids" "$tmp/ns-shared-pg-b.ids" "$tmp/ns-shared-pg-c.ids" | sort | uniq -d | tr '\n' ' ')"
[ -z "$dups" ] && pass "no kind and name is rendered by two releases" || fail "rendered by more than one release: $dups"
n="$(cat "$tmp/ns-shared-pg.yaml" "$tmp/ns-shared-pg-b.yaml" "$tmp/ns-shared-pg-c.yaml" | grep -c -x -F 'kind: SecretStore' || true)"
a="$(grep -c -x -F 'kind: SecretStore' "$tmp/ns-shared-pg.yaml" || true)"
[ "$n|$a" = "1|1" ] && pass "one SecretStore in the namespace, slot 16a's" || fail "SecretStores: $n in all, $a in shared-pg"
for rel in shared-pg-b:grafana shared-pg-c:org; do
  IFS=: read -r r own <<< "$rel"
  got="$(get "$tmp/ns-$r.yaml" ExternalSecret "$r-$own" '.spec.secretStoreRef.kind + "/" + .spec.secretStoreRef.name')"
  [ "$got" = "SecretStore/openbao" ] && pass "$r reads its role password through that store" || fail "$r's ExternalSecret $r-$own reads '$got'"
done

echo "[bp-postgres] S9: one region id and an empty regions keep the one-region shape"
k1="$(kinds "$tmp/one.yaml")"
for c in own:hw-me-east-215-a-rtz-prod:'[{"cloudRegion":"hw-me-east-215-a-rtz-prod"}]' label:hz-fsn-rtz-prod:'[{"cloudRegion":"fsn1"}]' none:hz-fsn-rtz-prod:''; do
  f="${c%%:*}"; rest="${c#*:}"; self="${rest%%:*}"; regions="${rest#*:}"
  printf 'secretRegions:\n  selfRegion: %s\n  regions: %s\n' "$self" "'$regions'" > "$tmp/one-$f-in.yaml"
  rc=0
  render "$tmp/one-$f.yaml" -f "$tmp/one-$f-in.yaml" 2> "$tmp/one-$f.err" || rc=$?
  if [ "$rc" != 0 ]; then fail "self $self, regions '$regions': exit $rc, $(cat "$tmp/one-$f.err")"; continue; fi
  got="$(kinds "$tmp/one-$f.yaml")|$(names "$tmp/one-$f.yaml" ExternalSecret)|$(grep -c -x -F 'kind: PushSecret' "$tmp/one-$f.yaml" || true)"
  [ "$got" = "$k1|$es|0" ] && pass "self $self, regions '$regions': the one-region shape, no peer" || fail "self $self, regions '$regions' renders '$got', want '$k1|$es|0'"
done

[ "$FAIL" = 0 ] || { echo "FAIL: bp-postgres role passwords (SEC-231)"; exit 1; }
echo "PASS: bp-postgres role passwords (SEC-231)"
