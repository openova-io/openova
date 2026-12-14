#!/bin/sh
# leftovers.sh: sourced by run-workflow.sh and test-leftovers.sh.
#
# gone_wait <names file>: the job containers of a run, by the exact names act gave them (one per
# line: run-workflow.sh records them from docker events as Docker creates them), and their two
# volumes (<name>, <name>-env) are removed, and the runner waits, at most OWNCI_GONE_WAIT (120)
# seconds, until none of them exists any more. act gives up removing a container after 60
# seconds ("Delete .../containers/<id>?force=1&v=1: context deadline exceeded"), and Docker goes
# on removing it: a job started again under the same name meanwhile failed in Set up job
# ("removal of container ... is already in progress", "volume is in use"; pull request 9564,
# 4 December). Each docker call has its own time limit (OWNCI_GONE_CALL, 10 s). Returns 1 when
# the wait ends with one of them left, and names those in $gone_left.
#
# gone_wait <names file> <label>: also every container that still carries the run's label (act
# puts it on each job container): docker events, started in the background, can subscribe after
# the first container was created, and its name is then not in the file.
#
# Only Docker's own answer says that a container or volume is gone: "No such container" or "no
# such volume" with exit code 1 (gone_absent), or a removal that succeeded. A call that timed out
# (exit code 124) or failed otherwise says nothing, so the name is still there and the wait goes
# on to its end; a listing of the label that did not answer is asked again. Under the load this
# wait exists for, a docker call takes longer than its limit (a "docker run --rm" took 37 s at a
# load of 31 on 4 December), and a timeout read as "gone" let the run again start under the same
# names while Docker still removed them (second review of pull request 9653, finding 2).
# shellcheck disable=SC2034 # gone_left is read by the caller
gone_wait() {
  gone_left=""
  gone_t="${OWNCI_GONE_CALL:-10}"
  gone_deadline=$(($(date +%s) + ${OWNCI_GONE_WAIT:-120}))
  gone_label=""
  if [ -n "${2:-}" ]; then
    until gone_label="$(timeout "$gone_t" docker ps -a --filter "label=$2" --format '{{.Names}}' 2> /dev/null)"; do
      if [ "$(date +%s)" -ge "$gone_deadline" ]; then
        gone_left=" of the label $2 (Docker did not list them)"
        return 1
      fi
      sleep "${OWNCI_GONE_POLL:-3}"
    done
  fi
  gone_names="$({
    cat "$1" 2> /dev/null || true
    printf '%s\n' "$gone_label"
  } | sed '/^$/d' | sort -u)"
  [ -n "$gone_names" ] || return 0
  while :; do
    gone_left=""
    while read -r c; do
      [ -n "$c" ] || continue
      # A name not reached before the end of the wait is left (a docker call can be slow).
      if [ "$(date +%s)" -ge "$gone_deadline" ]; then
        gone_left="$gone_left $c"
        continue
      fi
      if ! gone_absent container "$c"; then
        # Docker answers "already in progress" while it still removes it: then it is waited for.
        if ! timeout "$gone_t" docker rm -f "$c" > /dev/null 2>&1 && ! gone_absent container "$c"; then
          gone_left="$gone_left $c"
          continue
        fi
      fi
      for v in "$c" "$c-env"; do
        ! gone_absent volume "$v" || continue
        timeout "$gone_t" docker volume rm "$v" > /dev/null 2>&1 || gone_left="$gone_left $v"
      done
    done << EOF
$gone_names
EOF
    [ -n "$gone_left" ] || return 0
    [ "$(date +%s)" -lt "$gone_deadline" ] || return 1
    sleep "${OWNCI_GONE_POLL:-3}"
  done
}

# gone_absent <container|volume> <name>: 0 when Docker answered that it does not exist (exit
# code 1 and its message "No such container: <name>", "get <name>: no such volume" or "No such
# volume: <name>"); 1 when it exists, or when Docker did not answer within OWNCI_GONE_CALL (exit
# code 124) or failed otherwise ("Cannot connect to the Docker daemon"): then it is still there.
gone_absent() {
  gone_err="$(timeout "${gone_t:-10}" docker "$1" inspect "$2" 2>&1 > /dev/null)"
  [ "$?" -eq 1 ] || return 1
  case "$gone_err" in
    *"No such $1"* | *"no such $1"*) return 0 ;;
  esac
  return 1
}
