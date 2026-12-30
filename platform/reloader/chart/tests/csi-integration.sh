#!/usr/bin/env bash
# bp-reloader: the CSI integration is on (SEC-292).
#
# Keycloak, Harbor, Grafana and PowerDNS-Admin read their database login as
# files the Secrets Store CSI driver mounts from OpenBao, which rotates the
# login. Reloader rolls them on the annotation
# secretproviderclass.reloader.stakater.com/reload only when it watches the
# driver's SecretProviderClassPodStatus objects. With the values the kit
# gives (clusters/_template/bootstrap-kit/28-reloader.yaml) the render holds:
#   C1  the Reloader container runs with --enable-csi-integration=true;
#   C2  the ClusterRole of Reloader lets it list, get and watch
#       secretproviderclasspodstatuses and secretproviderclasses of
#       secrets-store.csi.x-k8s.io, and nothing more on that group;
#   C3  with reloader.enableCSIIntegration=false neither is rendered (the
#       two checks can fail).
#
# Usage: bash tests/csi-integration.sh [CHART_DIR]
# Needs: bash, helm, yq v4. No cluster.
export KUBECONFIG=/dev/null
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
KIT="$REPO/clusters/_template/bootstrap-kit/28-reloader.yaml"
SCRATCH="${TMPDIR:-/tmp}"
TMP="$(mktemp -d "$SCRATCH/reloader-csi.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fails=0
fail() { printf 'FAIL: %s\n' "$*"; fails=$((fails + 1)); }
pass() { printf 'ok   %s\n' "$*"; }

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  echo "FAIL: the chart's dependencies are not built: run bash scripts/helm-dep.sh build $CHART_DIR" >&2
  exit 1
fi
[ -f "$KIT" ] || { echo "FAIL: the kit slot $KIT is missing" >&2; exit 1; }
yq 'select(.kind == "HelmRelease") | .spec.values' "$KIT" > "$TMP/kit-values.yaml"

render() {
  if ! helm template reloader . --namespace reloader --skip-tests -f "$TMP/kit-values.yaml" "$@" > "$TMP/out.yaml" 2> "$TMP/err"; then
    echo "FAIL: the chart does not render: $(tail -3 "$TMP/err")" >&2
    exit 1
  fi
}

# args: the args of the reloader container; rule: the ClusterRole's rule on the CSI group.
args() { yq ea -o=json -I=0 '[select(.kind == "Deployment" and .metadata.name == "reloader-reloader") | .spec.template.spec.containers[] | select(.name == "reloader-reloader") | .args[]] | map(select(. == "--enable-csi-integration=true"))' "$TMP/out.yaml"; }
rule() { yq ea -o=json -I=0 '[select(.kind == "ClusterRole") | .rules[] | select(.apiGroups[] == "secrets-store.csi.x-k8s.io") | {"resources": (.resources | sort), "verbs": (.verbs | sort)}]' "$TMP/out.yaml"; }

render
[ "$(yq ea '[select(.kind == "Deployment" and .metadata.name == "reloader-reloader")] | length' "$TMP/out.yaml")" = "1" ] \
  || { echo "FAIL: the render holds no Deployment reloader-reloader: the test reads nothing" >&2; exit 1; }
if [ "$(args)" = '["--enable-csi-integration=true"]' ]; then
  pass "C1 the Reloader container runs with --enable-csi-integration=true"
else
  fail "C1 the Reloader container does not run with --enable-csi-integration=true (got $(args)): a rotated database login never rolls its workload"
fi
want='[{"resources":["secretproviderclasses","secretproviderclasspodstatuses"],"verbs":["get","list","watch"]}]'
if [ "$(rule)" = "$want" ]; then
  pass "C2 the ClusterRole lets Reloader list, get and watch the CSI objects, and nothing more on that group"
else
  fail "C2 the ClusterRole's rules on secrets-store.csi.x-k8s.io are $(rule), not $want"
fi

render --set reloader.reloader.enableCSIIntegration=false
if [ "$(args)" = "[]" ] && [ "$(rule)" = "[]" ]; then
  pass "C3 with the integration off neither the argument nor the rule is rendered"
else
  fail "C3 with reloader.reloader.enableCSIIntegration=false the render still holds $(args) and $(rule): C1 and C2 cannot fail"
fi

if [ "$fails" -ne 0 ]; then
  printf '%d check(s) failed: Reloader does not roll the workloads that mount a rotated login\n' "$fails"
  exit 1
fi
printf 'all checks passed\n'
