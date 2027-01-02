#!/usr/bin/env bash
# bp-catalyst-platform: the move of the Organizations into their own database
# and the cleanup of the old documents (decision record 0049, step 6).
#
#   1. The init container of Deployment organizations runs the service's image
#      with `move-organizations`, before the service. The move is off unless
#      orgPostgres.moveOrganizations turns it on.
#   2. It has both stores: the documents, the PostgreSQL database behind them
#      with the address and the login that FerretDB has, and the service's own
#      connection to the Organizations' database. The service does not get the
#      login of the database behind the documents.
#   3. Where the service has no connection the init container renders all the
#      same, without it: it refuses the start of an installation that has moved.
#   4. The CronJob of the cleanup has the same image, account, stores and logins,
#      runs every hour, never twice at once, and its Pod is no endpoint of the
#      Service. Without the connection it does not render.
#   5. Both run without rights: no user but 65534, no writable root, no
#      capability, no token.
#
# Usage: bash tests/organizations-move.sh [CHART_DIR]   (yq v4, helm v3)
export KUBECONFIG=/dev/null
set -uo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
"$helm" dependency build --skip-refresh "${chart_dir}" >/dev/null || { echo "helm dependency build failed"; exit 1; }
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
failures=0
check() { if [ "$2" = "$3" ]; then echo "  PASS  $1"; else echo "  FAIL  $1: got [$2], want [$3]"; failures=$((failures + 1)); fi; }
render() {  # $1 = output file, the rest: helm flags
  local out="${tmp}/$1.yaml"; shift
  "$helm" template smoke "${chart_dir}" --namespace catalyst-system --set global.sovereignFQDN=t01.omani.works \
    --set ingress.hosts.marketplace.host=marketplace.t01.omani.works --set ingress.marketplace.enabled=true "$@" \
    >"${out}" 2>"${tmp}/err" || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }
}
q() { yq ea -o=json -I=0 "$1" "${tmp}/$2.yaml"; }

cnpg=(--api-versions postgresql.cnpg.io/v1)
elsewhere=(--set orgPostgres.cluster.enabled=false --set orgPostgres.credentialSecret=another-login)
render own "${cnpg[@]}"
render moves "${cnpg[@]}" --set orgPostgres.moveOrganizations=true
render shared "${cnpg[@]}" "${elsewhere[@]}" --set orgPostgres.externalHost=shared-pg-c-rw.shared-data.svc.cluster.local
render none "${cnpg[@]}" "${elsewhere[@]}" --set orgPostgres.externalHost=db.example.svc
render prefer "${cnpg[@]}" --set orgServices.ferretdb.sslmode=prefer --set orgServices.ferretdb.postgresDatabase=papers
render off "${cnpg[@]}" --set ingress.marketplace.enabled=false

pod='[select(.kind == "Deployment" and .metadata.name == "organizations" and .metadata.namespace == "org-services")] | .[0].spec.template.spec'
job='[select(.kind == "CronJob" and .metadata.name == "organizations-erase-old-documents" and .metadata.namespace == "org-services")]'
run="${job}"' | .[0].spec.jobTemplate.spec.template'
ferret='[select(.kind == "Deployment" and .metadata.name == "ferretdb")] | .[0].spec.template.spec.containers[0].env'
env() { q "$1"' | [.env[] | select(.name | test("'"$2"'")) | [.name, .value // .valueFrom.configMapKeyRef.key]]' "$3"; }
mounts() { q "$1"' | [.volumeMounts[] | [.name, .mountPath, .readOnly]]' "$2"; }
init="${pod} | .initContainers[0]"
main="${pod} | .containers[0]"
erase="${run} | .spec.containers[0]"

echo "[organizations-move] the init container"
check "1 one init container" "$(q "${pod}"' | [.initContainers[] | [.name, .args, .command]]' own)" '[["move-organizations",["move-organizations"],null]]'
check "1 it is the image of the service" "$(q "${init}"' | [.image, .imagePullPolicy]' own)" "$(q "${main}"' | [.image, .imagePullPolicy]' own)"
check "1 the move is off" "$(env "${init}" '^ORGANIZATIONS_MOVE$' own)" '[["ORGANIZATIONS_MOVE","false"]]'
check "1 one value turns it on" "$(env "${init}" '^ORGANIZATIONS_MOVE$' moves)" '[["ORGANIZATIONS_MOVE","true"]]'
# Other objects hold values that are drawn anew at each render.
off='[select(.kind == "Deployment" and .metadata.name == "organizations")] | .[0] | (.. | select(has("name") and .name == "ORGANIZATIONS_MOVE") | .value) = "false"'
check "1 and changes nothing else in the Deployment" "$(q "${off}" moves)" "$(q "${off}" own)"
names='[select(.kind != null) | [.kind, .metadata.namespace, .metadata.name]]'
check "1 and adds no object" "$(q "${names}" moves)" "$(q "${names}" own)"
check "1 a move has the time it may take" "$(q '[select(.kind == "Deployment" and .metadata.name == "organizations")] | .[0].spec.progressDeadlineSeconds' own)" 1500

documents() { echo '[["DOCUMENTS_DB_HOST","POSTGRES_HOST"],["DOCUMENTS_DB_PORT","POSTGRES_PORT"],["DOCUMENTS_DB_NAME","'"$1"'"],["DOCUMENTS_DB_SSLMODE","'"$2"'"],["DOCUMENTS_DB_CREDENTIAL_DIR","/var/run/secrets/org-documents-database"]]'; }
own_mounts='[["documents-database-login","/var/run/secrets/org-documents-database",true],["organizations-db","/var/run/secrets/organizations-db",true]]'
login() { q "$1"' | [.volumes[] | select(has("secret")) | [.name, .secret.secretName, [.secret.items[] | [.key, .path]]]]' "$2"; }
files='[["username","username"],["password","password"]]'
for r in own shared; do
  secret=org-pg-app; [ "${r}" = own ] || secret=another-login
  for who in "${init}" "${erase}"; do
    check "2 ${r}: the documents are the service's" "$(env "${who}" '^MONGODB_' "${r}")" "$(env "${main}" '^MONGODB_' "${r}")"
    check "2 ${r}: the database behind them" "$(env "${who}" '^DOCUMENTS_DB_' "${r}")" "$(documents org_documents disable)"
    check "2 ${r}: the Organizations' database is the service's" "$(env "${who}" '^ORGANIZATIONS_DB_' "${r}")" "$(env "${main}" '^ORGANIZATIONS_DB_' "${r}")"
    check "2 ${r}: both logins as files" "$(mounts "${who}" "${r}")" "${own_mounts}"
    check "2 ${r}: no variable reads a Secret" "$(q "${who}"' | [.. | select(has("secretKeyRef") or has("secretRef"))] | length' "${r}")" 0
  done
  for who in "${pod}" "${run} | .spec"; do
    check "2 ${r}: the login is FerretDB's" "$(login "${who}" "${r}")" "[[\"documents-database-login\",$(q "${ferret}"' | .[] | select(.name == "PG_USER") | .valueFrom.secretKeyRef.name' "${r}"),${files}]]"
    check "2 ${r}: that is ${secret}, which the group of the program reads" "$(q "${who}"' | [.volumes[] | select(has("secret")) | .secret.secretName] + [.securityContext.fsGroup]' "${r}")" "[\"${secret}\",65534]"
  done
  check "2 ${r}: the service gets neither that login nor its address" \
    "$(q "${main}"' | [(.volumeMounts[] | select(.name == "documents-database-login")), (.env[] | select(.name | test("^DOCUMENTS_|^ORGANIZATIONS_MOVE$")))] | length' "${r}")" 0
done
check "2 FerretDB's database is that one" "$(q "${ferret}"' | [.[] | select(.name == "FERRETDB_POSTGRESQL_URL") | .value | test("/papers\\?sslmode=prefer$")]' prefer)" '[true]'
check "2 another name and a mode the program does not know" "$(env "${init}" '^DOCUMENTS_DB_' prefer)" "$(documents papers require)"

echo "[organizations-move] without a connection"
check "3 the init container looks at the old tables all the same" "$(env "${init}" '^DOCUMENTS_DB_|^ORGANIZATIONS_' none)" \
  "$(documents org_documents disable | sed 's/^\[/[["ORGANIZATIONS_MOVE","false"],/')"
check "3 with that login alone" "$(mounts "${init}" none)" '[["documents-database-login","/var/run/secrets/org-documents-database",true]]'

echo "[organizations-move] the cleanup"
check "4 every hour, never twice at once" "$(q "${job}"' | [.[] | .spec | [.schedule, .timeZone, .concurrencyPolicy, .jobTemplate.spec.template.spec.restartPolicy]]' own)" \
  '[["41 * * * *","Etc/UTC","Forbid","Never"]]'
check "4 its program" "$(q "${run}"' | [.spec.containers[] | [.args, .command, .image]]' own)" "[[[\"erase-old-documents\"],null,$(q "${main} | .image" own)]]"
check "4 the account of the service" "$(q "${run}"' | .spec | [.serviceAccountName, .automountServiceAccountToken]' own)" '["organizations",false]'
check "4 the login of the Organizations' database is the service's" \
  "$(q "${run}"' | [.spec.volumes[] | select(.name == "organizations-db")]' own)" "$(q "${pod}"' | [.volumes[] | select(.name == "organizations-db")] | ... comments=""' own)"
check "4 the network policies know it by this label" "$(q "${run}"' | .metadata.labels.app' own)" '"org-organizations-erase-old-documents"'
check "4 the Service selects another one" "$(q '[select(.kind == "Service" and .metadata.name == "organizations")] | .[0].spec.selector' own)" '{"app":"org-organizations"}'
for r in none off; do check "4 ${r}: no cleanup" "$(q "${job}"' | length' "${r}")" 0; done

for who in "${init}" "${erase}"; do
  check "5 no rights" "$(q "${who}"' | .securityContext | sort_keys(..)' own)" \
    '{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true,"runAsNonRoot":true,"runAsUser":65534,"seccompProfile":{"type":"RuntimeDefault"}}'
done

if [ "${failures}" -gt 0 ]; then echo "organizations-move: ${failures} failure(s)"; exit 1; fi
echo "organizations-move: all cases pass"
