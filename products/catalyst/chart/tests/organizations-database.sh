#!/usr/bin/env bash
# bp-catalyst-platform: the Organizations' own database is there and the
# Organization service is given its connection (decision record 0049, step 1).
#
# Cases 1 to 3 hold for one region and for the writer region of two regions
# (two instances, multi-region on):
#   1. One CNPG Database: org_organizations on Cluster org-pg, in the Cluster's
#      namespace, owned by a role of its own, kept when the object is removed.
#      The Cluster's managed roles create that role with a login and without a
#      Kubernetes Secret; its pg_hba lets the role log in to this database and
#      refuses it at every other one. Neither stands in the Cluster's initdb
#      SQL, which an installed Cluster never runs again.
#   2. The Organization service gets user and password of that role, and of no
#      other, as two files of one read-only CSI volume: OpenBao's static role
#      of its own ServiceAccount, which the binder is told to set up. The
#      service mounts no Secret, and billing keeps the shared login
#      (organizations-move.sh holds what the init container gets).
#   3. Host, port and name are plain settings; the name is the Database's.
#   4. With a server elsewhere in the place of the bundled Cluster, without the
#      CNPG API or with the marketplace off there is no Database, no role and no
#      part of a connection.
#   5. Another Secret named by orgPostgres.credentialSecret is the login of the
#      other services and never reaches this one.
#   6. The Cluster's shared owner as this role is refused: the render fails.
#   7. With a shared instance of the platform in the place of the bundled Cluster
#      the service has the same connection: this chart renders no Database, no
#      role and no binder, and the two files come from the copy of the login
#      that the instance keeps (org-database-retire-gate.sh holds that kit slot
#      16d declares database and login there).
#
# Usage: bash tests/organizations-database.sh [CHART_DIR]   (yq v4, helm v3)
export KUBECONFIG=/dev/null
set -uo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
"$helm" dependency build --skip-refresh "${chart_dir}" >/dev/null || { echo "helm dependency build failed"; exit 1; }
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
failures=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; failures=$((failures + 1)); }
check() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got [$2], want [$3]"; fi; }

base=(--namespace catalyst-system --set global.sovereignFQDN=t01.omani.works
  --set ingress.hosts.marketplace.host=marketplace.t01.omani.works)
cnpg=(--api-versions postgresql.cnpg.io/v1)
render() {  # $1 = output file, the rest: helm flags
  local out="$1"; shift
  "$helm" template smoke "${chart_dir}" "${base[@]}" "$@" >"${out}" 2>"${tmp}/err" \
    || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }
}
q() { yq ea -o=json -I=0 "$1" "$2"; }   # one expression over every document of a render, collected

db='[select(.kind == "Database" and .apiVersion == "postgresql.cnpg.io/v1")]'
cluster='[select(.kind == "Cluster" and .metadata.name == "org-pg")]'
pod='[select(.kind == "Deployment" and .metadata.name == "organizations" and .metadata.namespace == "org-services")] | .[0].spec.template.spec'
follow='[select(.kind == "Deployment" and .metadata.name == "organizations" and .metadata.namespace == "org-services")] | map(.metadata.annotations["secretproviderclass.reloader.stakater.com/reload"])'
spc='[select(.kind == "SecretProviderClass" and .metadata.name == "organizations-db")]'
roles='[select(.kind == "ConfigMap" and .metadata.name == "org-pg-openbao-db-roles")]'
binder='[select(.kind == "Job" and .metadata.namespace == "org-services" and (.metadata.name | test("^openbao-db-bind-")))]'
dbenv='[.[] | select(.name | test("^ORGANIZATIONS_DB_"))]'
on=(--set ingress.marketplace.enabled=true)

render "${tmp}/one.yaml" "${on[@]}" "${cnpg[@]}"
render "${tmp}/two.yaml" "${on[@]}" "${cnpg[@]}" \
  --set orgPostgres.cluster.instances=2 --set multiRegion.enabled=true

for r in one two; do
  f="${tmp}/${r}.yaml"
  echo "[organizations-database] ${r} region(s)"
  check "1 one Database" "$(q "${db}"' | length' "${f}")" 1
  check "1 its name and namespace" "$(q "${db}"' | .[0].metadata | [.name, .namespace]' "${f}")" \
    '["org-pg-org-organizations","org-services"]'
  check "1 its spec" "$(q "${db}"' | .[0].spec | sort_keys(..)' "${f}")" \
    '{"cluster":{"name":"org-pg"},"databaseReclaimPolicy":"retain","name":"org_organizations","owner":"org_organizations"}'
  check "1 it stands beside its Cluster, whose shared owner is another role" \
    "$(q "${cluster}"' | .[0] | [.metadata.namespace, .spec.bootstrap.initdb.owner]' "${f}")" '["org-services","org"]'
  check "1 the Cluster's initdb does not name it" \
    "$(q "${cluster}"' | .[0].spec.bootstrap | .. | select(tag == "!!str") | select(test("org_organizations"))' "${f}")" ""
  check "1 the Cluster creates the role, with a login and no Secret" \
    "$(q "${cluster}"' | .[0].spec.managed | sort_keys(..)' "${f}")" \
    '{"roles":[{"ensure":"present","login":true,"name":"org_organizations"}]}'
  # The names are those the rotator of the same render gives the logins that
  # take turns: a name it uses and no line holds reaches every database.
  check "1 the role logs in to its own database and is refused at every other, under each of its names" \
    "$(q "${cluster}"' | .[0].spec.postgresql.pg_hba' "${f}")" \
    '["host org_organizations org_organizations,org_organizations_b,org_organizations_c all scram-sha-256","host all org_organizations,org_organizations_b,org_organizations_c all reject"]'
  check "1 the names the rotator of this Cluster uses" \
    "$(q '[select(.metadata.namespace == "org-services" and (.metadata.name | test("^openbao-db-|-openbao-db-rotat")))] | .. | select(tag == "!!str")' "${f}" | grep -oE '(second|third)=\\*"[$][{]role[}]_[a-z]+' | tr -d '\\"' | sort -u | tr '\n' ' ')" \
    'second=${role}_b third=${role}_c '
  check "2 the CSI volume" "$(q "${pod}"' | [.volumes[] | select(.name == "organizations-db")] | sort_keys(..)' "${f}")" \
    '[{"csi":{"driver":"secrets-store.csi.k8s.io","readOnly":true,"volumeAttributes":{"secretProviderClass":"organizations-db"}},"name":"organizations-db"}]'
  check "2 a changed password replaces the pod" \
    "$(q "${follow}" "${f}")" '["organizations-db"]'
  check "2 the class reads the login of this role alone, into two files" \
    "$(q "${spc}"' | map([.metadata.namespace, .spec.parameters.roleName, (.spec.parameters.objects | from_yaml), (.spec | has("secretObjects"))])' "${f}")" \
    '[["org-services","workload",[{"objectName":"username","secretPath":"db/static-creds/org-services.organizations.org_organizations","secretKey":"username"},{"objectName":"password","secretPath":"db/static-creds/org-services.organizations.org_organizations","secretKey":"password"}],false]]'
  check "2 the pod runs as the ServiceAccount of that login" "$(q "${pod}"' | .serviceAccountName' "${f}")" '"organizations"'
  check "2 the binder sets up that login and no other" \
    "$(q "${roles}"' | map([.metadata.namespace, (.data | to_entries | map([.key, (.value | from_json | sort_keys(.))]))])' "${f}")" \
    '[["org-services",[["org-services.organizations.org_organizations",{"database":"org_organizations","role":"org_organizations","serviceAccount":"organizations"}]]]]'
  check "2 the binder runs once" "$(q "${binder}"' | length' "${f}")" 1
  check "2 the service mounts no Secret" "$(q "${pod}"' | [.volumes[] | select(has("secret")) | .name] - ["documents-database-login"] + [.containers[].volumeMounts[] | select(.name == "documents-database-login") | .name] | length' "${f}")" 0
  check "2 its read-only mount" "$(q "${pod}"' | [.containers[0].volumeMounts[] | select(.name == "organizations-db")] | sort_keys(..)' "${f}")" \
    '[{"mountPath":"/var/run/secrets/organizations-db","name":"organizations-db","readOnly":true}]'
  check "2 no environment value takes the login from a Secret" \
    "$(q "${pod}"' | [.containers[0].env[] | select(.valueFrom.secretKeyRef.name == "org-pg-app")] | length' "${f}")" 0
  check "3 the settings" \
    "$(q "${pod}"' | .containers[0].env | '"${dbenv}"' | map([.name, .value // .valueFrom.configMapKeyRef.key])' "${f}")" \
    '[["ORGANIZATIONS_DB_HOST","POSTGRES_HOST"],["ORGANIZATIONS_DB_PORT","POSTGRES_PORT"],["ORGANIZATIONS_DB_NAME","org_organizations"],["ORGANIZATIONS_DB_CREDENTIAL_DIR","/var/run/secrets/organizations-db"]]'
done
check "2 billing keeps the shared login" \
  "$(q '[select(.kind == "Deployment" and .metadata.name == "billing")] | [.[0].spec.template.spec.containers[0].env[] | select(.name == "PG_PASSWORD") | .valueFrom.secretKeyRef.name]' "${tmp}/one.yaml")" \
  '["org-pg-app"]'

none() {  # $1 = label, $2 = render
  check "4 $1: no Database" "$(q "${db}"' | length' "$2")" 0
  check "4 $1: no role and no rule for one" \
    "$(q "${cluster}"' | map(select(.spec.managed != null or .spec.postgresql.pg_hba != null)) | length' "$2")" 0
  check "4 $1: no login set up" "$(q "${spc} + ${roles} + ${binder}"' | length' "$2")" 0
  check "4 $1: no volume" "$(q "${pod}"' | [(.volumes // [])[] | select(.name == "organizations-db")] | length' "$2")" 0
  check "4 $1: no class to follow" "$(q "${follow}"' | map(select(. != null)) | length' "$2")" 0
  check "4 $1: no setting" "$(q "${pod}"' | (.containers[0].env // []) | '"${dbenv}"' | length' "$2")" 0
}
echo "[organizations-database] no connection"
render "${tmp}/shared.yaml" "${on[@]}" "${cnpg[@]}" --set orgPostgres.cluster.enabled=false \
  --set orgPostgres.externalHost=db.example.svc --set orgPostgres.credentialSecret=org-database-secret
render "${tmp}/noapi.yaml" "${on[@]}"
render "${tmp}/off.yaml" --set ingress.marketplace.enabled=false "${cnpg[@]}"
none "a server elsewhere" "${tmp}/shared.yaml"
none "no CNPG API" "${tmp}/noapi.yaml"
none "marketplace off" "${tmp}/off.yaml"
for r in shared noapi; do
  check "4 ${r}: the service still renders" \
    "$(q '[select(.kind == "Deployment" and .metadata.name == "organizations")] | length' "${tmp}/${r}.yaml")" 1
done

render "${tmp}/cred.yaml" "${on[@]}" "${cnpg[@]}" --set orgPostgres.credentialSecret=other-login
check "5 the service keeps its own login" \
  "$(q "${pod}"' | [.volumes[] | select(.name == "organizations-db") | .csi.volumeAttributes.secretProviderClass]' "${tmp}/cred.yaml")" '["organizations-db"]'
check "5 the service does not name the other Secret" \
  "$(q "${pod}"' | [.containers[] | .. | select(tag == "!!str") | select(. == "other-login")] | length' "${tmp}/cred.yaml")" 0

if "$helm" template smoke "${chart_dir}" "${base[@]}" "${on[@]}" "${cnpg[@]}" \
  --set orgPostgres.organizationsRole=org >/dev/null 2>"${tmp}/err"; then
  fail "6 the shared owner as this role must fail the render"
elif grep -q 'orgPostgres.organizationsRole' "${tmp}/err"; then
  pass "6 the shared owner as this role fails the render"
else
  fail "6 the render failed for another reason: $(head -c 300 "${tmp}/err")"
fi

echo "[organizations-database] a shared instance of the platform"
for host in shared-pg-c-rw shared-pg-c-mesh-rw; do
  f="${tmp}/platform.yaml"
  render "${f}" "${on[@]}" "${cnpg[@]}" --set orgPostgres.cluster.enabled=false \
    --set orgPostgres.externalHost="${host}.shared-data.svc.cluster.local" --set orgPostgres.credentialSecret=org-database-secret
  check "7 ${host}: no Database, no Cluster, no login set up here" "$(q "${db} + ${cluster} + ${roles} + ${binder}"' | length' "${f}")" 0
  check "7 ${host}: the class reads the copy of the login, into two files" \
    "$(q "${spc}"' | map([.metadata.namespace, .spec.parameters.roleName, (.spec.parameters.objects | from_yaml), (.spec | has("secretObjects"))])' "${f}")" \
    '[["org-services","workload",[{"objectName":"username","secretPath":"secret/data/openova/apps/shared-data/db.static/org-services/organizations/org_organizations","secretKey":"username"},{"objectName":"password","secretPath":"secret/data/openova/apps/shared-data/db.static/org-services/organizations/org_organizations","secretKey":"password"}],false]]'
  for part in "${pod}"' | [[.volumes[] | select(.name != "documents-database-login")], .serviceAccountName, .containers[0].volumeMounts]' "${follow}" "${pod}"' | .containers[0].env | '"${dbenv}"; do
    check "7 ${host}: the pod has the connection it has beside the bundled Cluster" "$(q "${part}" "${f}")" "$(q "${part}" "${tmp}/one.yaml")"
  done
  check "7 ${host}: the host is the shared instance" \
    "$(q '[select(.kind == "ConfigMap" and .metadata.name == "org-services-config") | .data.POSTGRES_HOST]' "${f}")" "[\"${host}.shared-data.svc.cluster.local\"]"
done

if [ "${failures}" -gt 0 ]; then echo "organizations-database: ${failures} failure(s)"; exit 1; fi
echo "organizations-database: all cases pass"
