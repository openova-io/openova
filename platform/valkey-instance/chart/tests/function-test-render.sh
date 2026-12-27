#!/usr/bin/env bash
# bp-valkey-instance: the function test is well formed (docs/RUNBOOKS.md 4.5)
# and its script gives the right verdict. The script runs here against a
# stand-in for valkey-cli; the server itself is asked on a Sovereign.
# Usage: bash chart/tests/function-test-render.sh [chart dir]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL $1" >&2; exit 1; }

[ -d "$CHART_DIR/charts" ] || helm dependency build "$CHART_DIR" >/dev/null

python3 "$REPO/scripts/check-function-test.py" --self-test > /dev/null || fail "the checker's own test"
helm template vk "$CHART_DIR" --namespace org > "$TMP/render.yaml"
python3 "$REPO/scripts/check-function-test.py" --chart bp-valkey-instance --release vk < "$TMP/render.yaml" || fail "the form of the function test"

# test_script <render> <out>: the script of the function test.
test_script() {
  yq 'select(.kind == "Job" and .metadata.labels."catalyst.openova.io/function-test" == "true") | .spec.template.spec.containers[0].command[2]' "$1" > "$2"
  [ -s "$2" ] || fail "no script in the function test of $1"
}
test_script "$TMP/render.yaml" "$TMP/script.sh"
helm template vk "$CHART_DIR" --namespace org --set functionTest.timeoutSeconds=62 > "$TMP/short.yaml"
test_script "$TMP/short.yaml" "$TMP/short.sh"

# A stand-in for valkey-cli: it takes the password on standard input only.
mkdir -p "$TMP/bin"
printf 'stand-in' > "$TMP/password"
cat > "$TMP/bin/valkey-cli" <<'EOF'
#!/bin/sh
shift 4
if [ "${1:-}" = "--askpass" ]; then
  shift
  [ "$(cat)" = "stand-in" ] || { echo "WRONGPASS"; exit 1; }
elif [ "${OPEN_DOOR:-}" != "yes" ]; then
  echo "NOAUTH Authentication required."
  exit 0
fi
[ "${DOWN:-}" != "yes" ] || { echo "Could not connect"; exit 1; }
case "$1" in
  PING) echo PONG ;;
  SET) echo "${SET_ANSWER:-OK}" ;;
  GET) echo "${GET_ANSWER:-works}" ;;
  DEL) echo 1 ;;
esac
EOF
printf '#!/bin/sh\nexec /bin/sleep 1\n' > "$TMP/bin/sleep"
chmod +x "$TMP/bin/valkey-cli" "$TMP/bin/sleep"

# verdict <pass|fail> <words of the last line> <script> [VAR=value ...]
verdict() {
  local want="$1" words="$2" script="$3" code=0 last
  shift 3
  env PATH="$TMP/bin:$PATH" VALKEY_HOST=vk-valkey CREDENTIAL_FILE="$TMP/password" "$@" sh "$script" > "$TMP/out" 2>&1 || code=$?
  case "$want:$code" in
    pass:0 | fail:1) ;;
    *) fail "wanted $want, exit $code: $(cat "$TMP/out")" ;;
  esac
  last="$(tail -1 "$TMP/out")"
  grep -q "^FUNCTION-TEST $want bp-valkey-instance .*$words" <<< "$last" || fail "last line: $last"
  echo "PASS verdict '$want' with '$words'"
}
verdict pass "without the password was refused" "$TMP/script.sh"
verdict fail "without the password was not refused" "$TMP/script.sh" OPEN_DOOR=yes
verdict fail "SET was not accepted: OOM" "$TMP/script.sh" "SET_ANSWER=OOM command not allowed"
verdict fail "GET did not return" "$TMP/script.sh" GET_ANSWER=other
verdict fail "no signed-in answer from vk-valkey within 2 s" "$TMP/short.sh" DOWN=yes
