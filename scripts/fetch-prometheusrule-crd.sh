#!/bin/sh
# fetch-prometheusrule-crd.sh - write the CRD prometheusrules.monitoring.coreos.com into the
# folder of the platform's objectives (FND-205; ADR-0035 O9).
#
# The Flux Kustomization sovereign-observability applies
# clusters/_template/sovereign-region/observability/ in every region: the objectives, each a
# PrometheusRule, and this CRD. kustomize-controller applies a CRD of a Kustomization first and
# waits until it is established before it applies the objects of its kind (ApplyAllStaged of
# fluxcd/pkg/ssa), so one Kustomization holds both.
#
# The file is the prometheus-operator project's own, at the release RELEASE below, checked
# against SHA256; it is never typed by hand. The project publishes this CRD twice, generated
# from one source: as YAML under example/prometheus-operator-crd/ and as JSON under
# jsonnet/prometheus-operator/. This script takes the JSON one, so that the acceptance suite
# reads it with the Go standard library, as it reads the objectives beside it
# (tests/acceptance/sovereign/internal/suite/check_observability_objectives_test.go). The script
# writes a few comment lines and then the downloaded bytes unchanged, so the body of the file
# still has the checksum SHA256; that test proves it.
#
# Usage (from the repository root):
#   sh scripts/fetch-prometheusrule-crd.sh           download, check, write the file
#   sh scripts/fetch-prometheusrule-crd.sh --check   download, check, compare with the file
# To move to another release: set RELEASE and SHA256 together, run the script, commit both.
#
# Exit codes: 0 written, or the file is current; 1 the checksum differs, or (--check) the file
# differs from what the release gives; 2 the download failed, or the arguments are wrong.
set -eu

RELEASE=v0.95.2
SHA256=ed1f4c2a6e88f39a1bd56335ffd7d14c8d41ef65d808cdab09840bfc5cd2ef78
UPSTREAM=prometheus-operator/prometheus-operator
FILE=jsonnet/prometheus-operator/prometheusrules-crd.json
OUT=clusters/_template/sovereign-region/observability/crds/prometheusrules.yaml

mode="write"
case "${1:-}" in
  "") ;;
  --check) mode="check" ;;
  *) echo "usage: sh scripts/fetch-prometheusrule-crd.sh [--check]" >&2; exit 2 ;;
esac

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

curl -sSfL --retry 3 -o "$tmp/crd.json" "https://raw.githubusercontent.com/$UPSTREAM/$RELEASE/$FILE" || {
  echo "fetch-prometheusrule-crd: the download of $FILE at $RELEASE failed" >&2
  exit 2
}
got=$(sha256sum "$tmp/crd.json" | cut -d' ' -f1)
if [ "$got" != "$SHA256" ]; then
  echo "fetch-prometheusrule-crd: $FILE at $RELEASE has the checksum $got, want $SHA256" >&2
  exit 1
fi

{
  echo "# The CRD prometheusrules.monitoring.coreos.com of the prometheus-operator project:"
  echo "# release $RELEASE, file $FILE, sha256 $SHA256."
  echo "# Written by scripts/fetch-prometheusrule-crd.sh; do not edit it, run the script."
  echo "# The Kustomization sovereign-observability applies it before the objectives of the"
  echo "# folder above (FND-205). Below these comment lines the file is JSON."
  cat "$tmp/crd.json"
} > "$tmp/out.yaml"

if [ "$mode" = check ]; then
  if cmp -s "$tmp/out.yaml" "$OUT"; then
    echo "fetch-prometheusrule-crd: $OUT is current ($RELEASE)"
    exit 0
  fi
  echo "fetch-prometheusrule-crd: $OUT differs from what $RELEASE gives; run sh scripts/fetch-prometheusrule-crd.sh" >&2
  exit 1
fi
mkdir -p "$(dirname "$OUT")"
cp "$tmp/out.yaml" "$OUT"
echo "fetch-prometheusrule-crd: wrote $OUT ($RELEASE)"
