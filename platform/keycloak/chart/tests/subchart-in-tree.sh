#!/usr/bin/env bash
# bp-keycloak: the chart carries its dependency in the tree (Refs #9147).
#
# conformance-local installs a pull request's own kit charts by a Flux source
# build of the chart folder at the commit under test (GitRepository
# flux-system/openova). Flux downloads only a dependency that is missing from
# charts/, and the bitnami index gives keycloak 25.2.0 an oci:// address that
# build cannot fetch: `unsupported protocol scheme "oci"` (job 141122884146,
# both regions). So every dependency Chart.yaml names must be in the git tree
# of the commit, as charts/<name>-<version>.tgz or charts/<name>/.
#
# A file:// dependency (platform/secrets-lib, SEC-221) is in the tree by its
# path: the source build and `helm dependency build` package it from the
# folder it names, never from a repository. Its folder is taken from the same
# tree, and only the other dependencies are pointed at the address that
# refuses.
#
# The chart folder is taken from the git tree of HEAD, which is what the source
# build sees; the working tree does not count, because CI's own `helm
# dependency build` has filled charts/ before this test runs. Every dependency
# repository of that copy that is not file:// points at an address that
# refuses, and Helm runs with empty homes:
#   Case 1  the address refuses: `helm dependency update` of the folder without
#           charts/ fails, so no case below can be passed by a download.
#   Case 2  the folder without charts/ (main before #9147's fix) does not package.
#   Case 3  the tree's folder packages, with each file:// dependency packaged
#           from its folder in the tree as the source build does, and the
#           package holds each dependency at the version Chart.yaml names.
#   Case 4  the package renders the keycloak StatefulSet with no repository.
#
# Usage: bash tests/subchart-in-tree.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
CHART_DIR="$(cd "$CHART_DIR" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
export HELM_CACHE_HOME="$TMP/helm/cache" HELM_CONFIG_HOME="$TMP/helm/config" HELM_DATA_HOME="$TMP/helm/data"
REFUSED="http://127.0.0.1:1/charts"

fail() { echo "FAIL: $*" >&2; exit 1; }

top="$(git -C "$CHART_DIR" rev-parse --show-toplevel)" || fail "$CHART_DIR is not in a git checkout"
prefix="$(git -C "$CHART_DIR" rev-parse --show-prefix)"
prefix="${prefix%/}"
[ -n "$prefix" ] || fail "$CHART_DIR is the top of the checkout, not a chart folder in it"
n="$(git -C "$top" show "HEAD:$prefix/Chart.yaml" | yq '.dependencies | length')"
[ "$n" -gt 0 ] || fail "$prefix/Chart.yaml declares no dependency: nothing to judge"
# The folder of each file:// dependency, relative to the top of the checkout.
locals=()
i=0
while [ "$i" -lt "$n" ]; do
  repo="$(git -C "$top" show "HEAD:$prefix/Chart.yaml" | yq ".dependencies[$i].repository")"
  case "$repo" in
    file://*) locals+=("$(realpath -m --relative-to="$top" "$top/$prefix/${repo#file://}")") ;;
  esac
  i=$((i + 1))
done
mkdir -p "$TMP/tree"
git -C "$top" archive --format=tar HEAD "$prefix" "${locals[@]}" > "$TMP/tree.tar"
tar -xmf "$TMP/tree.tar" -C "$TMP/tree"
chart="$TMP/tree/$prefix"
[ -f "$chart/Chart.yaml" ] || fail "the tree of HEAD holds no $prefix/Chart.yaml"
for l in "${locals[@]}"; do
  [ -f "$TMP/tree/$l/Chart.yaml" ] || fail "the tree of HEAD holds no $l/Chart.yaml, the folder of a file:// dependency"
done

name="$(yq '.name' "$chart/Chart.yaml")"
REFUSED="$REFUSED" yq -i '(.dependencies[] | select(.repository | test("^file://") | not) | .repository) = strenv(REFUSED)' "$chart/Chart.yaml"
rm -f "$chart/Chart.lock"

# A sibling of the chart folder at the same depth, so a file:// path still resolves.
bare="$(dirname "$chart")/bare-of-$(basename "$chart")"
cp -a "$chart" "$bare"
rm -rf "$bare/charts"

echo "[subchart-in-tree] Case 1: the dependency repository refuses"
if helm dependency update "$bare" > "$TMP/update.out" 2>&1; then
  fail "helm dependency update succeeded against $REFUSED: the address does not refuse, so the cases below prove nothing"
fi
rm -rf "$bare/charts" "$bare/Chart.lock"
echo "  PASS"

echo "[subchart-in-tree] Case 2: the folder without charts/ does not package"
if helm package "$bare" -d "$TMP/out-bare" > "$TMP/bare.out" 2>&1; then
  fail "helm package succeeded with no charts/: Helm no longer refuses a missing dependency, so case 3 proves nothing"
fi
grep -q "missing in charts/ directory" "$TMP/bare.out" || { cat "$TMP/bare.out" >&2; fail "helm package of the folder without charts/ failed for another reason"; }
echo "  PASS"

echo "[subchart-in-tree] Case 3: the tree of HEAD packages with each dependency inside"
for l in "${locals[@]}"; do
  helm package "$TMP/tree/$l" -d "$chart/charts" > "$TMP/local.out" 2>&1 || { cat "$TMP/local.out" >&2; fail "the file:// dependency $l does not package from the tree"; }
done
if ! helm package "$chart" -d "$TMP/out" > "$TMP/package.out" 2>&1; then
  cat "$TMP/package.out" >&2
  fail "helm package of $prefix as the tree of HEAD holds it failed with no reachable repository: a dependency is not in the tree (vendor it under charts/ with the .gitignore exception)"
fi
pkg="$(find "$TMP/out" -name "$name-*.tgz")"
[ -f "$pkg" ] || fail "helm package left no $name-*.tgz"
# helm package writes each dependency unpacked, as <chart>/charts/<name>/.
tar -tzf "$pkg" > "$TMP/list"
mkdir -p "$TMP/x"
tar -xmzf "$pkg" -C "$TMP/x"
i=0
while [ "$i" -lt "$n" ]; do
  dn="$(yq ".dependencies[$i].name" "$chart/Chart.yaml")"
  dv="$(yq ".dependencies[$i].version" "$chart/Chart.yaml")"
  grep -Fqx "$name/charts/$dn/Chart.yaml" "$TMP/list" || fail "the package does not hold the dependency $dn $dv"
  meta="$TMP/x/$name/charts/$dn/Chart.yaml"
  [ "$(yq '.name' "$meta")" = "$dn" ] || fail "the package holds the chart $(yq '.name' "$meta") as the dependency $dn"
  [ "$(yq '.version' "$meta")" = "$dv" ] || fail "the package holds $dn $(yq '.version' "$meta"), Chart.yaml names $dv"
  echo "  $dn $dv is in the package"
  i=$((i + 1))
done
echo "  PASS"

echo "[subchart-in-tree] Case 4: the package renders the keycloak StatefulSet"
if ! helm template smoke-kc "$pkg" > "$TMP/render.yaml" 2> "$TMP/render.err"; then
  cat "$TMP/render.err" >&2
  fail "helm template of the package failed"
fi
yq 'select(.kind == "StatefulSet") | .metadata.name' "$TMP/render.yaml" > "$TMP/sts"
grep -Fqx "smoke-kc-keycloak" "$TMP/sts" || { cat "$TMP/sts" >&2; fail "the render holds no StatefulSet smoke-kc-keycloak"; }
echo "  PASS"

echo "[subchart-in-tree] all cases passed"
