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
order: the priority file is read again at every turn, installs included) and starts when the
1-minute load is under `OWNCI_MAX_LOAD` (20), more than `OWNCI_MIN_FREE_GB` (16) GB of memory
are available, fewer than `OWNCI_MAX_LIGHT` (8) light workflows run, and 20 seconds have passed
since the last start. A light workflow first waits for the run of the same workflow that goes
on, so that it holds no place while it waits. The jobs of `host-jobs.txt` (the install check
`conformance-local` and `test-mesh-hermetic`, which bring two regions of the local pack up) run
on the machine itself, one at a time.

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
are in its `/etc/ownci/machine.env` (ci-runner-3: `OWNCI_MAX_LIGHT=14`, `OWNCI_MAX_LOAD=32`; the
memory rule unchanged). `relight.sh <pr>` hands the light workflows of a running head that have
not started yet to it.

**Time limits.** A job that runs longer than its `timeout-minutes` (90 minutes when its workflow
sets none, or an expression) is ended by `ownci watch`: its status becomes `error` "timed out on
the runner", the run of its workflow is stopped and its other unfinished jobs get `error` too;
the logs stay. `end-run.sh <pid> <sha> <description>` ends a run by hand, by its own process
tree, and the statuses of that run only: the timer's run's pending ones become `error` with the
description; a start by hand's own run (its folder under `/var/lib/ci/hand/`) turns its pending
"started by hand: ..." statuses into `error` "ended by hand: <description>", so a job the change
requires needs a start by hand again (and the timer's next run writes its command again). Then
`ci-gate` is posted with the hand rule, as the run's own paths post it.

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
6. `leak-check.sh` looks for every secret the workflow got in its job logs, act's log, its
   output and its artifacts (a token by its first 8 characters); a hit posts the failure
   status `ownci secret-leak`.
7. `ownci gate` posts `ci-gate` once the head's jobs have ended: `success` only when every
   other status of the head is `success`; the description names the red ones.

Files: `/var/lib/ci/<pr>/<head sha>/<check name>.log` (one per job), `act-<workflow>.jsonl`,
and per run `run-<time>-<pid>/` with the checkout, the event, the selection, `results.tsv`, the
output of each workflow and its artifacts.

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

## A start by hand: one workflow or one job as `workflow_dispatch` (`dispatch.sh`)

A job that GitHub runs only on a start by hand or in a merge group (`if: github.event_name !=
'pull_request'`; for example `handover-hermetic` of `conformance-local.yaml`, the hand-over
scenario) never runs in a pull request's run, and the merge queue is not played here. It is
started by hand, as root on a machine of the runner, on a pull request's head or on `main`:

```sh
# on a pull request's head: what `gh workflow run conformance-local.yaml --ref <its branch>` starts
OWNCI_DISPATCH=conformance-local.yaml OWNCI_DISPATCH_JOB=handover-hermetic \
  sh /opt/ownci/src/run-pr.sh <pull request number> [name=value ...]
# on main's head
OWNCI_DISPATCH=conformance-local.yaml OWNCI_DISPATCH_JOB=handover-hermetic \
  sh /opt/ownci/src/run-main.sh [name=value ...]
```

- **The event.** act plays `workflow_dispatch` from GitHub's payload: `ref`
  (`refs/heads/<branch>`), `inputs` (one string per `name=value` word), `workflow`, `repository`,
  `organization`, `sender`. The checkout is the commit itself on that branch (a pull request's
  head, not its merge with `main`), so `github.sha` is that commit. A job whose `if` is
  `github.event_name != 'pull_request'` runs; one whose `if` is `github.event_name ==
  'pull_request'` is skipped. Without `OWNCI_DISPATCH_JOB` every job of the workflow runs; with
  it, that job alone (act `-j`; a job that needs another is refused: start the whole workflow).
  A workflow without a `workflow_dispatch` trigger, or one of `not-run.txt`, is refused with the
  reason.
- **A check, never a release.** The secrets are those of `job-secrets.txt` for that workflow, as
  on a pull request: no `push-secrets.txt`, no job left out by `job-drop-push.txt`, no registry
  credential, no release key, no recorded `gh workflow run`; nothing is published.
  `run-push.sh -dispatch` stays the release side.
- **Where it runs.** On the machine where it is started, queued as a pull request's workflow: a
  job of `host-jobs.txt` on the machine itself through the host queue and the host lock, the
  others in the light queue. The jobs of a host workflow run one after another: each brings the
  local pack up under the same names.
- **Statuses.** On a pull request's head each job's result is a commit status under the job's
  name whose description starts with "started by hand". `ci-gate` is posted again when the start
  begins (pending while it runs) and when it ends, from every status of the head, the start's
  result among them, the worst winning, and from every context of the head's pull_request
  selection, made on the head merged into its base's head as the timer's run makes it
  (`hand_scope`; `dispatch_gate`: `ownci gate -expect selection-pr.tsv`; a matrix job counts by
  its name as written or the name of one of its combinations): a context the pull
  request's own run has not written yet is not ended, so `ci-gate` reads pending "the pull
  request's own run has not reported yet" and a start by hand never makes it green alone (a head
  the poller never runs keeps that). On `main` no status is written. Logs under
  `/var/lib/ci/hand/<pr>-<head>/` (the timer's folder of the head is not touched) and
  `/var/lib/ci/main/<sha>/`. A host start by hand that waits under the install hold
  (`host.hold`, not naming its pull request) says "held" in its statuses, as the timer's run does.
- **The gate.** A job that runs only on a start by hand has the third word `hand` in
  `host-jobs.txt` (`handover-hermetic`). The timer's run of a head never runs it and never writes
  over what a start by hand of that head wrote (`ownci status -keep-hand`). When the change
  touches a path the job names (the line `paths='...'` of its step `decide`, read from the
  workflow by `ownci hand`), `ci-gate` requires a start by hand of it: the job's status reads
  pending "needs a start by hand (`<command>`)", and `ci-gate` counts the job only by a status a
  start by hand wrote (`ownci gate -hand`), never by a skip. A change that touches none of its
  paths is not judged on it ("skipped"). The command is
  `OWNCI_DISPATCH=conformance-local.yaml OWNCI_DISPATCH_JOB=handover-hermetic sh /opt/ownci/src/run-pr.sh <pr>`.

`handover-hermetic` (`tests/hermetic/handover/handover.sh`) needs of the machine: a fixture
registry container `handover-parent-registry` (volume `handover-parent-data`) on the default
bridge that bind-mounts a folder of the job (so a job container cannot run it), one line of
`/etc/hosts` marked `# handover-hermetic` written and removed with `sudo -n`, yq, cosign and oras
installed into `/usr/local/bin` (yq and cosign at the runner's own versions), a `docker login
ghcr.io` with the registry pull credential, the network to the upstream registries, then two
regions of the local pack on the reduced kit (120 minutes at most). After a stopped run,
`run-workflow.sh` clears that registry and its volume with the pack's machines when the next host
workflow starts, and a host workflow clears them before its own second attempt.

**Leftovers (`sweep.sh`).** Before each attempt of a workflow the containers of dead runs go,
never a container of a run in progress on the machine, whoever started it: an `ownci watch`, a
live process with a mark in `/var/lib/ci/queue/running`, or a process that has the host lock
open while it is locked. A run's age is the time since it was admitted (its mark's), not since
it began to wait: a ticket that only waits in the queue owns no container (a waiting workflow
opens the host lock only to try it, under the admission lock, and closes it again when it is not
its turn; the sweep looks for the host lock's holders under that same lock). The sweeping run and
its descendants are left out (its `docker events` inherits the host lock), so what its own first
attempt left goes. A container goes when it is not an act job container or a registry cache and
was created more than 60 s before the oldest of those runs was admitted; one of a fixed name of
the workflow (`docker run --name`) whatever its age, since
the run holds that name's lock (a finished run of `intent-lock-apiserver.yaml` leaves
`lock-k3s`, and a kept one fails the next run, 9517). Only containers: no volume, no
network. On 4 December only an `ownci watch` counted, and a light workflow removed the registry
of a host job started by hand through the queue 16 minutes into it.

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
It builds and tests the release of `main` (`scripts/ci-runner` and `ownci`) under
`/opt/ownci/releases/<commit>/`, stages it on every machine, and only then switches each machine
by one rename of `/opt/ownci/current` (`/opt/ownci/src` and `/usr/local/bin/ownci` point into it),
so scripts and binary change together; it exits 1 naming the machine when a stage or a switch
fails, and a failed stage switches none. `/opt/ownci/deployed` names each machine's commit; the
poller copies no script or binary and logs a machine that runs another release. A release chain
that runs keeps its own `run-push.sh` but runs the new release for its next workflows: deploy
when no `ownci-push-*` unit runs, or check that chain's verdict after.

The tests of a release run in the repository's layout: `scripts/ci-runner` and the files of the
repository they read, listed in `test-reads.txt` (`.github/workflows/conformance-local.yaml`),
archived from the commit (`build_release`). A deploy-runner.sh older than that list archives
`scripts/ci-runner` alone, so run the one of the commit:
`git -C /var/lib/ci/repo.git show main:scripts/ci-runner/deploy-runner.sh > /root/deploy-runner.sh && sh /root/deploy-runner.sh`
(after a fetch of the mirror). `sh deploy-runner.sh -stage <folder> [<ref>]` runs that build and
its tests alone, from `OWNCI_GIT` (default `/var/lib/ci/repo.git`), and stages or switches no
machine. It writes only into a new folder it makes under `<folder>` (`release.XXXXXX`, made
by `mktemp -d`; `<folder>` is made when it is not there) and removes nothing else; it refuses `/`,
the folder it runs in (`.`), the home folder, `/var/lib/ci`, `/opt/ownci` and a folder that holds
a `.git`, before it writes anything (`test-deploy-stage.sh`).

The runner's tests run on every pull request that changes `scripts/ci-runner`
(`test-ungated-trees.yaml`): ownci's Go tests, and the shell tests `test-deploy-stage.sh`,
`test-dispatch.sh`, `test-hand-run.sh`, `test-queue.sh` and `test-sweep.sh`, each failing the step
on its own failure.

## What it does not cover

- **Statuses are not check runs.** `ci-gate.yaml` judges the Actions API's check runs, which
  never hold these statuses; it is not run, and `ownci gate` posts `ci-gate` in its place.
- **`mirror-tofu-providers.yaml`** is not run: its job `publish` pushes absent provider
  packages to ghcr.io on a pull request (no condition on the event), so its `test` and
  `regenerate` jobs do not run here either.
- **merge_group, schedule.** The `pull_request` event is played by the timer, `push` and
  `workflow_dispatch` by `run-push.sh` by hand (the release side), and `workflow_dispatch` as a
  check by a start by hand (`dispatch.sh`); the merge queue's own checks and the scheduled
  workflows are not: a job meant for a merge group is proven by a start by hand.
- **Secrets** other than those of `job-secrets.txt` are absent from pull request runs (the
  release keys are only in push mode; the Harbor robot token nowhere): every step that uses
  them is conditioned on another event, except where noted in a workflow's own log.
- **GitHub does not enforce the statuses.** The live `main` has no branch protection and no
  active ruleset (`GET rules/branches/main` is empty), so whatever merges must read them.
- **`concurrency:`** of a workflow is not applied by act; the timer's superseding takes its
  place for new heads.
- **Artifacts and step summaries** stay on the machine (`run-*/artifacts/`).
