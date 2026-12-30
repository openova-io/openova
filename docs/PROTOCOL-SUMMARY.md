# How we deliver: the summary

One page with pictures, for a person. State: 30 December 2026.
The full text, for the sessions that do the work, is [section 12 of `PROTOCOL.md`](PROTOCOL.md#12-how-a-task-is-delivered-from-an-issue-to-a-validated-installation).

## The point

Every change travels **one straight line**, from an idea to a running, tested installation.
A machine checks it once at each station.
A task is **done when a user's walk passes on a real installation**, not when its code is merged.

```mermaid
flowchart LR
    I["Issue<br/>one task"] --> P["Fast checks<br/>2 minutes"]
    P --> R["One round of checks<br/>on any free machine"]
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

## Before and now

| Station | Before | Now |
|---|---|---|
| Before a push | 35 to 50 minutes of checks | 2 minutes |
| The round of checks | every check, bound to one machine | only what the change can break, on any free machine |
| The merge | by hand, one at a time | by the runner, in the minute the round is green |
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
| A round of checks bound to one machine | Agents write, the runner merges |
| The long install tests before every merge | The long tests still run, once per batch, behind the merge |

## How it is judged

Three numbers, read again on 6 January 2027 and shown also when they are bad.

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
        S1["1 · Issue first"]:::build --> S2["2 · Two minutes<br/>before a push"]:::ok --> S3["3 · Any free<br/>machine"]:::build --> S4["4 · Merge<br/>at green"]:::ok --> S5["5 · Second reader<br/>only where costly"]:::ok
    end
    subgraph After["After the merge"]
        direction LR
        S6["6 · The merge<br/>books the task"]:::build --> S7["7 · Built and<br/>deployed"]:::build --> S8["8 · The walk<br/>closes the task"]:::build --> S9["9 · Every night<br/>from zero"]:::build --> S10["10 · The pipeline<br/>learns"]:::ok
    end
    Before --> After
    classDef ok fill:#d4edda,stroke:#2e7d32,color:#1b5e20;
    classDef build fill:#fff3cd,stroke:#b26a00,color:#5d3a00;
```
