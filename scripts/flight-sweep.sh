#!/usr/bin/env bash
# flight-sweep.sh - list what a wiped deployment left in its cloud account, and
# the DNS names of it that the authoritative servers of its parent domain still
# answer (kind dns_records). It only reads.
# Usage: scripts/flight-sweep.sh <variables document>... | --self-test
#        scripts/flight-sweep.sh -headroom <report> | -value <report> -log <log> -at <time> | -nodes <body>
# The documents are the wiped deployment's tofu.auto.tfvars.json, one per cloud it
# ran in (a destroy keeps them). They hold no key of a cloud: the program takes it
# from the environment, TF_VAR_<name of the variable>. The script builds
# products/catalyst/bootstrap/api/cmd/flight-sweep and runs it on the documents, or
# with the flags given; the answer goes to standard output.
# Exit codes: 0 nothing was left; 1 leftovers were found; 2 usage error, or the
# document cannot be read or lacks a key; 3 not measured (the program does not
# build, a cloud of the deployment's record has no document here, the provider has
# no lister, a listing failed or could not be read to its last page, a DNS name
# could not be asked, any other exit code).
set -uo pipefail

api="$(cd "$(dirname "$0")/.." && pwd)/products/catalyst/bootstrap/api"

code_of() { case "$1" in 0|1|2|3) echo "$1" ;; *) echo 3 ;; esac; }

sweep() { # sweep <variables document>... | <flags of the program>
  local bin rc doc args=()
  case "$1" in -*) args=("$@") ;; *) for doc in "$@"; do args+=(-vars "$doc"); done ;; esac
  bin="$(mktemp -d)" || return 3
  if ! (cd "$api" && go build -o "$bin/flight-sweep" ./cmd/flight-sweep) >&2; then
    echo "flight-sweep: not measured: the program does not build" >&2
    rm -rf "$bin"; return 3
  fi
  "$bin/flight-sweep" "${args[@]}"; rc=$?
  rm -rf "$bin"
  return "$(code_of "$rc")"
}

self_test() {
  local dir failed=0 got
  dir="$(mktemp -d)" || return 1
  expect() { # expect <case> <wanted exit code> <command...>
    local name="$1" want="$2"; shift 2
    "$@" >/dev/null 2>&1; got=$?
    if [ "$got" = "$want" ]; then echo "ok   $name"; else echo "FAIL $name: exit $got, want $want"; failed=1; fi
  }
  printf '{"provider":"none","sovereign_fqdn":"t1.omani.works","deployment_id":"0123abcd"}\n' > "$dir/unknown.json"
  printf '{"provider":"none","sovereign_fqdn":"t1.omani.works"}\n' > "$dir/no-id.json"
  expect "no argument is a usage error" 2 bash "$0"
  expect "two arguments are a usage error" 2 bash "$0" "$dir/unknown.json" extra
  expect "a document that is not there is a usage error" 2 bash "$0" "$dir/absent.json"
  expect "a document without deployment_id is a usage error" 2 bash "$0" "$dir/no-id.json"
  expect "a provider that is not registered is not measured" 3 bash "$0" "$dir/unknown.json"
  for pair in 0:0 1:1 2:2 3:3 4:3 127:3; do
    expect "program exit ${pair%%:*} becomes ${pair##*:}" 0 test "$(code_of "${pair%%:*}")" = "${pair##*:}"
  done
  rm -rf "$dir"
  if [ "$failed" = 0 ]; then echo "self-test: every case passed"; else echo "self-test: a case failed"; fi
  return "$failed"
}

case "$#:${1:-}" in
  1:--self-test) self_test ;;
  0:*) echo "usage: $0 <variables document>... | <flags of cmd/flight-sweep> | --self-test" >&2; exit 2 ;;
  *) sweep "$@" ;;
esac
