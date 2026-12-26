#!/usr/bin/env bash
# Wait until the chargeback server a CI job started serves, and prove that the
# answers come from that server.
#
#   own-server.sh <base url> <container> <forward-auth header> <operator address>
#
# The job gives its own server a random operator address (OPERATOR_EMAILS) and a
# trusted forward-auth header. No other server knows that address, so only the
# job's own server answers GET /api/v1/auth/me with it. Before this check, a job
# whose server could not bind its port took the answers of the program that held
# the port, and its 404 read like a fault of the image.
set -euo pipefail

[ "$#" -eq 4 ] || { echo "usage: own-server.sh <base url> <container> <header> <operator>" >&2; exit 2; }
base="$1" container="$2" header="$3" operator="$4"

fail() {
  echo "FAIL: $1"
  echo "--- log of $container (last 100 lines)"
  docker logs --tail 100 "$container" 2>&1 || true
  exit 1
}

alive() { [ "$(docker inspect -f '{{.State.Running}}' "$container" 2>/dev/null)" = "true" ]; }

served=false
for _ in $(seq 1 40); do
  alive || fail "the server this job started ($container) is not running"
  if curl -fsS "$base/healthz" >/dev/null 2>&1; then served=true; break; fi
  sleep 2
done
[ "$served" = true ] || fail "the server this job started ($container) never served $base/healthz"

answer="$(curl -sS -w '\n%{http_code}' -H "$header: $operator" "$base/api/v1/auth/me")" || fail "$base/api/v1/auth/me did not answer"
code="${answer##*$'\n'}"
if [ "$code" != "200" ] || ! grep -qF "\"$operator\"" <<<"$answer"; then
  fail "$base is answered by a server this job did not start: /api/v1/auth/me returned HTTP $code and does not know the operator address given only to $container"
fi
echo "own server OK: $base is $container"
