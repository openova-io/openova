#!/usr/bin/env bash
# SVC-659 — the charts name the supported way to set the mail relay.
#
# Secret catalyst-system/sovereign-smtp-credentials is a mirror the platform
# writes, so a hand edit there is written over at the next sync. The relay is
# set with MAIL_MODE relay in the Sovereign's variables document (contract C5).
#
# Asserts:
#   1. no text of a chart or of the kit sends a person to the mirrored Secret;
#   2. both charts name MAIL_MODE relay beside the settings they describe, and
#      every setting named is a key of contract C5.
#
# That a render with these settings carries the relay's address is held by
# TestMailRelayReachesTheVariablesDocument in
# core/cmd/sovereign-ops/internal/firstboot, which renders the document.
#
# Reads files only; needs yq.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL $*" >&2; exit 1; }
MIRROR="sovereign-smtp-credentials"
SCHEMA="$REPO/docs/contracts/c5-upstream-variables.schema.json"

# sentences <file>: the file's text, one sentence a line, comment marks taken
# off and wrapped lines joined, so an instruction that runs over a line break
# is still read whole.
sentences() {
  awk '
    function flush() { if (buf != "") { gsub(/\. +/, ".\n", buf); print buf }; buf = "" }
    { line = $0; sub(/^[ \t]*#*[ \t]*/, "", line); sub(/[ \t]+$/, "", line) }
    line == "" { flush(); next }
    { buf = (buf == "" ? line : buf " " line) }
    END { flush() }' "$1"
}

# instructions <file>: the sentences that tell a person to change the mirror.
VERB='(edit|editing|repoint|repointing|patch|patching|rotate|rotating|override|overriding|change|changing|replace|replacing|update|updating)'
instructions() {
  sentences "$1" | grep -iE "(^|[^a-z-])$VERB([^a-z-]|\$).{0,60}$MIRROR|$MIRROR.{0,40}[^a-z-](to|and) $VERB([^a-z-]|\$)" || true
}

# The scan itself first: it must see the two sentences the charts held, also
# over a line break, and must pass the sentence that warns of the mirror.
printf '# overlays may\n# still repoint via the %s Secret (source-wins).\n' "$MIRROR" > "$TMP/a"
printf '  Operator\n  rotation: edit\n  %s (the seam).\n' "$MIRROR" > "$TMP/b"
printf '# The mirrored Secret %s is written by the platform:\n# a hand edit there is written over.\n' "$MIRROR" > "$TMP/c"
[ -n "$(instructions "$TMP/a")" ] || fail "0: the scan does not see a planted 'repoint via'"
[ -n "$(instructions "$TMP/b")" ] || fail "0: the scan does not see a planted 'edit'"
[ -z "$(instructions "$TMP/c")" ] || fail "0: the scan takes a warning for an instruction"
echo "PASS 0: the scan sees planted instructions and passes a warning"

grep -rlF --exclude-dir=tests --exclude='*.tgz' -- "$MIRROR" \
  "$REPO"/platform/*/chart "$REPO"/products/*/chart "$REPO/clusters/_template" > "$TMP/files" || true
[ -s "$TMP/files" ] || fail "1: no file names $MIRROR; the scan read nothing"
bad=0
while IFS= read -r f; do
  hit="$(instructions "$f")"
  [ -z "$hit" ] || { echo "${f#"$REPO"/}: $hit" >&2; bad=1; }
done < "$TMP/files"
[ "$bad" = 0 ] || fail "1: the text above sends a person to $MIRROR, which the platform writes over; name MAIL_MODE relay instead"
echo "PASS 1: $(wc -l < "$TMP/files") files name the mirrored Secret, none sends a person to it"

# block <values file> <first line> <last line>: the text between two lines.
block() { awk -v a="$2" -v b="$3" 'index($0, a) == 1 { on = 1 } on { print } on && index($0, b) == 1 { exit }' "$1" | sed -E 's/^[[:space:]]*#?[[:space:]]*//' | tr '\n' ' '; }
own="$(block "$CHART_DIR/values.yaml" '  smtp:' '    host:')"
mail="$(block "$REPO/platform/stalwart-sovereign/chart/values.yaml" '# ─── Mirror Secret' 'sovereignSMTPCredentialsMirror:')"
for text in "$own" "$mail"; do
  grep -qF "set MAIL_MODE to relay in the Sovereign's variables document" <<<"$text" ||
    fail "2: a chart describes the mail settings without naming MAIL_MODE relay and its place: ${text:-<empty>}"
  grep -qF "is written over at the next sync" <<<"$text" || fail "2: a chart does not say that the platform writes the mirrored Secret"
done
for key in MAIL_MODE MAIL_RELAY_HOST MAIL_RELAY_PORT MAIL_FROM MAIL_RELAY_SECRET; do
  grep -qw "$key" <<<"$own" || fail "2: values.yaml sovereign.smtp does not name $key"
  [ "$(K="$key" yq -p json -oy '[.. | select(tag == "!!map" and has(strenv(K)))] | length > 0' "$SCHEMA")" = true ] ||
    fail "2: $key is not a key of contract C5"
done
echo "PASS 2: both charts name MAIL_MODE relay, with keys of contract C5"
echo "=== ALL TESTS PASS ==="
