#!/usr/bin/env bash
# The route reconciler signs its calls without giving the key to a program as an argument:
#   bash platform/huawei-cloud-controller/chart/tests/signing-key-not-in-arguments.sh <chart dir>
# The two digest functions are cut out of the template and run with an openssl that records its
# arguments. Each signature equals the one of Python's hmac, and no argument holds the key.
set -euo pipefail
CHART=${1:?usage: signing-key-not-in-arguments.sh <chart dir>}
TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT
REAL=$(command -v openssl)
mkdir "$TMP/bin"; export ARGV="$TMP/argv"; : >"$ARGV"
printf '#!/bin/sh\nprintf "%%s\\n" "$*" >>"$ARGV"\nexec %s "$@"\n' "$REAL" >"$TMP/bin/openssl"; chmod +x "$TMP/bin/openssl"
awk '/^    sha256hex\(\)/{p=1} /Huawei SDK-HMAC-SHA256 signer/{p=0} p{print substr($0, 5)}' \
  "$CHART/templates/vpc-podcidr-route-reconciler.yaml" >"$TMP/fn.sh"
grep -q '^hmachex()' "$TMP/fn.sh" || { echo "  FAIL  hmachex is not in the template"; exit 1; }
FAIL=0
same() { # same <key> <text>
  local got want
  got=$(PATH="$TMP/bin:$PATH" bash -euo pipefail -c '. "$0"; hmachex "$KEY" "$TEXT"' "$TMP/fn.sh") || got=failed
  want=$(python3 -c 'import hashlib, hmac, os; e = os.environb; print(hmac.new(e[b"KEY"], e[b"TEXT"], hashlib.sha256).hexdigest())')
  if [ "$got" = "$want" ]; then echo "  PASS  key of ${#KEY} characters, text of ${#TEXT}"; else echo "  FAIL  key of ${#KEY} characters: $got, want $want"; FAIL=1; fi
  if grep -qF -- "$KEY" "$ARGV"; then echo "  FAIL  the key is in an argument"; FAIL=1; fi
}
export KEY TEXT
TEXT=$'SDK-HMAC-SHA256\n20260101T000000Z\nabc%s\\n'
KEY=made-up-key-of-forty-characters-01234567; same
KEY='made up"key\with$(odd)%s*!'"'"'x'; same
KEY=$(printf 'k%.0s' {1..64}); same
KEY=$(printf 'k%.0s' {1..65}); same
KEY=made-up-key-2; TEXT=""; same
[ -s "$ARGV" ] || { echo "  FAIL  the recorder saw no call"; FAIL=1; }
exit "$FAIL"
