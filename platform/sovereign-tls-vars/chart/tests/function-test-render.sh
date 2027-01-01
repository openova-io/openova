#!/usr/bin/env bash
# Render check of the function test of bp-sovereign-tls-vars (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
TEST=templates/tests/function-test.yaml

python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }

cd "$CHART_DIR"

echo "[function-test] Case 1: with a Sovereign FQDN the test reads every key of the ConfigMap"
helm template sovereign-tls-vars . --namespace flux-system --set global.sovereignFQDN=t1.omani.works > "$TMP/fqdn.yaml"
sh "$CHART_DIR/../../../scripts/check-kube-access-rendered.sh" "$TMP/fqdn.yaml" || fail "the test hook runs kubectl before it sets up its API access through kube-access-lib"
python3 "$CHECK" --chart bp-sovereign-tls-vars --release sovereign-tls-vars < "$TMP/fqdn.yaml"
helm template sovereign-tls-vars . --namespace flux-system --set global.sovereignFQDN=t1.omani.works \
  --show-only templates/configmap.yaml > "$TMP/configmap.yaml"
keys="$(python3 -c 'import sys, yaml; d = yaml.safe_load(open(sys.argv[1])); print(" ".join(d["data"]))' "$TMP/configmap.yaml")"
grep -q -F "value: \"$keys\"" "$TMP/fqdn.yaml" || fail "the test does not read exactly the keys the ConfigMap declares ($keys)"
grep -q -F 'resourceNames: ["sovereign-tls-vars"]' "$TMP/fqdn.yaml" || fail "the test Role is not limited to the ConfigMap sovereign-tls-vars"
value() { yq ".data.$1" "$TMP/configmap.yaml"; }
for key in PARENT_DOMAINS_LISTENERS_YAML CONSOLE_LISTENERS_YAML SHARED_FRONT_CERTIFICATES CONSOLE_FRONT_CERTIFICATES; do
  grep -q "^\[{" <<<"$(value "$key")" || fail "the key $key of the rendered ConfigMap is not a list of objects"
done
for key in SHARED_FRONT_SERVER_NAMES CONSOLE_FRONT_SERVER_NAMES; do
  grep -q "^\[\"" <<<"$(value "$key")" || fail "the key $key of the rendered ConfigMap is no list of host names for the front"
done
grep -qx "80" <<<"$(value SHARED_GATEWAY_HTTP_PORT)" || fail "the rendered ConfigMap does not hold the shared HTTP port 80"
python3 -c 'import sys, yaml; d = yaml.safe_load(open(sys.argv[1])); sys.exit(0 if all(v.isdigit() if k == "SHARED_GATEWAY_HTTP_PORT" else v.startswith("[\"") if k.endswith("_FRONT_SERVER_NAMES") else v.startswith("[{") for k, v in d["data"].items()) else 1)' "$TMP/configmap.yaml" \
  || fail "the rendered ConfigMap holds a key that is neither a list of objects, the list of front host names nor the plain-HTTP port"

echo "[function-test] Case 2: no Sovereign FQDN renders no test"
helm template sovereign-tls-vars . --namespace flux-system > "$TMP/nofqdn.yaml"
python3 "$CHECK" --chart bp-sovereign-tls-vars --release sovereign-tls-vars --absent < "$TMP/nofqdn.yaml"

echo "function-test-render: all cases passed"
