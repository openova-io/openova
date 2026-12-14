# scripts/ci-runner — the repository's own CI runner

GitHub Actions is disabled for this repository's organization. This folder runs the
repository's **own workflow files** on a machine of ours with
[act](https://github.com/nektos/act), and writes the result of every job onto the pull
request as a **commit status** of its head commit (the statuses API works with Actions
disabled). Nothing runs on GitHub's runners and nothing runs under another account or in a
mirror repository. The checks are the workflows of `.github/workflows`, not a rewrite.

## The trigger and the queue

`ownci-poll.timer` starts `poll.sh` every 2 minutes. It lists the open pull requests and checks
only those whose head branch is `wp/<ID>`, `fix/...`, `plan/update-...`, `wrong/...` or
`release-key-rotation/...` (the runner's own) and that were updated in the last
`OWNCI_MAX_AGE_DAYS` (3) days; every other one is ignored: no run, no status, a run of it that
goes on is stopped (its own units, by exact name), its old statuses stay. It leaves out forks
and drafts (GitHub's draft flag, a label with "draft" or "wip", a title that starts with draft
or wip), and starts `run-pr.sh` for every head that has no run yet, each in its own systemd unit
`ownci-run-<pr>-<sha>`, at most `OWNCI_MAX_ACTIVE` (12) at once, in this order:

1. the pull requests of `/var/lib/ci/queue/priority` (one number per line, written from outside
   and read at every poll), in that file's order: their new heads start at once, beyond the
   limit, whatever their branch or age;
2. branches `fix/`;
3. the oldest pull request.

A new head of a pull request stops the run of its old head and marks every status of the old
head that had not ended as `error` "superseded"; no status is ever written on a head from
another head's run.

Inside the runs, every workflow waits in the machine's queue (`/var/lib/ci/queue/`, the same
order: the priority file is read again at every turn, installs included) and starts, one
admission at a time on the machine (`queue.sh`), when more than `OWNCI_MIN_FREE_GB` (16) GB of
memory are available and:

- **a light workflow**: the 1-minute load is under the machine's vCPU count (`nproc`, 16; a
  machine's `OWNCI_MAX_LOAD` or `OWNCI_MAX_LOAD_BESIDE_HOST` can lower it, never raise it), no
  host workflow is in its bring-up (below), fewer than `OWNCI_MAX_LIGHT` (10; 6 beside an
  install) light workflows run, fewer job containers (`act-*`) than vCPUs run, and
  `OWNCI_LIGHT_GAP` (10) seconds have passed since the last start;
- **a host workflow** (the jobs of `host-jobs.txt`: the install check `conformance-local`,
  `test-mesh-hermetic`, `registry-drain` and the hermetic tests, which bring regions of the local
  pack up on the machine itself, one at a time): no light workflow waits there, and the 1-minute
  load is under half the vCPUs (8; `OWNCI_HOST_MAX_LOAD` can lower it), or, once it has waited
  `OWNCI_HOST_LOAD_WAIT` (1800 s) in the queue, under the vCPUs, so that light workflows holding
  the load between 8 and 16 do not hold it back for ever. Its admission starts its
  **bring-up**: `/var/lib/ci/queue/host.bringup` holds its end (`OWNCI_HOST_BRINGUP`, 600 s after
  the admission) and the pid of its `run-workflow.sh`; while that process lives and the end has
  not come, no light workflow starts on the machine, and `pick-light.sh` sends the light
  workflows of every head to the other machines first;
- **either**: the machine does not wait on its disk: "some avg10" of `/proc/pressure/io` (the
  share of the last 10 seconds in which some task waited for the disk) is under
  `OWNCI_MAX_IO_PRESSURE` (25 for a light workflow, 10 for a host one; a host one that has
  waited `OWNCI_HOST_LOAD_WAIT` in the queue is held to 25, as the light ones are, so a steady
  disk load they run beside does not hold it for ever; the queue's line every 5 minutes names
  the rule it waits on). On 4 December the
  machines stood at a load of 34 with 2 of 16 cores busy: that load was disk wait (iowait 25 to
  39 %, "some avg10" 38 %, about 900 synchronous writes a second on the system disk, 119 of 125
  GB of memory free), which the load rule reads as work. A machine whose kernel has no such file
  is judged by the load rule alone, and the workflow's output says so once.

Why (measured on 4 December, the host-job metrics and `admitted.log` of the three machines): the
light workflows beside an install were admitted under the load limit of 16, but the host
workflows had no load rule: 11 of 21 started at a load of 8 or more (up to 33, the next host
workflow of a run starting on the load of the one before it), and the loads then peaked at 13
to 69 (above 40 seven times), 1 to 51 minutes after the start. One admitted workflow can also
start a whole matrix before the load shows it. At a load of 31 a `docker run --rm
ownci/ubuntu:24.04 true` took 36.9 s (0.4 s at 8.6): act's own Docker calls passed their
deadlines. With the rules above those 11 host starts would have waited until the load fell
under 8 (an estimate, not a measurement: a few minutes, since the 1-minute load falls by about
two thirds a minute once the work before it ends, and the light-first rule already made them
wait for the light workflows queued there), and the 93 of 1,007 light admissions that came in
the first 10 minutes after a host admission would have gone to another machine (the bring-ups
of the three machines seldom overlapped), or waited at most those 10 minutes. A light
workflow first waits for the run of the same workflow that goes on, so that it holds no place
while it waits.

**Priority, light first (ruling 275).** While `/var/lib/ci/queue/priority` names pull requests,
only they run: a run of any other is stopped and its head waits behind them. On a machine an
install starts only when no light workflow waits there; up to 14 light workflows run on a
machine without an install, 6 beside one. `ci-gate` judges the light jobs alone and names the
install's state in its description (`ownci gate -exclude`); it is posted when the light
workflows have ended, and again when the install has. Every run plays its own copy of a
workflow, named `<name> #<pr> <head> <pid>` (act names its containers after that name), so one
workflow runs for several pull requests at once; the steps read the original name in
`GITHUB_WORKFLOW`. `stop-runs.sh` ends every run of a machine by its process trees.

**The light machine.** A line `<name> <address> light` in `/etc/ownci/machines` makes that
machine run no head and no install: `run-pr.sh` of the install machines hands it their light
workflows (`light-remote.sh`: the run folder is copied there once per run, the workflow runs in a
unit of its own in that machine's queue, the priority file first, and its output, job logs and
results come back; when it does not answer, the workflow runs where its head runs). Its limits
are in its `/etc/ownci/machine.env` (ci-runner-3: `OWNCI_MAX_LIGHT=14`; its `OWNCI_MAX_LOAD=32`
no longer counts above its 16 vCPUs; the memory rule unchanged). `relight.sh <pr>` hands the light workflows of a running head that have
not started yet to it.

**Time limits.** A job that runs longer than its `timeout-minutes` (90 minutes when its workflow
sets none, or an expression) is ended by `ownci watch`: its status becomes `error` "timed out on
the runner", the run of its workflow is stopped and its other unfinished jobs get `error` too;
the logs stay. `end-run.sh <pid> <sha> <description>` ends a run by hand, by its own process
tree.

## Registry caches (`regcache.sh`)

The install check pulls every image of the kit at each install, on two regions. `regcache.sh`
keeps one pull-through cache per upstream the pack's registry file names (ghcr.io with the
registry pull credential, quay.io, registry.k8s.io, mirror.gcr.io, registry-1.docker.io), each a
`registry:2` on the machine's docker0 address (not reachable from outside the machine), its
blobs under `/var/lib/ci/regcache/` between runs. `run-workflow.sh` hands the pack a registry
file with each cache before the upstream it stands for (`LOCAL_PACK_REGISTRY_MIRROR`, an
optional input of `scripts/local-pack.sh`; unset, the pack's registry file is the one it always
wrote): every image keeps its name and digest, only its bytes come from the cache. A checkout
whose `local-pack.sh` does not read that input yet (before this change is on main) gets the same
two-line change in its run folder (`pack-mirror-shim.awk`), and the run's output says so. The
charts Flux pulls (OCI `HelmRepository` of ghcr.io) do not go through the caches: Flux's source
controller fetches them itself and does not read the machines' registry file.

`host-metrics.sh` samples the machine during an install (network bytes, load and CPU every 10
seconds; the image events of the pack's clusters every minute) into the run folder.

## What one run does

`sh run-pr.sh <pull request number> [workflow file ...]`, as root (the timer, or by hand):

1. Fetches every branch and the pull request's head into `/var/lib/ci/repo.git`, clones it and
   checks out the merge of the head into the base (`HEAD^1` = base, `HEAD^2` = head), as
   GitHub's checkout of a pull request does; every branch is there as `origin/<branch>`. A
   head that does not merge into its base gets no run and no status.
2. Selects the workflows (`ownci select`): a `pull_request` trigger, its `branches` and `types`
   filters, its `paths` / `paths-ignore` filters (GitHub's pattern rules: `*`, `**`, `?`, `+`,
   `[]`, `!`), merge base to head. A workflow that asks to write runs as GitHub ran it on a
   pull request: its push, sign and release steps are conditioned on another event or on
   `main`. `not-run.txt` keeps out what applies and must not run here; `step-drop.txt` names a
   step left out of a workflow (run from a copy). `selection-all.tsv` gives every decision.
3. Writes the `pull_request` event (`synchronize`) from the pull request object of the API.
4. Posts `pending` for every selected job and for `ci-gate`, then runs each workflow under act:
   light workflows in a job container (`ownci/ubuntu:24.04`), host workflows on the machine. A
   workflow runs once at a time on the machine (act names a job's container after the
   workflow's and job's names only); one that uses kind runs alone among those and the
   clusters it leaves are deleted.
5. `ownci watch` runs act and reads its JSON log: one log per job, a status per job — `pending`
   when it starts, `success` or `failure` when it ends. The context is the check name GitHub
   gives the job (its `name:` with the matrix values in it, or its id); the description names
   the result, the duration, the first failed step and the log on the runner. A job whose `if:`
   is false gets `success` "skipped"; a job whose needed job failed gets `failure` "not run".
   Two workflows with a job of the same name share the context; it shows the worse.
   **Slow Docker is not the change's failure.** act gives up removing a job's container after
   60 s ("Delete .../containers/<id>?force=1&v=1: context deadline exceeded"; 5 % of the jobs at a
   load under 8, 9 % at 16 to 24, on 4 December) and then stops before the jobs of the workflow's
   later stages ("Error occurred running finally ... (original error: <nil>)", exit code 1):
   - a job whose steps all succeeded is `success` whatever act's cleanup answered, and a workflow
     whose every job is so judged passes (exit code 0, also for a release chain);
   - a job act never reached is `success` "skipped" when its `if` is false with certainty on the
     event and this run's results (a chain of `&&` with a false comparison of
     `github.event_name`, `needs.<id>.result` or a string; or no status function and a skipped
     need), the term named in the description; any other such job makes the workflow run once
     more;
   - the run once more does not start a job that already succeeded: `ownci watch` keeps it with
     its outputs (`kept-<workflow>.jsonl` of the run folder), `ownci keep` puts in its place a
     stub on the machine itself (`runs-on: ownci-kept`, no container) that writes the same
     outputs, so act hands them to the jobs that need it, and its status stays the first
     success. act maps `ownci-kept` to the machine (`-P ownci-kept=-self-hosted`) only in a run
     where `ownci keep` replaced a job, and `ownci keep` refuses a workflow with a job of its own
     on `ownci-kept`, so such a job never runs outside a container. A matrix job, a call of a
     reusable workflow, or one whose outputs are not exactly
     `${{ steps.<id>.outputs.<name> }}` of a `run:` step, runs again;
   - the run once more names its containers as the first try did, so it starts only when every
     container and volume of the first try is gone (`leftovers.sh`: removed by their exact
     names and the run's label, waited for at most `OWNCI_GONE_WAIT`, 120 s; only Docker's own
     answer "No such container" / "no such volume" says one is gone: a docker call that timed
     out or failed leaves it there, and a listing of the label that did not answer is asked
     again); every run's containers and volumes go the same way when it ends;
   - when that wait ends with one left, when a job ended while the disk was full and its
     containers were still there (or a fourth time: `OWNCI_DISK_REQUEUE`), when a job still met a
     container Docker was removing ("removal of container ... is already in progress", "volume is
     in use"), or when act stopped in a cleanup again before a job whose `if` cannot be read, the
     job could not be run for a reason that is the runner's. Its status is written once, `error`
     **"runner error, not the change's: <cause in a few words>; by hand: sh
     /opt/ownci/src/run-pr.sh <pr> <workflow>"** (the cause is shortened, never the command, to
     fit GitHub's 140 characters; a context two workflows share names its parts first, as
     always). It is final for the run: `ci-gate` counts it red, naming it, and ends; nothing starts
     the workflow again by itself. A job of that try that had a result of the change (a failure,
     or a success that is not kept) keeps it; only the jobs with none are the runner's.
   - **Nothing runs it again by itself.** A runner that decides every merge stays simple enough
     to be right: a workflow started again by the poll needed a count per head, a wait on other
     machines and a `ci-gate` that waits, and each of those could end green on a red change or
     pending for ever. The cause, the machine's load, is bounded by the admission above.
   - **By hand**: the command of the status, on the machine of the head (its `.machine` on
     ci-runner-1, or the poll's log) once the head's run has ended, runs that workflow again for
     the same head and writes its jobs with their real result. A context it shares with a
     workflow it does not run is combined from every part of the head's selection, the others'
     from the head's earlier runs (`ownci earlier`), and is error when those give none, never
     success from one part.
6. `leak-check.sh` looks for every secret the workflow got in its job logs, act's log, its
   output, its artifacts and the outputs of its kept jobs (`kept-<workflow>.jsonl`, raw values
   act does not mask; a token by its first 8 characters); a hit posts the failure
   status `ownci secret-leak`.
7. `ownci gate` posts `ci-gate` once the head's jobs have ended: `success` only when every
   other status of the head is `success`; the description names the red ones. A command that
   posts (`ownci status`, `gate`, `restate`, `supersede`, `queue`, `watch`) tries each of its
   posts and exits 1 when a status is not on GitHub as it last wrote it (for `watch`: a job whose
   last post failed). `run-pr.sh` never stops on a failed post: it logs it with the command
   that posts it by hand, makes every later post all the same (`ci-gate` last, whatever
   `restate` did), and exits 1 at its end. A context shared by several workflows one part of
   which is a runner's error keeps "runner error, not the change's" and the by-hand command
   in its description, whoever writes it (`watch` or `restate`): the cause is shortened, then
   the list of parts, to fit GitHub's 140 characters.

Files: `/var/lib/ci/<pr>/<head sha>/<check name>.log` (one per job), `act-<workflow>.jsonl`,
and per run `run-<time>-<pid>/` with the checkout, the event, the selection, `results.tsv`, the
output of each workflow and its artifacts.

**The copies of the checkout (1.3 GB, 13,000 files and a 690 MB `.git`), measured on 4
December.** `light-remote.sh` copies the run folder to another machine once per run and machine
(a lock and a marker): 85 copies, 4 s median, 7 s at the 90th percentile, 19 s at most. Each job
that checks out gets its own copy from act (`docker cp` into the job's own volume), and keeps
it: a job writes into its checkout (builds, `node_modules`, chart dependencies), so one shared
read-only copy is not GitHub's checkout, act's `--bind` shares one writable folder among all
the jobs of a workflow, and the machines' ext4 has no copy-on-write clone (`cp --reflink`). That
copy took 8 s median at a load under 8 and 10 to 11 s at 16 or more (90th percentile 17 s, and
23 to 26 s): it hardly grows with the load. What grows is Docker itself: creating a job's container took
1 s median at a load under 8 and 6 s at 24 or more (90th percentile 25 and 92 s, at most 228
s), and removing it reached act's 60 s limit. So the copies stay as they are, and the admission
rules above keep the load from where Docker slows down. (The 184 s of the job that failed on
pull request 9564 were 102 s of container creation, 15 s of copy, 6 s of steps and 60 s of a
removal that did not end.)

## Tokens and secrets (`job-secrets.txt`)

The statuses token (`/root/.config/ownci/token`) writes the statuses and is no job's token,
except where a job fails without any token and needs no package (read calls only:
`infra-local-tofu.yaml` and `test-bootstrap-kit.yaml`, whose `setup-kustomize` lists releases
through the GitHub API). A job gets **no** `GITHUB_TOKEN` otherwise; the repository is public.
The registry pull credential (`/etc/ownci/ghcr-pull.token`) logs the host's docker and helm in
to ghcr.io (`registry-login.sh`) and is the job token of the `packages: read` workflows that
read our private packages with `github.token` themselves: `conformance-local`,
`test-mesh-hermetic`, `chart-tests-pr`, `check-chart-annotations`,
`check-catalog-seed-lockstep`, `check-controller-image-tag-freshness`,
`check-image-pins-resolvable`. `conformance-local.yaml` reads `GHCR_PULL_TOKEN` when it is set,
so once that is on main its job token and its registry credential are two values.
`redact-guard.yml` gets `PARTNER_REDACT_REGEX` from `/etc/ownci/partner-redact.regex` (root
only), built from the lists of private names of the private workspace; a name that already
matches a file of main is left out of it and listed for a person in
`/etc/ownci/partner-redact.main-matches`. No secret value is in this repository.

Every job on this machine can reach every file on it (light jobs have the Docker socket, host
jobs run as root), so a secret on the machine is as safe as the code of the pull requests that
run: only heads of branches of this repository run (`run-pr.sh` refuses a fork).

## Push mode: releasing main (`run-push.sh`)

GitHub Actions is disabled for the organization, so the workflows that GitHub started on a push
to `main` (the releases) run here, by hand, one chain at a time (`/var/lib/ci/push.lock`):

```sh
OWNCI_PUSH_DRY=1 sh scripts/ci-runner/run-push.sh <commit on main>   # what it would run and publish
sh scripts/ci-runner/run-push.sh <commit on main>                    # the release chain
sh scripts/ci-runner/run-push.sh -dispatch blueprint-release.yaml blueprint=powerdns tree=platform
```

A commit whose message holds `[skip ci]` starts nothing, as on GitHub. `-dispatch` starts the
chain with a `workflow_dispatch` on `main`'s head: the pipeline's own way to release a chart of
`main` again when its release commit was lost ("Start its release again: gh workflow run ...").

- **Selection.** The paths the commit changed (first parent to it) against each workflow's
  `on.push` branches and paths (`ownci select -event push`). Those named in `push-run.txt` run, in
  that order: `blueprint-release.yaml`, then the image builds with their deploy jobs. Every other
  selected workflow is listed with its reason; a workflow that writes nothing (a check) is not
  run in push mode.
- **The run.** act plays the push event from a checkout of the commit (`GITHUB_REF`
  `refs/heads/main`); no commit status is written on `main`. Jobs listed in `job-drop-push.txt`
  are left out: `warmup-bastion-harbor` (it writes to the bastion's Harbor; never run here).
- **Follow-ons.** In push mode the job image's `gh` (`image/gh-dispatch.sh`) records
  `gh workflow run ...` instead of calling GitHub, and the runner starts that workflow next, as a
  `workflow_dispatch` on `main`'s head (umbrella-follow's release of `bp-catalyst-platform`, the
  deploy job's chart bump). A release commit on `main` without `[skip ci]` is queued as a push.
  The same `gh` answers the Actions runs API from the runner (this run, its one job, no other
  run of the workflow), which the umbrella's sibling-build gate reads; and the versions of a
  container package (`/orgs/<org>/packages/container/<name>/versions`, read by
  `scripts/lib/ghcr-tags.sh`) from the registry's own tag list with the job's registry login,
  since the runner's API token has no `read:packages`. So the gate's hard check, that every
  catalogue pin is in the registry (`check-catalog-seed-lockstep.sh --check-ghcr`), runs. The chain stops at the first workflow that fails and names what it did not start.
- **Secrets (`push-secrets.txt`).** The registry credential is only the registry login:
  `run-workflow.sh` points the workflows' ghcr.io logins (`docker/login-action`,
  `helm registry login`) at `OWNCI_REGISTRY_TOKEN`; `GITHUB_TOKEN` (what `github.token` is) is
  the runner's API token. `RELEASE_WRITER_KEY` is the runner's own deploy key
  `release-writer (ci-runner-1)`; `RELEASE_COSIGN_KEY` and `RELEASE_COSIGN_PASSWORD` are the
  runner's release signing key (rotated by pull request 9494). The leak check runs on every
  workflow's output: a token by its first 8 characters, a key file by each line of its body.
- **Signing.** There is no Actions identity token, so `sign-and-attest` signs and attests with
  the release key only and verifies both against `keys/release-cosign.pub`. Until `main` has
  the rotated public half and that action, the runner puts them in each push run's checkout and
  says so in the run's output.
- **Actions replaced (`uses-map.txt`, every mode).** act's artifact server answers
  `actions/upload-artifact@v4` and not `@v7` ("Unexpected end of JSON input"); the runner runs
  `@v4` where a workflow names `@v7` (the inputs the repository uses mean the same in both).
- **Logs.** `/var/lib/ci/push/<commit>/`: one log per job, `results.tsv`, the run folders
  (checkout, event, selection, `out-<workflow>.txt`).

## Install on a fresh machine (Ubuntu 24.04)

```sh
# on the machine, as root, from a checkout of the branch or of main
git clone --depth 1 https://github.com/openova-io/openova.git /opt/ownci/repo && cd /opt/ownci/repo
umask 077; mkdir -p /root/.config/ownci /etc/ownci
printf '%s' "<statuses token>" > /root/.config/ownci/token
printf '%s' "<registry pull credential>" > /etc/ownci/ghcr-pull.token
printf '%s' "<partner pattern>" > /etc/ownci/partner-redact.regex   # redact-guard (job-secrets.txt)
sh scripts/ci-runner/install.sh               # tools, image, ownci, registry login, units
```

**The first machine** (ci-runner-1) also polls and releases:

```sh
# push mode: the deploy key and the release signing key, made on the machine (never printed)
ssh-keygen -q -t ed25519 -N '' -C 'release-writer (ci-runner-1)' -f /etc/ownci/release-writer
sh scripts/ci-runner/run-pr.sh 9475           # one pull request by hand
systemctl enable --now ownci-poll.timer       # then every open pull request
```

**More machines** (ci-runner-2, ci-runner-3: same size, image, network and security group).
One queue, on the first machine: `poll.sh` gives each head to one machine, whole (its light
workflows and its install; its statuses written there, once per job), starts it there over
ssh on the private network and copies its logs back when it ends; a run lost with its machine
is queued again (see the header of `poll.sh`). For each new machine:

1. On it: the install above, without the first machine's steps; its `ownci-poll.timer` stays
   disabled. `install.sh` ends by writing `/var/lib/ci/.installed`, and no run is given to a
   machine without it.
2. On the first machine: a key for the others (`ssh-keygen -t ed25519 -f /root/.ssh/ownci_workers`,
   its public half in the new machine's `/root/.ssh/authorized_keys`), a line
   `<name> <private address>` in `/etc/ownci/machines` (and `<own name> local` for itself), and
   `sh scripts/ci-runner/worker-files.sh <private address>`: it copies the three root-only files
   above and fills the new machine's registry caches and act's caches from its own, over the
   private network. The release keys never leave the first machine: releases run there alone.

`install.sh` installs Docker, act, Go, Helm, yq, kubectl, OpenTofu, kind, Node at the versions
of `versions.env` (each checked against its published checksum), sets the DNS resolvers and
pip's system install, builds `ownci` (Go, standard library only) and the job image
(`image/Containerfile`), logs the host in to ghcr.io and installs the systemd units. No port is
opened: act's artifact and cache servers listen on 127.0.0.1, and the runner creates no
Kubernetes Service of type NodePort.

## Deploying a merged runner change (`deploy-runner.sh`)

The machines run the runner of `main`. A change is made in a small pull request off `main`,
reviewed and merged, then deployed by hand on ci-runner-1: `sh /opt/ownci/src/deploy-runner.sh`.
It builds and tests the release of `main` (`scripts/ci-runner` and `ownci`: `go test`, `test-queue.sh
rules`, `test-leftovers.sh`, `test-run-workflow.sh`, `test-run-pr.sh`, `test-leak-check.sh`) under
`/opt/ownci/releases/<commit>/`, stages it on every machine, and only then switches each machine
by one rename of `/opt/ownci/current` (`/opt/ownci/src` and `/usr/local/bin/ownci` point into it),
so scripts and binary change together; it exits 1 naming the machine when a stage or a switch
fails, and a failed stage switches none. `/opt/ownci/deployed` names each machine's commit; the
poller copies no script or binary and logs a machine that runs another release. A release chain
that runs keeps its own `run-push.sh` but runs the new release for its next workflows: deploy
when no `ownci-push-*` unit runs, or check that chain's verdict after.

## What it does not cover

- **Statuses are not check runs.** `ci-gate.yaml` judges the Actions API's check runs, which
  never hold these statuses; it is not run, and `ownci gate` posts `ci-gate` in its place.
- **`mirror-tofu-providers.yaml`** is not run: its job `publish` pushes absent provider
  packages to ghcr.io on a pull request (no condition on the event), so its `test` and
  `regenerate` jobs do not run here either.
- **merge_group, schedule.** The `pull_request` event is played by the timer, `push` and
  `workflow_dispatch` by `run-push.sh` by hand; the merge queue's own checks and the scheduled
  workflows are not.
- **Secrets** other than those of `job-secrets.txt` are absent from pull request runs (the
  release keys are only in push mode; the Harbor robot token nowhere): every step that uses
  them is conditioned on another event, except where noted in a workflow's own log.
- **GitHub does not enforce the statuses.** The live `main` has no branch protection and no
  active ruleset (`GET rules/branches/main` is empty), so whatever merges must read them.
- **`concurrency:`** of a workflow is not applied by act; the timer's superseding takes its
  place for new heads.
- **Artifacts and step summaries** stay on the machine (`run-*/artifacts/`).
