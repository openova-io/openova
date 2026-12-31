#!/usr/bin/env bash
# bp-stalwart-tenant — the administrator password is a value of the secret
# store, rendered through platform/secrets-lib (SEC-242).
#
#   R1  Helm renders no Secret stalwart-admin, no Password or PushSecret (the
#       one writer of the value is the seed Job), and neither SecretStore
#       openbao nor ServiceAccount eso-reader: the Organization namespace
#       holds those already (the Organization controller's eso-stores.yaml).
#   R2  the seed Job's plan is exactly the one value, seeded from key
#       ADMIN_PASSWORD of Secret stalwart-admin, for this region only, and
#       Role stalwart-tenant-secrets-birth-seed (the release's) lets it get that one Secret and no other.
#   R3  ExternalSecret stalwart-admin (register id stalwart-admin, store
#       SecretStore openbao) reads the path the seed Job writes and writes
#       Secret stalwart-admin of type Opaque (the type of the Secret it takes
#       over) with key ADMIN_PASSWORD and the labels of the Secret before.
#   R4  every key of Secret stalwart-admin that a workload of this chart reads
#       is a key R3 writes; the readers are exactly the StatefulSet and the
#       mailbox-provision Job, and no envFrom or volume names the Secret.
#   R5  R4 can fail: with the template's key ADMIN_PASSWORD renamed, it names
#       both readers.
#   R6  the register id names an entry of the exception register for the
#       Organization namespaces whose name pattern matches stalwart-admin.
#
# Usage: tests/secrets-render.sh [chart_dir]. CI runs it under the yq of the
# release (v4.44.3); only plain selections, `yq e` one document at a time. A
# workload is named after the selection of what it reads, never before: a later
# yq (v4.53) prints a text joined with an empty selection, v4.44.3 nothing.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REGISTER="$CHART_DIR/../../../scripts/secret-guard-baselines/secret-object-register.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  ok    $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

cd "$CHART_DIR"
if [ ! -f charts/secrets-lib-0.1.0.tgz ] || [ ! -f charts/common-0.1.3.tgz ]; then
  helm dependency build >/dev/null
fi
helm template stalwart-tenant . --namespace acme > "$TMP/r.yaml"
q() { yq e -N "$1" "$2"; }
FULL=stalwart-tenant-bp-stalwart-tenant

echo "[bp-stalwart-tenant] R1: no Secret of Helm, no generator, no store of its own"
got="$(q 'select(.kind == "Secret" and .metadata.name == "stalwart-admin") | .kind' "$TMP/r.yaml")"
got="$got$(q 'select(.kind == "Password" or .kind == "PushSecret" or .kind == "SecretStore" or .kind == "ClusterSecretStore") | .kind + "/" + .metadata.name' "$TMP/r.yaml")"
got="$got$(q 'select(.kind == "ServiceAccount" and .metadata.name == "eso-reader") | .kind' "$TMP/r.yaml")"
[ -z "$got" ] && pass "R1 no Secret stalwart-admin, Password, PushSecret, store or eso-reader" || fail "R1 rendered: $got"

echo "[bp-stalwart-tenant] R2: the seed plan and its Role"
seed="$(q 'select(.kind == "Job" and (.metadata.name | test("-secrets-seed-[0-9a-f]{10}$"))) | .metadata.name' "$TMP/r.yaml")"
plan=""
[ -n "$seed" ] && plan="$(q "select(.kind == \"ConfigMap\" and .metadata.name == \"$seed\") | .data.plan" "$TMP/r.yaml")"
want="openova/apps/acme/stalwart-admin/e1 32 0 seed:stalwart-admin/ADMIN_PASSWORD self"
[ -n "$seed" ] && [ "$plan" = "$want" ] && pass "R2 Job $seed seeds the value from key ADMIN_PASSWORD, here only" || fail "R2 Job '$seed', plan: $(printf '%s' "$plan" | tr '\n' ';')"
role="$(q 'select(.kind == "Role" and .metadata.name == "stalwart-tenant-secrets-birth-seed") | .rules[] | (.verbs | join(",")) + " " + (.resources | join(",")) + " " + (.resourceNames | join(","))' "$TMP/r.yaml")"
[ "$role" = "get secrets stalwart-admin" ] && pass "R2 Role stalwart-tenant-secrets-birth-seed: get on Secret stalwart-admin only" || fail "R2 Role rules: '$role'"

echo "[bp-stalwart-tenant] R3: the ExternalSecret"
es='select(.kind == "ExternalSecret" and .metadata.name == "stalwart-admin")'
got="$(q "$es | .metadata.annotations[\"secrets.openova.io/register-id\"] + \" \" + .spec.target.name + \" \" + .spec.target.template.type + \" \" + .spec.secretStoreRef.kind + \"/\" + .spec.secretStoreRef.name" "$TMP/r.yaml")"
[ "$got" = "stalwart-admin stalwart-admin Opaque SecretStore/openbao" ] && pass "R3 register id, target Secret, type Opaque, store openbao" || fail "R3 '$got'"
refs="$(q "$es | .spec.data[] | .secretKey + \"=\" + .remoteRef.key + \"#\" + .remoteRef.property" "$TMP/r.yaml" | tr '\n' ' ')"
[ "$refs" = "password=openova/apps/acme/stalwart-admin/e1#password " ] && pass "R3 it reads the path the seed Job writes" || fail "R3 reads: $refs"
tdata="$(q "$es | .spec.target.template.data | to_entries | .[] | .key + \"=\" + .value" "$TMP/r.yaml" | tr '\n' ' ')"
[ "$tdata" = 'ADMIN_PASSWORD={{ .password }} ' ] && pass "R3 key ADMIN_PASSWORD from the value" || fail "R3 template data: $tdata"
labels="$(q "$es | .spec.target.template.metadata.labels | to_entries | .[] | .key + \"=\" + .value" "$TMP/r.yaml" | tr '\n' ' ')"
[ "$labels" = "catalyst.openova.io/blueprint=bp-stalwart-tenant catalyst.openova.io/component=stalwart-admin " ] && pass "R3 the labels of the Secret before" || fail "R3 labels: $labels"

# readers_ok <render>: every key of Secret stalwart-admin that a container or
# init container of the render reads is a key the ExternalSecret's template
# writes; prints each reader as <kind>/<name>:<key>, and one MISSING line per
# key that is not written.
readers_ok() {
  : > "$TMP/readers"
  for part in containers initContainers; do
    q "select(.kind == \"Deployment\" or .kind == \"Job\" or .kind == \"DaemonSet\" or .kind == \"StatefulSet\") | . as \$w | .spec.template.spec.$part[].env[] | select(.valueFrom.secretKeyRef.name == \"stalwart-admin\") | \$w.kind + \"/\" + \$w.metadata.name + \":\" + .valueFrom.secretKeyRef.key" "$1" >> "$TMP/readers"
  done
  sort -u -o "$TMP/readers" "$TMP/readers"
  q "$es | .spec.target.template.data | keys | .[]" "$1" > "$TMP/written"
  while IFS= read -r r; do
    echo "$r"
    grep -qxF -- "${r##*:}" "$TMP/written" || echo "MISSING ${r##*:} read by ${r%%:*}"
  done < "$TMP/readers"
}

echo "[bp-stalwart-tenant] R4: what the readers take is written"
readers_ok "$TMP/r.yaml" > "$TMP/r4"
want="Job/$FULL-setup:ADMIN_PASSWORD StatefulSet/$FULL:ADMIN_PASSWORD "
[ "$(tr '\n' ' ' < "$TMP/r4")" = "$want" ] && pass "R4 readers $want take only written keys" || fail "R4 readers and keys: $(tr '\n' ' ' < "$TMP/r4")"
wl='select(.kind == "Deployment" or .kind == "Job" or .kind == "DaemonSet" or .kind == "StatefulSet") | . as $w'
other="$(q "$wl | .spec.template.spec.volumes[] | select(.secret.secretName == \"stalwart-admin\") | \$w.kind + \"/\" + \$w.metadata.name + \" volume \" + .name" "$TMP/r.yaml")"
for part in containers initContainers; do
  other="$other$(q "$wl | .spec.template.spec.$part[].envFrom[] | select(.secretRef.name == \"stalwart-admin\") | \$w.kind + \"/\" + \$w.metadata.name + \" envFrom \" + .secretRef.name" "$TMP/r.yaml")"
done
[ -z "$other" ] && pass "R4 no volume or envFrom names Secret stalwart-admin" || fail "R4 other readers: $other"

echo "[bp-stalwart-tenant] R5: R4 can fail"
cat > "$TMP/renamed.yaml" <<'VALUES'
generatedSecrets:
  stalwart-admin:
    template:
      data:
        ADMIN_PASSWORD: null
        ADMIN_SECRET: "{{ .password }}"
VALUES
helm template stalwart-tenant . --namespace acme -f "$TMP/renamed.yaml" > "$TMP/renamed.r.yaml"
readers_ok "$TMP/renamed.r.yaml" > "$TMP/r5"
grep -qx "MISSING ADMIN_PASSWORD read by StatefulSet/$FULL" "$TMP/r5" && grep -qx "MISSING ADMIN_PASSWORD read by Job/$FULL-setup" "$TMP/r5" \
  && pass "R5 a template without key ADMIN_PASSWORD names both readers" || fail "R5 not caught: $(tr '\n' ' ' < "$TMP/r5")"

echo "[bp-stalwart-tenant] R6: the register id names an entry for the Organization namespaces"
reg="$(q "$es | .metadata.annotations[\"secrets.openova.io/register-id\"]" "$TMP/r.yaml")"
entry=""
[ -f "$REGISTER" ] && [ -n "$reg" ] && entry="$(q ".entries[] | select(.id == \"$reg\") | .namespace + \" \" + .name + \" \" + .class" "$REGISTER")"
pattern="$(printf '%s' "$entry" | cut -d' ' -f2)"
if [ "$(printf '%s' "$entry" | cut -d' ' -f1)" = "<organization>" ] && [ -n "$pattern" ] && printf '%s\n' stalwart-admin | grep -qE -- "$pattern"; then
  pass "R6 entry $reg: $entry"
else
  fail "R6 register '$REGISTER', id '$reg': '$entry'"
fi

[ "$FAIL" = 0 ] || { echo "FAIL: bp-stalwart-tenant secrets render"; exit 1; }
echo "PASS: bp-stalwart-tenant secrets render"
