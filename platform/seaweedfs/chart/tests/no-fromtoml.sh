#!/usr/bin/env bash
# bp-seaweedfs parse guard of the vendored subchart (issue #340).
#
# Flux helm-controller PARSES every template before any gate in it is read, so
# one call of a function its Helm does not know breaks the install on every
# Sovereign, also for a feature that is off. Upstream 4.22.0 called `fromToml`
# (Helm 3.13+) in templates/shared/security-configmap.yaml; upstream 4.59.0,
# the vendored version, does not. This guard keeps it so at the next move to
# another version. A comment in a template may name the function.
#
# Usage: bash tests/no-fromtoml.sh [CHART_DIR]
#   CHART_DIR defaults to the parent directory of this script.

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
cd "$CHART_DIR"

# ── Case 1: vendored subchart present (we are not a hollow chart) ───────
echo "[no-fromtoml] Case 1: vendored subchart present at charts/seaweedfs/"
if [ ! -f charts/seaweedfs/Chart.yaml ]; then
  echo "FAIL: vendored upstream subchart missing at charts/seaweedfs/Chart.yaml." >&2
  echo "      bp-seaweedfs vendors the upstream chart per issue #340; re-vendor before publishing." >&2
  exit 1
fi
echo "  PASS"

# ── Case 2: no template calls fromToml ──────────────────────────────────
echo "[no-fromtoml] Case 2: no fromToml call anywhere under charts/seaweedfs/templates/"
# <file>: exits 1 when an action of the file calls fromToml. Template comments
# ({{/* ... */}}, over several lines too) are taken out first.
calls_fromtoml() {
  perl -0777 -ne 's!\{\{-?\s*/\*.*?\*/\s*-?\}\}!!gs; exit 1 if /\{\{(?:(?!\}\}).)*fromToml/s' "$1"
}
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
bad=0
while IFS= read -r f; do
  calls_fromtoml "$f" || { echo "FAIL: $f calls fromToml, which Flux helm-controller cannot parse (issue #340)." >&2; bad=1; }
done < <(grep -rl 'fromToml' charts/seaweedfs/templates/ || true)
[ "$bad" = 0 ] || exit 1
echo "  PASS"

# ── Case 3: the check itself refuses a call and lets a comment pass ─────
echo "[no-fromtoml] Case 3: a call is refused, a comment is not"
printf '{{- if .Values.off }}\n{{- $x := fromToml "a" }}\n{{- end }}\n' > "$TMP/call.yaml"
printf '{{/* once with\n fromToml */}}\nkind: x\n' > "$TMP/comment.yaml"
if calls_fromtoml "$TMP/call.yaml"; then echo "FAIL: a call was not seen" >&2; exit 1; fi
calls_fromtoml "$TMP/comment.yaml" || { echo "FAIL: a comment was refused" >&2; exit 1; }
echo "  PASS"

# ── Case 4: default render with helm 3.12-compatible binary equivalent ──
# We cannot run helm 3.12 on the runner, but a default `helm template`
# render that succeeds without --include-crds with default values is the
# closest proxy. The render fails on parse errors regardless of helm
# version, so a clean render here is necessary (not sufficient).
echo "[no-fromtoml] Case 4: default helm template render succeeds"
if ! helm template smoke-seaweedfs . > "$TMP/default.yaml" 2> "$TMP/err"; then
  echo "FAIL: default helm template render of bp-seaweedfs failed:" >&2
  cat "$TMP/err" >&2
  exit 1
fi
echo "  PASS ($(wc -l < "$TMP/default.yaml") lines rendered)"

echo "[no-fromtoml] All bp-seaweedfs parse guards green."
