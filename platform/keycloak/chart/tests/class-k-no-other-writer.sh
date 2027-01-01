#!/usr/bin/env bash
# SEC-224 — the class K entries keycloak-admin, pin-broker and
# catalyst-api-server of scripts/secret-guard-baselines/secret-object-register.yaml
# say that each Secret of namespace keycloak is written only by its
# ExternalSecret, from the store. The chart is rendered as kit slot 09 installs
# it on a Sovereign (release and namespace keycloak, with the slot's annotation
# keycloak.statefulsetAnnotations): one region, then the primary and the
# secondary of two regions. For each of the three Secrets:
#   K1  exactly one ExternalSecret writes it (its target, or its own name where
#       the target names none): named as the Secret, creationPolicy Owner, no
#       hook; no ClusterExternalSecret writes it.
#   K2  the chart renders no Secret of that name.
#   K3  no Job writes it: no Role or ClusterRole of the render may do more than
#       get, list and watch on Secrets of that name (or of every name), and
#       every RoleBinding and ClusterRoleBinding binds a role of the render.
#   K4  no hook object is that Secret or an ExternalSecret aimed at it.
#   K5  no object of the render carries a reflection annotation
#       (reflector.v1.k8s.emberstack.com/), its own or in a template. A
#       ConfigMap is left out: the reflector copies an object as its own kind,
#       so a mirrored ConfigMap (the OpenBao listener CA, SEC-330) never
#       writes a Secret.
#   K6  no manifest of the repo sets a reflection annotation in a file that
#       names the Secret: a reflected copy keeps its source's name.
#   K7  K1 to K5 can fail: each finds the writer added to a copy of the
#       one-region render.
# Usage: tests/class-k-no-other-writer.sh [chart dir]. helm, jq and yq.
set -euo pipefail
shopt -s inherit_errexit

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
SLOT="${SLOT:-$CHART_DIR/../../../clusters/_template/bootstrap-kit/09-keycloak.yaml}"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAIL=0
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; FAIL=1; }
die() { echo "FAIL: $*" >&2; exit 1; }

NAMES=(keycloak-admin catalyst-pin-broker catalyst-api-server organization-realms)

[ -f "$SLOT" ] || die "no slot file at $SLOT (set SLOT)"
cd "$CHART_DIR"
if [ ! -f charts/secrets-lib-0.1.0.tgz ]; then helm dependency build >/dev/null; fi

yq 'select(.kind == "HelmRelease") | {"keycloak": {"statefulsetAnnotations": .spec.values.keycloak.statefulsetAnnotations}}' "$SLOT" >"$TMP/ann.yaml"
REGIONS='[{"cloudRegion":"me-east-215-a"},{"cloudRegion":"me-east-215-b"}]'
printf "secretRegions:\n  selfRegion: me-east-215-a\n  regions: '%s'\n  regionRole: primary\n" "$REGIONS" >"$TMP/pri.yaml"
printf "secretRegions:\n  selfRegion: me-east-215-b\n  regions: '%s'\n  regionRole: secondary\n" "$REGIONS" >"$TMP/sec.yaml"

render() { # CASE [helm flags...] -> $TMP/CASE.json, one array of the objects
  local c="$1"
  shift
  helm template keycloak "$CHART_DIR" --namespace keycloak --set sovereignFQDN=hw00.omani.works -f "$TMP/ann.yaml" "$@" >"$TMP/$c.yaml" 2>"$TMP/$c.err" ||
    die "$c: helm template failed: $(head -c 600 "$TMP/$c.err")"
  yq -o=json -I=0 '.' "$TMP/$c.yaml" | jq -c -s 'map(select(. != null))' >"$TMP/$c.json"
}

# others JSON NAME: one line for each writer of Secret NAME other than its one
# ExternalSecret, headed by the check that finds it; nothing when none.
others() {
  jq -r --arg n "$2" '
    def writes_secrets:
      ((.apiGroups // [""]) | any(.[]; . == "" or . == "*"))
      and ((.resources // []) | any(.[]; . == "secrets" or . == "*"))
      and ((.verbs // []) | any(.[]; . != "get" and . != "list" and . != "watch"))
      and (((.resourceNames // []) | length) == 0 or ((.resourceNames // []) | any(.[]; . == $n)));
    def target: (.spec.target.name // .metadata.name);
    def hook: ((.metadata.annotations // {})["helm.sh/hook"] != null);
    [.[] | select(.kind == "Role" or .kind == "ClusterRole") | .kind + "/" + .metadata.name] as $roles
    | [.[] | select(.kind == "ExternalSecret" and target == $n)] as $es
    | (if ($es | length) != 1 then "K1 \($es | length) ExternalSecrets write it" else empty end),
      ($es[] | select(.metadata.name != $n or (.spec.target.creationPolicy // "Owner") != "Owner" or hook)
        | "K1 ExternalSecret/\(.metadata.name) (creationPolicy \(.spec.target.creationPolicy // "Owner"), hook \(hook)) is not the writer the register names"),
      (.[] | select(.kind == "ClusterExternalSecret" and (.spec.externalSecretSpec.target.name // .spec.externalSecretName // .metadata.name) == $n)
        | "K1 ClusterExternalSecret/\(.metadata.name) writes it"),
      (.[] | select(.kind == "Secret" and .metadata.name == $n) | "K2 Secret/\(.metadata.name) is rendered"),
      (.[] | select(.kind == "Role" or .kind == "ClusterRole") | . as $r | (.rules // [])[] | select(writes_secrets)
        | "K3 \($r.kind)/\($r.metadata.name) may \(.verbs | join(",")) it"),
      (.[] | select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding")
        | select((.roleRef.kind + "/" + .roleRef.name) as $ref | $roles | any(.[]; . == $ref) | not)
        | "K3 \(.kind)/\(.metadata.name) binds \(.roleRef.kind)/\(.roleRef.name), a role the render does not hold"),
      (.[] | select(hook) | select(((.kind == "Secret" or .kind == "ExternalSecret") and .metadata.name == $n) or .spec.target.name == $n)
        | "K4 hook \(.kind)/\(.metadata.name) writes it"),
      (.[] | select(.kind != "ConfigMap") | . as $o | [.. | objects | keys[] | select(startswith("reflector.v1.k8s.emberstack.com/"))] | select(length > 0)
        | "K5 \($o.kind)/\($o.metadata.name) carries \(join(","))")
  ' "$1"
}

render one
render pri -f "$TMP/pri.yaml"
render sec -f "$TMP/sec.yaml"
echo "SEC-224 class K: no writer but the ExternalSecret"
for c in one pri sec; do
  for n in "${NAMES[@]}"; do
    o="$(others "$TMP/$c.json" "$n")"
    if [ -z "$o" ]; then pass "K1-K5 $c: Secret $n is written only by ExternalSecret $n (Owner)"
    else fail "K1-K5 $c: Secret $n: $(echo "$o" | tr '\n' ';')"; fi
  done
done

# K6: the reflector copies a Secret under its own name, so a reflection source
# of one of the names anywhere in the repo would write the keycloak copy.
k6=""
while IFS= read -r f; do
  for n in "${NAMES[@]}"; do
    if grep -qE "^[^#]*name: *\"?$n\"? *$" "$f"; then k6="$k6 ${f#"$REPO"/}:$n"; fi
  done
done < <(grep -rlE '^[^#]*reflector\.v1\.k8s\.emberstack\.com/' "$REPO/clusters" "$REPO/platform" "$REPO/products" --include='*.yaml' --include='*.tpl' || true)
[ -z "$k6" ] && pass "K6 no manifest of the repo reflects a Secret of these names" || fail "K6 a reflection source names one:$k6"

# K7: each writer, added to a copy of the one-region render, is found.
n=keycloak-admin
k7=""
doctor() { # ID JQ-FILTER: the check ID must be in the findings of the doctored render
  jq -c --arg n "$n" "$2" "$TMP/one.json" >"$TMP/k7.json"
  others "$TMP/k7.json" "$n" | grep "^$1 " >/dev/null || k7="$k7 $1($2)"
}
doctor K1 'map(if .kind == "ExternalSecret" and .metadata.name == $n then .spec.target.creationPolicy = "Merge" else . end)'
doctor K1 '. + [{"kind": "ExternalSecret", "metadata": {"name": "second"}, "spec": {"target": {"name": $n}}}]'
doctor K2 '. + [{"kind": "Secret", "metadata": {"name": $n}}]'
doctor K3 '. + [{"kind": "Role", "metadata": {"name": "w"}, "rules": [{"apiGroups": [""], "resources": ["secrets"], "resourceNames": [$n], "verbs": ["get", "patch"]}]}]'
doctor K3 '. + [{"kind": "ClusterRole", "metadata": {"name": "w"}, "rules": [{"apiGroups": ["*"], "resources": ["*"], "verbs": ["*"]}]}]'
doctor K3 '. + [{"kind": "RoleBinding", "metadata": {"name": "w"}, "roleRef": {"kind": "ClusterRole", "name": "edit"}}]'
doctor K4 '. + [{"kind": "ExternalSecret", "metadata": {"name": "h", "annotations": {"helm.sh/hook": "pre-install"}}, "spec": {"target": {"name": $n}}}]'
doctor K5 'map(if .kind == "ExternalSecret" and .metadata.name == $n then .spec.target.template.metadata.annotations["reflector.v1.k8s.emberstack.com/reflection-allowed"] = "true" else . end)'
[ -z "$k7" ] && pass "K7 each writer added to the render is found (K1 x2, K2, K3 x3, K4, K5)" || fail "K7 not found:$k7"

[ "$FAIL" -eq 0 ] || die "SEC-224 class K: a Secret has another writer"
echo "PASS: SEC-224 class K — each Secret's only writer is its ExternalSecret"
