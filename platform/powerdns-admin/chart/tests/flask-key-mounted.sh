#!/usr/bin/env bash
# bp-powerdns-admin — the Flask key is a mounted value of the store (SEC-236).
#
# The chart generates no secret value of its own and renders one Secret
# document only, the reflector's stub of the PowerDNS API key, registered.
# Rendered as kit slot 11a renders it (release powerdns-admin, namespace
# powerdns-admin), with the chart's defaults:
#
#   K1  the one Secret document is the stub pdns-api-credentials: no data,
#       the reflects annotation of powerdns/powerdns-api-credentials, and the
#       register id pda-pdns-api-key; the register's entry of that id is class
#       T for exactly that namespace and name.
#   K2  container powerdns-admin reads the key from the file
#       /var/run/secrets/openova/flask-secret-key (SECRET_KEY_FILE), sets no
#       SECRET_KEY, and mounts there, read-only, the CSI volume of
#       SecretProviderClass powerdns-admin; the Pod runs as ServiceAccount
#       powerdns-admin, which the chart renders.
#   K3  SecretProviderClass powerdns-admin mounts the object
#       flask-secret-key, from
#       mounted/data/powerdns-admin/sa/powerdns-admin/flask-secret-key/e1, key
#       password, as role workload; it sets no secretObjects. Its one other
#       object is the sign-on client secret (SEC-345,
#       tests/sso-mounted-render.sh).
#   K4  the birth plan writes exactly that path, length 32, seeded from key
#       SECRET_KEY of Secret pda-flask-key (the Secret releases up to 0.1.19
#       wrote, kept), in this region only; Role powerdns-admin-secrets-birth-seed may get that
#       one Secret and nothing else.
#   K5  epoch 2 moves the mount, the birth plan and the Pod's annotation to
#       e2 together, so the Pod rolls onto the new value.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>` after `helm
# dependency build` (chart-tests-pr.yaml), under the yq of the release
# (v4.44.3); only plain selections and index access are used.
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
register="$repo/scripts/secret-guard-baselines/secret-object-register.yaml"
helm="${HELM_BIN:-helm}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
FAIL=0
fail() { echo "  FAIL  $1"; FAIL=1; }
pass() { echo "  ok    $1"; }
die() { echo "FAIL: $1" >&2; exit 1; }
# check <name> <want> <got>
check() { if [ "$3" = "$2" ]; then pass "$1"; else fail "$1: want '$2', got '$3'"; fi; }

ns=powerdns-admin
path=mounted/data/powerdns-admin/sa/powerdns-admin/flask-secret-key/e1
"$helm" template powerdns-admin "$chart_dir" --namespace "$ns" > "$tmp/r.yaml" 2> "$tmp/r.err" \
  || die "render failed: $(cat "$tmp/r.err")"
"$helm" template powerdns-admin "$chart_dir" --namespace "$ns" \
  --set 'generatedSecrets.flask-secret-key.epoch=2' > "$tmp/e2.yaml" 2> "$tmp/e2.err" \
  || die "render with epoch 2 failed: $(cat "$tmp/e2.err")"

echo "[bp-powerdns-admin] K1: one Secret document, the registered stub"
got="$(yq e -N 'select(.kind == "Secret") | .metadata.namespace + "/" + .metadata.name' "$tmp/r.yaml" | tr '\n' ' ')"
check "K1 the Secret documents" "$ns/pdns-api-credentials " "$got"
got="$(yq e -N 'select(.kind == "Secret") | .data | length' "$tmp/r.yaml") $(yq e -N 'select(.kind == "Secret") | .stringData | length' "$tmp/r.yaml")"
check "K1 the stub holds no value (data, stringData)" "0 0" "$got"
got="$(yq e -N 'select(.kind == "Secret") | .metadata.annotations["reflector.v1.k8s.emberstack.com/reflects"] + " " + .metadata.annotations["secrets.openova.io/register-id"]' "$tmp/r.yaml")"
check "K1 the stub's source and register id" "powerdns/powerdns-api-credentials pda-pdns-api-key" "$got"
got="$(yq e -N '.entries[] | select(.id == "pda-pdns-api-key") | .namespace + " " + .name + " " + .class' "$register")"
check "K1 the register entry" "$ns ^pdns-api-credentials\$ T" "$got"

echo "[bp-powerdns-admin] K2: the Pod reads the key from the mounted file"
dep='select(.kind == "Deployment" and .metadata.name == "powerdns-admin-bp-powerdns-admin")'
got="$(yq e -N "$dep | .spec.template.spec.containers[] | select(.name == \"powerdns-admin\") | .env[] | select(.name == \"SECRET_KEY\" or .name == \"SECRET_KEY_FILE\") | .name + \"=\" + (.value // \"valueFrom\")" "$tmp/r.yaml" | tr '\n' ' ')"
check "K2 the key's variables" "SECRET_KEY_FILE=/var/run/secrets/openova/flask-secret-key " "$got"
got="$(yq e -N "$dep | .spec.template.spec.containers[] | select(.name == \"powerdns-admin\") | .volumeMounts[] | select(.mountPath == \"/var/run/secrets/openova\") | .name + \" \" + (.readOnly | tostring)" "$tmp/r.yaml")"
check "K2 the mount" "openova-secrets true" "$got"
got="$(yq e -N "$dep | .spec.template.spec.volumes[] | select(.name == \"openova-secrets\") | .csi.driver + \" \" + .csi.volumeAttributes.secretProviderClass + \" \" + (.csi.readOnly | tostring)" "$tmp/r.yaml")"
check "K2 the volume" "secrets-store.csi.k8s.io powerdns-admin true" "$got"
got="$(yq e -N "$dep | .spec.template.spec.serviceAccountName" "$tmp/r.yaml")"
check "K2 the Pod's ServiceAccount" "powerdns-admin" "$got"
got="$(yq e -N 'select(.kind == "ServiceAccount" and .metadata.name == "powerdns-admin") | .metadata.namespace' "$tmp/r.yaml")"
check "K2 the ServiceAccount is rendered" "$ns" "$got"

echo "[bp-powerdns-admin] K3: the SecretProviderClass"
spc='select(.kind == "SecretProviderClass" and .metadata.name == "powerdns-admin")'
got="$(yq e -N "$spc | .metadata.namespace + \" \" + .spec.provider + \" \" + .spec.parameters.roleName + \" \" + .spec.parameters.audience" "$tmp/r.yaml") $(yq e -N "$spc | .spec.secretObjects | length" "$tmp/r.yaml")"
check "K3 namespace, provider, role, audience, no secretObjects" "$ns openbao workload openbao 0" "$got"
yq e -N "$spc | .spec.parameters.objects" "$tmp/r.yaml" > "$tmp/objects.yaml"
got="$(yq e -N '.[] | .objectName + " " + .secretPath + " " + .secretKey' "$tmp/objects.yaml" | tr '\n' ' ')"
check "K3 the objects" "flask-secret-key $path password client-secret mounted/data/powerdns-admin/shared/sso-oidc/e1 client_secret " "$got"

echo "[bp-powerdns-admin] K4: the birth plan and its seed"
got="$(yq e -N 'select(.kind == "ConfigMap" and .metadata.labels["app.kubernetes.io/name"] == "secrets-birth") | .metadata.namespace + "|" + .data.plan' "$tmp/r.yaml")"
check "K4 the plan" "$ns|${path#mounted/data/} 32 0 seed:pda-flask-key/SECRET_KEY self" "$got"
got="$(yq e -N 'select(.kind == "Role" and .metadata.name == "powerdns-admin-secrets-birth-seed") | .rules[] | (.apiGroups | join(",")) + " " + (.resources | join(",")) + " " + (.resourceNames | join(",")) + " " + (.verbs | join(","))' "$tmp/r.yaml" | tr '\n' ' ')"
check "K4 the seed Role" " secrets pda-flask-key get " "$got"

echo "[bp-powerdns-admin] K5: epoch 2 moves the mount, the plan and the Pod together"
p2=mounted/data/powerdns-admin/sa/powerdns-admin/flask-secret-key/e2
yq e -N "$spc | .spec.parameters.objects" "$tmp/e2.yaml" > "$tmp/objects2.yaml"
got="$(yq e -N '.[] | select(.objectName == "flask-secret-key") | .secretPath' "$tmp/objects2.yaml")"
check "K5 the mount" "$p2" "$got"
got="$(yq e -N 'select(.kind == "ConfigMap" and .metadata.labels["app.kubernetes.io/name"] == "secrets-birth") | .data.plan' "$tmp/e2.yaml")"
check "K5 the plan" "${p2#mounted/data/} 32 0 seed:pda-flask-key/SECRET_KEY self" "$got"
got="$(yq e -N "$dep | .spec.template.metadata.annotations[\"secrets.openova.io/flask-secret-key\"]" "$tmp/e2.yaml")"
check "K5 the Pod's annotation" "$p2" "$got"

if [ "$FAIL" -ne 0 ]; then
  echo "[bp-powerdns-admin] flask-key-mounted: FAIL"
  exit 1
fi
echo "[bp-powerdns-admin] flask-key-mounted: all checks pass"
