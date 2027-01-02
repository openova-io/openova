#!/usr/bin/env bash
# The test Pod of the upstream chart of bp-vpa (`helm test`) runs an image that
# is built for linux/amd64 and linux/arm64, with the command that values.yaml
# writes below its pull policy (vertical-pod-autoscaler.tests.image).
#
#   1. The Pod has one container with the values' image, the pull policy
#      IfNotPresent, a shell command, requests and limits, and the two mounts.
#   2. The script, run as the kubelet hands it over against a stand-in curl,
#      passes when all four addresses answer 200, and fails when one does not
#      or when an address is missing.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`.
set -euo pipefail

cd "${1:-$(dirname "$0")/..}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then helm dependency build >/dev/null; fi

echo "[chart-test-pod] Case 1: the Pod"
helm template vpa . --namespace vpa > "$TMP/render.yaml"
yq 'select(.kind == "Pod" and .metadata.annotations."helm.sh/hook" == "test")' "$TMP/render.yaml" > "$TMP/pod.yaml"
p() { yq "$1" "$TMP/pod.yaml"; }
[ "$(p '.spec.containers | length')" = 1 ] || fail "the test Pod does not have one container"
want="$(yq 'explode(.) | ."vertical-pod-autoscaler".tests.image | .registry + "/" + .repository + ":" + .tag' values.yaml)"
[ "$(p '.spec.containers[0].image')" = "$want" ] || fail "the test Pod does not run $want"
[ "$(p '.spec.containers[0].imagePullPolicy')" = IfNotPresent ] || fail "the pull policy is not IfNotPresent alone: the chart writes the value in another way"
[ "$(p '.spec.containers[0].command | join(" ")')" = "/bin/sh -c" ] || fail "the test Pod has no shell command"
[ "$(p '.spec.containers[0].resources | (.requests | length) + (.limits | length)')" = 4 ] || fail "the test Pod has no requests and limits"
[ "$(p '[.spec.containers[0].volumeMounts[].mountPath] | join(" ")')" = "/tests /admission-controller-tls-secret" ] || fail "the test Pod does not mount the test file and the webhook's certificate"

echo "[chart-test-pod] Case 2: the script"
mkdir -p "$TMP/bin" "$TMP/tests"
yq 'select(.kind == "ConfigMap" and .metadata.annotations."helm.sh/hook" == "test") | .data."test_all.py"' "$TMP/render.yaml" > "$TMP/tests/test_all.py"
p '.spec.containers[0].args[0]' | sed "s#/tests/#$TMP/tests/#" > "$TMP/run.sh"
printf '#!/bin/sh\nfor url; do :; done\necho "$url" >> "$ASKED"\ncase "$url" in *"$DOWN"*) printf 503 ;; *) printf 200 ;; esac\n' > "$TMP/bin/curl"
chmod +x "$TMP/bin/curl"
run() { : > "$TMP/asked"; env PATH="$TMP/bin:$PATH" ASKED="$TMP/asked" DOWN="$1" sh "$TMP/run.sh" > "$TMP/out" 2>&1; }
run none || { cat "$TMP/out" >&2; fail "the script fails while every address answers 200"; }
[ "$(sort -u "$TMP/asked" | wc -l)" = 4 ] || fail "the script does not ask four addresses"
grep -q '^https://' "$TMP/asked" || fail "the script does not ask the webhook"
for down in webhook admission-controller-metrics recommender-metrics updater-metrics; do
  if run "$down"; then fail "the script passes while $down answers 503"; fi
done
sed -i '/recommender-metrics/d' "$TMP/tests/test_all.py"
if run none; then fail "the script passes with an address missing from test_all.py"; fi
echo "[chart-test-pod] OK"
