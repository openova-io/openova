#!/usr/bin/env bash
# bp-k8s-ws-proxy helm-render smoke test (EPIC-4 K1, #1099).
#
# Verifies:
#   - default-OFF renders 0 resources
#   - empty image.tag fails fast
#   - full-ON without cert-manager renders DaemonSet + Service +
#     ServiceAccount + ClusterRole + ClusterRoleBinding = 5 resources,
#     and nothing else (no bootstrap Job, no Role, no RoleBinding)
#   - full-ON with cert-manager.io/v1 adds 2 Issuers + 4 Certificates = 11
#   - the workload name is `k8s-ws-proxy` whatever the release name

set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"

if [[ ! -d charts ]] || [[ -z "$(ls -A charts 2>/dev/null)" ]]; then
  helm dependency update >/dev/null 2>&1 || {
    echo "WARNING: helm dependency update failed; skipping"
    exit 0
  }
fi

# 1. Default-OFF
off="$(helm template bp-k8s-ws-proxy . | grep -cE '^kind:' || true)"
if [[ "$off" != "0" ]]; then
  echo "FAIL: default-OFF rendered $off resources, want 0"
  exit 1
fi
echo "PASS: default-OFF = 0 resources"

# 2. Fail-fast on empty image tag (operator-override path).
#    qa-loop iter-7 Fix #39 follow-up: build-k8s-ws-proxy.yaml's promote
#    job auto-bumps values.yaml `image.tag` to a real SHA on every push,
#    so testing the fail-fast contract requires explicitly clearing the
#    tag with --set. Without the explicit clear, the test stops
#    exercising the contract once any build commit lands. The contract
#    itself (empty tag → render fail per _helpers.tpl) is unchanged.
if helm template bp-k8s-ws-proxy . \
    --set k8sWsProxy.enabled=true \
    --set k8sWsProxy.image.tag= \
    >/dev/null 2>"$TMP/err"; then
  echo "FAIL: empty tag did not abort render"
  exit 1
fi
if ! grep -q 'image.tag is empty' "$TMP/err"; then
  echo "FAIL: error did not mention 'image.tag is empty'"
  cat "$TMP/err"
  exit 1
fi
echo "PASS: empty image.tag fails fast"

# 3. Full-ON without cert-manager: exactly the five workload objects.
on_render="$TMP/on.yaml"
helm template bp-k8s-ws-proxy . \
  --set k8sWsProxy.enabled=true \
  --set k8sWsProxy.image.tag=abc1234 > "$on_render"
kinds="$(grep -E '^kind:' "$on_render" | sort | tr '\n' ' ')"
want="kind: ClusterRole kind: ClusterRoleBinding kind: DaemonSet kind: Service kind: ServiceAccount "
if [[ "$kinds" != "$want" ]]; then
  echo "FAIL: full-ON rendered [$kinds], want [$want]"
  exit 1
fi
echo "PASS: full-ON = 5 resources (no bootstrap Job, no Role)"

# 3a. Full-ON with cert-manager: the five plus 2 Issuers + 4 Certificates.
tls_render="$TMP/tls.yaml"
helm template bp-k8s-ws-proxy . \
  --api-versions cert-manager.io/v1 \
  --set k8sWsProxy.enabled=true \
  --set k8sWsProxy.image.tag=abc1234 > "$tls_render"
tls_total="$(grep -cE '^kind:' "$tls_render" || true)"
issuers="$(grep -cE '^kind: Issuer$' "$tls_render" || true)"
certs="$(grep -cE '^kind: Certificate$' "$tls_render" || true)"
if [[ "$tls_total" != "11" || "$issuers" != "2" || "$certs" != "4" ]]; then
  echo "FAIL: TLS render total=$tls_total issuers=$issuers certificates=$certs, want 11/2/4"
  grep -E '^kind:' "$tls_render"
  exit 1
fi
echo "PASS: full-ON with cert-manager = 11 resources (2 Issuers, 4 Certificates)"

# 4. Canonical workload name. Per qa-loop iter-7 Fix #39, the test
#    matrix (TC-236, TC-237) and the catalyst-api shells/issue handler
#    address the DaemonSet + Service by `k8s-ws-proxy` regardless of
#    release name. Even when invoked with --release-name=ws-proxy-test
#    the resources MUST keep the canonical name.
helm template ws-proxy-test . \
  --set k8sWsProxy.enabled=true \
  --set k8sWsProxy.image.tag=abc1234 > "$TMP/release-renamed.yaml"
required_names=(
  "name: k8s-ws-proxy"
)
for n in "${required_names[@]}"; do
  if ! grep -qE "^  ${n}\$" "$TMP/release-renamed.yaml"; then
    echo "FAIL: canonical name '${n}' missing under release ws-proxy-test"
    grep -E '^  name:' "$TMP/release-renamed.yaml" | sort -u
    exit 1
  fi
done
# Belt-and-suspenders: at least 4 resources MUST carry the canonical
# name (DaemonSet + Service + ClusterRole + ClusterRoleBinding;
# ServiceAccount may use it too — count >= 4).
canonical_count="$(grep -cE '^  name: k8s-ws-proxy$' "$TMP/release-renamed.yaml" || true)"
if [[ "$canonical_count" -lt 4 ]]; then
  echo "FAIL: only $canonical_count resources named 'k8s-ws-proxy', want >= 4"
  grep -E '^  name:' "$TMP/release-renamed.yaml"
  exit 1
fi
echo "PASS: canonical workload name 'k8s-ws-proxy' on $canonical_count resources (release-name-independent)"

echo "All render tests passed."
