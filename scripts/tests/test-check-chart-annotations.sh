#!/usr/bin/env bash
# test-check-chart-annotations.sh: scripts/check-chart-annotations.sh judges the charts that
# changed, whichever of their files changed, and builds the dependencies a chart lacks.
#
# Each case commits one change to a fixture repository (the script, its two helpers and four
# small charts; every dependency is file://, so nothing is downloaded) and reads what
# `--changed HEAD^1` says about it. Needs helm, yq and git.
# The workflow .github/workflows/check-chart-annotations.yaml runs it before the check.
#
# Usage: bash scripts/tests/test-check-chart-annotations.sh
set -euo pipefail

SOURCE="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
REPO="$WORK/repo"
OUT="$WORK/out"

fail() {
  echo "FAIL: $1" >&2
  sed 's/^/  | /' "$OUT" >&2
  exit 1
}
commit() {
  git -C "$REPO" add -A
  git -C "$REPO" -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false commit -q -m "$1"
}
# chart <folder> <name> <lines after the version>
chart() {
  mkdir -p "$REPO/$1/templates"
  printf 'apiVersion: v2\nname: %s\nversion: 1.0.0\n%s\n' "$2" "$3" > "$REPO/$1/Chart.yaml"
}
# judge <exit code> <charts judged, sorted> <text the output holds>
judge() {
  local rc=0 judged
  bash "$REPO/scripts/check-chart-annotations.sh" --changed 'HEAD^1' > "$OUT" 2>&1 || rc=$?
  judged="$(grep -oE 'p(latform|roducts)/[a-z]+/chart/Chart\.yaml — GUARD 1' "$OUT" | cut -d/ -f2 | sort | xargs || true)"
  [ "$rc" -eq "$1" ] || fail "$CASE: exit $rc, want $1"
  [ "$judged" = "$2" ] || fail "$CASE: judged '$judged', want '$2'"
  grep -qF -- "$3" "$OUT" || fail "$CASE: the output does not hold '$3'"
  echo "PASS: $CASE"
}
# undo: the fixture as it was before the case, without the dependencies a run has built.
undo() {
  git -C "$REPO" reset -q --hard "$BASE"
  git -C "$REPO" clean -fdxq
}

mkdir -p "$REPO"
(cd "$SOURCE" && cp --parents scripts/check-chart-annotations.sh scripts/helm-dep.sh scripts/lib/chart-file-deps.sh "$REPO/")

OFF='annotations:
  catalyst.openova.io/no-upstream: "true"
  catalyst.openova.io/smoke-render-mode: "default-off"'
OBJECT='apiVersion: v1
kind: ConfigMap
metadata:
  name: one
data:
  key: {{ .Values.key | quote }}'

# off: renders nothing at its defaults and says so.
chart platform/off/chart off "$OFF"
echo 'enabled: false' > "$REPO/platform/off/chart/values.yaml"
printf '{{- if .Values.enabled }}\n%s\n{{- end }}\n' "$OBJECT" > "$REPO/platform/off/chart/templates/one.yaml"
# lib: a library chart; other: a chart without a change in any case.
chart platform/lib/chart lib 'type: library
annotations:
  catalyst.openova.io/no-upstream: "true"'
printf '{{- define "lib.name" -}}\nfrom-lib\n{{- end -}}\n' > "$REPO/platform/lib/chart/templates/_lib.tpl"
chart platform/other/chart other 'annotations:
  catalyst.openova.io/no-upstream: "true"'
printf '%s\n' "$OBJECT" > "$REPO/platform/other/chart/templates/one.yaml"
# part: two dependencies, one of them kept in Git as an archive, as platform/keycloak has them.
chart products/part/chart part 'dependencies:
  - name: other
    version: 1.0.0
    repository: file://../../../platform/other/chart
  - name: lib
    version: 1.0.0
    repository: file://../../../platform/lib/chart'
printf '%s\n  lib: {{ include "lib.name" . }}\n' "$OBJECT" > "$REPO/products/part/chart/templates/two.yaml"
helm package "$REPO/platform/other/chart" --destination "$REPO/products/part/chart/charts" > "$OUT"

git -C "$REPO" init -q
commit "fixture"
BASE="$(git -C "$REPO" rev-parse HEAD)"

CASE="a change of a value alone starts the judgement of that chart, and of no other"
echo '# a comment' >> "$REPO/platform/off/chart/values.yaml"
commit "value"
judge 0 "off" "Checked:              1 chart(s)"
undo

CASE="a removed default-off annotation with the version unchanged is refused"
sed -i '/smoke-render-mode/d' "$REPO/platform/off/chart/Chart.yaml"
commit "annotation"
judge 1 "off" "file=platform/off/chart/Chart.yaml,title=Empty render without opt-out (GUARD 2)"
undo

CASE="a removed no-upstream annotation with the version unchanged is refused"
sed -i '/no-upstream/d' "$REPO/platform/off/chart/Chart.yaml"
commit "annotation"
judge 1 "" "file=platform/off/chart/Chart.yaml,title=Hollow chart (GUARD 1)"
undo

CASE="a template that no longer renders is refused, Chart.yaml unchanged"
echo '{{ fail "no render" }}' > "$REPO/platform/off/chart/templates/two.yaml"
commit "template"
judge 1 "off" "file=platform/off/chart/Chart.yaml,title=helm template failed (GUARD 2)"
undo

CASE="a chart that keeps one of its dependencies in Git gets the other one built"
echo 'key: value' > "$REPO/products/part/chart/values.yaml"
commit "value"
judge 0 "part" "products/part/chart/Chart.yaml — GUARD 2: "
undo

CASE="a library that breaks the chart that packs it is refused at that chart"
printf '{{- define "lib.other" -}}\nfrom-lib\n{{- end -}}\n' > "$REPO/platform/lib/chart/templates/_lib.tpl"
commit "library"
judge 1 "lib part" "file=products/part/chart/Chart.yaml,title=helm template failed (GUARD 2)"
undo

CASE="a change outside the charts judges none"
echo text > "$REPO/README.md"
commit "text"
judge 0 "" "No Chart.yaml files found to check."
undo

CASE="a base that is not there is an error, not an empty change"
judge 2 "" "cannot read the charts changed from HEAD^1 to HEAD"

echo "test-check-chart-annotations: all cases pass"
