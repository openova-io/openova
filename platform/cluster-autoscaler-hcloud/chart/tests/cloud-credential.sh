#!/usr/bin/env bash
# bp-cluster-autoscaler-hcloud — the cloud API token is a value of the
# namespace's store, rendered through platform/secrets-lib (SEC-247).
#
#   C1  Helm renders no Secret cloud-credential and no Secret hcloud-token
#       (the one chart 1.3.0 rendered), even with
#       clusterAutoscalerHcloud.hcloudToken set as kit slot 50 still sets it,
#       and no Password, PushSecret or seed Job: nothing here writes the token.
#   C2  ExternalSecret cloud-credential (register id cloud-credential, its
#       writer named) writes Secret cloud-credential of type Opaque, key token,
#       from openova/apps/cluster-autoscaler/cloud-credential/e1 key password,
#       the path the ownership step of the hand-over writes; Owner of its
#       target, through SecretStore openbao and ServiceAccount eso-reader.
#   C3  every key of Secret cloud-credential that the autoscaler pod takes is a
#       key C2 writes, and HCLOUD_TOKEN is one of them.
#   C4  the chart refuses an HCLOUD_TOKEN reference to another Secret or key
#       (the name chart 1.3.0 took, hcloud-token): its pod would wait on a
#       Secret nothing writes.
#   C5  C3 can fail: with the template's key token renamed, it names the
#       reader of token.
#
# Usage: tests/cloud-credential.sh [chart_dir]. CI runs it under the yq of the
# release (v4.44.3); only plain selections are used.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  ok    $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

ROOT="$(git -C "$CHART_DIR" rev-parse --show-toplevel)"

cd "$CHART_DIR"
if [ ! -f charts/secrets-lib-0.1.0.tgz ] || [ ! -f charts/cluster-autoscaler-9.46.6.tgz ]; then
  "$ROOT/scripts/helm-dep.sh" build . >/dev/null
fi
helm template cluster-autoscaler . --namespace cluster-autoscaler \
  --set clusterAutoscalerHcloud.hcloudToken=token-of-slot-50 > "$TMP/r.yaml"
q() { yq ea -N "$1" "$2"; }

echo "[bp-cluster-autoscaler-hcloud] C1: no Secret of Helm for the token, no generator"
n="$(q 'select(.kind == "Secret" and (.metadata.name == "cloud-credential" or .metadata.name == "hcloud-token")) | .metadata.name' "$TMP/r.yaml")"
g="$(q 'select(.kind == "Password" or .kind == "PushSecret" or (.kind == "Job" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$")))) | .kind + "/" + .metadata.name' "$TMP/r.yaml")"
v="$(grep -c 'token-of-slot-50' "$TMP/r.yaml" || true)"
[ -z "$n" ] && [ -z "$g" ] && [ "$v" = 0 ] && pass "C1 no Secret cloud-credential or hcloud-token, no generator, hcloudToken rendered nowhere" || fail "C1 rendered: '$n' '$g', hcloudToken in $v lines"

echo "[bp-cluster-autoscaler-hcloud] C2: the ExternalSecret"
es='select(.kind == "ExternalSecret" and .metadata.name == "cloud-credential")'
got="$(q "$es | .metadata.annotations[\"secrets.openova.io/register-id\"] + \" \" + .spec.target.name + \" \" + .spec.target.creationPolicy + \" \" + (.spec.target.template.type // \"-\") + \" \" + .spec.secretStoreRef.kind + \"/\" + .spec.secretStoreRef.name" "$TMP/r.yaml")"
[ "$got" = "cloud-credential cloud-credential Owner Opaque SecretStore/openbao" ] && pass "C2 register id, target Secret Owner, type Opaque, store openbao" || fail "C2 '$got'"
w="$(q "$es | .metadata.annotations[\"secrets.openova.io/writer\"]" "$TMP/r.yaml")"
case "$w" in
  *"ownership step of the hand-over"*) pass "C2 writer: $w" ;;
  *) fail "C2 writer annotation: '$w'" ;;
esac
refs="$(q "$es | .spec.data[] | .secretKey + \"=\" + .remoteRef.key + \"#\" + .remoteRef.property" "$TMP/r.yaml" | tr '\n' ' ')"
[ "$refs" = "password=openova/apps/cluster-autoscaler/cloud-credential/e1#password " ] \
  && pass "C2 it reads the one path the ownership step writes" || fail "C2 reads: $refs"
tdata="$(q "$es | .spec.target.template.data | to_entries | .[] | .key + \"=\" + .value" "$TMP/r.yaml" | tr '\n' ' ')"
[ "$tdata" = 'token={{ .password }} ' ] && pass "C2 key token from the value" || fail "C2 template data: $tdata"
# yq e: one document at a time (ea would pair the names of all documents).
st="$(yq e -N 'select(.kind == "SecretStore" or (.kind == "ServiceAccount" and .metadata.name == "eso-reader")) | .kind + "/" + .metadata.name' "$TMP/r.yaml" | LC_ALL=C sort | tr '\n' ' ')"
[ "$st" = "SecretStore/openbao ServiceAccount/eso-reader " ] && pass "C2 the namespace's store and its reader" || fail "C2 store objects: $st"

# readers_ok <render>: every key of Secret cloud-credential that a container
# of the render reads is a key the ExternalSecret's template writes; prints
# each reader as <kind>/<name>:<env>:<key>, and one MISSING line per key that
# is not written.
readers_ok() {
  yq e -N 'select(.kind == "Deployment") | .kind + "/" + .metadata.name + ":" + (.spec.template.spec.containers[].env[] | select(.valueFrom.secretKeyRef.name == "cloud-credential") | .name + ":" + .valueFrom.secretKeyRef.key)' "$1" | LC_ALL=C sort -u > "$TMP/readers"
  q "$es | .spec.target.template.data | keys | .[]" "$1" > "$TMP/written"
  while IFS= read -r r; do
    echo "$r"
    grep -qxF -- "${r##*:}" "$TMP/written" || echo "MISSING ${r##*:} read by ${r%%:*}"
  done < "$TMP/readers"
}

echo "[bp-cluster-autoscaler-hcloud] C3: what the reader takes is written"
readers_ok "$TMP/r.yaml" > "$TMP/c3"
if ! grep -q '^MISSING' "$TMP/c3" && grep -qx 'Deployment/cluster-autoscaler-hetzner-cluster-autoscaler:HCLOUD_TOKEN:token' "$TMP/c3"; then
  pass "C3 readers $(tr '\n' ' ' < "$TMP/c3")take only written keys"
else
  fail "C3 readers and keys: $(tr '\n' ' ' < "$TMP/c3")"
fi

echo "[bp-cluster-autoscaler-hcloud] C4: another Secret for the token is refused"
for ref in "name=hcloud-token" "key=hcloud-token"; do
  if helm template cluster-autoscaler . --namespace cluster-autoscaler \
      --set "cluster-autoscaler.extraEnvSecrets.HCLOUD_TOKEN.${ref}" > /dev/null 2> "$TMP/c4.err"; then
    fail "C4 HCLOUD_TOKEN ${ref} rendered"
  elif grep -q 'writes the token as Secret cloud-credential, key token' "$TMP/c4.err"; then
    pass "C4 HCLOUD_TOKEN ${ref} refused"
  else
    fail "C4 HCLOUD_TOKEN ${ref} failed otherwise: $(tr '\n' ' ' < "$TMP/c4.err")"
  fi
done

echo "[bp-cluster-autoscaler-hcloud] C5: C3 can fail"
cat > "$TMP/renamed.yaml" <<'VALUES'
generatedSecrets:
  cloud-credential:
    template:
      data:
        token: null
        api-token: "{{ .password }}"
VALUES
helm template cluster-autoscaler . --namespace cluster-autoscaler -f "$TMP/renamed.yaml" > "$TMP/renamed.r.yaml"
readers_ok "$TMP/renamed.r.yaml" > "$TMP/c5"
grep -qx 'MISSING token read by Deployment/cluster-autoscaler-hetzner-cluster-autoscaler' "$TMP/c5" \
  && pass "C5 a template without key token names its reader" || fail "C5 not caught: $(tr '\n' ' ' < "$TMP/c5")"

[ "$FAIL" = 0 ] || { echo "FAIL: bp-cluster-autoscaler-hcloud cloud credential"; exit 1; }
echo "PASS: bp-cluster-autoscaler-hcloud cloud credential"
