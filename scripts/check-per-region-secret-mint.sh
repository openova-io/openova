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
# docs/PRINCIPLES.md and proven live on one Sovereign (#5480: openbao two leaders,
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
  # Secret stalwart-sovereign-admin: read only by the same release's Stalwart
  # (ADMIN_PASSWORD, templates/_helpers.tpl), one replica whose credential
  # lives in its own RocksDB. The release is installed in the primary region
  # only (bootstrap-kit 95-bp-stalwart-sovereign.yaml, region-role primary).
  "platform/stalwart-sovereign/chart/templates/admin-secret.yaml|"
  # Secret org-services-secrets: JWT_SECRET is read by the auth, billing,
  # catalog, domain, gateway, notification, organization and provisioning
  # Deployments of org-services and by catalyst-api through the reflector
  # mirror in catalyst-system; ADMIN_PASSWORD by auth. All are bp-catalyst-
  # platform, installed in the primary region only (bootstrap-kit
  # 13-bp-catalyst-platform.yaml, region-role primary); another region
  # reaches the gateway through its ClusterMesh global Service (gateway.yaml).
  "products/catalyst/chart/templates/org-services/org-services-secrets.yaml|"
  # Secret catalyst-gitea-token: no random value in the template (the word
  # randAlphaNum is in its comment); its two tokens, the control plane's and that of
  # Continuum's robot, are Gitea tokens its Job mints against this region's
  # Gitea, valid on that Git server alone, so each region's own value is
  # right. Their readers under this name run in the region
  # that minted it: catalyst-api and the controllers of bp-catalyst-platform
  # (the primary region only, slot 13 as above) and that region's Continuum.
  # A follower's Continuum needs the writer's value of its token and reads it from a copy
  # with a name of its own, continuum-writer-gitea-token, which the
  # Sovereign's API writes
  # (products/catalyst/bootstrap/api/internal/crossregion/inputs.go).
  # Another region's Gitea is reached with the admin credential the parent
  # copies.
  "products/catalyst/chart/templates/catalyst-gitea-token-secret.yaml|"
  # Secret <release>-db-secret of the vendored object store chart: the login
  # of a filer that keeps its metadata in MySQL, read only by the same
  # release's filer (templates/filer/filer-statefulset.yaml). Rendered only
  # for a filer on MySQL; the platform's filer keeps its metadata in its own
  # files (values.yaml: WEED_LEVELDB2_ENABLED) or in PostgreSQL, and MySQL is
  # not a store of the platform. A filer's database belongs to one region's
  # store, so a login of its own in each region would be right.
  "platform/seaweedfs/chart/charts/seaweedfs/templates/shared/secret-seaweedfs-db.yaml|(include \"seaweedfs.filer.mysqlEnabled\" .)"
)

# Templates whose minted value can differ between regions while a reader
# needs one value, owed a fix in their own chart (the fix is a chart
# release). Entry: "<path>|<guard>", held like a
# per-region entry only while the file holds <guard> verbatim (the condition
# that keeps the mint off the default path). Each names the reader in another
# region. They are listed in every report, never passed silently, and the
# list only shrinks.
KNOWN_SPLIT=(
  # Secret of hubble-ui-oauth2-proxy (client-secret, cookie-secret): rendered
  # only with ssoBridgeSync off (values.yaml: on by default). Off on two
  # regions, the proxy of each region reads its own cookie key behind the one
  # VIP, so a cookie of one region is refused by the other.
  "platform/cilium/chart/templates/hubble-ui-oauth2-proxy-secret.yaml|(not \$proxy.ssoBridgeSync.enabled)"
  # Secret stalwart-oidc-client-secret: rendered without the ExternalSecret of
  # the client secret. Each region's release mints its own value for its
  # Stalwart (StatefulSet and mailbox-provision Job), while the stalwart
  # client of the Organization's realm holds one value in the home region's
  # Keycloak. Whether a release renders in a second region is not established
  # here (templates/generated-secrets.yaml says each region seeds its own).
  "platform/stalwart-tenant/chart/templates/oidc-client-secret.yaml|(not \$esoActive)"
  # security.toml of the vendored object store chart (the signing keys of
  # its components): rendered only with enableSecurity or a jwtSigning
  # switch, and the platform keeps both off (values.yaml: enableSecurity:
  # false), so no key is minted today. Switched on, each region's store
  # mints its own keys. The write key is signed by a store's master and
  # checked by that store's volume servers, one region; a READ key
  # (jwtSigning.volumeRead) is also needed by the filer.sync process that
  # copies between the regions' filers and holds one security.toml for both
  # sides. Before security is switched on for two regions the keys must
  # come from one authority.
  "platform/seaweedfs/chart/charts/seaweedfs/templates/shared/security-configmap.yaml|if include \"seaweedfs.securityConfigEnabled\" ."
)

MINT_RE='randAlphaNum|randAlpha[^N]|randNumeric|derivePassword|uuidv4'
# Any namespace expression: .Release.Namespace, a variable ($namespace) or a
# call; a lookup written with a variable is the same region-blind read.
LOOKUP_RE='lookup[[:space:]]+"v1"[[:space:]]+"Secret"[[:space:]]+[^[:space:]]'

# held <rel> <file> <entry>... -> 0 when an entry "<path>|<guard>" names rel
# and the file holds its guard (an empty guard always holds)
held() {
  local rel="$1" file="$2" a path guard
  shift 2
  for a in "$@"; do
    path="${a%%|*}"; guard="${a#*|}"
    [ "$rel" = "$path" ] || continue
    [ -z "$guard" ] && return 0
    grep -qF -- "$guard" "$file" && return 0
  done
  return 1
}

is_allowlisted() {
  local rel="$1" file="$2" a
  for a in "${ALLOWLIST_SEEDED[@]}"; do
    [ "$rel" = "$a" ] && return 0
  done
  held "$rel" "$file" "${ALLOWLIST_PER_REGION[@]}"
}

# scan_dir <root> -> prints offending relative paths, and "known <path>" for
# a KNOWN_SPLIT entry whose guard holds
scan() {
  local root="$1"
  local f rel
  while IFS= read -r f; do
    case "$f" in */Chart.yaml|*/values.yaml) continue ;; esac
    grep -qE "$MINT_RE"   "$f" 2>/dev/null || continue
    grep -qE "$LOOKUP_RE" "$f" 2>/dev/null || continue
    rel="${f#"$root"/}"
    is_allowlisted "$rel" "$f" && continue
    if held "$rel" "$f" "${KNOWN_SPLIT[@]}"; then echo "known $rel"; continue; fi
    echo "$rel"
  done < <(find "$root/platform" "$root/products" -name '*.yaml' -type f 2>/dev/null | sort)
}

# ---------------------------------------------------------------- self-test
# A detector that has never been shown to fire is indistinguishable from one
# that cannot. Phase 0 builds eight fixtures and pins all eight verdicts,
# including the two false-mitigation shapes, a per-region entry whose
# guard text was removed (the entry must stop clearing the file), a lookup
# whose namespace is a variable, and a known split.
self_test() {
  local tmp rc=0
  # The self-test's own per-region entries (dynamic scope: scan sees these,
  # not the repository's). Same guard on both; only one fixture carries it.
  local -a ALLOWLIST_PER_REGION=(
    "platform/guarded/chart/templates/s.yaml|(not (include \"x.multiRegion\" .))"
    "platform/unguarded/chart/templates/s.yaml|(not (include \"x.multiRegion\" .))"
  )
  local -a KNOWN_SPLIT=(
    "platform/known/chart/templates/s.yaml|(not \$bridge)"
  )
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' RETURN
  mkdir -p "$tmp/platform/bad/chart/templates" \
           "$tmp/platform/reflectoronly/chart/templates" \
           "$tmp/platform/existingonly/chart/templates" \
           "$tmp/platform/good/chart/templates" \
           "$tmp/platform/guarded/chart/templates" \
           "$tmp/platform/unguarded/chart/templates" \
           "$tmp/platform/varns/chart/templates" \
           "$tmp/platform/known/chart/templates" \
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

  # (7) the defect with the namespace in a variable (stalwart-tenant's shape)
  cat > "$tmp/platform/varns/chart/templates/s.yaml" <<'YAML'
{{- $namespace := .Release.Namespace -}}
{{- $existing := lookup "v1" "Secret" $namespace "x" -}}
{{- $v := ternary "reuse" (randAlphaNum 64) (not (empty $existing)) -}}
YAML

  # (8) a known split, guard present: reported as known, not as a finding
  cat > "$tmp/platform/known/chart/templates/s.yaml" <<'YAML'
{{- if (not $bridge) }}
{{- $existing := lookup "v1" "Secret" $ns "x" -}}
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
  _want  "platform/varns/chart/templates/s.yaml"           # lookup in a variable namespace
  _want  "known platform/known/chart/templates/s.yaml"     # known split, reported as known
  _clean "platform/known/chart/templates/s.yaml"

  if [ "$rc" -eq 0 ]; then
    echo "OK — detector self-test passed (flags the mint shape incl. reflector/existingSecret decoys and a variable namespace, ignores non-minting templates, clears a per-region entry only while its guard holds, reports a known split as known)."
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

mapfile -t FOUND < <(scan "$REPO_ROOT")
OFFENDERS=()
KNOWN=()
for o in "${FOUND[@]}"; do
  case "$o" in "known "*) KNOWN+=("${o#known }") ;; *) OFFENDERS+=("$o") ;; esac
done

echo "check-per-region-secret-mint (#5480 / A16)"
echo "  allowlisted as cross-region seeded: ${#ALLOWLIST_SEEDED[@]}"
echo "  allowlisted as region-local:        ${#ALLOWLIST_PER_REGION[@]}"
echo "  known splits, owed a chart fix:     ${#KNOWN[@]}"
for o in "${KNOWN[@]}"; do echo "    - $o"; done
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
