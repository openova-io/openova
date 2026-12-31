#!/usr/bin/env bash
# secrets-lib — a static role of the database engine for a consumer of another
# namespace (SEC-292): openova.dbBinder's static entries with a namespace, its
# peers, openova.dbCopyPath and openova.dbCredentials' dbNamespace.
#
# A fixture chart holds the library in charts/ and renders release fx:
#
#   C1  the uses that name no other namespace render byte for byte as before
#       SEC-292: the binder of one region (namespace acme, Cluster
#       wordpress-db, a static and a dynamic entry), the binder across
#       regions in the owner and in a standby region, and the consumer of a
#       static role and of a dynamic user; each render's sha256 is pinned (a
#       change of the binder for every caller moves the pins with it; the two
#       renders across regions hold the rotator, which keeps a static role
#       while the views of the regions disagree: SOV-653 moved their pins);
#   C2  one region, Cluster shared-pg of namespace shared-data, the static
#       entries of Keycloak and Harbor: the roles ConfigMap holds each with
#       its namespace; a ServiceAccount of the consumer's name in
#       shared-data, no token mount, the copy's identity; per entry a
#       VaultDynamicSecret that reads db/static-creds/<ns>.<sa>.<db> as that
#       account and a PushSecret that writes username and password into
#       vault-region1 at openova/apps/shared-data/db.static/<consumer ns>/
#       <sa>/<db>; with peers, one more pair per peer into its store; across
#       regions the owner writes it into every region's store;
#   C3  the combinations (one region, owner, standby; no peer or peers; an
#       entry of the Cluster's namespace, of another, both), each with the
#       count of copy identities, generators and copy PushSecrets below;
#   C4  the consumer: dbNamespace of another namespace reads the copy at
#       secret/data/openova/apps/<db ns>/db.static/<its ns>/<sa>/<db>, in one
#       region and across regions; dbNamespace of its own namespace renders
#       as none; openova.dbCopyPath gives that same path;
#   C5  each refused input fails the render with its sentence;
#   C6  openova.envFromFiles exports each compose line after the map is read
#       and before exec, and refuses compose that is no list and a line that
#       is not NAME=value on one line.
#
# Every expected value is written here, not read from the render under test.
# Tools: helm, yq (v4.44.3: plain selections, one document at a time), jq,
# sha256sum.
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail

LIB="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

FX="$TMP/fx"
mkdir -p "$FX/templates" "$FX/charts"
cp -R "$LIB" "$FX/charts/secrets-lib"
printf 'apiVersion: v2\nname: fx\nversion: 0.1.0\n' > "$FX/Chart.yaml"
cat > "$FX/templates/all.yaml" <<'EOF'
{{- $in := dict "ctx" . "cluster" .Values.cluster "static" .Values.static "dynamic" .Values.dynamic }}
{{- if hasKey .Values "regions" }}{{ $_ := set $in "regions" .Values.regions }}{{ end }}
{{- if hasKey .Values "peers" }}{{ $_ := set $in "peers" .Values.peers }}{{ end }}
{{- include "openova.dbBinder" $in }}
{{- with .Values.consumer }}
{{- $c := dict "ctx" $ "name" "app-db" "serviceAccount" .serviceAccount "database" .database "mode" .mode "regions" $.Values.regions }}
{{- if hasKey . "dbNamespace" }}{{ $_ := set $c "dbNamespace" .dbNamespace }}{{ end }}
{{- include "openova.dbCredentials" $c }}
{{- end }}
{{- with .Values.copyPath }}
---
# copy-path: {{ include "openova.dbCopyPath" . }}
{{- end }}
EOF
printf 'cluster: wordpress-db\nstatic: []\ndynamic: []\n' > "$FX/values.yaml"
render() { local ns="$1"; shift; helm template fx "$FX" --namespace "$ns" "$@"; }
one() { yq e "$2" "$1" | grep -v -x -e '---' -e '' || true; }  # one answer per document
reg() { printf '{"name":"app","self":"%s","primary":"%s","peers":["%s"]}' "$1" "$2" "$3"; }

# C1
WP='static=[{"serviceAccount":"wordpress","database":"wordpress","role":"wordpress_app","setRole":"wordpress"}]'
RP='dynamic=[{"serviceAccount":"reports","database":"wordpress","mode":"ro","ttl":"2m"}]'
AP='static=[{"serviceAccount":"app","database":"appdb","role":"app_user","setRole":"appdb_owner"}]'
AR='dynamic=[{"serviceAccount":"reports","database":"appdb","mode":"ro"}]'
while read -r label want args; do
  # shellcheck disable=SC2086
  if ! eval "render acme $args" > "$TMP/c1.yaml" 2> "$TMP/c1.err"; then fail "C1 $label: the render errors: $(tail -n 1 "$TMP/c1.err")"; continue; fi
  grep -q "^kind: " "$TMP/c1.yaml" || { fail "C1 $label renders no object"; continue; }
  got="$(sha256sum < "$TMP/c1.yaml" | cut -c1-64)"
  if [ "$got" = "$want" ]; then pass "C1 $label renders as before SEC-292, with the OpenBao listener trust of SEC-330 and a binder Job that never gives up"
  else fail "C1 $label: the render changed (sha256 $got, before $want): a use that names no other namespace must render byte for byte as before"; fi
done <<EOF
binder,one-region 31772e1b11470a5bcc7f15fae9e90dda505b631d2fcee0fb0b2098f9811b77d7 --set cluster=wordpress-db --set-json '$WP' --set-json '$RP'
binder,owner ede16d456034f9af7d9ff92e6199f6ec016d1d75d31481cbae4d6b9698fdc473 --set cluster=app-db --set-json '$AP' --set-json '$AR' --set-json 'regions=$(reg a a b)' --set-json 'consumer={"serviceAccount":"app","database":"appdb","mode":"static"}'
binder,standby 78d6330087947a62a0343370696ec04d9f9cc180a587a6d46793bc8f0fa676d4 --set cluster=app-db --set-json '$AP' --set-json '$AR' --set-json 'regions=$(reg b a a)' --set-json 'consumer={"serviceAccount":"app","database":"appdb","mode":"static"}'
consumer,static 63e971eec9ecead059553e4ed9b6919cd93e4a66d2534aa5de1cadc704bf65aa --set-json 'consumer={"serviceAccount":"app","database":"appdb","mode":"static"}'
consumer,ro 99b67c272f32d59f5cb6496591d5fdf87f74408fbfec316acf7107daf2f42d46 --set-json 'consumer={"serviceAccount":"reports","database":"appdb","mode":"ro"}'
EOF

# C2
KC='{"serviceAccount":"keycloak","namespace":"keycloak","database":"keycloak","role":"keycloak_app","setRole":"keycloak"}'
HB='{"serviceAccount":"harbor-core","namespace":"harbor","database":"registry","role":"harbor_app","setRole":"harbor"}'
render shared-data --set cluster=shared-pg --set-json "static=[$KC,$HB]" > "$TMP/c2.yaml"
render shared-data --set cluster=shared-pg --set-json "static=[$KC,$HB]" --set-json 'peers=["region2"]' > "$TMP/c2p.yaml"
roles="$(one "$TMP/c2.yaml" 'select(.kind == "ConfigMap" and .metadata.name == "shared-pg-openbao-db-roles") | .data | to_entries | .[] | .key + " " + .value')"
want='shared-data.harbor-core.registry {"database":"registry","namespace":"harbor","role":"harbor_app","serviceAccount":"harbor-core","setRole":"harbor"}
shared-data.keycloak.keycloak {"database":"keycloak","namespace":"keycloak","role":"keycloak_app","serviceAccount":"keycloak","setRole":"keycloak"}'
[ "$roles" = "$want" ] && pass "C2 the roles ConfigMap holds each entry with its namespace" || fail "C2 the roles ConfigMap holds: $roles"
sas="$(one "$TMP/c2.yaml" 'select(.kind == "ServiceAccount" and .metadata.labels["app.kubernetes.io/name"] == "openbao-db-copy") | .metadata.namespace + "/" + .metadata.name + " " + (.automountServiceAccountToken | tostring)')"
[ "$sas" = "shared-data/harbor-core false
shared-data/keycloak false" ] && pass "C2 the copy identities: harbor-core and keycloak of shared-data, no token mount" || fail "C2 the copy identities are: $sas"
copy() { printf 'shared-pg-db-copy-%s' "$(printf '%s' "$1" | sha256sum | cut -c1-10)"; }
HC="$(copy shared-data.harbor-core.registry)"; KCC="$(copy shared-data.keycloak.keycloak)"
gen() { one "$1" 'select(.kind == "VaultDynamicSecret") | .metadata.name + " " + .spec.path + " " + .spec.provider.auth.kubernetes.role + " " + .spec.provider.auth.kubernetes.serviceAccountRef.name + " " + (.spec.provider.auth.kubernetes.serviceAccountRef.audiences | join(",")) + " " + .metadata.labels["secrets.openova.io/db-cluster"]' | sort; }
push() { one "$1" 'select(.kind == "PushSecret") | .metadata.name + " " + .spec.selector.generatorRef.name + " " + ([.spec.secretStoreRefs[] | .name] | join(",")) + " " + ([.spec.data[] | .match.secretKey + ">" + .match.remoteRef.remoteKey + "#" + .match.remoteRef.property] | join(" "))' | sort; }
HK=openova/apps/shared-data/db.static/harbor/harbor-core/registry; KK=openova/apps/shared-data/db.static/keycloak/keycloak/keycloak
wantgen="$(printf '%s\n' "$HC db/static-creds/shared-data.harbor-core.registry workload harbor-core openbao shared-pg" "$KCC db/static-creds/shared-data.keycloak.keycloak workload keycloak openbao shared-pg" | sort)"
wantpush="$(printf '%s\n' "$HC $HC vault-region1 username>$HK#username password>$HK#password" "$KCC $KCC vault-region1 username>$KK#username password>$KK#password" | sort)"
[ "$(gen "$TMP/c2.yaml")" = "$wantgen" ] && pass "C2 a generator per entry reads its role as the copy identity" || fail "C2 the generators: $(gen "$TMP/c2.yaml" | tr '\n' ';')"
[ "$(push "$TMP/c2.yaml")" = "$wantpush" ] && pass "C2 a PushSecret per entry writes the copy into vault-region1 at the consumer's key" || fail "C2 the PushSecrets: $(push "$TMP/c2.yaml" | tr '\n' ';')"
wantgen2="$(printf '%s\n' "$wantgen" "$HC-region2 db/static-creds/shared-data.harbor-core.registry workload harbor-core openbao shared-pg" "$KCC-region2 db/static-creds/shared-data.keycloak.keycloak workload keycloak openbao shared-pg" | sort)"
wantpush2="$(printf '%s\n' "$wantpush" "$HC-region2 $HC-region2 vault-region2 username>$HK#username password>$HK#password" "$KCC-region2 $KCC-region2 vault-region2 username>$KK#username password>$KK#password" | sort)"
if [ "$(gen "$TMP/c2p.yaml")" = "$wantgen2" ] && [ "$(push "$TMP/c2p.yaml")" = "$wantpush2" ]; then pass "C2 peer region2: one more pair per entry, into vault-region2"
else fail "C2 with peer region2 the generators: $(gen "$TMP/c2p.yaml" | tr '\n' ';') the PushSecrets: $(push "$TMP/c2p.yaml" | tr '\n' ';')"; fi
render shared-data --set cluster=shared-pg --set-json "static=[$HB]" --set-json "regions=$(reg a a b)" > "$TMP/c2o.yaml"
HO="app-db-copy-$(printf '%s' shared-data.harbor-core.registry | sha256sum | cut -c1-10)"
got="$(push "$TMP/c2o.yaml" | grep -e '-db-copy-' || true)"
[ "$got" = "$HO $HO vault-region1,vault-b username>$HK#username password>$HK#password" ] \
  && pass "C2 across regions the owner writes the copy into every region's store at the consumer's key" || fail "C2 across regions the owner's copy PushSecrets: $got"

# C2, a release of an Organization's Application (SEC-632): vault-region1 serves
# no namespace of an Organization, so this region's store is the namespace's own.
ownstore() { one "$1" 'select(.kind == "PushSecret") | [.spec.secretStoreRefs[] | .kind + "/" + .name] | join(",")' | sort -u | tr '\n' ' '; }
render shared-data --set cluster=shared-pg --set-json "static=[$HB]" --set-json 'peers=["region2"]' --set openova.application.name=shop > "$TMP/c2app.yaml"
render shared-data --set cluster=shared-pg --set-json "static=[$HB]" --set-json "regions=$(reg a a b)" --set openova.application.name=shop > "$TMP/c2appo.yaml"
got="$(ownstore "$TMP/c2app.yaml")/ $(ownstore "$TMP/c2appo.yaml")"
[ "$got" = "ClusterSecretStore/vault-region2 SecretStore/openbao / SecretStore/openbao,ClusterSecretStore/vault-b " ] \
  && pass "C2 in an Organization the push goes through the namespace's SecretStore openbao, a peer's through its peer store" || fail "C2 in an Organization the PushSecrets name: $got"

# C3: mode, peers, entries -> copy identities, generators, copy PushSecrets.
LOC='{"serviceAccount":"hub","database":"hub","role":"hub_app"}'
count() { printf '%s %s %s' \
  "$(one "$1" 'select(.kind == "ServiceAccount" and .metadata.labels["app.kubernetes.io/name"] == "openbao-db-copy") | .metadata.name' | grep -c . || true)" \
  "$(one "$1" 'select(.kind == "VaultDynamicSecret") | .metadata.name' | grep -c . || true)" \
  "$(one "$1" 'select(.kind == "PushSecret") | .metadata.name' | grep -c -e '-db-copy-' || true)"; }
while read -r mode peers entries want; do
  lbl="$(printf '%s' "$entries" | sed 's/\$LOC/own/g; s/\$HB/harbor/g; s/\$KC/keycloak/g')"
  args=(--set cluster=shared-pg --set-json "static=[$(eval "printf '%s' \"$entries\"")]")
  case "$mode" in owner) args+=(--set-json "regions=$(reg a a b)") ;; standby) args+=(--set-json "regions=$(reg b a a)") ;; esac
  [ "$peers" = - ] || args+=(--set-json "peers=$peers")
  if ! render shared-data "${args[@]}" > "$TMP/c3.yaml" 2> "$TMP/c3.err"; then fail "C3 $mode $peers $lbl: the render errors: $(tail -n 1 "$TMP/c3.err")"; continue; fi
  got="$(count "$TMP/c3.yaml")"
  [ "$got" = "${want//,/ }" ] && pass "C3 $mode, peers $peers, entries $lbl: $got" \
    || fail "C3 $mode, peers $peers, entries $lbl: copy identities, generators and copy PushSecrets are $got, want ${want//,/ }"
done <<'EOF'
one - $LOC 0,0,0
one - $HB 1,1,1
one - $LOC,$HB 1,1,1
one ["region2"] $LOC 0,0,0
one ["region2"] $HB 1,2,2
one ["region2","region3"] $LOC,$HB,$KC 2,6,6
owner - $LOC 0,1,1
owner - $LOC,$HB 1,2,2
owner ["region9"] $LOC,$HB 1,2,2
standby - $LOC,$HB 1,0,0
EOF

# C4
CP='secret/data/openova/apps/shared-data/db.static/harbor/harbor-core/registry'
paths() { one "$1" 'select(.kind == "SecretProviderClass") | .spec.parameters.objects' | yq -o=json -I=0 '[.[] | .objectName + " " + .secretPath + " " + .secretKey]'; }
want="[\"username $CP username\",\"password $CP password\"]"
H='consumer={"serviceAccount":"harbor-core","database":"registry","mode":"static","dbNamespace":"shared-data"}'
render harbor --set-json "$H" > "$TMP/c4a.yaml"
render harbor --set-json "$H" --set-json "regions=$(reg b a a)" > "$TMP/c4b.yaml"
[ "$(paths "$TMP/c4a.yaml")" = "$want" ] && pass "C4 one region: the consumer of another namespace reads the copy in its store" || fail "C4 one region reads: $(paths "$TMP/c4a.yaml")"
[ "$(paths "$TMP/c4b.yaml")" = "$want" ] && pass "C4 a standby region: the same path" || fail "C4 a standby region reads: $(paths "$TMP/c4b.yaml")"
render harbor --set-json 'consumer={"serviceAccount":"harbor-core","database":"registry","mode":"static","dbNamespace":"harbor"}' > "$TMP/c4c.yaml"
render harbor --set-json 'consumer={"serviceAccount":"harbor-core","database":"registry","mode":"static"}' > "$TMP/c4d.yaml"
cmp -s "$TMP/c4c.yaml" "$TMP/c4d.yaml" && pass "C4 dbNamespace of its own namespace renders as none" || fail "C4 dbNamespace of its own namespace renders other than none"
render harbor --set-json 'copyPath={"dbNamespace":"shared-data","namespace":"harbor","serviceAccount":"harbor-core","database":"registry"}' > "$TMP/c4e.yaml"
got="$(sed -n 's/^# copy-path: //p' "$TMP/c4e.yaml")"
[ "$got" = "$CP" ] && pass "C4 openova.dbCopyPath gives the copy's path" || fail "C4 openova.dbCopyPath gives '$got', want '$CP'"

# C5
refuse() {  # $1 label $2 sentence, rest: render args
  local l="$1" m="$2"; shift 2
  if render "$@" > "$TMP/f.out" 2>&1; then fail "$l rendered"; elif grep -q -F -- "$m" "$TMP/f.out"; then pass "$l refused: $m"
  else fail "$l refused without '$m': $(tail -n 1 "$TMP/f.out")"; fi
}
refuse "C5 a namespace that is no DNS label" 'the namespace "Harbor" of the static entry of harbor-core/registry is not a namespace name (a DNS label)' \
  shared-data --set cluster=shared-pg --set-json 'static=[{"serviceAccount":"harbor-core","namespace":"Harbor","database":"registry","role":"harbor_app"}]'
refuse "C5 a static entry of its own namespace and one of another, one account" 'service account app of namespace shared-data names an entry of its own namespace and copies the static role of namespace harbor' \
  shared-data --set cluster=shared-pg --set-json 'static=[{"serviceAccount":"app","database":"hub","role":"hub_app"},{"serviceAccount":"app","namespace":"harbor","database":"registry","role":"harbor_app"}]'
refuse "C5 a dynamic entry and a static one of another namespace, one account" 'service account harbor-core of namespace shared-data names an entry of its own namespace and copies the static role of namespace harbor' \
  shared-data --set cluster=shared-pg --set-json "static=[$HB]" --set-json 'dynamic=[{"serviceAccount":"harbor-core","database":"registry","mode":"ro"}]'
refuse "C5 peers that are no list" 'peers must be a list of region ids' shared-data --set cluster=shared-pg --set-json "static=[$HB]" --set peers=region2
refuse "C5 a peer that is no region id" 'peer "Region2" is not a region id (a DNS label)' shared-data --set cluster=shared-pg --set-json "static=[$HB]" --set-json 'peers=["Region2"]'
refuse "C5 a dynamic user of another namespace" 'harbor-core of namespace harbor asks for mode "ro" of database registry of namespace shared-data: a consumer of another namespace reads only the copy of its static role (mode static)' \
  harbor --set-json 'consumer={"serviceAccount":"harbor-core","database":"registry","mode":"ro","dbNamespace":"shared-data"}'
refuse "C5 a dbNamespace that is no namespace name" 'dbNamespace "shared_data" is not a namespace name' \
  harbor --set-json 'consumer={"serviceAccount":"harbor-core","database":"registry","mode":"static","dbNamespace":"shared_data"}'

# C6: the compose lines of openova.envFromFiles (the shim of Grafana's and
# PowerDNS-Admin's connection strings) and its two refusals.
cat > "$FX/templates/shim.yaml" <<'EOF2'
{{- with .Values.shim }}
apiVersion: v1
kind: Pod
metadata: {name: shim}
spec:
  containers:
    - name: app
      {{- include "openova.envFromFiles" . | nindent 6 }}
{{- end }}
EOF2
SH='shim={"map":{"DB_USER":"username","DB_PASSWORD":"password"},"exec":["app","serve"],"compose":["DB_URI=postgresql://$DB_USER:$DB_PASSWORD@db:5432/app"]}'
render acme --set-json "$SH" > "$TMP/c6.yaml"
got="$(one "$TMP/c6.yaml" 'select(.kind == "Pod") | .spec.containers[0].args[0]')"
want='set -eu
while IFS='"'"'='"'"' read -r var file; do
  [ -n "$var" ] || continue
  [ -r "/var/run/secrets/openova/$file" ] || { echo "openova: secret file $file is not mounted" >&2; exit 78; }
  export "$var=$(cat "/var/run/secrets/openova/$file")"
done <<'"'"'OPENOVA_ENV_MAP'"'"'
DB_PASSWORD=password
DB_USER=username
OPENOVA_ENV_MAP
export DB_URI=postgresql://$DB_USER:$DB_PASSWORD@db:5432/app
exec '"'"'app'"'"' '"'"'serve'"'"''
[ "$got" = "$want" ] && pass "C6 a compose line is exported after the map is read and before exec" || fail "C6 the shim with a compose line is: $got"
refuse "C6 compose that is no list" 'openova.envFromFiles: compose must be a list of NAME=value lines' \
  acme --set-json 'shim={"map":{"A":"a"},"exec":["app"],"compose":"B=1"}'
refuse "C6 a compose line of two lines" 'openova.envFromFiles: compose line "B=1\nrm -rf /" is not NAME=value on one line' \
  acme --set-json 'shim={"map":{"A":"a"},"exec":["app"],"compose":["B=1\nrm -rf /"]}'
refuse "C6 a compose line that is no NAME=value" 'openova.envFromFiles: compose line "1B=1" is not NAME=value on one line' \
  acme --set-json 'shim={"map":{"A":"a"},"exec":["app"],"compose":["1B=1"]}'

[ "$FAIL" -eq 0 ] || { echo "secrets-lib db-cross-namespace: FAILED"; exit 1; }
echo "secrets-lib db-cross-namespace: all checks passed"
