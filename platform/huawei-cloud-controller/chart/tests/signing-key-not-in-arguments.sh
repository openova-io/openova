#!/usr/bin/env bash
# The route reconciler signs its calls without giving the key to a program as an argument:
#   bash platform/huawei-cloud-controller/chart/tests/signing-key-not-in-arguments.sh <chart dir>
# The two digest functions are cut out of the template and run with an openssl that records its
# arguments. Each signature equals the HMAC-SHA256 written beside its key (computed once with
# another implementation), and no argument holds the key.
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
same() { # same <the expected HMAC-SHA256 of $TEXT under $KEY>
  local got want=$1
  got=$(PATH="$TMP/bin:$PATH" bash -euo pipefail -c '. "$0"; hmachex "$KEY" "$TEXT"' "$TMP/fn.sh") || got=failed
  if [ "$got" = "$want" ]; then echo "  PASS  key of ${#KEY} characters, text of ${#TEXT}"; else echo "  FAIL  key of ${#KEY} characters: $got, want $want"; FAIL=1; fi
  if grep -qF -- "$KEY" "$ARGV"; then echo "  FAIL  the key is in an argument"; FAIL=1; fi
}
export KEY TEXT
TEXT=$'SDK-HMAC-SHA256\n20260101T000000Z\nabc%s\\n'
KEY=made-up-key-of-forty-characters-01234567; same 258acd9eba9271fdc4c385947981fa38772f0b6cd57ebb16c717de71abe8d3e6
KEY='made up"key\with$(odd)%s*!'"'"'x'; same 4d37cab18b9e35a436416fbd4959e7dfe203896e0ca2a9f7971b8f8728c23308
KEY=$(printf 'k%.0s' {1..64}); same 412b82d7c3d9b4fb81f6c0a81a0bc511d52ec74d45996e0041e0e349e5201980
KEY=$(printf 'k%.0s' {1..65}); same c40bf29b29e57a5924872f876d54812ed3fd5dd72623970c3ed9f238af2f6fbb
KEY=made-up-key-2; TEXT=""; same 69303b879eb87224180e1bd7b501a5be968412aeb13192456a731a2e8e44a623
[ -s "$ARGV" ] || { echo "  FAIL  the recorder saw no call"; FAIL=1; }
exit "$FAIL"
