#!/usr/bin/env bash
# secrets-lib — several releases that use the library install into ONE
# namespace (the Organization namespace: bp-stalwart-tenant is there in every
# Organization, and the Organization's GitOps puts each Application release
# beside it, WordPress up to ten). Helm refuses to install an object that
# another release owns, so no two releases may render the same kind and name.
#
# Rendered into namespace acme, primary of one region:
#   N1  four releases: blog-a and blog-b of one chart (a fixture that uses the
#       library with per-release values, SEC-264), bp-stalwart-tenant (its
#       seed Job) and powerdns-admin (its birth Job with a seed): no kind and
#       name appears twice among all their objects;
#   N2  each release renders its own ServiceAccount <release>-secrets-birth,
#       and, with a seed, Role and RoleBinding <release>-secrets-birth-seed
#       that binds that ServiceAccount to that Role; every Job of the release
#       runs as that ServiceAccount, and no object names secrets-birth or
#       secrets-birth-seed alone.
#   N3  each birth or seed Job and its plan carry the release: in the name
#       (<release>-secrets-birth-<hash>, <release>-secrets-seed-<hash>, the
#       release cut at 38 characters) and in app.kubernetes.io/instance, so a
#       product finds its own Job among those of its neighbours; the Pod has
#       no instance label.
#
# Usage: tests/one-namespace.sh [library chart dir]. Tools: helm, yq (the
# release's v4.44.3: plain selections, one document at a time), awk. The
# charts are copied into a temporary directory, so nothing is written into
# the checkout; bp-stalwart-tenant's other dependency is downloaded there.
set -euo pipefail

LIB="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
ROOT="$(cd "$LIB/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }

# The fixture: one chart, two releases, its values per release.
FX="$TMP/fx"
mkdir -p "$FX/templates"
printf 'apiVersion: v2\nname: fx\nversion: 0.1.0\ndependencies:\n  - name: secrets-lib\n    version: 0.1.0\n    repository: "file://%s"\n' "$LIB" > "$FX/Chart.yaml"
printf '%s\n' '{{- include "openova.generatedSecrets" (dict "ctx" . "secrets" .Values.generatedSecrets "peers" (list)) }}' > "$FX/templates/all.yaml"
cat > "$FX/values.yaml" <<'EOF'
generatedSecrets:
  db-password: {delivery: mounted, epoch: 1, serviceAccount: wordpress, perRelease: true}
  seeded: {delivery: synced, registerId: r-s, epoch: 1, perRelease: true, seedFrom: {name: old, key: k}}
EOF
# copy <chart dir> <name>: the chart in TMP, its library dependency pointed at
# LIB; without the local build's charts/ and Chart.lock (both untracked), so
# the dependencies resolve from Chart.yaml.
copy() {
  cp -R "$1" "$TMP/$2"
  rm -rf "$TMP/$2/charts" "$TMP/$2/Chart.lock"
  sed -i "s|repository: \"file://[./]*secrets-lib/chart\"|repository: \"file://$LIB\"|; s|repository: \"file://[./]*platform/secrets-lib/chart\"|repository: \"file://$LIB\"|" "$TMP/$2/Chart.yaml"
  grep -qF "file://$LIB" "$TMP/$2/Chart.yaml" || { echo "FAIL: $1 does not depend on the library"; exit 1; }
}
copy "$ROOT/platform/stalwart-tenant/chart" st
copy "$ROOT/platform/powerdns-admin/chart" pda
# A download can fail for a moment (DNS): three tries.
for c in fx st pda; do
  ok=0
  for _ in 1 2 3; do helm dependency build "$TMP/$c" > "$TMP/dep-$c.log" 2>&1 && { ok=1; break; }; sleep 10; done
  [ "$ok" = 1 ] || { echo "FAIL: helm dependency build of $c: $(tail -3 "$TMP/dep-$c.log")"; exit 1; }
done
RELS="blog-a blog-b bp-stalwart-tenant powerdns-admin"
helm template blog-a "$FX" --namespace acme > "$TMP/blog-a.yaml"
helm template blog-b "$FX" --namespace acme > "$TMP/blog-b.yaml"
helm template bp-stalwart-tenant "$TMP/st" --namespace acme > "$TMP/bp-stalwart-tenant.yaml"
helm template powerdns-admin "$TMP/pda" --namespace acme > "$TMP/powerdns-admin.yaml"

# ids <file> <release>: "<kind> <namespace> <name> <release>" of each object
# (an object without a namespace is the release's, acme).
ids() {
  awk -v rel="$2" '
    function out() { if (k != "" && n != "") print k " " (s == "" ? "acme" : s) " " n " " rel; k = ""; n = ""; s = ""; m = 0 }
    /^---/ { out(); next }
    /^kind: / { k = $2 }
    /^metadata:/ { m = 1; next }
    /^[^ #]/ { m = 0 }
    m && /^  name: / { n = $2 }
    m && /^  namespace: / { s = $2 }
    END { out() }' "$1" | tr -d '"'
}
: > "$TMP/ids"
for rel in $RELS; do ids "$TMP/$rel.yaml" "$rel" >> "$TMP/ids"; done

# ── N1 ──────────────────────────────────────────────────────────────────
dups="$(awk '{ print $1 " " $2 " " $3 }' "$TMP/ids" | LC_ALL=C sort | uniq -d)"
total="$(wc -l < "$TMP/ids" | tr -d ' ')"
if [ -z "$dups" ] && [ "$total" -gt 20 ]; then
  pass "N1 four releases in acme (blog-a and blog-b of one chart, bp-stalwart-tenant, powerdns-admin): $total objects, no kind and name twice"
else
  owners() { awk -v k="$1" -v n="$3" '$1 == k && $3 == n { printf "%s ", $4 }' "$TMP/ids"; }
  list=""
  while read -r k s n; do [ -n "$k" ] && list="$list $k/$n (by $(owners "$k" "$s" "$n"))"; done <<< "$dups"
  fail "N1 $total objects; the same kind and name in two releases, which Helm refuses to install:$list"
fi

# ── N2 ──────────────────────────────────────────────────────────────────
n2=""
for rel in $RELS; do
  f="$TMP/$rel.yaml"
  sa="$(yq e -N 'select(.kind == "ServiceAccount" and .metadata.labels["app.kubernetes.io/name"] == "secrets-birth") | .metadata.name' "$f")"
  [ "$sa" = "$rel-secrets-birth" ] || n2="$n2 $rel-sa($sa)"
  jobs="$(yq e -N 'select(.kind == "Job" and .metadata.labels["app.kubernetes.io/name"] == "secrets-birth") | .spec.template.spec.serviceAccountName' "$f" | LC_ALL=C sort -u | tr '\n' ' ')"
  [ "$jobs" = "$rel-secrets-birth " ] || n2="$n2 $rel-jobs($jobs)"
  role="$(yq e -N 'select(.kind == "Role" and .metadata.labels["app.kubernetes.io/name"] == "secrets-birth") | .metadata.name' "$f")"
  bind="$(yq e -N 'select(.kind == "RoleBinding" and .metadata.labels["app.kubernetes.io/name"] == "secrets-birth") | .metadata.name + " " + .roleRef.name + " " + .subjects[0].kind + " " + .subjects[0].name + " " + (.subjects | length)' "$f")"
  [ "$role" = "$rel-secrets-birth-seed" ] && [ "$bind" = "$rel-secrets-birth-seed $rel-secrets-birth-seed ServiceAccount $rel-secrets-birth 1" ] \
    || n2="$n2 $rel-role($role|$bind)"
  grep -qE '^ *(name|serviceAccountName): "?secrets-birth(-seed)?"?$' "$f" && n2="$n2 $rel-fixed-name"
done
[ -z "$n2" ] && pass "N2 each release runs its birth or seed Job as its own ServiceAccount <release>-secrets-birth, bound by its own Role and RoleBinding <release>-secrets-birth-seed; no object is named secrets-birth or secrets-birth-seed alone" \
  || fail "N2:$n2"

# ── N3 ──────────────────────────────────────────────────────────────────
# Two release names of the longest length the library takes (44 characters:
# <release>-secrets-birth-seed is 63) and the same in the 38 characters the
# name of a Job keeps.
LONG="a-release-name-of-more-than-thirty-eight"
helm template "$LONG-one" "$FX" --namespace acme > "$TMP/$LONG-one.yaml"
helm template "$LONG-two" "$FX" --namespace acme > "$TMP/$LONG-two.yaml"
n3=""
: > "$TMP/runs"
for rel in $RELS "$LONG-one" "$LONG-two"; do
  f="$TMP/$rel.yaml"
  cut38="$(printf '%s' "${rel:0:38}" | sed 's/-$//')"
  for kind in Job ConfigMap; do
    own="$(yq e -N "select(.kind == \"$kind\" and .metadata.labels[\"secrets.openova.io/library\"] == \"secrets-lib\") | .metadata.name + \" \" + (.metadata.labels[\"app.kubernetes.io/instance\"] // \"none\")" "$f")"
    [ -n "$own" ] || n3="$n3 $rel-has-no-$kind"
    while read -r name inst; do
      [ -n "$name" ] || continue
      [ "$inst" = "$rel" ] || n3="$n3 $kind/$name(instance-$inst)"
      # The copy of the public CA keeps one name per release.
      [ "$kind/$name" != "ConfigMap/$rel-secrets-birth-openbao-ca" ] || continue
      echo "$kind/$name" >> "$TMP/runs"
      [[ "$name" =~ ^"$cut38"-secrets-(birth|seed)-[0-9a-f]{10}$ ]] && [ "${#name}" -le 63 ] || n3="$n3 $kind/$name(of-$rel)"
    done <<< "$own"
  done
  pods="$(yq e -N 'select(.kind == "Job" and .metadata.labels["secrets.openova.io/library"] == "secrets-lib") | .spec.template.metadata.labels["app.kubernetes.io/instance"] // "none"' "$f" | LC_ALL=C sort -u | tr '\n' ' ')"
  [ "$pods" = "none " ] || n3="$n3 $rel-pod-instance($pods)"
done
twice="$(LC_ALL=C sort "$TMP/runs" | uniq -d | tr '\n' ' ')"
[ -z "$twice" ] || n3="$n3 twice($twice)"
[ -z "$n3" ] && pass "N3 $(wc -l < "$TMP/runs" | tr -d ' ') birth and seed Jobs and plans are named <release>-secrets-(birth|seed)-<hash>, at most 63 characters, and carry app.kubernetes.io/instance <release>; two releases of the same first 38 characters stay apart" \
  || fail "N3 a product cannot tell its own birth Job:$n3"

[ "$FAIL" = 0 ] || { echo "FAIL: secrets-lib one namespace"; exit 1; }
echo "PASS: secrets-lib one namespace"
