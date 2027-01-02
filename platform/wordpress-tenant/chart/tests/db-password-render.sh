#!/usr/bin/env bash
# bp-wordpress-tenant — the database owner password reaches the WordPress pods
# and Jobs as a mounted file, never through a Secret reference (SEC-213).
#
# The value is one synced value of platform/secrets-lib
# (templates/generated-secrets.yaml, _helpers.tpl bp-wordpress-tenant.dbOwner).
# Cases, each read from a `helm template` render:
#
#   D1  no pod template of the chart names the password: no env entry
#       WORDPRESS_DB_PASSWORD or WP_DB_PASSWORD, and the only secretKeyRef
#       left is the sign-on client secret of the oidc-config Job;
#   D2  the Deployment, the oidc-config Job and the admin-user Job each mount
#       volume db-password (CSI driver secrets-store.csi.k8s.io, read-only,
#       SecretProviderClass <fullname>-db-password) at /var/run/secrets/openova
#       in the container that reads it, and run as the service account the
#       mounted copy is written for;
#   D3  the SecretProviderClass (provider openbao, role workload, audience
#       openbao, no secretObjects) reads object db-password: in one region
#       (SEC-290) at db/static-creds/<ns>.<service account>.<database>, the
#       static role of the database engine, and no birth Job copies the
#       owner's password; in two regions at exactly the path the library's
#       birth Job copies the value to;
#   D4  the ExternalSecret of the value carries register id
#       wordpress-db-owner and writes the kubernetes.io/basic-auth Secret
#       (username the owner, password the value) that the CNPG Cluster names
#       in bootstrap.initdb.secret;
#   D5  one region: the seed Job seeds from CNPG's own <cluster>-app;
#   D6  the WordPress container gets WORDPRESS_DB_PASSWORD_FILE from the
#       ConfigMap it loads (envFrom), naming the mounted file; the Jobs'
#       scripts read the same file;
#   D7  two regions: the primary seeds from the shared Secret and pushes the
#       value to the peer's store only (PushSecret <name>-e1, vault-<peer>);
#       the replica renders no seed and no PushSecret, a birth Job that only
#       copies, and reads the same store key as the primary;
#   D8  two Applications in one namespace never share a value, a
#       SecretProviderClass, a birth identity or a database binder (SEC-290);
#   D9  database.ownerPassword.epoch=2 moves the store key to e2; in one
#       region the class and the pod template stay (no pod reads the owner's
#       password, SEC-290), in two regions the mounted path moves to e2 and
#       the pod template changes (the pods roll).
#
# Every expected value is written here, not read from the render under test.
#
# Usage: bash tests/db-password-render.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cd "$CHART_DIR"

if [ ! -f charts/secrets-lib-0.1.0.tgz ] || [ ! -f charts/topology-lib-0.1.0.tgz ] || [ ! -f charts/common-0.1.3.tgz ]; then
  helm dependency build >/dev/null
fi

A="hw-me-east-215-a-rtz-prod"
B="hw-me-east-215-b-rtz-prod"
COMMON=(--namespace acme --set adminUser.email=admin@acme.example.local --api-versions postgresql.cnpg.io/v1)
TWO=(--set openova.topology.mode=active-hot-standby --set database.topology.promotion.mechanism=manual --set openova.application.name=blog)

helm template wp . "${COMMON[@]}" > "$TMP/one.yaml"
helm template wp . "${COMMON[@]}" --set database.ownerPassword.epoch=2 > "$TMP/one-e2.yaml"
helm template blog-rtz-a . "${COMMON[@]}" "${TWO[@]}" --set "openova.topology.self=$A" --set "openova.topology.primary=$A" --set "openova.topology.peers={$B}" > "$TMP/a.yaml"
helm template blog-rtz-a . "${COMMON[@]}" "${TWO[@]}" --set "openova.topology.self=$A" --set "openova.topology.primary=$A" --set "openova.topology.peers={$B}" --set database.ownerPassword.epoch=2 > "$TMP/a-e2.yaml"
helm template blog-rtz-b . "${COMMON[@]}" "${TWO[@]}" --set "openova.topology.self=$B" --set "openova.topology.primary=$A" --set "openova.topology.peers={$A}" > "$TMP/b.yaml"
helm template blog-a . "${COMMON[@]}" --set openova.application.name=blog-a > "$TMP/pa.yaml"
helm template blog-b . "${COMMON[@]}" --set openova.application.name=blog-b > "$TMP/pb.yaml"

fails=0
pass() { printf '  PASS  %s\n' "$1"; }
fail() { printf '  FAIL  %s\n' "$1"; fails=$((fails + 1)); }
# q <file> <expression>: one yq evaluation over every document of the file;
# e <file> <expression>: one per document. A string built with + from fields
# of several documents is read with e: under yq v4.44.3, q crosses the
# fields of every collected document.
q() { yq ea "$2" "$1"; }
# A failed evaluation fails the caller (set -e): an empty answer is never read
# as "none" when yq could not read the render.
e() { local o; o="$(yq e "$2" "$1")" || return 1; printf '%s\n' "$o" | grep -v -x -e "---" -e "" || true; }
# lines <file> <expression> <fixed text>: the lines of a q answer holding the text.
lines() { local o; o="$(q "$1" "$2")" || return 1; printf '%s\n' "$o" | grep -F -e "$3" || true; }

# The pod templates of the chart (the library's own Jobs excluded: they read
# Secrets by design and are covered by platform/secrets-lib's tests).
PODS='[select((.kind == "Deployment" or .kind == "Job") and .metadata.labels["secrets.openova.io/library"] != "secrets-lib")]'

# D1 — no pod template names the password; one secretKeyRef is left.
for f in one a b; do
  envs="$(q "$TMP/$f.yaml" "$PODS"' | [.[].spec.template.spec | (.containers[], .initContainers[]?) | .env[]? | select(.name == "WORDPRESS_DB_PASSWORD" or .name == "WP_DB_PASSWORD")] | length')"
  refs="$(q "$TMP/$f.yaml" "$PODS"' | [.[].spec.template.spec | (.containers[], .initContainers[]?) | .env[]? | select(.valueFrom.secretKeyRef != null) | .valueFrom.secretKeyRef.name + "/" + .valueFrom.secretKeyRef.key] | join(",")')"
  want=""
  [ "$f" = b ] || want="wordpress-oidc-client-secret/client-secret"
  if [ "$envs" = 0 ] && [ "$refs" = "$want" ]; then pass "D1 $f: no env entry carries the password; secretKeyRefs: ${refs:-none}"; else fail "D1 $f: $envs password env entries, secretKeyRefs '$refs' (want '$want')"; fi
done

# D2 — the volume, the mount and the service account, per pod template.
check_pod() {  # $1 file $2 kind/name $3 container $4 fullname $5 label
  local f="$1" kn="$2" c="$3" full="$4" sel
  sel='[select(.kind + "/" + .metadata.name == "'"$kn"'")] | .[0].spec.template.spec'
  local vol mnt sa
  vol="$(q "$f" "$sel"' | .volumes[] | select(.name == "db-password") | .csi.driver + " " + (.csi.readOnly | tostring) + " " + .csi.volumeAttributes.secretProviderClass')"
  mnt="$(q "$f" "$sel"' | .containers[] | select(.name == "'"$c"'") | .volumeMounts[] | select(.name == "db-password") | .mountPath + " " + (.readOnly | tostring)')"
  sa="$(q "$f" "$sel"' | .serviceAccountName')"
  if [ "$vol" = "secrets-store.csi.k8s.io true $full-db-password" ] && [ "$mnt" = "/var/run/secrets/openova true" ] && [ "$sa" = "$full" ]; then
    pass "D2 $5 $kn: CSI volume db-password at /var/run/secrets/openova in $c, service account $sa"
  else
    fail "D2 $5 $kn: volume '$vol', mount in $c '$mnt', service account '$sa' (fullname $full)"
  fi
}
check_pod "$TMP/one.yaml" Deployment/wp-bp-wordpress-tenant wordpress wp-bp-wordpress-tenant one
check_pod "$TMP/one.yaml" Job/wp-bp-wordpress-tenant-oidc-config oidc-config wp-bp-wordpress-tenant one
check_pod "$TMP/one.yaml" Job/wp-bp-wordpress-tenant-admin-user admin-user wp-bp-wordpress-tenant one
check_pod "$TMP/a.yaml" Deployment/blog-bp-wordpress-tenant wordpress blog-bp-wordpress-tenant a
check_pod "$TMP/b.yaml" Deployment/blog-bp-wordpress-tenant wordpress blog-bp-wordpress-tenant b

# D3 — the SecretProviderClass reads where the birth Job copies.
spc() {  # $1 file $2 name: provider role audience secretObjects
  q "$1" '[select(.kind == "SecretProviderClass" and .metadata.name == "'"$2"'")] | .[0].spec | .provider + " " + .parameters.roleName + " " + .parameters.audience + " " + (has("secretObjects") | tostring)'
}
obj() {  # $1 file $2 name: the objects of the class, one line
  q "$1" '[select(.kind == "SecretProviderClass" and .metadata.name == "'"$2"'")] | .[0].spec.parameters.objects' | yq -o=json -I=0 '.'
}
copyline() {  # $1 file: the plan lines of the birth Job that copy a Secret
  lines "$1" '[select(.kind == "ConfigMap" and .metadata.labels["secrets.openova.io/library"] == "secrets-lib" and (.data.plan | test("/etc/secrets-birth/")))] | .[].data.plan' /etc/secrets-birth/
}
d3() {  # $1 label $2 file $3 class $4 secret path $5 the birth Job's copy line, or empty for none
  local s o c w
  s="$(spc "$2" "$3")"
  o="$(obj "$2" "$3")"
  c="$(copyline "$2")"
  w='[{"objectName":"db-password","secretPath":"'"$4"'","secretKey":"password"}'
  # A static role has two logins (SOV-664): its user name is read beside its password.
  case "$4" in db/static-creds/*) w="$w"',{"objectName":"db-username","secretPath":"'"$4"'","secretKey":"username"}' ;; esac
  w="$w]"
  if [ "$s" = "openbao workload openbao false" ] \
    && [ "$o" = "$w" ] \
    && [ "$c" = "$5" ]; then
    pass "D3 $1: class $3 reads $4; the birth Job's copy: ${5:-none}"
  else
    fail "D3 $1: class '$s', objects $o, copy plan '$c' (want path $4, copy '$5')"
  fi
}
# One region (SEC-290): the static role's password of the database engine; no
# copy of the owner's password is written for the pods.
d3 one "$TMP/one.yaml" wp-bp-wordpress-tenant-db-password db/static-creds/acme.wp-bp-wordpress-tenant.wordpress ""
d3 a "$TMP/a.yaml" blog-bp-wordpress-tenant-db-password mounted/data/acme/sa/blog-bp-wordpress-tenant/blog-db-app-credentials/e1 \
  "acme/sa/blog-bp-wordpress-tenant/blog-db-app-credentials/e1 0 0 /etc/secrets-birth/copy-0/password self"
d3 b "$TMP/b.yaml" blog-bp-wordpress-tenant-db-password mounted/data/acme/sa/blog-bp-wordpress-tenant/blog-db-app-credentials/e1 \
  "acme/sa/blog-bp-wordpress-tenant/blog-db-app-credentials/e1 0 0 /etc/secrets-birth/copy-0/password self"

# D4 — the register id, the operator's Secret and the Cluster's reference.
es() {  # $1 file $2 name
  q "$1" '[select(.kind == "ExternalSecret" and .metadata.name == "'"$2"'")] | .[0] | .metadata.annotations["secrets.openova.io/register-id"] + " " + .spec.secretStoreRef.kind + "/" + .spec.secretStoreRef.name + " " + .spec.target.name + " " + .spec.target.template.type + " " + .spec.target.template.data.username + " " + .spec.target.template.data.password + " " + .spec.data[0].remoteRef.key'
}
d4() {  # $1 label $2 file $3 value name $4 cluster
  local e i
  e="$(es "$2" "$3")"
  i="$(q "$2" '[select(.kind == "Cluster" and .metadata.name == "'"$4"'")] | .[0].spec.bootstrap.initdb.secret.name')"
  if [ "$e" = "wordpress-db-owner SecretStore/openbao $3 kubernetes.io/basic-auth wordpress {{ .password }} openova/apps/acme/$3/e1" ] && [ "$i" = "$3" ]; then
    pass "D4 $1: ExternalSecret $3 (register id wordpress-db-owner) writes the Secret the Cluster's initdb names"
  else
    fail "D4 $1: ExternalSecret '$e', Cluster $4 initdb.secret '$i' (want $3)"
  fi
}
d4 one "$TMP/one.yaml" wordpress-db-app-credentials wordpress-db
d4 a "$TMP/a.yaml" blog-db-app-credentials "blog-db-$(printf '%s' "$A" | sha256sum | cut -c1-8)"

# D5 / D7 — the seed lines and the push.
seedline() {  # $1 file: the plan lines of the seed Job
  lines "$1" '[select(.kind == "ConfigMap" and .metadata.labels["secrets.openova.io/library"] == "secrets-lib" and (.data.plan | test("seed:")))] | .[].data.plan' seed:
}
push() {  # $1 file: name, stores and remote key of every PushSecret of the library
  e "$1" 'select(.kind == "PushSecret" and .metadata.labels["secrets.openova.io/library"] == "secrets-lib") | .metadata.name + " " + ([.spec.secretStoreRefs[] | .kind + "/" + .name] | join(",")) + " " + .spec.selector.secret.name + " " + .spec.data[0].match.remoteRef.remoteKey'
}
s1="$(seedline "$TMP/one.yaml")"; p1="$(push "$TMP/one.yaml")"
if [ "$s1" = "openova/apps/acme/wordpress-db-app-credentials/e1 32 0 seed:wordpress-db-app/password self" ] && [ -z "$p1" ]; then
  pass "D5 one region: seeded from CNPG's wordpress-db-app, no PushSecret"
else
  fail "D5 one region: seed '$s1', push '$p1'"
fi
sa="$(seedline "$TMP/a.yaml")"; pa="$(push "$TMP/a.yaml")"
if [ "$sa" = "openova/apps/acme/blog-db-app-credentials/e1 32 0 seed:blog-db-app-credentials/password self" ] \
  && [ "$pa" = "blog-db-app-credentials-e1 ClusterSecretStore/vault-$B blog-db-app-credentials openova/apps/acme/blog-db-app-credentials/e1" ]; then
  pass "D7 primary: seeded from the shared Secret, pushed to vault-$B only"
else
  fail "D7 primary: seed '$sa', push '$pa'"
fi
sb="$(seedline "$TMP/b.yaml")"; pb="$(push "$TMP/b.yaml")"
jb="$(q "$TMP/b.yaml" '[select(.kind == "Job" and .metadata.labels["secrets.openova.io/library"] == "secrets-lib")] | length')"
eb="$(es "$TMP/b.yaml" blog-db-app-credentials)"
ea="$(es "$TMP/a.yaml" blog-db-app-credentials)"
if [ -z "$sb" ] && [ -z "$pb" ] && [ "$jb" = 1 ] && [ "$eb" = "$ea" ]; then
  pass "D7 replica: no seed, no PushSecret, one birth Job that copies, the same ExternalSecret as the primary"
else
  fail "D7 replica: seed '$sb', push '$pb', $jb library Jobs, ExternalSecret '$eb' vs the primary's '$ea'"
fi

# D6 — the file variable and the Jobs' scripts.
cm="$(q "$TMP/one.yaml" '[select(.kind == "Deployment")] | .[0].spec.template.spec.containers[] | select(.name == "wordpress") | [.envFrom[] | .configMapRef.name] | join(",")')"
fv="$(q "$TMP/one.yaml" '[select(.kind == "ConfigMap" and .metadata.name == "wp-bp-wordpress-tenant-db-password-file")] | .[0].data | to_entries | .[] | .key + "=" + .value')"
fva="$(q "$TMP/a.yaml" '[select(.kind == "ConfigMap" and .metadata.name == "blog-bp-wordpress-tenant-db-password-file")] | .[0].data | to_entries | .[] | .key + "=" + .value')"
oc="$(q "$TMP/one.yaml" '[select(.kind == "Job" and .metadata.name == "wp-bp-wordpress-tenant-oidc-config")] | .[0].spec.template.spec.containers[0].command[2]' | grep -c -F 'WORDPRESS_DB_PASSWORD="$(cat /var/run/secrets/openova/db-password)"' || true)"
au="$(q "$TMP/one.yaml" '[select(.kind == "Job" and .metadata.name == "wp-bp-wordpress-tenant-admin-user")] | .[0].spec.template.spec.containers[0].command[2]' | grep -c -F "file_get_contents('/var/run/secrets/openova/db-password')" || true)"
if [ "$cm" = "wp-bp-wordpress-tenant-db-password-file" ] && [ "$fv" = "WORDPRESS_DB_PASSWORD_FILE=/var/run/secrets/openova/db-password
WORDPRESS_DB_USER_FILE=/var/run/secrets/openova/db-username" ] && [ "$oc" = 1 ] && [ "$au" = 1 ] && [ "$fva" = "WORDPRESS_DB_PASSWORD_FILE=/var/run/secrets/openova/db-password" ]; then
  pass "D6 WORDPRESS_DB_PASSWORD_FILE and, for a static role, WORDPRESS_DB_USER_FILE from ConfigMap $cm; both Jobs read the mounted file"
else
  fail "D6 envFrom '$cm', ConfigMap data '$fv', oidc-config reads the file: $oc, admin-user reads the file: $au; region a: '$fva'"
fi

# D8 — two Applications in one namespace: the value, class, birth and seed
# identity and Jobs, and the database engine's binder (SEC-290), by name.
names() {  # $1 file: kind/name, sorted
  e "$1" 'select((.kind == "ExternalSecret" or .kind == "SecretProviderClass" or .kind == "Role" or .kind == "RoleBinding" or .kind == "ServiceAccount" or .kind == "Job" or .kind == "ConfigMap" or .kind == "NetworkPolicy") and (.metadata.name | test("app-credentials|db-password|secrets-|openbao-db"))) | .kind + "/" + .metadata.name' | LC_ALL=C sort
}
na="$(names "$TMP/pa.yaml")"; nb="$(names "$TMP/pb.yaml")"
shared="$(LC_ALL=C comm -12 <(printf '%s\n' "$na") <(printf '%s\n' "$nb"))"
want_na='ConfigMap/blog-a-bp-wordpress-tenant-db-password-file
ConfigMap/blog-a-db-openbao-db-ca
ConfigMap/blog-a-db-openbao-db-roles
ConfigMap/blog-a-secrets-birth-openbao-ca
ConfigMap/blog-a-secrets-seed-<hash>
ConfigMap/openbao-db-bind-<hash>
ConfigMap/openbao-db-rotate-<hash>
ExternalSecret/blog-a-db-app-credentials
Job/blog-a-secrets-seed-<hash>
Job/openbao-db-bind-<hash>
NetworkPolicy/blog-a-db-allow-openbao-db-engine
Role/blog-a-openbao-db-binder
Role/blog-a-secrets-birth-seed
RoleBinding/blog-a-openbao-db-binder
RoleBinding/blog-a-secrets-birth-seed
SecretProviderClass/blog-a-bp-wordpress-tenant-db-password
ServiceAccount/blog-a-openbao-db-binder
ServiceAccount/blog-a-secrets-birth'
got_na="$(printf '%s\n' "$na" | sed 's/-[0-9a-f]\{10\}$/-<hash>/' | LC_ALL=C sort)"
if [ "$got_na" = "$want_na" ] && grep -qx 'ExternalSecret/blog-b-db-app-credentials' <<<"$nb" \
  && [ "$(printf '%s\n' "$nb" | grep -c .)" = 18 ] && [ -z "$shared" ]; then
  pass "D8 blog-a and blog-b share no value, class, birth identity or database binder (18 objects each)"
else
  fail "D8 shared: '$shared'; blog-a: $(printf '%s ' $got_na)"
fi

# D9 — an epoch raise moves the owner's key. In one region (SEC-290) no pod
# reads the owner's password: the class and the pod template stay. In
# several regions the mounted copy moves to e2 and the pods roll.
e2="$(es "$TMP/one-e2.yaml" wordpress-db-app-credentials | awk '{print $NF}')"
o1="$(obj "$TMP/one.yaml" wp-bp-wordpress-tenant-db-password)"
o2="$(obj "$TMP/one-e2.yaml" wp-bp-wordpress-tenant-db-password)"
c1="$(q "$TMP/one.yaml" '[select(.kind == "Deployment")] | .[0].spec.template.metadata.annotations["checksum/db-password"]')"
c2="$(q "$TMP/one-e2.yaml" '[select(.kind == "Deployment")] | .[0].spec.template.metadata.annotations["checksum/db-password"]')"
ea2="$(es "$TMP/a-e2.yaml" blog-db-app-credentials | awk '{print $NF}')"
oa2="$(obj "$TMP/a-e2.yaml" blog-bp-wordpress-tenant-db-password)"
ca1="$(q "$TMP/a.yaml" '[select(.kind == "Deployment")] | .[0].spec.template.metadata.annotations["checksum/db-password"]')"
ca2="$(q "$TMP/a-e2.yaml" '[select(.kind == "Deployment")] | .[0].spec.template.metadata.annotations["checksum/db-password"]')"
if [ "$e2" = "openova/apps/acme/wordpress-db-app-credentials/e2" ] && [ "$o2" = "$o1" ] \
  && [ "$o2" = '[{"objectName":"db-password","secretPath":"db/static-creds/acme.wp-bp-wordpress-tenant.wordpress","secretKey":"password"},{"objectName":"db-username","secretPath":"db/static-creds/acme.wp-bp-wordpress-tenant.wordpress","secretKey":"username"}]' ] \
  && [ -n "$c1" ] && [ "$c1" != null ] && [ "$c1" = "$c2" ] \
  && [ "$ea2" = "openova/apps/acme/blog-db-app-credentials/e2" ] \
  && [ "$oa2" = '[{"objectName":"db-password","secretPath":"mounted/data/acme/sa/blog-bp-wordpress-tenant/blog-db-app-credentials/e2","secretKey":"password"}]' ] \
  && [ -n "$ca1" ] && [ "$ca1" != null ] && [ "$ca1" != "$ca2" ]; then
  pass "D9 epoch 2: the owner's key at e2; one region keeps class and pods, two regions move the copy to e2 and roll"
else
  fail "D9 epoch 2: one region key '$e2', objects $o2, checksum '$c1' -> '$c2'; region a key '$ea2', objects $oa2, checksum '$ca1' -> '$ca2'"
fi

if [ "$fails" -ne 0 ]; then echo "FAIL: bp-wordpress-tenant database password ($fails)"; exit 1; fi
echo "PASS: bp-wordpress-tenant database password is a mounted store value, no secretKeyRef (yq $(yq --version | awk '{print $NF}'))"
