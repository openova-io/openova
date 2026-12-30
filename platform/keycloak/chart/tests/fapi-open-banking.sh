#!/usr/bin/env bash
# bp-keycloak — open banking (keycloak.fapi, kit key KEYCLOAK_OPEN_BANKING).
#
# templates/fapi-init-container.yaml replaces the subchart's define
# keycloak.defaultInitContainers.prepareWriteDirs; templates/fapi-realm-profile.yaml
# renders the realm profile the organization controller applies. Cases:
#   1. the override's first part is the subchart's define, character for
#      character: a subchart bump that changes the original fails here, not on
#      a cluster
#   2. the default is off (values.yaml keycloak.fapi.enabled false)
#   3. off, the render equals the render of the chart without the two fapi
#      templates, byte for byte except the two passwords the postgresql
#      subchart draws at random on every render
#   4. on, the StatefulSet runs prepare-write-dirs and then
#      fapi-consent-provider, which copies /providers/fapi-consent.jar from the
#      values' image into the folder Keycloak mounts as its providers folder,
#      with prepare-write-dirs' security context (a second render moves only
#      prepare-write-dirs' user)
#   5. on, the ConfigMap realm-profile-open-banking is in the release
#      namespace and carries the three documents as JSON, the browser flow
#      naming the consent step fapi-consent
#   6. bootstrap-kit slot 09 sets keycloak.fapi.enabled to
#      ${KEYCLOAK_OPEN_BANKING:=false}, and the key is a line of the kit-key
#      list and of the settable list
#   7. the Keycloak Pod names the pull secret ghcr-pull with open banking on
#      and none with it off, and slot 09 sets none itself: a Sovereign without
#      the capability keeps its Pod template and does not restart Keycloak. The
#      subchart's define keycloak.imagePullSecrets is still the one the
#      override was written from
#
# On main this fails at case 1 (no override). yq expressions use plain index
# access only (chart tests run under yq v4.44.3).

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
chart_dir="$(cd "$chart_dir" && pwd)"
helm="${HELM_BIN:-helm}"

"$helm" dependency build "$chart_dir" >/dev/null 2>&1 || true

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

render() {
  "$helm" template keycloak "$1" \
    --namespace keycloak \
    --set gateway.host=auth.smoke.omani.works \
    --set sovereignFQDN=smoke.omani.works "${@:2}"
}

echo "[fapi] Case 1: the override begins with the subchart's define, character for character"
upstream_src="$(tar -xzOf "$chart_dir/charts/keycloak-25.2.0.tgz" keycloak/templates/_init_containers.tpl)"
awk '/^\{\{- define "keycloak.defaultInitContainers.prepareWriteDirs" -\}\}$/ {on=1} on && /^\{\{- end -\}\}$/ {exit} on' \
  <<<"$upstream_src" > "$tmp/upstream.tpl"
awk '/^\{\{- define "keycloak.defaultInitContainers.prepareWriteDirs" -\}\}$/ {on=1} on && /^\{\{- if \(\.Values\.fapi\)\.enabled \}\}$/ {exit} on' \
  "$chart_dir/templates/fapi-init-container.yaml" > "$tmp/override.tpl"
[ "$(wc -l < "$tmp/upstream.tpl")" -gt 20 ] || fail "the subchart's define prepareWriteDirs was not found in charts/keycloak-25.2.0.tgz: the comparison would compare nothing"
cmp -s "$tmp/upstream.tpl" "$tmp/override.tpl" || {
  diff "$tmp/upstream.tpl" "$tmp/override.tpl" >&2 || true
  fail "templates/fapi-init-container.yaml does not begin with the subchart's define prepareWriteDirs: copy the subchart's define again, then the fapi container after it"
}

echo "[fapi] Case 2: open banking is off by default"
[ "$(yq '.keycloak.fapi.enabled' "$chart_dir/values.yaml")" = "false" ] || fail "values.yaml keycloak.fapi.enabled is not false"

echo "[fapi] Case 3: off, the render is the chart's render without the fapi templates"
cp -r "$chart_dir" "$tmp/base"
rm "$tmp/base/templates/fapi-init-container.yaml" "$tmp/base/templates/fapi-realm-profile.yaml"
# The postgresql subchart draws postgres-password and password at random.
mask() { sed -E 's/^(  (postgres-)?password: )"[A-Za-z0-9]{32}"$/\1"<random>"/' "$1" > "$1.masked"; }
render "$chart_dir" > "$tmp/off.yaml"
render "$tmp/base" > "$tmp/base.yaml"
mask "$tmp/off.yaml"
mask "$tmp/base.yaml"
[ "$(grep -c '"<random>"' "$tmp/off.yaml.masked")" = "2" ] || fail "the off render holds $(grep -c '"<random>"' "$tmp/off.yaml.masked") random passwords, want the postgresql subchart's 2: the mask would hide a difference"
cmp -s "$tmp/off.yaml.masked" "$tmp/base.yaml.masked" || {
  diff "$tmp/base.yaml.masked" "$tmp/off.yaml.masked" >&2 || true
  fail "keycloak.fapi.enabled false changes the render"
}

echo "[fapi] Case 4: on, fapi-consent-provider copies the archive into Keycloak's providers folder"
render "$chart_dir" --set keycloak.fapi.enabled=true > "$tmp/on.yaml"
yq 'select(.kind == "StatefulSet" and .metadata.name == "keycloak")' "$tmp/on.yaml" > "$tmp/sts.yaml"
yq 'select(.kind == "StatefulSet" and .metadata.name == "keycloak")' "$tmp/off.yaml" > "$tmp/sts-off.yaml"
ic='.spec.template.spec.initContainers'
[ "$(yq "[$ic[] | .name] | join(\",\")" "$tmp/sts-off.yaml")" = "prepare-write-dirs" ] || fail "off, the init containers are '$(yq "[$ic[] | .name] | join(\",\")" "$tmp/sts-off.yaml")', want prepare-write-dirs"
[ "$(yq "[$ic[] | .name] | join(\",\")" "$tmp/sts.yaml")" = "prepare-write-dirs,fapi-consent-provider" ] || fail "on, the init containers are '$(yq "[$ic[] | .name] | join(\",\")" "$tmp/sts.yaml")', want prepare-write-dirs,fapi-consent-provider"
want_image="$(yq '.keycloak.fapi.image.registry + "/" + .keycloak.fapi.image.repository + ":" + .keycloak.fapi.image.tag' "$chart_dir/values.yaml")"
[ "$(yq "$ic[1].image" "$tmp/sts.yaml")" = "$want_image" ] || fail "fapi-consent-provider runs '$(yq "$ic[1].image" "$tmp/sts.yaml")', want the values' image $want_image"
[ "$(yq "$ic[1].command | join(\" \")" "$tmp/sts.yaml")" = "cp /providers/fapi-consent.jar /emptydir/app-providers-dir/fapi-consent.jar" ] || fail "fapi-consent-provider runs '$(yq "$ic[1].command | join(\" \")" "$tmp/sts.yaml")', not the copy of /providers/fapi-consent.jar"
[ "$(yq "$ic[1] | has(\"args\")" "$tmp/sts.yaml")" = "false" ] || fail "fapi-consent-provider carries args: the copy is the command alone"
[ "$(yq "$ic[1].volumeMounts[0].name + \":\" + $ic[1].volumeMounts[0].mountPath" "$tmp/sts.yaml")" = "empty-dir:/emptydir" ] || fail "fapi-consent-provider does not mount empty-dir at /emptydir"
[ "$(yq '.spec.template.spec.containers[0].volumeMounts[] | select(.mountPath == "/opt/bitnami/keycloak/providers") | .name + ":" + .subPath' "$tmp/sts.yaml")" = "empty-dir:app-providers-dir" ] || fail "Keycloak does not mount empty-dir app-providers-dir as /opt/bitnami/keycloak/providers: the copied archive would not be read"
[ "$(yq -o=json -I=0 "$ic[1].securityContext" "$tmp/sts.yaml")" = "$(yq -o=json -I=0 "$ic[0].securityContext" "$tmp/sts.yaml")" ] || fail "fapi-consent-provider does not run with prepare-write-dirs' security context"
[ "$(yq -o=json -I=0 "$ic[1].securityContext.runAsUser" "$tmp/sts.yaml")" != "null" ] || fail "prepare-write-dirs renders no runAsUser: the security-context comparison compares nothing"
[ "$(yq -o=json -I=0 "$ic[1].resources" "$tmp/sts.yaml")" = "$(yq -o=json -I=0 "$ic[0].resources" "$tmp/sts.yaml")" ] || fail "fapi-consent-provider does not take prepare-write-dirs' resources"
[ "$(yq -o=json -I=0 "$ic[0].resources.limits" "$tmp/sts.yaml")" != "null" ] || fail "prepare-write-dirs renders no resource limits: the resources comparison compares nothing"
# By default Keycloak's own container runs as the same user, so a second render
# moves only prepare-write-dirs' user and resources: fapi-consent-provider must
# follow them.
render "$chart_dir" --set keycloak.fapi.enabled=true \
  --set keycloak.defaultInitContainers.prepareWriteDirs.containerSecurityContext.runAsUser=4321 \
  --set keycloak.defaultInitContainers.prepareWriteDirs.resources.limits.memory=99Mi > "$tmp/on-user.yaml"
yq 'select(.kind == "StatefulSet" and .metadata.name == "keycloak")' "$tmp/on-user.yaml" > "$tmp/sts-user.yaml"
[ "$(yq "$ic[1].securityContext.runAsUser" "$tmp/sts-user.yaml")" = "4321" ] || fail "with prepare-write-dirs' user set to 4321, fapi-consent-provider runs as '$(yq "$ic[1].securityContext.runAsUser" "$tmp/sts-user.yaml")': it does not take prepare-write-dirs' security context"
[ "$(yq "$ic[1].resources.limits.memory" "$tmp/sts-user.yaml")" = "99Mi" ] || fail "with prepare-write-dirs' memory limit set to 99Mi, fapi-consent-provider's is '$(yq "$ic[1].resources.limits.memory" "$tmp/sts-user.yaml")': it does not take prepare-write-dirs' resources"
# A third render switches prepare-write-dirs' security context and resources
# off: fapi-consent-provider renders neither.
render "$chart_dir" --set keycloak.fapi.enabled=true \
  --set keycloak.defaultInitContainers.prepareWriteDirs.containerSecurityContext.enabled=false \
  --set keycloak.defaultInitContainers.prepareWriteDirs.resourcesPreset=none > "$tmp/on-bare.yaml"
yq 'select(.kind == "StatefulSet" and .metadata.name == "keycloak")' "$tmp/on-bare.yaml" > "$tmp/sts-bare.yaml"
[ "$(yq "[$ic[] | has(\"securityContext\") or has(\"resources\")] | join(\",\")" "$tmp/sts-bare.yaml")" = "false,false" ] || fail "with prepare-write-dirs' security context and resources off, the init containers render a security context or resources: '$(yq "[$ic[] | has(\"securityContext\") or has(\"resources\")] | join(\",\")" "$tmp/sts-bare.yaml")', want false,false"

echo "[fapi] Case 5: on, the ConfigMap realm-profile-open-banking carries the three documents"
yq 'select(.kind == "ConfigMap" and .metadata.name == "realm-profile-open-banking")' "$tmp/on.yaml" > "$tmp/cm.yaml"
[ "$(yq '.metadata.namespace' "$tmp/cm.yaml")" = "keycloak" ] || fail "on, no ConfigMap realm-profile-open-banking in the release namespace keycloak"
[ "$(yq '.data | keys | sort | join(",")' "$tmp/cm.yaml")" = "browser-flow.json,client-policies.json,client-profiles.json" ] || fail "the ConfigMap carries '$(yq '.data | keys | sort | join(",")' "$tmp/cm.yaml")', want browser-flow.json,client-policies.json,client-profiles.json"
for key in browser-flow.json client-policies.json client-profiles.json; do
  yq ".data[\"$key\"]" "$tmp/cm.yaml" > "$tmp/$key"
  yq -p=json -o=json '.' "$tmp/$key" > /dev/null 2>&1 || fail "$key in the ConfigMap is not JSON"
done
[ "$(yq -p=json -o=yaml '.steps[1].authenticator' "$tmp/browser-flow.json")" = "fapi-consent" ] || fail "the browser flow's second step is not the consent step fapi-consent"
[ "$(yq -p=json -o=yaml '.policies[0].name' "$tmp/client-policies.json")" = "open-banking" ] || fail "the client policy open-banking is not the first policy"

echo "[fapi] Case 6: bootstrap-kit slot 09 sets keycloak.fapi.enabled from the kit key KEYCLOAK_OPEN_BANKING, default false"
repo="$(cd "$chart_dir/../../.." && pwd)"
slot="$repo/clusters/_template/bootstrap-kit/09-keycloak.yaml"
[ -f "$slot" ] || fail "no bootstrap-kit slot $slot: the case would test nothing"
[ "$(yq 'select(.kind == "HelmRelease") | .spec.values.keycloak.fapi.enabled' "$slot")" = '${KEYCLOAK_OPEN_BANKING:=false}' ] || fail "slot 09 sets keycloak.fapi.enabled to '$(yq 'select(.kind == "HelmRelease") | .spec.values.keycloak.fapi.enabled' "$slot")', want \${KEYCLOAK_OPEN_BANKING:=false}"
for list in docs/contracts/c5-kit-keys.txt docs/contracts/c5-kit-keys-settable.txt; do
  grep -qx 'KEYCLOAK_OPEN_BANKING' "$repo/$list" || fail "KEYCLOAK_OPEN_BANKING is not a line of $list: a Sovereign's variables cannot set it"
done

echo "[fapi] Case 7: the Keycloak Pod names a pull secret only with open banking on"
tar -xzOf "$chart_dir/charts/keycloak-25.2.0.tgz" keycloak/templates/_helpers.tpl > "$tmp/helpers.tpl"
awk '/^\{\{- define "keycloak.imagePullSecrets" -\}\}$/ {on=1} on {print} on && /^\{\{- end -\}\}$/ {exit}' "$tmp/helpers.tpl" > "$tmp/pull.tpl"
cat > "$tmp/pull-want.tpl" <<'EOF'
{{- define "keycloak.imagePullSecrets" -}}
{{- include "common.images.renderPullSecrets" (dict "images" (list .Values.image .Values.keycloakConfigCli.image) "context" .) -}}
{{- end -}}
EOF
cmp -s "$tmp/pull-want.tpl" "$tmp/pull.tpl" || {
  diff "$tmp/pull-want.tpl" "$tmp/pull.tpl" >&2 || true
  fail "the subchart's define keycloak.imagePullSecrets changed: carry the change into templates/fapi-init-container.yaml"
}
[ "$(yq '.spec.template.spec | has("imagePullSecrets")' "$tmp/sts-off.yaml")" = "false" ] || fail "off, the Keycloak Pod names a pull secret: every Sovereign would restart Keycloak for a capability it does not use"
[ "$(yq '[.spec.template.spec.imagePullSecrets[] | .name] | join(",")' "$tmp/sts.yaml")" = "ghcr-pull" ] || fail "on, the Keycloak Pod names the pull secrets '$(yq '[.spec.template.spec.imagePullSecrets[] | .name] | join(",")' "$tmp/sts.yaml")', want ghcr-pull: the registry refuses keycloak-fapi-consent without a login"
[ "$(yq 'select(.kind == "HelmRelease") | .spec.values.keycloak.image.pullSecrets' "$slot")" = "null" ] || fail "slot 09 sets keycloak.image.pullSecrets: the Pod would name it with open banking off too"

echo "fapi-open-banking: PASS"
