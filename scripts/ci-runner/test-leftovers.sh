#!/bin/sh
# test-leftovers.sh: gone_wait (leftovers.sh) against a stand-in for docker (a script first in
# PATH, its containers and volumes files of a scratch folder). A container Docker removes for a
# few calls ("removal ... is already in progress") is waited for, then its two volumes go; a
# container that never goes ends the wait at its limit with its name, and the caller's status is
# then the runner's error, never the change's failure. Only Docker's own answer "No such
# container" / "no such volume" says a name is gone: a Docker that is slow (each call past its
# limit, exit code 124) or that fails ("Cannot connect to the Docker daemon") leaves the name
# there until the wait's end, and a listing of the run's label that timed out is asked again,
# never dropped. Exits 1 on the first case that fails. Takes about 30 seconds; needs only a
# POSIX shell and coreutils (timeout).
set -u
here="$(cd "$(dirname "$0")" && pwd)"
T="$(mktemp -d)" || exit 1
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/c" "$T/v"
# The stand-in: a container is a file c/<name> holding the calls of docker rm -f it still takes
# to go ("stuck": never); a volume is a file v/<name>, in use while its container is there; the
# containers of the label ownci.run=r1 are those named in the file label-r1 that are still there.
# Docker's own answers for a name that does not exist (docker 24: the CLI's "No such container",
# the daemon's "get <name>: no such volume"), exit code 1. slow: the number of the next calls that
# take 5 s each ("always": every one); slow-ps and slow-volume: the same for docker ps or docker
# volume alone; broken: every call fails as when the daemon does not answer its socket,
# broken-volume: every docker volume call.
cat > "$T/bin/docker" << 'EOF'
#!/bin/sh
S="$OWNCI_FAKE"
if [ -e "$S/broken" ] || { [ -e "$S/broken-volume" ] && [ "$1" = volume ]; }; then
  echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2
  exit 1
fi
for f in slow slow-ps slow-volume; do
  [ -e "$S/$f" ] || continue
  case "$f" in slow-ps) [ "$1" = ps ] || continue ;; slow-volume) [ "$1" = volume ] || continue ;; esac
  n="$(cat "$S/$f")"
  [ "$n" = always ] || { [ "$n" -gt 0 ] && echo $((n - 1)) > "$S/$f"; } || continue
  exec sleep 5
done
case "$1 $2" in
  "ps -a")
    [ "$3 $4" = "--filter label=ownci.run=r1" ] || exit 0
    for c in $(cat "$S/label-r1" 2> /dev/null); do [ ! -e "$S/c/$c" ] || echo "$c"; done ;;
  "container inspect")
    [ -e "$S/c/$3" ] && exit 0
    echo "Error: No such container: $3" >&2
    exit 1 ;;
  "rm -f")
    [ -e "$S/c/$3" ] || exit 0
    n="$(cat "$S/c/$3")"
    if [ "$n" = stuck ]; then echo "Error response from daemon: removal of container $3 is already in progress" >&2; exit 1; fi
    if [ "$n" -le 1 ]; then rm -f "$S/c/$3"; exit 0; fi
    echo $((n - 1)) > "$S/c/$3"
    echo "Error response from daemon: removal of container $3 is already in progress" >&2
    exit 1 ;;
  "volume inspect")
    [ -e "$S/v/$3" ] && exit 0
    echo "Error response from daemon: get $3: no such volume" >&2
    exit 1 ;;
  "volume rm")
    [ -e "$S/v/$3" ] || { echo "Error response from daemon: get $3: no such volume" >&2; exit 1; }
    c="${3%-env}"
    if [ -e "$S/c/$c" ]; then echo "Error response from daemon: remove $3: volume is in use - [$c]" >&2; exit 1; fi
    rm -f "$S/v/$3" ;;
  *) exit 0 ;;
esac
EOF
chmod +x "$T/bin/docker"
PATH="$T/bin:$PATH"
OWNCI_FAKE="$T"
export PATH OWNCI_FAKE
OWNCI_GONE_POLL=1
# shellcheck source=leftovers.sh
. "$here/leftovers.sh"
rc=0
fail() { echo "test-leftovers: FAILED: $*"; rc=1; }

# 1. A container Docker removes on its third call, with its two volumes: waited for, all gone.
echo 3 > "$T/c/act-w-job-1"
: > "$T/v/act-w-job-1"
: > "$T/v/act-w-job-1-env"
: > "$T/v/act-w-other-env"
printf 'act-w-job-1\nact-w-job-1\n' > "$T/names"
OWNCI_GONE_WAIT=30
if ! gone_wait "$T/names"; then fail "a container removed on the third call: left$gone_left"; fi
for f in c/act-w-job-1 v/act-w-job-1 v/act-w-job-1-env; do
  [ ! -e "$T/$f" ] || fail "$f is still there"
done
[ -e "$T/v/act-w-other-env" ] || fail "a volume of another name was removed: only exact names go"

# 2. A container Docker never finishes removing: the wait ends at its limit, naming it.
echo stuck > "$T/c/act-w-job-2"
: > "$T/v/act-w-job-2"
echo act-w-job-2 > "$T/names"
OWNCI_GONE_WAIT=3
s=$(date +%s)
if gone_wait "$T/names"; then fail "a container that never goes ended the wait without an error"; fi
d=$(($(date +%s) - s))
[ "$d" -le 8 ] || fail "the wait took ${d}s, its limit is 3 s"
case "$gone_left" in *act-w-job-2*) ;; *) fail "the names left are '$gone_left', not act-w-job-2" ;; esac

# 3. No names (a run of only host jobs): nothing to wait for.
: > "$T/empty"
gone_wait "$T/empty" || fail "an empty names file"
gone_wait "$T/empty" ownci.run=r1 || fail "an empty names file and no container of the label"

# 4. A job container created before docker events subscribed: not in the names file, but it
# carries the run's label: waited for until Docker removed it, then its two volumes go.
echo 2 > "$T/c/act-w-early"
: > "$T/v/act-w-early"
: > "$T/v/act-w-early-env"
printf 'act-w-early\nact-w-job-2\n' > "$T/label-r1"
rm -f "$T/c/act-w-job-2" "$T/v/act-w-job-2"
OWNCI_GONE_WAIT=30
if ! gone_wait "$T/empty" ownci.run=r1; then fail "a container of the label that is not in the names file: left$gone_left"; fi
for f in c/act-w-early v/act-w-early v/act-w-early-env; do
  [ ! -e "$T/$f" ] || fail "$f is still there: a container of the run's label missing from the names file was not waited for"
done

# Cases 5 to 8: each docker call may take 1 s (OWNCI_GONE_CALL); the stand-in's slow calls take 5.
OWNCI_GONE_CALL=1

# 5. A slow Docker (every call past its limit) while the container is still being removed: no
# answer is no "gone"; the wait ends at its limit naming the container and its volumes.
echo stuck > "$T/c/act-w-slow"
: > "$T/v/act-w-slow"
echo act-w-slow > "$T/names"
echo always > "$T/slow"
OWNCI_GONE_WAIT=3
s=$(date +%s)
if gone_wait "$T/names"; then fail "a slow Docker: the wait ended as if act-w-slow were gone while Docker never answered"; fi
d=$(($(date +%s) - s))
[ "$d" -le 15 ] || fail "a slow Docker: the wait took ${d}s, its limit is 3 s"
case "$gone_left" in *act-w-slow*) ;; *) fail "a slow Docker: the names left are '$gone_left', not act-w-slow" ;; esac
# A Docker slow for its next three calls, then answering: waited for, then all gone.
echo 3 > "$T/slow"
echo 2 > "$T/c/act-w-slow"
OWNCI_GONE_WAIT=30
if ! gone_wait "$T/names"; then fail "a Docker slow for three calls, then answering: left$gone_left"; fi
if [ -e "$T/c/act-w-slow" ] || [ -e "$T/v/act-w-slow" ]; then fail "a Docker slow for three calls: act-w-slow or its volume is still there"; fi
rm -f "$T/slow"

# 6. A Docker that fails every call (its daemon does not answer): nothing is read as gone, though
# the container and volume do not exist in the stand-in; the wait ends at its limit, naming them.
echo act-w-gone > "$T/names"
: > "$T/broken"
OWNCI_GONE_WAIT=2
if gone_wait "$T/names"; then fail "a Docker that fails every call: the wait ended as if act-w-gone were gone"; fi
case "$gone_left" in *act-w-gone*) ;; *) fail "a Docker that fails: the names left are '$gone_left', not act-w-gone" ;; esac
rm -f "$T/broken"

# 7. A listing of the run's label that timed out twice: asked again, not dropped; its container,
# missing from the names file and still being removed, is waited for until it is gone.
echo 2 > "$T/c/act-w-late"
: > "$T/v/act-w-late"
echo act-w-late > "$T/label-r1"
echo 2 > "$T/slow-ps"
OWNCI_GONE_WAIT=30
if ! gone_wait "$T/empty" ownci.run=r1; then fail "a label listing that timed out twice: left$gone_left"; fi
if [ -e "$T/c/act-w-late" ] || [ -e "$T/v/act-w-late" ]; then fail "a label listing that timed out twice: its container was dropped, act-w-late or its volume is still there"; fi

# 8. A listing of the label that never answers: the wait ends at its limit with an error.
echo 2 > "$T/c/act-w-late"
echo always > "$T/slow-ps"
OWNCI_GONE_WAIT=3
if gone_wait "$T/empty" ownci.run=r1; then fail "a label listing that never answered: the wait ended without an error"; fi
case "$gone_left" in *ownci.run=r1*) ;; *) fail "a label listing that never answered: '$gone_left' does not name the label" ;; esac
rm -f "$T/slow-ps"

# 9. The volume half: the container is gone (Docker answers "No such container"), its volume is
# not. A volume call that does not answer in time, or that fails, is no answer that the volume
# is gone: the wait ends at its limit naming it (the 14:15 review of pull request 9653, gap 2:
# no case reached the volume loop with a slow or failing Docker, so reading a timed-out volume
# inspect as "gone" passed every case).
rm -f "$T/c/act-w-vol"
: > "$T/v/act-w-vol"
: > "$T/v/act-w-vol-env"
echo act-w-vol > "$T/names"
for how in slow-volume broken-volume; do
  if [ "$how" = slow-volume ]; then echo always > "$T/slow-volume"; else : > "$T/broken-volume"; fi
  OWNCI_GONE_WAIT=3
  s=$(date +%s)
  if gone_wait "$T/names"; then fail "$how: the wait ended as if the volume act-w-vol were gone while Docker gave no answer of it"; fi
  d=$(($(date +%s) - s))
  [ "$d" -le 15 ] || fail "$how: the wait took ${d}s, its limit is 3 s"
  case "$gone_left" in *act-w-vol*) ;; *) fail "$how: the names left are '$gone_left', not the volume act-w-vol" ;; esac
  rm -f "$T/slow-volume" "$T/broken-volume"
done
# When Docker answers again, the volumes go and the wait ends.
OWNCI_GONE_WAIT=30
if ! gone_wait "$T/names"; then fail "a volume left by a gone container, Docker answering: left$gone_left"; fi
if [ -e "$T/v/act-w-vol" ] || [ -e "$T/v/act-w-vol-env" ]; then fail "a volume left by a gone container is still there"; fi

[ "$rc" -eq 0 ] && echo "test-leftovers: a container being removed is waited for by its exact name or the run's label; one that never goes ends the wait at its limit; a slow or failing Docker is no answer that a container or a volume is gone"
exit "$rc"
