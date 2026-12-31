#!/usr/bin/env bash
# The platform's instance renders as it did before the chart learned the
# instance of a product (SVC-372, ADR-0041): the default render equals
# tests/testdata/platform.yaml, byte for byte, but for the chart's own version,
# which each release raises, and the host of the image registry, which the file
# holds as REGISTRY: it is nats.container.image.registry of values.yaml.
#
# A change of the platform's instance that is meant changes the lines of that
# file that the diff below shows, in the same pull request.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

registry="$(yq '.nats.container.image.registry' values.yaml)"
[ -n "$registry" ] && [ "$registry" != null ] || { echo "FAIL: values.yaml names no nats.container.image.registry" >&2; exit 1; }
comparable() { sed -E -e 's#(catalyst\.openova\.io/blueprint-version: ).*#\1"-"#' -e "s#${registry//./\\.}/#REGISTRY/#" "$1"; }

helm template nats-jetstream . --namespace nats-system > "$TMP/now.yaml"
comparable "$TMP/now.yaml" > "$TMP/now"
comparable tests/testdata/platform.yaml > "$TMP/saved"
[ "$(grep -c '^kind: ' "$TMP/saved")" -gt 10 ] || { echo "FAIL: tests/testdata/platform.yaml holds no render" >&2; exit 1; }
if ! diff -u "$TMP/saved" "$TMP/now"; then
  echo "FAIL: the render of the platform's instance changed (above: - saved, + now)" >&2
  exit 1
fi
echo "PASS: the platform's instance renders as saved"
