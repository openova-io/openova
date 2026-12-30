#!/usr/bin/env bash
# bp-kagent re-vendor helper.
#
# Pulls the upstream CRD charts kagent-crds and substrate-crds at the versions
# pinned below, writes each CustomResourceDefinition of their templates/ into
# files/crds/ under the same file name, unmodified but for one added line, the
# annotation `helm.sh/resource-policy: keep` as the first entry of the
# definition's top-level metadata.annotations block, and rewrites
# files/crds/SHA256SUMS. templates/crds.yaml renders the files and refuses one
# without that annotation; tests/render.sh checks the files against SHA256SUMS
# offline (`sha256sum -c`), so a definition edited by hand fails the tests.
#
# Usage:
#   1. Edit the versions below (and the versions named in Chart.yaml and the
#      README).
#   2. From the repo root: `bash platform/kagent/chart/scripts/regenerate.sh`
#      (helm must reach ghcr.io).
#   3. Inspect the diff under platform/kagent/chart/files/crds/ and commit it
#      with SHA256SUMS.
#
# This is a developer tool, NOT a chart integration test: the CI gate is
# tests/render.sh.

set -euo pipefail
export LC_ALL=C

KAGENT_CRDS_CHART="oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds"
KAGENT_CRDS_VERSION="1.0.1"
SUBSTRATE_CRDS_CHART="oci://ghcr.io/kagent-dev/substrate/helm/substrate-crds"
SUBSTRATE_CRDS_VERSION="1.0.0"

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
CRDS="$CHART_DIR/files/crds"
if [ ! -f "$CHART_DIR/Chart.yaml" ] || [ ! -d "$CRDS" ]; then
  echo "::error::no chart with files/crds/ at $CHART_DIR"
  exit 1
fi

W="$(mktemp -d)"
trap 'rm -rf "$W"' EXIT
mkdir "$W/out"

# vendor <chart> <version> <name>: pull the chart and write each of its
# definitions, with the annotation, into $W/out.
vendor() {
  local chart="$1" version="$2" name="$3" f base n
  helm pull "$chart" --version "$version" --untar --untardir "$W/$name"
  n=0
  for f in "$W/$name/$name/templates/"*.yaml; do
    base="$(basename "$f")"
    if ! grep -q '^kind: CustomResourceDefinition$' "$f"; then
      continue
    fi
    if grep -q '{{' "$f"; then
      echo "::error::$name $version: $base is a template, not a plain definition"
      exit 1
    fi
    if grep -q 'helm.sh/resource-policy' "$f"; then
      echo "::error::$name $version: $base already names helm.sh/resource-policy"
      exit 1
    fi
    if [ "$(grep -c '^metadata:$' "$f")" != 1 ]; then
      echo "::error::$name $version: $base must have exactly one top-level metadata"
      exit 1
    fi
    if [ -e "$W/out/$base" ]; then
      echo "::error::$name $version: $base is written by both charts"
      exit 1
    fi
    if ! awk '
      prev == "metadata:" && $0 == "  annotations:" {
        print; print "    helm.sh/resource-policy: keep"; prev = $0; n++; next
      }
      { print; prev = $0 }
      END { if (n != 1) exit 3 }
    ' "$f" > "$W/out/$base"; then
      echo "::error::$name $version: $base has no annotations block right under its top-level metadata"
      exit 1
    fi
    n=$((n + 1))
  done
  if [ "$n" = 0 ]; then
    echo "::error::$name $version: no CustomResourceDefinition in templates/"
    exit 1
  fi
  echo "  $name $version: $n definitions"
}

vendor "$KAGENT_CRDS_CHART" "$KAGENT_CRDS_VERSION" kagent-crds
vendor "$SUBSTRATE_CRDS_CHART" "$SUBSTRATE_CRDS_VERSION" substrate-crds

rm -f "$CRDS"/*.yaml "$CRDS/SHA256SUMS"
cp "$W/out/"*.yaml "$CRDS/"
(cd "$CRDS" && sha256sum -- *.yaml > SHA256SUMS)
echo "Re-vendor complete. Inspect with: git diff $CRDS/"
