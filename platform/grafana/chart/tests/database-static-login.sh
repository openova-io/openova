#!/usr/bin/env bash
# bp-grafana — SEC-292: Grafana logs in to the shared database as its static
# role, user name and password read as files from this region's store.
#
# Renders the chart and asserts:
#   1. Default (database.staticLogin false): no ConfigMap
#      grafana-database-settings, and SecretProviderClass grafana-sso holds
#      the sign-on object only.
#   2. staticLogin true: ConfigMap grafana-database-settings holds exactly
#      the six GF_DATABASE_ settings: postgres, the host of shared-pg-b on
#      5432, database grafana, user name and password as $__file{} of the
#      mounted files (the static role has two logins that take turns when
#      the password changes, SOV-664), sslmode disable.
#   3. staticLogin true: SecretProviderClass grafana-sso holds objects
#      db-username and db-password, keys username and password of the copy path
#      secret/data/openova/apps/shared-data/db.static/grafana/grafana/grafana
#      (namespace and service account of the grafana pods), and the pods
#      run as that service account and mount the class at the file's folder.
#   4. The ConfigMap is the LAST envFrom entry, after the kit's Secret
#      grafana-database-env, so its settings win over the owner login.
#   5. The Deployment carries the Reloader annotation for grafana-sso.
#   6. The host table: the mesh write alias when the pair is on or both
#      regions are set, the region-local write Service otherwise.
#   7. staticLogin true with sso.enabled false: the class holds the
#      login's two objects only and no sign-on ConfigMap renders.
#   8. Each invalid input fails the render with its error sentence.
#   9. The kit's value of staticLogin (slot 25, after Flux substitutes a
#      boolean) turns the static login on. The kit's render after slot 25's
#      post-render: with the shared-database flag true the settings render
#      and the pod template names grafana_app in annotation
#      secrets.openova.io/db-login, what the retire gate of bp-postgres reads
#      (slot 16c, static), and the grafana container requires the ConfigMap
#      (optional false); with the flag false neither, and the ConfigMap stays
#      optional. With the entry moved the post-render fails.
#  10. The database is slot 16c's: slot 25's topology is 16c's, the chart's
#      instance and namespace are 16c's, its login is 16c's static entry for
#      namespace grafana.
#  11. The class reads the path openova.dbCopyPath of bp-secrets-lib gives
#      (a probe library's prefix reaches it).
# On the chart before SEC-292 cases 2 to 11 fail.
#
# Usage: bash tests/database-static-login.sh [CHART_DIR]   (yq v4, helm v3,
# kubectl for kustomize only; no cluster)
set -uo pipefail
export KUBECONFIG=/dev/null

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
failures=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; failures=$((failures + 1)); }
check() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got [$2], want [$3]"; fi; }

render() {  # $1 = output file, the rest: helm flags
  local out="$1"; shift
  "$helm" template grafana "${chart_dir}" -n grafana "$@" >"${out}" 2>"${tmp}/err" \
    || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }
}
# refuses <case> <want-substring> <helm flags...>: the render fails and says want.
refuses() {
  local name="$1" want="$2"; shift 2
  if "$helm" template grafana "${chart_dir}" -n grafana "$@" >/dev/null 2>"${tmp}/err"; then
    fail "${name}: the render passed"
  elif grep -q -F -- "${want}" "${tmp}/err"; then
    pass "${name}"
  else
    fail "${name}: error does not say [${want}]: $(cat "${tmp}/err")"
  fi
}

on="--set database.staticLogin=true"
kitenv='grafana.envFromSecrets[0].name=grafana-database-env,grafana.envFromSecrets[0].optional=true'
render "${tmp}/default.yaml"
render "${tmp}/static.yaml" ${on} --set "${kitenv}"
render "${tmp}/nosso.yaml" ${on} --set sso.enabled=false

q() { yq ea "$1" "$2"; }
dep='[select(.kind == "Deployment" and .metadata.name == "grafana")] | .[0]'
spc='[select(.kind == "SecretProviderClass" and .metadata.name == "grafana-sso")]'
dbcm='[select(.kind == "ConfigMap" and .metadata.name == "grafana-database-settings")]'
path='secret/data/openova/apps/shared-data/db.static/grafana/grafana/grafana'
s="${tmp}/static.yaml"

echo "[database-static-login] SEC-292"
check "1 default: no ConfigMap grafana-database-settings" "$(q "${dbcm}"' | length' "${tmp}/default.yaml")" 0
check "1 default: the class holds the sign-on object only" \
  "$(q "${spc}"' | .[0].spec.parameters.objects | from_yaml | map(.objectName) | to_json(0)' "${tmp}/default.yaml")" '["client-secret"]'

check "2 the static login's settings" "$(q "${dbcm}"' | .[0].data | to_json(0)' "${s}")" \
  '{"GF_DATABASE_TYPE":"postgres","GF_DATABASE_HOST":"shared-pg-b-rw.shared-data.svc.cluster.local:5432","GF_DATABASE_NAME":"grafana","GF_DATABASE_USER":"$__file{/var/run/secrets/openova/db-username}","GF_DATABASE_PASSWORD":"$__file{/var/run/secrets/openova/db-password}","GF_DATABASE_SSL_MODE":"disable"}'
check "2 the ConfigMap is in the release namespace" "$(q "${dbcm}"' | .[0].metadata.namespace' "${s}")" grafana

check "3 the class holds db-username and db-password from the copy path" \
  "$(q "${spc}"' | .[0].spec.parameters.objects | from_yaml | map(select(.objectName == "db-username" or .objectName == "db-password")) | to_json(0)' "${s}")" \
  "[{\"objectName\":\"db-username\",\"secretPath\":\"${path}\",\"secretKey\":\"username\"},{\"objectName\":\"db-password\",\"secretPath\":\"${path}\",\"secretKey\":\"password\"}]"
check "3 the grafana pods run as service account grafana, the copy path's" \
  "$(q "${dep}"' | .spec.template.spec.serviceAccountName' "${s}")" grafana
check "3 the grafana container mounts the class at the file's folder" \
  "$(q "${dep}"' | .spec.template.spec as $p | $p.containers[] | select(.name == "grafana") | .volumeMounts[] | select(.mountPath == "/var/run/secrets/openova") | .name as $v | $p.volumes[] | select(.name == $v) | .csi.volumeAttributes.secretProviderClass' "${s}")" \
  grafana-sso

check "4 the ConfigMap is the last envFrom entry, after grafana-database-env" \
  "$(q "${dep}"' | .spec.template.spec.containers[] | select(.name == "grafana") | .envFrom | map((.secretRef // .configMapRef).name) | to_json(0)' "${s}")" \
  '["grafana-database-env","grafana-sso-settings","grafana-database-settings"]'
check "4 the kit's Secret is optional" \
  "$(q "${dep}"' | .spec.template.spec.containers[] | select(.name == "grafana") | .envFrom[] | select(.secretRef.name == "grafana-database-env") | .secretRef.optional' "${s}")" true

check "5 Reloader rolls the Deployment on a new version of grafana-sso" \
  "$(q "${dep}"' | .metadata.annotations["secretproviderclass.reloader.stakater.com/reload"]' "${s}")" grafana-sso

# 6. host table: crossRegion, primary region, replica region -> service.
while read -r cross pr rr want; do
  [ "${pr}" = "-" ] && pr=""
  [ "${rr}" = "-" ] && rr=""
  render "${tmp}/h.yaml" ${on} --set-string "database.topology.crossRegion=${cross}" \
    --set-string "database.topology.primaryRegion=${pr}" --set-string "database.topology.replicaRegion=${rr}"
  check "6 crossRegion=${cross} primary=[${pr}] replica=[${rr}] dials ${want}" \
    "$(q "${dbcm}"' | .[0].data.GF_DATABASE_HOST' "${tmp}/h.yaml")" "${want}.shared-data.svc.cluster.local:5432"
done <<'EOF'
false - - shared-pg-b-rw
false a - shared-pg-b-rw
false - b shared-pg-b-rw
false a b shared-pg-b-mesh-rw
true - - shared-pg-b-mesh-rw
true a b shared-pg-b-mesh-rw
EOF

check "7 without sign-on the class holds the login's two objects only" \
  "$(q "${spc}"' | .[0].spec.parameters.objects | from_yaml | map(.objectName) | to_json(0)' "${tmp}/nosso.yaml")" '["db-username","db-password"]'
check "7 without sign-on no sign-on ConfigMap renders" \
  "$(q '[select(.metadata.name == "grafana-sso-settings")] | length' "${tmp}/nosso.yaml")" 0

refuses "8 a role that is no identifier is refused" 'database.role "grafana-app" is not [a-z_][a-z0-9_]*' ${on} --set database.role=grafana-app
refuses "8 an empty database is refused" 'database.name "" is not [a-z_][a-z0-9_]*' ${on} --set database.name=
refuses "8 a namespace that is no label is refused" 'database.namespace "Shared" is not a DNS label' ${on} --set database.namespace=Shared
refuses "8 an empty instance is refused" 'database.instance "" is not a DNS label' ${on} --set database.instance=
refuses "8 a service account that is no label is refused" 'database.serviceAccount "a_b" is not a DNS label' ${on} --set database.serviceAccount=a_b
refuses "8 the class not mounted is refused" 'do not mount SecretProviderClass grafana-sso at /var/run/secrets/openova' \
  ${on} --set 'grafana.extraVolumeMounts[0].name=openova-secrets' --set 'grafana.extraVolumeMounts[0].mountPath=/elsewhere'
refuses "8 a volume of another class is refused" 'do not mount SecretProviderClass grafana-sso at /var/run/secrets/openova' \
  ${on} --set 'grafana.extraVolumes[0].csi.volumeAttributes.secretProviderClass=other'

# 9. the kit's value: slot 25 sets staticLogin from SOVEREIGN_ENABLE_SHARED_PG,
# which Flux substitutes into a YAML boolean.
kit="$(cd "${chart_dir}/../../.." && pwd)/clusters/_template/bootstrap-kit/25-grafana.yaml"
check "9 slot 25 sets staticLogin from the shared-database flag" \
  "$(yq 'select(.kind == "HelmRelease") | .spec.values.database.staticLogin' "${kit}")" '${SOVEREIGN_ENABLE_SHARED_PG:=false}'
printf 'database:\n  staticLogin: true\n' >"${tmp}/kit.yaml"
render "${tmp}/kitr.yaml" -f "${tmp}/kit.yaml"
check "9 a boolean true turns the static login on" "$(q "${dbcm}"' | length' "${tmp}/kitr.yaml")" 1

# post <flag> <out> [helm flags...]: the kit's render after slot 25's
# post-render, the flag substituted as Flux does and every other
# ${VAR:=default} or ${VAR:-default} given its default; kustomize applies the
# patches as helm-controller does. Fails when the post-render does not apply.
post() {
  local flag="$1" out="$2"; shift 2
  local d="${tmp}/k-$(basename "${out}" .yaml)"
  mkdir -p "${d}"
  sed -e "s/\${SOVEREIGN_ENABLE_SHARED_PG:=false}/${flag}/g" -e 's/\${SOVEREIGN_FQDN}/t1.omani.works/g' \
    -e 's/\${[A-Za-z_][A-Za-z0-9_]*:[=-]\([^}]*\)}/\1/g' "${kit}" \
    | yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-grafana")' >"${d}/hr.yaml"
  yq '.spec.values' "${d}/hr.yaml" >"${d}/values.yaml"
  render "${d}/all.yaml" -f "${d}/values.yaml" "$@"
  yq '{"resources": ["all.yaml"], "patches": .spec.postRenderers[0].kustomize.patches}' "${d}/hr.yaml" >"${d}/kustomization.yaml"
  kubectl kustomize "${d}" >"${out}" 2>"${d}/err"
}
login='.spec.template.metadata.annotations["secrets.openova.io/db-login"]'
opt='.spec.template.spec.containers[] | select(.name == "grafana") | .envFrom[] | select(.configMapRef.name == "grafana-database-settings") | .configMapRef.optional'
for flag in true false; do
  post "${flag}" "${tmp}/kit-${flag}.yaml" || fail "9 the post-render of slot 25 does not apply: $(tail -1 "${tmp}/k-kit-${flag}/err")"
  got="$(q "${dbcm}"' | length' "${tmp}/kit-${flag}.yaml") $(q "${dep} | ${login}" "${tmp}/kit-${flag}.yaml") $(q "${dep} | ${opt}" "${tmp}/kit-${flag}.yaml")"
  if [ "${flag}" = true ]; then want="1 grafana_app false"; else want="0 null true"; fi
  check "9 the flag ${flag}: settings, the pods' static login and the settings required, after the post-render" "${got}" "${want}"
done
# The patch that makes the settings required names the container and the
# entry by position: with the entry moved the post-render must fail, never
# make another entry required.
if post true "${tmp}/kit-moved.yaml" --set 'grafana.envFromConfigMaps[0].name=grafana-database-settings' \
    --set 'grafana.envFromConfigMaps[1].name=grafana-sso-settings'; then
  fail "9 the entry moved: the post-render applies"
else
  pass "9 the entry moved: the post-render of slot 25 fails"
fi

# 10. the database Grafana dials is the one slot 16c declares: the topology
# of slot 25 is slot 16c's, the instance and namespace of the chart (slot 25
# sets none) are 16c's, and the chart's role, database and service account
# are 16c's static entry for namespace grafana.
hub="$(dirname "${kit}")/16c-bp-postgres-shared-b.yaml"
hubv() { yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-postgres-shared-b")' "${hub}" | yq -o=json -I=0 ".spec.values | $1" -; }
check "10 slot 25's topology is slot 16c's" \
  "$(yq 'select(.kind == "HelmRelease")' "${kit}" | yq -o=json -I=0 '.spec.values.database.topology | [.crossRegion, .primaryRegion, .replicaRegion]' -)" \
  "$(hubv '.topology | [.crossRegion, .primary.region, .replica.region]')"
check "10 slot 25 sets no instance and no namespace of the database" \
  "$(yq 'select(.kind == "HelmRelease")' "${kit}" | yq -o=json -I=0 '.spec.values.database | [.instance, .namespace]' -)" '[null,null]'
check "10 the chart's instance and namespace are slot 16c's" \
  "$(yq -o=json -I=0 '.database | [.instance, .namespace]' "${chart_dir}/values.yaml")" "$(hubv '.instance | [.name, .namespace]')"
check "10 the chart's login is slot 16c's whole static entry for namespace grafana, a member of the owner grafana" \
  "$(hubv '[.databaseCredentials.static[] | select(.namespace == "grafana")]')" \
  "$(yq -o=json -I=0 '[.database | {"serviceAccount": .serviceAccount, "namespace": "grafana", "database": .name, "role": .role, "setRole": "grafana"}]' "${chart_dir}/values.yaml")"

# 11. the copy path is the library's: a copy of the chart whose bp-secrets-lib
# prefixes openova.dbCopyPath with lib-probe/ renders the prefix in the class
# (a path written out in bp-grafana.dbCopyPath does not).
cp -R "${chart_dir}" "${tmp}/libchart"
rm "${tmp}/libchart/charts/secrets-lib-0.1.0.tgz"
tar -xzf "${chart_dir}/charts/secrets-lib-0.1.0.tgz" -C "${tmp}/libchart/charts"
sed -i 's|{{- printf "secret/data/%s" (include "openova.dbCopyKey"|lib-probe/&|' "${tmp}/libchart/charts/secrets-lib/templates/_db-regions.tpl"
"$helm" template grafana "${tmp}/libchart" -n grafana ${on} >"${tmp}/lib.yaml" 2>"${tmp}/err" \
  || { echo "the render with the probe library failed: $(cat "${tmp}/err")"; exit 1; }
check "11 the class reads the path of openova.dbCopyPath" \
  "$(q "${spc}"' | .[0].spec.parameters.objects | from_yaml | .[] | select(.objectName == "db-password") | .secretPath' "${tmp}/lib.yaml")" "lib-probe/${path}"

if [ "${failures}" -ne 0 ]; then echo "[database-static-login] ${failures} case(s) FAILED"; exit 1; fi
echo "[database-static-login] all cases PASS"
