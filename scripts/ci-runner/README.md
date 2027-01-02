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

A new head of a pull request stops the run of its old head, and the poll then marks the old head with one
status: its `ci-gate` becomes `error` "superseded by the new head ...". Its checks that had not ended stay
`pending`: nothing reads them, and one write for each of them spent the login's hourly budget at GitHub
(5,000 calls). No status is ever written on a head from another head's run. The marks are the last work of a poll, after the new runs have started; a poll
begins no further head after `OWNCI_MARK_SECONDS` (60), and a file `.supersede-owed` in the old head's
folder tells the next poll what is left. `test-poll.sh` checks this order.

When that budget is spent (403 or 429 with `x-ratelimit-remaining: 0` or a `retry-after`), the first read of a
poll says so: the poll ends 0 with one line that names the time of the reset, and stops and starts nothing. Any
other refusal ends the poll as a fault (22).

Inside the runs, every workflow waits in the queue of the machine that runs it (`/var/lib/ci/queue/`, the same
order: the priority file is read again at every turn, installs included) and starts when the
1-minute load is under `OWNCI_MAX_LOAD` (twice the machine's cores: 32 with 16 cores, 16 with 8), more
than `OWNCI_MIN_FREE_GB` (16) GB of memory are available, fewer than `OWNCI_MAX_LIGHT` (half the
machine's cores, at least 2: 8 with 16 cores, 4 with 8) light workflows run, and `OWNCI_LIGHT_GAP` (10) seconds have passed since the last start. While an install
runs on the machine, the load limit is `OWNCI_MAX_LOAD_BESIDE_HOST` (16) and the number is
`OWNCI_MAX_LIGHT_BESIDE_HOST` (6, or `OWNCI_MAX_LIGHT` when that is less). A value in the machine's `/etc/ownci/machine.env` wins; the common line
below asks the machine itself, so it judges by the same numbers. A light workflow first waits for the run of the same workflow that goes
on, so that it holds no place while it waits. The jobs of `host-jobs.txt` (among them the install
checks `conformance-local` and `test-mesh-hermetic`, which bring two regions of the local pack up,
and `registry-drain`) run on a machine itself, one at a time on each machine.

**Where a host workflow runs.** All host workflows of a head queue at once, each on the machine
where it starts soonest (`host-run.sh`, `pick-host.sh`: fewest host workflows running and waiting
(a release chain that runs there counts as one, and so does a workflow of the same run that was just
sent there), memory over the floor, no light workflow waiting, then the load; the head's own machine unless
another is better). A machine with less than `OWNCI_MIN_DISK_GB` (40) of free disk is passed over.
Choosing takes nothing: the one place of a machine is `host.lock`, taken by that
machine's own admission, so a machine never runs two and the cleanup of the local pack's leftovers
meets no other. A host workflow that waits looks every `OWNCI_HOST_REPICK` (120) seconds for a
machine where it would start now; it then gives its ticket up itself (exit 77, nothing of it has
run) and is placed again. Its age goes with it. Before each new placement there is a pause that grows to a
minute, and after `OWNCI_HOST_MOVES` (20) moves the workflow ends with an error that says so.

**Priority, light first (the install-after-merge rule: the install is judged on main after merges and gates no merge).** While `/var/lib/ci/queue/priority` names pull requests,
only they run: a run of any other is stopped and its head waits behind them. On a machine an
install starts only when no light workflow waits there, or when the head's host work has waited
`OWNCI_HOST_MAX_WAIT` (1200) seconds, once for all host workflows of the head (`OWNCI_HOST_SINCE`; on 17 December the light queue was never empty and the
host workflows the merge gate needs waited for hours); up to `OWNCI_MAX_LIGHT` light workflows run on a
machine without an install, at most 6 beside one. A heavy workflow (`heavy-workflows.txt`:
`<workflow> <others>`; `test-bootstrap-api-integration.yaml` with 6) starts only when at most
`<others>` light workflows run, and while it runs the machine takes no more than that; a light
workflow does not wait behind the ticket of a heavy workflow that cannot start because another
heavy one runs (that ticket is first again as soon as the running one ends). `test-queue.sh`
checks the gap between starts, both of these rules and the limits that follow the cores, `test-host-place.sh` the place of a host
workflow. `ci-gate` judges every job but those of the skipped install checks and names their state in its
description; it is posted when the light workflows have ended, and again
when the host workflows have.

**The install-after-merge rule.** A line of `host-jobs.txt` whose third word is `install` is an
install check: `conformance-local` (the whole local install), `test-mesh-hermetic` (45 to 50
minutes on a machine) and `registry-drain` (about 21). Every chart change selected the mesh test,
and a machine runs one host workflow at a time, so the host lane carried about five mesh runs in 50
minutes for the whole repository. An install check gates no single pull request and is judged on
main after merges (the next section; `run-main.sh -install` runs each on main's head by hand and
exits 1 when one did not pass or selected no job). On a pull request its jobs are written as success "skipped: the install is judged on main
after merges" and do not run (`run-pr.sh`; `stop-installs.sh` ends one that runs), with two
exceptions:

- the pull request changes the check's own inputs: its workflow file and the GitHub path filters
  after the word `install` (`ownci installs -changed`, written to the run's `install-own.txt`),
  as nothing else proves that change before it merges;
- `/var/lib/ci/queue/install-prs` on the machine lists the pull request (one number per line,
  written by hand).

In both the check runs on the head and `ci-gate` judges it like every other job.

**One record says what a round does not run.** `ownci skip -run <run folder> -workflow <file>` moves the workflow, with
every job it has, from the run's `selection.tsv` to `skipped.tsv` beside it. `run-pr.sh` and `stop-installs.sh` skip with
it and in no other way, and `ownci gate` and `ownci settle` read that file and no list of their own. So a skipped job is
never waited for, a workflow taken out in any other way keeps `ci-gate` at `pending`, and a job that still runs is judged
even when the file names it. `TestARoundOfThisRepositoryIsGreenWhenAllThatRanIs` plays `run-pr.sh` on this repository's
own workflows and fails when the two part.

Which workflows are skipped is said by the lines of `host-jobs.txt` with the word `install`, read from the deployed
runner, never from the pull request's checkout: a pull request cannot take its own check out of its round, only a merged
change and a deploy can. **A wrong line there costs a check**: every job of that workflow stops running on pull requests,
`ci-gate` is green without it and names it as "not judged, install", and a fault it would have
found is seen on main at the earliest.

**The long tests on main (`main-tests.txt`, `ownci main-judge`).** `test-mesh-hermetic` and
`registry-drain` run by themselves, once per batch of merges. At every poll `poll.sh` asks
`ownci main-judge`, which keeps what it knows in `/var/lib/ci/main/judge/<test>.json`:

- **The batch.** All commits since the last judged one, up to the one the newest release chain builds
  (`push/last-main`), get one run, on that commit, when one of them changes a path of the test's own
  `pull_request` filter; else they are as good as the commit before them. Merges during a run are
  the next batch. Each test has one run at a time (unit
  `ownci-main-<test>-<commit>`, output in `main/judge/runs.log`), as a host workflow on the machine
  where it starts soonest, behind the pull requests' host workflows.
- **Red, green, no verdict.** Red is a job that failed. A run that was stopped or lost, ran out of
  time, or failed twice in a setup step (docker.io's rate limit) has no verdict: it is not red and
  runs again after 30 minutes, then after 60, up to 6 hours.
- **The change that caused it.** After a red the runs halve the range between the last green commit
  and the red one until one change is left. That change runs once more: a second red names it, a
  green clears it. When no change is left, the red commit itself runs again: only its own green takes
  its red back. While main moves on, a run of the search and one of the new head take turns.
- **The hold.** `run-push.sh` starts `cut-release-candidate.yaml` only when each test is green on the
  commit it is cut from (`base=`, else `commit=`, else main's head): a green run of that commit, or of
  one with no change of the test's paths between the two, and no red one in that stretch that has not
  passed since. Never run, still running, stopped, out of time, unreadable: held. Main red: held, with
  the change's name. A cut with `dry_run=true` is not held. A cut that names no commit gets
  `base=<main's head at that moment>` added: what was judged is what is cut, also after a wait.
- **To lift a hold.** The only lift that leaves a record is a merged change of `main-tests.txt` (the
  test's line taken out) and a deploy; a list without any test holds every cut. Taking a state file
  away lifts nothing: the test must then have a new green run. A test that hangs has no verdict and
  holds until it is repaired. A commit behind the last green one that never had a run gets none any
  more: name a later base.
- **A held cut is no failure.** Its chain says "HELD", goes on, and ends with the line "ENDED WITH A
  HELD CUT" and exit 3 (`ownci chain-judge`: 1, not green). A cut with
  `release=true` waits in `push/held-cuts`: its commit runs before newer ones, and the poll starts it
  once it is green, before the next batch's chain. A cut that starts drops the older ones; a line taken
  out by hand is not cut.

`ownci main-judge -tests /opt/ownci/src/main-tests.txt -hold -commit <commit>` prints the state at any
time (exit 1: held). What it does not do: it reverts nothing; a second change that breaks main while it is red
is searched for only after main was green in between; and a red at the very first run has no green
commit before it, so it names no change. A repair that touches none of a test's paths starts no
run of it: then only the state file taken away by hand (`main/judge/<test>.json`) judges anew. `conformance-local` has no path filter and still runs
on main by hand.

Every run plays its own copy of a
workflow, named `<name> #<pr> <head> <pid>` (act names its containers after that name), so one
workflow runs for several pull requests at once; the steps read the original name in
`GITHUB_WORKFLOW`. `stop-runs.sh` ends every run of a machine by its process trees.

**The light machine.** A line `<name> <address> light` in `/etc/ownci/machines` makes that
machine run no head and no install: `run-pr.sh` of the install machines hands it their light
workflows (`light-remote.sh`: the run folder is copied there once per run, the workflow runs in a
unit of its own in that machine's queue, the priority file first, and its output, job logs and
results come back; when it does not answer, the workflow runs where its head runs). The unit there runs under a
lease: every look of `light-remote.sh` renews it, and a unit whose lease nobody renewed for
`OWNCI_LIGHT_LOST` (180) seconds ends by itself, so a run whose first machine is gone keeps no
machine busy. The first machine gives up after the looks of the same time, which can take up to
about 280 seconds; when the contact is back before that and the lease has ended the unit, the
workflow runs again on the first machine too, and nothing of the ended one's results is taken. Its limits
are in its `/etc/ownci/machine.env` (for example `OWNCI_MAX_LIGHT=14`; without `OWNCI_MAX_LIGHT` and
`OWNCI_MAX_LOAD` there, both limits follow its cores). `relight.sh <pr>` hands the light workflows of a running head that wait in
its own machine's queue to it (for a machine that takes no part in the common line below). The unit there is kept when it fails, until its exit status is read: a unit
that systemd has unloaded answers with status 0.

**One line for all machines (`light-run.sh`, `ownci turn`).** A light workflow of a pull request is bound
to a machine only when that machine has room for it, not when its round begins: any machine with room
takes the next one of any round. It is a work queue with one owner per workflow and a lease, at-least-once
start and one result that counts:

- `run-pr.sh` starts one `light-run.sh` for each light workflow and waits for all of them before the
  gate, wherever they run. That process owns its workflow until the end; nobody else acts on an answer.
- The queue is on the first machine, as the claims and the ledger are: `ownci turn`, one state file under one
  lock (`/var/lib/ci/queue/turn/`). It answers `go <machine> <number>` or `wait`. Only the first
  workflow of each machine's line (`queue/any/`) asks, about every two seconds. The number stands for the
  place alone: the machine names the ones that arrived, and one that did not arrive in two minutes holds none.
- The order is the one above: the priority file, `fix/`, then age; inside a round the longest goes first (below).
  Each answer brings the priority file's content to the asking machine (`queue/any.priority`).
- A machine says itself how many it would admit now (`pick-light.sh -probe`, by the rule of its own queue,
  so its `machine.env` stays the one place of its limits). It gets one when it has a place, no light workflow
  waits there and fewer than two are on their way. A heavy workflow goes to the machine with the fewest
  others, one at a time on each.
- That machine's queue keeps the last word. A workflow that was not admitted there in `OWNCI_TURN_WAIT` (90; heavy
  900) seconds gives its ticket up (exit 77, nothing of it has run) and waits in the common line again, with its age.
- A place is held by a workflow that runs, not by one that waits: when another one on that machine holds the service
  containers, kind, a fixed port or a container name that the workflow needs, it gives its place up before anything of
  it has run (exit 78) and goes to another machine. When no other is left, it waits on its round's machine,
  and there too without a place (`wait_lock`): its running ticket goes until it has the lock. Of several that wait for
  one lock the first in the order of the queue gets it. It then takes its place back at once, so a machine can run
  one workflow over its limit for each lock that was waited for.
- The lock of the browser port 5173 is for a workflow that names `localhost:5173`, runs `playwright test` or starts a
  dev or preview server, not for one that builds the front end or runs its unit tests.
- A machine that does not answer, stops answering or lacks a secret file of the workflow is given up for this
  workflow (exit 78). What still runs there ends by its lease. Its results do not count, because the owner
  fetches them only from the machine it chose last; a status it still posts does not count, because its try began
  earlier (the ledger, below). That beginning is read on each machine's own clock: the clocks must agree far
  better than the `OWNCI_LIGHT_LOST` (180) seconds between two tries.
- When the first machine cannot be asked, the round goes on in its own way for a minute at a time: the
  machine with the lowest load at that moment, at most `OWNCI_PARALLEL` (10) at once. A workflow that waits for
  one of these ten places leaves its machine's line, so it holds no other round back.
- Known: when the answer of a start on another machine is lost, two tries of a workflow may wait at once, and the one
  that ends without a result can leave the newest pending entry in the ledger: `ci-gate` then stays pending until the head
  is run again or `ownci settle` ends the wait after 12 hours (it was so before this line too). And while a check waits
  that found no room on a machine, every start in host mode waits there (an install, a job of a release chain),
  `OWNCI_HOST_MAX_WAIT` (20 minutes) at most.

Before the switch, look at every machine: each one reaches each other one with the runner's key, and their clocks agree
to within a few seconds.

`/var/lib/ci/queue/any-machine` on the first machine switches it: the names of the machines that take part,
one per line, or `all`. Without the file, or for a machine it does not name, every round goes its own way; a
change counts within about a minute, without a deploy. The line sends nothing to a machine that is not
named. `out-<workflow>.txt` in the round's run folder says where a workflow went, after how long, and why it moved. Pushes, releases and
runs of main never use it: they start `run-workflow.sh` on their own machine. `test-any-machine.sh` plays all
of this with three stand-in machines, and `turn_test.go` the choice alone.

**The longest first.** A round hands its light workflows out by the run time of their last green run, the longest
first, and those without one before all (`run-pr.sh`, `light-workflows.txt`): a long one that starts late is what the round
waits for at its end. The place is a part of each queue ticket, so every line and every queue keeps this order, also
when `any-machine` is off. The run times are in `/var/lib/ci/queue/lengths` of each machine (`<workflow> <seconds>`,
from its own rounds, wherever the workflow ran); a red run changes nothing, and without the file the order is by name.

**How long a check waits.** `wait-times.sh [hours]` prints the time from ready (its round hands the
workflow out) to started (a machine's queue admits it), over all machines: the median, and the time
within which 90 % started. Each start is a line of `/var/lib/ci/queue/admitted.log` of its machine.

**The newest result wins.** A workflow may run twice for one head: by name, while the head's whole
run goes on, or on two machines. Each try writes its part of a check, with the time the try
began, into the ledger of the first machine (`/var/lib/ci/ledger/`, `ownci ledger`); the state of a
check is made from the newest try of each workflow that has a part in it, whoever posts, also at
the end of a run (`ownci restate`), and is read again after the post until it is what the ledger
says. `ownci gate` reads the head's statuses once more after its own post in the same way. A machine that
cannot reach the ledger posts from what it knows itself: a watcher asks it for 5 seconds at most and,
without an answer, not again. The end of the run asks afresh, records every result, compares the
statuses of the commit with the results and posts what is missing, so a posting that failed is
repeated, with the ledger or without it. A result that was posted after the try began and that the
ledger does not have is left, because a newer run that could not reach the ledger may have posted
it. A "pending" ends with the start of its try (`; try <Unix milliseconds>`): the result of that try
or of a newer one covers it; at the end of a run that of an older one never does. (The watcher of an
older run posts without that look; the mark below holds the gate meanwhile.) A green gives way at the
end of a run when the newest result in the ledger is no green. A check that several workflows share
is always written from its parts. The machines' clocks must agree: the time a try began decides
which is newer.

The ledger keeps the newest result and the newest waiting try as two entries. A later try that
waits or runs shows the check as pending, and `ownci gate` counts it as not ended; it never erases
the result, so an older green cannot come out over a newer red. The wait ends with the try's own
result, with `ownci unrun` (`error`) when its workflow ended without one, or when the poll starts
a lost run again. The entry of `ownci queue` is as old as its run, so that the error of a workflow
that never started ends it; the time in its text is the time it was queued. A try that was killed with nobody left to report it ends after
`OWNCI_WAIT_LIMIT` (12 hours): the poll calls `ownci settle` for a head whose run has ended, and
the newest result counts again, or `error` where there is none.

A run that is killed between its post and its second look may leave its older green over a check that a newer
try has begun meanwhile. Each poll looks for that (`ownci settle`, with `-alive` while a run of the head goes
on) and posts the wait again. It reads the statuses only of a head on which something waits.

**A result that is not in the ledger.** When a try reports without the ledger, nobody can tell later
whether an older run's green stands over its red. The commit then says so itself, in one status for
each workflow, `ownci ledger (<workflow file>)`, which the gate judges like every other (for an
install check it is left out, as the check is, unless another job of its workflow is selected too
or the pull request changes the check's own inputs):

| State | It means | What to do |
|---|---|---|
| `pending` | A try works without the ledger. `ci-gate` is not `success` until it ends, whatever an older run posts | Wait for the end of the run |
| `success` | The end of the run reached the ledger: its results are recorded and posted from there | Nothing |
| `error` "run this workflow again" | The run ended and the ledger did not answer then either. No check of that workflow can be trusted, also a green one | Look why the first machine does not answer (the run's output has "posting without the ledger:" and the reason), then run that workflow once more: `run-pr.sh <pr> <workflow file>`, or the whole head |

One run again that reaches the ledger ends the error, green or red by its own results; the end of an
older run never does. No run starts by itself for a mark: when one stays `error`, or `pending` while
no run of the head is alive (a run by name was killed), a person runs that workflow once more with
`run-pr.sh <pr> <workflow file>`. An `error` that `end-run.sh` wrote ends only with a run that began
after it. The price of an outage that lasts to the end of a run is that one run again for
each workflow that reported during it.

**When GitHub's hourly budget is spent.** All machines write with one login, which has 5,000 API calls an
hour. A write of a status, or a read of the head's statuses (`ownci restate`, `ownci gate`), that GitHub refuses
because the budget is spent (403 or 429 with `X-RateLimit-Remaining: 0` and the reset, or with `Retry-After`)
waits for the reset and 1 to 20 seconds more, then is made again; this is none of its tries. One call waits 70
minutes at most in all, then it is refused; a caller that must not stand still sets the poster's `maxWait` lower,
0 is no wait. Each wait is one line on standard error with the time of the reset.
Any other 403 is refused at once. A run that is stopped stops waiting and posts nothing more. `ownci watch`
posts beside its reading of act, in order, so a wait never counts against a job's time limit; it ends, and gives its
place on the machine back, when its last status is written. A start of a round and
the end of a round wait in the same way. The two calls the poll makes itself (`ownci supersede`, `ownci settle`)
do not wait: they are refused at once and the poll goes on. The next poll calls `ownci settle` again; a mark of an
old head that was refused is not written again.

**The list of checks is whole, or the round is red.** When `ownci select` or the copy of its list cannot be written
to the end (a full disk), no check runs and `ci-gate` is `error`: run the head again once there is room. The list
gets its name `selection-all.tsv` only when it is whole, and its last line counts the lines before it. `ownci settle`, which
judges a head long after its run, calls a list without that end unknown (one of an older runner, or of a machine that
died): `ci-gate` is then red or `pending`, never `success`, and a new run of the head ends it.

On a pull request a job may not take a name that begins like one of the runner's own marks (`ownci ledger`,
`ownci secret-leak`; upper and lower case are one), nor one whose matrix values could complete such a name. Its workflow
does not run (mode `refused`), each of its checks is `error` with the name of the job, and every other workflow runs.
A push, a dispatch and `run-main.sh` post no status at the head and take the name as it is.

**What `ci-gate` judges.** The round, not the page. `ownci gate -select <run folder>/selection-all.tsv` takes every job
selected for the head and wants two things of each: a status at the head that is `success`, and a green result in the
newest run folder of the head on this machine that took its workflow on (a held install and `relight.sh` have a run
folder of their own). It reads files and the statuses it reads anyway, so it costs no call more.

| What the gate finds | `ci-gate` |
|---|---|
| A selected job without a status: GitHub refused its `pending`, or it was never posted | `pending` |
| A selected job without a result: it waits or runs, whatever an older round's status says | `pending` |
| A selected job whose workflow no run on this machine took on (a run by name on another machine) | `pending`: run it on the machine that has the head's run |
| A selected job whose workflow the newest run that names it skipped (`skipped.tsv`) | Not judged; its status is in the description |
| A status of no selected job | Not judged; its name is in the description when it is no success |
| A status the runner writes about the head itself, `ownci secret-leak` or `ownci ledger (...)` | Judged like a check |
| No selection, or one that cannot be read: a round started by an older `run-pr.sh`, `end-run.sh` | A red is `failure`, all else `pending`, never `success`: run the head again |

A run that began more than 12 hours ago and has no result of a job gets none any more: the run before it counts, as in
`ownci settle`. `pending` is the safe side each time: it merges nothing, and a run of the head ends it.

**What a round costs of that budget.** A round of 47 checks costs 95 calls, 137 before 31 December
(`TestARoundOf47ChecksCostsAtMost100Calls` counts them and holds 100):

| Calls | Before | Now |
|---|---|---|
| The first `pending` of each check, `ci-gate` with them | 42 | 42 |
| A further `pending`: "running on ...", "runs once more on ..." | 36 | 0 |
| Results, and `ci-gate` twice | 48 | 48 |
| Reads of the head's statuses (`ownci restate`, `ownci gate`) | 8 | 2, and 6 that cost none |
| Reads of `run-pr.sh`: the pull request (twice at most), the repository | 3 | 3 |

A further `pending` is recorded in the ledger and not written at GitHub (`(recorded, stands pending)` in the
workflow's output): the check stays "queued since ..." until its result. It is written all the same where the ledger does not
say that a pending of this run stands: a result, or another run's try, came between; the ledger does not
answer; the first machine has an older program. So a green never stands while a newer try runs. Of what is
left, the note of a workflow's first try is left out too while the budget is low (`(left out, budget low)`): the last
answer on this machine left fewer than 2,000 calls and its reset is still to come (`/run/ownci/github-budget`, or the
file `OWNCI_BUDGET_FILE` names; no file, or one older than its reset, means unknown, and the note is written).

A read of the statuses hands GitHub the tag of the last answer (`If-None-Match`); "304 not modified" costs no call. The last
answer lies beside the budget file (`github-status-*`, three hours) and counts only after such a 304; without it the
read is a whole one.

**Which machine runs a check.** On the first machine of the machines file:

```
grep -F '<check>' /var/lib/ci/ledger/<head sha>.tsv
```

prints "running on <machine> since ..." while it runs. When it has ended, `ownci results -file <run
folder>/results.tsv` names its log, and the log's name holds the machine; so does the status at GitHub.

**A workflow that did not run.** When a workflow of a run has ended, `ownci unrun` looks for a
result of every job it was selected for. A job without one gets the status `error` "the workflow
did not run:" with the first line of the workflow's output (or "the workflow ended (exit N)
without judging this job:" with the last line, when act had begun), and the log of the run says
that the workflow failed. Nothing is run again by itself. A run that was stopped is left as it is.
A stopped workflow ends with 143 on every machine; one that was stopped on another machine while its
run goes on gets `error` "the workflow was stopped on <machine>".

**Programs of the machine.** The host workflows (`host-jobs.txt`) run on the machine, beside the
light workflows of other pull requests. One that needs a program in `/usr/local/bin` writes it
there under a name that starts with a dot and renames it into place, and only when the version is
not there yet: a program that is open for writing cannot be started ("Text file busy").

**Time limits.** A job that runs longer than its `timeout-minutes` (90 minutes when its workflow
sets none, or an expression) is ended by `ownci watch`: its status becomes `error` "timed out on
the runner", the run of its workflow is stopped and its other unfinished jobs get `error` too;
the logs stay. `end-run.sh <pid> <sha> <description>` ends a run by hand, by its own process
tree. A whole run of one workflow ends after the machine's limit (`OWNCI_WORKFLOW_TIMEOUT`,
4 hours when unset); in push mode a line of `push-run.txt` may state its workflow's own limit as
a second field, `<workflow> timeout=<n><s|m|h|d>` (`ownci timeout`), in place of the machine's
for that workflow only, at most 12 hours (`maxTimeout`: a flight is hours, not days). A limit of
zero, above the bound, not a whole number or in another unit, or any other malformed line or a
workflow listed twice, refuses the run and fails `ownci publishes`: both read the list with the
one parser, `parseRunList`. A workflow whose line states none, and every pull-request run, keeps
the machine's limit.

## Registry caches (`regcache.sh`)

The install check pulls every image of the kit at each install, on two regions. `regcache.sh`
keeps one pull-through cache per upstream the pack's registry file names (ghcr.io with the
registry login that only reads, quay.io, registry.k8s.io, mirror.gcr.io, registry-1.docker.io), each a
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

## The merge

The runner merges, not a person (`docs/PROTOCOL.md` 12.2, step 4). `ownci merge` is the queue. It runs on the
first machine of `/etc/ownci/machines`, one at a time, after every round that ended and after every poll, and
writes `/var/lib/ci/merge.log`. It looks at everything anew each time, so a start that is missed costs nothing.

**What merges.** An open pull request of this repository into `main`, from a branch `wp/`, `fix/` or
`plan/update-`, that is no draft, whose `ci-gate` is `success`, and whose results hold for what lands on `main`. It is a squash merge
of exactly the head that was tested; the pull request's text becomes the commit's.

**When a result holds.** At its end a round records which workflows were green, and on which main
(`ownci tested`, `/var/lib/ci/tested/<head>.tsv`). When main is another one now, the queue compares the tree
that was tested with the tree that would land. A workflow whose `paths` the difference does not touch keeps
its result. Every other one runs once more, and so does every workflow without a path filter. The files that timers write to main every
few minutes (`notJudged` in `merge.go`: the tracker, the dashboard and its pictures) do not count: no check
reads them.

**Why two rounds are enough.** The second round runs on the main the pull request will land on. The queue is
a train of up to 8: the first member is tested on main, the next on main with the first merged into it, all at
the same time (`OWNCI_ON`, the file `.again` in the head's folder, started by the next poll), and they land
in that order. Nobody lands in front of a train. A second round starts over only when a member in front goes red, gets a new
head or is held, or when something else writes to main: a merge by hand, a release cut. A round that went red behind a
member that then left without landing is not held against the pull request: it is tested once more without that member.

**To hold one:** the label `hold` (or `hold/<why>`), for example while a second reader is at work. The queue looks
at it, at the draft flag and at the file below once more right before the merge. The label must exist: a repository
without it merges nothing (`merge.log` says so). Once, before the first deploy:
`gh label create hold --description "The runner does not merge this pull request"`, then set it on what is being read. **To hold
all:** the file `/var/lib/ci/queue/merge.hold`. A release cut holds nothing: it reads one fixed commit of main
("Push mode" below), and what merges meanwhile is in the next one. `ownci merge -dry`
prints what would happen, also while that file stands.

**When it does not merge.** A pull request that GitHub refuses three times, or whose second round ended three times
without a result, is left until it has a new head (`.not-merged` in the head's folder says why; removing the file
lets the queue try again). A refusal of the login ends the queue with an error; the next start tries again. GitHub guards the head of a merge and
not its base: a push to main in the second between the queue's last look and the merge is seen right after it and reported
as an error.

**What the record says counts.** The queue reads the round's own record first: a workflow the round ran and has no
green result of holds the pull request, also when its status never reached GitHub and `ci-gate` is `success`, and one
that the change selects and no round ran is run first. The install checks are judged on main after the merge and are
not part of any of this, with one exception: a check whose own inputs the pull request changes ("The
install-after-merge rule" above) counts like every other workflow, and runs once more when main moved in those inputs.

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
   light workflows in a job container (`ownci/ubuntu:24.04`), host workflows on a machine
   itself, theirs or another (`host-run.sh`). A workflow runs once at a time on the machine (act names a job's container after the
   workflow's and job's names only); one that uses kind runs alone among those and the
   clusters it leaves are deleted.
5. `ownci watch` runs act and reads its JSON log: one log per job, a status per job — `pending`
   when it starts (for a check that is pending already in the ledger only), `success` or `failure` when it ends. The context is the check name GitHub
   gives the job (its `name:` with the matrix values in it, or its id); the description names
   the result, the duration, the first failed step and the log on the runner. A job whose `if:`
   is false gets `success` "skipped"; a job whose needed job failed gets `failure` "not run".
   Two workflows with a job of the same name share the context; it shows the worse.
6. `leak-check.sh` looks for every secret the workflow got in its job logs, act's log, its
   output and its artifacts (a token by its first 8 characters); a hit posts the failure
   status `ownci secret-leak`.
7. `ownci gate` posts `ci-gate` once the head's jobs have ended: `success` only when every
   job selected for the head has ended green; the description names the red ones.

An image that a DaemonSet of the kit runs is built for linux/amd64 and linux/arm64 in one build, on
the same machine: Go compiles for both on the machine's own processor. Only a stage that runs a command
of the other platform's image needs its emulation; the workflow's step `docker/setup-qemu-action`
registers it in the machine's kernel through a privileged container, where it stays until the next
start of the machine (`build-sovereign-ops.yaml`, `build-bp-huawei-evs-csi.yaml`).

Files: `/var/lib/ci/<pr>/<head sha>/<check name>.<time>-<pid>.<machine>.<n>.log` (one per job
and try; the run (`run-<time>-<pid>`) and the machine that wrote it are in the name, so two runs
or two machines never write one file; a check name over 40 characters keeps its first 32 and a
short hash; the link `<check name>.log` names the newest written on that machine; the status
names the file by its name in the head folder, whole: a longer description is cut before it),
`act-<workflow>.<time>-<pid>.<machine>.<n>.jsonl` (link `act-<workflow>.jsonl`), and per run
`run-<time>-<pid>/` with the checkout, the event, the selection, `results.tsv`, the output of
each workflow and its artifacts. act's artifact server gets a port the kernel assigns, which
`ownci watch` holds until act ends (`ownci/port.go`).

## The folders of one run (`job-folder.sh`)

Each run of a pull request's workflow gets `/var/lib/ci/jobs/<pull request>-<time>-<pid>/`: the home folder and
the temporary folder of a job on the machine itself, act's cache server, that job's copies of the actions
with its workspace and tools, and the run's own container service. No other run reads or writes it. The
action copies of jobs in containers lie in `/var/lib/ci/actions-pr`, which no job sees; a push, a dispatch and a
run on main keep `/var/lib/ci/actions` and `/var/lib/ci/cache`. No job container sees the tool volume act shares
(`act-toolcache`): a setup action downloads its tool again in each job.

- **When it goes.** With the run, also when the run is stopped. The run and every process it started hold
  `<id>.lock` beside the folder; after a kill or a restart nobody does, and `ownci jobs` removes such folders
  before each run and in `free-disk.sh`, with the containers labelled `ownci.job=<id>`. A held lock is a run
  that lives: its folder stays. A folder with a mount beneath it stays and is named.
- **Room.** Under `OWNCI_MIN_DISK_GB` (40) free, after one `free-disk.sh`, a light run goes to another machine
  (exit 78); when none is left it starts and says so. A run whose folder holds more than `OWNCI_JOB_DISK_GB`
  (60) is ended, and its status says `filled its folder on the runner`. The folder is measured every two
  minutes; what a job writes inside its own container is not in it.
- **The number.** `run-pr.sh` and `run-workflow.sh` end with exit 2 when the pull request's number is empty or
  not a plain number.
- **The container service** (`OWNCI_JOB_DOCKER=own` in `/etc/ownci/machine.env`; unset, a job container has the
  machine's, as before; with any other value no workflow runs, exit 2). With it, a pull request's job container gets no container service, or, when the
  workflow names docker, kind or podman or has the line `own` in `docker-jobs.txt`, one of the run's own:
  a privileged container (`JOB_DOCKER_IMAGE`) that keeps its images in the run's folder and pulls them again in
  each run (`OWNCI_JOB_DOCKER_MIRROR=<address>` names a registry mirror). A line `machine` keeps the machine's.
  A job on the machine itself runs as root there and has the machine's service.
- **The machine that signs** (`/etc/ownci/release-cosign.key`), with `OWNCI_JOB_DOCKER=own`, hands a pull
  request's workflow that needs the machine or its container service to another machine (exit 78). When no
  other takes it, it runs there and says so. The third word `light` of its line in `/etc/ownci/machines` keeps
  the host workflows away from it.

## Go's caches of a pull request (`go-cache.sh`)

The workflows of one pull request share Go's build cache and module cache on a machine, so a job compiles what
changed since the pull request's last round there and not the standard library and every dependency again.
The first round of a pull request on a machine compiles everything. `run-workflow.sh` mounts
`/var/lib/ci/gocache/pr-<number>/{build,mod}` into each job container and sets `GOCACHE` and `GOMODCACHE`; a job
on the machine itself gets the variables with the machine's folders. Nothing is packed or uploaded at a job's
end: `cache: false` stays on every `setup-go` step.

- **Never for a push, a dispatch or a run on main**: what they build may be signed and released, so
  they compile from nothing and read no file a pull request's job wrote. Nor for another pull request.
- **Every test runs.** The jobs also get `GOFLAGS=-count=1`: Go keeps no test result.
- **Room.** All folders together hold at most `OWNCI_GO_CACHE_MB` (46080): the longest unused go first, and any
  unused for `OWNCI_GO_CACHE_DAYS` (14) days; never one a workflow uses. Applied after a workflow, at most once
  an hour, and by `free-disk.sh`, which empties the caches when the disk stays short.
- **Is a red round suspected of it?** `sh /opt/ownci/src/go-cache.sh empty` on that machine: a folder in use goes
  when its last workflow ends, and until then the next workflows take a folder of their run. `size` says what
  the caches hold.
- **Off for one machine:** `OWNCI_GO_CACHE=0` in its `/etc/ownci/machine.env`, read at each workflow's
  start; no deploy. Each run then fills a folder of its own (`jobs/<id>/go`). The workflow's output in the run
  folder says which folder it uses, and why.

## A bound on what one job takes (`OWNCI_JOB_CPUS`)

The start limits of `queue.sh` hold back new workflows; a job that runs takes every core. With
`OWNCI_JOB_CPUS=<n>` in a machine's `/etc/ownci/machine.env`, each job container of a pull request's workflow gets at
most `n` processors (`--cpus`), and `GOMAXPROCS=<n>` and `VITEST_MAX_WORKERS=<n>`, because Go before 1.25 and
vitest count the machine's cores. Unset or 0, the default, is no bound. A push, a dispatch, a run on main,
a job on the machine itself and a service container have none. The bound is for one container: a workflow
with two jobs at once takes twice as much. A program that asks for the machine's cores in another way still
sees them all. `tools/guards/cmd/run-all` (tree-guards) follows the bound: see "The guard round in a share
of the machine". Try it on ONE machine: note how long some checks took there
(`ran for <n>s` in the output of each workflow, and the duration in the job's status), set the line, read
the same checks again after a few rounds, and take the line away when they are slower and no fewer turn
red by a time limit. The time limits of the jobs were set for jobs without a bound; the task FND-704
changes them.

## Tokens and secrets (`job-secrets.txt`)

The statuses token (`/root/.config/ownci/token`) writes the statuses and is no job's token,
except where a job fails without any token and needs no package (read calls only:
`infra-local-tofu.yaml` and `test-bootstrap-kit.yaml`, whose `setup-kustomize` lists releases
through the GitHub API). A job gets **no** `GITHUB_TOKEN` otherwise; the repository is public.
The registry login of the rounds (`/etc/ownci/ghcr-read.token`, a token (classic) with the one right
`read:packages`) logs the host's docker and helm in
to ghcr.io (`registry-login.sh`) and is the job token of the `packages: read` workflows that
read our private packages with `github.token` themselves: `conformance-local`,
`test-mesh-hermetic`, `chart-tests-pr`, `check-chart-annotations`,
`check-catalog-seed-lockstep`, `check-controller-image-tag-freshness`,
`check-image-pins-resolvable`. `conformance-local.yaml` reads `GHCR_PULL_TOKEN` when it is set,
so once that is on main its job token and its registry credential are two values.
The login that publishes (`/etc/ownci/ghcr-push.token`) is in `push-secrets.txt` alone and lies on the
releasing machine alone.
`redact-guard.yml` gets `PARTNER_REDACT_REGEX` from `/etc/ownci/partner-redact.regex` (root
only), built from the lists of private names of the private workspace; a name that already
matches a file of main is left out of it and listed for a person in
`/etc/ownci/partner-redact.main-matches`. No secret value is in this repository.

What a pull request's job reaches: a job on the machine itself runs as root and reaches every file on it; so does
a job in a container that has the machine's container service. With `OWNCI_JOB_DOCKER=own` a job in a container
has it only by a line `machine` in `docker-jobs.txt`. The run's own service is a privileged container: it
keeps runs apart, it is no wall around the machine. So a secret on a machine is as safe as the code of the pull
requests that run there: only heads of branches of this repository run (`run-pr.sh` refuses a fork), and the
machine that signs hands such jobs on ("The folders of one run"). The logins of an
installation lie in memory for this reason (`/dev/shm/ownci-train`), and a run's own copies of them
are shredded when it ends; the three of the standing installation stay there while the following
lasts (`docs/RUNBOOKS.md` 0.11).

So no round runs on a machine that holds a login that publishes, and each machine checks itself.
`run-workflow.sh` runs `ownci logins` before a workflow of a pull request is handed anything. It is red, and
names the reason and no value, when `ghcr-read.token` has any right but `read:packages` (GitHub's own
answer), when docker, helm or the registry cache of the machine is logged in to ghcr.io with another
login, and when `ghcr-push.token`, `ghcr-pull.token` or `bastion-harbor-robot.token` lies there. The releasing machine offers no
place to a round (`pick-light.sh`, `pick-host.sh`): it goes on to give out the heads and to run pushes,
releases and `run-main.sh`, and at least one more machine must be in `/etc/ownci/machines`. On that
machine `ownci logins` is red by design.

## The guard round in a share of the machine (`tree-guards`)

`tools/guards/cmd/run-all` runs as many steps at the same time as `GOMAXPROCS` of its job says, and
without one as many as the machine has cores. A setting that bounds the processors of a job must
therefore state the same number in `GOMAXPROCS` of that job: a limit of the container alone is not seen,
and each step then gets a part of a processor and comes nearer to its time limit.

The limits do not change with the bound: 15 minutes for a check and for the tests of a guard, 20 for the
step of those tests, so that Go ends a test that hangs and names it, and 60 for the job. Measured with 4
processors on a build host: a whole round took 470 s and its longest step 103 s; with 16 steps at once on
the same 4 processors the round took 438 s and the longest step 263 s.
With 2 processors and 2 steps at once: 944 s and 152 s.
This is about `tree-guards` alone. The time limits of the other workflows are their own.

## Push mode: releasing main (`run-push.sh`)

GitHub Actions is disabled for the organization, so the workflows that GitHub started on a push
to `main` (the releases) run here, one chain at a time (`/var/lib/ci/push.lock`). The poller starts
them; by hand it is:

```sh
OWNCI_PUSH_DRY=1 sh scripts/ci-runner/run-push.sh <commit on main>   # what it would run and publish
sh scripts/ci-runner/run-push.sh <commit on main>                    # the release chain
sh scripts/ci-runner/run-push.sh -dispatch blueprint-release.yaml blueprint=powerdns tree=platform
```

**A batch of merges is released without a hand.** The poller starts the chain of a batch when no
other chain runs. A chain that built its batch green ends with the dispatch of
`cut-release-candidate.yaml` with `base=<commit> release=true`, and the cut dispatches
`release-train.yaml` for its candidate, which stages and signs it. The base is one fixed commit of
main, the last one whose images are built; main goes on merging while the cut runs, the cut reaches
main through a merge commit of the release writer (the join, `tools/guards/cmd/release-cut`), and
what was merged meanwhile is the next batch. No cut follows a batch that changes nothing a
Sovereign runs, or a chain started by hand.

No cut is made over a commit whose images are not built. `/var/lib/ci/push/built-to` is the main
whose images are all built, and only a chain that ended green moves it. After a chain that failed,
died or held a refused commit, the next chain first judges and builds everything since `built-to`,
and cuts only when that is green. So a refused commit holds every later cut until a person has judged
it. What closes it depends on what the commit starts:

- **It starts an image build** (its own paths select a workflow of `push-run.txt`): run the `to-rerun`
  of the NEWEST chain (`/var/lib/ci/push/<commit>/to-rerun`), which builds what was withheld. Its green
  end moves `built-to`, and the next batch is cut. Such a commit cannot be marked.
- **It starts none**: there is nothing to run again. Mark it, with your name and the reason; the chain's
  log prints the command with the commit in it, beside the check's own words for the refusal:

  ```sh
  ownci push-judge -accept <commit> -by '<name>' -reason '<why it may be in a release>'
  ```

  The next batch is then judged and built from `built-to` as always, and cut. The mark covers that one
  commit, for good, and is kept beside the refusal in `/var/lib/ci/push/refused/`. It says that a person
  has judged the commit, never that an image is built: each chain reads the commit's paths again, and a
  mark on a commit that starts a build counts for nothing. What the check refuses is a version or an
  image pin that no release and no pull request wrote; a pin outside the paths of a build is such a
  commit too, so read which image it names before you put your name to it.

A workflow that stops one chain after another is announced once, in `/var/lib/ci/push/failing`: how many
chains in a row, the commit of the first, the workflow. The `STOPPED` line of each such chain says the
same number. The file goes when that workflow is green again. Chains by hand of one workflow
(`-dispatch`) count only for the cut and the release train.

A cut that failed is made again with the next batch. By hand it is
`-dispatch cut-release-candidate.yaml base=<commit> release=true`, and it works only until the next
batch has built an image: the cut takes every pin that is held, and refuses (nothing is published)
when one was built from a commit that the base does not contain. Then name a later base: the content
of `built-to`.

To stop the cuts, take `--setenv=OWNCI_PUSH_CUT=1` out of `poll.sh` on the release machine: images are
then still built, but nothing moves `built-to` past a failed chain by itself, and a cut by hand is not
held back by it (the long tests on main still hold it, see above). The cut's own refusal of a later
image stands with or without the switch.

A commit whose message holds `[skip ci]` starts nothing, as on GitHub. `-dispatch` starts the
chain with a `workflow_dispatch` on `main`'s head: the pipeline's own way to release a chart of
`main` again when its release commit was lost ("Start its release again: gh workflow run ...").

- **Selection.** The paths the commit changed (first parent to it) against each workflow's
  `on.push` branches and paths (`ownci select -event push`). Those named in `push-run.txt` run, in
  that order: the check of release-owned lines, then the image builds with their deploy jobs
  (`blueprint-release.yaml` runs only by `-dispatch`). The model images (`mirror-model-images.yaml`) come before the first of them that runs the warm-up, which
  stops the chain on a first-party image that is not published.
  `build-sovereign-ops.yaml` is one of them: it is the only writer of the sovereign-ops pin
  (kit slots 06c and 12b, the cutover chart, the harbor chart). Before FND-142 it was not run
  here, so the pin stayed on `f6f603d` (2 December), an image with three subcommands only
  (`release-build`, `seed-repo`, `sovereign-object`): `sovereign-ops release-sync` and cutover
  steps 03 `closure-copy`, 05 `upstream-flip` and 07 `parent-release` ended "unknown
  subcommand" with exit 1.
  Every other image a Sovereign runs is rebuilt by a push to its own paths the same way (the
  list after `build-sovereign-ops.yaml`: `build-bp-fingate.yaml` and twelve more); before this
  list had them, a merge changed their source and their pin stayed on the old image (bp-fingate's
  tag stayed `""`). `build-projector.yaml` runs too, last of them: the catalyst chart ships its service
  off but pins its image, and a cut refuses while a pinned image is older than its code. When it
  fails, the chain stops before `mirror-tofu-providers.yaml`, the only workflow a push starts
  after it; the image builds before it have run.
  Nineteen more, from `access-controller-build.yaml` to `build-vm-migration.yaml`, had no line,
  so a push to their paths ended "not run here" and their images stayed old. Three that publish
  are not run and say why in a `#` line: `mirror-crossplane-packages.yaml` (third-party
  packages, not an image built here), `pool-domain-manager-build.yaml` and `build-d31-acceptance.yaml`. `ownci publishes` holds the
  list: it reads every job of every workflow (a `packages` or `write-all` permission, a
  `docker push`/`helm push`/`oras push`/`skopeo copy`/`cosign sign`-type command, a pushing
  `docker/build-push-action`, a local action or reusable workflow that does one of these) and
  fails, naming the workflow, when one that publishes is neither a run line nor a `#` line with
  a reason. It runs on this repository as the job `runner-publishes` of
  `test-ungated-trees.yaml`, on every pull request that changes `.github/workflows/` or
  `scripts/ci-runner/`; the tool's own tests check the rule on trees they write.
  `run-push.sh` asks the same rule when it names why a selected workflow was not run, so a
  workflow whose first job is a test and whose second pushes is no longer called a check.
  `release-key-resign.yaml` has no push trigger and runs only by `-dispatch`: it signs what a
  release of `main` lists and what does not verify yet with the release key; `all=true` signs
  every row again (step 5 of a rotation of the release key, `docs/RUNBOOKS.md` 2.16). Its line
  gives it 12 hours, for a full matrix. So do `cut-release-candidate.yaml`
  (the cut of a release candidate; `base=<commit>` names the commit of main it is made from,
  `release=true` starts the train of the candidate, `dry_run=true` checks and pushes nothing) and
  `build-bp-model-gateway.yaml` (`commit=<sha>`; on GitHub a `workflow_run` the runner does not
  start). So do `release-flight.yaml` (the flight: `wipe_existing=<id> candidate_id=<id>
  confirm_wipe=<the id of the deployment it wipes>` is the real flight; anything else, no
  `confirm_wipe` or any other value, is a rehearsal that runs every read and check up to the
  wipe, says in one line why it stopped, wipes nothing and ends green) and
  `release-gate.yaml` (the gate of an installation that runs, with or without a flight before
  it: `flight_run=<run> env=<label>`; it refuses a flight store another run began, and a store
  of another flight; an installation that pauses before its release gets two dispatches, `part=one` and
  `part=two`, and the store stays between them: `docs/RUNBOOKS.md` section 0.9), each with its own lines of `push-secrets.txt` and a bound of 12 hours.
  So does `release-train.yaml` with `candidate_id=<id>`, for one given candidate: it verifies it,
  runs the cloud-init size gate, stages its release and signs what it staged, and installs
  nothing. Without `candidate_id` it cuts nothing: the step that gives a new cut the release
  writer's key is left out (`step-drop.txt`), so the cut refuses before it writes, and a new
  candidate is the dispatch of `cut-release-candidate.yaml`. `publish=true` promotes nothing: the
  jobs `verdict` and `publish` are left out (`job-drop-push.txt`).
  After it, `release-fill.yaml` with `candidate_id=<id> commit=<commit of rc/<id>>` asks the cache
  the machines of an installation pull from for every image of the signed list, so the cache holds
  them before anybody creates. Nothing starts it by itself; where it has not run, the check before
  a create does the same fill.
  `foundation-gate.yaml` is not run here by itself: it needs a Sovereign's kubeconfigs from a
  caller (`release-gate.yaml` calls it). `warmup-bastion-harbor.yaml` copies every first-party image a ref pins
  from ghcr.io into the parent cluster's Harbor (project `openova-io`), from which the nodes of a
  fresh Sovereign pull. It runs by `-dispatch warmup-bastion-harbor.yaml ref=<ref>` (the cut's
  commit carries `[skip ci]`, so the cut needs it between its two dispatches) and as the job
  `warmup-bastion-harbor` of `catalyst-build.yaml` and `blueprint-release.yaml`. Every build of an
  image of the bootstrap kit runs it as its last job, `copy-to-parent-registry`, for the images it
  has just published (`with: images:`): their pin is held on `release/pending`, so no list of `main`
  names them yet. So every image built on `main` reaches that Harbor without a hand step. Until 21 December the runner left it
  out, and from 2 December, when GitHub's machines stopped, no new image reached that Harbor.
  Every other selected workflow is listed with its reason; a workflow that writes nothing (a
  check) is not run in push mode.
- **The run.** act plays the push event from a checkout of the commit (`GITHUB_REF`
  `refs/heads/main`); no commit status is written on `main`. Jobs listed in `job-drop-push.txt`
  are left out (the jobs `verdict` and `publish` of `release-train.yaml`), and a line for a file
  that is not a workflow fails `ownci publishes`.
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
  runner's release signing key (rotated by pull request 9494), handed only to the workflows whose
  own file declares them (one line per workflow, not `*`). `BASTION_HARBOR_ROBOT_TOKEN`
  (`/etc/ownci/bastion-harbor-robot.token`) is the robot of the parent cluster's Harbor:
  `cut-release-candidate.yaml` copies the images its commit pins to that Harbor and then reads
  it, both with it in its check 5,
  `warmup-bastion-harbor.yaml` pushes with it, and `catalyst-build.yaml`,
  `blueprint-release.yaml` and each image build of the kit receive it to pass to their warm-up job (a called workflow receives
  only what its caller passes); each refuses to start while the file is missing or empty. The
  warm-up reads ghcr.io with `OWNCI_REGISTRY_TOKEN`, which every caller passes as well. A name the
  file writes in small letters (`secrets.bastion_harbor_robot_token`) is the line of that name in
  capitals, as act and GitHub read it. `release-gate.yaml`, `release-flight.yaml` and
  `release-train.yaml` read that Harbor with it in the candidate's check 5.
  `BASTION_HARBOR_PULL_TOKEN` (`/etc/ownci/bastion-harbor-pull.token`) is the token of the
  pull-only robot every node reads that Harbor with; only `release-fill.yaml` gets it, and that
  workflow does not start while the file is missing or empty. `release-train.yaml` does not name
  it and starts without the file. The other workflows
  that name the robot (`foundation-gate.yaml`, `mirror-crossplane-packages.yaml`) are not run
  here and receive nothing. Only the two registry and API names are
  given to every workflow (`*`); a signing name is given per workflow, to those whose file names
  it (`secrets.<NAME>`), and `ownci publishes` fails on a `*` signing line or on a name given to
  a workflow whose file does not declare it. A line of `cut-release-candidate.yaml` (the one
  workflow with a `dry_run` input) may end with `unless-dry-run`: a dispatch whose input
  `dry_run` is `true` is then not handed that secret and its file is not needed, so a dry run of
  the cut, whose lines carry it, starts on a runner that holds none of the cut's own files. The
  mark on any other line, a build's or a `*` line, refuses the list: an event with `dry_run` true
  would start that workflow without the secret and never check its file. A workflow's own line
  for a name stands in for the `*` line of that name, which is how the cut's marked
  `GITHUB_TOKEN` line keeps the API token from a dry cut. A dry cut is handed
  `OWNCI_REGISTRY_TOKEN` and nothing else: its chart registry login reads the versions the
  registry holds, and every step that pushes, signs or writes a branch is skipped by its own
  `!inputs.dry_run` condition. A read-only registry credential for dry runs is owed. In the same way
  `unless-part-two`, on a line of `release-gate.yaml` only, leaves the login of the parent out of a
  dispatch whose input `part` is `two`: the first job of the run before it shredded that file; and
  `unless-whole` leaves the gate's mailbox file out of one whose `part` is empty, a whole run. `address-only`,
  on a line of `release-flight.yaml` only, hands the flight the address in the gate's mailbox file and
  nothing else of it (`ownci secrets -address-of`). Any other
  run without a listed file stops before it starts ("is missing").
  `ownci secrets` (for `run-workflow.sh`) and `ownci publishes` read the list with one parser
  (`parseSecrets`). The leak check runs on every
  workflow's output: a token by its first 8 characters, a key file by each line of its body.
- **Variables (`push-vars.txt`).** A push or dispatch run gets `vars.<NAME>` values from one
  root-owned file on the machine, `/etc/ownci/vars` (`NAME=value` lines, not secret, not writable
  by group or others), only the names its workflow's line names (one line per workflow, never
  `*`); `ownci vars` hands them to act as `--var NAME=value`. A pull-request run gets none, and
  act always gets `/dev/null` as its secret, env, variable and input file, so a run cannot supply
  its own. A missing file or a missing named variable stops the run before any job and names it.
- **The night (`ownci night`).** `poll.sh` of the first machine calls `ownci night poll`, which keeps one
  installation from zero per night going: the flight, the gate, the count of the red tests a round of
  a pull request had left out, the removal. Its record is `/var/lib/ci/night`, its configuration
  `/etc/ownci/night` (without it no night starts; the one that runs is still ended by its record), its units `ownci-night-<date>-<bits>-<step>`. The steps
  are dispatches of `release-flight.yaml` (`night=<id>`), `release-gate.yaml` (twice, `part=one` and `part=two`, when the flight pauses before its release) and `release-night-end.yaml`; the
  input `night` and the last workflow are never given by hand. It removes only the deployment that holds the mark of the night:
  `docs/RUNBOOKS.md` section 0.10.
- **Flight store (`ownci flight`).** The small facts a flight hands to the gate dispatch after
  it are kept on the machine, in `/dev/shm/ownci-train/flight` (a folder only its owner reads,
  each fact mode `0400`, in a folder no one else can write). The store belongs to one run:
  `begin -run <id>` makes it and records the run's id and the time (`.run`); `put -run <id> -name
  <fact> -from <file|->` keeps a fact only in a store that run began; `get -run <id> -name <fact>
  -to <file>` (never to the output) takes one only from the store of the run it was told to follow;
  `end` overwrites and removes every fact. A store already there when a run begins is refused,
  never reused and never removed: a run that did not finish left it, the message names the store,
  the run that began it and when, and `ownci flight end -store <store>` removes it once a person
  has read it. `expire`, at the start of every workflow on the machine and at every poll of the first
  machine, shreds the logins of a flight and the gate's mailbox file that lay there for 72 hours, says
  so, and leaves the store's other facts.
  `scripts/sovereign-lifecycle.sh` `store`/`stored` use it in place of the artifacts
  API when `OWNCI_FLIGHT_STORE` names the store, as the run `OWNCI_FLIGHT_RUN` names. Only a job
  that runs on the machine itself (a host job) reaches that folder.
- **Signing.** There is no Actions identity token, so `sign-and-attest` signs and attests with
  the release key only and verifies both against `keys/release-cosign.pub`. Until `main` has
  the rotated public half and that action, the runner puts them in each push run's checkout and
  says so in the run's output.
- **A job that calls a reusable workflow.** act runs the jobs of a local called workflow under
  the calling job and prints their lines under their own ids, never under the caller's.
  `ownci watch` gives them to the caller by the names act prints (`ownci/called.go`; the called
  jobs come from `run-workflow.sh`): the caller fails when one of them fails, passes when all
  ended and none failed, is skipped when all are, and "did not run" when act neither started
  nor skipped one of them. A called workflow that calls another one is not supported (red).
- **Actions replaced (`uses-map.txt`, every mode).** act's artifact server answers
  `actions/upload-artifact@v4` and not `@v7` ("Unexpected end of JSON input"); the runner runs
  `@v4` where a workflow names `@v7` (the inputs the repository uses mean the same in both).
- **Logs.** `/var/lib/ci/push/<commit>/`: one log per job, `results.tsv`, the run folders
  (checkout, event, selection, `out-<workflow>.txt`).
- **The table.** `results.tsv` is only appended to; every line carries its try, and `ownci results`
  judges the latest try. A matrix job that was never expanded has a line without a name (its job's
  id): it is no row, and it does not pass until the job has run. A try that ended green writes a
  last line `end`: a combination that only an earlier try had is then history (the second attempt
  of a workflow that lists what is still to do has a smaller matrix), unless it failed there: a
  failure stands until a later try has a result of that same combination. One that started and had
  no end when the workflow was run again has a line `error`, which stands in the same way. Without
  the line `end` it is pending, so an attempt that was cut short does not pass.
- **The standing installation follows the releases** (`ownci standing`, FND-670). A green run of
  `release-train.yaml` writes its candidate into `/var/lib/ci/push/staged`. Each poll asks `ownci
  standing due`; when a newer candidate is there it starts the unit `ownci-standing`, which
  dispatches `foundation-gate-standing.yaml` with `step=update`, then twice with `step=gate`, and
  goes on only after a green one. It runs beside a release chain and starts no build. One lock
  (`/var/lib/ci/standing/lock`) allows one update at a time, also for a dispatch by hand, and
  that one is refused unless the following is stopped. `run-workflow.sh` plays this workflow once,
  also after a set-up step that failed or a full disk (it plays every other one again), and a
  record that cannot be written starts nothing. The workflow runs on the machine (`host-jobs.txt`,
  `bind`): its copies of the logins lie in `/dev/shm/ownci-train/standing-run`, which each job, `ownci
  standing` after each step and `ownci flight expire` shred. What the installation stands on, and why
  it waits or stopped: `ownci standing show`. How to begin, stop and resume:
  `docs/RUNBOOKS.md` 0.11.
- **May a release go on?** `ownci chain-judge -log <log of one chain> -workflow <file.yaml>` reads
  the chain's log and the table of each run it dispatched. Exit 0: green, go on. 1: red (the chain
  stopped, held a cut, did not run the workflow, or a job did not pass; the reasons are printed). 2: wrong
  usage, an unreadable file, or more than one chain in the log. 3: the chain has not written its
  last word. 4: ended, but a job has no result. Only 0 lets a release go on. A chain that was
  killed never writes a last word, so its log gives 3 for ever: on 3 the caller asks whether the
  process or unit that runs the chain still runs. If it does, ask again later; if not, read the
  log once more, and a 3 is then a stop.

## Install on a fresh machine (Ubuntu 24.04)

```sh
# on the machine, as root, from a checkout of the branch or of main
git clone --depth 1 https://github.com/openova-io/openova.git /opt/ownci/repo && cd /opt/ownci/repo
umask 077; mkdir -p /root/.config/ownci /etc/ownci
printf '%s' "<statuses token>" > /root/.config/ownci/token
printf '%s' "<token (classic) with read:packages alone>" > /etc/ownci/ghcr-read.token
printf '%s' "<partner pattern>" > /etc/ownci/partner-redact.regex   # redact-guard (job-secrets.txt)
sh scripts/ci-runner/install.sh               # tools, image, ownci, registry login, units
```

**The first machine** (ci-runner-1) also polls and releases:

```sh
# push mode: the deploy key and the release signing key, made on the machine (never printed)
ssh-keygen -q -t ed25519 -N '' -C 'release-writer (ci-runner-1)' -f /etc/ownci/release-writer
printf '%s' "<token (classic) with write:packages>" > /etc/ownci/ghcr-push.token   # pushes and releases; no round runs here
printf '%s' "<the parent cluster's Harbor robot's token>" > /etc/ownci/bastion-harbor-robot.token   # the cut and the warm-up
printf '%s' "<the token of that Harbor's pull-only node robot>" > /etc/ownci/bastion-harbor-pull.token   # release-fill.yaml
sh scripts/ci-runner/run-pr.sh 9475           # one pull request by hand
systemctl enable --now ownci-poll.timer       # then every open pull request
```

**More machines** (ci-runner-2, ci-runner-3: same size, image, network and security group).
One queue, on the first machine: `poll.sh` gives each head to one machine (its run and its gate are
there; its light and host workflows run where there is room), starts it there over
ssh on the private network and copies its logs back when it ends; a run lost with its machine
is queued again (see the header of `poll.sh`). A whole run of a head claims it first, on the
first machine of `/etc/ownci/machines` (`ownci claim`, `/var/lib/ci/claims/<pr>-<sha>`), from
whichever machine it starts: a start of the poll does not run while another run of the head is
alive; a start by hand (`run-pr.sh <pr>`, or `systemd-run ... run-pr.sh <pr>` on a named machine)
is a run again and ends the earlier run first. Never two whole runs of one head at once. Logs
come back with `ownci fetch-logs`: a light workflow's own files by name, a run's head folder
without its checkouts, never over a file that is newer here. For each new machine:

1. On it: the install above, without the first machine's steps; its `ownci-poll.timer` stays
   disabled. `install.sh` ends by writing `/var/lib/ci/.installed`, and no run is given to a
   machine without it.
2. On the first machine: a key for the others (`ssh-keygen -t ed25519 -f /root/.ssh/ownci_workers`,
   its public half in the new machine's `/root/.ssh/authorized_keys`), a line
   `<name> <private address>` in `/etc/ownci/machines` (and `<own name> local` for itself), and
   `sh scripts/ci-runner/worker-files.sh <private address>`: it copies the three root-only files
   above and fills the new machine's registry caches and act's caches from its own, over the
   private network. The release keys and `ghcr-push.token` never leave the first machine: releases run there alone.

The tests of `ownci` run the scripts' yq calls with the yq of `versions.env`: a host that has
another version fetches that one (checked) into its cache folder. A runner machine tests with its own.

`install.sh` installs Docker, act, Go, Helm, yq, kubectl, OpenTofu, kind, Node at the versions
of `versions.env` (each checked against its published checksum), sets the DNS resolvers and
pip's system install, builds `ownci` (Go, standard library only) and the job image
(`image/Containerfile`), logs the host in to ghcr.io and installs the systemd units. No port is
opened: act's artifact and cache servers listen on 127.0.0.1, and the runner creates no
Kubernetes Service of type NodePort.

The workflows of a release take OpenTofu from this store and read no outside site for it: their
step runs `stored-tofu.sh`, which copies `/usr/local/bin/tofu`, compares the copy with
`TOFU_BIN_SHA256` of `versions.env` and is red when the program is missing or another one.
`run-workflow.sh` mounts the program, read only, into the light jobs of a push or a dispatch; a
pull request's job gets no mount. A new OpenTofu version changes all three `TOFU_` values and
needs `install.sh` on every machine before the next release.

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
when no `ownci-push-*` and no `ownci-standing` unit runs, or check that chain's verdict after.

**The tools of the job image.** A check finds its tools in the image: the programs of
`versions.env`, one version and one checksum each, and the Ubuntu packages of
`image/packages.txt`, from Ubuntu's archive of the day `APT_SNAPSHOT`. `job-tools` in the image
prints each version and fails when a tool is missing or another one. Where workflows pin two
versions, the second is there as `<tool>-<version>` (`yq-v4.45.1`, `kind-v0.29.0`,
`kyverno-v1.19.2`). A workflow whose tool is in the image checks the version in one line and
installs nothing; a new tool is a line of these two files, never a `sudo` step.
`build-ci-job-image.yaml` builds the image on a pull request that changes it, runs `job-tools` in
it, and on `main` publishes it as `ghcr.io/openova-io/openova/ci-job:<short SHA>` for the job Pods
of ADR-0064; the machines go on building their own copy with `install.sh`.

**A change under `scripts/ci-runner/image/`, or of a tool in `versions.env`, needs `install.sh` as well, on every machine.**
`deploy-runner.sh` replaces the scripts and `ownci`; it does not build the job image
(`ownci/ubuntu:24.04`), so the light jobs go on in the old one, with the old `gh`. After the
deploy run `sh /opt/ownci/src/install.sh` on each machine of `/etc/ownci/machines`. A program that
depends on what the image's `gh` can do asks it first (`gh api ownci/capabilities`, one word a
line): the release cut refuses to start on a machine whose `gh` does not answer
`tags-every-page`, because the older one gave the first 1000 versions of a chart as all of them.
Give a new ability of `image/gh-dispatch.sh` a word there when a program needs it.

The release holds `scripts/ci-runner` of the commit and nothing else of the repository, and the
tool's tests run there (`<release>.stage/src/ownci`): a test of `ownci` reads only its module,
`scripts/ci-runner` and what it writes, never the machine's state, and skips when it needs the repository
around it and there is none (`playRound`).
`deploy-runner.sh --build <git dir> <ref> <folder>` is that build alone; the job
`runner-tool-as-deployed` of `test-ungated-trees.yaml` runs it on every pull request that changes
`scripts/ci-runner/`, so such a test fails there and not at the deploy (pull request 11196's two
tests read `../../../.github/workflows` and refused the release of its merge).

### Deploying the two registry logins (once, by a person with the key)

`ghcr-read.token` and `ghcr-push.token` replace `ghcr-pull.token`. The release that reads them is deployed
in this order; without the two files it refuses the rounds and the pushes by name.

1. Stop `ownci-poll.timer` on the first machine and let every `ownci-run-*`, `ownci-install-*` and
   `ownci-push-*` unit end on every machine.
2. At GitHub, with the account that owns the present login: make a token (classic) with the one right `read:packages`.
3. On the first machine, as root: write it to `/etc/ownci/ghcr-read.token` (`umask 077`, from an editor or
   standard input, never on a command line), then `mv /etc/ownci/ghcr-pull.token /etc/ownci/ghcr-push.token`.
4. `sh /opt/ownci/src/deploy-runner.sh`, then `sh /opt/ownci/src/worker-files.sh <private address>` for each other
   machine: it brings the read login and removes `ghcr-pull.token` there.
5. On every machine: `sh /opt/ownci/src/registry-login.sh && sh /opt/ownci/src/regcache.sh`: docker, helm and
   the cache are logged in with the read login.
6. On every machine `ownci logins`: exit 0 on each one but the first; on the first exit 1, naming
   `ghcr-push.token` and `bastion-harbor-robot.token` and nothing else.
7. Make a new login that publishes (a token (classic) with `write:packages`), write it to
   `/etc/ownci/ghcr-push.token` and end the earlier one at GitHub. Start `ownci-poll.timer` again.

### Deploying the install checks

For the release in which `ci-gate` judges the jobs selected for the head and reads `skipped.tsv`:

A head whose round is in flight at the deploy, or whose run folder is older, has no `skipped.tsv`: its `ci-gate` ends
`pending` (or `failure` when a check is red) and **nothing starts it again by itself**, as the poll counts it as run.

1. Before the deploy, stop `ownci-poll.timer` and let the units `ownci-run-*` and `ownci-install-*` end on every machine;
   then deploy and start the timer. No head is in flight then.
2. When that was not done, note those units before the deploy (`systemctl list-units 'ownci-run-*' 'ownci-install-*'` on
   every machine; the number after the word is the pull request). When a unit has ended and its head is still the pull request's, run
   `sh /opt/ownci/src/run-pr.sh <pull request>` on that machine: the whole run, without workflow names. A run by name
   does not record what the whole run skipped.

For the release that makes `test-mesh-hermetic` and `registry-drain` install checks:

1. **No run may be in flight.** Stop `ownci-poll.timer` and let every `ownci-run-*` and
   `ownci-install-*` unit end on every machine; then deploy and start the timer again. An old
   `run-pr.sh` in flight reads the new `host-jobs.txt` at its end and would leave a red mesh test or
   drain out of `ci-gate`.
   The long tests of main (`ownci-main-*`) are runs too: let them end, or stop them; they run again.
2. **Main must be proven.** `run-main.sh -install` must have ended 0, with all three jobs
   (`conformance-local`, `mesh-hermetic`, `registry-drain`) in its results, on the main that is
   current at the deploy. From then on `ownci main-judge` runs the mesh and the drain after each batch
   of merges, and a cut waits for a green run of its commit (so the first one after the deploy waits); `conformance-local` is still run by hand on the
   exact commit of each release cut.

### Deploying the folders of a run

For the release that gives each run its own folders. Nothing is deployed while a release chain runs.

1. **Drain.** Stop `ownci-poll.timer` on ci-runner-1 and let every `ownci-run-*`, `ownci-install-*` and
   `ownci-push-*` unit end on every machine: a run of the old release uses the old folders.
2. **The machine that signs takes no host workflow:** the third word of its own line in `/etc/ownci/machines` on
   ci-runner-1 is `light`.
3. **Settings.** In each `/etc/ownci/machine.env`, `OWNCI_GO_CACHE_BUILD_MB` and `OWNCI_GO_CACHE_MOD_MB` are no
   longer read: `OWNCI_GO_CACHE_MB` takes their place.
4. **What earlier jobs wrote goes, on every machine of `/etc/ownci/machines`, before step 5:** the contents of
   `/var/lib/ci/gocache`, `/var/lib/ci/cache` and `/var/lib/ci/actions`, then `docker volume rm act-toolcache` and
   `HOME=/root go clean -cache -modcache`. Jobs on the machine wrote root's own Go folders too, and step 5 compiles
   `ownci` from them as root; a release reads the others. So this step also comes before the next release.
5. **Deploy:** `sh /opt/ownci/src/deploy-runner.sh`; scripts and `ownci` change together. No `install.sh`: the job
   image is the same.
6. **Start the timer** and read one round: `ls /var/lib/ci/jobs` holds a folder only for each run in flight.
7. **The container service, one machine first** (not the one that signs): `docker pull` the `JOB_DOCKER_IMAGE` of
   `versions.env`, set `OWNCI_JOB_DOCKER=own`, and read a round of each workflow that names docker. Then the other
   machines, the one that signs last. Taking the line away is the way back.

## What it does not cover

- **Statuses are not check runs.** `ci-gate.yaml` judges the Actions API's check runs, which
  never hold these statuses; it is not run, and `ownci gate` posts `ci-gate` in its place.
- **merge_group, schedule.** The `pull_request` event is played by the timer, `push` and
  `workflow_dispatch` by `run-push.sh` by hand; the scheduled workflows and GitHub's own merge queue
  are not (the runner's queue: "The merge" above).
- **Secrets** other than those of `job-secrets.txt` are absent from pull request runs (the
  release keys and the Harbor robot token are only in push mode): every step that uses
  them is conditioned on another event, except where noted in a workflow's own log.
- **GitHub does not enforce the statuses.** The live `main` has no branch protection and no
  active ruleset (`GET rules/branches/main` is empty), so whatever
  merges must read them, as `ownci merge` does. A merge by hand is checked by nobody.
- **`concurrency:`** of a workflow is not applied by act; the timer's superseding takes its
  place for new heads.
- **Artifacts and step summaries** stay on the machine (`run-*/artifacts/`).
