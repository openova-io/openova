#!/bin/sh
# test-deploy-stage.sh [deploy-runner.sh]: deploy-runner.sh -stage <folder>, the deploy's own test
# step, never removes a folder it did not make (third review of pull request 9663, finding 3). It
# runs in a fake root, a scratch folder of the test: the home folder (HOME), the runner's state
# (/var/lib/ci: OWNCI_STATE) and its releases (/opt/ownci: OWNCI_OPT) are folders of it, each
# with a file that must stay; the git directory (OWNCI_GIT) is a small repository of the test
# whose commit holds scripts/ci-runner (ownci/ and test-reads.txt) and the file test-reads.txt
# names; go is a stand-in first in PATH (vet and test check that they run in the repository's
# layout, with the file of test-reads.txt; build writes the binary). Nothing real is touched.
#
#   1. Refused, with the reason, and nothing written or removed: the root folder /, the folder it
#      runs in (as . and by its path), the home folder (also through a link to it), the runner's
#      state, the runner's releases, a checkout (a folder that holds .git), and a file.
#   2. A folder that holds files: the release is built in a new folder under it
#      (release.XXXXXX: src/ and ownci), and its files stay; a second stage into it makes a second
#      new folder, and the first stays.
#   3. A folder that is not there is made, and the release built in a new folder under it.
#   4. build_release refuses a folder that is missing or not empty (it removes nothing).
# Exits 1 when a case fails. Needs git and mktemp.
export KUBECONFIG=/dev/null
set -u
here="$(cd "$(dirname "$0")" && pwd)"
deploy="${1:-$here/deploy-runner.sh}"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
T="$(cd "$T" && pwd -P)"
rc=0
fail() { echo "test-deploy-stage: FAILED: $*"; rc=1; }

# The fake root: each folder with a file that must stay.
for d in home var/lib/ci opt/ownci work checkout stage; do
  mkdir -p "$T/$d"
  echo "keep $d" > "$T/$d/keep"
done
mkdir "$T/checkout/.git"
ln -s "$T/home" "$T/home-link"
: > "$T/a-file"
mkdir -p "$T/bin"
cat > "$T/bin/go" << 'EOF'
#!/bin/sh
case "$1" in
  vet | test)
    [ -f ../../../docs/read.txt ] || { echo "go $1: not in the repository's layout (no ../../../docs/read.txt)"; exit 1; }
    echo "go $1: ok" ;;
  build)
    while [ $# -gt 0 ]; do
      if [ "$1" = -o ]; then printf '#!/bin/sh\n' > "$2" && chmod +x "$2"; fi
      shift
    done ;;
esac
EOF
chmod +x "$T/bin/go"
# The git directory: one commit of scripts/ci-runner and the file test-reads.txt names.
g="$T/git"
mkdir -p "$g/scripts/ci-runner/ownci" "$g/docs"
echo "package main" > "$g/scripts/ci-runner/ownci/main.go"
echo "docs/read.txt" > "$g/scripts/ci-runner/test-reads.txt"
echo "read" > "$g/docs/read.txt"
git -C "$g" init -q
git -C "$g" add -A
git -C "$g" -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false commit -q -m t
c="$(git -C "$g" rev-parse HEAD)"

# stage <folder> [run in]: deploy-runner.sh -stage <folder> <commit> in the fake root; its output
# in $T/out, its exit in $st_rc.
stage() {
  st_rc=0
  (cd "${2:-$T/work}" && PATH="$T/bin:$PATH" HOME="$T/home" OWNCI_STATE="$T/var/lib/ci" OWNCI_OPT="$T/opt/ownci" \
    OWNCI_GIT="$g" sh "$deploy" -stage "$1" "$c") > "$T/out" 2>&1 || st_rc=$?
}
# entries <folder>: the names in the folder, hidden ones too, each followed by a space.
entries() {
  (
    cd "$1" || exit 1
    for e in * .[!.]* ..?*; do
      if [ -e "$e" ] || [ -L "$e" ]; then printf '%s ' "$e"; fi
    done
  )
}
# untouched <folder>: it holds its file keep, as it was, and nothing else.
untouched() {
  [ "$(entries "$1")" = "keep " ] && [ "$(cat "$1/keep")" = "keep ${1#"$T"/}" ]
}
# refused <reason>: the last stage exited non-zero, saying it refused for the reason.
refused() {
  [ "$st_rc" -ne 0 ] && grep -q -F "refused: " "$T/out" && grep -q -F "$1" "$T/out"
}
# built <folder>: the folder the last stage built in, when it passed and said so.
built() {
  if [ "$st_rc" -eq 0 ]; then sed -n 's/^deploy-runner: built and tested in //p' "$T/out"; fi
}

# 1. Refused.
roots_before="$(entries /)"
stage /
refused "it is the root folder" || fail "1. / was not refused: $(cat "$T/out")"
[ "$(entries /)" = "$roots_before" ] || fail "1. something was made under /"
for case in ".|$T/work|the folder this runs in" "$T/work|$T/work|the folder this runs in" \
  "$T/home|$T/work|the home folder" "$T/home-link|$T/work|the home folder" \
  "$T/var/lib/ci|$T/work|the runner's state" "$T/opt/ownci|$T/work|the runner's releases" \
  "$T/checkout|$T/work|it holds a .git"; do
  f="${case%%|*}"
  rest="${case#*|}"
  in="${rest%%|*}"
  why="${rest#*|}"
  stage "$f" "$in"
  refused "$why" || fail "1. -stage $f (run in $in) was not refused as '$why': $(cat "$T/out")"
done
for d in home var/lib/ci opt/ownci work; do
  untouched "$T/$d" || fail "1. $T/$d was changed: $(entries "$T/$d")"
done
[ "$(entries "$T/checkout")" = "keep .git " ] || fail "1. the checkout was changed: $(entries "$T/checkout")"
stage "$T/a-file"
refused "it is not a folder" || fail "1. a file was not refused: $(cat "$T/out")"
[ -f "$T/a-file" ] || fail "1. the file is gone"
[ "$rc" -ne 0 ] || echo "test-deploy-stage: 1. /, ., the home folder, the runner's state and releases, a checkout and a file are refused; nothing changed"

# 2. A folder with files: a new folder under it, twice.
stage "$T/stage"
r1="$(built)"
case "$r1" in
  "$T/stage/release."*)
    if [ ! -x "$r1/ownci" ] || [ ! -f "$r1/src/ownci/main.go" ] || [ -e "$r1/tree" ]; then
      fail "2. the release $r1 holds $(entries "$r1")"
    fi
    ;;
  *) fail "2. the release was not built in a new folder under $T/stage: $(cat "$T/out")" ;;
esac
[ "$(cat "$T/stage/keep" 2> /dev/null)" = "keep stage" ] || fail "2. the file of $T/stage is gone"
stage "$T/stage"
r2="$(built)"
case "$r2" in
  "$T/stage/release."*)
    if [ "$r2" = "$r1" ] || [ ! -x "$r1/ownci" ] || [ ! -x "$r2/ownci" ]; then fail "2. a second stage: $r2 beside $r1"; fi
    ;;
  *) fail "2. a second stage: $(cat "$T/out")" ;;
esac
[ "$rc" -ne 0 ] || echo "test-deploy-stage: 2. the release is built in a new folder under the one named; its files and an earlier release stay"

# 3. A folder that is not there.
stage "$T/new/stage"
r3="$(built)"
case "$r3" in
  "$T/new/stage/release."*) [ -x "$r3/ownci" ] || fail "3. no ownci in $r3" ;;
  *) fail "3. a new folder: $(cat "$T/out")" ;;
esac
[ "$rc" -ne 0 ] || echo "test-deploy-stage: 3. a folder that is not there is made"

# 4. build_release itself: a folder that is not empty, or missing, is refused, and nothing goes.
sed -n '/^build_release() {/,/^}/p' "$deploy" > "$T/build_release.sh"
mkdir -p "$T/full"
echo "keep full" > "$T/full/keep"
# shellcheck source=/dev/null # the function of the deploy-runner.sh under test
if (. "$T/build_release.sh" && build_release "$g" "$c" "$T/full") > "$T/out" 2>&1; then
  fail "4. build_release took a folder that is not empty"
fi
untouched "$T/full" || fail "4. build_release changed a folder that is not empty: $(entries "$T/full")"
# shellcheck source=/dev/null # the function of the deploy-runner.sh under test
if (. "$T/build_release.sh" && build_release "$g" "$c" "$T/missing") > "$T/out" 2>&1; then
  fail "4. build_release took a folder that is not there"
fi
[ ! -e "$T/missing" ] || fail "4. build_release made the missing folder"
[ "$rc" -ne 0 ] || echo "test-deploy-stage: 4. build_release refuses a folder that is not empty or not there"

if [ "$rc" -eq 0 ]; then echo "test-deploy-stage: passed"; fi
exit "$rc"
