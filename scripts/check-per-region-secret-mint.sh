#!/usr/bin/env bash
#
# check-per-region-secret-mint.sh — A16 guard for #5480.
#
# THE DEFECT THIS CATCHES
#
# A chart template that mints a random secret and guards the mint with a
# LOCAL lookup:
#
#   {{- $existing := lookup "v1" "Secret" .Release.Namespace $name -}}
#   {{- if $existing … }} reuse {{- else }} {{ randAlphaNum 64 }} {{- end }}
#
# is region-blind. On a 2-region Sovereign each region renders independently,
# each `lookup` sees only its OWN cluster, both find nothing, and each mints
# DIFFERENT bytes. With one VIP round-robining the two backends, a session
# minted on region-a is rejected by region-b — the A16 class documented in
# docs/PRINCIPLES.md and proven live on hw291 (#5480: openbao two leaders,
# guacamole 200-then-403 inside a single page load, newapi securecookie
# "the value is not valid").
#
# TWO THINGS THAT LOOK LIKE FIXES AND ARE NOT (verified 2026-08-01, #5480):
#
#   1. `existingSecret` — an OPT-IN escape hatch. Templates render the mint
#      only when it is EMPTY, which is the shipped default. Its presence means
#      an operator MAY supply their own secret, not that generation is
#      region-safe.
#   2. `reflector` annotations — emberstack reflector mirrors a Secret between
#      NAMESPACES inside one cluster. `reflection-allowed-namespaces` cannot
#      cross a region boundary, so it can never reconcile two independently
#      minted values in two clusters.
#
# Neither is accepted as a mitigation by this guard. A template is only
# cleared by ALLOWLIST_SEEDED below, which requires a genuine single-authority
# cross-region seed, or by ALLOWLIST_PER_REGION, which requires that no reader
# of the minted value is ever in another region, and then only while the
# file still carries the entry's guard text verbatim.
#
# EXIT CODES
#   0  no unmitigated template found (or --self-test passed)
#   1  at least one unmitigated template found
#   2  the detector failed its own self-test (fails CLOSED — a guard that
#      cannot prove it detects is worth nothing; see #5544)

set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# Templates cleared because they seed from ONE cross-region authority rather
# than minting locally. Each entry must name why, so an unreviewed addition is
# obvious in diff.
ALLOWLIST_SEEDED=(
  # keycloak realm configmaps resolve their client secrets from the
  # sovereign-realm seed rather than randAlphaNum-per-region.
  "platform/keycloak/chart/templates/configmap-sovereign-realm.yaml"
  "platform/keycloak/chart/templates/configmap-tenant-realm.yaml"
)

# Templates whose minted value is never read across a region boundary, so
# two regions holding two values is correct. Entry: "<path>|<guard>". The
# file is cleared only while it contains <guard> verbatim (the condition that
# keeps the mint region-local); an empty guard means the file has no such
# condition and the reason below is the whole case. Each entry names the
# Secret and every reader of it.
ALLOWLIST_PER_REGION=(
  # Secret keycloak-admin: read only by the same release's StatefulSet
  # (KC_BOOTSTRAP_ADMIN_PASSWORD) and its config-cli Job. Rendered only for an
  # Organization's own Keycloak, which runs in the Organization's home region
  # alone (core/controllers/organization/internal/gitops/org_tenant.go); the
  # Sovereign Keycloak (sovereignMode) does not render it.
  "platform/keycloak/chart/templates/admin-credentials.yaml|if not (include \"bp-keycloak.sovereignMode\" .)"
  # Secret keycloak-postgresql: read only by the same release's bundled
  # postgresql (existingSecret) and by that release's Keycloak. That database
  # is standalone in each region and nothing replicates it, so each region's
  # database has, and needs, its own password.
  "platform/keycloak/chart/templates/postgresql-credentials.yaml|"
  # Secret wordpress-oidc-client-secret: read by the oidc-config hook, which
  # writes it into the WordPress options that replicate to every region. It is
  # minted only WITHOUT a multi-region topology (one region: per-region and
  # shared are the same value); a multi-region release takes the client
  # secret from bp-sso-bridge through the identity contract instead. Without
  # the contract the template only re-renders the value a release installed
  # before #5480 holds, and fails the render when there is none.
  "platform/wordpress-tenant/chart/templates/sso-secret.yaml|(not (include \"bp-wordpress-tenant.multiRegion\" .))"
)

MINT_RE='randAlphaNum|randAlpha[^N]|randNumeric|derivePassword|uuidv4'
LOOKUP_RE='lookup "v1" "Secret" \.Release\.Namespace'

is_allowlisted() {
  local rel="$1" file="$2" a path guard
  for a in "${ALLOWLIST_SEEDED[@]}"; do
    [ "$rel" = "$a" ] && return 0
  done
  for a in "${ALLOWLIST_PER_REGION[@]}"; do
    path="${a%%|*}"; guard="${a#*|}"
    [ "$rel" = "$path" ] || continue
    [ -z "$guard" ] && return 0
    grep -qF -- "$guard" "$file" && return 0
  done
  return 1
}

# scan_dir <root> -> prints offending relative paths
scan() {
  local root="$1"
  local f rel
  while IFS= read -r f; do
    case "$f" in */Chart.yaml|*/values.yaml) continue ;; esac
    grep -qE "$MINT_RE"   "$f" 2>/dev/null || continue
    grep -qE "$LOOKUP_RE" "$f" 2>/dev/null || continue
    rel="${f#"$root"/}"
    is_allowlisted "$rel" "$f" && continue
    echo "$rel"
  done < <(find "$root/platform" "$root/products" -name '*.yaml' -type f 2>/dev/null | sort)
}

# ---------------------------------------------------------------- self-test
# A detector that has never been shown to fire is indistinguishable from one
# that cannot. Phase 0 builds six fixtures and pins all six verdicts,
# including the two false-mitigation shapes and a per-region entry whose
# guard text was removed (the entry must stop clearing the file).
self_test() {
  local tmp rc=0
  # The self-test's own per-region entries (dynamic scope: scan sees these,
  # not the repository's). Same guard on both; only one fixture carries it.
  local -a ALLOWLIST_PER_REGION=(
    "platform/guarded/chart/templates/s.yaml|(not (include \"x.multiRegion\" .))"
    "platform/unguarded/chart/templates/s.yaml|(not (include \"x.multiRegion\" .))"
  )
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' RETURN
  mkdir -p "$tmp/platform/bad/chart/templates" \
           "$tmp/platform/reflectoronly/chart/templates" \
           "$tmp/platform/existingonly/chart/templates" \
           "$tmp/platform/good/chart/templates" \
           "$tmp/platform/guarded/chart/templates" \
           "$tmp/platform/unguarded/chart/templates" \
           "$tmp/products"

  # (1) the defect: local lookup guarding a random mint
  cat > "$tmp/platform/bad/chart/templates/s.yaml" <<'YAML'
{{- $existing := lookup "v1" "Secret" .Release.Namespace "x" -}}
{{- $v := "" -}}
{{- if $existing }}{{- $v = "reuse" }}{{- else }}{{- $v = randAlphaNum 64 }}{{- end }}
YAML

  # (2) same defect, wearing a reflector annotation (NOT a cross-region fix)
  cat > "$tmp/platform/reflectoronly/chart/templates/s.yaml" <<'YAML'
{{- $existing := lookup "v1" "Secret" .Release.Namespace "x" -}}
{{- $v := ternary "reuse" (randAlphaNum 64) (not (empty $existing)) -}}
metadata:
  annotations:
    reflector.v1.k8s.emberstack.com/reflection-allowed: "true"
YAML

  # (3) same defect, wearing an existingSecret knob (an opt-out, NOT a fix)
  cat > "$tmp/platform/existingonly/chart/templates/s.yaml" <<'YAML'
{{- if not .Values.creds.existingSecret -}}
{{- $existing := lookup "v1" "Secret" .Release.Namespace "x" -}}
{{- $v := ternary "reuse" (randAlphaNum 64) (not (empty $existing)) -}}
{{- end -}}
YAML

  # (4) clean: no random mint at all
  cat > "$tmp/platform/good/chart/templates/s.yaml" <<'YAML'
{{- $existing := lookup "v1" "Secret" .Release.Namespace "x" -}}
data:
  k: {{ .Values.explicit | b64enc }}
YAML

  # (5) per-region entry, guard present: the mint cannot render in two regions
  cat > "$tmp/platform/guarded/chart/templates/s.yaml" <<'YAML'
{{- if and .Values.on (not (include "x.multiRegion" .)) }}
{{- $existing := lookup "v1" "Secret" .Release.Namespace "x" -}}
{{- $v := ternary "reuse" (randAlphaNum 64) (not (empty $existing)) -}}
{{- end }}
YAML

  # (6) per-region entry, guard removed: the entry no longer clears the file
  cat > "$tmp/platform/unguarded/chart/templates/s.yaml" <<'YAML'
{{- if .Values.on }}
{{- $existing := lookup "v1" "Secret" .Release.Namespace "x" -}}
{{- $v := ternary "reuse" (randAlphaNum 64) (not (empty $existing)) -}}
{{- end }}
YAML

  local out; out="$(scan "$tmp")"

  _want()  { grep -q "^$1$" <<<"$out" || { echo "  SELF-TEST FAIL: expected to FLAG $1"; rc=1; }; }
  _clean() { grep -q "^$1$" <<<"$out" && { echo "  SELF-TEST FAIL: wrongly flagged $1"; rc=1; }; return 0; }

  _want  "platform/bad/chart/templates/s.yaml"
  _want  "platform/reflectoronly/chart/templates/s.yaml"   # reflector ≠ mitigation
  _want  "platform/existingonly/chart/templates/s.yaml"    # existingSecret ≠ mitigation
  _clean "platform/good/chart/templates/s.yaml"
  _clean "platform/guarded/chart/templates/s.yaml"         # per-region entry, guard held
  _want  "platform/unguarded/chart/templates/s.yaml"       # per-region entry, guard gone

  if [ "$rc" -eq 0 ]; then
    echo "OK — detector self-test passed (flags the mint shape incl. reflector/existingSecret decoys, ignores non-minting templates, clears a per-region entry only while its guard holds)."
  fi
  return "$rc"
}

# ---------------------------------------------------------------------- main
if [ "${1:-}" = "--self-test" ]; then
  self_test; exit $?
fi

if ! self_test >/dev/null 2>&1; then
  echo "FAIL: detector self-test did not pass — refusing to report on the repo." >&2
  echo "      Run: $0 --self-test" >&2
  exit 2
fi

mapfile -t OFFENDERS < <(scan "$REPO_ROOT")

echo "check-per-region-secret-mint (#5480 / A16)"
echo "  allowlisted as cross-region seeded: ${#ALLOWLIST_SEEDED[@]}"
echo "  allowlisted as region-local:        ${#ALLOWLIST_PER_REGION[@]}"
echo "  unmitigated templates found:        ${#OFFENDERS[@]}"

if [ "${#OFFENDERS[@]}" -eq 0 ]; then
  echo "OK — no template mints a secret behind a region-blind local lookup."
  exit 0
fi

echo
echo "Each template below mints a random secret guarded only by a LOCAL"
echo "lookup, so a 2-region Sovereign gets two different values:"
for o in "${OFFENDERS[@]}"; do echo "  - $o"; done
echo
echo "Neither an 'existingSecret' knob nor a reflector annotation fixes this"
echo "(see the header of this script, and #5480). The value must be minted by"
echo "ONE authority and consumed by both regions."
exit 1
