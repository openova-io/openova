#!/usr/bin/env bash
# bp-powerdns — the REST API key and the webserver password are two values of
# the secret store, rendered through platform/secrets-lib (SEC-235).
#
#   S1  Helm renders no Secret powerdns-api-credentials, and no Password or
#       PushSecret: the one writer of the two values is the seed Job.
#   S2  the seed Job's plan is exactly the two values, each seeded from its
#       key of Secret powerdns-api-credentials, for this region only, and
#       Role powerdns-secrets-birth-seed lets it get that one Secret and no other.
#   S3  ExternalSecret powerdns-api-credentials (register id
#       powerdns-api-credentials) writes Secret powerdns-api-credentials with
#       key api-key from the first path and webserver-password from the
#       second, and sets no type (Opaque, the type of the Secret it takes
#       over).
#   S4  every key of Secret powerdns-api-credentials that a reader of this
#       chart takes (the upstream pod, the zone-bootstrap Job) is a key S3
#       writes, and there is a reader of each.
#   S5  the Secret keeps the reflector annotations of the release before:
#       copies in external-dns and catalyst, a pull allowed into
#       powerdns-admin (their readers move to the store in SEC-225).
#   S6  S4 can fail: with the template's key api-key renamed, it names the
#       reader of api-key.
#
# Usage: tests/secrets-render.sh [chart_dir]. CI runs it under the yq of the
# release (v4.44.3); only plain selections are used.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  ok    $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

cd "$CHART_DIR"
if [ ! -f charts/secrets-lib-0.1.0.tgz ] || [ ! -f charts/powerdns-0.10.0+openova.1.tgz ]; then
  helm dependency build >/dev/null
fi
printf 'zones:\n  - name: t01.omani.works\n    role: primary\n' > "$TMP/zones.yaml"
helm template powerdns . --namespace powerdns -f "$TMP/zones.yaml" > "$TMP/r.yaml"
q() { yq ea -N "$1" "$2"; }

echo "[bp-powerdns] S1: no Secret of Helm, no generator"
n="$(q 'select(.kind == "Secret" and .metadata.name == "powerdns-api-credentials") | .metadata.name' "$TMP/r.yaml")"
g="$(q 'select(.kind == "Password" or .kind == "PushSecret") | .kind + "/" + .metadata.name' "$TMP/r.yaml")"
[ -z "$n" ] && [ -z "$g" ] && pass "S1 no Secret powerdns-api-credentials, no Password, no PushSecret" || fail "S1 rendered: '$n' '$g'"

echo "[bp-powerdns] S2: the seed plan and its Role"
seed="$(q 'select(.kind == "Job" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$"))) | .metadata.name' "$TMP/r.yaml")"
plan="$(q "select(.kind == \"ConfigMap\" and .metadata.name == \"$seed\") | .data.plan" "$TMP/r.yaml")"
want="openova/apps/powerdns/powerdns-api-credentials/e1 32 0 seed:powerdns-api-credentials/api-key self
openova/apps/powerdns/webserver-password/e1 32 0 seed:powerdns-api-credentials/webserver-password self"
[ -n "$seed" ] && [ "$plan" = "$want" ] && pass "S2 Job $seed seeds the two values from their keys, here only" || fail "S2 Job '$seed', plan: $(printf '%s' "$plan" | tr '\n' ';')"
role="$(q 'select(.kind == "Role" and .metadata.name == "powerdns-secrets-birth-seed") | .rules[] | (.verbs | join(",")) + " " + (.resources | join(",")) + " " + (.resourceNames | join(","))' "$TMP/r.yaml")"
[ "$role" = "get secrets powerdns-api-credentials" ] && pass "S2 Role powerdns-secrets-birth-seed: get on Secret powerdns-api-credentials only" || fail "S2 Role rules: '$role'"

echo "[bp-powerdns] S3: the ExternalSecret"
es='select(.kind == "ExternalSecret" and .metadata.name == "powerdns-api-credentials")'
got="$(q "$es | .metadata.annotations[\"secrets.openova.io/register-id\"] + \" \" + .spec.target.name + \" \" + (.spec.target.template.type // \"-\") + \" \" + .spec.secretStoreRef.name" "$TMP/r.yaml")"
[ "$got" = "powerdns-api-credentials powerdns-api-credentials - openbao" ] && pass "S3 register id, target Secret, no type, store openbao" || fail "S3 '$got'"
refs="$(q "$es | .spec.data[] | .secretKey + \"=\" + .remoteRef.key + \"#\" + .remoteRef.property" "$TMP/r.yaml" | tr '\n' ' ')"
[ "$refs" = "password=openova/apps/powerdns/powerdns-api-credentials/e1#password webserver-password=openova/apps/powerdns/webserver-password/e1#password " ] \
  && pass "S3 it reads the two paths the seed Job writes" || fail "S3 reads: $refs"
tdata="$(q "$es | .spec.target.template.data | to_entries | .[] | .key + \"=\" + .value" "$TMP/r.yaml" | tr '\n' ' ')"
[ "$tdata" = 'api-key={{ .password }} webserver-password={{ index . "webserver-password" }} ' ] \
  && pass "S3 key api-key from the first value, webserver-password from the second" || fail "S3 template data: $tdata"

# readers_ok <render>: every key of Secret powerdns-api-credentials that a
# container of the render reads is a key the ExternalSecret's template writes;
# prints each reader as <kind>/<name>:<key>, and one MISSING line per key that
# is not written.
readers_ok() {
  # yq e: one document at a time (ea would pair the names of all documents).
  yq e -N 'select(.kind == "Deployment" or .kind == "Job" or .kind == "DaemonSet" or .kind == "StatefulSet") | .kind + "/" + .metadata.name + ":" + (.spec.template.spec.containers[].env[] | select(.valueFrom.secretKeyRef.name == "powerdns-api-credentials") | .valueFrom.secretKeyRef.key)' "$1" | sort -u > "$TMP/readers"
  q "$es | .spec.target.template.data | keys | .[]" "$1" > "$TMP/written"
  while IFS= read -r r; do
    echo "$r"
    grep -qxF -- "${r##*:}" "$TMP/written" || echo "MISSING ${r##*:} read by ${r%%:*}"
  done < "$TMP/readers"
}

echo "[bp-powerdns] S4: what the readers take is written"
readers_ok "$TMP/r.yaml" > "$TMP/s4"
keys="$(grep -v '^MISSING' "$TMP/s4" | sed 's/.*://' | sort -u | tr '\n' ' ')"
if ! grep -q '^MISSING' "$TMP/s4" && [ "$keys" = "api-key webserver-password " ] && grep -q '^Job/powerdns-zone-bootstrap:api-key$' "$TMP/s4"; then
  pass "S4 readers $(tr '\n' ' ' < "$TMP/s4")take only written keys"
else
  fail "S4 readers and keys: $(tr '\n' ' ' < "$TMP/s4")"
fi

echo "[bp-powerdns] S5: the reflector annotations stay"
ann="$(q "$es | .spec.target.template.metadata.annotations | to_entries | .[] | .key + \"=\" + .value" "$TMP/r.yaml" | tr '\n' ' ')"
want="reflector.v1.k8s.emberstack.com/reflection-allowed=true reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces=external-dns,catalyst,powerdns-admin reflector.v1.k8s.emberstack.com/reflection-auto-enabled=true reflector.v1.k8s.emberstack.com/reflection-auto-namespaces=external-dns,catalyst "
[ "$ann" = "$want" ] && pass "S5 the reflector annotations of 1.2.35" || fail "S5 annotations: $ann"

echo "[bp-powerdns] S6: S4 can fail"
cat > "$TMP/renamed.yaml" <<'VALUES'
generatedSecrets:
  powerdns-api-credentials:
    template:
      data:
        api-key: null
        api-token: "{{ .password }}"
VALUES
helm template powerdns . --namespace powerdns -f "$TMP/zones.yaml" -f "$TMP/renamed.yaml" > "$TMP/renamed.r.yaml"
readers_ok "$TMP/renamed.r.yaml" > "$TMP/s6"
grep -qx 'MISSING api-key read by Job/powerdns-zone-bootstrap' "$TMP/s6" && grep -qx 'MISSING api-key read by Deployment/powerdns' "$TMP/s6" \
  && pass "S6 a template without key api-key names its readers" || fail "S6 not caught: $(tr '\n' ' ' < "$TMP/s6")"

[ "$FAIL" = 0 ] || { echo "FAIL: bp-powerdns secrets render"; exit 1; }
echo "PASS: bp-powerdns secrets render"
