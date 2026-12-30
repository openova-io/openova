#!/usr/bin/env bash
# Render check of the function test of bp-fingate-sandbox (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it. The test
# itself is the fingate image's fingate-ledger-conformance (products/fingate/cmd), whose own Go
# tests judge its pass and fail lines; here the Pod must run it against this release's ledger,
# trusting it through the issuing CA and the Service's name, with the kit's fixture and both lines.
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm, yq and python3 with
# PyYAML (the checker).
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
TEST=templates/tests/function-test.yaml
CI="$CHART_DIR/ci/render-values.yaml"

python3 "$CHECK" --self-test > "$TMP/self-test.txt" || { cat "$TMP/self-test.txt" >&2; fail "check-function-test.py --self-test failed"; }

echo "[function-test] Case 1: the published chart carries the test"
helm template fingate-sandbox "$CHART_DIR" -n org-acme -f "$CI" > "$TMP/on.yaml"
python3 "$CHECK" --chart bp-fingate-sandbox --release fingate-sandbox < "$TMP/on.yaml"
helm template fingate-sandbox "$CHART_DIR" -n org-acme -f "$CI" --show-only "$TEST" > "$TMP/test.yaml"
[ "$(yq '(.spec.template.spec.containers[0].command | join(" ")) + " " + (.spec.template.spec.containers[0].args | join(" "))' "$TMP/test.yaml")" = "/fingate-ledger-conformance --target=fingate-sandbox.org-acme.svc:8443 --server-name=fingate-sandbox.org-acme.svc --ca-file=/tls/ca.crt --fixture=/fixtures/kit.json --timeout=240s --pass-line=FUNCTION-TEST pass bp-fingate-sandbox  --fail-line=FUNCTION-TEST fail bp-fingate-sandbox " ] \
  || fail "the test does not run the conformance kit against this release's ledger through the issuing CA with both lines"
[ "$(yq '([.spec.template.spec.containers[0].volumeMounts[] | .name + "=" + .mountPath + ":" + (.readOnly | tostring)] | join(" ")) + " " +.spec.template.spec.volumes[0].csi.volumeAttributes.secretProviderClass' "$TMP/test.yaml")" = "tls=/tls:true fingate-sandbox-tls" ] \
  || fail "the test does not mount the serving certificate's volume read-only"
[ "$(yq '.spec.template.spec.serviceAccountName + " " + (.spec.template.spec.automountServiceAccountToken | tostring)' "$TMP/test.yaml")" = "fingate-ledger false" ] \
  || fail "the test does not run as the ledger's ServiceAccount without an API token"
[ "$(yq '.spec.template.metadata.labels."app.kubernetes.io/component"' "$TMP/test.yaml")" = "function-test" ] || fail "the Service would select the test Pod"

echo "[function-test] Case 2: the source tree (image tag empty), no test"
helm template fingate-sandbox "$CHART_DIR" -n org-acme > "$TMP/off.yaml"
python3 "$CHECK" --chart bp-fingate-sandbox --release fingate-sandbox --absent < "$TMP/off.yaml"

echo "function-test-render: all cases passed"
