#!/usr/bin/env bash
# bp-gateway-api re-vendor helper.
#
# Pulls a fresh `experimental-install.yaml` from the upstream
# kubernetes-sigs/gateway-api release tagged at the version recorded in
# `Chart.yaml`'s `catalyst.openova.io/upstream-gateway-api-version`
# annotation, splits it into per-CRD template files, and injects
# `helm.sh/resource-policy: keep` into each CRD's metadata.annotations
# block. It also keeps the bundle's safe-upgrades ValidatingAdmissionPolicy
# and its binding, verbatim and without keep, in
# templates/safe-upgrades-policy.yaml.
#
# Usage:
#   1. Edit Chart.yaml: bump `version:` and the
#      `catalyst.openova.io/upstream-gateway-api-version` annotation to
#      the new upstream tag (e.g. v1.3.0).
#   2. From the repo root: `bash platform/gateway-api/chart/scripts/regenerate.sh`
#      (GATEWAY_API_BUNDLE=<file> reads a bundle already downloaded instead)
#   3. Inspect the diff under platform/gateway-api/chart/templates/ and
#      commit alongside the version bump.
#
# This is a developer tool, NOT a chart integration test — the CI gate is
# tests/crd-render.sh.

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
chart_yaml="$CHART_DIR/Chart.yaml"
templates_dir="$CHART_DIR/templates"

if [ ! -f "$chart_yaml" ]; then
  echo "::error::Chart.yaml not found at $chart_yaml"
  exit 1
fi

upstream_ver="$(awk -F'"' '/catalyst.openova.io\/upstream-gateway-api-version:/ {print $2}' "$chart_yaml")"
if [ -z "$upstream_ver" ]; then
  echo "::error::Could not read catalyst.openova.io/upstream-gateway-api-version from $chart_yaml"
  exit 1
fi

tmp=$(mktemp)
if [ -n "${GATEWAY_API_BUNDLE:-}" ]; then
  cp "$GATEWAY_API_BUNDLE" "$tmp"
else
  url="https://github.com/kubernetes-sigs/gateway-api/releases/download/${upstream_ver}/experimental-install.yaml"
  echo "Pulling $url"
  curl -sLf "$url" -o "$tmp"
fi
echo "  → $(wc -l < "$tmp") lines"

python3 - "$tmp" "$templates_dir" <<'PYEOF'
import re, sys
src_path, out_dir = sys.argv[1], sys.argv[2]
src = open(src_path).read()
docs = re.split(r'\n---\n', src)

# Dynamic per-CRD file naming: every CRD in the experimental bundle lands
# as <plural>.yaml. The EXPERIMENTAL channel is REQUIRED (not standard):
# cilium checks for tlsroutes.gateway.networking.k8s.io at operator
# startup and disables its gateway controller when absent.

header = '''{{/*
  Vendored from kubernetes-sigs/gateway-api {{ index .Chart.Annotations "catalyst.openova.io/upstream-gateway-api-version" }}
  experimental-install.yaml. Do NOT hand-edit annotations / spec — re-vendor
  via the script in scripts/regenerate.sh when bumping the upstream version
  (also bump catalyst.openova.io/upstream-gateway-api-version in Chart.yaml).

  helm.sh/resource-policy: keep is added under metadata.annotations so a
  Helm uninstall does NOT delete the CRD. Gateway API CRDs are foundational
  cluster-scoped infrastructure; deleting them on uninstall would break
  every HTTPRoute on the cluster simultaneously.
*/}}
'''

written = []
for d in docs:
    if 'kind: CustomResourceDefinition' not in d:
        continue
    m = re.search(r'^  name: (\S+)', d, re.MULTILINE)
    if not m:
        continue
    name = m.group(1)
    suffix = name.split('.', 1)[0]
    out = re.sub(
        r'^(  annotations:\n)',
        r'\1    helm.sh/resource-policy: keep\n',
        d, count=1, flags=re.MULTILINE,
    ).strip() + '\n'
    target = f"{out_dir}/{suffix}.yaml"
    with open(target, 'w') as f:
        f.write(header)
        f.write(out)
    written.append(target)

print("\n".join(f"  ✓ {t}" for t in written))
PYEOF

# The safe-upgrades policy and binding: the two documents of their kinds,
# verbatim, with the bundle's leading comment lines and blank lines dropped.
policy="$templates_dir/safe-upgrades-policy.yaml"
{
  cat <<'HDR'
{{/*
  Vendored from kubernetes-sigs/gateway-api {{ index .Chart.Annotations "catalyst.openova.io/upstream-gateway-api-version" }}
  experimental-install.yaml (config/crd/experimental/
  gateway.networking.k8s.io_vap_safeupgrades.yaml). Do NOT hand-edit:
  scripts/regenerate.sh writes this file together with the definitions.

  The policy denies a CREATE or UPDATE of a gateway.networking.k8s.io
  definition whose bundle-version is not v0.0.0-dev or v1.5 and later, and
  an experimental definition put over a standard one. Once this release is
  installed, applying an older bundle (v1.0 to v1.4) is denied: move the
  definitions forward by bumping this chart.

  No helm.sh/resource-policy: keep, unlike the definitions: an uninstall of
  this release removes the policy with it, so no guard is left that no
  release owns. Helm installs CustomResourceDefinition before kinds it does
  not order, so this release's definitions are applied before the policy
  that judges them; tests/crd-render.sh asserts that order.
*/}}
HDR
  awk 'BEGIN { RS = "\n---\n" }
    /(^|\n)kind: ValidatingAdmissionPolicy(Binding)?\n/ {
      sub(/^(\n|#[^\n]*\n)*/, "")
      sub(/\n+$/, "")
      printf "%s%s\n", (n++ ? "---\n" : ""), $0
    }
    END { if (n != 2) { print "expected the policy and its binding, found " n + 0 " documents" > "/dev/stderr"; exit 1 } }' "$tmp"
} > "$policy"
echo "  ✓ $policy"

rm -f "$tmp"
echo "Re-vendor complete. Inspect with: git diff $templates_dir/"
