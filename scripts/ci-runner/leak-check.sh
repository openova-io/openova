#!/bin/sh
# leak-check.sh <run dir> <workflow file> <name>=<source file> ...
# After a workflow ran with secrets, looks for each secret's value in what the run keeps: the
# job logs of the workflow (results.tsv of the run), act's raw log, the run's output, the
# artifacts (zip files read entry by entry) and the outputs of the jobs kept for a later try
# (kept-<workflow>.jsonl, ownci watch: the raw values act logged, which it does not mask; read
# as written and with each value decoded from its JSON, where & < > and newlines are escaped).
# A token is looked for by its first 8 characters,
# a key file by every line of its body, any other secret by its whole value. The value is read here from its file and handed to grep
# as a pattern file, never on a command line, and never printed. A hit is reported by the
# secret's NAME and the file, loudly, and as a failure status "ownci secret-leak".
set -u
run="$1"
wf="$2"
shift 2
work="$(dirname "$run")"
stem="${wf%.y*ml}"
. "$run/head.env"
tmp="$(mktemp -d)"
chmod 700 "$tmp"
trap 'rm -rf "$tmp"' EXIT

# The files to read.
: > "$tmp/files"
awk -F'\t' -v wf="$wf" '$1 == wf {print $5}' "$run/results.tsv" 2> /dev/null >> "$tmp/files"
for f in "$work/act-$stem.jsonl" "$run/out-$stem.txt" "$run/kept-$stem.jsonl" "$run/kept-$stem.jsonl".not-kept-*; do [ -f "$f" ] && echo "$f" >> "$tmp/files"; done
[ -d "$run/artifacts/$stem" ] && find "$run/artifacts/$stem" -type f >> "$tmp/files"
sort -u -o "$tmp/files" "$tmp/files"

hits=0
for pair in "$@"; do
  name="${pair%%=*}"
  src="${pair#*=}"
  [ -s "$src" ] || continue
  # A key file (several lines) is looked for by each line of its body, not by its BEGIN and
  # END lines, which every key of the kind has.
  case "$name" in
    *TOKEN*) head -c 8 "$src" > "$tmp/pat" ;;
    *) if [ "$(wc -l < "$src")" -gt 1 ]; then grep -v -e '^-----' "$src" | awk 'length >= 16' > "$tmp/pat"; else cat "$src" > "$tmp/pat"; fi ;;
  esac
  printf '\n' >> "$tmp/pat"
  # An empty line would be a pattern that matches every file.
  sed -i '/^$/d' "$tmp/pat"
  if [ ! -s "$tmp/pat" ]; then
    echo "LEAK-CHECK FAILED: no pattern could be made from the secret $name of $wf"
    hits=$((hits + 1))
    continue
  fi
  while read -r f; do
    [ -f "$f" ] || continue
    case "$f" in
      *.zip) unzip -p "$f" 2> /dev/null | grep -a -q -F -f "$tmp/pat" ;;
      *.gz) gzip -dc "$f" 2> /dev/null | grep -a -q -F -f "$tmp/pat" ;;
      */kept-*.jsonl | */kept-*.jsonl.not-kept-*)
        # A kept file that jq cannot read is a hit: its values could not be looked at.
        if ! jq -r '.outputs // {} | .[] | .[]' "$f" > "$tmp/kept-values" 2> /dev/null; then
          echo "LEAK-CHECK FAILED: $f could not be read as kept outputs to look for the secret $name of $wf"
          hits=$((hits + 1))
          continue
        fi
        cat "$f" "$tmp/kept-values" | grep -a -q -F -f "$tmp/pat" ;;
      *) grep -a -q -F -f "$tmp/pat" "$f" ;;
    esac
    if [ $? -eq 0 ]; then
      echo "LEAK-CHECK FAILED: the value of the secret $name of $wf is in $f"
      hits=$((hits + 1))
    fi
  done < "$tmp/files"
done
n="$(wc -l < "$tmp/files")"
if [ "$hits" -gt 0 ]; then
  ownci status -repo "$REPO" -sha "$HEAD_SHA" -context "ownci secret-leak" -state failure \
    -description "a secret value of $wf is in $hits file(s) on the runner; see out-$stem.txt"
  exit 1
fi
echo "leak-check: no secret value of $wf in its $n files"
