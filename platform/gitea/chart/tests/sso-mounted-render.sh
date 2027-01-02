#!/usr/bin/env bash
# bp-gitea — SEC-342: the sign-on client id and secret reach the sign-on
# reconciler as files mounted from OpenBao, never through a Secret object.
#
# Renders the chart as kit slot 10 renders it (release gitea, namespace gitea)
# and asserts the values each clause names:
#   1. No rendered document names the Secret gitea-oauth-source-credentials;
#      the only ExternalSecrets are the two of generatedSecrets, the admin
#      credential's and the provider pack reader's.
#   2. Deployment gitea-sso-configure mounts volume openova-secrets, a CSI
#      volume of SecretProviderClass gitea-sso, read-only at
#      /var/run/secrets/openova, and has no Secret volume; its Role grants
#      nothing on secrets.
#   3. SecretProviderClass gitea-sso mounts client_id and client_secret of
#      mounted/data/gitea/shared/sso-oidc/e1 as client-id and client-secret,
#      with role workload and audience openbao, and sets no secretObjects.
#   4. The rendered reconcile script, run with the rendered environment, a
#      stand-in kubectl and the two files, calls `gitea admin auth add-oauth`
#      with exactly that client id and secret. Control: without the files it
#      calls kubectl not at all.
#   5. Without sso.sovereignFqdn, and with sso.enabled=false, neither the
#      Deployment nor the SecretProviderClass renders.
#   6. Kit slot 10 sets sso.mountedCopy and sso.skipExternalSecret, no
#      sso.externalSecret, and waits for bp-secrets-store-csi.
#   7. The register has no entry gitea-oauth-source; the class U entries of
#      namespace gitea are gitea-admin, the admin credential of the upstream
#      pod, which is not in the route table of SEC-335, and
#      gitea-chart-settings, the upstream chart's scripts and settings, which
#      hold no credential.
# Case 0 asserts that the render holds the Deployment the cases read.
# On the chart before SEC-342 every case fails but 0, 5 and the first control
# of 4 (no files: no kubectl call), which hold there too.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` after `helm
# dependency build` (chart-tests-pr.yaml), under the yq of the release
# (v4.44.3); only plain selections and index access are used.
set -uo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "${chart_dir}/../../.." && pwd)"
register="${repo}/scripts/secret-guard-baselines/secret-object-register.yaml"
slot="${repo}/clusters/_template/bootstrap-kit/10-gitea.yaml"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
failures=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; failures=$((failures + 1)); }
check() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1: got [$2], want [$3]"; fi; }

render() {  # $1 = output file, the rest: helm flags
  local out="$1"; shift
  "${helm}" template gitea "${chart_dir}" -n gitea "$@" >"${out}" 2>"${tmp}/err" \
    || { echo "helm template failed:"; cat "${tmp}/err"; exit 1; }
}
render "${tmp}/fqdn.yaml" --set sso.sovereignFqdn=t01.omani.works --api-versions external-secrets.io/v1
render "${tmp}/default.yaml"
render "${tmp}/off.yaml" --set sso.sovereignFqdn=t01.omani.works --set sso.enabled=false

q() { yq ea "$1" "$2"; }   # one expression over every document of a render, collected
dep='[select(.kind == "Deployment" and .metadata.name == "gitea-sso-configure")] | .[0]'
pod="${dep}"' | .spec.template.spec'
ctr="${pod}"' | .containers[] | select(.name == "configure")'
spc='[select(.kind == "SecretProviderClass" and .metadata.name == "gitea-sso")] | .[0]'
f="${tmp}/fqdn.yaml"

echo "[sso-mounted-render] SEC-342"
check "0 the render holds the one Deployment gitea-sso-configure" \
  "$(q '[select(.kind == "Deployment" and .metadata.name == "gitea-sso-configure")] | length' "${f}")" 1

check "1 no document names gitea-oauth-source-credentials" "$(grep -c -F gitea-oauth-source-credentials "${f}")" 0
check "1 the only ExternalSecrets are the two of generatedSecrets" \
  "$(q '[select(.kind == "ExternalSecret") | .metadata.name] | to_json(0)' "${f}")" '["gitea-admin-secret","provider-pack-reader"]'

check "2 volume openova-secrets is a CSI volume of SecretProviderClass gitea-sso" \
  "$(q "${pod}"' | .volumes[] | select(.name == "openova-secrets") | .csi.driver + " " + .csi.volumeAttributes.secretProviderClass + " " + (.csi.readOnly | tostring)' "${f}")" \
  "secrets-store.csi.k8s.io gitea-sso true"
check "2 container configure mounts it read-only at /var/run/secrets/openova" \
  "$(q "${ctr}"' | .volumeMounts[] | select(.mountPath == "/var/run/secrets/openova") | .name + " " + (.readOnly | tostring)' "${f}")" \
  "openova-secrets true"
check "2 no volume is a Secret volume" "$(q "${pod}"' | [.volumes[] | select(.secret != null)] | length' "${f}")" 0
check "2 the Role grants pods and pods/exec only" \
  "$(q '[select(.kind == "Role" and .metadata.name == "gitea-sso-configure")] | .[0] | [.rules[].resources[]] | to_json(0)' "${f}")" \
  '["pods","pods/exec"]'

check "3 SecretProviderClass gitea-sso mounts the client id and the client secret" \
  "$(q "${spc}"' | .spec.parameters.objects | from_yaml | to_json(0)' "${f}")" \
  '[{"objectName":"client-id","secretPath":"mounted/data/gitea/shared/sso-oidc/e1","secretKey":"client_id"},{"objectName":"client-secret","secretPath":"mounted/data/gitea/shared/sso-oidc/e1","secretKey":"client_secret"}]'
check "3 its spec is provider and parameters only (no secretObjects)" \
  "$(q "${spc}"' | .spec | keys | sort | to_json(0)' "${f}")" '["parameters","provider"]'
check "3 its provider, role, audience and address" \
  "$(q "${spc}"' | .spec.provider + " " + .spec.parameters.roleName + " " + .spec.parameters.audience + " " + .spec.parameters.openbaoAddress' "${f}")" \
  "openbao workload openbao https://openbao.openbao.svc.cluster.local:8202"

# 4: run the rendered script once with the files and once without. The two
# absolute paths it writes and reads are moved below ${tmp}; nothing else changes.
q '[select(.kind == "ConfigMap" and .metadata.name == "gitea-sso-configure")] | .[0].data["reconcile.sh"]' "${f}" \
  | sed -e "s#/var/run/secrets/openova/#${tmp}/creds/#g" -e "s#/tmp/sso-configure-heartbeat#${tmp}/heartbeat#g" >"${tmp}/reconcile.sh"
q "${ctr}"' | .env[] | .name + "=" + .value' "${f}" | grep -v '^INTERVAL_SECONDS=' >"${tmp}/env"
mkdir -p "${tmp}/bin"
cat >"${tmp}/bin/kubectl" <<'STUB'
#!/bin/sh
printf '%s\n' "$*" >>"${KUBECTL_LOG}"
case "$*" in
  "get pod "*) printf 'gitea-abc-1\tTrue\n' ;;
  *" auth list "*) printf 'ID|Name|Type|Enabled\n' ;;
esac
exit 0
STUB
chmod +x "${tmp}/bin/kubectl"
run_once() {  # $1 = kubectl log file
  local envs=() l
  while IFS= read -r l; do envs+=("${l}"); done <"${tmp}/env"
  : >"$1"
  env "${envs[@]}" INTERVAL_SECONDS=1 KUBECTL_LOG="$1" PATH="${tmp}/bin:${PATH}" \
    timeout 4 bash "${tmp}/reconcile.sh" >"$1.out" 2>&1
}
mkdir -p "${tmp}/creds"
printf 'gitea' >"${tmp}/creds/client-id"
printf 's3cr3t-from-openbao' >"${tmp}/creds/client-secret"
run_once "${tmp}/with.log"
check "4 the mounted client id and secret reach gitea admin auth add-oauth" \
  "$(grep -m1 -F 'auth add-oauth' "${tmp}/with.log")" \
  "exec -n gitea gitea-abc-1 -- gitea admin auth add-oauth --name openova-sso --provider openidConnect --key gitea --secret s3cr3t-from-openbao --auto-discover-url https://auth.t01.omani.works/realms/sovereign/.well-known/openid-configuration --scopes openid profile email groups --group-claim-name groups --admin-group sovereign-admins"
rm -f "${tmp}/creds/client-id" "${tmp}/creds/client-secret"
run_once "${tmp}/without.log"
check "4 control, no files: kubectl is never called" "$(wc -l <"${tmp}/without.log" | tr -d ' ')" 0
waiting='client id or client secret under /var/run/secrets/openova missing or empty — waiting'
check "4 control, no files: the script ran its ticks and waited" \
  "$(grep -m1 -o -F "${waiting}" "${tmp}/without.log.out")" "${waiting}"

for r in default off; do
  check "5 ${r}: no Deployment gitea-sso-configure and no SecretProviderClass gitea-sso" \
    "$(q '[select((.kind == "Deployment" and .metadata.name == "gitea-sso-configure") or (.kind == "SecretProviderClass" and .metadata.name == "gitea-sso"))] | length' "${tmp}/${r}.yaml")" 0
done

hr='[select(.kind == "HelmRelease")] | .[0]'
check "6 kit slot 10: sso.mountedCopy and sso.skipExternalSecret" \
  "$(yq ea "${hr}"' | .spec.values.sso | (.mountedCopy | tostring) + " " + (.skipExternalSecret | tostring)' "${slot}")" "true true"
check "6 kit slot 10: no sso.externalSecret" \
  "$(yq ea "${hr}"' | .spec.values.sso | has("externalSecret")' "${slot}")" false
check "6 kit slot 10 waits for bp-secrets-store-csi" \
  "$(yq ea "${hr}"' | [.spec.dependsOn[] | select(.name == "bp-secrets-store-csi") | .namespace] | to_json(0)' "${slot}")" '["flux-system"]'

check "7 the register has no entry gitea-oauth-source" \
  "$(yq e '[.entries[] | select(.id == "gitea-oauth-source")] | length' "${register}")" 0
check "7 the class U entries of namespace gitea are the admin credential's and the chart settings'" \
  "$(yq e '[.entries[] | select(.namespace == "gitea" and .class == "U") | .id] | to_json(0)' "${register}")" '["gitea-admin","gitea-chart-settings"]'

if [ "${failures}" -ne 0 ]; then echo "[sso-mounted-render] ${failures} case(s) FAILED"; exit 1; fi
echo "[sso-mounted-render] all cases PASS"
