#!/bin/sh
# tries.sh: the tries of one workflow in one run, sourced by run-workflow.sh and
# test-run-workflow.sh. It reads run-workflow.sh's variables: kept, file, wf, here, run, mode,
# port, rc, gone_ok, and its function play.
#
# keep_jobs (before each play): the jobs that succeeded in an earlier try of the workflow in this
# run folder ($kept, written by ownci watch) are not started again: ownci keep puts in their place,
# in the copy of the workflow act runs ($file), stubs that run on the machine itself (runs-on
# ownci-kept, no container) and hand the same outputs on, and prints the id of each job it
# replaced; ownci watch keeps their success. kept_platform, the flag that maps ownci-kept to the
# machine, is set only when ownci keep replaced a job: in any other run a job of the change's own
# with runs-on ownci-kept is never run on the machine (act skips an unknown platform), and ownci
# keep refuses a workflow that has one. When it cannot keep, it changes nothing and every job runs
# again.
# shellcheck disable=SC2154,SC2034 # kept, file and wf are run-workflow.sh's, and it reads kept_platform
keep_jobs() {
  kept_platform=""
  [ -s "$kept" ] || return 0
  if replaced="$(ownci keep -kept "$kept" -file "$file")"; then
    [ -z "$replaced" ] || kept_platform="-P ownci-kept=-self-hosted"
  else
    mv "$kept" "$kept.not-kept-$(date +%s)"
    echo "run-workflow: the jobs of $wf that succeeded could not be kept: every job runs again"
  fi
}

# disk_full (after the last play and the cleanup): a job ended while the disk was full (ownci
# watch exited 76, rc). The space is freed and the workflow goes back into the queue, at most
# three times (OWNCI_DISK_REQUEUE), under the same names in this process: only when the
# containers of that try are gone (cleanup's gone_wait, gone_ok). Otherwise it is not queued
# again: play runs ownci watch with RUNNER_ERROR (act not run), which writes each job with no
# result of the change the runner's error, once and final for the run ("runner error, not the
# change's: <cause>; by hand: <command>"); nothing starts it again by itself. Queued again while
# the containers were still there, the next try met them ("removal of container ... is already in
# progress") and its jobs were written failure (the second review of pull request 9653, finding
# 3). rc is 1 after it: the workflow did not pass. ownci watch exits 77 when it posted those
# statuses; any other code (a status that could not be posted) is said, and rc stays 1.
# shellcheck disable=SC2154,SC2034 # rc, gone_ok, run, mode and port are run-workflow.sh's; RUNNER_ERROR is read by play
disk_full() {
  [ "$rc" -eq 76 ] || return 0
  if [ "${OWNCI_DISK_REQUEUE:-0}" -lt 3 ] && [ "$gone_ok" = 1 ]; then
    echo "run-workflow: the disk of $(hostname) was full when a job of $wf ended: freeing space, then $wf queues again"
    sh "$here/free-disk.sh" || true
    OWNCI_DISK_REQUEUE=$((${OWNCI_DISK_REQUEUE:-0} + 1))
    export OWNCI_DISK_REQUEUE
    exec sh "$here/run-workflow.sh" "$run" "$wf" "$mode" "$port"
  fi
  if [ "$gone_ok" = 1 ]; then
    RUNNER_ERROR="disk full in 4 tries"
  else
    RUNNER_ERROR="disk full, containers stayed ${OWNCI_GONE_WAIT:-120} s"
  fi
  echo "run-workflow: the disk of $(hostname) was full when a job of $wf ended ($RUNNER_ERROR): $wf is not queued again; its jobs are written the runner's error"
  played=0
  play || played=$?
  RUNNER_ERROR=""
  rc=1
  case "$played" in
    77 | 0) ;;
    *) echo "run-workflow: ownci watch exited $played writing the runner's error of $wf: a job failed in the try before, or a status could not be posted (its lines above)" ;;
  esac
}
