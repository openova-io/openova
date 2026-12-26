#!/usr/bin/env bash
# bp-external-secrets observability-toggle integration test (issue #182).
#
# Verifies the Catalyst rule from docs/BLUEPRINT-AUTHORING.md §11.2
# (Observability toggles must default false): a fresh-Sovereign install
# of bp-external-secrets must NOT render `monitoring.coreos.com/v1`
# ServiceMonitor by default — those CRDs ship with kube-prometheus-stack
# which depends on the bootstrap-kit (circular dependency on a fresh
# Sovereign).
#
# Usage: bash tests/observability-toggle.sh [CHART_DIR]

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"
# See bp-cilium tests/observability-toggle.sh for rationale: skip helm
# dep build when charts/ is already vendored (CI populates it before
# this step runs, and re-running on CI without `helm repo add` fails).
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

echo "[observability-toggle] Case 1: default render produces no ServiceMonitor"
helm template smoke-eso . > "$TMP/default.yaml"
if grep -q "monitoring.coreos.com" "$TMP/default.yaml"; then
  echo "FAIL: default render of bp-external-secrets contains monitoring.coreos.com references." >&2
  echo "      docs/BLUEPRINT-AUTHORING.md §11.2 forbids this — observability toggles must default false." >&2
  grep -n "monitoring.coreos.com" "$TMP/default.yaml" | sed -n '1,5p' >&2
  exit 1
fi
if grep -q "kind: ServiceMonitor" "$TMP/default.yaml"; then
  echo "FAIL: default render of bp-external-secrets contains kind: ServiceMonitor." >&2
  exit 1
fi
# The upstream template renders only where the cluster serves the kind, so
# the default must also stay off on a cluster that serves ServiceMonitor.
helm template smoke-eso . \
    --api-versions "monitoring.coreos.com/v1" \
    --api-versions "monitoring.coreos.com/v1/ServiceMonitor" > "$TMP/default-cap.yaml"
if grep -q "kind: ServiceMonitor" "$TMP/default-cap.yaml"; then
  echo "FAIL: default render on a cluster that serves ServiceMonitor contains kind: ServiceMonitor." >&2
  exit 1
fi
echo "  PASS"

echo "[observability-toggle] Case 2: opt-in (serviceMonitor.enabled=true) renders cleanly"
# Upstream ESO chart gates the ServiceMonitor template behind the
# kind-qualified capability `monitoring.coreos.com/v1/ServiceMonitor`
# (2.x; 0.16 checked the group version alone), so we must pass
# --api-versions on this opt-in render to simulate a cluster on which
# kube-prometheus-stack has installed the CRD. Without --api-versions
# the template is skipped (as it correctly is on a fresh Sovereign).
if ! helm template smoke-eso . \
    --set "external-secrets.serviceMonitor.enabled=true" \
    --api-versions "monitoring.coreos.com/v1" \
    --api-versions "monitoring.coreos.com/v1/ServiceMonitor" \
    > "$TMP/optin.yaml" 2> "$TMP/optin.err"; then
  echo "FAIL: opt-in render failed:" >&2
  cat "$TMP/optin.err" >&2
  exit 1
fi
sm_count="$(grep -c "^kind: ServiceMonitor$" "$TMP/optin.yaml" || true)"
if [ "$sm_count" -ne 3 ]; then
  echo "FAIL: opt-in render produced ${sm_count} ServiceMonitors, not 3 (controller, webhook, cert controller) — the toggle is broken." >&2
  exit 1
fi
# Without the kind the opt-in must render none (renderMode skipIfMissing).
helm template smoke-eso . \
    --set "external-secrets.serviceMonitor.enabled=true" > "$TMP/optin-nocap.yaml"
if grep -q "kind: ServiceMonitor" "$TMP/optin-nocap.yaml"; then
  echo "FAIL: opt-in render on a cluster without ServiceMonitor still contains kind: ServiceMonitor." >&2
  exit 1
fi
echo "  PASS"

echo "[observability-toggle] Case 3: explicit serviceMonitor.enabled=false renders cleanly"
if ! helm template smoke-eso . \
    --set "external-secrets.serviceMonitor.enabled=false" \
    > "$TMP/off.yaml" 2> "$TMP/off.err"; then
  echo "FAIL: explicit-off render failed:" >&2
  cat "$TMP/off.err" >&2
  exit 1
fi
if grep -q "monitoring.coreos.com" "$TMP/off.yaml"; then
  echo "FAIL: explicit-off render still contains monitoring.coreos.com references." >&2
  exit 1
fi
echo "  PASS"

# ── Case 4: ClusterSecretStore CR is NOT in the controller chart (issue #331) ──
echo "[observability-toggle] Case 4: controller chart renders ZERO ClusterSecretStore CRs (split into bp-external-secrets-stores per #331)"
# As of bp-external-secrets@1.1.0 the default ClusterSecretStore CR moved
# into the sister chart bp-external-secrets-stores (see Chart.yaml). The
# controller chart must NOT render any ClusterSecretStore CR — only the
# upstream subchart's CRD definition (which appears as `kind: ClusterSecretStore`
# inside the CRD's `spec.names.kind:` field at non-zero indent — that is
# a CRD definition, not a CR).
if grep -qE "^kind: ClusterSecretStore$" "$TMP/default.yaml"; then
  echo "FAIL: controller chart still renders a ClusterSecretStore CR (top-level kind:)." >&2
  echo "      The CR must live in platform/external-secrets-stores/chart/ per #331." >&2
  exit 1
fi
echo "  PASS"

echo "[observability-toggle] All bp-external-secrets observability-toggle gates green."
