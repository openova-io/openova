#!/usr/bin/env bash
# compare.sh <folder of one build> <folder of another> : the two images have the same packages,
# and the same files with the same mode, owner and content but for the files that the recipe's
# may-differ.txt names. Exit code 1 for any other difference.
set -euo pipefail
[ $# = 2 ] || { echo "usage: compare.sh <folder> <folder>" >&2; exit 2; }
MAY=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/${RECIPE_NAME:-openeuler-24.03-arm64}/may-differ.txt
for f in "$1" "$2"; do [ -s "$f/packages.list" ] && [ -s "$f/files.list" ] || { echo "no lists in $f" >&2; exit 2; }; done
code=0
if diff "$1/packages.list" "$2/packages.list"; then echo "the same $(wc -l < "$1/packages.list") packages"; else echo "DIFFERENT packages"; code=1; fi
other=0
while IFS= read -r path; do
  if sed 's/[[:space:]]*#.*//' "$MAY" | grep -qxF -- "$path"; then echo "differs, as may-differ.txt says: $path"
  else echo "DIFFERENT $path"; grep -hF -- " $path" "$1/files.list" "$2/files.list" | awk -v p="$path" 'substr($0, length($0) - length(p)) == " " p { print "   " $0 }'; other=1; fi
done < <({ diff "$1/files.list" "$2/files.list" || true; } | sed -n 's/^[<>] [^ ]* [^ ]* [^ ]* //p' | sort -u)
[ $other = 0 ] || code=1
[ $code = 0 ] && echo "COMPARE OK: $(wc -l < "$1/files.list") files" || echo "COMPARE FAILED"
exit $code
