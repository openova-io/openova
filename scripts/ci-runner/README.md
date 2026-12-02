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
   branch is there as `origin/<branch>` (as `fetch-depth: 0`). A head that does not merge
   gets one status `ownci` = failure and nothing runs.
2. Lists the changed paths (merge base to head, renames as delete + add) and selects the
   workflows with `ownci select`: a `pull_request` trigger, its `branches` and `types`
   filters, its `paths` / `paths-ignore` filters (GitHub's pattern rules: `*`, `**`, `?`, `+`,
   `[]`, `!`), and **no `write` permission of any kind** at workflow or job level (image
   builds, releases, bots, PR comments never run). `not-run.txt` lists the workflows that
   apply but are not run here, with the reason. `selection-all.tsv` gives the decision and its
   reason for every workflow.
3. Writes the `pull_request` event (`synchronize`) from the pull request object of the API;
   its `base.sha` is the commit the merge was made on.
4. Posts `pending` for every selected job (`ownci queue`), then runs each workflow under act:
   light workflows in a job container (`ownci/ubuntu:24.04`), several at once
   (`OWNCI_PARALLEL`, default 4); the jobs of `host-jobs.txt` on the machine itself
   (`-P ubuntu-latest=-self-hosted`), one at a time (`/var/lib/ci/host.lock`). A workflow that
   uses kind runs alone among those (`/var/lib/ci/kind.lock`) and the clusters it leaves are
   deleted after it. A workflow runs once at a time on the machine
   (`/var/lib/ci/locks/<workflow>.lock`): act names a job's container after the workflow's and
   the job's names only, so two runs of one workflow would remove each other's container.
5. `ownci watch` runs act and reads its JSON log: one log per job, a status per job —
   `pending` when the job starts, `success` or `failure` when it ends. The context is the check
   name GitHub gives the job (its `name:` with the matrix values in it, or its id). The
   description names the result, the duration, the first failed step and the log path on the
   runner. A job whose `if:` is false gets `success` "skipped"; a job whose needed job failed
   gets `failure` "not run" (GitHub shows it as skipped). When two workflows have a job of the
   same name, their statuses share the context and it shows the worse of them.

Files: `/var/lib/ci/<pr>/<head sha>/<check name>.log` (one per job), `act-<workflow>.jsonl`
(act's raw log), and per run `run-<time>-<pid>/` with the checkout, the event,
`selection-all.tsv`, `results.tsv` and the output of each workflow.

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

`install.sh` installs Docker (docker-ce), act, Go, Helm, yq, kubectl, OpenTofu, kind, Node at
the versions of `versions.env` (each checked against its published checksum), sets the DNS
resolvers and pip's system install, builds `ownci` (`ownci/`, Go, standard library only) and
the image of the light jobs (`image/Containerfile`: catthehacker's `act-24.04` by digest, plus
Go, yq, kubectl, Helm, kind, gh, PyYAML and the command-line tools of GitHub's machine that
steps call). The tools a workflow pins (setup-go, setup-helm, setup-opentofu, ...) are still
installed by the workflow itself, as on GitHub.

No port is opened: act's artifact and cache servers listen on 127.0.0.1, and the runner
creates no Kubernetes Service of type NodePort.

## What it does not cover

- **Triggering.** A run starts by hand (`run-pr.sh <n>`); nothing watches pull requests for new
  heads yet.
- **Statuses are not check runs.** `ci-gate.yaml` judges the check runs and workflow runs of the
  Actions API and so cannot judge statuses: it is in `not-run.txt`.
- **Writing workflows.** Every workflow with a `write` permission is left out, so their
  read-only jobs (for example the `test` jobs of the controller builds) do not run either, and
  `cluster-template-drift.yaml` (`pull-requests: write`, a sticky comment) does not run.
- **merge_group, push, workflow_dispatch, schedule.** Only the `pull_request` event is played;
  the merge queue's own checks are not.
- **Repository secrets** other than `GITHUB_TOKEN` are not there: `redact-guard.yml` stops on
  the missing `PARTNER_REDACT_REGEX`.
- **The token.** The jobs get the statuses token as `GITHUB_TOKEN`. It can write to the
  repository, unlike GitHub's read-only token of a pull request, and it lacks `read:packages`,
  which GitHub's job token has with `packages: read`. The packages of `ghcr.io/openova-io`
  are private (an anonymous pull is refused), so without that scope `conformance-local`
  stops at Up (every chart pull of the kit answers 403) and the GHCR listing of
  `check-catalog-seed-lockstep.yaml` fails. Only heads of branches of this repository run
  (`run-pr.sh` refuses a fork).
- **GitHub does not enforce the statuses.** The live `main` has no branch protection and no
  active ruleset (`GET rules/branches/main` is empty), so whatever merges must read them.
- **`concurrency:`** is not applied by act; a new head of the same pull request does not cancel
  the run of the old one.
- **Artifacts and step summaries** stay on the machine (`run-*/artifacts/`); nothing is
  uploaded to GitHub.
