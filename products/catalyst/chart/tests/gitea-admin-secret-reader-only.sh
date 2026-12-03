#!/usr/bin/env bash
# bp-catalyst-platform reads gitea/gitea-admin-secret and never writes it.
#
# The Secret has one writer in a region: the ExternalSecret gitea-admin-secret
# of bp-gitea (platform/gitea/chart/templates/generated-secrets.yaml, SEC-233),
# whose field manager owns its labels catalyst.openova.io/blueprint and
# catalyst.openova.io/component. This chart reads it: the Helm lookup of
# templates/catalyst-gitea-token-secret.yaml and the mint Job's kubectl read. A
# template of this chart that renders a Secret of that name is a second writer.
# The former pre-install hook catalyst-gitea-admin-secret-bridge.yaml was one:
# it applied the Secret again with this chart's labels, the apply conflicted
# with the ExternalSecret's field manager, and the release never installed
# (conformance-local on main, 3 December 2026: "conflict occurred while
# applying object gitea/gitea-admin-secret ... 2 conflicts with
# externalsecrets.external-secrets.io/gitea-admin-secret").
#
# helm template has no cluster, so every lookup finds nothing and a template
# gated on the live Secret renders nothing. The test renders a copy of the
# chart in which each lookup of a Secret answers through a fake: the live
# gitea/gitea-admin-secret (keys username and password) for that namespace and
# name, nothing for any other, as the cluster answers once bp-gitea is Ready.
#
# Cases:
#   1. with the live Secret, the render holds no Secret named
#      gitea-admin-secret, in any namespace
#   2. control, so that case 1 can fail: the same render holds the reader,
#      Secret catalyst-gitea-token and Job catalyst-gitea-token-mint, which
#      render only when the lookup of gitea/gitea-admin-secret finds it, and
#      catalyst-gitea-token carries the live username and password in its
#      keys admin-username and admin-password
#
# On main this fails at case 1. yq expressions use plain index access only
# (chart tests run under yq v4.44.3, .github/workflows/chart-tests-pr.yaml
# lines 5-34).

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm dependency build --skip-refresh "$chart_dir" > /dev/null

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

# The copy of the chart whose Secret lookups answer through the fake.
cp -R "$chart_dir" "$tmp/live"
LOOKUP_RE='lookup "v1" "Secret" ([^ )}]+) ([^ )}]+)'
before=$(grep -rhoE "$LOOKUP_RE" "$tmp/live/templates" | grep -c . || true)
[ "$before" -gt 0 ] || fail "no Secret lookup in templates/: this test must change with the chart"
grep -rlE "$LOOKUP_RE" "$tmp/live/templates" | while read -r f; do
  sed -i -E "s#${LOOKUP_RE}#(include \"test.liveSecret\" (list \\1 \\2) | fromYaml)#g" "$f"
done
if grep -rqE "$LOOKUP_RE" "$tmp/live/templates"; then
  fail "a Secret lookup in the copy of the chart was not replaced"
fi
cat > "$tmp/live/templates/_test-live-secret.tpl" << 'EOF'
{{- define "test.liveSecret" -}}
{{- if and (eq (index . 0) "gitea") (eq (index . 1) "gitea-admin-secret") -}}
apiVersion: v1
kind: Secret
metadata:
  name: gitea-admin-secret
  namespace: gitea
data:
  username: Z2l0ZWFfYWRtaW4=
  password: bGl2ZS1hZG1pbi1wYXNzd29yZA==
{{- end -}}
{{- end -}}
EOF

if ! helm template catalyst-platform "$tmp/live" --namespace catalyst-system > "$tmp/r.yaml" 2> "$tmp/r.err"; then
  head -n 5 "$tmp/r.err" >&2
  fail "the copy of the chart with the live gitea/gitea-admin-secret does not render"
fi

echo "[gitea-admin-secret-reader-only] Case 1: no template writes gitea-admin-secret"
writers=$(yq ea '[select(.kind == "Secret" and .metadata.name == "gitea-admin-secret")] | length' "$tmp/r.yaml")
[ "$writers" = "0" ] || fail "with the live gitea/gitea-admin-secret the chart renders $writers Secret(s) named gitea-admin-secret: $(yq ea 'select(.kind == "Secret" and .metadata.name == "gitea-admin-secret") | .metadata.namespace + "/" + .metadata.name + " " + .metadata.labels["catalyst.openova.io/component"]' "$tmp/r.yaml" | tr '\n' ' '); the ExternalSecret of bp-gitea is its one writer"

echo "[gitea-admin-secret-reader-only] Case 2: the reader renders from the live Secret"
tokens=$(yq ea '[select(.kind == "Secret" and .metadata.name == "catalyst-gitea-token")] | length' "$tmp/r.yaml")
[ "$tokens" = "1" ] || fail "the render holds $tokens Secret(s) catalyst-gitea-token, want 1: the lookup of gitea/gitea-admin-secret was not answered, so case 1 proves nothing"
mints=$(yq ea '[select(.kind == "Job" and .metadata.name == "catalyst-gitea-token-mint")] | length' "$tmp/r.yaml")
[ "$mints" = "1" ] || fail "the render holds $mints Job(s) catalyst-gitea-token-mint, want 1"
copied=$(yq 'select(.kind == "Secret" and .metadata.name == "catalyst-gitea-token") | .data["admin-username"] + " " + .data["admin-password"]' "$tmp/r.yaml")
[ "$copied" = "Z2l0ZWFfYWRtaW4= bGl2ZS1hZG1pbi1wYXNzd29yZA==" ] || fail "catalyst-gitea-token does not carry the live admin credential in admin-username and admin-password: '$copied'"

echo "[gitea-admin-secret-reader-only] PASS"
