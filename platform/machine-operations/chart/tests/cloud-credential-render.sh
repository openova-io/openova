#!/usr/bin/env bash
# bp-machine-operations: render test of the cloud's key of the source
# cloud-account (INF-320): the SecretProviderClass cloud-credential
# (templates/secretproviderclass-cloud.yaml), its volume on the inventory
# controller (templates/deployment-inventory.yaml), and the path the hand-over
# writes for it.
#
# Rules:
#   C1  Switched on with sources.cloudAccount set (provider hetzner, cloud
#       region fsn1, credentialFile hcloud_token), the render holds exactly one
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
#       secretObjects, and the inventory container has no env and no envFrom:
#       the key reaches the controller as a file only.
#   C4  At the chart's defaults, and switched on with sources.cloudAccount off,
#       no SecretProviderClass cloud-credential, no volume on the inventory
#       controller and no MachineSource cloud-account is rendered.
#   C5  A credentialFile that is empty, or not a file name of lower-case
#       letters, digits and _, fails the render and names
#       .Values.sources.cloudAccount.credentialFile.
#   C6  The hand-over writes that path: the Hetzner pack maps its input
#       hcloud_token to the reader machine-ops/cloud-credential
#       (infra/providers/hetzner/workspaces/cloud-values.yaml), and that reader
#       is one of handoverReaders of bp-openbao (platform/openbao/chart/values.yaml).
#
# --self-test changes a copy of the chart for rules C1 to C5 and of the two
# producer files for C6, twelve copies, and fails unless each copy breaks its
# rule.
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
  openbaoAddress: http://openbao.openbao.svc.cluster.local:8200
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
cloud=(--set sources.cloudAccount.enabled=true --set sources.cloudAccount.provider=hetzner --set sources.cloudAccount.cloudRegion=fsn1)

# The files outside the chart that the rules read, relative to the repository.
CLOUDDIR_GO=products/catalyst/bootstrap/api/internal/machines/source/cloudaccount.go
HETZNER=infra/providers/hetzner/workspaces/cloud-values.yaml
OPENBAO=platform/openbao/chart/values.yaml

# check <chart dir> <root dir>: one line per broken rule; returns 1 when a rule is broken.
# <root dir> holds the three files above at their repository paths.
check() {
  local c="$1" root="$2" w="$tmp/w-$RANDOM" bad=0 got want at f
  mkdir -p "$w"
  if ! helm template mo "$c" --namespace "$NS" "${base[@]}" "${cloud[@]}" --set sources.cloudAccount.credentialFile="$FILE" > "$w/on.yaml" 2> "$w/on.err"; then
    echo "C1: the render with the cloud account fails: $(tr '\n' ' ' < "$w/on.err")"; return 1
  fi
  yq ea 'select(.kind == "SecretProviderClass")' "$w/on.yaml" > "$w/spc.yaml"
  got="$(yq ea '[.metadata.namespace + "/" + .metadata.name] | join(",")' "$w/spc.yaml")"
  if [ "$got" != "$NS/cloud-credential" ]; then
    echo "C1: the SecretProviderClass objects are '$got', want $NS/cloud-credential"; bad=1
  elif ! diff -u <(expected | yq -o=json ".") <(yq ea -o=json '.spec' "$w/spc.yaml") > "$w/spec.diff"; then
    echo "C1: the spec of cloud-credential is not expected: $(tr '\n' ' ' < "$w/spec.diff")"; bad=1
  fi
  got="$(yq ea 'select(.kind == "MachineSource" and .metadata.name == "cloud-account") | .spec.type + "," + .spec.provider + "," + .spec.cloudRegion' "$w/on.yaml")"
  if [ "$got" != "cloud-account,hetzner,fsn1" ]; then
    echo "C1: the MachineSource cloud-account is '$got', want cloud-account,hetzner,fsn1"; bad=1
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
  got="$(yq '[.containers[] | select(.env != null or .envFrom != null) | .name] | join(",")' "$w/pod.yaml")"
  if [ -n "$got" ]; then echo "C3: the inventory containers '$got' carry env or envFrom"; bad=1; fi

  for at in off defaults; do
    if [ "$at" = off ]; then
      helm template mo "$c" --namespace "$NS" "${base[@]}" > "$w/off.yaml" 2> "$w/off.err" || { echo "C4: the render with the cloud account off fails: $(tr '\n' ' ' < "$w/off.err")"; bad=1; continue; }
    else
      helm template mo "$c" --namespace "$NS" > "$w/off.yaml" 2> "$w/off.err" || { echo "C4: the render at the defaults fails: $(tr '\n' ' ' < "$w/off.err")"; bad=1; continue; }
    fi
    got="$(yq ea '[select((.kind == "SecretProviderClass" and .metadata.name == "cloud-credential") or (.kind == "MachineSource" and .metadata.name == "cloud-account")) | .kind] | join(",")' "$w/off.yaml")"
    got="$got$(yq ea '[select(.kind == "Deployment") | .spec.template.spec.volumes[] | select(.name == "cloud-credential") | .name] | join(",")' "$w/off.yaml")"
    if [ -n "$got" ]; then echo "C4: with the cloud account $at the render holds '$got'"; bad=1; fi
  done

  for f in "" HCLOUD_TOKEN ../hcloud_token hcloud-token 1token; do
    if helm template mo "$c" --namespace "$NS" "${base[@]}" "${cloud[@]}" --set sources.cloudAccount.credentialFile="$f" > /dev/null 2> "$w/err"; then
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
  return "$bad"
}

if [ "$mode" = check ]; then
  check "$chart" "$repo" || { echo "FAIL: cloud-credential render"; exit 1; }
  echo "cloud-credential render: C1 to C6 hold"
  exit 0
fi

# mutant <name> <rule> <file of the copy> <sed expression>: the copy must break <rule>.
# A file under chart/ is of the chart's copy; any other is of the root's copy.
mutant() {
  local name="$1" rule="$2" file="$3" expr="$4" d="$tmp/m-$RANDOM" p orig
  mkdir -p "$d/root"
  cp -R "$chart" "$d/chart"
  for p in "$CLOUDDIR_GO" "$HETZNER" "$OPENBAO"; do
    mkdir -p "$d/root/$(dirname "$p")"
    cp "$repo/$p" "$d/root/$p"
  done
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
}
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
mutant "the volume is always rendered"   C4 "$D" 's|^      {{- if .Values.sources.cloudAccount.enabled }}$|      {{- if true }}|'
# shellcheck disable=SC2016 # the dollar sign is the template's, not the shell's
mutant "any file name is accepted"       C5 "$S" '/regexMatch/s|(toString $file)|"x"|'
mutant "the pack maps no input to the reader" C6 "root/$HETZNER" 's|, machine-ops/cloud-credential||'
mutant "bp-openbao lets nobody write the reader" C6 "root/$OPENBAO" '/^  - machine-ops\/cloud-credential$/d'
echo "self-test passed: 12 cases"
