#!/bin/sh
# helm-dep.sh - the one entry point that builds or updates the dependencies of a chart.
#
# Usage: scripts/helm-dep.sh <build|update> [<chart dir>] [helm flags]
#
# It runs `helm dependency <build|update> <arguments>`. When an attempt fails while
# downloading (an archive or an index that did not arrive), it tries again: at most 5
# attempts, after waits of 10, 30, 60 and 120 seconds. A failure that is not a download
# (no repository definition, no such version, a chart that does not parse) is returned
# at once: a wait cannot repair it. Each failed attempt is named on stderr with its exit
# status and the last line it printed. The output of the last attempt is passed through
# (its stdout to stdout, its stderr to stderr) and its exit status is the script's.
#
# Why: the checks of one pull request download hundreds of chart archives and indexes,
# many of them release files on github.com, and those downloads fail in bursts from the
# CI runners (helm: "failed to fetch <url> : 618"). Before this script one failed
# download failed the check; a re-run passed.
#
# Environment:
#   HELM_BIN          the helm to run (default: helm on PATH)
#   HELM_DEP_TIMEOUT  a bound for each attempt, given to timeout(1), for example 120s;
#                     an attempt that reaches it (exit 124) is retried
#   HELM_DEP_WAITS    the waits between attempts in seconds (default "10 30 60 120");
#                     the tests set "0 0 0 0"
#
# tools/guards/cmd/helm-dep-direct fails a script, tool or workflow that runs
# `helm dependency build|update` itself, and its tests prove this script.
set -u

case "${1:-}" in
  build | update) ;;
  *)
    echo "usage: $0 <build|update> [<chart dir>] [helm flags]" >&2
    exit 2
    ;;
esac

helm="${HELM_BIN:-helm}"
waits="${HELM_DEP_WAITS-10 30 60 120}"
# What helm (and the Go HTTP client under it) prints when a download did not arrive.
download='could not download|failed to fetch|cannot be reached|unable to get an update from|connection reset|connection refused|i/o timeout|tls handshake|timeout awaiting|context deadline exceeded|client\.timeout|unexpected eof|no such host|server misbehaving|too ?many ?requests|service unavailable|bad gateway|gateway time-?out|internal server error'

out="$(mktemp)" || exit 2
err="$(mktemp)" || exit 2
trap 'rm -f "$out" "$err"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

attempts=1
for w in $waits; do attempts=$((attempts + 1)); done

n=0
rc=0
for w in $waits last; do
  n=$((n + 1))
  if [ -n "${HELM_DEP_TIMEOUT:-}" ]; then
    timeout "$HELM_DEP_TIMEOUT" "$helm" dependency "$@" > "$out" 2> "$err" < /dev/null
  else
    "$helm" dependency "$@" > "$out" 2> "$err" < /dev/null
  fi
  rc=$?
  [ "$rc" -eq 0 ] && break
  why="$(cat "$err" "$out" | grep -v '^[[:space:]]*$' | tail -n 1)"
  [ -n "$why" ] || why="no output"
  [ "$rc" -eq 124 ] && [ -n "${HELM_DEP_TIMEOUT:-}" ] && why="no answer within $HELM_DEP_TIMEOUT"
  if [ "$w" = last ]; then
    echo "helm-dep: attempt $n of $attempts of 'helm dependency $*' failed (exit $rc): $why; no attempt left" >&2
    break
  fi
  if [ "$rc" -ne 124 ] && ! cat "$out" "$err" | grep -Eiq "$download"; then
    echo "helm-dep: attempt $n of $attempts of 'helm dependency $*' failed (exit $rc) and no download failed: not retried: $why" >&2
    break
  fi
  echo "helm-dep: attempt $n of $attempts of 'helm dependency $*' failed (exit $rc): $why; next attempt in ${w}s" >&2
  sleep "$w" > /dev/null 2>&1
done

cat "$out"
cat "$err" >&2
exit "$rc"
