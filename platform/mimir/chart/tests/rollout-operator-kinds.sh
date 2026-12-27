#!/usr/bin/env bash
# rollout-operator-kinds.sh: the chart installs the resource kinds that its own
# rollout operator watches, and they are the kinds of the operator's version.
#
# The bundled rollout-operator sub-chart is off (values.yaml, rollout_operator)
# and templates/devcluster-workloads.yaml renders the operator itself. Helm
# installs the crds/ folder of an enabled sub-chart only, so this chart ships
# copies in its own crds/. Without them the operator never becomes ready and
# the webhook gate fails the next upgrade.
#
# The reference is the sub-chart inside the packaged mimir-distributed that
# Chart.lock pins. To refresh the copies after a new mimir-distributed version,
# copy mimir-distributed/charts/rollout-operator/crds/*.yaml from
# charts/mimir-distributed-<version>.tgz to crds/, unchanged, and set
# rollout_operator.image.tag to that sub-chart's appVersion.
#
# Cases:
#   1. the image tag of the rendered operator is the sub-chart's appVersion
#   2. crds/ holds every kind file of the sub-chart, byte for byte
#   3. crds/ defines no kind of the operator's group that the sub-chart lacks
#   4. each kind of that group in the operator's Role is defined in crds/
#   5. the kit slot applies crds/ at install and at upgrade (Helm alone skips
#      crds/ at an upgrade)
#
# Usage: bash tests/rollout-operator-kinds.sh [chart-dir]
set -euo pipefail

chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo_root="$(cd "$chart_dir/../../.." && pwd)"
slot="$repo_root/clusters/_template/bootstrap-kit/23-mimir.yaml"
group="rollout-operator.grafana.com"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

cd "$chart_dir"
if ! ls charts/*.tgz >/dev/null 2>&1; then
  helm dependency build "$chart_dir" >/dev/null
fi

packages=(charts/mimir-distributed-*.tgz)
[ "${#packages[@]}" -eq 1 ] && [ -f "${packages[0]}" ] \
  || fail "expected one packaged mimir-distributed in charts/, found: ${packages[*]}"
tar -xzf "${packages[0]}" -C "$TMP" mimir-distributed/charts/rollout-operator
upstream="$TMP/mimir-distributed/charts/rollout-operator"

helm template mimir . --namespace mimir > "$TMP/r.yaml"

# 1. The operator is rendered by this chart, at the version of the sub-chart.
image="$(yq ea 'select(.kind == "Deployment" and .metadata.name == "mimir-rollout-operator") | .spec.template.spec.containers[0].image' "$TMP/r.yaml")"
[ -n "$image" ] && [ "$image" != "null" ] \
  || fail "the render holds no Deployment mimir-rollout-operator: if the operator is gone, remove its kinds and this test"
app_version="$(yq '.appVersion' "$upstream/Chart.yaml")"
[ "${image##*:}" = "$app_version" ] \
  || fail "the operator runs ${image##*:}, the bundled sub-chart and its kinds are of $app_version"
echo "ok 1: the operator runs $app_version, the version of the bundled sub-chart"

# 2. Every kind file of the sub-chart is shipped unchanged.
count=0
for reference in "$upstream"/crds/*.yaml; do
  [ -f "$reference" ] || fail "the bundled sub-chart holds no crds/*.yaml: read where it keeps its kinds now"
  name="$(basename "$reference")"
  [ -f "crds/$name" ] || fail "crds/$name is missing: the operator watches a kind this chart does not install"
  cmp "$reference" "crds/$name" || fail "crds/$name differs from the file of the bundled sub-chart"
  yq '.spec.names.plural' "$reference" >> "$TMP/upstream-kinds"
  count=$((count + 1))
done
echo "ok 2: crds/ holds the $count kind files of the sub-chart, unchanged"

# 3. No left-over kind of an older operator version.
for shipped in crds/*.yaml; do
  shipped_group="$(yq '.spec.group' "$shipped")"
  [ "$shipped_group" = "$group" ] || continue
  plural="$(yq '.spec.names.plural' "$shipped")"
  grep -xF -- "$plural" "$TMP/upstream-kinds" >/dev/null \
    || fail "$shipped defines $plural, which the bundled sub-chart no longer ships"
done
echo "ok 3: crds/ holds no other kind of $group"

# 4. What the operator may read exists.
yq ea "select(.kind == \"Role\" and .metadata.name == \"mimir-rollout-operator\") | .rules[] | select(.apiGroups[] == \"$group\") | .resources[]" \
  "$TMP/r.yaml" > "$TMP/role-resources"
[ -s "$TMP/role-resources" ] || fail "the operator's Role names no resource of $group"
while IFS= read -r resource; do
  grep -xF -- "${resource%%/*}" "$TMP/upstream-kinds" >/dev/null \
    || fail "the operator's Role names $resource, which no file of crds/ defines"
done < "$TMP/role-resources"
echo "ok 4: each kind of $group in the operator's Role is defined in crds/"

# 5. The kit applies crds/ on both paths.
[ -f "$slot" ] || fail "the kit slot is missing: clusters/_template/bootstrap-kit/23-mimir.yaml"
for path in install upgrade; do
  policy="$(yq ea "select(.kind == \"HelmRelease\" and .metadata.name == \"bp-mimir\") | .spec.$path.crds" "$slot")"
  [ "$policy" = "CreateReplace" ] \
    || fail "the kit slot's spec.$path.crds is '$policy', not CreateReplace: an environment would not get the kinds at $path"
done
echo "ok 5: the kit slot applies crds/ at install and at upgrade"

echo "PASS: the chart installs the kinds of its own rollout operator"
