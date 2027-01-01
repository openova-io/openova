#!/usr/bin/env bash
# before-push.sh - the check of a change before its push, in two minutes (FND-667,
# docs/PROTOCOL.md section 12.2 step 2).
#
#   bash scripts/before-push.sh [--base <commit>] [--limit <seconds>]
#
# It judges the commits from the merge base with <commit> (default origin/main) to HEAD:
#
#   names    the guard against names (tools/guards/cmd/installation-literals), over the tree
#   format   the changed files: gofmt, tofu fmt, and the syntax of shell and Python files
#   lint     golangci-lint on each Go module with a changed Go file, new findings only, as the
#            workflow go-lint does; the type check of each changed npm package; ESLint of the
#            sovereign-admin console, as console-lint does
#   test     each Go module that holds a changed file, each changed npm package, each changed
#            chart (its dependencies, helm lint, chart/tests/*.sh). What the change touches is
#            tested first, the rest of the module after it
#
# All parts run at the same time. The whole guard set, the self-tests of the guards and the
# modules that only depend on a changed one are the round's; no part of them runs here.
#
# The limit (default 120 seconds) holds for all parts together. A part that runs at that moment
# is ended and reported as NOT FINISHED with what it had done: the round judges it, so nobody
# waits for it here. The guard against names is the exception: a pushed branch is published, so
# without its verdict nothing is pushed.
#
# Exit codes:
#   0  every part is green
#   1  a part is red: its output stands above the summary
#   2  no verdict: a tool is missing, a tracked file is not committed, there is no change, or
#      the guard against names did not finish. Do not push
#   3  nothing is red, but a named part did not finish in the time. The change may be pushed;
#      the round finishes that part
#
# It needs Go and golangci-lint; Node and npm for an npm package; Helm and what the chart's
# tests use for a chart; OpenTofu for a .tf file.
set -euo pipefail

CONSOLE=products/catalyst/bootstrap/ui

# A part is this script again with --part, so that timeout(1) can end it with all it started.
# Its lines "== ..." tell how far it came.

part_names() { # <base>
  # Built, not `go run`, which turns every exit code of the guard into 1.
  (cd tools/guards && go build -o "$BP_WORK/names" ./cmd/installation-literals)
  "$BP_WORK/names" -base "$1"
}

part_format() { # <file>...
  local red=0 f out shell
  for f in "$@"; do
    out=""
    case "$f" in
      *.go) [[ "$f" == */testdata/* ]] || out="$(gofmt -l "$f" 2>&1)" || true ;;
      *.tf | *.tfvars) 
        command -v tofu || return 127
        out="$(tofu fmt -check -diff "$f" 2>&1)" || true ;;
      *.sh)
        shell=bash
        if head -n 1 "$f" | grep -Eq '^#! ?(/usr)?/bin/(env )?sh\b'; then shell=sh; fi
        out="$("$shell" -n "$f" 2>&1)" || true ;;
      *.py) out="$(PYTHONPYCACHEPREFIX="$BP_WORK" python3 -m py_compile "$f" 2>&1)" || true ;;
    esac
    if [ -n "$out" ]; then
      printf 'format: %s\n%s\n' "$f" "$out"
      red=1
    fi
  done
  return "$red"
}

part_go_lint() { # <module> <base>
  local config="$PWD/.golangci.yml"
  cd "$1"
  golangci-lint run --allow-parallel-runners --config "$config" --new-from-merge-base "$2" ./...
}

part_go_test() { # <module> <changed package folder>...
  local touched="" users="" rest
  cd "$1"
  shift
  if [ $# -gt 0 ]; then
    # -e: a folder whose files are all behind a build tag is no error here.
    touched="$(go list -e -f '{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' "$@")"
  fi
  # -count=1: a stored result does not know the files a test reads outside its module.
  if [ -n "$touched" ]; then
    xargs go test -count=1 <<< "$touched"
    echo "== the changed packages are green, those that import them were running"
    users="$(go list -f '{{.ImportPath}} {{join .Deps " "}} {{join .TestImports " "}} {{join .XTestImports " "}}' ./... |
      awk -v touched="$touched" 'BEGIN { n = split(touched, t, "\n"); for (i = 1; i <= n; i++) is[t[i]] = 1 }
        !($1 in is) { for (i = 2; i <= NF; i++) if ($i in is) { print $1; next } }')"
    if [ -n "$users" ]; then xargs go test -count=1 <<< "$users"; fi
    echo "== the changed packages and those that import them are green, the rest of the module was running"
  fi
  rest="$(go list ./... | { grep -vxF -e "$touched" -e "$users" || true; })"
  if [ -n "$rest" ]; then xargs go test -count=1 <<< "$rest"; fi
}

# npm_ready installs the packages when they are missing or older than the lock file. One
# install at a time: the packages of a workspace share one node_modules.
npm_ready() {
  local installed lock
  installed="$(npm root)/.package-lock.json"
  lock="$(npm prefix)/package-lock.json"
  (
    flock 9
    if [ ! -e "$installed" ] || [ "$lock" -nt "$installed" ]; then
      npm ci --no-audit --no-fund
      touch "$installed"
    fi
  ) 9> "$BP_WORK/npm.lock"
  echo "== the packages are installed"
}

part_npm_types() { # <package>
  cd "$1"
  npm_ready
  npm run typecheck
}

part_console_lint() { # <package>
  cd "$1"
  npm_ready
  cd "$OLDPWD"
  python3 scripts/check-console-lint.py lint
}

part_npm_test() { # <package> <changed file, from the package>...
  cd "$1"
  shift
  npm_ready
  if [ $# -gt 0 ] && grep -Eq '"test": *"vitest' package.json; then
    npm exec --no -- vitest related --run --passWithNoTests "$@"
    echo "== the tests of the changed files are green, the rest of the package was running"
  fi
  npm test
}

part_chart() { # <chart> <changed test script>...
  local chart="$1" t
  shift
  if grep -q '^dependencies:' "$chart/Chart.yaml"; then bash scripts/helm-dep.sh build "$chart"; fi
  helm lint "$chart"
  echo "== helm lint is green, the chart's tests were running"
  for t in "$@"; do
    echo "-- $t"
    bash "$t" "$chart"
    echo "== $t is green, the other tests of the chart were running"
  done
  for t in "$chart"/tests/*.sh; do
    if [ ! -e "$t" ] || [[ " $* " == *" $t "* ]]; then continue; fi
    echo "-- $t"
    bash "$t" "$chart"
  done
}

if [ "${1:-}" = --part ]; then
  part="$2"
  shift 2
  "part_$part" "$@"
  exit
fi

no_verdict() { echo "before-push: no verdict: $*" >&2; exit 2; }

base_ref=origin/main
limit=120
while [ $# -gt 0 ]; do
  case "$1" in
    --base) base_ref="${2:?--base needs a commit}"; shift 2 ;;
    --limit) limit="${2:?--limit needs seconds}"; shift 2 ;;
    *) echo "usage: bash scripts/before-push.sh [--base <commit>] [--limit <seconds>]" >&2; exit 2 ;;
  esac
done
[[ "$limit" =~ ^[1-9][0-9]*$ ]] || no_verdict "--limit takes whole seconds, not '$limit'"

cd "$(git rev-parse --show-toplevel)" || exit 2
base="$(git merge-base "$base_ref" HEAD)" || no_verdict "no merge base of $base_ref and HEAD"
# A push sends commits, the parts read files: with a difference they judge something else.
git diff --quiet HEAD -- || no_verdict "a tracked file differs from HEAD: commit it first (git status)"
mapfile -d '' -t changed < <(git diff -z --name-only --no-renames "$base" HEAD)
[ "${#changed[@]}" -gt 0 ] || no_verdict "HEAD changes nothing against $base_ref"

BP_WORK="$(mktemp -d)"
export BP_WORK
pids=()
names=()
finish() {
  local p
  # The child of each is its timeout(1), which passes the signal to all the part started.
  for p in "${pids[@]}"; do pkill -TERM -P "$p" || true; done
  rm -rf "$BP_WORK"
}
trap finish EXIT
trap 'exit 130' INT TERM

# start <label> <part> <argument>...
start() {
  local n="${#pids[@]}" left=$((limit - SECONDS))
  names+=("$1")
  shift
  (
    rc=0
    timeout -k 3 "$((left > 1 ? left : 1))" bash scripts/before-push.sh --part "$@" > "$BP_WORK/$n.log" 2>&1 < /dev/null || rc=$?
    echo "$rc $SECONDS" > "$BP_WORK/$n.end"
  ) &
  pids+=("$!")
}

# above <file name> <path>: the deepest folder above the path that holds the file, or nothing.
above() {
  local d
  d="$(dirname "$2")"
  while [ "$d" != . ] && [ ! -e "$d/$1" ]; do d="$(dirname "$d")"; done
  if [ "$d" != . ]; then echo "$d"; fi
}

# package_of <module> <path>: the folder of the Go package that the file belongs to, as ./x.
package_of() {
  local d
  d="$(dirname "$2")"
  while [ "$d" != "$1" ]; do
    if [[ "/$d/" != */testdata/* && "/$d/" != */[._]* ]] && compgen -G "$d/*.go" > /dev/null; then break; fi
    d="$(dirname "$d")"
  done
  if ! compgen -G "$d/*.go" > /dev/null; then return 0; fi
  if [ "$d" = "$1" ]; then echo .; else echo "./${d#"$1"/}"; fi
}

# Each value is a list of lines; lines_of prints it without its empty and repeated ones.
declare -A go_packages=() go_lint=() npm_files=() chart_tests=()
existing=()
loose=()
for f in "${changed[@]}"; do
  owner=""
  if [ -f "$f" ] && [ ! -L "$f" ]; then existing+=("$f"); fi
  module="$(above go.mod "$f")"
  package="$(above package.json "$f")"
  chart="${f%%/chart/*}/chart"
  if [ "$chart" != "$f/chart" ] && [ -e "$chart/Chart.yaml" ]; then
    owner="$chart"
    case "$f" in
      "$chart"/tests/*/*) ;;
      "$chart"/tests/*.sh) if [ -e "$f" ]; then chart_tests[$chart]+="$f"$'\n'; fi ;;
    esac
    chart_tests[$chart]+=""
  elif [ -n "$package" ] && [ "${#package}" -gt "${#module}" ]; then
    owner="$package"
    npm_files[$package]+=""
    case "$f" in
      *.ts | *.tsx | *.js | *.jsx | *.mjs | *.svelte) if [ -e "$f" ]; then npm_files[$package]+="${f#"$package"/}"$'\n'; fi ;;
    esac
  elif [ -n "$module" ] && [[ "$f" != *.md ]]; then
    owner="$module"
    go_packages[$module]+="$(package_of "$module" "$f")"$'\n'
    case "$f" in *.go | */go.mod | */go.sum) go_lint[$module]=yes ;; esac
  fi
  if [ -z "$owner" ]; then loose+=("$f"); fi
done
lines_of() { printf '%s' "$1" | sed '/^$/d' | sort -u; }

echo "before-push: ${#changed[@]} changed files against ${base:0:12}, limit ${limit} s"
start names names "$base"
if [ "${#existing[@]}" -gt 0 ]; then start format format "${existing[@]}"; fi
for m in "${!go_packages[@]}"; do
  mapfile -t list < <(lines_of "${go_packages[$m]}")
  if [ -n "${go_lint[$m]:-}" ]; then start "lint $m" go_lint "$m" "$base"; fi
  start "test $m" go_test "$m" "${list[@]}"
done
for p in "${!npm_files[@]}"; do
  mapfile -t list < <(lines_of "${npm_files[$p]}")
  if grep -q '"typecheck":' "$p/package.json"; then start "types $p" npm_types "$p"; fi
  if [ "$p" = "$CONSOLE" ]; then start "lint $p" console_lint "$p"; fi
  if ! grep -q '"test":' "$p/package.json"; then
    echo "note: $p has no script \"test\": nothing tests it here"
  elif grep -Eq '"test": *"[^"]*playwright' "$p/package.json"; then
    echo "note: the tests of $p need a running page: the round runs them"
  else
    start "test $p" npm_test "$p" "${list[@]}"
  fi
done
for c in "${!chart_tests[@]}"; do
  mapfile -t list < <(lines_of "${chart_tests[$c]}")
  start "chart $c" chart "$c" "${list[@]}"
done
if [ "${#loose[@]}" -gt 0 ]; then
  echo "note: ${#loose[@]} changed files are in no Go module, npm package or chart: names and format only"
fi
untracked="$(git ls-files --others --exclude-standard | wc -l)"
if [ "$untracked" -gt 0 ]; then echo "note: $untracked files are not in Git and not in the push, but the tests see them"; fi

wait
summary=""
red=0 none=0 late=0
for i in "${!pids[@]}"; do
  read -r rc at < "$BP_WORK/$i.end" || { rc=126; at=$SECONDS; }
  log="$BP_WORK/$i.log"
  how=""
  case "$rc" in
    0) state=ok ;;
    124 | 137)
      # go test had named a failed test before its end: that is a verdict.
      if grep -Eq '^ *--- FAIL: ' "$log"; then
        state=RED
      elif [ "${names[$i]}" = names ]; then
        state="NO VERDICT"
        how="  (not finished; run it alone: cd tools/guards && go run ./cmd/installation-literals -base $base_ref)"
      else
        state="NOT FINISHED"
        how="  ($({ grep '^== ' "$log" || echo '== it had no result yet'; } | tail -n 1 | cut -c4-))"
      fi ;;
    97 | 126 | 127) state="NO VERDICT"; how="  (a tool did not run)" ;;
    *) state=RED ;;
  esac
  case "$state" in
    RED) red=1 ;;
    "NO VERDICT") none=1 ;;
    "NOT FINISHED") late=1 ;;
  esac
  if [ "$state" = RED ] || [ "$state" = "NO VERDICT" ]; then
    printf '\n===== %s: %s (exit %s) =====\n' "$state" "${names[$i]}" "$rc"
    tail -n 200 "$log"
  fi
  summary+="$(printf '%-12s %4s s  %s%s' "$state" "$at" "${names[$i]}" "$how")"$'\n'
done
printf '\n%s' "$summary"
if [ "$red" = 1 ]; then echo "before-push: RED after $SECONDS s"; exit 1; fi
if [ "$none" = 1 ]; then echo "before-push: NO VERDICT after $SECONDS s: do not push"; exit 2; fi
if [ "$late" = 1 ]; then echo "before-push: nothing is red after $SECONDS s; the round finishes the parts that did not finish"; exit 3; fi
echo "before-push: green after $SECONDS s"
