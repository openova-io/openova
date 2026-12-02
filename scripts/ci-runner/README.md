# scripts/ci-runner — the repository's own CI runner

GitHub Actions is disabled for this repository's organization. This folder runs the
repository's **own workflow files** on a machine of ours with
[act](https://github.com/nektos/act), and writes the result of every job onto the pull
request as a **commit status** of its head commit (the statuses API works with Actions
disabled). Nothing runs on GitHub's runners and nothing runs under another account or in a
mirror repository. The checks are the workflows of `.github/workflows`, not a rewrite.

## What one run does

`sh run-pr.sh <pull request number> [workflow file ...]`, as root on the runner:

1. Fetches every branch and the pull request's head into `/var/lib/ci/repo.git`, clones it and
   checks out the merge of the head into the base (`HEAD^1` = base, `HEAD^2` = head), as
   GitHub's checkout of a pull request does; `origin` is the GitHub repository and every
   branch is there as `origin/<branch>` (as `fetch-depth: 0`).
2. Lists the changed paths (merge base to head, renames as delete + add) and selects the
   workflows with `ownci select`: a `pull_request` trigger, its `branches` and `types`
   filters, its `paths` / `paths-ignore` filters (GitHub's pattern rules: `*`, `**`, `?`, `+`,
   `[]`, `!`), and **no `write` permission of any kind** at workflow or job level (image
   builds, releases, bots, PR comments never run). `not-run.txt` lists the workflows that
   apply but are not run here, with the reason.
3. Writes the `pull_request` event (`synchronize`) from the pull request object of the API;
   its `base.sha` is the commit the merge was made on.
4. Posts `pending` for every selected job (`ownci queue`), then runs each workflow under act:
   light workflows in a job container (`ownci/ubuntu:24.04`), several at once
   (`OWNCI_PARALLEL`, default 4); the jobs of `host-jobs.txt` on the machine itself
   (`-P ubuntu-latest=-self-hosted`), one at a time (`/var/lib/ci/host.lock`).
5. `ownci watch` reads act's JSON log: one log per job, a status per job — `pending` when the
   job starts, `success` or `failure` when it ends. The context is the check name GitHub gives
   the job (its `name:` with the matrix values in it, or its id). The description names the
   result, the duration, the first failed step and the log path on the runner.

Logs: `/var/lib/ci/<pr>/<head sha>/<check name>.log`, act's raw JSON log per workflow
(`act-<workflow>.jsonl`), `results.tsv`, the selection (`selection-all.tsv`), the event.

## Install on a fresh machine (Ubuntu 24.04)

```sh
# from a checkout of the repository, on the machine, as root
sh scripts/ci-runner/install.sh
# the token: a file with the token alone, and act's secret file; root only
umask 077; mkdir -p /root/.config/ownci
printf '%s' "<token>" > /root/.config/ownci/token
printf 'GITHUB_TOKEN=%s\n' "<token>" > /root/.config/ownci/act.secrets
# one pull request
sh scripts/ci-runner/run-pr.sh 9475
```

`install.sh` installs Docker (docker-ce), act, Go, Helm, yq, kubectl, OpenTofu and kind at the
versions of `versions.env` (each checked against its published checksum), builds `ownci`
(`ownci/`, Go, standard library only) and the image of the light jobs
(`image/Containerfile`: catthehacker's `act-24.04` plus yq, kubectl, Helm, kind, PyYAML).
The tools a workflow pins (setup-go, setup-helm, setup-opentofu, ...) are still installed by
the workflow itself, as on GitHub.

No port is opened: act's artifact and cache servers listen on 127.0.0.1, and no Kubernetes
Service of type NodePort is created by the runner.

## What it does not cover

- **Triggering.** A run starts by hand (`run-pr.sh <n>`); nothing watches pull requests for new
  heads yet.
- **Statuses are not check runs.** `ci-gate` (`ci-gate.yaml`) judges the check runs and
  workflow runs of the Actions API and so cannot judge statuses: it is in `not-run.txt`.
- **Writing workflows.** Every workflow with a `write` permission is left out (27 of the 124
  pull-request workflows with `contents`/`packages`/`id-token` write, and
  `cluster-template-drift.yaml` with `pull-requests: write`), so their read-only jobs (for
  example the `test` jobs of the controller builds) do not run either.
- **merge_group, push, workflow_dispatch, schedule.** Only the `pull_request` event is played.
- **The token.** The token handed to the jobs as `GITHUB_TOKEN` is the one of the statuses: it
  can write to the repository, unlike GitHub's read-only token of a pull request. Only heads
  of branches of this repository run (`run-pr.sh` refuses a fork).
- **Repository secrets** other than `GITHUB_TOKEN` are not there (for example
  `PARTNER_REDACT_REGEX` of `redact-guard.yml`).
- **`concurrency:`** is not applied by act; a new head of the same pull request does not cancel
  the run of the old one.
