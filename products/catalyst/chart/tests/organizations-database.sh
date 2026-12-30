#!/usr/bin/env bash
# bp-catalyst-platform: the Organizations' own database is there and the
# Organization service is given its connection (decision record 0049, step 1).
#
# Cases 1 to 3 hold for one region and for the writer region of two regions
# (two instances, multi-region on):
#   1. One CNPG Database: org_organizations on Cluster org-pg, in the Cluster's
#      namespace, owned by the Cluster's own owner role, kept when the object
#      is removed. It is not in the Cluster's initdb SQL, which an installed
#      Cluster never runs again.
#   2. The Organization service gets user and password as two files of one
#      read-only, optional Secret volume, from the Secret billing logs in with,
#      and no environment value of it names a Secret for the database.
#   3. Host, port and name are plain settings; the name is the Database's.
#   4. Without the bundled Cluster, without the CNPG API or with the
#      marketplace off there is no Database and no part of a connection.
#   5. Another Secret named by orgPostgres.credentialSecret is the one mounted.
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
    '{"cluster":{"name":"org-pg"},"databaseReclaimPolicy":"retain","name":"org_organizations","owner":"org"}'
  check "1 it stands beside its Cluster and has its owner" \
    "$(q "${cluster}"' | .[0] | [.metadata.namespace, .spec.bootstrap.initdb.owner]' "${f}")" '["org-services","org"]'
  check "1 the Cluster's initdb does not name it" \
    "$(q "${cluster}"' | .[0].spec.bootstrap | .. | select(tag == "!!str") | select(test("org_organizations"))' "${f}")" ""
  check "2 the Secret volume" "$(q "${pod}"' | [.volumes[] | select(.name == "organizations-db")] | sort_keys(..)' "${f}")" \
    '[{"name":"organizations-db","secret":{"items":[{"key":"username","path":"username"},{"key":"password","path":"password"}],"optional":true,"secretName":"org-pg-app"}}]'
  check "2 its read-only mount" "$(q "${pod}"' | [.containers[0].volumeMounts[] | select(.name == "organizations-db")] | sort_keys(..)' "${f}")" \
    '[{"mountPath":"/var/run/secrets/organizations-db","name":"organizations-db","readOnly":true}]'
  check "2 no environment value takes the login from a Secret" \
    "$(q "${pod}"' | [.containers[0].env[] | select(.valueFrom.secretKeyRef.name == "org-pg-app")] | length' "${f}")" 0
  check "3 the settings" \
    "$(q "${pod}"' | .containers[0].env | '"${dbenv}"' | map([.name, .value // .valueFrom.configMapKeyRef.key])' "${f}")" \
    '[["ORGANIZATIONS_DB_HOST","POSTGRES_HOST"],["ORGANIZATIONS_DB_PORT","POSTGRES_PORT"],["ORGANIZATIONS_DB_NAME","org_organizations"],["ORGANIZATIONS_DB_CREDENTIAL_DIR","/var/run/secrets/organizations-db"]]'
done
check "2 it is the Secret billing logs in with" \
  "$(q '[select(.kind == "Deployment" and .metadata.name == "billing")] | [.[0].spec.template.spec.containers[0].env[] | select(.name == "PG_PASSWORD") | .valueFrom.secretKeyRef.name]' "${tmp}/one.yaml")" \
  '["org-pg-app"]'

none() {  # $1 = label, $2 = render
  check "4 $1: no Database" "$(q "${db}"' | length' "$2")" 0
  check "4 $1: no volume" "$(q "${pod}"' | [(.volumes // [])[] | select(.name == "organizations-db")] | length' "$2")" 0
  check "4 $1: no setting" "$(q "${pod}"' | (.containers[0].env // []) | '"${dbenv}"' | length' "$2")" 0
}
echo "[organizations-database] no connection"
render "${tmp}/shared.yaml" "${on[@]}" "${cnpg[@]}" --set orgPostgres.cluster.enabled=false \
  --set orgPostgres.externalHost=db.example.svc --set orgPostgres.credentialSecret=org-database-secret
render "${tmp}/noapi.yaml" "${on[@]}"
render "${tmp}/off.yaml" --set ingress.marketplace.enabled=false "${cnpg[@]}"
none "no bundled Cluster" "${tmp}/shared.yaml"
none "no CNPG API" "${tmp}/noapi.yaml"
none "marketplace off" "${tmp}/off.yaml"
for r in shared noapi; do
  check "4 ${r}: the service still renders" \
    "$(q '[select(.kind == "Deployment" and .metadata.name == "organizations")] | length' "${tmp}/${r}.yaml")" 1
done

render "${tmp}/cred.yaml" "${on[@]}" "${cnpg[@]}" --set orgPostgres.credentialSecret=other-login
check "5 the named Secret is mounted" \
  "$(q "${pod}"' | [.volumes[] | select(.name == "organizations-db") | .secret.secretName]' "${tmp}/cred.yaml")" '["other-login"]'

if [ "${failures}" -gt 0 ]; then echo "organizations-database: ${failures} failure(s)"; exit 1; fi
echo "organizations-database: all cases pass"
