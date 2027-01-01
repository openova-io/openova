#!/usr/bin/env bash
# bp-machine-operations: render test of the cloud's key of the source
# cloud-account (INF-320): the SecretProviderClass cloud-credential
# (templates/secretproviderclass-cloud.yaml), its volume on the inventory
# controller (templates/deployment-inventory.yaml), and the path the hand-over
# writes for it.
#
# Rules:
#   C1  Switched on with sources.cloudAccount set (provider huawei, a pack
#       whose adapter lists machines, cloud region example-1, credentialFile
#       hcloud_token) and provider.inventory true, the render holds exactly one
#       SecretProviderClass, cloud-credential of the release namespace, with
#       exactly the spec of expected below: provider openbao, role
#       machine-inventory, audience openbao, one object, the file hcloud_token
#       read from openova/apps/machine-ops/cloud-credential/e1, and no
#       secretObjects. The MachineSource cloud-account names the provider and
#       the cloud region.
#   C2  The Deployment machine-controller-inventory mounts the volume
#       cloud-credential read-only at the directory the source reads
#       (CloudDir of internal/machines/source/cloudaccount.go), and that volume
#       is the CSI volume of the driver secrets-store.csi.k8s.io, read-only, of
#       the SecretProviderClass cloud-credential.
#   C3  The render holds no Secret object, no SecretProviderClass with
#       secretObjects, and the inventory container has no envFrom and no env
#       but the path of the listener CA (CATALYST_OPENBAO_CA_FILE, a literal
#       path): the key reaches the controller as a file only.
#   C4  At the chart's defaults, switched on with sources.cloudAccount off, and
#       switched on with sources.cloudAccount set but provider.inventory at its
#       default (the adapter lists no machines), no SecretProviderClass
#       cloud-credential, no volume or volume mount of it on the inventory
#       controller and no MachineSource cloud-account is rendered: all four
#       render on one condition, bp-machine-operations.cloudAccountSource.
#   C5  A credentialFile that is empty, or not a file name of lower-case
#       letters, digits and _, fails the render and names
#       .Values.sources.cloudAccount.credentialFile.
#   C6  The hand-over writes that path: the Hetzner pack maps its input
#       hcloud_token to the reader machine-ops/cloud-credential
#       (infra/providers/hetzner/workspaces/cloud-values.yaml), and that reader
#       is one of handoverReaders of bp-openbao (platform/openbao/chart/values.yaml).
#   C7  The provider packs state the capability: kit slot 64, a release of
#       flux-system, reads the optional ConfigMap
#       provider-values-bp-machine-operations (key values.yaml) and its own
#       values set no provider, no sources.cloudAccount.provider and no
#       sources.cloudAccount.cloudRegion. Each pack under
#       clusters/_template/providers/ whose adapter
#       (internal/providers/<pack>/) has ListMachines lists
#       values/provider-values-bp-machine-operations.yaml, that document is the
#       ConfigMap of flux-system watched by helm-controller with
#       provider.inventory true, the pack as sources.cloudAccount.provider and
#       as cloudRegion "${CLOUD_REGION}" where the pack's substitutes
#       (infra/providers/<pack>/provider-substitutes.yaml.tftpl) define
#       CLOUD_REGION, else none, and the chart rendered with it holds the
#       source cloud-account of that provider and region. A pack whose adapter
#       has no ListMachines states no inventory.
#
# --self-test changes a copy of the chart for rules C1 to C5 and of the
# producer files for C6 and C7, one copy per mutant call below, and fails
# unless each copy breaks its rule.
# Tools: bash, helm, yq. Exit 0 = pass, 1 = a rule failed.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
chart="$(cd "$here/.." && pwd)"
mode=check
case "${1:-}" in
  --self-test) mode=self-test ;;
  "") ;;
  *) chart="$(cd "$1" && pwd)" ;;
esac
repo="$(cd "$chart/../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

NS=machine-ops
READER=machine-ops/cloud-credential
FILE=hcloud_token
expected() {
  cat <<EOF
provider: openbao
parameters:
  openbaoAddress: https://openbao.openbao.svc.cluster.local:8202
  roleName: machine-inventory
  audience: openbao
  objects: |
    - objectName: $FILE
      secretPath: secret/data/openova/apps/$READER/e1
      secretKey: password
EOF
}
base=(--set enabled=true --set image=registry.example/catalyst-api:test --set runner.image=registry.example/machine-runner:test
      --set evidence.endpoint=https://objects.example --set evidence.region=example-1)
cloud=(--set sources.cloudAccount.enabled=true --set sources.cloudAccount.provider=huawei --set sources.cloudAccount.cloudRegion=example-1)
inv=(--set provider.inventory=true)

# The files outside the chart that the rules read, relative to the repository.
CLOUDDIR_GO=products/catalyst/bootstrap/api/internal/machines/source/cloudaccount.go
HETZNER=infra/providers/hetzner/workspaces/cloud-values.yaml
OPENBAO=platform/openbao/chart/values.yaml
KIT=clusters/_template/bootstrap-kit/64-bp-machine-operations.yaml
PACKS=clusters/_template/providers
ADAPTERS=products/catalyst/bootstrap/api/internal/providers
SUBST=infra/providers  # <pack>/provider-substitutes.yaml.tftpl
PV=provider-values-bp-machine-operations

# check <chart dir> <root dir>: one line per broken rule; returns 1 when a rule is broken.
# <root dir> holds the files and folders above at their repository paths.
check() {
  local c="$1" root="$2" w="$tmp/w-$RANDOM" bad=0 got want at f
  mkdir -p "$w"
  if ! helm template mo "$c" --namespace "$NS" "${base[@]}" "${cloud[@]}" "${inv[@]}" --set sources.cloudAccount.credentialFile="$FILE" > "$w/on.yaml" 2> "$w/on.err"; then
    echo "C1: the render with the cloud account fails: $(tr '\n' ' ' < "$w/on.err")"; return 1
  fi
  # The class of the bus password is render.sh's (R3).
  yq ea 'select(.kind == "SecretProviderClass" and (.metadata.name | test("-bus-e") | not))' "$w/on.yaml" > "$w/spc.yaml"
  got="$(yq ea '[.metadata.namespace + "/" + .metadata.name] | join(",")' "$w/spc.yaml")"
  if [ "$got" != "$NS/cloud-credential" ]; then
    echo "C1: the SecretProviderClass objects are '$got', want $NS/cloud-credential"; bad=1
  elif ! diff -u <(expected | yq -o=json ".") <(yq ea -o=json '.spec' "$w/spc.yaml") > "$w/spec.diff"; then
    echo "C1: the spec of cloud-credential is not expected: $(tr '\n' ' ' < "$w/spec.diff")"; bad=1
  fi
  got="$(yq ea 'select(.kind == "MachineSource" and .metadata.name == "cloud-account") | .spec.type + "," + .spec.provider + "," + .spec.cloudRegion' "$w/on.yaml")"
  if [ "$got" != "cloud-account,huawei,example-1" ]; then
    echo "C1: the MachineSource cloud-account is '$got', want cloud-account,huawei,example-1"; bad=1
  fi

  yq ea 'select(.kind == "Deployment" and .metadata.name == "machine-controller-inventory") | .spec.template.spec' "$w/on.yaml" > "$w/pod.yaml"
  want="$(sed -n 's|^const CloudDir = "\(.*\)"$|\1|p' "$root/$CLOUDDIR_GO")"
  got="$(yq -o=json -I=0 '[.containers[] | select(.name == "machine-controller") | .volumeMounts[] | select(.name == "cloud-credential")]' "$w/pod.yaml")"
  if [ -z "$want" ] || [ "$got" != "[{\"name\":\"cloud-credential\",\"mountPath\":\"$want\",\"readOnly\":true}]" ]; then
    echo "C2: the inventory container mounts cloud-credential as '$got', want it read-only at '$want' (CloudDir)"; bad=1
  fi
  got="$(yq -o=json -I=0 '[.volumes[] | select(.name == "cloud-credential")]' "$w/pod.yaml")"
  if [ "$got" != '[{"name":"cloud-credential","csi":{"driver":"secrets-store.csi.k8s.io","readOnly":true,"volumeAttributes":{"secretProviderClass":"cloud-credential"}}}]' ]; then
    echo "C2: the volume cloud-credential is '$got', want the read-only CSI volume of SecretProviderClass cloud-credential"; bad=1
  fi

  got="$(yq ea '[select(.kind == "Secret")] | length' "$w/on.yaml")"
  if [ "$got" != 0 ]; then echo "C3: the render holds $got Secret objects"; bad=1; fi
  got="$(yq ea '[select(.kind == "SecretProviderClass" and .spec.secretObjects != null)] | length' "$w/on.yaml")"
  if [ "$got" != 0 ]; then echo "C3: $got SecretProviderClass objects carry secretObjects"; bad=1; fi
  got="$(yq '[.containers[] | select(.envFrom != null or ((.env // []) | any_c(.name != "CATALYST_OPENBAO_CA_FILE"
    or .value != "/etc/openbao-listener-ca/ca.crt" or .valueFrom != null))) | .name] | join(",")' "$w/pod.yaml")"
  if [ -n "$got" ]; then echo "C3: the inventory containers '$got' carry env or envFrom"; bad=1; fi

  for at in off defaults "on at the default inventory capability"; do
    if [ "$at" = off ]; then
      helm template mo "$c" --namespace "$NS" "${base[@]}" > "$w/off.yaml" 2> "$w/off.err" || { echo "C4: the render with the cloud account off fails: $(tr '\n' ' ' < "$w/off.err")"; bad=1; continue; }
    elif [ "$at" != defaults ]; then
      helm template mo "$c" --namespace "$NS" "${base[@]}" "${cloud[@]}" > "$w/off.yaml" 2> "$w/off.err" || { echo "C4: the render with the cloud account $at fails: $(tr '\n' ' ' < "$w/off.err")"; bad=1; continue; }
    else
      helm template mo "$c" --namespace "$NS" > "$w/off.yaml" 2> "$w/off.err" || { echo "C4: the render at the defaults fails: $(tr '\n' ' ' < "$w/off.err")"; bad=1; continue; }
    fi
    got="$(yq ea '[select((.kind == "SecretProviderClass" and .metadata.name == "cloud-credential") or (.kind == "MachineSource" and .metadata.name == "cloud-account")) | .kind] | join(",")' "$w/off.yaml")"
    got="$got$(yq ea '[select(.kind == "Deployment") | .spec.template.spec.volumes[] | select(.name == "cloud-credential") | .name] | join(",")' "$w/off.yaml")"
    got="$got$(yq ea '[select(.kind == "Deployment") | .spec.template.spec.containers[] | (.volumeMounts // [])[] | select(.name == "cloud-credential") | "mount " + .name] | join(",")' "$w/off.yaml")"
    if [ -n "$got" ]; then echo "C4: with the cloud account $at the render holds '$got'"; bad=1; fi
  done

  for f in "" HCLOUD_TOKEN ../hcloud_token hcloud-token 1token; do
    if helm template mo "$c" --namespace "$NS" "${base[@]}" "${cloud[@]}" "${inv[@]}" --set sources.cloudAccount.credentialFile="$f" > /dev/null 2> "$w/err"; then
      echo "C5: the credentialFile '$f' renders"; bad=1
    elif ! grep -q -F '.Values.sources.cloudAccount.credentialFile' "$w/err"; then
      echo "C5: the failed render of credentialFile '$f' names another value: $(tr '\n' ' ' < "$w/err")"; bad=1
    fi
  done

  got="$(yq "[.values[] | select(.readers[] == \"$READER\") | .input] | join(\",\")" "$root/$HETZNER")"
  if [ "$got" != "$FILE" ]; then
    echo "C6: the Hetzner pack maps the inputs '$got' to reader $READER, want $FILE"; bad=1
  fi
  got="$(yq "[.handoverReaders[] | select(. == \"$READER\")] | length" "$root/$OPENBAO")"
  if [ "$got" != 1 ]; then
    echo "C6: handoverReaders of bp-openbao lists $READER $got times, want once"; bad=1
  fi

  got="$(yq ea -o=json -I=0 "[select(.kind == \"HelmRelease\") | .spec.valuesFrom[] | select(.name == \"$PV\")]" "$root/$KIT")"
  if [ "$got" != "[{\"kind\":\"ConfigMap\",\"name\":\"$PV\",\"valuesKey\":\"values.yaml\",\"optional\":true}]" ]; then
    echo "C7: slot 64 reads the pack's values as '$got', want the optional ConfigMap $PV, key values.yaml"; bad=1
  fi
  got="$(yq ea 'select(.kind == "HelmRelease") | .metadata.namespace + " " + ((.spec.values.provider // "null") | tostring) + " " + ((.spec.values.sources.cloudAccount.provider // "null") | tostring) + " " + ((.spec.values.sources.cloudAccount.cloudRegion // "null") | tostring)' "$root/$KIT")"
  if [ "$got" != "flux-system null null null" ]; then
    echo "C7: slot 64 is '$got' (namespace, provider, sources.cloudAccount.provider and cloudRegion), want flux-system null null null: its own values win over the pack's"; bad=1
  fi
  for at in "$root/$PACKS"/*/; do
    at="$(basename "$at")"
    f="$root/$PACKS/$at/values/$PV.yaml"
    if ! grep -q -s --exclude='*_test.go' -E '^func \([^)]*\) ListMachines\(' "$root/$ADAPTERS/$at"/*.go; then
      if [ -f "$f" ] && [ "$(yq '.data["values.yaml"]' "$f" | yq '.provider.inventory')" = true ]; then
        echo "C7: the pack $at states inventory, but its adapter has no ListMachines"; bad=1
      fi
      continue
    fi
    if [ "$(yq "[.resources[] | select(. == \"values/$PV.yaml\")] | length" "$root/$PACKS/$at/kustomization.yaml")" != 1 ]; then
      echo "C7: the pack $at does not list values/$PV.yaml"; bad=1
    fi
    [ -f "$f" ] || { echo "C7: the pack $at has no $PV document"; bad=1; continue; }
    got="$(yq '.kind + "/" + .metadata.namespace + "/" + .metadata.name + "/" + (.metadata.labels["reconcile.fluxcd.io/watch"] | tostring)' "$f")"
    if [ "$got" != "ConfigMap/flux-system/$PV/Enabled" ]; then echo "C7: the document of the pack $at is '$got', want ConfigMap/flux-system/$PV/Enabled"; bad=1; fi
    yq '.data["values.yaml"]' "$f" > "$w/pack.yaml"
    region=null
    # shellcheck disable=SC2016 # the Flux substitute, not the shell's
    grep -q -s -E '^CLOUD_REGION: ' "$root/$SUBST/$at/provider-substitutes.yaml.tftpl" && region='${CLOUD_REGION}'
    got="$(yq '(.provider.inventory | tostring) + "," + .sources.cloudAccount.provider + "," + ((.sources.cloudAccount.cloudRegion // "null") | tostring)' "$w/pack.yaml")"
    if [ "$got" != "true,$at,$region" ]; then echo "C7: the pack $at states '$got', want true,$at,$region"; bad=1; continue; fi
    want=()
    if [ "$region" = null ]; then region=example-1; want=(--set sources.cloudAccount.cloudRegion=example-1); fi
    if ! helm template mo "$c" --namespace "$NS" -f "$w/pack.yaml" "${base[@]}" --set sources.cloudAccount.enabled=true \
         --set sources.cloudAccount.credentialFile="$FILE" "${want[@]}" > "$w/pack-on.yaml" 2> "$w/pack.err"; then
      echo "C7: the render with the values of the pack $at fails: $(tr '\n' ' ' < "$w/pack.err")"; bad=1; continue
    fi
    got="$(yq ea 'select(.kind == "MachineSource" and .metadata.name == "cloud-account") | .spec.provider + "," + .spec.cloudRegion' "$w/pack-on.yaml")"
    if [ "$got" != "$at,$region" ]; then echo "C7: with the values of the pack $at the source cloud-account names '$got', want $at,$region"; bad=1; fi
  done
  return "$bad"
}

if [ "$mode" = check ]; then
  check "$chart" "$repo" || { echo "FAIL: cloud-credential render"; exit 1; }
  echo "cloud-credential render: C1 to C7 hold"
  exit 0
fi

# mutant <name> <rule> <file of the copy> <sed expression>: the copy must break <rule>.
# A file under chart/ is of the chart's copy; any other is of the root's copy.
mutant() {
  local name="$1" rule="$2" file="$3" expr="$4" d="$tmp/m-$RANDOM" p orig
  mkdir -p "$d/root"
  cp -R "$chart" "$d/chart"
  for p in "$CLOUDDIR_GO" "$HETZNER" "$OPENBAO" "$repo/$SUBST"/*/provider-substitutes.yaml.tftpl; do
    p="${p#"$repo/"}"
    mkdir -p "$d/root/$(dirname "$p")"
    cp "$repo/$p" "$d/root/$p"
  done
  mkdir -p "$d/root/$(dirname "$KIT")" "$d/root/$(dirname "$PACKS")" "$d/root/$(dirname "$ADAPTERS")"
  cp "$repo/$KIT" "$d/root/$KIT"
  cp -R "$repo/$PACKS" "$d/root/$PACKS"
  cp -R "$repo/$ADAPTERS" "$d/root/$ADAPTERS"
  orig="$repo/${file#root/}"
  [ "${file%%/*}" = chart ] && orig="$chart/${file#chart/}"
  sed -i "$expr" "$d/$file"
  if cmp -s "$d/$file" "$orig"; then
    echo "FAIL: self-test $name: the change did not apply to $file" >&2; exit 1
  fi
  if check "$d/chart" "$d/root" > "$d/out.txt" 2>&1; then
    echo "FAIL: self-test $name: a copy that breaks $rule passes" >&2; exit 1
  fi
  grep -q "^$rule: " "$d/out.txt" || { echo "FAIL: self-test $name: no line for $rule:" >&2; cat "$d/out.txt" >&2; exit 1; }
  echo "ok   $rule: fails when $name"
  cases=$((cases + 1))
}
cases=0
S=chart/templates/secretproviderclass-cloud.yaml
D=chart/templates/deployment-inventory.yaml
mutant "the class logs in as the operations controller" C1 "$S" 's|roleName: machine-inventory|roleName: machine-controller|'
mutant "the class reads another epoch"   C1 "$S" 's|cloud-credential/e1|cloud-credential/e2|'
mutant "the source names no cloud region" C1 chart/templates/sources.yaml 's|^  cloudRegion: .*$|  cloudRegion: "elsewhere"|'
mutant "the key is mounted elsewhere"    C2 "$D" 's|mountPath: /var/run/secrets/openova/cloud|mountPath: /var/run/cloud|'
mutant "the volume names another class"  C2 "$D" 's|secretProviderClass: cloud-credential|secretProviderClass: evidence-store|'
mutant "the class syncs a Secret"        C3 "$S" 's|secretKey: password|secretKey: password\n  secretObjects:\n    - secretName: cloud-credential\n      type: Opaque|'
# shellcheck disable=SC2016 # the dollar sign is sed's last line, not the shell's
mutant "the chart renders a Secret"      C3 "$S" '$s|^{{- end }}$|---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: cloud-credential\n{{- end }}|'
mutant "the key is passed as env"        C3 "$D" 's|^            - --controllers=inventory$|            - --controllers=inventory\n          envFrom:\n            - secretRef:\n                name: cloud-credential|'
mutant "the volume is always rendered"   C4 "$D" 's|^      {{- if include "bp-machine-operations.cloudAccountSource" . }}$|      {{- if true }}|'
mutant "the mount is always rendered"    C4 "$D" 's|^          {{- if include "bp-machine-operations.cloudAccountSource" . }}$|          {{- if true }}|'
mutant "the source ignores the inventory capability" C4 chart/templates/sources.yaml 's|^{{- if include "bp-machine-operations.cloudAccountSource" . }}$|{{- if and .Values.enabled .Values.sources.cloudAccount.enabled }}|'
mutant "the class ignores the inventory capability"  C4 "$S" 's|^{{- if include "bp-machine-operations.cloudAccountSource" . }}$|{{- if and .Values.enabled .Values.sources.cloudAccount.enabled }}|'
mutant "the chart claims the capability by default" C4 chart/values.yaml 's|^  inventory: false$|  inventory: true|'
# shellcheck disable=SC2016 # the dollar sign is the template's, not the shell's
mutant "any file name is accepted"       C5 "$S" '/regexMatch/s|(toString $file)|"x"|'
mutant "the pack maps no input to the reader" C6 "root/$HETZNER" 's|, machine-ops/cloud-credential||'
mutant "bp-openbao lets nobody write the reader" C6 "root/$OPENBAO" '/^  - machine-ops\/cloud-credential$/d'
mutant "slot 64 requires the pack's values" C7 "root/$KIT" 's|^      optional: true$|      optional: false|'
mutant "slot 64 reads another ConfigMap"   C7 "root/$KIT" "s|^      name: $PV$|      name: provider-values-other|"
mutant "slot 64 sets the capability itself" C7 "root/$KIT" 's|^  values:$|  values:\n    provider:\n      inventory: false|'
mutant "slot 64 names the source's provider" C7 "root/$KIT" 's|^  values:$|  values:\n    sources:\n      cloudAccount:\n        provider: hetzner|'
mutant "slot 64 names the cloud region"    C7 "root/$KIT" 's|^  values:$|  values:\n    sources:\n      cloudAccount:\n        cloudRegion: fsn1|'
mutant "slot 64 is not of flux-system"     C7 "root/$KIT" 's|^  namespace: flux-system$|  namespace: machine-ops|'
mutant "the Huawei pack does not list its document" C7 "root/$PACKS/huawei/kustomization.yaml" "\|values/$PV.yaml|d"
mutant "the Huawei document is not of flux-system" C7 "root/$PACKS/huawei/values/$PV.yaml" 's|^  namespace: flux-system$|  namespace: machine-ops|'
mutant "the Huawei document is not watched" C7 "root/$PACKS/huawei/values/$PV.yaml" 's|reconcile.fluxcd.io/watch: Enabled|reconcile.fluxcd.io/watch: Disabled|'
mutant "the Huawei pack states no inventory" C7 "root/$PACKS/huawei/values/$PV.yaml" 's|^      inventory: true$|      inventory: false|'
# shellcheck disable=SC2016 # the dollar sign is the Flux substitute's, not the shell's
mutant "the Huawei document names a fixed region" C7 "root/$PACKS/huawei/values/$PV.yaml" 's|cloudRegion: "\${CLOUD_REGION}"|cloudRegion: "me-east-1"|'
mutant "the Huawei substitutes define no region" C7 "root/$SUBST/huawei/provider-substitutes.yaml.tftpl" '/^CLOUD_REGION: /d'
mutant "the local pack names another provider" C7 "root/$PACKS/local/values/$PV.yaml" 's|^        provider: local$|        provider: huawei|'
mutant "the local adapter lists no machines" C7 "root/$ADAPTERS/local/inventory.go" 's|) ListMachines(|) listMachines(|'
echo "self-test passed: $cases cases"
