# How we deliver: the summary

One page with pictures, for a person. State: 1 January 2027.
The full text, for the sessions that do the work, is [section 12 of `PROTOCOL.md`](PROTOCOL.md#12-how-a-task-is-delivered-from-an-issue-to-a-validated-installation).

## The point

Every change travels **one straight line**, from an idea to a running, tested installation.
The line is a **pipeline written in Git**. A push starts it, and each stage runs once.
A task is **done when a user's walk passes on a real installation**, not when its code is merged.

```mermaid
flowchart LR
    I["Issue<br/>one task"] --> P["Fast checks<br/>2 minutes"]
    P --> R["Pull request<br/>one round of checks"]
    R -->|green| M["Merge<br/>the same minute"]
    R -->|red| X["Repair<br/>the change"]
    X --> P
    M --> B["Build and deploy<br/>once per batch"]
    B --> W["User walk<br/>on a real installation"]
    W -->|passes| D(["DONE"])
    W -->|fails| X
    classDef done fill:#d4edda,stroke:#2e7d32,color:#1b5e20;
    classDef bad fill:#f8d7da,stroke:#b71c1c,color:#7f0000;
    class D done;
    class X bad;
```

One issue is one task and one pull request.

## How the pipeline runs

This is the target. It is being built; the last picture shows how far it is.

```mermaid
flowchart LR
    G["Push<br/>or merge"] --> F["Gitea reads the<br/>workflow files in Git"]
    F --> Q["The jobs<br/>wait in line"]
    Q --> J["One runner starts<br/>for each job,<br/>on Kubernetes"]
    J --> V["One verdict<br/>for the change"]
    J --> E(["The runner<br/>is gone"])
    Q -.->|"many jobs wait"| U["The cluster<br/>grows"]
    U -.-> J
    E -.->|"no job waits"| S["The cluster<br/>shrinks"]
    classDef done fill:#d4edda,stroke:#2e7d32,color:#1b5e20;
    class E done;
```

- The workflow files in Git say what runs. The same change always gets the same stages.
- Each job gets a fresh runner and leaves nothing behind for the next one.
- Nobody picks a place for a job, and nobody looks after one.
- Checks of a pull request hold no release key. Signing runs apart, on merged code only.

## Why it changed: the circle we were in

Measured over 48 hours in this repository.

```mermaid
flowchart LR
    W["Finished work waits<br/>1.6 hours to merge<br/>310 changes open"] --> M["Main moves<br/>in the meantime"]
    M --> J["The work is joined again<br/>18 % of all effort"]
    J --> C["The checks run again<br/>46 minutes a round"]
    C --> W
    classDef bad fill:#f8d7da,stroke:#b71c1c,color:#7f0000;
    class W,M,J,C bad;
```

Work waited, waiting made joining, and joining cost almost as much as writing.
On top of it, 40 % of all merges only booked work that was already merged, and nothing was deployed after a merge.

## Before and in the new process

| Stage | Before | New |
|---|---|---|
| Before a push | 35 to 50 minutes of checks | 2 minutes |
| The round of checks | every check, in a fixed place, behind other work | only what the change can break, each job on a runner of its own |
| The merge | by hand, one at a time | by the pipeline, in the minute the round is green |
| Booking the work | a second pull request | the merge itself books it |
| After the merge | nothing was deployed | built once per batch, deployed, walked as a user |
| "Done" means | merged | the user's walk passed on a real installation |

## After the merge, and every night

```mermaid
flowchart TB
    subgraph Day["After every batch of merges"]
        direction LR
        B1["Images built and signed<br/>once per batch"] --> B2["The standing installation<br/>takes the release in place"] --> B3["A user's walk<br/>runs by itself"] --> B4(["The issue closes"])
    end
    subgraph Night["Every night"]
        direction LR
        N1["A fresh installation<br/>from nothing"] --> N2["Every test runs"] --> N3["A test the fast checks left out<br/>is counted by name"]
    end
    Day ~~~ Night
    classDef done fill:#d4edda,stroke:#2e7d32,color:#1b5e20;
    class B4 done;
```

## When does a second reader look?

```mermaid
flowchart TD
    Q{"Can a mistake here cost<br/>keys, access, data or money,<br/>or can it not be undone?"}
    Q -->|yes| R["An independent reader<br/>tries to refute the change"]
    Q -->|"no: ordinary work"| G(["Merge at green"])
    R --> F{"Must-fix found?"}
    F -->|yes| Fix["Repair, then one more read<br/>two reads at most"]
    Fix --> R
    F -->|no| G
    classDef done fill:#d4edda,stroke:#2e7d32,color:#1b5e20;
    class G done;
```

Ordinary work gets one read per joined batch, none per single change. Nothing merges with a must-fix open.

## What was stopped, what stays strict

| No longer done | Still strict |
|---|---|
| A second pull request that only books the work | Nothing merges red |
| The long full run before every push | A second reader for keys, access, data, money and what cannot be undone |
| A second reader for every small change | The guard against names before every push: the repository is public |
| Half an hour of checks for a change that can only break a document | The guards that stand where a human reviewer would: no NodePort, no new polling, no moving tag, no baseline raised |
| Jobs tied to one place | Agents write, the pipeline merges |
| The long install tests before every merge | The long tests still run, once per batch, behind the merge |

## Since 1 January 2027: one agent per area, one branch, one round

The first full day showed where the effort went: 61 of 141 changes failed their first reading, 97 of every 100 merged points were repairs, and of 109 finished changes that each joined with main alone, 51 did not join with the other 58. The work had been cut by task, so many small changes ran side by side on the same files. Now it is cut by the files it touches. The rules: [section 12.8](PROTOCOL.md#128-delivery-by-area-in-force-from-1-january-2027).

```mermaid
flowchart LR
    P["Open tasks"] --> A["Cut by the files<br/>they touch: areas"]
    A --> D["One agent per area<br/>writes and proves:<br/>every rule has a test that<br/>turns red without it"]
    D --> R{"Costly?<br/>keys, access,<br/>data, money"}
    R -->|yes| O["One reading<br/>of the whole area;<br/>the same reader looks<br/>at the repair alone"]
    R -->|no| J
    O --> J["One branch beside main:<br/>a program joins what is cleared,<br/>conflicts go back to their area"]
    J --> C["One round<br/>on the sum"]
    C --> M(["Merged"])
    classDef done fill:#d4edda,stroke:#2e7d32,color:#1b5e20;
    class M done;
```

| Before | Now |
|---|---|
| One agent, one pull request and one round per task | One agent per area takes all its open tasks in one go |
| The reader found what the developer had not tried | The developer tries to break its own change first, and shows it |
| A second and third reading of the same change | One reading at the end; the repair is looked at alone |
| Every change joined with a moved main by itself, again and again | A program joins everything cleared into one branch; one round on the sum |
| Each finding of a reader became a new task | A fault in older code is a task only when it costs data, money or access or stops a user |

Nothing merges red and no check is switched off: the sum is checked as strictly as a single change was.

## How it is judged

Three numbers, read again on 6 January 2027 and shown also when they are bad. Two more are shown with the chart since 1 January: the share of each day's merged points that are repairs (31 December: 97 of 100), and the share of changes that did not pass their first reading (31 December: 61 of 141; the rule has failed if it is still over 20 of 100).

| Number | 30 December | The step has failed if it is still |
|---|---|---|
| Tokens for one merged change that carries code | 65 million | over 50 million |
| Opened to merged, in the middle case | 1.6 hours | over 1 hour |
| Effort spent on joining with a moved main | 18 % | over 10 % |

## Where it stands

Green is in force, amber is being built. The live table is [section 12.6](PROTOCOL.md#126-what-is-in-force-and-what-is-being-built).

```mermaid
flowchart TB
    subgraph Before["Up to the merge"]
        direction LR
        S1["1 · Issue first"]:::build --> S2["2 · Two minutes<br/>before a push"]:::ok --> S3["3 · A runner per job,<br/>on Kubernetes"]:::build --> S4["4 · Merge<br/>at green"]:::ok --> S5["5 · Second reader<br/>only where costly"]:::ok
    end
    subgraph After["After the merge"]
        direction LR
        S6["6 · The merge<br/>books the task"]:::build --> S7["7 · Built and<br/>deployed"]:::build --> S8["8 · The walk<br/>closes the task"]:::build --> S9["9 · Every night<br/>from zero"]:::build --> S10["10 · The pipeline<br/>learns"]:::ok
    end
    Before --> After
    classDef ok fill:#d4edda,stroke:#2e7d32,color:#1b5e20;
    classDef build fill:#fff3cd,stroke:#b26a00,color:#5d3a00;
```

Until step 3 is green, the checks run on the earlier runner, by the same workflow files and with the same verdict.
The decision and its reasons: [ADR-0064](adr/0064-the-delivery-pipeline-runs-as-gitea-actions-jobs-each-a-pod-on-kubernetes.md).
