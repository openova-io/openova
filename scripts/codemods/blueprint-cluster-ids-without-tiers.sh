#!/bin/sh
# Cluster identifiers without tiers (NET-227). A codemod, run once over every
# tracked platform/<name>/blueprint.yaml and products/<name>/blueprint.yaml and
# over the catalogue seed (products/catalyst/chart/templates/catalog-seed/
# blueprints.yaml):
#   - every cluster identifier loses the name of its retired tier, so mgmt-A,
#     dmz-B and rtz-A become A, B and A, in the topology clusters, in the keys
#     of roles and in comments alike (the short form of a comment, mgmt-A/-B,
#     becomes A/B). The tier carried no meaning: since NET-223 no identifier is
#     resolved through it;
#   - a list of clusters that named one region under several tiers
#     ([mgmt-A, mgmt-B, dmz-A, dmz-B, rtz-A, rtz-B]) keeps each region once,
#     in the order of its first entry ([A, B]): the Blueprint kind declares the
#     list a set. A roles map loses the repeated keys the same way.
# After the run the Blueprint kind (products/catalyst/chart/crds/blueprint.yaml)
# and platform/_schemas/blueprint-topology.json admit only the bare region.
#
# A token is rewritten only where it stands alone: the character before it is
# not a letter, a digit, '_' or '-' (so a cluster name such as hz-fsn-rtz-prod,
# lower case after the tier, and a name such as vc-mgmt are left as they are).
#
# Usage, from anywhere in the repository:
#   sh scripts/codemods/blueprint-cluster-ids-without-tiers.sh
# It rewrites the files in place and prints the path of each file it changed.
# One region given two different roles (mgmt-A: active beside rtz-A: passive),
# or a roles map in flow form with entries, stops it with exit 1 before any
# file is written. Run again, it changes nothing. Afterwards regenerate the
# catalogue: python3 scripts/generate-catalog.py
set -eu
root=$(git rev-parse --show-toplevel)
cd "$root"
files=$(git ls-files -- ':(glob)platform/*/blueprint.yaml' ':(glob)products/*/blueprint.yaml' \
  products/catalyst/chart/templates/catalog-seed/blueprints.yaml)

# One stripped file in, the same file without repeated regions on
# standard output. Exit 3 names the first line of a form it does not rewrite.
prog='
function ind(s) { match(s, /^ */); return RLENGTH }
function trim(s) { sub(/^ +/, "", s); sub(/ +$/, "", s); return s }
function stop(why) { printf "%s:%d: %s\n", F, NR, why > "/dev/stderr"; exit 3 }
function flow(l,   pre, body, post, n, a, i, k, out, seenf, changed) {
  pre = l; sub(/\[.*$/, "", pre)
  body = l; sub(/^[^[]*\[/, "", body)
  post = body; sub(/^[^]]*/, "", post)
  sub(/\].*$/, "", body)
  n = split(body, a, ",")
  out = ""; changed = 0; split("", seenf)
  for (i = 1; i <= n; i++) {
    k = trim(a[i])
    if (k in seenf) { changed = 1; continue }
    seenf[k] = 1
    out = out (out == "" ? "" : ", ") k
  }
  return changed ? pre "[" out post : l
}
BEGIN { mode = "" }
{
  line = $0
  if (mode != "") {
    if (line ~ /^ *$/ || line ~ /^ *#/) { print line; next }
    i = ind(line)
    if (mode == "c" && (i > mi || (i == mi && line ~ /^ *- /))) {
      if (line ~ /^ *- *[A-Z0-9]+ *(#.*)?$/) {
        k = line; sub(/^ *- */, "", k); sub(/ *#.*$/, "", k)
        if (k in seen) next
        seen[k] = 1
      }
      print line; next
    }
    if (mode == "r" && i > mi) {
      if (line ~ /^ *[A-Z0-9]+: *[a-z]+ *(#.*)?$/) {
        k = line; sub(/^ */, "", k); sub(/:.*$/, "", k)
        v = line; sub(/^[^:]*: */, "", v); sub(/ *#.*$/, "", v)
        if (k in seen) {
          if (seen[k] != v) stop("region " k " has two roles, " seen[k] " and " v)
          next
        }
        seen[k] = v
      }
      print line; next
    }
    mode = ""
  }
  if (line ~ /^ *clusters: *(#.*)?$/) { mode = "c"; mi = ind(line); split("", seen) }
  else if (line ~ /^ *roles: *(#.*)?$/) { mode = "r"; mi = ind(line); split("", seen) }
  else if (line ~ /^ *clusters: *\[[^]]*\] *(#.*)?$/) line = flow(line)
  else if (line ~ /^ *roles: *\{ *[^ }]/) stop("roles in a form this codemod does not rewrite")
  print line
}
'

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
n=0
for f in $files; do
  n=$((n + 1))
  sed -E -e 's#(^|[^-A-Za-z0-9_])(mgmt|dmz|rtz)-([A-Z0-9]+)/-([A-Z0-9]+)#\1\3/\4#g' \
    -e 's/(^|[^-A-Za-z0-9_])(mgmt|dmz|rtz)-([A-Z0-9]+)/\1\3/g' "$f" > "$work/s$n"
  awk -v F="$f" "$prog" "$work/s$n" > "$work/$n" || { echo "blueprint-cluster-ids-without-tiers: stopped at $f, nothing written" >&2; exit 1; }
done
n=0
for f in $files; do
  n=$((n + 1))
  if ! cmp -s "$f" "$work/$n"; then
    cat "$work/$n" > "$f"
    echo "$f"
  fi
done
