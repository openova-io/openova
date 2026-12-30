#!/usr/bin/env bash
# Runs the packages of the acceptance suite with Go's race detector, one part of <parts>.
#
#   scripts/acceptance-race.sh <part> <parts>   part 1 to <parts>; all parts together judge every package
#   scripts/acceptance-race.sh --self-test      a planted race makes exactly the part that holds it red
#
# internal/suite is too long for one step under the detector, so its tests are dealt out in turn from
# the list the package itself gives: a new test falls into one part without a line here. Part 1 also
# runs every other package.
set -euo pipefail

module=${ACCEPTANCE_RACE_MODULE:-$(cd "$(dirname "$0")/.." && pwd)/tests/acceptance/sovereign}
suite=./internal/suite

run_part() {
  local part=$1 parts=$2 names others
  if ! [[ $part =~ ^[1-9][0-9]*$ && $parts =~ ^[1-9][0-9]*$ ]] || ((part > parts)); then
    echo "acceptance-race: part '$part' of '$parts' does not exist" >&2
    return 2
  fi
  cd "$module"
  names=$(go test -race -list '^(Test|Example|Fuzz)' "$suite")
  names=$(awk -v p="$part" -v n="$parts" '/^(Test|Example|Fuzz)/ && k++ % n == p - 1' <<< "$names")
  if [[ -z $names ]]; then
    echo "acceptance-race: part $part of $parts holds no test of $suite" >&2
    return 1
  fi
  echo "part $part of $parts: $(wc -l <<< "$names") tests of $suite"
  # 30m: the limit is for a test that hangs, not for a slow machine. Under the detector a part of the suite
  # was ended at 15m on a check machine with a load of four times its cores, with no test at fault (the one
  # running test was 84 seconds old).
  if ((part == 1)); then
    others=$(go list ./...)
    others=$(awk '!/\/internal\/suite$/' <<< "$others")
    # shellcheck disable=SC2086 # one word per package
    go test -race -count=1 -timeout 30m $others
  fi
  go test -race -count=1 -timeout 30m -run "^($(paste -sd'|' <<< "$names"))\$" "$suite"
}

self_test() {
  local dir failed=0 plant part want got
  dir=$(mktemp -d)
  # shellcheck disable=SC2064 # the folder of this call
  trap "rm -rf '$dir'" EXIT
  mkdir -p "$dir/internal/suite" "$dir/internal/other"
  printf 'module example.test/race\n\ngo 1.23\n' > "$dir/go.mod"
  # <plant>: the test that holds the race, or none.
  for plant in none TestB TestOther; do
    race_source suite "$plant" TestA TestB TestC > "$dir/internal/suite/a_test.go"
    race_source other "$plant" TestOther > "$dir/internal/other/a_test.go"
    for part in 1 2; do
      want=green got=green
      case "$plant/$part" in TestB/2 | TestOther/1) want=red ;; esac
      ACCEPTANCE_RACE_MODULE=$dir bash "$0" "$part" 2 > "$dir/out" 2>&1 || got=red
      if [[ $got == red ]] && ! grep -q 'DATA RACE' "$dir/out"; then got="red without a race"; fi
      echo "race in $plant, part $part of 2: $got"
      if [[ $got != "$want" ]]; then
        echo "  want $want:"
        cat "$dir/out"
        failed=1
      fi
    done
  done
  for part in 0 3 x; do
    if ACCEPTANCE_RACE_MODULE=$dir bash "$0" "$part" 2 > /dev/null 2>&1; then
      echo "part $part of 2 is accepted"
      failed=1
    fi
  done
  if ACCEPTANCE_RACE_MODULE=$dir bash "$0" 4 4 > /dev/null 2>&1; then
    echo "a part without a test is green"
    failed=1
  fi
  return "$failed"
}

# race_source <package> <plant> <test>...: a test file in which only the test <plant> has a race.
race_source() {
  local package=$1 plant=$2 name
  shift 2
  printf 'package %s\n\nimport "testing"\n' "$package"
  for name in "$@"; do
    if [[ $name == "$plant" ]]; then
      printf '\nfunc %s(t *testing.T) {\n\tn, done := 0, make(chan bool)\n\tgo func() { n++; close(done) }()\n\tn++\n\t<-done\n\t_ = n\n}\n' "$name"
    else
      printf '\nfunc %s(t *testing.T) {}\n' "$name"
    fi
  done
}

case "${1:-}" in
  --self-test) self_test ;;
  *) run_part "${1:-}" "${2:-}" ;;
esac
