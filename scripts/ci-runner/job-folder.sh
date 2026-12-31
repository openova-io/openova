#!/bin/sh
# job-folder.sh: what one run of a pull request's workflow may write on the machine, sourced by
# run-workflow.sh. The run gets the folder /var/lib/ci/jobs/<id>/ and holds the lock <id>.lock beside it
# on descriptor 9. act and every process of the job inherit the descriptor, so the lock is free only when
# the last of them has ended: the end of the script, a kill and a restart of the machine all give it back.
# "ownci jobs" (ownci/jobs.go) removes the folders whose lock is free, before each run and in free-disk.sh.
#
#   home/ tmp/   the home folder and the temporary folder of a job on the machine itself
#   actions/     the same job's copies of the actions, its workspace and its tool folder (act)
#   cache/       act's cache server
#   go/          Go's caches where the pull request has none on this machine (go-cache.sh)
#   docker/      the container service of the run (OWNCI_JOB_DOCKER=own)
#
# A value in the machine's /etc/ownci/machine.env wins:
#   OWNCI_JOB_DISK_GB   60   a run whose folder holds more is ended with a status that says so
#   OWNCI_MIN_DISK_GB   40   a run starts only over this much free space (job_room)
#   OWNCI_JOB_DOCKER         own: no job of a pull request in a job container gets the machine's container
#                            service; a workflow that needs one gets its own (job_docker_start)

jobs_dir=/var/lib/ci/jobs
JOB=""

# job_folder_take: sets JOB and job_id and holds the lock; fails when no folder can be made.
job_folder_take() {
  JOB=""
  mkdir -p "$jobs_dir" || return 1
  # Short: a program of the job may make a socket in tmp/, and a path of a socket has 107 characters.
  # Each try has a name of its own: a second sweep may still have the name of a deleted lock in its list,
  # and would take a folder made under it for one without a run.
  for try in "" .2 .3; do
    job_id="$PR-$(date +%s)-$$$try"
    # In a subshell first: a failed exec would end the calling script.
    (: >> "$jobs_dir/$job_id.lock") 2> /dev/null || return 1
    exec 9>> "$jobs_dir/$job_id.lock"
    # A sweep between the two lines above took the new lock for a dead run's and deleted the file.
    if flock 9 && [ "$jobs_dir/$job_id.lock" -ef "/proc/$$/fd/9" ]; then
      JOB="$jobs_dir/$job_id"
      (umask 077 && mkdir "$JOB" "$JOB/home" "$JOB/tmp" "$JOB/actions" "$JOB/cache" "$JOB/go" "$JOB/go/build" "$JOB/go/mod" "$JOB/docker") || return 1
      return 0
    fi
    exec 9>&-
  done
  return 1
}

# job_folder_leave: the folder goes with the run. What cannot go now goes with a later sweep.
job_folder_leave() {
  [ -n "${JOB:-}" ] || return 0
  ownci jobs -dir "$jobs_dir" -remove "$job_id" || true
  JOB=""
  exec 9>&-
}

# job_room: true when the machine has the free space a run needs, after a clean-up if it must be.
job_room() {
  for _ in 1 2; do
    free="$(df --output=avail -B1G /var/lib/ci | tail -n 1 | tr -d ' ')"
    [ "$free" -lt "${OWNCI_MIN_DISK_GB:-40}" ] || return 0
    [ -z "${cleaned:-}" ] || return 1
    cleaned=1
    sh "$here/free-disk.sh" || true
  done
  return 1
}

# job_home: the home folder of a job on the machine itself begins with the machine's own logins to the
# registries and its git settings, which the job reads today, and with nothing another job left.
job_home() {
  for f in .docker/config.json .docker/cli-plugins .config/helm/registry/config.json .gitconfig; do
    [ -e "$HOME/$f" ] || continue
    (umask 077 && mkdir -p "$(dirname "$JOB/home/$f")") && cp -a "$HOME/$f" "$JOB/home/$f" ||
      echo "run-workflow: the home folder of $wf begins without $f"
  done
}

# job_docker_kind <workflow> <file>: "own" when the workflow needs a container service, "machine" when it
# must keep the machine's (docker-jobs.txt), else "none".
job_docker_kind() {
  k="$(awk -v wf="$1" '$1 == wf {print $2; exit}' "$here/docker-jobs.txt")"
  if [ -n "$k" ]; then
    echo "$k"
  elif grep -q -E '(^|[^a-z])(docker|kind|podman)([^a-z]|$)' "$2"; then
    echo own
  else
    echo none
  fi
}

# job_docker_start: a container service of the run's own, in a container whose network the job shares, so
# that a port a container publishes is on the job's localhost. It keeps its images in the run's folder. It
# sees the checkout, read only. It is asked inside its container: the path of its socket on the machine can be longer
# than a socket's name may be.
job_docker_start() {
  job_docker="ownci-docker-$job_id"
  src="${SRC:-$run/src}"
  mkdir -p "$JOB/docker/run" "$JOB/docker/data"
  # act's artifact and cache servers listen where that network reaches the machine.
  SERVE_ADDR="$(docker network inspect bridge --format '{{(index .IPAM.Config 0).Gateway}}' 2> /dev/null)" || SERVE_ADDR=""
  [ -n "$SERVE_ADDR" ] || SERVE_ADDR=172.17.0.1
  # shellcheck disable=SC2086 # the bound is a flag and its value, or nothing
  docker run -d --privileged --name "$job_docker" --label "$label" --label "ownci.job=$job_id" ${job_cpus:+--cpus $job_cpus} \
    -e DOCKER_TLS_CERTDIR= -v "$JOB/docker/run:/run/ownci" -v "$JOB/docker/data:/var/lib/docker" -v "$src:$src:ro" \
    "$JOB_DOCKER_IMAGE" dockerd --host=unix:///run/ownci/docker.sock \
    ${OWNCI_JOB_DOCKER_MIRROR:+--registry-mirror "$OWNCI_JOB_DOCKER_MIRROR"} > /dev/null || return 1
  n=0
  until docker exec "$job_docker" docker --host unix:///run/ownci/docker.sock version > /dev/null 2>&1; do
    n=$((n + 1))
    [ "$n" -lt 60 ] || return 1
    sleep 1
  done
}
