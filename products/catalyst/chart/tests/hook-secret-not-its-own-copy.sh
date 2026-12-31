#!/usr/bin/env bash
# bp-catalyst-platform: a hook Secret is never a copy of itself (SOV-662).
#
# Helm deletes a hook Secret or ConfigMap with `before-hook-creation` and makes
# it again on each upgrade. Where its reflection lists name its own namespace,
# the reflector counts it among its own copies. It then answers the deletion
# with a deletion of "the copies", and that is the object Helm has just made.
# So the platform's Git token (catalyst-gitea-token) was gone after an upgrade.
# platform/reflector/chart/tests/copier-live (L4) shows it on an API server.
#
# Cases:
#   1. no hook Secret or ConfigMap of the render is reflected by itself into its
#      own namespace. A list entry is a regular expression for the whole name,
#      and an empty or missing list means every namespace;
#   2. control: the render holds the hook Secret catalyst-gitea-token, and with
#      reflection annotations that name its namespace (by name, by expression,
#      by an empty list) case 1 finds it; with another namespace it does not.
#
# helm template has no cluster, so the lookup of gitea/gitea-admin-secret is
# answered by a fake, as in gitea-admin-secret-reader-only.sh. yq expressions
# use plain index access only.
set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }

release_ns=catalyst-system
R=reflector.v1.k8s.emberstack.com

cp -R "$chart_dir" "$tmp/live"
LOOKUP_RE='lookup "v1" "Secret" ([^ )}]+) ([^ )}]+)'
grep -rlE "$LOOKUP_RE" "$tmp/live/templates" > "$tmp/files" || fail "no Secret lookup in templates/: this test must change with the chart"
while read -r f; do
  sed -i -E "s#${LOOKUP_RE}#(include \"test.liveSecret\" (list \\1 \\2) | fromYaml)#g" "$f"
done < "$tmp/files"
cat > "$tmp/live/templates/_test-live-secret.tpl" << 'EOF'
{{- define "test.liveSecret" -}}
{{- if and (eq (index . 0) "gitea") (eq (index . 1) "gitea-admin-secret") -}}
data:
  username: Z2l0ZWFfYWRtaW4=
  password: bGl2ZS1hZG1pbi1wYXNzd29yZA==
{{- end -}}
{{- end -}}
EOF
helm template catalyst-platform "$tmp/live" --namespace "$release_ns" > "$tmp/r.yaml" 2> "$tmp/r.err" \
  || { head -n 5 "$tmp/r.err" >&2; fail "the copy of the chart does not render"; }

# names <list> <namespace>: does the reflector's list name the namespace?
names() {
  local entry entries
  [ -n "$1" ] || return 0
  IFS=, read -ra entries <<< "$1"
  for entry in "${entries[@]}"; do
    if grep -qxP -- "$entry" <<< "$2"; then return 0; fi
  done
  return 1
}

# own_copies <file>: the hook objects the reflector copies onto themselves.
own_copies() {
  local kind name ns allowed auto allowed_list auto_list
  yq e -N "select(.kind == \"Secret\" or .kind == \"ConfigMap\") | select(.metadata.annotations[\"helm.sh/hook\"] != null)
    | [.kind, .metadata.name, .metadata.namespace // \"$release_ns\",
       .metadata.annotations[\"$R/reflection-allowed\"] // \"\", .metadata.annotations[\"$R/reflection-auto-enabled\"] // \"\",
       .metadata.annotations[\"$R/reflection-allowed-namespaces\"] // \"\", .metadata.annotations[\"$R/reflection-auto-namespaces\"] // \"\"]
    | join(\"|\")" "$1" > "$tmp/hooks"
  while IFS='|' read -r kind name ns allowed auto allowed_list auto_list; do
    [ "$allowed" = true ] && [ "$auto" = true ] || continue
    if names "$allowed_list" "$ns" && names "$auto_list" "$ns"; then echo "$kind $ns/$name"; fi
  done < "$tmp/hooks"
}

echo "[hook-secret-not-its-own-copy] Case 1: no hook object is reflected into its own namespace"
found="$(own_copies "$tmp/r.yaml")"
[ -z "$found" ] || fail "Helm makes this again on each upgrade and the reflector then deletes it, because its reflection lists name its own namespace: $found"

echo "[hook-secret-not-its-own-copy] Case 2: control"
grep -q "^Secret|catalyst-gitea-token|$release_ns|" "$tmp/hooks" || fail "the render holds no hook Secret catalyst-gitea-token: case 1 proves nothing"
# with_lists <list>: the token with both reflection lists set to it.
with_lists() {
  LIST="$1" yq e "select(.kind == \"Secret\" and .metadata.name == \"catalyst-gitea-token\")
    | .metadata.annotations[\"$R/reflection-allowed\"] = \"true\" | .metadata.annotations[\"$R/reflection-auto-enabled\"] = \"true\"
    | .metadata.annotations[\"$R/reflection-allowed-namespaces\"] = strenv(LIST)
    | .metadata.annotations[\"$R/reflection-auto-namespaces\"] = strenv(LIST)" "$tmp/r.yaml" > "$tmp/c.yaml"
  own_copies "$tmp/c.yaml"
}
for list in "catalyst-system,elsewhere" "elsewhere,catalyst-.*" ""; do
  [ "$(with_lists "$list")" = "Secret $release_ns/catalyst-gitea-token" ] || fail "the control with the list '$list' was not found"
done
[ -z "$(with_lists "elsewhere,catalyst")" ] || fail "the control with only other namespaces was found"

echo "[hook-secret-not-its-own-copy] PASS"
