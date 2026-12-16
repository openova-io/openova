#!/bin/sh
# Guard G12 (SEC-272): the image-signature policy verifies with its own copy of
# the release public key. That copy must stay byte-equal to keys/release-cosign.pub,
# or a rotation would leave the policy checking signatures with the old key.
#   scripts/check-release-key-copy.sh [repo root]   judge the tree
#   scripts/check-release-key-copy.sh --self-test   prove the guard can fail and pass
set -eu
KEY=keys/release-cosign.pub
COPY=platform/kyverno-policies/chart/files/release-cosign.pub

check() {
  [ -f "$1/$KEY" ] || { echo "G12: $KEY is missing" >&2; return 1; }
  [ -f "$1/$COPY" ] || { echo "G12: $COPY is missing; it must be a copy of $KEY" >&2; return 1; }
  cmp -s "$1/$KEY" "$1/$COPY" || { echo "G12: $COPY differs from $KEY; copy the key byte for byte" >&2; return 1; }
  echo "G12: $COPY is byte-equal to $KEY"
}

if [ "${1:-}" = "--self-test" ]; then
  root=$(cd "$(dirname "$0")/.." && pwd)
  t=$(mktemp -d)
  trap 'rm -rf "$t"' EXIT
  mkdir -p "$t/keys" "$t/$(dirname "$COPY")"
  cp "$root/$KEY" "$t/$KEY"
  cp "$root/$KEY" "$t/$COPY"
  check "$t" > /dev/null || { echo "self-test: an equal copy fails" >&2; exit 1; }
  # One byte changed, same length: a rotated key of the same type has the
  # length of the old one, so the guard must compare bytes, not sizes.
  b=$(dd if="$t/$COPY" bs=1 skip=27 count=1 2> /dev/null)
  if [ "$b" = A ]; then n=B; else n=A; fi
  printf '%s' "$n" | dd of="$t/$COPY" bs=1 seek=27 count=1 conv=notrunc 2> /dev/null
  [ "$(wc -c < "$t/$KEY")" -eq "$(wc -c < "$t/$COPY")" ] || { echo "self-test: the changed copy is not the length of the key" >&2; exit 1; }
  if check "$t" 2> /dev/null; then echo "self-test: a copy with one byte changed passes" >&2; exit 1; fi
  cp "$t/$KEY" "$t/$COPY"
  printf '\n' >> "$t/$COPY"
  if check "$t" 2> /dev/null; then echo "self-test: a copy with one byte more passes" >&2; exit 1; fi
  rm "$t/$COPY"
  if check "$t" 2> /dev/null; then echo "self-test: a missing copy passes" >&2; exit 1; fi
  cp "$root/$KEY" "$t/$COPY"
  rm "$t/$KEY"
  if check "$t" 2> /dev/null; then echo "self-test: a missing key passes" >&2; exit 1; fi
  echo "self-test: G12 fails a changed, longer or missing copy and a missing key, and passes an equal one"
  exit 0
fi
check "${1:-$(cd "$(dirname "$0")/.." && pwd)}"
