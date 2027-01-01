#!/usr/bin/env bash
# Render check of the function test of bp-cinova (templates/tests/function-test.yaml).
# The contract is docs/RUNBOOKS.md section 4.5; scripts/check-function-test.py checks it. The script
# of the Job then runs here against stubs of wget and date: it must pass only when both
# calls answer with a token, the second one sends the token of the first and an unknown token is refused; it
# never prints a token, and fails when /readyz or /healthz stays silent.
set -euo pipefail
CHART="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$CHART/../../../scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
[ -f "$CHART/charts/secrets-lib-0.1.0.tgz" ] || (cd "$CHART" && helm dependency build >/dev/null)

helm template cinova "$CHART" -f "$CHART/ci/nodeport-render-values.yaml" >"$TMP/on.yaml"
python3 "$CHECK" --chart bp-cinova --release cinova <"$TMP/on.yaml"
helm template cinova "$CHART" >"$TMP/off.yaml"
python3 "$CHECK" --chart bp-cinova --release cinova --absent <"$TMP/off.yaml"

yq ea 'select(.kind == "Job" and .metadata.name == "cinova-function-test") | .spec.template.spec.containers[0].args[0]' "$TMP/on.yaml" >"$TMP/test.sh"
mkdir "$TMP/bin"
printf '#!/bin/sh\ncase "$*" in\n*readyz*) exit "$READY";;\n*healthz*) exit "$HEALTH";;\n*function-test*/auth/anonymous) printf "%%s" "$ANSWER";;\n*first.token*/auth/refresh) printf "%%s" "$AGAIN";;\n*nobody*/auth/refresh) printf "%%s" "$UNKNOWN";;\nesac\n' >"$TMP/bin/wget"
# Every call of the clock is 100 seconds later, so the wait of 240 seconds ends after three looks.
printf '#!/bin/sh\necho x >>"%s/clock"\necho $(($(wc -l <"%s/clock") * 100))\n' "$TMP" "$TMP" >"$TMP/bin/date"
printf '#!/bin/sh\n' >"$TMP/bin/sleep"
chmod +x "$TMP/bin/wget" "$TMP/bin/date" "$TMP/bin/sleep"
run() { rm -f "$TMP/clock"; code=0; out="$(PATH="$TMP/bin:$PATH" READY="$1" HEALTH="${HEALTH:-0}" ANSWER="$2" AGAIN="$3" UNKNOWN="${UNKNOWN:-}" sh -uc "$(cat "$TMP/test.sh")")" || code=$?; }

first='{"access_token":"abc.def","refresh_token":"first.token","anonymous":true}'
run 0 "$first" '{"access_token":"ghi.jkl","refresh_token":"second.token","anonymous":true}'
[ "$code $out" = "0 FUNCTION-TEST pass bp-cinova the stores answer, a sign-in was written and read back, and an unknown one was refused" ] || fail "a good answer gave exit $code: $out"
for answer in '' '{"refresh_token":""}' '{"error":"internal_error"}'; do
  run 0 "$answer" "$first"
  [ "$code $out" = "1 FUNCTION-TEST fail bp-cinova the anonymous sign-in gave no token" ] || fail "answer '$answer' gave exit $code: $out"
  run 0 "$first" "$answer"
  [ "$code $out" = "1 FUNCTION-TEST fail bp-cinova the stored sign-in was not found again" ] || fail "second answer '$answer' gave exit $code: $out"
done
UNKNOWN="$first" run 0 "$first" "$first"
[ "$code $out" = "1 FUNCTION-TEST fail bp-cinova a token that nobody was given was taken as a sign-in" ] || fail "an API that takes any token gave exit $code: $out"
HEALTH=1 run 0 "$first" "$first"
[ "$code $out" = "1 FUNCTION-TEST fail bp-cinova /healthz did not answer 200" ] || fail "a silent /healthz gave exit $code: $out"
run 1 '' ''
[ "$code $out" = "1 FUNCTION-TEST fail bp-cinova /readyz did not answer 200 within 240 seconds" ] || fail "a silent /readyz gave exit $code: $out"
# The wait follows the test timeout of the release and ends 60 seconds before it.
helm template cinova "$CHART" -f "$CHART/ci/nodeport-render-values.yaml" --set functionTest.timeoutSeconds=600 >"$TMP/long.yaml"
grep -q "within 540 seconds" "$TMP/long.yaml" || fail "the wait does not follow functionTest.timeoutSeconds"
echo "function-test-render: all cases passed"
