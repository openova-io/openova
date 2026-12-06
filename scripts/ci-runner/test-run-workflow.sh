#!/bin/sh
# test-run-workflow.sh: what run-workflow.sh does around the plays of a workflow, against
# stand-ins that answer with the exit code each case sets (never one that always succeeds):
#   - keep_jobs (tries.sh): act maps ownci-kept to the machine only in a run where ownci keep
#     replaced a job; a refused keep puts the kept file aside, and every job runs again;
#   - disk_full (tries.sh): a job ended on a full disk (ownci watch exited 76). Queued again in the
#     same process (free-disk.sh, then run-workflow.sh again with OWNCI_DISK_REQUEUE one higher)
#     only when the containers of that try are gone and fewer than 3 requeues ran; otherwise not
#     queued again: play runs ownci watch with RUNNER_ERROR, the cause, and rc is 1 (the 14:15
#     review of pull request 9653, gap 3: the line that decides this was in no test);
#   - cleanup (run-workflow.sh's own function, read from the file): a stopped host workflow that
#     held the machine clears the pack's machines before the bounded wait for its job containers
#     (a stop has 180 s before systemd kills the unit, and the wait can take 120 s and more), and
#     its bring-up ends after that wait; a light one or one not stopped clears no pack.
# Under set -e, as run-workflow.sh runs these functions. Exits 1 when a case fails; takes a second.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/here" "$T/run" "$T/q"
PATH="$T/bin:$PATH"
OWNCI_FAKE="$T"
export PATH OWNCI_FAKE
bad=0
fail() {
  echo "test-run-workflow: FAILED: $*"
  bad=1
}
# shellcheck source=tries.sh
. "$here/tries.sh"

# keep_jobs. The stand-in for ownci keep prints what keep-out holds (the ids it replaced) and
# exits 1 when keep-fail is there.
cat > "$T/bin/ownci" << 'EOF'
#!/bin/sh
[ "$1" = keep ] || exit 2
echo "$*" >> "$OWNCI_FAKE/keep-calls"
[ ! -e "$OWNCI_FAKE/keep-fail" ] || exit 1
cat "$OWNCI_FAKE/keep-out" 2> /dev/null
EOF
chmod +x "$T/bin/ownci"
run="$T/run"
wf=w.yaml
file="$run/w.yaml"
kept="$run/kept-w.jsonl"
kept_platform=stale
keep_jobs
[ -z "$kept_platform" ] || fail "no kept job: act gets '$kept_platform', want no mapping of ownci-kept"
[ ! -e "$T/keep-calls" ] || fail "no kept job: ownci keep was asked"
echo '{"job":"detect"}' > "$kept"
echo detect > "$T/keep-out"
keep_jobs
[ "$kept_platform" = "-P ownci-kept=-self-hosted" ] || fail "ownci keep replaced detect: act gets '$kept_platform', want -P ownci-kept=-self-hosted"
: > "$T/keep-out"
keep_jobs
[ -z "$kept_platform" ] || fail "ownci keep replaced nothing: act gets '$kept_platform', want no mapping of ownci-kept"
: > "$T/keep-fail"
keep_jobs > /dev/null
[ -z "$kept_platform" ] || fail "ownci keep failed: act gets '$kept_platform', want no mapping of ownci-kept"
set -- "$kept".not-kept-*
if [ -e "$kept" ] || [ ! -e "$1" ]; then fail "ownci keep failed: the kept file was not put aside, every job does not run again"; fi
rm -f "$T/keep-fail"

# disk_full. here is a folder of stand-ins: free-disk.sh says it ran, run-workflow.sh (the requeue,
# which replaces the process) says with what. play records RUNNER_ERROR and exits as played says.
here_real="$here"
here="$T/here"
cat > "$here/free-disk.sh" << 'EOF'
#!/bin/sh
echo freed >> "$OWNCI_FAKE/disk"
EOF
cat > "$here/run-workflow.sh" << 'EOF'
#!/bin/sh
echo "requeued $* OWNCI_DISK_REQUEUE=$OWNCI_DISK_REQUEUE" >> "$OWNCI_FAKE/disk"
EOF
mode=light
port=34701
play() {
  printf '%s\n' "${RUNNER_ERROR:-}" >> "$T/played"
  return "$(cat "$T/play-exit")"
}
# disk_case <what> <rc> <gone_ok> <requeues so far> <play's exit>: runs disk_full in a subshell (a
# requeue replaces it) and prints "<rc after> <RUNNER_ERROR after>" when it returned.
disk_case() {
  rm -f "$T/disk" "$T/played"
  echo "$5" > "$T/play-exit"
  (
    rc="$2" gone_ok="$3" OWNCI_DISK_REQUEUE="$4" RUNNER_ERROR=""
    disk_full > "$T/disk-out"
    echo "returned $rc ${RUNNER_ERROR:-}" >> "$T/disk"
  )
}
disk_case "a try that did not end on a full disk" 1 1 0 77
if [ "$(cat "$T/disk")" != "returned 1 " ] || [ -e "$T/played" ]; then
  fail "rc 1: disk_full did something: $(cat "$T/disk" "$T/played" 2> /dev/null)"
fi
disk_case "a full disk, its containers gone" 76 1 0 77
if [ "$(cat "$T/disk")" != "$(printf 'freed\nrequeued %s w.yaml light 34701 OWNCI_DISK_REQUEUE=1' "$run")" ] || [ -e "$T/played" ]; then
  fail "a full disk whose containers are gone: want free-disk.sh, then the requeue with OWNCI_DISK_REQUEUE=1; got $(cat "$T/disk" "$T/played" 2> /dev/null)"
fi
disk_case "a full disk, its containers still there" 76 0 0 77
[ "$(cat "$T/played" 2> /dev/null)" = "disk full, containers stayed 120 s" ] ||
  fail "a full disk whose containers stayed: play's RUNNER_ERROR is '$(cat "$T/played" 2> /dev/null)', want the cause 'disk full, containers stayed 120 s'"
[ "$(cat "$T/disk")" = "returned 1 " ] || fail "a full disk whose containers stayed was queued again, or rc is not 1: $(cat "$T/disk")"
disk_case "a full disk after three requeues" 76 1 3 77
if [ "$(cat "$T/played" 2> /dev/null)" != "disk full in 4 tries" ] || [ "$(cat "$T/disk")" != "returned 1 " ]; then
  fail "a full disk after three requeues: played '$(cat "$T/played" 2> /dev/null)', $(cat "$T/disk"); want the runner's error 'disk full in 4 tries' and rc 1, no requeue"
fi
disk_case "a full disk, its containers still there, a status that could not be posted" 76 0 0 1
if [ "$(cat "$T/disk")" != "returned 1 " ] || ! grep -q "ownci watch exited 1 writing the runner's error of w.yaml" "$T/disk-out"; then
  fail "a post that failed in the runner's error: rc and log are $(cat "$T/disk" "$T/disk-out"), want rc 1 and the exit named"
fi
here="$here_real"

# cleanup, as run-workflow.sh defines it: read from the file, with stand-ins for what it calls.
sed -n '/^cleanup() {$/,/^}$/p' "$here/run-workflow.sh" > "$T/cleanup.sh"
if ! grep -q '^cleanup() {$' "$T/cleanup.sh" || [ "$(wc -l < "$T/cleanup.sh")" -le 10 ]; then
  fail "no function cleanup in run-workflow.sh"
  exit 1
fi
# shellcheck source=/dev/null
. "$T/cleanup.sh"
docker() { :; }
pack_leftovers() { echo pack >> "$T/order"; }
gone_wait() {
  if [ -e "$QD/host.bringup" ]; then echo "wait (bring-up on)" >> "$T/order"; else echo "wait (bring-up off)" >> "$T/order"; fi
  return 0
}
# shellcheck disable=SC2034 # QD, ticket, label and names_file are read by cleanup
QD="$T/q" ticket="$T/q/ticket" label=ownci.run=r1-w names_file="$T/names"
# clean_case <mode> <stopped> <admitted>: the order of what cleanup did.
clean_case() {
  rm -f "$T/order"
  : > "$names_file"
  echo "$(($(date +%s) * 1000 + 600000)) $$" > "$QD/host.bringup"
  # shellcheck disable=SC2034 # read by cleanup
  mode="$1" stopped="$2" admitted="$3"
  cleanup
  if [ -e "$QD/host.bringup" ]; then echo "bring-up left" >> "$T/order"; fi
  tr '\n' ';' < "$T/order"
}
got="$(clean_case host 1 1)"
[ "$got" = "pack;wait (bring-up on);" ] ||
  fail "a stopped host workflow: cleanup did '$got', want the pack's machines cleared before the wait for its containers, and its bring-up ended after that wait"
got="$(clean_case host 0 1)"
[ "$got" = "wait (bring-up on);" ] || fail "a host workflow that ended: cleanup did '$got', want no pack cleared, its bring-up ended after the wait"
got="$(clean_case host 1 0)"
[ "$got" = "wait (bring-up on);" ] || fail "a host workflow stopped while it waited in the queue: cleanup did '$got', want the pack of the install that runs left alone"
got="$(clean_case light 1 1)"
[ "$got" = "wait (bring-up on);bring-up left;" ] || fail "a light workflow: cleanup did '$got', want no pack cleared and the host's bring-up left"

[ "$bad" -eq 0 ] && echo "test-run-workflow: ownci-kept runs on the machine only where a job was kept; a full disk is queued again only when its containers are gone and fewer than 3 requeues ran, else its jobs are the runner's error; a stopped host workflow clears the pack before the wait, and its bring-up ends after it"
exit "$bad"
