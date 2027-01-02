# North star dashboard

| Merged to main | Deployed: running on hw307, not yet tested | Validated: its own checks passed | In a release that passed twice |
|---|---|---|---|
| **1,715** of 1,814 tasks · 5,104 of 5,422 points (94%) | **0** tasks · 0 points; that they run there with no hand change is not yet proven | **0** tasks · 0 points | **0** tested + **0** not tested one by one · 0 points |

<sub>**Validated** counts the tasks on the environment whose own gate checks are green. A check that needs the environment is green only after two gate runs in a row on one release, for 14 days; a check that needs none counts once it is green; a task with no check of its own counts only when every required check is green. **In a release that passed twice** counts these and also the tasks no gate check names. Today that adds nothing: nothing is deployed.</sub>

**Not validated: 5,422 points (1,814 tasks).** 4,527 points (1,579 tasks) are merged and wait only for the gate (4,527 of these points also for the next release: nothing runs now); 1,478 of these tasks have no check of their own; 577 points (136 tasks) are merged, but a gate check that names them is not built or not yet required; 318 points (99 tasks) are not merged. What moves them: two green gate runs in a row on one clean installation move the tasks with their own check into Validated, and most of the tasks without one into the second figure only; 15 tasks (60 points) also need the gate to pass on two separate fresh installations; the others need their check built, or their merge, before that.

<sub>Gate coverage: 237 of 1,715 merged tasks are covered by a check.</sub>

Nothing that needs the running environment counts as tested: the last two gate runs in a row, [46208661784](https://github.com/openova-io/openova/actions/runs/46208661784) and [46222296673](https://github.com/openova-io/openova/actions/runs/46222296673), are 34 days old (the limit is 14 days) and both ended FAIL.

**Environment:** hw307 was wiped at 31 Dec 20:23 UTC and runs nothing now; its last installation (31 Dec 12:49 UTC) last ran candidate `66235e9`.

**In the way:** 94 required checks (ACC-G01, ACC-G03, ACC-G04, ACC-G07, ACC-G08, ACC-G09, ACC-G10, ACC-G13, ACC-G14, ACC-G16, ACC-G17, AIP-G01, AIP-G05, AIP-G06, AIP-G07, AIP-G08, AIP-G09, AIP-G10, AIP-G13, AIP-G14, AIP-G15, AIP-G22, BSS-G01, BSS-G02, BSS-G03, CLD-G06, CLD-G07, CLD-G09, CLD-G12, CMP-G01, CMP-G02, CMP-G03, CMP-G04, CMP-G06, CMP-G07, CMP-G08, CMP-G13, CMP-G14, CMP-G16, CMP-G17, CMP-G18, CMP-G19, CMP-G24, CMP-G26, CMP-G27, CMP-G30, CTL-G07, CTL-G10, CTL-G12, FND-G03, FND-G05, FND-G06, FND-G07, FND-G08, FND-G09, FND-G10, FND-G11, FND-G12, FND-G19, INF-G01, INF-G11, INF-G12, NET-G01, NET-G02, NET-G03, NET-G04, NET-G07, NET-G08, NET-G10, NET-G12, NET-G15, NET-G17, NET-G18, NET-G19, PRD-G03, PRD-G04, PRD-G08, SEC-G01, SEC-G02, SEC-G03, SEC-G04, SEC-G05, SEC-G06, SEC-G07, SEC-G08, SEC-G10, SEC-G11, SEC-G12, SEC-G13, SEC-G15, SOV-G17, SVC-G01, SVC-G02, SVC-G05) not green in the gate tool's verdict; 1,478 of 1,715 merged tasks have no check in the gate.

<table>
<tr><td colspan="4" align="center" valign="top"><a href="#burndown-in-story-points"><img src="dashboard/burndown.svg" width="820" alt="Burndown: story points not yet merged, not yet deployed, not yet validated"></a><br><sub><a href="#burndown-in-story-points">Burndown: story points not yet merged, not yet deployed, not yet validated</a></sub></td></tr>
<tr><td align="center" valign="top"><a href="#velocity-story-points-merged-per-day"><img src="dashboard/velocity-sm.svg" width="184" alt="Velocity: points merged a day"></a><br><sub><a href="#velocity-story-points-merged-per-day">Velocity: points merged a day</a></sub></td><td align="center" valign="top"><a href="#is-it-real-delivery-and-quality-measured"><img src="dashboard/funnel-sm.svg" width="184" alt="From plan to proof"></a><br><sub><a href="#is-it-real-delivery-and-quality-measured">From plan to proof</a></sub></td><td align="center" valign="top"><a href="#is-it-real-delivery-and-quality-measured"><img src="dashboard/mix-sm.svg" width="184" alt="Kind of work merged"></a><br><sub><a href="#is-it-real-delivery-and-quality-measured">Kind of work merged</a></sub></td><td align="center" valign="top"><a href="#the-product-where-it-started-and-where-it-is-now"><img src="dashboard/scores-sm.svg" width="184" alt="Score per area: start, now"></a><br><sub><a href="#the-product-where-it-started-and-where-it-is-now">Score per area: start, now</a></sub></td></tr>
<tr><td align="center" valign="top"><a href="#where-we-started-and-where-we-are-to-scale"><img src="dashboard/progress-sm.svg" width="184" alt="Size per area: built, added, to do"></a><br><sub><a href="#where-we-started-and-where-we-are-to-scale">Size per area: built, added, to do</a></sub></td><td align="center" valign="top"><a href="#when-each-product-area-is-worked-on"><img src="dashboard/roadmap-sm.svg" width="184" alt="When each area is worked on"></a><br><sub><a href="#when-each-product-area-is-worked-on">When each area is worked on</a></sub></td><td colspan="2" align="center" valign="top"><a href="#every-epic-to-scale"><img src="dashboard/epics-sm.svg" width="396" alt="Every area by effort, merged share in green"></a><br><sub><a href="#every-epic-to-scale">Every area by effort, merged share in green</a></sub></td></tr>
</table>

**Dates, and what each depends on.**

- **The plan's end, merged: target 19 Nov 05:02 UTC.** The target has passed; the last 72 hours merged 373 a day, which ends about **3 Jan** if the scope stops growing. The plan's dates count merges only. Validation has one measurement so far (the gate pair of 15 November), too few for a pace, so the dates are not yet re-based on it.
- **The new mothership on Hetzner can host new projects the standard way: likely 20 Nov 12:00 UTC** (earliest 16 Nov 02:00, could slip to 25 Nov). Depends on a Hetzner API token with raised project limits (neither exists today); a candidate that reaches a green gate on hw307 first (likely 17 Nov 12:00, could slip to 19 Nov); and how many Hetzner-only defects appear, as the Hetzner pack has not been installed since 22 May.
- **The last name has moved off the old mothership node: likely 2 Dec 18:00 UTC** (earliest 21 Nov 18:00, could slip to 20 Dec); the old node is switched off seven quiet days later, likely 9 Dec. Depends on the mothership as an installable mode, with the move of the child records (never done before); the mail move (port 25 on a new address, reverse DNS, sender reputation); and Blueprints for our own applications, two of which have no chart yet.
- The two mothership dates are those of its plan of 15 Nov 07:30 UTC.

**Today in five lines** (the 24 hours to 09:33 UTC on 2 Jan):

1. **Fires:** none in the last 24 hours.
2. **Installation:** no installation reached ready, the end of the hand-over chain, a delivery or a gate run.
3. **Repairs of main merged: 0**.
4. **Plan tasks merged: 190**, 542 points: ACC-621, ACC-628, ACC-631, ACC-634, ACC-642, ACC-646, ACC-657, ACC-664, AIP-627, AIP-635, AIP-636, BSS-614, BSS-626, BSS-629 and 176 more.
5. **On the environment:** no candidate, no wipe and no restore.

# Details

## On the environment: what is deployed and what is not

Measured from git and the gate records on main at 09:33 UTC. Merged means the task's done marker is on main. Deployed means its merge commit is in the commit the environment runs: nothing now, the last one, `rc/20261231T092353Z-66235e9`, was wiped at 31 Dec 20:23 UTC. Validated means its own checks are green: one that needs the environment in two gate runs in a row on it, one that needs none once it is green.

| State of the merged tasks | Tasks |
|---|---|
| Merged in total | 1715 |
| **Deployed**: in the commit the environment runs | **0** |
| — of these, needed a hand change on this installation, repaired on main since | not yet proven |
| **Validated**: its own checks are green in the gate tool's verdict | **0** |
| **In a release that passed twice**, with no hand change: these, and the tasks with no test of their own | **0** |
| **Merged, NOT deployed**: nothing runs now | **1715** |
| How the merged tasks are proven: on a running environment, by a fresh installation, with no environment (CI checks, guards, tests, records, lab results) | 1072, 305, 338 |

**The next installation.** The environment is not updated in place: each candidate cut from main is installed fresh, after a wipe. The next one waits for the last open repair of main, then a quiet main, a new candidate, a dump of the environment's databases and the wipe; what stands in the way now is at the top of this page. On that installation the gate runs twice with the candidate's id, and only then does a task count as validated.

### Deployed (0)

Deployed counts merged tasks whose merge commit is an ancestor of the commit the environment runs. hw307 was wiped at 31 Dec 20:23 UTC, so nothing is deployed until the next installation runs; the last one ran candidate `rc/20261231T092353Z-66235e9`.

| Task | What it does | State on the environment |
|---|---|---|

<details><summary>Of these, proven only by a fresh installation: 0 tasks, none validated</summary>

| Task | What it does | State |
|---|---|---|

</details>

<details><summary>Of these, proven in CI with no environment (checks, guards, tests, records, lab results): 0 tasks</summary>

.

</details>

### Merged and NOT deployed (1715)

A merged task is not deployed when its merge came after the commit the environment runs; it reaches the environment with the next candidate that holds it. These 1715 merged after `rc/20261231T092353Z-66235e9` was cut.

| Task | What it does | State on the environment |
|---|---|---|
| [ACC-010](plan/tickets/ACC-010.md) | Close the default-install exposure of the access gateway | **not deployed**, nothing runs now |
| ACC-020 | Spike: guacd 1.6.0 driven without the web application | **not deployed**, nothing runs now |
| ACC-030 | Spike: per-session credentials through the mount; object lock | **not deployed**, nothing runs now |
| [ACC-040](plan/tickets/ACC-040.md) | Access guards with their baselines | **not deployed**, nothing runs now |
| [ACC-050](plan/tickets/ACC-050.md) | Truth in the access documents | **not deployed**, nothing runs now |
| [ACC-060](plan/tickets/ACC-060.md) | Decision record for the access plane | **not deployed**, nothing runs now |
| [ACC-101](plan/tickets/ACC-101.md) | Delete the fabricated session surface in the API and the console | **not deployed**, nothing runs now |
| [ACC-102](plan/tickets/ACC-102.md) | The web application, its database, the seed Job and the CronJob leave the chart | **not deployed**, nothing runs now |
| [ACC-103](plan/tickets/ACC-103.md) | The target and grant kinds, their controller and the grant life cycle | **not deployed**, nothing runs now |
| [ACC-104](plan/tickets/ACC-104.md) | Session kind and reconciler, kind pod, and the exec certificate scoped to one pod | **not deployed**, nothing runs now |
| [ACC-105](plan/tickets/ACC-105.md) | OpenBao roles for the access plane | **not deployed**, nothing runs now |
| [ACC-106](plan/tickets/ACC-106.md) | Session agent and session images | **not deployed**, nothing runs now |
| [ACC-107](plan/tickets/ACC-107.md) | Broker, tunnel and client page: a pod session from the browser | **not deployed**, nothing runs now |
| [ACC-108](plan/tickets/ACC-108.md) | Admission and the session fence | **not deployed**, nothing runs now |
| [ACC-109](plan/tickets/ACC-109.md) | Delete the fabricated session surface in the API | **not deployed**, nothing runs now |
| [ACC-111](plan/tickets/ACC-111.md) | Recording store: bucket, ingest, chain, manifest, signature | **not deployed**, nothing runs now |
| [ACC-112](plan/tickets/ACC-112.md) | Playback, the player page and the integrity checks | **not deployed**, nothing runs now |
| [ACC-113](plan/tickets/ACC-113.md) | The sign-in probe no longer expects the removed remote-access web page | **not deployed**, nothing runs now |
| [ACC-114](plan/tickets/ACC-114.md) | Gate check ACC-G15: session images start hardened | **not deployed**, nothing runs now |
| [ACC-121](plan/tickets/ACC-121.md) | Intent routes for targets and grants | **not deployed**, nothing runs now |
| [ACC-122](plan/tickets/ACC-122.md) | Console: targets, requests, approvals, sessions | **not deployed**, nothing runs now |
| [ACC-123](plan/tickets/ACC-123.md) | The console pod shell opens an access session | **not deployed**, nothing runs now |
| [ACC-131](plan/tickets/ACC-131.md) | Kind ssh with signed certificates | **not deployed**, nothing runs now |
| [ACC-132](plan/tickets/ACC-132.md) | Kind database: PostgreSQL command-line workbench | **not deployed**, nothing runs now |
| [ACC-133](plan/tickets/ACC-133.md) | Organization isolation journey | **not deployed**, nothing runs now |
| [ACC-140](plan/tickets/ACC-140.md) | Framework mapping as data; runbook | **not deployed**, nothing runs now |
| [ACC-201](plan/tickets/ACC-201.md) | Spike: text for review, and the model's fit | **not deployed**, nothing runs now |
| [ACC-202](plan/tickets/ACC-202.md) | Rule file, matcher, findings | **not deployed**, nothing runs now |
| [ACC-203](plan/tickets/ACC-203.md) | Tool server for the review agents | **not deployed**, nothing runs now |
| [ACC-204](plan/tickets/ACC-204.md) | End and hold; dispositions; review screen | **not deployed**, nothing runs now |
| [ACC-205](plan/tickets/ACC-205.md) | Frame tool for the review agents | **not deployed**, nothing runs now |
| [ACC-211](plan/tickets/ACC-211.md) | Kind web: a recorded browser per session | **not deployed**, nothing runs now |
| [ACC-212](plan/tickets/ACC-212.md) | Sign-in fill for web targets | **not deployed**, nothing runs now |
| [ACC-213](plan/tickets/ACC-213.md) | Graphical database tool | **not deployed**, nothing runs now |
| [ACC-221](plan/tickets/ACC-221.md) | Spike: RDP with a directory account checked out for the session | **not deployed**, nothing runs now |
| [ACC-222](plan/tickets/ACC-222.md) | Kind rdp | **not deployed**, nothing runs now |
| [ACC-230](plan/tickets/ACC-230.md) | Live observation | **not deployed**, nothing runs now |
| [ACC-240](plan/tickets/ACC-240.md) | Platform nodes as SSH targets, without the static key | **not deployed**, nothing runs now |
| [ACC-245](plan/tickets/ACC-245.md) | Machines as SSH targets | **not deployed**, nothing runs now |
| [ACC-250](plan/tickets/ACC-250.md) | Regional brokers | **not deployed**, nothing runs now |
| [ACC-260](plan/tickets/ACC-260.md) | Remove the shared-secret leg of the exec proxy | **not deployed**, nothing runs now |
| ACC-601 | A person's role comes from the Organization's own record | **not deployed**, nothing runs now |
| ACC-602 | Every app registration is bound to the namespace that owns it | **not deployed**, nothing runs now |
| ACC-603 | The client of an app registration no longer gets the full scope of roles | **not deployed**, nothing runs now |
| ACC-604 | A client without a secret needs PKCE and exact origins | **not deployed**, nothing runs now |
| ACC-605 | The hand-over link never comes from the replay | **not deployed**, nothing runs now |
| ACC-606 | The console cookie belongs to its own host only | **not deployed**, nothing runs now |
| ACC-607 | The log of the sign-in gate (11373) | **not deployed**, nothing runs now |
| ACC-608 | The sign-in page names what the visitor opens | **not deployed**, nothing runs now |
| ACC-609 | The sign-in page and its API refuse a malformed address | **not deployed**, nothing runs now |
| ACC-610 | The sign-in page says what it opens and shows its own error texts | **not deployed**, nothing runs now |
| ACC-611 | A sign-in code stays valid when the mail service answers late | **not deployed**, nothing runs now |
| ACC-612 | The sign-in page says when a code is not confirmed as sent | **not deployed**, nothing runs now |
| ACC-613 | The code page and the sign-in dialog show words, not error codes | **not deployed**, nothing runs now |
| ACC-614 | The admin pages load no font from an outside host | **not deployed**, nothing runs now |
| ACC-615 | Every sign-in gate says what happened, and the sign-in page names where the person goes on to | **not deployed**, nothing runs now |
| ACC-616 | The API's own sign-in mail keeps the code out of the subject line | **not deployed**, nothing runs now |
| ACC-617 | Sign-out ends the session on the server | **not deployed**, nothing runs now |
| ACC-618 | The audit list shows only what happened | **not deployed**, nothing runs now |
| ACC-619 | The owner of an Organization reaches what is his, and is offered no page of the whole installation | **not deployed**, nothing runs now |
| ACC-620 | A customer's Organization has its own identity, and no application is public before its sign-in is set | **not deployed**, nothing runs now |
| ACC-621 | The owner enters his application's administration with his own sign-in | **not deployed**, nothing runs now |
| ACC-622 | Only an administrator of an Organization creates, deletes or lists its users | **not deployed**, nothing runs now |
| ACC-623 | An Organization has its own settings page, and every page it is offered is its own | **not deployed**, nothing runs now |
| ACC-625 | Sign-out ends the session on the server in the Organization console, the storefront and on the parent | **not deployed**, nothing runs now |
| ACC-626 | Gate check ACC-G14 creates a session pod that the session-pod policy admits | **not deployed**, nothing runs now |
| ACC-627 | ADR-0033 and the runbook say that each region runs its own access controller | **not deployed**, nothing runs now |
| ACC-628 | Every Organization gets its own sign-in, so a bought application opens for its people | **not deployed**, nothing runs now |
| ACC-629 | A deleted user's session ends on the sovereign-admin console | **not deployed**, nothing runs now |
| ACC-630 | An invitation from the Team page lets the invited person sign in | **not deployed**, nothing runs now |
| ACC-631 | The right to create sign-ins does not grow with the number of Organizations | **not deployed**, nothing runs now |
| ACC-632 | The old seed of the sign-in secrets is no longer handed out | **not deployed**, nothing runs now |
| ACC-633 | Only an owner or an administrator of an Organization starts its launch | **not deployed**, nothing runs now |
| ACC-634 | An Organization's address is fixed at creation, and an action reaches only the Organization it was ordered for | **not deployed**, nothing runs now |
| ACC-635 | The reads of the provisioning service answer only to those who may see the Organization | **not deployed**, nothing runs now |
| ACC-636 | A new Organization always has its owner on record | **not deployed**, nothing runs now |
| ACC-637 | A recorded access session is stored, sealed and closed | **not deployed**, nothing runs now |
| ACC-638 | The platform's sign-in page offers a way back to the application | **not deployed**, nothing runs now |
| ACC-639 | The people of an Organization are members of it at the Git server and have a work repository | **not deployed**, nothing runs now |
| ACC-640 | A person's Git connection is kept by the product and can be ended by the person | **not deployed**, nothing runs now |
| ACC-641 | The sign-in between an Organization and the platform uses a secret made for it | **not deployed**, nothing runs now |
| ACC-642 | The launch page tells the truth also after fifteen minutes and in two tabs | **not deployed**, nothing runs now |
| ACC-643 | A recording is removed when its keeping time has ended | **not deployed**, nothing runs now |
| ACC-644 | An Organization's name is taken as plain text | **not deployed**, nothing runs now |
| ACC-645 | An owner of an Organization never shares an account with a customer of an application | **not deployed**, nothing runs now |
| ACC-646 | Every address the sign-in page accepts is accepted by the identity server | **not deployed**, nothing runs now |
| ACC-647 | The owner's access of an Organization is made for every name, and reported only when it is there | **not deployed**, nothing runs now |
| ACC-648 | An installation shows that a recording can be removed once its lock has ended | **not deployed**, nothing runs now |
| ACC-649 | An Organization never takes a name the platform keeps for its own sign-in | **not deployed**, nothing runs now |
| ACC-650 | A change of an Organization reaches only the Organization that asks for it | **not deployed**, nothing runs now |
| ACC-651 | The console names a day of removal that a recording really has | **not deployed**, nothing runs now |
| ACC-652 | The test of the access event stream does not depend on the clock | **not deployed**, nothing runs now |
| ACC-653 | The first application with a public page is opened by a visitor who is not signed in | **not deployed**, nothing runs now |
| ACC-654 | The storefront says at once when a name is taken | **not deployed**, nothing runs now |
| ACC-655 | A change of an Organization's owners holds at once, and for people only | **not deployed**, nothing runs now |
| ACC-657 | An Organization ordered in the storefront has the same sign-in as one made in the console | **not deployed**, nothing runs now |
| ACC-658 | An account that was switched off with an owner is named until someone settles it | **not deployed**, nothing runs now |
| ACC-659 | The browser tests of the access page set up their targets as the platform allows, and their viewer is a viewer | **not deployed**, nothing runs now |
| ACC-660 | A person's access session starts also on an installation that uses its own registry | **not deployed**, nothing runs now |
| ACC-661 | A sign-in code opens one session | **not deployed**, nothing runs now |
| ACC-662 | Organizations on the Git server are made by the platform alone | **not deployed**, nothing runs now |
| ACC-663 | Every sign-in realm keeps its tokens short, and signing out reaches every application | **not deployed**, nothing runs now |
| ACC-664 | The count of wrong sign-in codes keeps its place and its time everywhere | **not deployed**, nothing runs now |
| ACC-665 | A mounted Secret without its entry in the register turns a check red | **not deployed**, nothing runs now |
| ACC-667 | A name that was paid for says so, and the question about it has a time limit | **not deployed**, nothing runs now |
| ACC-669 | An application that waits for its Organization's sign-in says so and goes on by itself | **not deployed**, nothing runs now |
| ACC-670 | A person whose data was erased can come back as a new customer | **not deployed**, nothing runs now |
| AIP-010 | Spike: gateway proof (agentgateway, tests T1 to T8) | **not deployed**, nothing runs now |
| AIP-020 | Spike: simulation back end proof (agent kit turned inside out) | **not deployed**, nothing runs now |
| [AIP-030](plan/tickets/AIP-030.md) | Spike: agent runtime proof (kagent 1.x on k3s, Cilium, vcluster) | **not deployed**, nothing runs now |
| [AIP-031](plan/tickets/AIP-031.md) | Spike: one sandbox substrate shared by Organizations, with grants scoped to each Organization | **not deployed**, nothing runs now |
| [AIP-040](plan/tickets/AIP-040.md) | Switch off the header-trusting metering sidecar | **not deployed**, nothing runs now |
| [AIP-041](plan/tickets/AIP-041.md) | The quota model of an Organization follows the gateway Pod without the metering sidecar | **not deployed**, nothing runs now |
| [AIP-042](plan/tickets/AIP-042.md) | Check AIP-G01 judges running containers only | **not deployed**, nothing runs now |
| [AIP-050](plan/tickets/AIP-050.md) | Agent-plane guards | **not deployed**, nothing runs now |
| [AIP-060](plan/tickets/AIP-060.md) | Decision record: the model plane | **not deployed**, nothing runs now |
| [AIP-070](plan/tickets/AIP-070.md) | Delete the hollow gateway charts | **not deployed**, nothing runs now |
| [AIP-101](plan/tickets/AIP-101.md) | Axon builds against the pinned kit and gets a test rail | **not deployed**, nothing runs now |
| [AIP-102](plan/tickets/AIP-102.md) | Tool calls passed through; no shared sessions | **not deployed**, nothing runs now |
| [AIP-103](plan/tickets/AIP-103.md) | Real streaming and real usage | **not deployed**, nothing runs now |
| [AIP-104](plan/tickets/AIP-104.md) | Limits, queue, time-outs, admin listener | **not deployed**, nothing runs now |
| [AIP-105](plan/tickets/AIP-105.md) | One owner of the credential | **not deployed**, nothing runs now |
| [AIP-106](plan/tickets/AIP-106.md) | bp-axon: chart, Blueprint file and kit slot 82 | **not deployed**, nothing runs now |
| [AIP-107](plan/tickets/AIP-107.md) | Images and structured output in Axon | **not deployed**, nothing runs now |
| [AIP-108](plan/tickets/AIP-108.md) | Shrink Axon | **not deployed**, nothing runs now |
| [AIP-109](plan/tickets/AIP-109.md) | The old gateway's values drop a commented channel example that names the vendor's host | **not deployed**, nothing runs now |
| [AIP-111](plan/tickets/AIP-111.md) | Move the sidecar, take identity from the gateway, publish quantity | **not deployed**, nothing runs now |
| [AIP-112](plan/tickets/AIP-112.md) | Streamed responses are metered | **not deployed**, nothing runs now |
| [AIP-113](plan/tickets/AIP-113.md) | Durable spool and admin routes | **not deployed**, nothing runs now |
| [AIP-114](plan/tickets/AIP-114.md) | Scripted back end: the stub subcommand | **not deployed**, nothing runs now |
| [AIP-115](plan/tickets/AIP-115.md) | No Organization can take the slug axon | **not deployed**, nothing runs now |
| [AIP-116](plan/tickets/AIP-116.md) | Kit slot 82 and the catalog seed pin bp-axon | **not deployed**, nothing runs now |
| [AIP-120](plan/tickets/AIP-120.md) | Agent tokens and the signer key set route | **not deployed**, nothing runs now |
| [AIP-130](plan/tickets/AIP-130.md) | Model contract conformance client | **not deployed**, nothing runs now |
| [AIP-131](plan/tickets/AIP-131.md) | Model checks AIP-G02 to AIP-G05 as expected-fail | **not deployed**, nothing runs now |
| [AIP-135](plan/tickets/AIP-135.md) | Nightly record for the checks that need a real model | **not deployed**, nothing runs now |
| [AIP-140](plan/tickets/AIP-140.md) | bp-model-gateway: chart and kit slot 81 | **not deployed**, nothing runs now |
| [AIP-141](plan/tickets/AIP-141.md) | bp-model-gateway: kit slots 81a and 81, Blueprint file and catalogue entry | **not deployed**, nothing runs now |
| [AIP-145](plan/tickets/AIP-145.md) | Task routes: embeddings, rerank and transcription, with their metering | **not deployed**, nothing runs now |
| [AIP-150](plan/tickets/AIP-150.md) | The tool server accepts agent tokens | **not deployed**, nothing runs now |
| [AIP-151](plan/tickets/AIP-151.md) | Tool answers are fitted and made inert | **not deployed**, nothing runs now |
| [AIP-152](plan/tickets/AIP-152.md) | The tool server reads its bearer from a file at every call | **not deployed**, nothing runs now |
| [AIP-153](plan/tickets/AIP-153.md) | The token route admits the workspace of each Organization for its own Organization | **not deployed**, nothing runs now |
| [AIP-154](plan/tickets/AIP-154.md) | An agent token acts for a person of tier admin, for create_application only | **not deployed**, nothing runs now |
| [AIP-155](plan/tickets/AIP-155.md) | Agent workspace: the Organization's own sign-in by mount and a short-lived tool identity, as the spike record says | **not deployed**, nothing runs now |
| [AIP-156](plan/tickets/AIP-156.md) | Delete the long-lived bearer seed | **not deployed**, nothing runs now |
| [AIP-157](plan/tickets/AIP-157.md) | Nothing reads the long-lived bearer | **not deployed**, nothing runs now |
| [AIP-158](plan/tickets/AIP-158.md) | The purchase funnel's install path wires no long-lived bearer | **not deployed**, nothing runs now |
| [AIP-159](plan/tickets/AIP-159.md) | The workspace Pod passes the baseline pod-security level | **not deployed**, nothing runs now |
| [AIP-160](plan/tickets/AIP-160.md) | Simulation credential routes | **not deployed**, nothing runs now |
| [AIP-170](plan/tickets/AIP-170.md) | Model gateway and tool server resolve inside Organization vclusters | **not deployed**, nothing runs now |
| [AIP-171](plan/tickets/AIP-171.md) | The signer key set resolves inside Organization virtual clusters | **not deployed**, nothing runs now |
| [AIP-181](plan/tickets/AIP-181.md) | Remove the per-Organization gateway and the proxy shell from the funnel | **not deployed**, nothing runs now |
| [AIP-182](plan/tickets/AIP-182.md) | Delete the gateway client, per-user key issuing and the administrator-token seed | **not deployed**, nothing runs now |
| [AIP-183](plan/tickets/AIP-183.md) | Delete kit slot 80 and what points at it | **not deployed**, nothing runs now |
| [AIP-184](plan/tickets/AIP-184.md) | Delete the charts, the bridge sidecar and their builds | **not deployed**, nothing runs now |
| [AIP-185](plan/tickets/AIP-185.md) | Remove the old gateway from the umbrella chart's policies | **not deployed**, nothing runs now |
| [AIP-190](plan/tickets/AIP-190.md) | Delete credential seeding and refresh outside Axon | **not deployed**, nothing runs now |
| [AIP-201](plan/tickets/AIP-201.md) | Node preparation for the sandbox class, exactly as the spike recorded | **not deployed**, nothing runs now |
| [AIP-202](plan/tickets/AIP-202.md) | Host-side fence: every namespace of an Organization reaches the model gateway and the tool server; callers of an agent runtime | **not deployed**, nothing runs now |
| [AIP-203](plan/tickets/AIP-203.md) | Chart platform/kagent, Blueprint file, conformance agent and check | **not deployed**, nothing runs now |
| [AIP-204](plan/tickets/AIP-204.md) | The agent platform's cluster mode in the kit, and the writer of an Organization's space | **not deployed**, nothing runs now |
| [AIP-221](plan/tickets/AIP-221.md) | Service skeleton, schema with migrations, outbox table, health | **not deployed**, nothing runs now |
| [AIP-222](plan/tickets/AIP-222.md) | Signal intake, grouping, candidate scoring, rule results | **not deployed**, nothing runs now |
| [AIP-223](plan/tickets/AIP-223.md) | Judge dispatcher: lanes, deadlines, agent tokens, A2A call, validation, late revision | **not deployed**, nothing runs now |
| [AIP-224](plan/tickets/AIP-224.md) | Guard library agentguard and its adversarial corpus | **not deployed**, nothing runs now |
| [AIP-225](plan/tickets/AIP-225.md) | MCP endpoint and console HTTP routes inside the service | **not deployed**, nothing runs now |
| [AIP-226](plan/tickets/AIP-226.md) | bp-ops-records: chart, Blueprint file, slot 83, caller entry and check | **not deployed**, nothing runs now |
| [AIP-227](plan/tickets/AIP-227.md) | Console read path: reverse proxy /api/v1/ops/* in catalyst-api | **not deployed**, nothing runs now |
| [AIP-228](plan/tickets/AIP-228.md) | Console pages: incident list, incident with timeline and actions, judgements | **not deployed**, nothing runs now |
| [AIP-229](plan/tickets/AIP-229.md) | Operations records: PostgreSQL store with migration 0001 and the ops-records program | **not deployed**, nothing runs now |
| [AIP-241](plan/tickets/AIP-241.md) | Correlator: template, schema, prompt, evaluation set, and the evaluation runner | **not deployed**, nothing runs now |
| [AIP-242](plan/tickets/AIP-242.md) | Investigator | **not deployed**, nothing runs now |
| [AIP-243](plan/tickets/AIP-243.md) | Scribe; the Blueprint file; the evaluation check | **not deployed**, nothing runs now |
| [AIP-244](plan/tickets/AIP-244.md) | Coordinator and problem-manager, with their rule functions | **not deployed**, nothing runs now |
| [AIP-245](plan/tickets/AIP-245.md) | Fixer; tool propose_change; change-proposal route; change_links | **not deployed**, nothing runs now |
| [AIP-250](plan/tickets/AIP-250.md) | Spike: agent workspace on the Organization's own sign-in with a short-lived tool identity | **not deployed**, nothing runs now |
| [AIP-270](plan/tickets/AIP-270.md) | Virtual keys for Organization Applications (built on first need) | **not deployed**, nothing runs now |
| [AIP-275](plan/tickets/AIP-275.md) | The meter refuses a stopped Organization | **not deployed**, nothing runs now |
| [AIP-280](plan/tickets/AIP-280.md) | Traces from gateway and agent runtime to the cluster collector | **not deployed**, nothing runs now |
| [AIP-285](plan/tickets/AIP-285.md) | A usage record lands in the billing engine | **not deployed**, nothing runs now |
| [AIP-291](plan/tickets/AIP-291.md) | bp-vllm with tool-call parser, API key file and model cache on a GPU pool | **not deployed**, nothing runs now |
| [AIP-320](plan/tickets/AIP-320.md) | Model access for a Sovereign that holds no login: backend kind upstream through the parent's gateway | **not deployed**, nothing runs now |
| [AIP-321](plan/tickets/AIP-321.md) | A Sovereign without a model sign-in reaches its parent's gateway | **not deployed**, nothing runs now |
| AIP-601 | The model back end serves the OpenAI API over a pool of logins | **not deployed**, nothing runs now |
| AIP-602 | A login of the model back end may be a key of the provider's API | **not deployed**, nothing runs now |
| AIP-603 | The agent workspace admits members of its own Organization only | **not deployed**, nothing runs now |
| AIP-604 | The model back end has a function test and a catalog card | **not deployed**, nothing runs now |
| AIP-605 | Only the sign-in gate reaches the agent workspace | **not deployed**, nothing runs now |
| AIP-606 | The agent platform's release makes the four other secrets it needs | **not deployed**, nothing runs now |
| AIP-607 | The image of the agent workspace (11383) | **not deployed**, nothing runs now |
| AIP-608 | A person who waits goes before bulk work at the model back end | **not deployed**, nothing runs now |
| AIP-609 | A stand-in answers while the model back end holds no login | **not deployed**, nothing runs now |
| AIP-610 | The agent platform starts on a fresh install | **not deployed**, nothing runs now |
| AIP-611 | The agent platform's database and settings are there at its first start | **not deployed**, nothing runs now |
| AIP-612 | The model gateway reads its provider key by the hand-in it is given | **not deployed**, nothing runs now |
| AIP-613 | The model gateway answers for four more model names | **not deployed**, nothing runs now |
| AIP-615 | The agent workspace's image is built from the next version of its source | **not deployed**, nothing runs now |
| AIP-616 | The gate of the agent workspace says what happened and offers the way on | **not deployed**, nothing runs now |
| AIP-617 | The agent workspace's image is built from agenity 0.14.0 | **not deployed**, nothing runs now |
| AIP-618 | The menu entry of the agent workspace says what is missing on an installation without an Organization | **not deployed**, nothing runs now |
| AIP-619 | The owner of an Organization can start a conversation in his agent workspace | **not deployed**, nothing runs now |
| AIP-620 | The agent workspace is measured with open models on a cloud's model service | **not deployed**, nothing runs now |
| AIP-621 | A new installation's model gateway can read the keys that verify agent tokens | **not deployed**, nothing runs now |
| AIP-622 | An Organization gets its agent runtime, and the gate has an Organization to test it in | **not deployed**, nothing runs now |
| AIP-623 | A new installation's model gateway answers, or the check says why not | **not deployed**, nothing runs now |
| AIP-624 | The agent workspace's image is built only from pinned and checked parts | **not deployed**, nothing runs now |
| AIP-625 | The agent workspace's image carries no install cache | **not deployed**, nothing runs now |
| AIP-626 | The agent workspace does not run as root | **not deployed**, nothing runs now |
| AIP-627 | The hub that joins agent workspaces to one project runs from a Blueprint | **not deployed**, nothing runs now |
| AIP-628 | The files of the agent workspace's runtime belong to root | **not deployed**, nothing runs now |
| AIP-629 | What the members of an Organization read in the document search is for its members only | **not deployed**, nothing runs now |
| AIP-630 | The tools of an Organization's agents can be set to read and change nothing | **not deployed**, nothing runs now |
| AIP-631 | A member of an Organization opens the agent workspace without a second sign-in | **not deployed**, nothing runs now |
| AIP-632 | An agent's tools change the Applications of its own project and of no other | **not deployed**, nothing runs now |
| AIP-634 | An Agenity workspace shares a namespace with other products, lets guests in past the sign-in gate, and its agents' Pods keep a size and a sign-in | **not deployed**, nothing runs now |
| AIP-635 | An agent's token follows its person's role and is found again in the audit record | **not deployed**, nothing runs now |
| AIP-636 | Every service that an agent calls asks for its person's present role | **not deployed**, nothing runs now |
| [BSS-010](plan/tickets/BSS-010.md) | Decision record: commerce and billing | **not deployed**, nothing runs now |
| [BSS-020](plan/tickets/BSS-020.md) | Truth in the status document and the engine's README | **not deployed**, nothing runs now |
| [BSS-030](plan/tickets/BSS-030.md) | Order capture never prices from a second list | **not deployed**, nothing runs now |
| [BSS-035](plan/tickets/BSS-035.md) | The storefront says when prices are unavailable | **not deployed**, nothing runs now |
| [BSS-040](plan/tickets/BSS-040.md) | Delete core/marketplace-api | **not deployed**, nothing runs now |
| [BSS-050](plan/tickets/BSS-050.md) | Ratchets of this area | **not deployed**, nothing runs now |
| [BSS-060](plan/tickets/BSS-060.md) | Gate check: self-service onboarding | **not deployed**, nothing runs now |
| [BSS-070](plan/tickets/BSS-070.md) | BSS-G01 becomes required | **not deployed**, nothing runs now |
| [BSS-071](plan/tickets/BSS-071.md) | Deleting an Organization from the storefront removes it and its namespaces in every region | **not deployed**, nothing runs now |
| [BSS-090](plan/tickets/BSS-090.md) | The engine's bus client and outbox | **not deployed**, nothing runs now |
| [BSS-101](plan/tickets/BSS-101.md) | Package offer, the default offer, and the controller's table built from it | **not deployed**, nothing runs now |
| [BSS-102](plan/tickets/BSS-102.md) | catalyst-api commits and serves the offer | **not deployed**, nothing runs now |
| [BSS-103](plan/tickets/BSS-103.md) | The organization-controller reads the committed offer | **not deployed**, nothing runs now |
| [BSS-104](plan/tickets/BSS-104.md) | Order capture prices from the committed offer | **not deployed**, nothing runs now |
| [BSS-105](plan/tickets/BSS-105.md) | The storefront reads one offer | **not deployed**, nothing runs now |
| [BSS-106](plan/tickets/BSS-106.md) | The engine publishes the offer and catalyst-api commits it | **not deployed**, nothing runs now |
| [BSS-107](plan/tickets/BSS-107.md) | An engine without packages adopts the committed offer; publication outcome; no restated prices | **not deployed**, nothing runs now |
| [BSS-108](plan/tickets/BSS-108.md) | Delete plans and add-ons from the catalog service | **not deployed**, nothing runs now |
| [BSS-109](plan/tickets/BSS-109.md) | The Organization console and the back office read the offer | **not deployed**, nothing runs now |
| [BSS-111](plan/tickets/BSS-111.md) | Decisions are recorded with an identifier and a sequence, and can be published | **not deployed**, nothing runs now |
| [BSS-112](plan/tickets/BSS-112.md) | Enforcement runs on events; the HTTP doors are deleted | **not deployed**, nothing runs now |
| [BSS-113](plan/tickets/BSS-113.md) | Spend limit and budget are evaluated when the ledger is written | **not deployed**, nothing runs now |
| [BSS-121](plan/tickets/BSS-121.md) | Checkout books exact amounts in the wallet | **not deployed**, nothing runs now |
| [BSS-122](plan/tickets/BSS-122.md) | On a Sovereign the engine settles invoices from the wallet | **not deployed**, nothing runs now |
| [BSS-123](plan/tickets/BSS-123.md) | Delete the recurring card subscription and the second invoice system | **not deployed**, nothing runs now |
| [BSS-124](plan/tickets/BSS-124.md) | The debit port: found by order, no overdraft, engine only | **not deployed**, nothing runs now |
| [BSS-125](plan/tickets/BSS-125.md) | A credited wallet settles open invoices at once | **not deployed**, nothing runs now |
| [BSS-131](plan/tickets/BSS-131.md) | The engine books model usage events | **not deployed**, nothing runs now |
| [BSS-132](plan/tickets/BSS-132.md) | Delete the money path of model usage in order capture | **not deployed**, nothing runs now |
| [BSS-133](plan/tickets/BSS-133.md) | The engine books request counts and audio seconds | **not deployed**, nothing runs now |
| [BSS-141](plan/tickets/BSS-141.md) | The cost-source credential is never a Kubernetes Secret | **not deployed**, nothing runs now |
| [BSS-142](plan/tickets/BSS-142.md) | Payment-provider keys leave the database | **not deployed**, nothing runs now |
| [BSS-150](plan/tickets/BSS-150.md) | Provider modules follow a setting | **not deployed**, nothing runs now |
| [BSS-160](plan/tickets/BSS-160.md) | The platform collector meters a virtual machine Application | **not deployed**, nothing runs now |
| [BSS-170](plan/tickets/BSS-170.md) | The storefront's application list is generated | **not deployed**, nothing runs now |
| [BSS-201](plan/tickets/BSS-201.md) | Collector interface and registry; the existing collector behind it | **not deployed**, nothing runs now |
| [BSS-202](plan/tickets/BSS-202.md) | Bill file collector (FOCUS) | **not deployed**, nothing runs now |
| [BSS-203](plan/tickets/BSS-203.md) | Neutral meter class | **not deployed**, nothing runs now |
| [BSS-301](plan/tickets/BSS-301.md) | Instance identity and the usage statement intake (parent side) | **not deployed**, nothing runs now |
| [BSS-302](plan/tickets/BSS-302.md) | An instance reports its usage (child side) | **not deployed**, nothing runs now |
| [BSS-303](plan/tickets/BSS-303.md) | The standalone installation option is proven in CI | **not deployed**, nothing runs now |
| BSS-601 | A committed offer of version 0 means that none is published | **not deployed**, nothing runs now |
| BSS-602 | The billing service checks its own server (11381) | **not deployed**, nothing runs now |
| BSS-603 | The storefront's first visitor gets the prices | **not deployed**, nothing runs now |
| BSS-604 | The address a customer is sold is the address he gets | **not deployed**, nothing runs now |
| BSS-605 | The menu entry Chargeback opens the running chargeback | **not deployed**, nothing runs now |
| BSS-606 | A wrong sign-in code at checkout gets a plain sentence | **not deployed**, nothing runs now |
| BSS-607 | A voucher link keeps its voucher for a person who is already signed in | **not deployed**, nothing runs now |
| BSS-608 | A revoked voucher stays in the list and says who revoked it and when | **not deployed**, nothing runs now |
| BSS-609 | An order on an installation of two regions completes, or says why it cannot | **not deployed**, nothing runs now |
| BSS-610 | After the order the page names an honest time and forwards when the console answers | **not deployed**, nothing runs now |
| BSS-611 | The remaining small faults of the storefront order are gone | **not deployed**, nothing runs now |
| BSS-612 | The customer gets one mail when the order is ready, and one when it failed | **not deployed**, nothing runs now |
| BSS-613 | A late event does not change what a newer launch has settled | **not deployed**, nothing runs now |
| BSS-614 | A paid order is always launched, or someone is told | **not deployed**, nothing runs now |
| BSS-615 | Checkout checks that the buyer owns the Organization it buys for | **not deployed**, nothing runs now |
| BSS-616 | A repeated checkout request is paid once | **not deployed**, nothing runs now |
| BSS-617 | An Organization's plan, applications and add-ons follow from its order | **not deployed**, nothing runs now |
| BSS-618 | An order that is told twice starts one launch | **not deployed**, nothing runs now |
| BSS-619 | A new Organization never continues the billing record of an earlier one with the same name | **not deployed**, nothing runs now |
| BSS-620 | A customer orders a larger plan for an Organization that exists | **not deployed**, nothing runs now |
| BSS-621 | One purchase stays one order in two tabs and on a second device | **not deployed**, nothing runs now |
| BSS-622 | A customer's erasure reaches billing's rows | **not deployed**, nothing runs now |
| BSS-623 | One erasure of a customer reaches every service and ends in one report | **not deployed**, nothing runs now |
| BSS-624 | A paid order is always announced, also when the message system is away | **not deployed**, nothing runs now |
| BSS-626 | A customer sees an unpaid name as the customer's own, and an Organization is paid once | **not deployed**, nothing runs now |
| BSS-628 | One launch of an order wins, whatever the clocks say | **not deployed**, nothing runs now |
| BSS-629 | A paid order that cannot be launched is paid back | **not deployed**, nothing runs now |
| BSS-630 | A restored Organization is not asked to pay its open order again | **not deployed**, nothing runs now |
| BSS-631 | A new order goes through whatever order the storefront and billing are rolled in | **not deployed**, nothing runs now |
| BSS-632 | An Organization starts only when its order is settled | **not deployed**, nothing runs now |
| BSS-633 | A person whose change has to wait reads a plain sentence | **not deployed**, nothing runs now |
| BSS-634 | An order paid at an older billing service is still shown as placed after a new sign-in | **not deployed**, nothing runs now |
| BSS-635 | A customer pays the total he saw | **not deployed**, nothing runs now |
| BSS-636 | A customer reads what became of each application of his order and of his money | **not deployed**, nothing runs now |
| BSS-637 | An order goes through also when a setting of an application cannot be stored | **not deployed**, nothing runs now |
| BSS-638 | The bill tells the platform's own workloads from a customer's by what the platform recorded | **not deployed**, nothing runs now |
| BSS-639 | What is kept after an erasure goes on its end day | **not deployed**, nothing runs now |
| BSS-640 | The checkout compares the currency too, and says a refusal where it is heard | **not deployed**, nothing runs now |
| BSS-641 | An erasure in billing finds the address in every form, and nothing writes it again | **not deployed**, nothing runs now |
| BSS-642 | A customer's credit is spent only in its own currency | **not deployed**, nothing runs now |
| BSS-643 | Two copies of billing can start at the same moment | **not deployed**, nothing runs now |
| [BSS-S1](plan/tickets/BSS-S1.md) | Spike: suite sign-in, suite access to the engine API, and the price list a fresh Sovereign shows | **not deployed**, nothing runs now |
| BSS-S2 | Spike: does the operator-hosted cloud export a FOCUS cost file | **not deployed**, nothing runs now |
| [CLD-010](plan/tickets/CLD-010.md) | Provider-leak scanner with a falling baseline | **not deployed**, nothing runs now |
| [CLD-021](plan/tickets/CLD-021.md) | Delete the 24 infrastructure mutation routes and the claim writer | **not deployed**, nothing runs now |
| [CLD-022](plan/tickets/CLD-022.md) | Delete the infrastructure mutation dialogs from the console | **not deployed**, nothing runs now |
| [CLD-023](plan/tickets/CLD-023.md) | Delete the Hetzner-only Compositions, their definitions and orphan manifests | **not deployed**, nothing runs now |
| [CLD-030](plan/tickets/CLD-030.md) | Per-Organization databases use the Sovereign's storage class | **not deployed**, nothing runs now |
| [CLD-040](plan/tickets/CLD-040.md) | Run the shared render test in CI and pin a golden render | **not deployed**, nothing runs now |
| CLD-050 | Spike: Workspace mechanics on Crossplane 2 with bucket state, encryption, mirrors and the offline key | **not deployed**, nothing runs now |
| CLD-055 | Spike: machine kind and reduced kit for the local pack | **not deployed**, nothing runs now |
| [CLD-061](plan/tickets/CLD-061.md) | Crossplane 1.18 to 1.19 | **not deployed**, nothing runs now |
| [CLD-062](plan/tickets/CLD-062.md) | Crossplane 1.19 to 1.20 | **not deployed**, nothing runs now |
| [CLD-063](plan/tickets/CLD-063.md) | Mirror the Crossplane packages | **not deployed**, nothing runs now |
| [CLD-064](plan/tickets/CLD-064.md) | Convert the adoption Composition to pipeline mode | **not deployed**, nothing runs now |
| [CLD-065](plan/tickets/CLD-065.md) | Crossplane 1.20 to 2.4 | **not deployed**, nothing runs now |
| [CLD-066](plan/tickets/CLD-066.md) | provider-opentofu v1.1.11 by digest | **not deployed**, nothing runs now |
| [CLD-067](plan/tickets/CLD-067.md) | Gate check CLD-G06 as a suite file | **not deployed**, nothing runs now |
| [CLD-068](plan/tickets/CLD-068.md) | A cloud adoption Workspace recovers after a plan that timed out | **not deployed**, nothing runs now |
| [CLD-070](plan/tickets/CLD-070.md) | Decision record and truthful contract documents | **not deployed**, nothing runs now |
| [CLD-071](plan/tickets/CLD-071.md) | Decision record 0024: the primary substrate moved on 2026-05-22; status of the earlier substrate | **not deployed**, nothing runs now |
| [CLD-075](plan/tickets/CLD-075.md) | Generator for the provider and profile tables | **not deployed**, nothing runs now |
| [CLD-076](plan/tickets/CLD-076.md) | Documents link to the generated provider tables | **not deployed**, nothing runs now |
| [CLD-080](plan/tickets/CLD-080.md) | Contract directory: module contract, profile schema, pack schema, conventions, two profiles | **not deployed**, nothing runs now |
| [CLD-086](plan/tickets/CLD-086.md) | local module and reduced kit | **not deployed**, nothing runs now |
| [CLD-087](plan/tickets/CLD-087.md) | CI job conformance-local | **not deployed**, nothing runs now |
| [CLD-088](plan/tickets/CLD-088.md) | local pack: profile, adapter, overlay (first files-only proof) | **not deployed**, nothing runs now |
| [CLD-089](plan/tickets/CLD-089.md) | Local pack: the console in the kit core, its address and an owner session file for the suite | **not deployed**, nothing runs now |
| [CLD-090](plan/tickets/CLD-090.md) | The three modules meet contract version 1; conformance tests | **not deployed**, nothing runs now |
| [CLD-091](plan/tickets/CLD-091.md) | The local pack connects the meshes of its two regions | **not deployed**, nothing runs now |
| [CLD-092](plan/tickets/CLD-092.md) | Seal hook conformance and the profile's seal section | **not deployed**, nothing runs now |
| [CLD-093](plan/tickets/CLD-093.md) | Contract rule: adding a region plans only additions | **not deployed**, nothing runs now |
| [CLD-094](plan/tickets/CLD-094.md) | Standing check CLD-G12: the plan of a provisioned deployment shows no change | **not deployed**, nothing runs now |
| [CLD-101](plan/tickets/CLD-101.md) | Golden files for the variables the engine writes | **not deployed**, nothing runs now |
| [CLD-102](plan/tickets/CLD-102.md) | Delete the dead Provision method of the provider port | **not deployed**, nothing runs now |
| [CLD-103](plan/tickets/CLD-103.md) | Credentials map, validation through the port, storage class from the profile | **not deployed**, nothing runs now |
| [CLD-104](plan/tickets/CLD-104.md) | The engine writes neutral variables; adapters write their own | **not deployed**, nothing runs now |
| [CLD-105](plan/tickets/CLD-105.md) | Post-apply and apply-error hooks become capability interfaces | **not deployed**, nothing runs now |
| [CLD-106](plan/tickets/CLD-106.md) | Operator credentials from mounted files | **not deployed**, nothing runs now |
| [CLD-107](plan/tickets/CLD-107.md) | Command provider-identity and capability IdentityManager | **not deployed**, nothing runs now |
| [CLD-108](plan/tickets/CLD-108.md) | Generated provider registry | **not deployed**, nothing runs now |
| [CLD-109](plan/tickets/CLD-109.md) | Port interface, capability interfaces | **not deployed**, nothing runs now |
| [CLD-111](plan/tickets/CLD-111.md) | Wipe and janitor through capabilities | **not deployed**, nothing runs now |
| [CLD-112](plan/tickets/CLD-112.md) | Credential check from the profile; one registry | **not deployed**, nothing runs now |
| [CLD-113](plan/tickets/CLD-113.md) | Mesh and topology read the profile | **not deployed**, nothing runs now |
| [CLD-114](plan/tickets/CLD-114.md) | Adoption map, name lists and schema enums | **not deployed**, nothing runs now |
| [CLD-115](plan/tickets/CLD-115.md) | The VPC pre-flight becomes the Huawei adapter's Preflighter | **not deployed**, nothing runs now |
| [CLD-116](plan/tickets/CLD-116.md) | The wipe removes first what its own destroy cannot remove on the reference cloud, and says so | **not deployed**, nothing runs now |
| [CLD-121](plan/tickets/CLD-121.md) | Providers routes | **not deployed**, nothing runs now |
| [CLD-122](plan/tickets/CLD-122.md) | The wizard renders providers, credentials, regions and flavors from the profile | **not deployed**, nothing runs now |
| [CLD-123](plan/tickets/CLD-123.md) | Wipe, decommission and cloud pages without provider names | **not deployed**, nothing runs now |
| [CLD-124](plan/tickets/CLD-124.md) | Remove the legacy credential aliases | **not deployed**, nothing runs now |
| [CLD-125](plan/tickets/CLD-125.md) | Check CLD-G07 reads the provider packs in the region the API runs in | **not deployed**, nothing runs now |
| [CLD-131](plan/tickets/CLD-131.md) | Provider substitutes move from the template into the modules (pure move) | **not deployed**, nothing runs now |
| [CLD-132](plan/tickets/CLD-132.md) | Remaining provider tests become injected inputs | **not deployed**, nothing runs now |
| [CLD-133](plan/tickets/CLD-133.md) | Secondary-region suspend keys are set for every provider | **not deployed**, nothing runs now |
| [CLD-134](plan/tickets/CLD-134.md) | The reference cloud's profile declares its user-data limit; the guard checks it | **not deployed**, nothing runs now |
| [CLD-141](plan/tickets/CLD-141.md) | Protect provider releases from pruning before they move | **not deployed**, nothing runs now |
| [CLD-142](plan/tickets/CLD-142.md) | Neutral storage gate | **not deployed**, nothing runs now |
| [CLD-143](plan/tickets/CLD-143.md) | One Velero chart | **not deployed**, nothing runs now |
| [CLD-144](plan/tickets/CLD-144.md) | Provider overlays replace provider-named flags | **not deployed**, nothing runs now |
| [CLD-145](plan/tickets/CLD-145.md) | Give live Sovereigns their provider-pack Kustomization | **not deployed**, nothing runs now |
| [CLD-146](plan/tickets/CLD-146.md) | Hetzner values leave the shared network slot; storage driver name from the profile | **not deployed**, nothing runs now |
| [CLD-147](plan/tickets/CLD-147.md) | Remove the prune protection | **not deployed**, nothing runs now |
| [CLD-151](plan/tickets/CLD-151.md) | Huawei plug-in chart; the route job leaves the shared network chart | **not deployed**, nothing runs now |
| [CLD-152](plan/tickets/CLD-152.md) | cloud-controller: load-balancer members and route runs follow Node events | **not deployed**, nothing runs now |
| [CLD-161](plan/tickets/CLD-161.md) | Installation document for the installation in use | **not deployed**, nothing runs now |
| [CLD-162](plan/tickets/CLD-162.md) | The Huawei module and adapter take installation values as inputs | **not deployed**, nothing runs now |
| [CLD-163](plan/tickets/CLD-163.md) | Installation literals leave shared charts and scripts | **not deployed**, nothing runs now |
| [CLD-164](plan/tickets/CLD-164.md) | Installation-literal check | **not deployed**, nothing runs now |
| [CLD-165](plan/tickets/CLD-165.md) | Billing engine: the cloud endpoint is a required setting | **not deployed**, nothing runs now |
| CLD-166 | The mothership holds the checked installation document of the installation in use | **not deployed**, nothing runs now |
| [CLD-167](plan/tickets/CLD-167.md) | The disk driver's node Pods are replaced node by node, each at a drain | **not deployed**, nothing runs now |
| [CLD-168](plan/tickets/CLD-168.md) | The catalyst API no longer copies the postgres hub Secrets that External Secrets owns | **not deployed**, nothing runs now |
| [CLD-171](plan/tickets/CLD-171.md) | State in the bucket, encrypted; ProviderConfig cloud | **not deployed**, nothing runs now |
| [CLD-172](plan/tickets/CLD-172.md) | The ClusterProviderConfig cloud and the provisioning engine read the OpenTofu provider mirror | **not deployed**, nothing runs now |
| [CLD-173](plan/tickets/CLD-173.md) | Facts for unit modules: day2_facts, the facts ConfigMap, the join token | **not deployed**, nothing runs now |
| [CLD-174](plan/tickets/CLD-174.md) | Unit module nodepool for the local and Huawei packs, proven as plain unit Workspaces | **not deployed**, nothing runs now |
| [CLD-175](plan/tickets/CLD-175.md) | NodePool definition with its two Compositions | **not deployed**, nothing runs now |
| [CLD-176](plan/tickets/CLD-176.md) | Bootstrap unit provisioner-access: the provisioner's API-port rule leaves the bootstrap module | **not deployed**, nothing runs now |
| [CLD-177](plan/tickets/CLD-177.md) | Admission rule on the module address of a Workspace | **not deployed**, nothing runs now |
| [CLD-181](plan/tickets/CLD-181.md) | Hetzner pack: inventory by name prefix | **not deployed**, nothing runs now |
| [CLD-182](plan/tickets/CLD-182.md) | Re-prove Hetzner, single region | **not deployed**, nothing runs now |
| [CLD-183](plan/tickets/CLD-183.md) | Second provider: dedicated seal volume on control-plane nodes | **not deployed**, nothing runs now |
| [CLD-184](plan/tickets/CLD-184.md) | Second provider: front doors declared by the module on host ports; the value controller leaves the schema | **not deployed**, nothing runs now |
| [CLD-185](plan/tickets/CLD-185.md) | Hetzner control-plane cloud-init with the post-back on fits the module size guard | **not deployed**, nothing runs now |
| [CLD-201](plan/tickets/CLD-201.md) | AWS bootstrap module | **not deployed**, nothing runs now |
| [CLD-202](plan/tickets/CLD-202.md) | AWS profile, adapter and overlay | **not deployed**, nothing runs now |
| [CLD-203](plan/tickets/CLD-203.md) | AWS unit module nodepool and its Composition | **not deployed**, nothing runs now |
| [CLD-204](plan/tickets/CLD-204.md) | AWS live walk | **not deployed**, nothing runs now |
| CLD-205 | An AWS Sovereign adds and removes workers by itself within bounds a commit sets | **not deployed**, nothing runs now |
| [CLD-211](plan/tickets/CLD-211.md) | Pack tokens and the additive check | **not deployed**, nothing runs now |
| [CLD-212](plan/tickets/CLD-212.md) | Hard-zero directories; retire the old guard | **not deployed**, nothing runs now |
| [CLD-221](plan/tickets/CLD-221.md) | Object storage, native side: unit module day2/objectbucket and Composition objectbucket-native | **not deployed**, nothing runs now |
| [CLD-222](plan/tickets/CLD-222.md) | PostgreSQL, native side: unit module day2/postgresinstance and Composition postgresinstance-native | **not deployed**, nothing runs now |
| CLD-601 | CLD-G09 no longer looks for a label that nothing writes | **not deployed**, nothing runs now |
| CLD-602 | A gate check judges a Sovereign of one region on Huawei | **not deployed**, nothing runs now |
| CLD-603 | The parent holds several named accounts of one cloud, and a creation names one | **not deployed**, nothing runs now |
| CLD-605 | An installation waits and tries again when the cloud has no public address to give | **not deployed**, nothing runs now |
| CLD-606 | A node pool with bounds shrinks, ends and grows from nothing without a hand | **not deployed**, nothing runs now |
| CLD-607 | A region makes and renews the join token of its node pools with bounds | **not deployed**, nothing runs now |
| CLD-608 | The wait for a public address keeps to the installation's own time | **not deployed**, nothing runs now |
| [CMP-005](plan/tickets/CMP-005.md) | Decision record: the compliance plane | **not deployed**, nothing runs now |
| [CMP-010](plan/tickets/CMP-010.md) | Gate checks: the score moves by push; the shown mode is the engine's mode | **not deployed**, nothing runs now |
| [CMP-012](plan/tickets/CMP-012.md) | Guard: legacy policy count may only fall; the upgrade acknowledgement value is forbidden | **not deployed**, nothing runs now |
| [CMP-014](plan/tickets/CMP-014.md) | Run the policy chart's tests on every pull request | **not deployed**, nothing runs now |
| [CMP-016](plan/tickets/CMP-016.md) | An optional informer kind starts when its definition arrives | **not deployed**, nothing runs now |
| [CMP-020](plan/tickets/CMP-020.md) | The API tells the truth: live mode, no fixture data, no invented list | **not deployed**, nothing runs now |
| [CMP-021](plan/tickets/CMP-021.md) | CMP-G02 becomes required once the pinned catalyst-api carries CMP-020 | **not deployed**, nothing runs now |
| [CMP-022](plan/tickets/CMP-022.md) | The console stops claiming what does not exist | **not deployed**, nothing runs now |
| [CMP-023](plan/tickets/CMP-023.md) | The policies route shows the mode the engine carries after the audit window, and CMP-G02 reads namespaced policies | **not deployed**, nothing runs now |
| [CMP-024](plan/tickets/CMP-024.md) | The API's cache holds the namespaced policy kinds, and its fan-out never sends on a closed channel | **not deployed**, nothing runs now |
| [CMP-030](plan/tickets/CMP-030.md) | Package internal/compliance: types and pure score functions | **not deployed**, nothing runs now |
| [CMP-032](plan/tickets/CMP-032.md) | The aggregator uses the package: subjects, one judge, seven results; duplicate evaluators deleted | **not deployed**, nothing runs now |
| [CMP-036](plan/tickets/CMP-036.md) | Kit slot 27a: values document, hand-over variable, definitions on upgrade | **not deployed**, nothing runs now |
| [CMP-041](plan/tickets/CMP-041.md) | ComplianceModel: definition, data files, chart template, exemptions, guard | **not deployed**, nothing runs now |
| [CMP-042](plan/tickets/CMP-042.md) | ComplianceModel: the per-cluster loader of catalyst-api, and check CMP-G03 | **not deployed**, nothing runs now |
| [CMP-043](plan/tickets/CMP-043.md) | CMP-G03 is required in the conformance pack | **not deployed**, nothing runs now |
| [CMP-045](plan/tickets/CMP-045.md) | Posture routes and the change stream | **not deployed**, nothing runs now |
| [CMP-052](plan/tickets/CMP-052.md) | Posture hub: Overview, Workload, Readiness | **not deployed**, nothing runs now |
| [CMP-053](plan/tickets/CMP-053.md) | Delete the old compliance pages and the old stream frames | **not deployed**, nothing runs now |
| [CMP-058](plan/tickets/CMP-058.md) | Engine to the 1.19 line | **not deployed**, nothing runs now |
| [CMP-061](plan/tickets/CMP-061.md) | Engine values, informer kinds and mode adapter for the current policy kinds | **not deployed**, nothing runs now |
| [CMP-062](plan/tickets/CMP-062.md) | Validate policies to ValidatingPolicy, batch 1 (7 policies) | **not deployed**, nothing runs now |
| [CMP-063](plan/tickets/CMP-063.md) | Validate policies to ValidatingPolicy, batch 2 (7 policies) | **not deployed**, nothing runs now |
| [CMP-064](plan/tickets/CMP-064.md) | Validate policies to ValidatingPolicy, batch 3 (7 policies) | **not deployed**, nothing runs now |
| [CMP-065](plan/tickets/CMP-065.md) | Mutate policies to MutatingPolicy: inject-gitea-source-secretref | **not deployed**, nothing runs now |
| [CMP-066](plan/tickets/CMP-066.md) | Delete what is left: the stub and the test-only set; the access policy gets its suite | **not deployed**, nothing runs now |
| [CMP-067](plan/tickets/CMP-067.md) | The kit's own workloads pass the enforced policies, and a guard proves it on every pull request | **not deployed**, nothing runs now |
| [CMP-068](plan/tickets/CMP-068.md) | Pod security: enforce baseline on Organization namespaces | **not deployed**, nothing runs now |
| [CMP-069](plan/tickets/CMP-069.md) | Engine to the 1.20 line | **not deployed**, nothing runs now |
| [CMP-071](plan/tickets/CMP-071.md) | Policy files in every region's folder: scopes, the write functions, the empty document | **not deployed**, nothing runs now |
| [CMP-072](plan/tickets/CMP-072.md) | Mode change from the screen | **not deployed**, nothing runs now |
| [CMP-073](plan/tickets/CMP-073.md) | The bootstrap window follows the hand-over variable | **not deployed**, nothing runs now |
| [CMP-074](plan/tickets/CMP-074.md) | Lock stage policy to deny | **not deployed**, nothing runs now |
| [CMP-075](plan/tickets/CMP-075.md) | Policy files in every region's folder: the alignment function at start-up, the local pack's document kept | **not deployed**, nothing runs now |
| [CMP-076](plan/tickets/CMP-076.md) | Delete the parent's enforce patch | **not deployed**, nothing runs now |
| [CMP-077](plan/tickets/CMP-077.md) | Mutate policies to MutatingPolicy: stamp-cilium-enforced-label | **not deployed**, nothing runs now |
| [CMP-078](plan/tickets/CMP-078.md) | Mutate policies to MutatingPolicy: app-label-mutate | **not deployed**, nothing runs now |
| [CMP-079](plan/tickets/CMP-079.md) | Validate policies to ValidatingPolicy: forbid-nodeport-service and the live check that reads it | **not deployed**, nothing runs now |
| [CMP-081](plan/tickets/CMP-081.md) | ComplianceDecision: kind, admission rule, routes, effect on findings | **not deployed**, nothing runs now |
| [CMP-082](plan/tickets/CMP-082.md) | Decisions screen and the request dialogs | **not deployed**, nothing runs now |
| [CMP-083](plan/tickets/CMP-083.md) | Engine exception for a waiver on an enforcing policy | **not deployed**, nothing runs now |
| [CMP-084](plan/tickets/CMP-084.md) | Validate policies to ValidatingPolicy: flux-managed, and the CronJob guard judges the new kind | **not deployed**, nothing runs now |
| [CMP-085](plan/tickets/CMP-085.md) | Remediation requests | **not deployed**, nothing runs now |
| [CMP-086](plan/tickets/CMP-086.md) | The access policy moves into the policy chart | **not deployed**, nothing runs now |
| [CMP-087](plan/tickets/CMP-087.md) | Gate check CMP-G06 after the move of the access policy | **not deployed**, nothing runs now |
| [CMP-088](plan/tickets/CMP-088.md) | Scanner to the current line | **not deployed**, nothing runs now |
| [CMP-089](plan/tickets/CMP-089.md) | The trivy operator stays within its memory in every region | **not deployed**, nothing runs now |
| [CMP-091](plan/tickets/CMP-091.md) | Scanner kinds in the cache; vulnerabilities by workload | **not deployed**, nothing runs now |
| [CMP-092](plan/tickets/CMP-092.md) | Configuration audit, secrets in images, risky roles, benchmark | **not deployed**, nothing runs now |
| [CMP-093](plan/tickets/CMP-093.md) | Security tab | **not deployed**, nothing runs now |
| [CMP-094](plan/tickets/CMP-094.md) | Vulnerability scanning produces reports in every region | **not deployed**, nothing runs now |
| [CMP-095](plan/tickets/CMP-095.md) | An owner of a customer Organization cannot grant into another Organization | **not deployed**, nothing runs now |
| [CMP-098](plan/tickets/CMP-098.md) | Sensor to the current line | **not deployed**, nothing runs now |
| [CMP-101](plan/tickets/CMP-101.md) | Runtime detections by push: side-car to NATS, consumer, view | **not deployed**, nothing runs now |
| [CMP-111](plan/tickets/CMP-111.md) | Derived checks on events and deadlines; backup recency | **not deployed**, nothing runs now |
| [CMP-113](plan/tickets/CMP-113.md) | Continuity and the Resilience screen | **not deployed**, nothing runs now |
| [CMP-114](plan/tickets/CMP-114.md) | Stability, certificate and delivery checks | **not deployed**, nothing runs now |
| [CMP-121](plan/tickets/CMP-121.md) | Framework mappings, native benchmarks and per-framework scores | **not deployed**, nothing runs now |
| [CMP-123](plan/tickets/CMP-123.md) | Frameworks screen | **not deployed**, nothing runs now |
| [CMP-125](plan/tickets/CMP-125.md) | OSCAL export | **not deployed**, nothing runs now |
| [CMP-131](plan/tickets/CMP-131.md) | Daily snapshot, history route and screen; the unread history bucket goes | **not deployed**, nothing runs now |
| [CMP-141](plan/tickets/CMP-141.md) | Organization view | **not deployed**, nothing runs now |
| [CMP-150](plan/tickets/CMP-150.md) | Regions and producers: the Clusters view | **not deployed**, nothing runs now |
| [CMP-152](plan/tickets/CMP-152.md) | Break-glass uses on the Clusters view | **not deployed**, nothing runs now |
| [CMP-154](plan/tickets/CMP-154.md) | Secrets axis: the signals of the secrets area | **not deployed**, nothing runs now |
| [CMP-155](plan/tickets/CMP-155.md) | Access signals on the posture hub | **not deployed**, nothing runs now |
| [CMP-156](plan/tickets/CMP-156.md) | Machine reports in the read model | **not deployed**, nothing runs now |
| [CMP-170](plan/tickets/CMP-170.md) | Efficiency measure | **not deployed**, nothing runs now |
| CMP-601 | The machine scan Jobs run on an installed environment | **not deployed**, nothing runs now |
| CMP-602 | The drift detector reads the Sigstore trust root | **not deployed**, nothing runs now |
| CMP-603 | Flow records hold no header value | **not deployed**, nothing runs now |
| CMP-604 | The metric store (11377) | **not deployed**, nothing runs now |
| CMP-605 | The compliance page loses no result when many arrive at once | **not deployed**, nothing runs now |
| CMP-606 | The audit check starts a workload that the scanner sees | **not deployed**, nothing runs now |
| CMP-S1 | Spike: new policy kinds, exceptions, time conditions and the test tool on the 1.19 engine line | **not deployed**, nothing runs now |
| CMP-S2 | Spike: side-car publish to NATS, payload shape, heartbeat | **not deployed**, nothing runs now |
| CMP-S3 | Spike: scanner report labels, publication date, benchmark report names, report volume | **not deployed**, nothing runs now |
| CMP-S4 | Spike: etcd load from report objects | **not deployed**, nothing runs now |
| CMP-S5 | Spike: do Organization workloads pass the baseline pod-security level | **not deployed**, nothing runs now |
| CMP-S6 | Spike: does a requestedAt stamp make a HelmRelease re-read valuesFrom on the installed Flux line | **not deployed**, nothing runs now |
| [CTL-010](plan/tickets/CTL-010.md) | Guard: no new direct cluster write | **not deployed**, nothing runs now |
| [CTL-020](plan/tickets/CTL-020.md) | Guard: no new polling loop | **not deployed**, nothing runs now |
| [CTL-025](plan/tickets/CTL-025.md) | Guard: the handler package and main may only shrink | **not deployed**, nothing runs now |
| [CTL-030](plan/tickets/CTL-030.md) | Delete the endpoint pipeline and the two duplicate registrations | **not deployed**, nothing runs now |
| [CTL-032](plan/tickets/CTL-032.md) | Remove kubectl and helm from the API image | **not deployed**, nothing runs now |
| [CTL-035](plan/tickets/CTL-035.md) | Route registration leaves main() | **not deployed**, nothing runs now |
| [CTL-038](plan/tickets/CTL-038.md) | The API accepts a Job's service-account token, confined to one Organization | **not deployed**, nothing runs now |
| [CTL-039](plan/tickets/CTL-039.md) | Read routes for the region registry and the Environment list | **not deployed**, nothing runs now |
| [CTL-040](plan/tickets/CTL-040.md) | Flux manifests to stable API versions | **not deployed**, nothing runs now |
| [CTL-041](plan/tickets/CTL-041.md) | Bootstrap-kit HelmRepository documents to source v1 | **not deployed**, nothing runs now |
| [CTL-044](plan/tickets/CTL-044.md) | Publish contracts C3 and C4 | **not deployed**, nothing runs now |
| [CTL-045](plan/tickets/CTL-045.md) | Publish contract C9 and its tool | **not deployed**, nothing runs now |
| CTL-050 | Spike: push trigger, batch commit and lock on the pinned versions | **not deployed**, nothing runs now |
| CTL-055 | Spike S10: Gitea push mirror between two Giteas on one database | **not deployed**, nothing runs now |
| [CTL-060](plan/tickets/CTL-060.md) | Decision record for the write path, the lock and the backbone | **not deployed**, nothing runs now |
| [CTL-061](plan/tickets/CTL-061.md) | A decision record names the one writer of Environment objects and the package that denies their stage | **not deployed**, nothing runs now |
| [CTL-110](plan/tickets/CTL-110.md) | Commit library gitwrite | **not deployed**, nothing runs now |
| [CTL-112](plan/tickets/CTL-112.md) | Region scopes of the commit library | **not deployed**, nothing runs now |
| [CTL-120](plan/tickets/CTL-120.md) | Fleet intent path and its Kustomization | **not deployed**, nothing runs now |
| [CTL-122](plan/tickets/CTL-122.md) | Organization intent path, its Kustomization and its account | **not deployed**, nothing runs now |
| [CTL-126](plan/tickets/CTL-126.md) | One robot per Organization as committer | **not deployed**, nothing runs now |
| [CTL-130](plan/tickets/CTL-130.md) | Receiver and system webhook | **not deployed**, nothing runs now |
| [CTL-132](plan/tickets/CTL-132.md) | Ten-minute safety interval | **not deployed**, nothing runs now |
| [CTL-150](plan/tickets/CTL-150.md) | Intent lock in audit mode, with its report | **not deployed**, nothing runs now |
| [CTL-151](plan/tickets/CTL-151.md) | Intent-lock report and the check that the lock holds | **not deployed**, nothing runs now |
| [CTL-160](plan/tickets/CTL-160.md) | Package intent: validate, serialise, commit, wait | **not deployed**, nothing runs now |
| [CTL-162](plan/tickets/CTL-162.md) | Batch A: Application intent from Git | **not deployed**, nothing runs now |
| [CTL-170](plan/tickets/CTL-170.md) | Inspection: where chart-seeded Applications live and who reads them | **not deployed**, nothing runs now |
| [CTL-172](plan/tickets/CTL-172.md) | Platform charts take placement from values | **not deployed**, nothing runs now |
| [CTL-174](plan/tickets/CTL-174.md) | Platform placement is committed, not patched | **not deployed**, nothing runs now |
| [CTL-176](plan/tickets/CTL-176.md) | Remove lookup from the platform Application templates | **not deployed**, nothing runs now |
| [CTL-180](plan/tickets/CTL-180.md) | Batch B1: Organization record from Git | **not deployed**, nothing runs now |
| [CTL-182](plan/tickets/CTL-182.md) | Batch B3: Environment objects from Git | **not deployed**, nothing runs now |
| [CTL-190](plan/tickets/CTL-190.md) | Batch B2: suspend, resume and overage by commit | **not deployed**, nothing runs now |
| [CTL-195](plan/tickets/CTL-195.md) | Entitlement decisions arrive as events | **not deployed**, nothing runs now |
| [CTL-201](plan/tickets/CTL-201.md) | Parity file for the Organization pipelines | **not deployed**, nothing runs now |
| [CTL-202](plan/tickets/CTL-202.md) | DNS records as a step of the organization-controller | **not deployed**, nothing runs now |
| [CTL-203](plan/tickets/CTL-203.md) | Identity clients as a step of the organization-controller | **not deployed**, nothing runs now |
| [CTL-204](plan/tickets/CTL-204.md) | Console certificate as a step of the organization-controller | **not deployed**, nothing runs now |
| [CTL-205](plan/tickets/CTL-205.md) | Initial Applications and the storefront path through the API | **not deployed**, nothing runs now |
| [CTL-207](plan/tickets/CTL-207.md) | Delete the legacy overlay, the pipeline state and the second client | **not deployed**, nothing runs now |
| [CTL-208](plan/tickets/CTL-208.md) | Delete the org-tenants Flux source | **not deployed**, nothing runs now |
| [CTL-210](plan/tickets/CTL-210.md) | Batch C: access grants from Git | **not deployed**, nothing runs now |
| [CTL-220](plan/tickets/CTL-220.md) | Batch D1: the marketplace setting from Git | **not deployed**, nothing runs now |
| [CTL-222](plan/tickets/CTL-222.md) | Batch D2: console sidebar overrides from Git | **not deployed**, nothing runs now |
| [CTL-223](plan/tickets/CTL-223.md) | Settings, Menu accepts console pages as menu candidates | **not deployed**, nothing runs now |
| [CTL-224](plan/tickets/CTL-224.md) | Batch D3: ad-hoc schedules from Git | **not deployed**, nothing runs now |
| [CTL-230](plan/tickets/CTL-230.md) | Batch F: resource browser | **not deployed**, nothing runs now |
| [CTL-231](plan/tickets/CTL-231.md) | Resource browser: Git-owned objects refused, break-glass for the rest | **not deployed**, nothing runs now |
| [CTL-232](plan/tickets/CTL-232.md) | Operations audited; reconciler suspend and resume refused | **not deployed**, nothing runs now |
| [CTL-233](plan/tickets/CTL-233.md) | Console: Git-owned objects show Managed by Git | **not deployed**, nothing runs now |
| [CTL-240](plan/tickets/CTL-240.md) | Batch G: catalogue writers onto the library | **not deployed**, nothing runs now |
| [CTL-242](plan/tickets/CTL-242.md) | Catalogue edits are stored as the edited card fields only | **not deployed**, nothing runs now |
| [CTL-250](plan/tickets/CTL-250.md) | Retire giteapr and the iac repository; guard for Git writers | **not deployed**, nothing runs now |
| [CTL-260](plan/tickets/CTL-260.md) | Controllers' Git writes onto the library | **not deployed**, nothing runs now |
| [CTL-300](plan/tickets/CTL-300.md) | The running stream is the declared one | **not deployed**, nothing runs now |
| [CTL-320](plan/tickets/CTL-320.md) | Durable audit | **not deployed**, nothing runs now |
| [CTL-330](plan/tickets/CTL-330.md) | The services stop building the Kafka client | **not deployed**, nothing runs now |
| [CTL-331](plan/tickets/CTL-331.md) | The shared events package is Kafka-free | **not deployed**, nothing runs now |
| [CTL-332](plan/tickets/CTL-332.md) | The service modules no longer require the Kafka client | **not deployed**, nothing runs now |
| [CTL-333](plan/tickets/CTL-333.md) | The org-services chart stops setting REDPANDA_BROKERS | **not deployed**, nothing runs now |
| [CTL-340](plan/tickets/CTL-340.md) | Jobs store subscribe; flow stream event-driven; jobs stream route | **not deployed**, nothing runs now |
| [CTL-345](plan/tickets/CTL-345.md) | The flow endpoints answer only from the local store; check CTL-G12 | **not deployed**, nothing runs now |
| [CTL-346](plan/tickets/CTL-346.md) | Kit slots 56 and 57 (flow server and emitter) leave the kit | **not deployed**, nothing runs now |
| [CTL-347](plan/tickets/CTL-347.md) | The flow server and adapter sources, charts and builds are deleted | **not deployed**, nothing runs now |
| [CTL-348](plan/tickets/CTL-348.md) | The flow host leaves the sign-in gate and the DNS name list | **not deployed**, nothing runs now |
| [CTL-350](plan/tickets/CTL-350.md) | Applications views from the informer cache | **not deployed**, nothing runs now |
| [CTL-355](plan/tickets/CTL-355.md) | Delete the second showback meter | **not deployed**, nothing runs now |
| [CTL-360](plan/tickets/CTL-360.md) | Live-query hook and removal of the first-rank polls | **not deployed**, nothing runs now |
| [CTL-370](plan/tickets/CTL-370.md) | Second-rank polls: Application detail pages | **not deployed**, nothing runs now |
| [CTL-372](plan/tickets/CTL-372.md) | Second-rank polls: resources pages | **not deployed**, nothing runs now |
| [CTL-374](plan/tickets/CTL-374.md) | Second-rank polls: networking page | **not deployed**, nothing runs now |
| [CTL-376](plan/tickets/CTL-376.md) | Second-rank polls: architecture, readiness chip, cloud-list panes | **not deployed**, nothing runs now |
| [CTL-410](plan/tickets/CTL-410.md) | Application controller on controller-runtime | **not deployed**, nothing runs now |
| [CTL-415](plan/tickets/CTL-415.md) | Identity values reach every Application of a customer Organization | **not deployed**, nothing runs now |
| [CTL-420](plan/tickets/CTL-420.md) | Watches in the organization and environment controllers | **not deployed**, nothing runs now |
| CTL-601 | A new card reaches the catalog | **not deployed**, nothing runs now |
| CTL-602 | The releases of one Organization are fenced from each other | **not deployed**, nothing runs now |
| CTL-603 | The list of curatable Blueprints asks the Sovereign's own Organization | **not deployed**, nothing runs now |
| CTL-604 | The console says what an uninstall does (11382) | **not deployed**, nothing runs now |
| CTL-605 | The console's primary button is filled in the brand colour | **not deployed**, nothing runs now |
| CTL-606 | A refused own cloud key moves the focus to the reason every time | **not deployed**, nothing runs now |
| CTL-607 | The handler package's tests pass twice in one process | **not deployed**, nothing runs now |
| CTL-608 | The filled buttons of the resource pages are readable in the dark theme | **not deployed**, nothing runs now |
| CTL-609 | Hint texts are readable in the light sign-in dialog | **not deployed**, nothing runs now |
| [CTL-610](plan/tickets/CTL-610.md) | Rebuild-from-Git drill | **not deployed**, nothing runs now |
| CTL-611 | The converging pill is readable in the light theme | **not deployed**, nothing runs now |
| CTL-612 | A handed-over Sovereign knows its own cloud installation | **not deployed**, nothing runs now |
| CTL-613 | A signed-in viewer reads the installation, or is told what the role may not see | **not deployed**, nothing runs now |
| CTL-614 | The console's menu stays on every page, and sign-in returns to the page that was asked for | **not deployed**, nothing runs now |
| CTL-615 | A Git mirror between regions never overwrites a follower that is ahead | **not deployed**, nothing runs now |
| CTL-616 | The Resources page shows the cluster's real version and all its workers | **not deployed**, nothing runs now |
| CTL-617 | The console shows only what was measured | **not deployed**, nothing runs now |
| CTL-618 | The audit page shows a new event without a reload | **not deployed**, nothing runs now |
| CTL-619 | The repair of the links between regions is safe against a parallel change and a stop of the server | **not deployed**, nothing runs now |
| [CTL-620](plan/tickets/CTL-620.md) | Flux upgrade to the 2.10 line | **not deployed**, nothing runs now |
| CTL-621 | Removing an application removes it, and a delete by hand is answered with the right way | **not deployed**, nothing runs now |
| CTL-622 | The import after the hand-over has no unlocked read and starts again after an error | **not deployed**, nothing runs now |
| CTL-623 | A drill that takes one region away and measures what the other one keeps | **not deployed**, nothing runs now |
| CTL-624 | The shared databases keep their second copy in the other region | **not deployed**, nothing runs now |
| CTL-625 | A slow answer about serving is waited for, not taken for no answer | **not deployed**, nothing runs now |
| CTL-627 | The handler package's tests run without a data race | **not deployed**, nothing runs now |
| CTL-628 | Where a cloud does not let the Sovereign replace its key, the console says so and leads the owner there | **not deployed**, nothing runs now |
| CTL-629 | A removed child Sovereign can no longer call its parent | **not deployed**, nothing runs now |
| CTL-630 | A parent's pages show a child only as a child | **not deployed**, nothing runs now |
| CTL-631 | The parent's hand-over route knows its caller first, and a wipe leaves no file of a destroyed cluster | **not deployed**, nothing runs now |
| CTL-632 | A record that was deleted does not come back | **not deployed**, nothing runs now |
| CTL-633 | A Sovereign's own regions are not entries that can be removed from its list | **not deployed**, nothing runs now |
| CTL-634 | The parent learns that a released Sovereign is gone and frees its key | **not deployed**, nothing runs now |
| CTL-635 | A follower region's Continuum has the writer's Git token, so a move of the Primary starts at once | **not deployed**, nothing runs now |
| CTL-636 | The new Primary region of a moved Application has its sign-in secret, and a failed upgrade does not undo the move | **not deployed**, nothing runs now |
| CTL-637 | A running move does not hold up an Organization's other changes | **not deployed**, nothing runs now |
| CTL-638 | Continuum writes to a Sovereign's Git server with an identity of its own that carries only the rights it needs | **not deployed**, nothing runs now |
| CTL-639 | A lost region that answers again before the promotion is demoted with a token like in a planned move | **not deployed**, nothing runs now |
| CTL-640 | The check of a lost region accepts a second copy in the other region beside one in the own region | **not deployed**, nothing runs now |
| CTL-641 | The gate judges the recovery times after the loss of a region in a check of their own | **not deployed**, nothing runs now |
| [CTL-650](plan/tickets/CTL-650.md) | Commit the platform Applications to Git instead of writing them to the cluster | **not deployed**, nothing runs now |
| [CTL-651](plan/tickets/CTL-651.md) | Read an old placement form without writing it back to the cluster | **not deployed**, nothing runs now |
| [CTL-700](plan/tickets/CTL-700.md) | Pull-request mode of the commit library | **not deployed**, nothing runs now |
| [CTL-710](plan/tickets/CTL-710.md) | Push for the Organization console and the storefront | **not deployed**, nothing runs now |
| [CTL-800](plan/tickets/CTL-800.md) | Decision record 0027: the region-loss contract | **not deployed**, nothing runs now |
| [CTL-801](plan/tickets/CTL-801.md) | Git copy: each region's Git server has its own database, and the writer push-mirrors to every follower | **not deployed**, nothing runs now |
| [CTL-802](plan/tickets/CTL-802.md) | Promotion: a writer lease on the witness and a one-commit writer value | **not deployed**, nothing runs now |
| [CTL-810](plan/tickets/CTL-810.md) | Delete the legacy promoter and failback templates | **not deployed**, nothing runs now |
| [CTL-815](plan/tickets/CTL-815.md) | One Continuum definition file | **not deployed**, nothing runs now |
| [CTL-816](plan/tickets/CTL-816.md) | A peer region's serving verdict reaches the Application, and the API sees a running move | **not deployed**, nothing runs now |
| [CTL-820](plan/tickets/CTL-820.md) | Region-loss gate check | **not deployed**, nothing runs now |
| [CTL-821](plan/tickets/CTL-821.md) | Publish refuses a chart archive it would drop, and says what happens next | **not deployed**, nothing runs now |
| CTL-822 | An install that converges after its budget reaches its hand-over by itself | **not deployed**, nothing runs now |
| CTL-823 | After the hand-over the Sovereign's own API takes up the link between its regions at once, not at its next restart | **not deployed**, nothing runs now |
| CTL-824 | An application installed on two regions has an address, and the address follows the Primary | **not deployed**, nothing runs now |
| CTL-825 | Agent Pods count in the customer's plan and on the bill | **not deployed**, nothing runs now |
| CTL-826 | A plan says how many agents run at the same time | **not deployed**, nothing runs now |
| CTL-827 | The database operator runs with two replicas, so naming another standby does not wait for one Pod | **not deployed**, nothing runs now |
| CTL-828 | A paired database confirms a write when the other region and one more local instance hold it | **not deployed**, nothing runs now |
| CTL-829 | The snapshots of an Organization's agent workers go with the Organization | **not deployed**, nothing runs now |
| CTL-830 | The removal of an Organization names a worker namespace that does not go | **not deployed**, nothing runs now |
| CTL-831 | A person sees at once that the loss of a region is not covered | **not deployed**, nothing runs now |
| CTL-832 | Leases write a bounded number of commits | **not deployed**, nothing runs now |
| CTL-833 | An upgrade moves Flux before the parts that need the newer one | **not deployed**, nothing runs now |
| CTL-834 | The writer of a database is judged by who holds the lease now | **not deployed**, nothing runs now |
| CTL-835 | Decision record: a Git mirror asks before it pushes | **not deployed**, nothing runs now |
| CTL-836 | A site tunnel that stays down writes one line and not one at each pass | **not deployed**, nothing runs now |
| CTL-837 | Every region of an installation may send its notices through the parent | **not deployed**, nothing runs now |
| CTL-838 | The right to send notices through the parent ends with the installation | **not deployed**, nothing runs now |
| CTL-839 | A registration for notices is completed when a region answers late | **not deployed**, nothing runs now |
| CTL-840 | A cluster that is named twice does not stop the registration for notices | **not deployed**, nothing runs now |
| CTL-841 | A Sovereign that is a parent takes the first call of a child's second region | **not deployed**, nothing runs now |
| CTL-842 | A value removed in the console also leaves an older installation | **not deployed**, nothing runs now |
| CTL-843 | A region counts as ready only when its Compositions are there | **not deployed**, nothing runs now |
| CTL-844 | The test of a committed change's order does not depend on the speed of the machine | **not deployed**, nothing runs now |
| CTL-845 | A value removed in the console leaves a platform Application, whichever version had set it | **not deployed**, nothing runs now |
| CTL-846 | The handler folder of the platform's API gives whole subjects to packages of their own | **not deployed**, nothing runs now |
| CTL-847 | A wipe never meets the installation it runs on, nor a second one of the same record | **not deployed**, nothing runs now |
| CTL-848 | What is left to remove after a child was let go is finished also after a restart | **not deployed**, nothing runs now |
| CTL-849 | An application that is not offered or not built is refused before anything paid is made | **not deployed**, nothing runs now |
| CTL-851 | The bound on a lease's commits is tested where it could cost a failover | **not deployed**, nothing runs now |
| CTL-853 | The packages that left the handler folder are read by the same checks | **not deployed**, nothing runs now |
| FND-001 | Spike: the merge queue under release-writer pushes | **not deployed**, nothing runs now |
| FND-002 | Spike: the gate runner reaches every region | **not deployed**, nothing runs now |
| [FND-011](plan/tickets/FND-011.md) | CI bumps chart versions; pull requests may not | **not deployed**, nothing runs now |
| [FND-012](plan/tickets/FND-012.md) | Stop the tracker commits | **not deployed**, nothing runs now |
| [FND-013](plan/tickets/FND-013.md) | Merge queue: aggregate check, queue triggers, rulesets and code owners as files | **not deployed**, nothing runs now |
| [FND-014](plan/tickets/FND-014.md) | A deployment may name the Git ref it follows | **not deployed**, nothing runs now |
| [FND-015](plan/tickets/FND-015.md) | Candidate tool and cut workflow | **not deployed**, nothing runs now |
| [FND-017](plan/tickets/FND-017.md) | The workflows that push to main themselves push under the release-writer identity | **not deployed**, nothing runs now |
| [FND-018](plan/tickets/FND-018.md) | The release writer leaves main in step: no pin goes backwards, and the umbrella follows a catalogue move | **not deployed**, nothing runs now |
| [FND-019](plan/tickets/FND-019.md) | The release writer moves the pin of a chart that several kit slots install | **not deployed**, nothing runs now |
| [FND-020](plan/tickets/FND-020.md) | A pull request is not red because main was between two commits of a release | **not deployed**, nothing runs now |
| [FND-021](plan/tickets/FND-021.md) | Plan file and plan tool | **not deployed**, nothing runs now |
| [FND-022](plan/tickets/FND-022.md) | Scope fence, dependency gate and CI-run acceptance | **not deployed**, nothing runs now |
| [FND-023](plan/tickets/FND-023.md) | Ticket template, linter and the executor rules in PROTOCOL.md | **not deployed**, nothing runs now |
| [FND-024](plan/tickets/FND-024.md) | The deploy-bump action and its 20 callers push under the release-writer identity | **not deployed**, nothing runs now |
| [FND-025](plan/tickets/FND-025.md) | The rulesets name the release-writer key; a push outside the queue is judged by what it changes | **not deployed**, nothing runs now |
| [FND-026](plan/tickets/FND-026.md) | Two tasks that share only record files may run together | **not deployed**, nothing runs now |
| [FND-027](plan/tickets/FND-027.md) | A moved funnel pin rebuilds the provisioning image; the openclaw build writes no seed pin | **not deployed**, nothing runs now |
| [FND-028](plan/tickets/FND-028.md) | Four image builds and the catalog build are green on main again | **not deployed**, nothing runs now |
| [FND-029](plan/tickets/FND-029.md) | A published chart version is never published again with other content | **not deployed**, nothing runs now |
| [FND-031](plan/tickets/FND-031.md) | Gate manifest and verdict tool; the mode and the override go | **not deployed**, nothing runs now |
| [FND-032](plan/tickets/FND-032.md) | Record version 2 and the check registry | **not deployed**, nothing runs now |
| [FND-033](plan/tickets/FND-033.md) | Checks: candidate identity, zero touch, nodes, releases and pods | **not deployed**, nothing runs now |
| [FND-034](plan/tickets/FND-034.md) | Checks: NodePort, front doors, mesh, encryption, clean wipe; journeys as checks | **not deployed**, nothing runs now |
| [FND-035](plan/tickets/FND-035.md) | The gate workflow | **not deployed**, nothing runs now |
| [FND-036](plan/tickets/FND-036.md) | Sign-in as a gate check | **not deployed**, nothing runs now |
| [FND-037](plan/tickets/FND-037.md) | Retire the shell verifier | **not deployed**, nothing runs now |
| [FND-038](plan/tickets/FND-038.md) | Suite helper: a test Organization and a Blueprint install | **not deployed**, nothing runs now |
| [FND-039](plan/tickets/FND-039.md) | The suite writes the provision block of a cloud record | **not deployed**, nothing runs now |
| [FND-040](plan/tickets/FND-040.md) | Stability register and the frozen-path check | **not deployed**, nothing runs now |
| [FND-041](plan/tickets/FND-041.md) | The suite selects only the checks that are Go files of the suite | **not deployed**, nothing runs now |
| [FND-042](plan/tickets/FND-042.md) | An acceptance command of a ticket pipes a tested command only after set -o pipefail | **not deployed**, nothing runs now |
| [FND-043](plan/tickets/FND-043.md) | An acceptance loop of a ticket stops at its first failing pass | **not deployed**, nothing runs now |
| [FND-044](plan/tickets/FND-044.md) | A tested command of an acceptance command is not read through a command substitution that is an argument | **not deployed**, nothing runs now |
| [FND-045](plan/tickets/FND-045.md) | The pin-sync audit names the release writer for a drift of release-owned lines and does not fail on one in flight | **not deployed**, nothing runs now |
| [FND-046](plan/tickets/FND-046.md) | A chart version the release writer publishes is packaged from the chart main holds at that version | **not deployed**, nothing runs now |
| [FND-051](plan/tickets/FND-051.md) | Billing-engine and tool-server tests run on pull requests | **not deployed**, nothing runs now |
| [FND-052](plan/tickets/FND-052.md) | Tests that run nowhere join the matrix | **not deployed**, nothing runs now |
| [FND-053](plan/tickets/FND-053.md) | Go lint ratchet | **not deployed**, nothing runs now |
| [FND-054](plan/tickets/FND-054.md) | Console lint ratchet; the switched-off suite is deleted | **not deployed**, nothing runs now |
| [FND-055](plan/tickets/FND-055.md) | Vulnerability and secret scans, new findings only | **not deployed**, nothing runs now |
| [FND-056](plan/tickets/FND-056.md) | Pin the two moving actions; ratchets for actions and base images | **not deployed**, nothing runs now |
| [FND-057](plan/tickets/FND-057.md) | The privacy guard fails closed and runs on every branch | **not deployed**, nothing runs now |
| [FND-058](plan/tickets/FND-058.md) | The guard-wiring meta-guard never reports a guard that a workflow runs as orphaned | **not deployed**, nothing runs now |
| [FND-059](plan/tickets/FND-059.md) | The guards that run on every pull request share a few jobs | **not deployed**, nothing runs now |
| [FND-061](plan/tickets/FND-061.md) | One signing action, used by the control-plane images first | **not deployed**, nothing runs now |
| [FND-062](plan/tickets/FND-062.md) | Every image and chart build signs through the action | **not deployed**, nothing runs now |
| [FND-063](plan/tickets/FND-063.md) | Release key pair: platform images carry a key signature | **not deployed**, nothing runs now |
| [FND-064](plan/tickets/FND-064.md) | Custody procedure of the release key, safe rotation, and the pre-live statement | **not deployed**, nothing runs now |
| [FND-065](plan/tickets/FND-065.md) | A workflow started by hand signs every pinned image and chart with the release key | **not deployed**, nothing runs now |
| [FND-070](plan/tickets/FND-070.md) | Baseline: one fresh provision of `main` as it stands | **not deployed**, nothing runs now |
| [FND-071](plan/tickets/FND-071.md) | Leftover lister: a read-only listing of what a wiped deployment left in the cloud account, failing closed | **not deployed**, nothing runs now |
| [FND-072](plan/tickets/FND-072.md) | Flight checklist in the lifecycle script: the sweep command and the fire that refuses without a clean sweep | **not deployed**, nothing runs now |
| [FND-073](plan/tickets/FND-073.md) | The gate runs twice against the standing environment once it carries the candidate, with no wipe | **not deployed**, nothing runs now |
| [FND-074](plan/tickets/FND-074.md) | Pre-flight: the fires on a parent domain in the last seven days | **not deployed**, nothing runs now |
| [FND-075](plan/tickets/FND-075.md) | The gate record carries the pre-flight numbers: quota headroom and the leftover count | **not deployed**, nothing runs now |
| [FND-076](plan/tickets/FND-076.md) | The standing environment is updated through the release route by a workflow of the repository | **not deployed**, nothing runs now |
| [FND-077](plan/tickets/FND-077.md) | The flight sweep counts the DNS records a wiped deployment left | **not deployed**, nothing runs now |
| [FND-078](plan/tickets/FND-078.md) | The gate's cluster jobs run as a Job on the parent | **not deployed**, nothing runs now |
| [FND-079](plan/tickets/FND-079.md) | The gate has a scoped access to the parent | **not deployed**, nothing runs now |
| [FND-080](plan/tickets/FND-080.md) | Set the manifest from the baseline | **not deployed**, nothing runs now |
| [FND-088](plan/tickets/FND-088.md) | The event registry and the shared bus package no longer name the Sandbox request subject | **not deployed**, nothing runs now |
| [FND-089](plan/tickets/FND-089.md) | The storefront offers no Sandbox agent picks and the order request carries no agents field | **not deployed**, nothing runs now |
| [FND-091](plan/tickets/FND-091.md) | Remove committed binaries and root clutter; add the hygiene guard | **not deployed**, nothing runs now |
| [FND-092](plan/tickets/FND-092.md) | Stop building the Sandbox images | **not deployed**, nothing runs now |
| [FND-093](plan/tickets/FND-093.md) | Remove the Sandbox surface of the API | **not deployed**, nothing runs now |
| [FND-094](plan/tickets/FND-094.md) | Remove the Sandbox pages of the console | **not deployed**, nothing runs now |
| [FND-095](plan/tickets/FND-095.md) | Remove the Sandbox orchestrator, grants and cutover entries | **not deployed**, nothing runs now |
| [FND-096](plan/tickets/FND-096.md) | Remove the Sandbox sources | **not deployed**, nothing runs now |
| [FND-097](plan/tickets/FND-097.md) | Remove the unshipped console, the one job that drives it and the tests that only target it | **not deployed**, nothing runs now |
| [FND-098](plan/tickets/FND-098.md) | Remove one retired chart folder and one dead harness | **not deployed**, nothing runs now |
| [FND-099](plan/tickets/FND-099.md) | Remove two custom resources that nothing reads | **not deployed**, nothing runs now |
| [FND-101](plan/tickets/FND-101.md) | Truth reset of the status surfaces | **not deployed**, nothing runs now |
| [FND-102](plan/tickets/FND-102.md) | Inventory generators and the drift check | **not deployed**, nothing runs now |
| [FND-103](plan/tickets/FND-103.md) | State markers and their ratchet | **not deployed**, nothing runs now |
| [FND-104](plan/tickets/FND-104.md) | Truth patch of the canonical documents | **not deployed**, nothing runs now |
| [FND-105](plan/tickets/FND-105.md) | Security control matrix: format and generator | **not deployed**, nothing runs now |
| [FND-106](plan/tickets/FND-106.md) | Decision records 0022, 0023 and 0025; index and header corrections | **not deployed**, nothing runs now |
| [FND-107](plan/tickets/FND-107.md) | The bot that flips acceptance rows keeps the tally and provenance lines true | **not deployed**, nothing runs now |
| [FND-110](plan/tickets/FND-110.md) | Guard: no Kyverno engine at 1.20 while a legacy policy exists | **not deployed**, nothing runs now |
| [FND-130](plan/tickets/FND-130.md) | The gate suite runs on the local provider pack on every pull request | **not deployed**, nothing runs now |
| [FND-131](plan/tickets/FND-131.md) | A run without journeys asserts only what the pack holds: discovery of the journey objects is left out, and the scope check is a cloud check | **not deployed**, nothing runs now |
| [FND-132](plan/tickets/FND-132.md) | The conformance run of a pull request installs the kit charts of that pull request | **not deployed**, nothing runs now |
| [FND-133](plan/tickets/FND-133.md) | The conformance run of a pull request installs the kit charts of that pull request, proven by a run of its own | **not deployed**, nothing runs now |
| [FND-134](plan/tickets/FND-134.md) | A conformance run runs the pull request's own catalyst-api image | **not deployed**, nothing runs now |
| [FND-136](plan/tickets/FND-136.md) | The conformance pack restarts a node and judges what comes back | **not deployed**, nothing runs now |
| [FND-138](plan/tickets/FND-138.md) | The plan counts a dependency as done when it is merged | **not deployed**, nothing runs now |
| [FND-141](plan/tickets/FND-141.md) | Flight workflow: one fresh installation with pre-flight and leftover sweep | **not deployed**, nothing runs now |
| [FND-142](plan/tickets/FND-142.md) | The upgrade leg | **not deployed**, nothing runs now |
| [FND-143](plan/tickets/FND-143.md) | Release-writer commits batch at the cut | **not deployed**, nothing runs now |
| [FND-144](plan/tickets/FND-144.md) | The train publishes the release | **not deployed**, nothing runs now |
| [FND-151](plan/tickets/FND-151.md) | The suite as an image, with the `self` selection | **not deployed**, nothing runs now |
| [FND-152](plan/tickets/FND-152.md) | Chart `bp-conformance` and its slot | **not deployed**, nothing runs now |
| [FND-153](plan/tickets/FND-153.md) | The suite image and its signed build | **not deployed**, nothing runs now |
| [FND-154](plan/tickets/FND-154.md) | Check FND-G01 in its `self` form | **not deployed**, nothing runs now |
| [FND-155](plan/tickets/FND-155.md) | The `self` selection run by a Job on the local provider pack | **not deployed**, nothing runs now |
| [FND-156](plan/tickets/FND-156.md) | The conformance account exists on every Sovereign | **not deployed**, nothing runs now |
| [FND-157](plan/tickets/FND-157.md) | A gate run reads the storefront's sign-in code from a mailbox on the Sovereign under test | **not deployed**, nothing runs now |
| [FND-161](plan/tickets/FND-161.md) | Row map and browser harness | **not deployed**, nothing runs now |
| [FND-162](plan/tickets/FND-162.md) | Console regression: applications grid, application detail, catalogue | **not deployed**, nothing runs now |
| [FND-163](plan/tickets/FND-163.md) | Console regression: jobs, resource views, cloud and infrastructure read pages | **not deployed**, nothing runs now |
| [FND-164](plan/tickets/FND-164.md) | Console regression: Organizations, users and access, settings | **not deployed**, nothing runs now |
| [FND-165](plan/tickets/FND-165.md) | Console regression: compliance, sovereignty and hand-over pages, storefront pages | **not deployed**, nothing runs now |
| [FND-166](plan/tickets/FND-166.md) | Retire the ledger tooling | **not deployed**, nothing runs now |
| [FND-171](plan/tickets/FND-171.md) | Remove the fabricated playback route and its preflight route | **not deployed**, nothing runs now |
| [FND-173](plan/tickets/FND-173.md) | Remove the unimported type mirror | **not deployed**, nothing runs now |
| [FND-181](plan/tickets/FND-181.md) | Decision record 0036: backup and restore | **not deployed**, nothing runs now |
| [FND-182](plan/tickets/FND-182.md) | Scheduled etcd snapshots to the Sovereign's object store | **not deployed**, nothing runs now |
| [FND-183](plan/tickets/FND-183.md) | Scheduled backups of the platform databases | **not deployed**, nothing runs now |
| [FND-184](plan/tickets/FND-184.md) | Scheduled Git bundles of the Sovereign's repositories | **not deployed**, nothing runs now |
| [FND-185](plan/tickets/FND-185.md) | Restore drills as gate checks | **not deployed**, nothing runs now |
| [FND-191](plan/tickets/FND-191.md) | Remove the second matcher's job handling from the API | **not deployed**, nothing runs now |
| [FND-192](plan/tickets/FND-192.md) | Remove the second matcher from the console | **not deployed**, nothing runs now |
| [FND-193](plan/tickets/FND-193.md) | Remove the chart `bp-syft-grype`, its slot and its pins | **not deployed**, nothing runs now |
| [FND-201](plan/tickets/FND-201.md) | Spike: what the telemetry pipeline delivers today, and which collector stays | **not deployed**, nothing runs now |
| [FND-202](plan/tickets/FND-202.md) | Decision record 0035: one telemetry pipeline, alert events, declared objectives | **not deployed**, nothing runs now |
| [FND-203](plan/tickets/FND-203.md) | One collector pipeline per cluster | **not deployed**, nothing runs now |
| [FND-204](plan/tickets/FND-204.md) | Alerts leave the cluster as events on the bus | **not deployed**, nothing runs now |
| [FND-205](plan/tickets/FND-205.md) | Declared objectives, and the observability gate check | **not deployed**, nothing runs now |
| [FND-206](plan/tickets/FND-206.md) | The size budget of a story leaves out the lines a registered generator writes | **not deployed**, nothing runs now |
| [FND-207](plan/tickets/FND-207.md) | A check stays green on the newest valid pair until a newer record says otherwise | **not deployed**, nothing runs now |
| [FND-208](plan/tickets/FND-208.md) | The size check of a pull request measures a chart that has dependencies | **not deployed**, nothing runs now |
| [FND-209](plan/tickets/FND-209.md) | The ruler evaluates every declared objective | **not deployed**, nothing runs now |
| [FND-601](plan/tickets/FND-601.md) | Every repair merged to main is a task of the plan with points | **not deployed**, nothing runs now |
| FND-603 | A release cut fills the origin before it judges it | **not deployed**, nothing runs now |
| FND-604 | A document separator is not an image | **not deployed**, nothing runs now |
| FND-605 | The timing tests no longer depend on the machine's load | **not deployed**, nothing runs now |
| FND-606 | A release cut starts no background git maintenance | **not deployed**, nothing runs now |
| FND-607 | The register names the new virtual-cluster chart | **not deployed**, nothing runs now |
| FND-608 | A chart's default render names images that exist | **not deployed**, nothing runs now |
| FND-609 | The release builder runs as a check over a changed chart | **not deployed**, nothing runs now |
| FND-610 | A repair pull request without its task is refused | **not deployed**, nothing runs now |
| FND-611 | A guard parses every published chart strictly | **not deployed**, nothing runs now |
| FND-612 | The notification chart's image pin follows the build by itself | **not deployed**, nothing runs now |
| FND-613 | The guard against polling also sees a wait by a timer in a loop | **not deployed**, nothing runs now |
| FND-614 | The run of the tree guards before a push covers the steps that only a pull request starts | **not deployed**, nothing runs now |
| FND-615 | A check that needs a whole machine takes the first free machine | **not deployed**, nothing runs now |
| FND-616 | The check of the Huawei infrastructure has time enough on a loaded machine | **not deployed**, nothing runs now |
| FND-617 | The gate's child walk runs only when a gate run asks for it | **not deployed**, nothing runs now |
| FND-618 | The signing step waits until the registry serves what it has just written | **not deployed**, nothing runs now |
| FND-620 | The documents describe the cutover steps that exist | **not deployed**, nothing runs now |
| FND-621 | A gate run's browser checks run on the installation from our own machines | **not deployed**, nothing runs now |
| FND-622 | The gate's required checks run on a standing installation before a release, and what a fresh one shares is repaired | **not deployed**, nothing runs now |
| FND-623 | The progress page names its proof correctly and shows every installation | **not deployed**, nothing runs now |
| FND-625 | The acceptance suite's continuity test is formatted, and the round checks it | **not deployed**, nothing runs now |
| FND-626 | The gate's tooling counts the nodes of an installation on two providers | **not deployed**, nothing runs now |
| FND-627 | Our own runner chooses a machine by what it can really carry | **not deployed**, nothing runs now |
| FND-628 | A run of our own runner that is stopped ends everywhere, and says so | **not deployed**, nothing runs now |
| FND-629 | Every result of our own runner reaches the commit it belongs to | **not deployed**, nothing runs now |
| FND-630 | The contract of the changing routes names all of them | **not deployed**, nothing runs now |
| FND-631 | The test of a consumer that is ahead of its stream starts its server reliably | **not deployed**, nothing runs now |
| FND-633 | The release gate signs in to the identity provider and its browser checks run | **not deployed**, nothing runs now |
| FND-634 | The gate learns each region's outside address from the installation's own record | **not deployed**, nothing runs now |
| FND-635 | The contract of the changing routes also names those outside the control plane's API | **not deployed**, nothing runs now |
| FND-636 | The acceptance suite runs without a data race | **not deployed**, nothing runs now |
| FND-637 | The control-plane API's code is formatted, and the round keeps it so | **not deployed**, nothing runs now |
| FND-638 | A release run takes OpenTofu from the check machine, not from an outside site | **not deployed**, nothing runs now |
| FND-639 | A second attempt that succeeds counts, and the release chain goes on | **not deployed**, nothing runs now |
| FND-640 | The code comments and the status page name the cutover's real steps | **not deployed**, nothing runs now |
| FND-643 | The check of a chart's annotations is green for every chart and starts when a chart changes | **not deployed**, nothing runs now |
| FND-645 | The gate judges the ended first key on an environment that has stood for eight days | **not deployed**, nothing runs now |
| FND-649 | Every render of the charts takes the Kubernetes version of the release | **not deployed**, nothing runs now |
| FND-650 | A cut refuses node content that is older than its first-boot program | **not deployed**, nothing runs now |
| FND-651 | One command names every image of ours that is older than its code | **not deployed**, nothing runs now |
| FND-652 | The cut builds the whole release before it publishes anything | **not deployed**, nothing runs now |
| FND-655 | The runner sees a job that calls another workflow | **not deployed**, nothing runs now |
| [FND-656](plan/tickets/FND-656.md) | The gate judges an installation in two parts and writes one record | **not deployed**, nothing runs now |
| FND-657 | The gate judges the end of a cutover as the owner, without a login to the cluster | **not deployed**, nothing runs now |
| FND-658 | The browser part of the gate runs each test once, stays signed in to its end, and judges each check by its own tests | **not deployed**, nothing runs now |
| FND-659 | The console regression tests ask for what an installation of today has | **not deployed**, nothing runs now |
| FND-660 | A check that needs more age than the pause before the release is judged in the gate's second part, at that age | **not deployed**, nothing runs now |
| FND-661 | The way of a task from an issue to a validated installation stands in the protocol | **not deployed**, nothing runs now |
| FND-662 | Any free check machine takes the next waiting check | **not deployed**, nothing runs now |
| FND-663 | The long install tests are judged on main after the merge | **not deployed**, nothing runs now |
| FND-664 | A count below its baseline passes, and main lowers the baseline | **not deployed**, nothing runs now |
| [FND-665](plan/tickets/FND-665.md) | A merged task is booked by its merge | **not deployed**, nothing runs now |
| FND-666 | A pull request merges at the minute its round is green, tested on the main it lands on | **not deployed**, nothing runs now |
| FND-667 | The check before a push takes two minutes | **not deployed**, nothing runs now |
| [FND-668](plan/tickets/FND-668.md) | A new task begins as an issue and a program makes its plan row | **not deployed**, nothing runs now |
| FND-669 | The release is cut by itself for each batch of merges | **not deployed**, nothing runs now |
| FND-670 | One standing installation follows main in place, and its user walk closes the task | **not deployed**, nothing runs now |
| FND-671 | Every night one fresh installation from zero runs every test and counts the tests a round left out | **not deployed**, nothing runs now |
| FND-672 | The closure test of sovereign-ops gives the same answer on every run | **not deployed**, nothing runs now |
| FND-673 | The guards of the tree are found from the tree, not listed in one file | **not deployed**, nothing runs now |
| FND-674 | The way the pipeline runs on Kubernetes is decided and written down | **not deployed**, nothing runs now |
| FND-675 | A new Gitea can be installed with Actions switched on | **not deployed**, nothing runs now |
| FND-678 | A check finds all its tools ready and does not install them each time | **not deployed**, nothing runs now |
| FND-696 | A check that waits for a lock of its machine holds no place, and only a check that serves the browser port locks it | **not deployed**, nothing runs now |
| FND-697 | The runner's poller does not stand still when GitHub's budget is spent | **not deployed**, nothing runs now |
| FND-698 | The chart check of a pull request takes an image that the change itself publishes | **not deployed**, nothing runs now |
| FND-699 | The network agent's memory limit is a value of the installation | **not deployed**, nothing runs now |
| FND-700 | The registry reaches an origin registry that stands on a node of its own cluster | **not deployed**, nothing runs now |
| FND-701 | The telemetry collector binds no port of the node with Helm 4 either | **not deployed**, nothing runs now |
| FND-702 | Our web servers start two workers, not one per processor | **not deployed**, nothing runs now |
| FND-703 | The kit's own object store can take the login its readers have | **not deployed**, nothing runs now |
| FND-704 | The check round's time limits fit today's tests | **not deployed**, nothing runs now |
| FND-705 | A check round costs half the GitHub calls it costs today | **not deployed**, nothing runs now |
| FND-706 | A check job of a pull request compiles only what its change touched and takes a bounded share of its machine | **not deployed**, nothing runs now |
| FND-707 | A check round ends each test by a limit that fits a busy machine | **not deployed**, nothing runs now |
| FND-708 | Two tests judge by what happened and not by when | **not deployed**, nothing runs now |
| FND-709 | The checks of a pull request read the registry with a login that can only read | **not deployed**, nothing runs now |
| FND-710 | A release that is cut from a named commit passes the same checks | **not deployed**, nothing runs now |
| FND-711 | The gate's second part reads its two aged checks as carefully as the first part | **not deployed**, nothing runs now |
| FND-712 | A change of a package that an image compiles starts the build of that image | **not deployed**, nothing runs now |
| FND-713 | A wipe also proves that no scaling group is left, and a node's start data ends with its join | **not deployed**, nothing runs now |
| FND-714 | The guard round fits the share of the machine that its job gets | **not deployed**, nothing runs now |
| FND-715 | A refused commit that builds no image does not hold the next release | **not deployed**, nothing runs now |
| FND-717 | Each check job on the repository's own machines works in folders of its own | **not deployed**, nothing runs now |
| FND-722 | A night judges the second part of a flight that pauses before its release | **not deployed**, nothing runs now |
| FND-724 | The list of what a wipe left names every kind, or says what it did not read | **not deployed**, nothing runs now |
| FND-725 | The check for images that are older than their code names the right step | **not deployed**, nothing runs now |
| FND-726 | A check round ends red when its list of checks was cut off | **not deployed**, nothing runs now |
| [FND-900](plan/tickets/FND-900.md) | Topology soak fixes (standing package) | **not deployed**, nothing runs now |
| [INF-010](plan/tickets/INF-010.md) | Guard for the machine plane | **not deployed**, nothing runs now |
| [INF-020](plan/tickets/INF-020.md) | Spike: hardware virtualisation on worker nodes | **not deployed**, nothing runs now |
| INF-030 | Spike: kured beside the upgrade controller on k3s | **not deployed**, nothing runs now |
| [INF-040](plan/tickets/INF-040.md) | Chart bp-kured with the node patch configuration | **not deployed**, nothing runs now |
| [INF-050](plan/tickets/INF-050.md) | Install kured | **not deployed**, nothing runs now |
| [INF-051](plan/tickets/INF-051.md) | Check INF-G01: coordinated reboot, as a suite file | **not deployed**, nothing runs now |
| [INF-052](plan/tickets/INF-052.md) | Check INF-G01: upgrade windows and recovery; set to required | **not deployed**, nothing runs now |
| [INF-053](plan/tickets/INF-053.md) | Capability flag node-reboot: a gate run restarts nodes only when it declares the flag | **not deployed**, nothing runs now |
| [INF-054](plan/tickets/INF-054.md) | The node maintenance window is a setting of the sovereign-admin, at night in the Sovereign's own time zone by default | **not deployed**, nothing runs now |
| [INF-055](plan/tickets/INF-055.md) | Leave the kured slot out of the local reduced kit | **not deployed**, nothing runs now |
| [INF-056](plan/tickets/INF-056.md) | Check INF-G01 restarts the node of the registry's front and requires every moved Pod back and no container waiting on an image | **not deployed**, nothing runs now |
| [INF-057](plan/tickets/INF-057.md) | Check INF-G01 requires every moved workload back within 180 seconds of leaving the worker | **not deployed**, nothing runs now |
| [INF-060](plan/tickets/INF-060.md) | Remove the reboot settings from cloud-init | **not deployed**, nothing runs now |
| [INF-070](plan/tickets/INF-070.md) | Decision record for the infrastructure plane | **not deployed**, nothing runs now |
| [INF-110](plan/tickets/INF-110.md) | Kinds Machine and MachineSource; inventory controller with the node source | **not deployed**, nothing runs now |
| [INF-112](plan/tickets/INF-112.md) | Chart templates and image for the inventory controller | **not deployed**, nothing runs now |
| [INF-120](plan/tickets/INF-120.md) | Runner image and node-mode tasks | **not deployed**, nothing runs now |
| [INF-130](plan/tickets/INF-130.md) | Kinds ScanPolicy, HardeningBaseline, MachineRun; operations controller | **not deployed**, nothing runs now |
| [INF-132](plan/tickets/INF-132.md) | Chart templates for the operations controller | **not deployed**, nothing runs now |
| [INF-133](plan/tickets/INF-133.md) | Check INF-G02: node host scans, as a suite file | **not deployed**, nothing runs now |
| [INF-135](plan/tickets/INF-135.md) | Lock stage machine-ops in audit | **not deployed**, nothing runs now |
| [INF-140](plan/tickets/INF-140.md) | Vulnerability matching and daily re-matching | **not deployed**, nothing runs now |
| [INF-145](plan/tickets/INF-145.md) | Flip INF-G11 once the database is reachable after hand-over | **not deployed**, nothing runs now |
| [INF-160](plan/tickets/INF-160.md) | Install bp-machine-operations; flip INF-G02 | **not deployed**, nothing runs now |
| [INF-170](plan/tickets/INF-170.md) | Console: Machines | **not deployed**, nothing runs now |
| [INF-175](plan/tickets/INF-175.md) | Browser specifications for the machine pages; check INF-G12 | **not deployed**, nothing runs now |
| [INF-210](plan/tickets/INF-210.md) | Spike: composite resource in an Organization's release, changed placement, moved Primary | **not deployed**, nothing runs now |
| [INF-220](plan/tickets/INF-220.md) | Unit module day2/virtualmachine for the reference and local packs | **not deployed**, nothing runs now |
| [INF-230](plan/tickets/INF-230.md) | VirtualMachine definition, two Compositions, catalogue format | **not deployed**, nothing runs now |
| [INF-240](plan/tickets/INF-240.md) | Blueprint bp-virtual-machine; flip INF-G03 | **not deployed**, nothing runs now |
| [INF-250](plan/tickets/INF-250.md) | Image catalogue routes | **not deployed**, nothing runs now |
| [INF-260](plan/tickets/INF-260.md) | Console: Virtual machines | **not deployed**, nothing runs now |
| [INF-310](plan/tickets/INF-310.md) | Provider capability InventoryLister | **not deployed**, nothing runs now |
| [INF-320](plan/tickets/INF-320.md) | Sources declared and cloud-account; remaining rules; check INF-G04 | **not deployed**, nothing runs now |
| [INF-330](plan/tickets/INF-330.md) | Account source on by default, coverage rule; flip INF-G04 | **not deployed**, nothing runs now |
| [INF-340](plan/tickets/INF-340.md) | Console: ownership and inventory health | **not deployed**, nothing runs now |
| [INF-350](plan/tickets/INF-350.md) | Spike: change events from the reference cloud | **not deployed**, nothing runs now |
| [INF-410](plan/tickets/INF-410.md) | OpenBao SSH role and sign policy for runners | **not deployed**, nothing runs now |
| [INF-420](plan/tickets/INF-420.md) | Runner SSH mode, trust on declared machines, identity rules; check INF-G05 | **not deployed**, nothing runs now |
| [INF-430](plan/tickets/INF-430.md) | Scans over SSH; flip INF-G05 | **not deployed**, nothing runs now |
| [INF-440](plan/tickets/INF-440.md) | Runner patch task | **not deployed**, nothing runs now |
| [INF-450](plan/tickets/INF-450.md) | MaintenanceWindow, PatchPolicy and the roll-out logic | **not deployed**, nothing runs now |
| [INF-455](plan/tickets/INF-455.md) | Run routes; check INF-G06 | **not deployed**, nothing runs now |
| [INF-460](plan/tickets/INF-460.md) | Enrolment of discovered machines | **not deployed**, nothing runs now |
| [INF-465](plan/tickets/INF-465.md) | Adoption of discovered machines | **not deployed**, nothing runs now |
| [INF-470](plan/tickets/INF-470.md) | VirtualMachineSnapshot and pre-patch snapshots | **not deployed**, nothing runs now |
| [INF-480](plan/tickets/INF-480.md) | Hardening remediation | **not deployed**, nothing runs now |
| [INF-490](plan/tickets/INF-490.md) | Policy intent routes and screens | **not deployed**, nothing runs now |
| [INF-495](plan/tickets/INF-495.md) | Hold operations on a machine under migration | **not deployed**, nothing runs now |
| [INF-510](plan/tickets/INF-510.md) | TestScope, scope rules, generated egress and kill handling | **not deployed**, nothing runs now |
| [INF-512](plan/tickets/INF-512.md) | Runner test task: arguments, target check and Nuclei (profile network-passive) | **not deployed**, nothing runs now |
| [INF-513](plan/tickets/INF-513.md) | Runner test task: the ZAP baseline scan and its SARIF report (profile web-passive) | **not deployed**, nothing runs now |
| [INF-515](plan/tickets/INF-515.md) | Kill route; check INF-G07 | **not deployed**, nothing runs now |
| [INF-520](plan/tickets/INF-520.md) | Agent tool and approval screens | **not deployed**, nothing runs now |
| [INF-530](plan/tickets/INF-530.md) | Rules of engagement and provider terms in the runbook | **not deployed**, nothing runs now |
| INF-601 | A node pool accepts a machine size with a dash in its name | **not deployed**, nothing runs now |
| INF-602 | Every AWS node registers and gets its route before the kit starts | **not deployed**, nothing runs now |
| INF-603 | The whole provider module is staged into the work folder | **not deployed**, nothing runs now |
| INF-604 | The agents on every machine ask for the CPU they use | **not deployed**, nothing runs now |
| INF-605 | AWS worker nodes carry the region label | **not deployed**, nothing runs now |
| INF-606 | The file-watch limits are set before the node's cluster agent starts | **not deployed**, nothing runs now |
| INF-607 | No provider setting is null at the plain listener stage | **not deployed**, nothing runs now |
| INF-608 | Unready Pods never hold up the drain of a node (11379) | **not deployed**, nothing runs now |
| INF-609 | The storage helper reaches the cluster's API (11385) | **not deployed**, nothing runs now |
| INF-611 | The kit's value sets name the regions like the modules | **not deployed**, nothing runs now |
| INF-612 | The node content gets a new version | **not deployed**, nothing runs now |
| INF-613 | The node content gets its next version | **not deployed**, nothing runs now |
| INF-614 | A node never upgrades its own packages | **not deployed**, nothing runs now |
| INF-615 | Patch the operating system of standing nodes one drained node at a time | **not deployed**, nothing runs now |
| INF-616 | The nightly scan of the nodes ends with a result on every node, and a release holds every image it needs | **not deployed**, nothing runs now |
| INF-617 | The second region takes the address of the origin registry from the parent | **not deployed**, nothing runs now |
| INF-618 | Each region's registry keeps its own database and answers its own region | **not deployed**, nothing runs now |
| INF-621 | The first-boot log of each region reaches the parent as that region's own | **not deployed**, nothing runs now |
| INF-622 | A cancelled machine scan leaves no work folder on the machine | **not deployed**, nothing runs now |
| INF-623 | The release's image check reads each layer, and a repeated copy repairs a blob the registry only remembers | **not deployed**, nothing runs now |
| INF-624 | The first-boot log of every node is kept before a wipe | **not deployed**, nothing runs now |
| INF-625 | The first-boot log is sent with a checked certificate and a short-lived right | **not deployed**, nothing runs now |
| INF-626 | A new node gets its first scan when it joins, not in the next night | **not deployed**, nothing runs now |
| INF-627 | The outside address of every region is recorded, and the network checks read it there | **not deployed**, nothing runs now |
| INF-628 | A first boot says when its report did not reach the parent | **not deployed**, nothing runs now |
| INF-629 | The parent's public address is checked from outside before an installation | **not deployed**, nothing runs now |
| INF-633 | The platform's own images are built for linux/arm64 as well as linux/amd64 | **not deployed**, nothing runs now |
| INF-634 | A machine that the Sovereign did not create joins it as a worker | **not deployed**, nothing runs now |
| INF-637 | The checks after a build judge both architectures of an image | **not deployed**, nothing runs now |
| INF-638 | The Sovereign's registry runs on arm64 | **not deployed**, nothing runs now |
| INF-639 | A bare-metal machine starts from an image of our own where a cloud offers none | **not deployed**, nothing runs now |
| INF-642 | The OpenTofu provider packages exist for arm64 | **not deployed**, nothing runs now |
| INF-645 | The kit's own object store has one key and one bucket for each purpose | **not deployed**, nothing runs now |
| INF-646 | Every reader of the kit's own object store uses the key of its purpose | **not deployed**, nothing runs now |
| INF-649 | The copy of a release holds the signature and the bill of materials of each architecture | **not deployed**, nothing runs now |
| INF-650 | A stated rule says when a finding in an image stops its build | **not deployed**, nothing runs now |
| INF-651 | The page for a given server says one sentence for a server that cannot be reached | **not deployed**, nothing runs now |
| [INF-710](plan/tickets/INF-710.md) | Spike: the host security service on the operator-hosted stack | **not deployed**, nothing runs now |
| [INF-910](plan/tickets/INF-910.md) | Windows Server 2022 and later over SSH: facts, pending-update report, patch | **not deployed**, nothing runs now |
| [INF-920](plan/tickets/INF-920.md) | Windows before 2022 over HTTPS remote management with a rotated password | **not deployed**, nothing runs now |
| [INF-930](plan/tickets/INF-930.md) | Source type hypervisor | **not deployed**, nothing runs now |
| [MIG-010](plan/tickets/MIG-010.md) | Decision record: migration is a platform product; correct the documents | **not deployed**, nothing runs now |
| [MIG-030](plan/tickets/MIG-030.md) | Spike: a written volume boots on the reference cloud, through a unit Workspace | **not deployed**, nothing runs now |
| MIG-050 | Spike: hermetic conversion and boot on a standard CI runner | **not deployed**, nothing runs now |
| [MIG-060](plan/tickets/MIG-060.md) | Guard: no vendor disk library in the repository or in public images | **not deployed**, nothing runs now |
| [MIG-101](plan/tickets/MIG-101.md) | Module skeleton and API types | **not deployed**, nothing runs now |
| [MIG-102](plan/tickets/MIG-102.md) | Definitions, chart skeleton, Blueprint file | **not deployed**, nothing runs now |
| [MIG-111](plan/tickets/MIG-111.md) | `vmcopy`: copy loop, result format, `file` reader, `fetch` | **not deployed**, nothing runs now |
| [MIG-112](plan/tickets/MIG-112.md) | Worker image and conversion | **not deployed**, nothing runs now |
| [MIG-113](plan/tickets/MIG-113.md) | vSphere control and change tracking | **not deployed**, nothing runs now |
| [MIG-120](plan/tickets/MIG-120.md) | Package `landing`: the landing Workspace in Go | **not deployed**, nothing runs now |
| [MIG-121](plan/tickets/MIG-121.md) | Controller manager, `SourceProvider` reconciler, chart templates | **not deployed**, nothing runs now |
| [MIG-122](plan/tickets/MIG-122.md) | Plan validation | **not deployed**, nothing runs now |
| [MIG-123](plan/tickets/MIG-123.md) | `Migration` reconciler: prepare, initial copy, synchronisation | **not deployed**, nothing runs now |
| [MIG-124](plan/tickets/MIG-124.md) | Landing contract on the `local` pack | **not deployed**, nothing runs now |
| [MIG-125](plan/tickets/MIG-125.md) | Cutover and landing | **not deployed**, nothing runs now |
| [MIG-126](plan/tickets/MIG-126.md) | Rollback, acceptance, cancel, rehearsal | **not deployed**, nothing runs now |
| [MIG-127](plan/tickets/MIG-127.md) | Hermetic journeys on the local pack; function test | **not deployed**, nothing runs now |
| [MIG-128](plan/tickets/MIG-128.md) | `NetworkMap` and `StorageMap` reconcilers | **not deployed**, nothing runs now |
| [MIG-129](plan/tickets/MIG-129.md) | Hooks, events, and the helper sub-commands of cutover | **not deployed**, nothing runs now |
| [MIG-151](plan/tickets/MIG-151.md) | Intent routes, credentials route, route-table entries | **not deployed**, nothing runs now |
| [MIG-152](plan/tickets/MIG-152.md) | Console: Sources and Plans pages | **not deployed**, nothing runs now |
| [MIG-153](plan/tickets/MIG-153.md) | Console: Migrations page | **not deployed**, nothing runs now |
| [MIG-156](plan/tickets/MIG-156.md) | Intent round-trip check | **not deployed**, nothing runs now |
| [MIG-170](plan/tickets/MIG-170.md) | `MigrationWave` | **not deployed**, nothing runs now |
| [MIG-180](plan/tickets/MIG-180.md) | Runbook and status | **not deployed**, nothing runs now |
| MIG-601 | The migration page says when migration is not installed | **not deployed**, nothing runs now |
| [NET-010](plan/tickets/NET-010.md) | Close peer and stale ports on the reference provider | **not deployed**, nothing runs now |
| [NET-011](plan/tickets/NET-011.md) | API port limited to declared sources | **not deployed**, nothing runs now |
| [NET-012](plan/tickets/NET-012.md) | Second provider firewall to the same rule | **not deployed**, nothing runs now |
| [NET-013](plan/tickets/NET-013.md) | The gate dials the API port from an address in no list | **not deployed**, nothing runs now |
| [NET-020](plan/tickets/NET-020.md) | Disable the k3s kube-proxy | **not deployed**, nothing runs now |
| [NET-030](plan/tickets/NET-030.md) | Retired names lose their policy privileges | **not deployed**, nothing runs now |
| [NET-031](plan/tickets/NET-031.md) | Stop reflecting the object-storage Secret to retired namespaces | **not deployed**, nothing runs now |
| [NET-032](plan/tickets/NET-032.md) | Reserve platform namespace names as Organization slugs | **not deployed**, nothing runs now |
| [NET-033](plan/tickets/NET-033.md) | The definition-of-done verifier stops requiring retired releases | **not deployed**, nothing runs now |
| [NET-040](plan/tickets/NET-040.md) | Remove the unwired firewall and the unused SPIRE chart | **not deployed**, nothing runs now |
| [NET-041](plan/tickets/NET-041.md) | Remove the firewall claims from the storefront and the console | **not deployed**, nothing runs now |
| [NET-042](plan/tickets/NET-042.md) | Retire the two legacy per-Sovereign overlays | **not deployed**, nothing runs now |
| [NET-050](plan/tickets/NET-050.md) | Zone decision record | **not deployed**, nothing runs now |
| [NET-052](plan/tickets/NET-052.md) | Decision record 0026: NodePort ban and the gateway serving model | **not deployed**, nothing runs now |
| [NET-055](plan/tickets/NET-055.md) | Canonical documents state the zone, firewall and default-deny design of record 0019 | **not deployed**, nothing runs now |
| [NET-060](plan/tickets/NET-060.md) | Read-only census of the network posture | **not deployed**, nothing runs now |
| [NET-070](plan/tickets/NET-070.md) | Wizard shows what the provisioner builds | **not deployed**, nothing runs now |
| [NET-071](plan/tickets/NET-071.md) | Remove the zone virtual-cluster dialog, tab and stub kind | **not deployed**, nothing runs now |
| [NET-072](plan/tickets/NET-072.md) | Placement selectors offer the host only | **not deployed**, nothing runs now |
| [NET-080](plan/tickets/NET-080.md) | Pin the Organization virtual cluster chart | **not deployed**, nothing runs now |
| [NET-081](plan/tickets/NET-081.md) | One producer of the Organization kubeconfig | **not deployed**, nothing runs now |
| [NET-090](plan/tickets/NET-090.md) | Network guards in CI | **not deployed**, nothing runs now |
| [NET-095](plan/tickets/NET-095.md) | Policy chart: only the deny of the instance metadata address by default | **not deployed**, nothing runs now |
| [NET-096](plan/tickets/NET-096.md) | Turn the metadata deny on in the kit | **not deployed**, nothing runs now |
| [NET-097](plan/tickets/NET-097.md) | Gate check NET-G10: a Pod cannot reach the instance metadata address | **not deployed**, nothing runs now |
| [NET-098](plan/tickets/NET-098.md) | The Hetzner storage node plugin is allowed to read instance metadata | **not deployed**, nothing runs now |
| [NET-100](plan/tickets/NET-100.md) | Network registry output and validator | **not deployed**, nothing runs now |
| [NET-102](plan/tickets/NET-102.md) | Registry in the Sovereign status, checked against the live cluster | **not deployed**, nothing runs now |
| [NET-103](plan/tickets/NET-103.md) | Gate check NET-G18: full-size transfers between two workers over the node network, in each region and across regions | **not deployed**, nothing runs now |
| [NET-110](plan/tickets/NET-110.md) | Cilium base values to target | **not deployed**, nothing runs now |
| [NET-120](plan/tickets/NET-120.md) | Hermetic two-cluster mesh test | **not deployed**, nothing runs now |
| [NET-121](plan/tickets/NET-121.md) | A cloud-free test moves full-size packets between two workers through the kit's Cilium with node encryption, and fails at MTU 1420 | **not deployed**, nothing runs now |
| [NET-125](plan/tickets/NET-125.md) | Mesh status read, and a mode switch, in the API | **not deployed**, nothing runs now |
| [NET-127](plan/tickets/NET-127.md) | Mesh and encryption evidence without exec | **not deployed**, nothing runs now |
| [NET-131](plan/tickets/NET-131.md) | Mesh layer from Git with the shared authority | **not deployed**, nothing runs now |
| [NET-132](plan/tickets/NET-132.md) | Mesh authentication mode cluster | **not deployed**, nothing runs now |
| [NET-133](plan/tickets/NET-133.md) | A local-affinity decision on every global Service | **not deployed**, nothing runs now |
| [NET-134](plan/tickets/NET-134.md) | Mesh role on the PKI engine and the issuer sovereign-mesh-ca | **not deployed**, nothing runs now |
| [NET-135](plan/tickets/NET-135.md) | The plane-isolation policies admit the cross-region file sync and the snapshot job, and no longer depend on which namespaces exist at render time | **not deployed**, nothing runs now |
| [NET-140](plan/tickets/NET-140.md) | Delete mesh establishment from the API | **not deployed**, nothing runs now |
| [NET-150](plan/tickets/NET-150.md) | Default-deny scaffolding and dial checks | **not deployed**, nothing runs now |
| [NET-153](plan/tickets/NET-153.md) | Allow-list of the hand-over proof's deny-egress object | **not deployed**, nothing runs now |
| [NET-161](plan/tickets/NET-161.md) | Audit run and flow report | **not deployed**, nothing runs now |
| [NET-162](plan/tickets/NET-162.md) | Allow rules and enforcement, ring 1 (observability and scanners) | **not deployed**, nothing runs now |
| [NET-163](plan/tickets/NET-163.md) | Allow rules and enforcement, ring 2 (platform services) | **not deployed**, nothing runs now |
| [NET-164](plan/tickets/NET-164.md) | Allow rules and enforcement, ring 3 (identity, data, edge helpers) | **not deployed**, nothing runs now |
| [NET-165](plan/tickets/NET-165.md) | Allow rules and enforcement, ring 4 (kernel) | **not deployed**, nothing runs now |
| [NET-170](plan/tickets/NET-170.md) | Organization fence: two host-side deny objects for the Organization's own pods | **not deployed**, nothing runs now |
| [NET-171](plan/tickets/NET-171.md) | Organization fence: two labelled exceptions for the open-banking product (conditional, dropped until epic PRD-500 is scheduled) | **not deployed**, nothing runs now |
| [NET-172](plan/tickets/NET-172.md) | Gate check NET-G07: Organization isolation, journey ISO in both regions | **not deployed**, nothing runs now |
| [NET-181](plan/tickets/NET-181.md) | Edge node pool, added beside the current entry | **not deployed**, nothing runs now |
| [NET-182](plan/tickets/NET-182.md) | Gateway listeners bind on edge nodes only | **not deployed**, nothing runs now |
| [NET-183](plan/tickets/NET-183.md) | Close the old entry | **not deployed**, nothing runs now |
| [NET-184](plan/tickets/NET-184.md) | A load balancer per region | **not deployed**, nothing runs now |
| [NET-185](plan/tickets/NET-185.md) | The Sovereign's name servers answer on public port 53, over UDP and TCP, in every region | **not deployed**, nothing runs now |
| [NET-186](plan/tickets/NET-186.md) | DNS front end on the edge pool | **not deployed**, nothing runs now |
| [NET-187](plan/tickets/NET-187.md) | The Sovereign's DNS addresses answer on port 53 (NET-G19) | **not deployed**, nothing runs now |
| [NET-190](plan/tickets/NET-190.md) | Route admission by owner | **not deployed**, nothing runs now |
| [NET-191](plan/tickets/NET-191.md) | Organization listeners admit only their Organization | **not deployed**, nothing runs now |
| [NET-192](plan/tickets/NET-192.md) | Gate check NET-G11: route admission by owner | **not deployed**, nothing runs now |
| [NET-195](plan/tickets/NET-195.md) | Organization listener: client-certificate validation or TLS passthrough, by the outcome of PRD-050 (conditional, dropped until PRD-050 closes) | **not deployed**, nothing runs now |
| [NET-196](plan/tickets/NET-196.md) | Organization passthrough listeners: the platform API writes them for internal Organizations and its orphan reaper removes them | **not deployed**, nothing runs now |
| [NET-200](plan/tickets/NET-200.md) | Entry failover by DNS | **not deployed**, nothing runs now |
| [NET-210](plan/tickets/NET-210.md) | Availability zone per region and a separation output | **not deployed**, nothing runs now |
| [NET-212](plan/tickets/NET-212.md) | Show the separation; refuse the claim when it is none | **not deployed**, nothing runs now |
| [NET-213](plan/tickets/NET-213.md) | The console states the region separation | **not deployed**, nothing runs now |
| [NET-221](plan/tickets/NET-221.md) | Delete the four retired charts and their seed entries | **not deployed**, nothing runs now |
| [NET-222](plan/tickets/NET-222.md) | Blueprint data without tiers | **not deployed**, nothing runs now |
| [NET-223](plan/tickets/NET-223.md) | Application controller without the tier pivot | **not deployed**, nothing runs now |
| [NET-224](plan/tickets/NET-224.md) | API without the tier gate | **not deployed**, nothing runs now |
| [NET-226](plan/tickets/NET-226.md) | Organization controller stops writing buildingBlock | **not deployed**, nothing runs now |
| [NET-227](plan/tickets/NET-227.md) | Narrow the kinds | **not deployed**, nothing runs now |
| [NET-228](plan/tickets/NET-228.md) | Cutover branches, generator branch and stale comments | **not deployed**, nothing runs now |
| [NET-251](plan/tickets/NET-251.md) | Decision record: firewall mechanism and the package list of epic NET-250 | **not deployed**, nothing runs now |
| [NET-252](plan/tickets/NET-252.md) | Lab test: HTTPS through the front listener, and cilium-envoy memory with the filter under load | **not deployed**, nothing runs now |
| [NET-253](plan/tickets/NET-253.md) | Lab test: the reference cloud's native firewall in front of a load balancer | **not deployed**, nothing runs now |
| [NET-254](plan/tickets/NET-254.md) | The Coraza filter file on every edge node, read by cilium-envoy from a read-only host path | **not deployed**, nothing runs now |
| [NET-255](plan/tickets/NET-255.md) | Journey WAF, its corpus and gate check NET-G15 as expected-fail | **not deployed**, nothing runs now |
| [NET-256](plan/tickets/NET-256.md) | The native firewall's unit module for the reference pack, proven as a plain unit Workspace | **not deployed**, nothing runs now |
| [NET-257](plan/tickets/NET-257.md) | The WebApplicationFirewall definition with waf-coraza and waf-native, and the Gateway's port move | **not deployed**, nothing runs now |
| [NET-258](plan/tickets/NET-258.md) | An hourly proof of WAF-1 and WAF-2 for each firewall writes its status | **not deployed**, nothing runs now |
| [NET-259](plan/tickets/NET-259.md) | The console shows each Gateway's firewall state and commits the sovereign-admin's choice | **not deployed**, nothing runs now |
| [NET-270](plan/tickets/NET-270.md) | Spike: firewall attachment | **not deployed**, nothing runs now |
| [NET-280](plan/tickets/NET-280.md) | Spike: overlay profile | **not deployed**, nothing runs now |
| NET-290 | Spike: platform-owned Cilium on the National Cloud's managed Kubernetes | **not deployed**, nothing runs now |
| NET-300 | Spike: region separation on the reference cloud | **not deployed**, nothing runs now |
| [NET-310](plan/tickets/NET-310.md) | Cilium 1.20 | **not deployed**, nothing runs now |
| [NET-321](plan/tickets/NET-321.md) | Decision record: managed cluster class on the reference cloud | **not deployed**, nothing runs now |
| [NET-322](plan/tickets/NET-322.md) | Class file, schema and conformance probe as a suite profile | **not deployed**, nothing runs now |
| [NET-323](plan/tickets/NET-323.md) | Managed cluster on the reference cloud: the cluster and its node pools from the provider pack | **not deployed**, nothing runs now |
| [NET-324](plan/tickets/NET-324.md) | First boot on a managed cluster: the platform installs and owns Cilium | **not deployed**, nothing runs now |
| [NET-325](plan/tickets/NET-325.md) | Public entry on a managed cluster: a load balancer on host ports, no NodePort | **not deployed**, nothing runs now |
| [NET-327](plan/tickets/NET-327.md) | Bootstrap kit profile for a managed cluster | **not deployed**, nothing runs now |
| [NET-328](plan/tickets/NET-328.md) | Console: the cluster class is a choice, and features follow its capabilities | **not deployed**, nothing runs now |
| [NET-329](plan/tickets/NET-329.md) | The managed class passes the acceptance suite on the reference cloud | **not deployed**, nothing runs now |
| [NET-330](plan/tickets/NET-330.md) | Spike: a bridged secondary network for virtual machines (conditional, dropped until INF-810 is scheduled) | **not deployed**, nothing runs now |
| [NET-331](plan/tickets/NET-331.md) | Port 80 answers the console host | **not deployed**, nothing runs now |
| [NET-332](plan/tickets/NET-332.md) | The public UDP port of a product: who admits it and where its pod runs | **not deployed**, nothing runs now |
| NET-601 | Network policies admit the gateway by its entity | **not deployed**, nothing runs now |
| NET-602 | Every rendered release carries the listener stage | **not deployed**, nothing runs now |
| NET-603 | The gateway speaks HTTP/2 | **not deployed**, nothing runs now |
| NET-604 | The gateway Service in host-network mode holds no node port | **not deployed**, nothing runs now |
| NET-605 | The DNS front takes its place on a full node | **not deployed**, nothing runs now |
| NET-606 | The mesh test waits for the restart of the key-value store | **not deployed**, nothing runs now |
| NET-607 | The zone Job's Pod is no longer an address of the name server's Service | **not deployed**, nothing runs now |
| NET-608 | The first boot installs the network agent version of the kit | **not deployed**, nothing runs now |
| NET-609 | The link of two regions (11387) | **not deployed**, nothing runs now |
| NET-610 | The network rules of an Organization name the DNS servers (11374) | **not deployed**, nothing runs now |
| NET-611 | Two regions expect two name servers (11386) | **not deployed**, nothing runs now |
| NET-612 | The link attempt delivers the network registry | **not deployed**, nothing runs now |
| NET-613 | The tunnel agent sets its routes again | **not deployed**, nothing runs now |
| NET-614 | A failed install of the DNS chart on a second region recovers | **not deployed**, nothing runs now |
| NET-615 | The name-server chart installs in a two-region Sovereign with its own zone | **not deployed**, nothing runs now |
| NET-616 | The console stores the model gateway's provider key and reads its state | **not deployed**, nothing runs now |
| NET-617 | The DHCP search domain of the cloud's network does not reach the Pods | **not deployed**, nothing runs now |
| NET-618 | The name servers' admin page runs in one region, beside its database | **not deployed**, nothing runs now |
| NET-619 | The second region's name server receives the zones: a transfer key that stands is not written again | **not deployed**, nothing runs now |
| NET-620 | A generated value shared by two regions ends equal in both, also when one was unreachable at first | **not deployed**, nothing runs now |
| NET-621 | A database's instances reach each other's status port, so a slow API server no longer ends the primary | **not deployed**, nothing runs now |
| NET-622 | An application that runs is shown as Ready | **not deployed**, nothing runs now |
| NET-623 | Port 80 of the shared gateway sends every host to HTTPS before any other rule | **not deployed**, nothing runs now |
| NET-624 | No gateway Service keeps a node port, and the guard sees the case | **not deployed**, nothing runs now |
| NET-625 | An installation on two providers states how far its regions lie apart | **not deployed**, nothing runs now |
| NET-627 | The allow rule of the secret store names the agent platform | **not deployed**, nothing runs now |
| NET-628 | The hosts of Organizations and the console have a web application firewall in front of them | **not deployed**, nothing runs now |
| NET-629 | Switching the web application firewall on interrupts nobody | **not deployed**, nothing runs now |
| NET-630 | The gateway's firewall is seen to run on every node | **not deployed**, nothing runs now |
| NET-631 | Every exception of the gateway's firewall belongs to one host | **not deployed**, nothing runs now |
| NET-632 | A new Organization's certificate is issued also when the certificate authority answers the last step of its order late | **not deployed**, nothing runs now |
| NET-633 | The web application firewall carries every host and every upload of the shared gateway, before any installation switches it on | **not deployed**, nothing runs now |
| NET-635 | One Kustomization owns the installation's Gateway: its listeners no longer flip | **not deployed**, nothing runs now |
| NET-636 | The firewall lets every sign-in client be kept without a hand and judges addresses by host | **not deployed**, nothing runs now |
| [PRD-010](plan/tickets/PRD-010.md) | Remove the unbacked open-banking claims from the Keycloak README | **not deployed**, nothing runs now |
| [PRD-020](plan/tickets/PRD-020.md) | Decision record: later products | **not deployed**, nothing runs now |
| [PRD-030](plan/tickets/PRD-030.md) | Product guard at today's values (rules G-P1 to G-P3) | **not deployed**, nothing runs now |
| PRD-040 | Spike: authorisation server fitness, consent carrier and conformance run | **not deployed**, nothing runs now |
| [PRD-050](plan/tickets/PRD-050.md) | Spike: client certificates on the Organization listener | **not deployed**, nothing runs now |
| PRD-060 | Spike: vector search with row-level trimming on the platform's PostgreSQL | **not deployed**, nothing runs now |
| [PRD-061](plan/tickets/PRD-061.md) | Spike: vector search with the readable principals on the chunk row | **not deployed**, nothing runs now |
| PRD-070 | Spike: chat front end forwards the user's token | **not deployed**, nothing runs now |
| PRD-080 | Spike: CPU images for embeddings, rerank, document conversion and transcription | **not deployed**, nothing runs now |
| [PRD-101](plan/tickets/PRD-101.md) | Vendor the six public documents and write the profile | **not deployed**, nothing runs now |
| [PRD-102](plan/tickets/PRD-102.md) | Generated types and server interfaces (oapi-codegen, strict server) | **not deployed**, nothing runs now |
| [PRD-103](plan/tickets/PRD-103.md) | Ledger port and conformance kit | **not deployed**, nothing runs now |
| [PRD-104](plan/tickets/PRD-104.md) | Consent package | **not deployed**, nothing runs now |
| [PRD-105](plan/tickets/PRD-105.md) | Token package | **not deployed**, nothing runs now |
| [PRD-106](plan/tickets/PRD-106.md) | CI workflow for the fingate module | **not deployed**, nothing runs now |
| [PRD-201](plan/tickets/PRD-201.md) | bp-bge chart to the serving rules | **not deployed**, nothing runs now |
| [PRD-202](plan/tickets/PRD-202.md) | cortex store: migrations, roles, trimmed query | **not deployed**, nothing runs now |
| [PRD-203](plan/tickets/PRD-203.md) | cortex query process: token check, gateway client, search, definitions loader | **not deployed**, nothing runs now |
| [PRD-204](plan/tickets/PRD-204.md) | cortex ingestion of uploads: job table, upload and document routes, index process, text parser, chunker, events stream | **not deployed**, nothing runs now |
| [PRD-205](plan/tickets/PRD-205.md) | Assistants: models list, answers with citations, residency refusal | **not deployed**, nothing runs now |
| [PRD-206](plan/tickets/PRD-206.md) | cortex screens | **not deployed**, nothing runs now |
| [PRD-207](plan/tickets/PRD-207.md) | Gate checks for slice A1 | **not deployed**, nothing runs now |
| [PRD-208](plan/tickets/PRD-208.md) | Embeddings and rerank in the model plane: slot 42, kit key, aliases | **not deployed**, nothing runs now |
| [PRD-209](plan/tickets/PRD-209.md) | Publish bp-cortex | **not deployed**, nothing runs now |
| [PRD-210](plan/tickets/PRD-210.md) | The release train installs the AI hub and declares product-ai-hub | **not deployed**, nothing runs now |
| [PRD-211](plan/tickets/PRD-211.md) | Document conversion parser | **not deployed**, nothing runs now |
| [PRD-212](plan/tickets/PRD-212.md) | Allow file for namespace model-serving | **not deployed**, nothing runs now |
| [PRD-301](plan/tickets/PRD-301.md) | MCP tools for agents | **not deployed**, nothing runs now |
| [PRD-302](plan/tickets/PRD-302.md) | Sandboxed fetch Job and the Git connector | **not deployed**, nothing runs now |
| [PRD-303](plan/tickets/PRD-303.md) | Chat front end with the user's identity | **not deployed**, nothing runs now |
| [PRD-304](plan/tickets/PRD-304.md) | bp-speech chart on CPU | **not deployed**, nothing runs now |
| [PRD-305](plan/tickets/PRD-305.md) | Web connector and scheduled sync | **not deployed**, nothing runs now |
| [PRD-306](plan/tickets/PRD-306.md) | Transcription in the model plane: slot 85, kit key, alias | **not deployed**, nothing runs now |
| [PRD-307](plan/tickets/PRD-307.md) | The release train switches transcription on and declares model-transcription | **not deployed**, nothing runs now |
| [PRD-308](plan/tickets/PRD-308.md) | Route that stores a user-supplied credential for an Application | **not deployed**, nothing runs now |
| [PRD-501](plan/tickets/PRD-501.md) | Resource server base: store, definitions loader, router with the token check, account-access consent resources, not-offered answers | **not deployed**, nothing runs now |
| [PRD-502](plan/tickets/PRD-502.md) | Sandbox ledger | **not deployed**, nothing runs now |
| [PRD-503](plan/tickets/PRD-503.md) | Keycloak consent extension | **not deployed**, nothing runs now |
| [PRD-504](plan/tickets/PRD-504.md) | Registrar | **not deployed**, nothing runs now |
| [PRD-505](plan/tickets/PRD-505.md) | Authorisation conformance workflow | **not deployed**, nothing runs now |
| [PRD-506](plan/tickets/PRD-506.md) | Gate checks for slice B1 | **not deployed**, nothing runs now |
| [PRD-507](plan/tickets/PRD-507.md) | Publish bp-fingate and bp-fingate-sandbox | **not deployed**, nothing runs now |
| [PRD-508](plan/tickets/PRD-508.md) | Account-information read operations and the ledger client | **not deployed**, nothing runs now |
| [PRD-509](plan/tickets/PRD-509.md) | Internal authorisation API | **not deployed**, nothing runs now |
| [PRD-510](plan/tickets/PRD-510.md) | The release train installs open banking and declares product-open-banking | **not deployed**, nothing runs now |
| [PRD-511](plan/tickets/PRD-511.md) | Keycloak chart option and its kit key | **not deployed**, nothing runs now |
| [PRD-512](plan/tickets/PRD-512.md) | OpenBao: partner client-certificate role and its policy line | **not deployed**, nothing runs now |
| [PRD-513](plan/tickets/PRD-513.md) | Resource server: PostgreSQL consent store with migration 0001, the definitions informer and the fingate-api program | **not deployed**, nothing runs now |
| [PRD-601](plan/tickets/PRD-601.md) | Domestic payments with detached signatures and idempotency | **not deployed**, nothing runs now |
| [PRD-602](plan/tickets/PRD-602.md) | Domestic scheduled payments and standing orders | **not deployed**, nothing runs now |
| [PRD-603](plan/tickets/PRD-603.md) | Funds confirmation and variable recurring payments | **not deployed**, nothing runs now |
| [PRD-604](plan/tickets/PRD-604.md) | Release payments, funds confirmation and recurring payments | **not deployed**, nothing runs now |
| [PRD-605](plan/tickets/PRD-605.md) | Outbox relay and the events operations | **not deployed**, nothing runs now |
| [PRD-606](plan/tickets/PRD-606.md) | Release events | **not deployed**, nothing runs now |
| [PRD-607](plan/tickets/PRD-607.md) | OpenBao: transit signing lines for an Application | **not deployed**, nothing runs now |
| PRD-608 | The two model capabilities and speech can be installed when a Sovereign is created | **not deployed**, nothing runs now |
| PRD-609 | The embeddings slot has the time that its first start needs | **not deployed**, nothing runs now |
| PRD-610 | The models of an independent Sovereign come from its own registry | **not deployed**, nothing runs now |
| PRD-612 | The chat model can be switched on when a Sovereign is created | **not deployed**, nothing runs now |
| PRD-613 | A decision record settles notebooks and the tracking of experiments | **not deployed**, nothing runs now |
| [PRD-701](plan/tickets/PRD-701.md) | Portal: catalogue from the documents, application form, status, sandbox console | **not deployed**, nothing runs now |
| [PRD-702](plan/tickets/PRD-702.md) | Bank-admin screens: approvals, pins, delivery replay | **not deployed**, nothing runs now |
| [PRD-703](plan/tickets/PRD-703.md) | Release the portal | **not deployed**, nothing runs now |
| [PRD-800](plan/tickets/PRD-800.md) | Adapter template for a second bank | **not deployed**, nothing runs now |
| [PRD-801](plan/tickets/PRD-801.md) | bp-ping: chart, card and function test | **not deployed**, nothing runs now |
| [PRD-803](plan/tickets/PRD-803.md) | bp-cinova: chart, card and function test | **not deployed**, nothing runs now |
| [PRD-804](plan/tickets/PRD-804.md) | bp-iogrid: chart, card and function test | **not deployed**, nothing runs now |
| [PRD-806](plan/tickets/PRD-806.md) | bp-arsvp: chart, card and function test | **not deployed**, nothing runs now |
| PRD-809 | The chart of the AI hub passes the chart check | **not deployed**, nothing runs now |
| PRD-810 | The payment product pays out only with everything it needs in place | **not deployed**, nothing runs now |
| [SEC-005](plan/tickets/SEC-005.md) | Publish contract C8: seal provider and k3s bootstrap | **not deployed**, nothing runs now |
| [SEC-006](plan/tickets/SEC-006.md) | Decision record 0018: secrets and trust | **not deployed**, nothing runs now |
| [SEC-010](plan/tickets/SEC-010.md) | Close the public route to OpenBao system paths | **not deployed**, nothing runs now |
| [SEC-020](plan/tickets/SEC-020.md) | Random k3s server token and separate agent token | **not deployed**, nothing runs now |
| [SEC-030](plan/tickets/SEC-030.md) | etcd encryption on at first boot | **not deployed**, nothing runs now |
| [SEC-040](plan/tickets/SEC-040.md) | Bootstrap secret hygiene on the node and reflector scope | **not deployed**, nothing runs now |
| [SEC-060](plan/tickets/SEC-060.md) | Keycloak secrets no longer computable | **not deployed**, nothing runs now |
| [SEC-061](plan/tickets/SEC-061.md) | A sign-in succeeds while the node that runs a region's Keycloak is drained | **not deployed**, nothing runs now |
| [SEC-071](plan/tickets/SEC-071.md) | Ratchet on passwords the provisioning service writes to Git | **not deployed**, nothing runs now |
| [SEC-073](plan/tickets/SEC-073.md) | Remove the committed database passwords and rotate them | **not deployed**, nothing runs now |
| [SEC-080](plan/tickets/SEC-080.md) | External Secrets quick scope | **not deployed**, nothing runs now |
| [SEC-090](plan/tickets/SEC-090.md) | Guards | **not deployed**, nothing runs now |
| [SEC-095](plan/tickets/SEC-095.md) | Exception register, source guard and Secret census | **not deployed**, nothing runs now |
| [SEC-096](plan/tickets/SEC-096.md) | Census limit set from the first measured census; SEC-G11 required | **not deployed**, nothing runs now |
| [SEC-100](plan/tickets/SEC-100.md) | Delete the abandoned OpenBao multi-region mechanisms | **not deployed**, nothing runs now |
| [SEC-103](plan/tickets/SEC-103.md) | Remove the SealedSecret templates from the guacamole and netbird charts | **not deployed**, nothing runs now |
| [SEC-104](plan/tickets/SEC-104.md) | Unwire bootstrap-kit slot 05 | **not deployed**, nothing runs now |
| [SEC-105](plan/tickets/SEC-105.md) | Delete Sealed Secrets | **not deployed**, nothing runs now |
| [SEC-110](plan/tickets/SEC-110.md) | Truth in the security documents | **not deployed**, nothing runs now |
| [SEC-115](plan/tickets/SEC-115.md) | SECURITY.md section 5 rewritten to the built state | **not deployed**, nothing runs now |
| [SEC-120](plan/tickets/SEC-120.md) | etcd dump check and node hygiene check, as check files | **not deployed**, nothing runs now |
| [SEC-125](plan/tickets/SEC-125.md) | k3s bootstrap flags proven on a CI runner | **not deployed**, nothing runs now |
| [SEC-126](plan/tickets/SEC-126.md) | The runbook states how and when to rotate the etcd encryption key of a running Sovereign | **not deployed**, nothing runs now |
| [SEC-127](plan/tickets/SEC-127.md) | The k3s bootstrap-flags test pins its checkout action by commit hash and its k3s image by digest | **not deployed**, nothing runs now |
| SEC-130 | Spike: OpenBao 2.7, static seal, self-initialisation, declared audit device | **not deployed**, nothing runs now |
| SEC-135 | Spike: key-service seal on the reference cloud | **not deployed**, nothing runs now |
| SEC-140 | Spike: injection into an Organization's virtual cluster | **not deployed**, nothing runs now |
| [SEC-150](plan/tickets/SEC-150.md) | Seal hook of contract C8 in the three provider packs, with its call and the provisioner staging | **not deployed**, nothing runs now |
| [SEC-152](plan/tickets/SEC-152.md) | Shared template writes the seal key files and the seal profile; seal volume on the reference pack | **not deployed**, nothing runs now |
| [SEC-153](plan/tickets/SEC-153.md) | Flux renders bootstrap Secrets from one seed: robot token, pool-domain login, DNS key, hand-over key | **not deployed**, nothing runs now |
| [SEC-154](plan/tickets/SEC-154.md) | Flux renders bootstrap Secrets from one seed: pull login, object storage | **not deployed**, nothing runs now |
| [SEC-161](plan/tickets/SEC-161.md) | Reconciler: secrets mounts and accessor substitution | **not deployed**, nothing runs now |
| [SEC-162](plan/tickets/SEC-162.md) | OpenBao 2.7.2, static seal, self-initialisation and declared audit device, as one change | **not deployed**, nothing runs now |
| [SEC-163](plan/tickets/SEC-163.md) | The secrets store's Jobs | **not deployed**, nothing runs now |
| [SEC-164](plan/tickets/SEC-164.md) | The seal key is not left on a node's system disk | **not deployed**, nothing runs now |
| [SEC-170](plan/tickets/SEC-170.md) | Existing clusters: tokens, etcd encryption, seal migration, salt | **not deployed**, nothing runs now |
| [SEC-180](plan/tickets/SEC-180.md) | OpenBao snapshot backup to object storage | **not deployed**, nothing runs now |
| [SEC-181](plan/tickets/SEC-181.md) | OpenBao restore drill: a known key is read back from a restored snapshot | **not deployed**, nothing runs now |
| [SEC-190](plan/tickets/SEC-190.md) | Mounts, templated policies and generic roles | **not deployed**, nothing runs now |
| [SEC-192](plan/tickets/SEC-192.md) | Producer identities and the simulation back end's own-path role | **not deployed**, nothing runs now |
| [SEC-196](plan/tickets/SEC-196.md) | Hand-over identity sovereign-ops | **not deployed**, nothing runs now |
| [SEC-197](plan/tickets/SEC-197.md) | The hand-over inputs Secret | **not deployed**, nothing runs now |
| [SEC-198](plan/tickets/SEC-198.md) | Remove the transitional cloud-credential Secrets | **not deployed**, nothing runs now |
| [SEC-200](plan/tickets/SEC-200.md) | Library chart and namespaced stores for platform namespaces | **not deployed**, nothing runs now |
| [SEC-201](plan/tickets/SEC-201.md) | The birth Job writes a named key and an empty placeholder | **not deployed**, nothing runs now |
| [SEC-205](plan/tickets/SEC-205.md) | Stores in Organization namespaces | **not deployed**, nothing runs now |
| [SEC-207](plan/tickets/SEC-207.md) | Fence the legacy cluster-wide store | **not deployed**, nothing runs now |
| [SEC-211](plan/tickets/SEC-211.md) | Blueprint bp-secrets-store-csi and the injection negative check | **not deployed**, nothing runs now |
| [SEC-212](plan/tickets/SEC-212.md) | First-party proof: the auth service reads its refresh-token signing secret from a mounted file | **not deployed**, nothing runs now |
| [SEC-213](plan/tickets/SEC-213.md) | First Application proof: WordPress runs with its database password injected | **not deployed**, nothing runs now |
| [SEC-214](plan/tickets/SEC-214.md) | Marketplace Organization path, single-cluster databases: credentials injected, nothing in Git | **not deployed**, nothing runs now |
| [SEC-216](plan/tickets/SEC-216.md) | The umbrella chart depends on secrets-lib and every renderer of it builds its dependencies | **not deployed**, nothing runs now |
| [SEC-217](plan/tickets/SEC-217.md) | secrets-lib writes a generated secret into a named namespace | **not deployed**, nothing runs now |
| [SEC-218](plan/tickets/SEC-218.md) | Every kit slot whose chart renders a SecretProviderClass depends on bp-secrets-store-csi | **not deployed**, nothing runs now |
| [SEC-219](plan/tickets/SEC-219.md) | A synced value of the secrets library takes a template and copies | **not deployed**, nothing runs now |
| [SEC-221](plan/tickets/SEC-221.md) | Roll-out: platform/keycloak | **not deployed**, nothing runs now |
| [SEC-222](plan/tickets/SEC-222.md) | Roll-out: platform/sso-bridge | **not deployed**, nothing runs now |
| [SEC-223](plan/tickets/SEC-223.md) | Roll-out: platform/oidc-gate | **not deployed**, nothing runs now |
| [SEC-224](plan/tickets/SEC-224.md) | Roll-out: products/catalyst | **not deployed**, nothing runs now |
| [SEC-225](plan/tickets/SEC-225.md) | A value read in another namespace is written through by its producer | **not deployed**, nothing runs now |
| [SEC-226](plan/tickets/SEC-226.md) | A library value is seeded from the Secret that holds it today | **not deployed**, nothing runs now |
| [SEC-227](plan/tickets/SEC-227.md) | The library inputs of every open secret roll-out | **not deployed**, nothing runs now |
| [SEC-228](plan/tickets/SEC-228.md) | A library value given from outside: source external, no generator, no PushSecret | **not deployed**, nothing runs now |
| [SEC-229](plan/tickets/SEC-229.md) | The hand-over identity may write the cloud values into each reader's prefix, and each provider pack maps its inputs to them | **not deployed**, nothing runs now |
| [SEC-231](plan/tickets/SEC-231.md) | Roll-out: platform/postgres | **not deployed**, nothing runs now |
| [SEC-232](plan/tickets/SEC-232.md) | Roll-out: platform/valkey | **not deployed**, nothing runs now |
| [SEC-233](plan/tickets/SEC-233.md) | Roll-out: platform/gitea | **not deployed**, nothing runs now |
| [SEC-234](plan/tickets/SEC-234.md) | Roll-out: platform/harbor | **not deployed**, nothing runs now |
| [SEC-235](plan/tickets/SEC-235.md) | Roll-out: platform/powerdns | **not deployed**, nothing runs now |
| [SEC-236](plan/tickets/SEC-236.md) | Roll-out: platform/powerdns-admin | **not deployed**, nothing runs now |
| [SEC-237](plan/tickets/SEC-237.md) | Slot 08 names the namespaces of shared mounted values in peerTrust.birthNamespaces | **not deployed**, nothing runs now |
| [SEC-238](plan/tickets/SEC-238.md) | Delete the cross-region Secret copies of the API | **not deployed**, nothing runs now |
| [SEC-239](plan/tickets/SEC-239.md) | powerdns-api-credentials carries helm.sh/resource-policy keep one release before SEC-235 | **not deployed**, nothing runs now |
| [SEC-242](plan/tickets/SEC-242.md) | Roll-out: platform/stalwart-tenant | **not deployed**, nothing runs now |
| [SEC-244](plan/tickets/SEC-244.md) | Roll-out: products/agenity | **not deployed**, nothing runs now |
| [SEC-246](plan/tickets/SEC-246.md) | Roll-out: products/chargeback master key | **not deployed**, nothing runs now |
| [SEC-247](plan/tickets/SEC-247.md) | Roll-out: seven driver charts with one credential Secret each | **not deployed**, nothing runs now |
| [SEC-248](plan/tickets/SEC-248.md) | Census limit lowered after the chart roll-out | **not deployed**, nothing runs now |
| [SEC-249](plan/tickets/SEC-249.md) | The mail chart's TLS comes from the host's cert-manager | **not deployed**, nothing runs now |
| [SEC-250](plan/tickets/SEC-250.md) | PKI engine, internal issuer and mesh issuer in the primary region and on a Sovereign of one region | **not deployed**, nothing runs now |
| [SEC-251](plan/tickets/SEC-251.md) | Spike: how a secondary region's OpenBao has its intermediate signed by the primary | **not deployed**, nothing runs now |
| [SEC-252](plan/tickets/SEC-252.md) | A secondary region's issuers are signed by the primary | **not deployed**, nothing runs now |
| [SEC-253](plan/tickets/SEC-253.md) | The metrics chart's object-store password is generated and read from an environment variable | **not deployed**, nothing runs now |
| [SEC-254](plan/tickets/SEC-254.md) | A synced value of the library is seeded from the Secret that holds it today | **not deployed**, nothing runs now |
| [SEC-255](plan/tickets/SEC-255.md) | The secrets-store driver's Blueprint proves its function: a mounted value reaches a Pod | **not deployed**, nothing runs now |
| [SEC-256](plan/tickets/SEC-256.md) | The birth Job's variable for the peer role carries no name the secret policy refuses | **not deployed**, nothing runs now |
| [SEC-257](plan/tickets/SEC-257.md) | Roll-out: the billing engine's master key is mounted; its key Job is deleted | **not deployed**, nothing runs now |
| [SEC-258](plan/tickets/SEC-258.md) | The guard of the kit's birth namespaces counts shared synced values that are seeded | **not deployed**, nothing runs now |
| [SEC-259](plan/tickets/SEC-259.md) | An Organization's namespace reaches the secrets store by the label the platform sets on it | **not deployed**, nothing runs now |
| [SEC-261](plan/tickets/SEC-261.md) | Conformance test for External Secrets against OpenBao | **not deployed**, nothing runs now |
| [SEC-262](plan/tickets/SEC-262.md) | External Secrets to 0.16.2 and every manifest to the v1 API | **not deployed**, nothing runs now |
| [SEC-263](plan/tickets/SEC-263.md) | External Secrets to the current 2.x minor | **not deployed**, nothing runs now |
| [SEC-264](plan/tickets/SEC-264.md) | A library value is named per release where a Blueprint has several instances in one namespace | **not deployed**, nothing runs now |
| [SEC-265](plan/tickets/SEC-265.md) | An Organization's namespace may dial the secrets store on its API port | **not deployed**, nothing runs now |
| SEC-271 | Spike: the policy engine verifies a signature with no public log | **not deployed**, nothing runs now |
| [SEC-272](plan/tickets/SEC-272.md) | Image-signature rule for platform images, in audit, verified with the release key | **not deployed**, nothing runs now |
| [SEC-273](plan/tickets/SEC-273.md) | Image verification denies; check SEC-G14 | **not deployed**, nothing runs now |
| [SEC-274](plan/tickets/SEC-274.md) | Delete the second image verifier: kit slot 32 and platform/sigstore | **not deployed**, nothing runs now |
| [SEC-275](plan/tickets/SEC-275.md) | The image-signature rule moves to the newer policy kind | **not deployed**, nothing runs now |
| SEC-280 | Spike: database engine on CloudNativePG | **not deployed**, nothing runs now |
| [SEC-290](plan/tickets/SEC-290.md) | Database engine: mount, binder, static and dynamic roles | **not deployed**, nothing runs now |
| [SEC-291](plan/tickets/SEC-291.md) | Database engine across regions | **not deployed**, nothing runs now |
| [SEC-292](plan/tickets/SEC-292.md) | Keycloak, Harbor, Grafana and PowerDNS-Admin log in to the shared database with the credentials of the engine | **not deployed**, nothing runs now |
| [SEC-300](plan/tickets/SEC-300.md) | Dynamic database users for one first-party service | **not deployed**, nothing runs now |
| [SEC-310](plan/tickets/SEC-310.md) | SSH certificate authority | **not deployed**, nothing runs now |
| [SEC-330](plan/tickets/SEC-330.md) | TLS on the OpenBao listener | **not deployed**, nothing runs now |
| [SEC-335](plan/tickets/SEC-335.md) | Spike: injection route for each upstream chart | **not deployed**, nothing runs now |
| [SEC-341](plan/tickets/SEC-341.md) | Upstream pods to injection: Keycloak | **not deployed**, nothing runs now |
| [SEC-342](plan/tickets/SEC-342.md) | Upstream pods to injection: Gitea | **not deployed**, nothing runs now |
| [SEC-343](plan/tickets/SEC-343.md) | Upstream pods to injection: Harbor | **not deployed**, nothing runs now |
| [SEC-344](plan/tickets/SEC-344.md) | Upstream pods to injection: Grafana | **not deployed**, nothing runs now |
| [SEC-345](plan/tickets/SEC-345.md) | Upstream pods to injection: PowerDNS and its administration interface | **not deployed**, nothing runs now |
| [SEC-346](plan/tickets/SEC-346.md) | The release cut signs a product image given by digest | **not deployed**, nothing runs now |
| SEC-601 | The secret store's plain manifests take their address from the stage | **not deployed**, nothing runs now |
| SEC-602 | The verify step of the secret store reads the registry | **not deployed**, nothing runs now |
| SEC-603 | The registry's version is raised and its password-reset flow is off | **not deployed**, nothing runs now |
| SEC-604 | Region checks, stored kubeconfigs, the post-back bearer and session tokens (11375) | **not deployed**, nothing runs now |
| SEC-605 | The account token stays out of process arguments (11372) | **not deployed**, nothing runs now |
| SEC-606 | Only the cluster and Flux act as the secret store's service accounts (11376) | **not deployed**, nothing runs now |
| SEC-607 | The follower region's authorities are signed when its mounts are empty | **not deployed**, nothing runs now |
| SEC-608 | The mesh servers of every region trust the common root | **not deployed**, nothing runs now |
| SEC-609 | The live chart test of the secret library binds a free port of its own | **not deployed**, nothing runs now |
| SEC-610 | The copy of the function test's database account keeps its identity after the test | **not deployed**, nothing runs now |
| SEC-611 | The storefront's sign-in code leaves through the notification service | **not deployed**, nothing runs now |
| SEC-612 | After the hand-over a Sovereign's own API reads the public root of its primary store | **not deployed**, nothing runs now |
| SEC-613 | The installation document reaches every region, and a failed write is named and tried again | **not deployed**, nothing runs now |
| SEC-614 | A second region's mesh certificates are issued by themselves once its authority is signed | **not deployed**, nothing runs now |
| SEC-615 | The image check sends the parent registry's login to the parent registry only | **not deployed**, nothing runs now |
| SEC-616 | A shared database server's passwords stay in the namespaces that need them | **not deployed**, nothing runs now |
| SEC-617 | The passwords that every namespace could read are replaced by themselves | **not deployed**, nothing runs now |
| SEC-618 | The secret guard sees a Secret that is mirrored everywhere because no list is given | **not deployed**, nothing runs now |
| SEC-619 | The gateway passes on only the paths that are meant for its callers | **not deployed**, nothing runs now |
| SEC-620 | The Organization services know which service is calling them | **not deployed**, nothing runs now |
| SEC-621 | A database takes connections only from the applications bound to it | **not deployed**, nothing runs now |
| SEC-622 | A binding can be read by one service account alone | **not deployed**, nothing runs now |
| SEC-623 | The gateway's limits hold for every caller, and only the gateway says who the caller is | **not deployed**, nothing runs now |
| SEC-624 | Decision record 0051: how an Organization's agents run as Pods of their own | **not deployed**, nothing runs now |
| SEC-625 | The guard on product roles reads the agent workspace's chart too | **not deployed**, nothing runs now |
| SEC-626 | An agent Pod runs only in its allowed form | **not deployed**, nothing runs now |
| SEC-627 | An agent Pod reaches the agent workspace's port and the cluster's DNS and nothing else; an Organization can switch on four names of the model provider | **not deployed**, nothing runs now |
| SEC-628 | The Organizations' database has a login of its own | **not deployed**, nothing runs now |
| SEC-629 | The grace for older callers ends when they have really been replaced | **not deployed**, nothing runs now |
| SEC-630 | The object store answers only to its own gateway and to the workloads named for it | **not deployed**, nothing runs now |
| SEC-631 | The backup key of a product's database reaches the database operator and no other workload | **not deployed**, nothing runs now |
| SEC-632 | An ExternalSecret of one namespace reads only that namespace's values | **not deployed**, nothing runs now |
| SEC-633 | The agent workspace's chart can give each agent a Pod of its own | **not deployed**, nothing runs now |
| SEC-634 | An audit record of a change of rights is never lost | **not deployed**, nothing runs now |
| SEC-635 | Each product takes part in a release with exactly the two rights it needs | **not deployed**, nothing runs now |
| SEC-636 | In the namespace of an Organization's agent workers only the platform's workers start | **not deployed**, nothing runs now |
| SEC-637 | The seal of a session recording stands for its content | **not deployed**, nothing runs now |
| SEC-638 | Removing a support user ends every sign-in of that user | **not deployed**, nothing runs now |
| SEC-639 | Each internal route takes only a token that was made for it | **not deployed**, nothing runs now |
| SEC-640 | The stores of the other regions also limit each namespace to its own values | **not deployed**, nothing runs now |
| SEC-643 | The secret guard also reads the values of a chart and the patches of the kit | **not deployed**, nothing runs now |
| SEC-644 | The login of an Organization's own database server is renewed where it was handed on | **not deployed**, nothing runs now |
| SEC-645 | The last users of the shared databases log in with credentials of the engine | **not deployed**, nothing runs now |
| SEC-647 | The check of the secret store's seal accepts the components' own function tests | **not deployed**, nothing runs now |
| SEC-648 | The console host of an Organization serves the platform's routes alone | **not deployed**, nothing runs now |
| SEC-649 | The check of a dynamic database user logs in while the user's lease still runs | **not deployed**, nothing runs now |
| SEC-650 | An Application's parameters reach its chart as its schema names them, and its release writes into its own namespaces | **not deployed**, nothing runs now |
| SEC-651 | A product pipeline stores an outside credential with its own workload token | **not deployed**, nothing runs now |
| SEC-652 | The Git server moves to 1.27.3 and an account is made by single sign-on only | **not deployed**, nothing runs now |
| SEC-653 | The object store moves to its newest stable version | **not deployed**, nothing runs now |
| SEC-654 | The keys given for an installation last until it has ended, also through a restart of the parent | **not deployed**, nothing runs now |
| SEC-656 | The step that brings Flux forward has the rights it needs and leaves nothing behind | **not deployed**, nothing runs now |
| SEC-657 | The hand-over works from an archive that holds no cloud key | **not deployed**, nothing runs now |
| SEC-658 | The work folder of an installation holds no cloud key | **not deployed**, nothing runs now |
| SEC-659 | A DNS name below the Organizations' domains is published only for the Organization that owns it | **not deployed**, nothing runs now |
| SEC-660 | The removal of an Organization's snapshots works with a key that can do only that | **not deployed**, nothing runs now |
| SEC-661 | An empty list of namespaces that share secrets between regions is tested | **not deployed**, nothing runs now |
| SEC-662 | The key of an ordered cloud bucket ends with its order | **not deployed**, nothing runs now |
| SEC-663 | The accounts that read an Organization's Secrets are named, and each reads only its own | **not deployed**, nothing runs now |
| SEC-665 | The rules for an Application's release hold for every way it is written | **not deployed**, nothing runs now |
| SEC-666 | Taking a support user's access away ends every session of his, also after a restart | **not deployed**, nothing runs now |
| SEC-667 | The cutover takes a cloud key only when each of its parts is there | **not deployed**, nothing runs now |
| SEC-668 | The object store's answer about the lock of a bucket is read exactly | **not deployed**, nothing runs now |
| SEC-669 | The rule for published names covers each way in which a name is stated | **not deployed**, nothing runs now |
| SEC-670 | The controller of the Organizations reads only the Secrets it uses | **not deployed**, nothing runs now |
| SEC-671 | The rule for the workers' namespace follows each new worker image by itself | **not deployed**, nothing runs now |
| [SOV-010](plan/tickets/SOV-010.md) | Record the cutover result of the baseline provision and correct the lifecycle documents | **not deployed**, nothing runs now |
| [SOV-020](plan/tickets/SOV-020.md) | One default for the zero-touch switch | **not deployed**, nothing runs now |
| [SOV-030](plan/tickets/SOV-030.md) | Wipe refuses a handed-over Sovereign without confirmation | **not deployed**, nothing runs now |
| [SOV-035](plan/tickets/SOV-035.md) | Delete the ProvisioningState kind and its unwired store | **not deployed**, nothing runs now |
| [SOV-040](plan/tickets/SOV-040.md) | Guard G1: source-address ratchet | **not deployed**, nothing runs now |
| [SOV-050](plan/tickets/SOV-050.md) | Guards G2, G3, G4, G7: shrink ratchets | **not deployed**, nothing runs now |
| SOV-060 | Spike: born-local node registry list | **not deployed**, nothing runs now |
| SOV-070 | Spike: a scoped cloud identity per Sovereign on the reference cloud | **not deployed**, nothing runs now |
| SOV-080 | Spike: whole-state move, encrypted object-store state, zero-change plan, offline restore | **not deployed**, nothing runs now |
| SOV-090 | Spike: authoritative DNS and outbound mail on the reference cloud | **not deployed**, nothing runs now |
| [SOV-110](plan/tickets/SOV-110.md) | Contract C5: schema, kit key list, the upstream package and its validator | **not deployed**, nothing runs now |
| [SOV-120](plan/tickets/SOV-120.md) | The sovereign-ops command and its image | **not deployed**, nothing runs now |
| [SOV-121](plan/tickets/SOV-121.md) | The seed-repo command of sovereign-ops | **not deployed**, nothing runs now |
| [SOV-130](plan/tickets/SOV-130.md) | Substrate window, part 1: modules and cloud-init take the variables document | **not deployed**, nothing runs now |
| [SOV-131](plan/tickets/SOV-131.md) | Provider modules take the variables map of the upstream contract | **not deployed**, nothing runs now |
| [SOV-132](plan/tickets/SOV-132.md) | Nodes boot with a local-first registry file, a wildcard entry and the public fallback off | **not deployed**, nothing runs now |
| [SOV-133](plan/tickets/SOV-133.md) | The boot template and the provider contract take the variables document | **not deployed**, nothing runs now |
| [SOV-134](plan/tickets/SOV-134.md) | The contract keys of the variables document land in the sovereign-variables ConfigMap | **not deployed**, nothing runs now |
| [SOV-135](plan/tickets/SOV-135.md) | The mothership registry name is a proxy name served at the root, with an origin address per provider | **not deployed**, nothing runs now |
| [SOV-136](plan/tickets/SOV-136.md) | Nodes share the images they hold: the k3s embedded registry mirror is on from first boot | **not deployed**, nothing runs now |
| [SOV-137](plan/tickets/SOV-137.md) | The registry pivot keeps the nodes' shared mirror first and starts with the outside blocked | **not deployed**, nothing runs now |
| [SOV-138](plan/tickets/SOV-138.md) | No single Pod on the registry's pull path: Harbor's front, core and registry and the cluster DNS run two copies across nodes with a disruption budget | **not deployed**, nothing runs now |
| [SOV-139](plan/tickets/SOV-139.md) | A cloud-free harness drains the registry's node with the outside blocked and requires every workload back | **not deployed**, nothing runs now |
| [SOV-140](plan/tickets/SOV-140.md) | Substrate window, part 2: revocable bootstrap access, peer tokens, node artifacts from the registry | **not deployed**, nothing runs now |
| [SOV-141](plan/tickets/SOV-141.md) | Each peer region gets its own handover-peer token, given to the primary once at hand-over | **not deployed**, nothing runs now |
| [SOV-142](plan/tickets/SOV-142.md) | New nodes fetch k3s, Flux and Gateway API install files from the registry, with fallback | **not deployed**, nothing runs now |
| [SOV-143](plan/tickets/SOV-143.md) | The Secret register lists parent-bootstrap-token, with SOV-435 as the package that removes it | **not deployed**, nothing runs now |
| [SOV-144](plan/tickets/SOV-144.md) | The post-back failure codes leave the exit code that the seal contract reserves | **not deployed**, nothing runs now |
| [SOV-145](plan/tickets/SOV-145.md) | Two node files that nothing reads leave first boot | **not deployed**, nothing runs now |
| [SOV-146](plan/tickets/SOV-146.md) | The child Kustomizations of first boot are also files under clusters/_template/root | **not deployed**, nothing runs now |
| [SOV-147](plan/tickets/SOV-147.md) | Duplicate keys leave the variables ConfigMap of first boot | **not deployed**, nothing runs now |
| [SOV-148](plan/tickets/SOV-148.md) | Lab test: first-boot steps from a fetched, checksum-pinned bundle | **not deployed**, nothing runs now |
| [SOV-149](plan/tickets/SOV-149.md) | The image pre-pull leaves first boot | **not deployed**, nothing runs now |
| [SOV-150](plan/tickets/SOV-150.md) | Kit sources become substitutions, with a render-equivalence test | **not deployed**, nothing runs now |
| [SOV-151](plan/tickets/SOV-151.md) | Kit pull Secret names and the hand-over switch read the Sovereign's variables | **not deployed**, nothing runs now |
| [SOV-152](plan/tickets/SOV-152.md) | The GitHub address pins leave first boot | **not deployed**, nothing runs now |
| [SOV-153](plan/tickets/SOV-153.md) | The gz+b64 packing of the control-plane user data is removed | **not deployed**, nothing runs now |
| [SOV-154](plan/tickets/SOV-154.md) | First boot applies one root Kustomization; its children come from Git | **not deployed**, nothing runs now |
| [SOV-155](plan/tickets/SOV-155.md) | A roll of the registry never removes both copies: harbor-registry rolls one copy at a time, jobservice keeps Recreate | **not deployed**, nothing runs now |
| [SOV-160](plan/tickets/SOV-160.md) | Registry projects, the Organization Git token and the two repositories are created at install | **not deployed**, nothing runs now |
| [SOV-161](plan/tickets/SOV-161.md) | The pull robot of the local registry joins the pull secret at install | **not deployed**, nothing runs now |
| [SOV-162](plan/tickets/SOV-162.md) | The registry finds and heals a cached image index whose children are gone | **not deployed**, nothing runs now |
| [SOV-163](plan/tickets/SOV-163.md) | The platform repositories Job runs in the primary region only and stops at once on a refused login | **not deployed**, nothing runs now |
| [SOV-170](plan/tickets/SOV-170.md) | The Sovereign repository is seeded at bootstrap and serves the root | **not deployed**, nothing runs now |
| [SOV-171](plan/tickets/SOV-171.md) | Check SOV-G01 retries its reads of a settling Flux and reads the registry file as YAML | **not deployed**, nothing runs now |
| [SOV-175](plan/tickets/SOV-175.md) | The Sovereign object gets its writer | **not deployed**, nothing runs now |
| [SOV-180](plan/tickets/SOV-180.md) | The API serves the Sovereign's mode and variables, with the contract's defaults | **not deployed**, nothing runs now |
| [SOV-181](plan/tickets/SOV-181.md) | The provisioning routes refuse a Sovereign that is not a mothership | **not deployed**, nothing runs now |
| [SOV-182](plan/tickets/SOV-182.md) | The API takes its company-host fallbacks from the Sovereign's variables | **not deployed**, nothing runs now |
| [SOV-183](plan/tickets/SOV-183.md) | The Organization controller and the provisioning service render sources and the pull secret from the variables | **not deployed**, nothing runs now |
| [SOV-190](plan/tickets/SOV-190.md) | The console reads the mode from the API | **not deployed**, nothing runs now |
| [SOV-210](plan/tickets/SOV-210.md) | Hand-over scenario, part 1: fixture parent and bootstrap on the hermetic local provider pack | **not deployed**, nothing runs now |
| [SOV-212](plan/tickets/SOV-212.md) | Hand-over scenario, part 2: parent stub, hand-over run and assertions | **not deployed**, nothing runs now |
| [SOV-220](plan/tickets/SOV-220.md) | The console's step list comes from the status response | **not deployed**, nothing runs now |
| [SOV-225](plan/tickets/SOV-225.md) | The release builder, and the root origin check | **not deployed**, nothing runs now |
| [SOV-230](plan/tickets/SOV-230.md) | closure-copy, the digest copy of the signed closure | **not deployed**, nothing runs now |
| [SOV-231](plan/tickets/SOV-231.md) | The settled-roll pre-flight no longer offers its annotation override for a release the kit applies | **not deployed**, nothing runs now |
| [SOV-240](plan/tickets/SOV-240.md) | The upstream-flip step; steps 5, 6, 7, 9 and 10 deleted | **not deployed**, nothing runs now |
| [SOV-241](plan/tickets/SOV-241.md) | Follower regions pivot the image registry of the other kit workloads that run there | **not deployed**, nothing runs now |
| [SOV-242](plan/tickets/SOV-242.md) | The cutover repeats a failed step a few times with a growing pause, then stops in a failed state the sovereign-admin resumes | **not deployed**, nothing runs now |
| [SOV-250](plan/tickets/SOV-250.md) | registry-pivot only removes the origin endpoint | **not deployed**, nothing runs now |
| [SOV-260](plan/tickets/SOV-260.md) | Step 3 takes closure-copy as its body; steps 1, 2 and 8 deleted; the sequencer loses the code of all eight | **not deployed**, nothing runs now |
| [SOV-270](plan/tickets/SOV-270.md) | The proof exercises certificate, mail, Organization and inbound | **not deployed**, nothing runs now |
| [SOV-310](plan/tickets/SOV-310.md) | DNS zones delegated to the Sovereign: its own zone, the webhook on its own PowerDNS, the parent's name-server and glue records | **not deployed**, nothing runs now |
| [SOV-311](plan/tickets/SOV-311.md) | The central DNS provider's key and endpoint are deleted from the kit, the modules and the Sovereign's engine | **not deployed**, nothing runs now |
| [SOV-320](plan/tickets/SOV-320.md) | Sign-in mail without the parent's credential | **not deployed**, nothing runs now |
| [SOV-321](plan/tickets/SOV-321.md) | Spike: the Sovereign's own mail server on a running Sovereign | **not deployed**, nothing runs now |
| [SOV-322](plan/tickets/SOV-322.md) | Sign-in mail from the Sovereign's own server: kit slot, settings, and the parent seed deleted | **not deployed**, nothing runs now |
| [SOV-323](plan/tickets/SOV-323.md) | Relay mode: sign-in mail through a relay with a credential for that child alone | **not deployed**, nothing runs now |
| [SOV-330](plan/tickets/SOV-330.md) | The pool-domain manager is used only when a parent allocates a child | **not deployed**, nothing runs now |
| [SOV-331](plan/tickets/SOV-331.md) | The planted pool-domain credential leaves a child Sovereign | **not deployed**, nothing runs now |
| [SOV-335](plan/tickets/SOV-335.md) | The variables document carries the path of the vulnerability database | **not deployed**, nothing runs now |
| [SOV-336](plan/tickets/SOV-336.md) | The registry install creates the proxy project of the vulnerability database | **not deployed**, nothing runs now |
| [SOV-337](plan/tickets/SOV-337.md) | The scanner reads the vulnerability database from the Sovereign's own registry | **not deployed**, nothing runs now |
| [SOV-338](plan/tickets/SOV-338.md) | A kept variables document is brought to the keys of the contract before a module reads it | **not deployed**, nothing runs now |
| [SOV-340](plan/tickets/SOV-340.md) | The parent's standing loops end at hand-over | **not deployed**, nothing runs now |
| [SOV-341](plan/tickets/SOV-341.md) | The kubeconfig route serves the primary region's file that the parent holds after hand-over | **not deployed**, nothing runs now |
| [SOV-342](plan/tickets/SOV-342.md) | The provider pod installs OpenTofu providers only from an OCI mirror of listed, digest-pinned packages | **not deployed**, nothing runs now |
| [SOV-343](plan/tickets/SOV-343.md) | The cutover copies the OpenTofu provider packages into the Sovereign and pivots the provider pod to them | **not deployed**, nothing runs now |
| [SOV-344](plan/tickets/SOV-344.md) | The sovereignty proof counts the cloud Workspaces, and the tether list names the OpenTofu providers | **not deployed**, nothing runs now |
| [SOV-405](plan/tickets/SOV-405.md) | The parent provisions with a per-child identity | **not deployed**, nothing runs now |
| [SOV-410](plan/tickets/SOV-410.md) | ownership-pivot, part 1: own key, encrypted state push, plan gate | **not deployed**, nothing runs now |
| [SOV-420](plan/tickets/SOV-420.md) | ownership-pivot, part 2: facts and base Workspace committed, step added to the chain | **not deployed**, nothing runs now |
| [SOV-430](plan/tickets/SOV-430.md) | Parent side of the release: release token, purge, custody scan and report | **not deployed**, nothing runs now |
| [SOV-435](plan/tickets/SOV-435.md) | parent-release: key revocation, access revocation, release call, custody proof | **not deployed**, nothing runs now |
| [SOV-436](plan/tickets/SOV-436.md) | No static SSH key on a Sovereign's nodes | **not deployed**, nothing runs now |
| [SOV-437](plan/tickets/SOV-437.md) | The provisioner's access rule is moved and emptied at hand-over | **not deployed**, nothing runs now |
| [SOV-440](plan/tickets/SOV-440.md) | The offline-key restore drill | **not deployed**, nothing runs now |
| [SOV-450](plan/tickets/SOV-450.md) | Read-only adoption and the parent's post-hand-over hooks are deleted | **not deployed**, nothing runs now |
| [SOV-510](plan/tickets/SOV-510.md) | The catalogue is the verified kit artifact | **not deployed**, nothing runs now |
| [SOV-520](plan/tickets/SOV-520.md) | release-sync: closure first, then the local tag | **not deployed**, nothing runs now |
| [SOV-521](plan/tickets/SOV-521.md) | The release route promotes one region per request and rolls a region back to its recorded main | **not deployed**, nothing runs now |
| [SOV-522](plan/tickets/SOV-522.md) | The release stage applies the provider pivot again where a candidate changes a package line | **not deployed**, nothing runs now |
| [SOV-523](plan/tickets/SOV-523.md) | A delivery of the release route resumes after one eviction of any of its Pods | **not deployed**, nothing runs now |
| [SOV-530](plan/tickets/SOV-530.md) | Offline bundle load | **not deployed**, nothing runs now |
| [SOV-540](plan/tickets/SOV-540.md) | The refresh refusal and the day-two reconcilers are deleted | **not deployed**, nothing runs now |
| SOV-601 | A program in use is never written in place, and a job reports its final state | **not deployed**, nothing runs now |
| SOV-602 | The certificate bootstrap names the listener's issuer, and the metrics chart installs its kinds | **not deployed**, nothing runs now |
| SOV-603 | Five repairs of the first boot found on one fresh install | **not deployed**, nothing runs now |
| SOV-604 | The Sovereign's provider-pack repository is filled | **not deployed**, nothing runs now |
| SOV-605 | A parent uses its own credentials for a sovereign-admin only | **not deployed**, nothing runs now |
| SOV-606 | The hand-over calls carry a token of the parent (11369) | **not deployed**, nothing runs now |
| SOV-607 | The cutover step copies the release the Sovereign runs (11370) | **not deployed**, nothing runs now |
| SOV-608 | A wipe destroys with the variables of the create and keeps the record (11371) | **not deployed**, nothing runs now |
| SOV-609 | The sources of the cutover follow the release | **not deployed**, nothing runs now |
| [SOV-610](plan/tickets/SOV-610.md) | Lifecycle journey L1, zero touch, on the train | **not deployed**, nothing runs now |
| SOV-611 | The cutover asks the owner for the registry and cloud key | **not deployed**, nothing runs now |
| SOV-612 | The drain of the registry is bounded in time (11380) | **not deployed**, nothing runs now |
| SOV-613 | The second region's Git backfill never gives up for good | **not deployed**, nothing runs now |
| SOV-614 | A wipe removes the storage driver's disks | **not deployed**, nothing runs now |
| SOV-615 | The provider pack's push waits for a file the mirror does not serve yet | **not deployed**, nothing runs now |
| SOV-616 | The seed-repo commit has a fixed summary for any number and length of region names | **not deployed**, nothing runs now |
| SOV-617 | A first-boot Job whose input comes late is run again until it has succeeded | **not deployed**, nothing runs now |
| SOV-618 | After the seed, Git owns the root objects of a Sovereign | **not deployed**, nothing runs now |
| [SOV-620](plan/tickets/SOV-620.md) | Freeze the proven lifecycle paths | **not deployed**, nothing runs now |
| SOV-621 | The release list holds every image that an independent installation pulls later | **not deployed**, nothing runs now |
| SOV-622 | The cutover checks both regions before it starts and has a way back | **not deployed**, nothing runs now |
| SOV-623 | The parent's registry removes what nobody needs any more | **not deployed**, nothing runs now |
| SOV-624 | A first boot takes its three install files from our mirror | **not deployed**, nothing runs now |
| SOV-625 | The site tunnel's image is in every release | **not deployed**, nothing runs now |
| SOV-626 | The Sovereign's record keeps the site tunnel of each region | **not deployed**, nothing runs now |
| SOV-627 | The cutover copies only the images of the capabilities that are switched on | **not deployed**, nothing runs now |
| SOV-628 | The wiring between two regions converges by itself | **not deployed**, nothing runs now |
| SOV-629 | A wipe ends clean also when a load balancer still had members | **not deployed**, nothing runs now |
| SOV-630 | The work folders of a wipe stay until the whole wipe is judged | **not deployed**, nothing runs now |
| SOV-631 | A wipe of an installation on two clouds ends clean also after the parent restarted | **not deployed**, nothing runs now |
| SOV-632 | A name zone that is already gone counts as released | **not deployed**, nothing runs now |
| SOV-633 | The removal of a record alone leaves nothing behind, or says what stays | **not deployed**, nothing runs now |
| SOV-634 | What an ended installation left on its second cloud is found and removed | **not deployed**, nothing runs now |
| SOV-635 | An installation without the shared database has Keycloak's own database image in its release | **not deployed**, nothing runs now |
| SOV-636 | A switch that no program sets leaves the kit | **not deployed**, nothing runs now |
| SOV-637 | The parent answers the retry calls of an installation it created | **not deployed**, nothing runs now |
| SOV-638 | The check before an installation reads the release's image list in minutes | **not deployed**, nothing runs now |
| SOV-639 | A release's images lie ready in the cache its machines pull from | **not deployed**, nothing runs now |
| SOV-640 | The recovery of a stuck release frees it on an installation | **not deployed**, nothing runs now |
| SOV-641 | The checks see every way of changing a release's spec by hand | **not deployed**, nothing runs now |
| SOV-642 | The release that brings the storage driver always gets a place to start | **not deployed**, nothing runs now |
| SOV-643 | On AWS the storage driver does not wait for the kind of the Compositions | **not deployed**, nothing runs now |
| SOV-644 | The upgrade controller's Plans can be placed in a region with one control-plane node | **not deployed**, nothing runs now |
| SOV-645 | The nodes trust the SSH authority as soon as its key arrives | **not deployed**, nothing runs now |
| SOV-646 | The build of the tunnel's image ends with its copy in the parent registry | **not deployed**, nothing runs now |
| SOV-647 | An upgrade of the name server never takes the account of its own running Job away | **not deployed**, nothing runs now |
| SOV-648 | Every PostgreSQL cluster archives from its birth and after a change of its primary | **not deployed**, nothing runs now |
| SOV-649 | The follower's shared databases are born as followers | **not deployed**, nothing runs now |
| [SOV-650](plan/tickets/SOV-650.md) | Carry the wiring between two regions in a ConfigMap of its own | **not deployed**, nothing runs now |
| [SOV-651](plan/tickets/SOV-651.md) | Ask Flux for the retry of a stuck release instead of changing its spec | **not deployed**, nothing runs now |
| SOV-653 | A release that reads Ready has Pods that the database accepts | **not deployed**, nothing runs now |
| SOV-654 | The first pull of an image takes as long as its size asks for | **not deployed**, nothing runs now |
| SOV-655 | The hand-over keeps the provisioning record of an installation of any size | **not deployed**, nothing runs now |
| SOV-656 | A new namespace never waits long for its copied Secrets | **not deployed**, nothing runs now |
| SOV-657 | A pass of the secret store's configuration keeps its login to its end | **not deployed**, nothing runs now |
| SOV-658 | The owner's own access is made however late the Git service is ready | **not deployed**, nothing runs now |
| SOV-659 | A new Organization's console opens with its own valid certificate | **not deployed**, nothing runs now |
| SOV-660 | The cutover brings every image and chart of the release into the installation's own registry | **not deployed**, nothing runs now |
| SOV-661 | The parent sends the hand-over archive again until the installation has it | **not deployed**, nothing runs now |
| SOV-662 | The copier of Secrets survives a Secret that ends, and stays quick for months | **not deployed**, nothing runs now |
| SOV-663 | A database login that is refused is seen before a user meets it | **not deployed**, nothing runs now |
| SOV-665 | The mail server of an Organization uses the certificate the Organization already has | **not deployed**, nothing runs now |
| SOV-666 | A wipe ends well only for the account that holds the installation | **not deployed**, nothing runs now |
| SOV-670 | The contract of the variables document lists every key a cloud pack writes | **not deployed**, nothing runs now |
| SOV-671 | A repeated cutover step proves its nodes again | **not deployed**, nothing runs now |
| SOV-672 | A release cut names a listed provider package that is absent at its origin | **not deployed**, nothing runs now |
| SOV-673 | The cutover's copy reads the artifacts of other registries at their public origin | **not deployed**, nothing runs now |
| SOV-674 | The cutover ends with no act of the owner | **not deployed**, nothing runs now |
| SOV-675 | After the cutover the Sovereign replaces its cloud key by itself | **not deployed**, nothing runs now |
| SOV-676 | The cutover of a Sovereign on two clouds hands over the second cloud as well | **not deployed**, nothing runs now |
| SOV-677 | After the registry switch every Organization's releases name the Sovereign's own registry | **not deployed**, nothing runs now |
| SOV-678 | The ownership pivot's plan has room for its providers and takes them from the Sovereign's own mirror | **not deployed**, nothing runs now |
| SOV-679 | The egress hold of each region opens that region's own cloud API | **not deployed**, nothing runs now |
| SOV-680 | The egress hold proves what it says | **not deployed**, nothing runs now |
| SOV-681 | The node disk driver takes a changed cloud key with no act by hand | **not deployed**, nothing runs now |
| SOV-682 | The key of the etcd snapshot uploads follows a changed cloud key on every node | **not deployed**, nothing runs now |
| SOV-683 | What each cloud does with a key is measured before a Sovereign ends one | **not deployed**, nothing runs now |
| SOV-685 | The proof of a cutover step can be neither skipped nor misled | **not deployed**, nothing runs now |
| SOV-686 | A release cut of a given commit runs the same guards as any other cut | **not deployed**, nothing runs now |
| SOV-687 | The switch to the Sovereign's own registry is remembered | **not deployed**, nothing runs now |
| SOV-688 | The guard for database archives also judges the databases of a pair | **not deployed**, nothing runs now |
| SOV-690 | A database that never archived is upgraded without a hand | **not deployed**, nothing runs now |
| SOV-691 | The release closes and asks every cloud of a Sovereign | **not deployed**, nothing runs now |
| SOV-692 | The parent erases its copy only when the Sovereign's own store shows the newest state | **not deployed**, nothing runs now |
| SOV-694 | The proof's closing of the network never outlives its step | **not deployed**, nothing runs now |
| SOV-695 | The proof closes no more than it needs and says what it did not judge | **not deployed**, nothing runs now |
| SOV-696 | An older Sovereign's new nodes use its own registry after the next upgrade | **not deployed**, nothing runs now |
| SOV-698 | The etcd snapshots in the object store are kept for each server, as decided | **not deployed**, nothing runs now |
| SOV-699 | The parent's API stays up while its engine removes or creates an installation | **not deployed**, nothing runs now |
| SOV-701 | A wipe that a restart of the parent broke off goes on, or says that it failed | **not deployed**, nothing runs now |
| SOV-702 | The copy of a release writes its log one line at a time | **not deployed**, nothing runs now |
| SOV-703 | A slow first image pull does not end the policy engine's first install | **not deployed**, nothing runs now |
| SOV-704 | The shared databases do not wait on a Continuum nobody governs | **not deployed**, nothing runs now |
| SOV-705 | The key store's Pod template carries the labels of the policies from its first install | **not deployed**, nothing runs now |
| SOV-706 | A kit value that holds JSON text reaches its chart in the type Flux delivers it | **not deployed**, nothing runs now |
| SOV-707 | Only the region that writes the zone runs the record writer, and the copy of the zone sees a change at once | **not deployed**, nothing runs now |
| SOV-708 | The first step of the cutover reads the registries of the images themselves and takes what the Sovereign runs | **not deployed**, nothing runs now |
| SOV-709 | The name server is the last workload to leave a node short of room and starts without the registry beside it | **not deployed**, nothing runs now |
| [SOV-710](plan/tickets/SOV-710.md) | Node scaling by Git commit | **not deployed**, nothing runs now |
| SOV-711 | The step that takes over the state of a new Sovereign starts on a store that holds none yet | **not deployed**, nothing runs now |
| SOV-712 | The provider packages of OpenTofu have one place in a Sovereign's own registry | **not deployed**, nothing runs now |
| SOV-713 | The step that takes over a Sovereign's state unpacks each provider once, on its disk folder | **not deployed**, nothing runs now |
| SOV-714 | A provider pack of a release carries every file its infrastructure code reads | **not deployed**, nothing runs now |
| SOV-715 | The step that releases a Sovereign from its parent finds every region of a pair by one name | **not deployed**, nothing runs now |
| SOV-716 | A Sovereign's own infrastructure units can fetch the provider pack from its Git server | **not deployed**, nothing runs now |
| SOV-717 | The last step of the cutover runs through on a Sovereign of two regions | **not deployed**, nothing runs now |
| SOV-718 | A Sovereign can stand complete for some hours before its parent lets go | **not deployed**, nothing runs now |
| SOV-719 | The release renews the key that signs the console's sessions | **not deployed**, nothing runs now |
| [SOV-720](plan/tickets/SOV-720.md) | Kubernetes upgrade by system-upgrade-controller | **not deployed**, nothing runs now |
| [SOV-721](plan/tickets/SOV-721.md) | The kit's k3s moves to v1.33.13+k3s2, whose node mirror serves imported images to its peers and gives up on a peer that does not answer | **not deployed**, nothing runs now |
| [SOV-722](plan/tickets/SOV-722.md) | Spike: the k3s release that passes both registry-drain cases shared and silent-peer | **not deployed**, nothing runs now |
| [SOV-723](plan/tickets/SOV-723.md) | Kubernetes 1.34 on every cloud and in the local pack | **not deployed**, nothing runs now |
| [SOV-724](plan/tickets/SOV-724.md) | Kubernetes 1.35 with the feature gates of the agent substrate | **not deployed**, nothing runs now |
| SOV-727 | The installation shows its owner that the parent is out: the unit that let the parent in, the parent's pull Secrets and the parent's last request | **not deployed**, nothing runs now |
| SOV-728 | The release ends the login of each further region that the parent held, after the installation's own regions reach each other without it | **not deployed**, nothing runs now |
| SOV-729 | A cloud pack can hold two object-storage keys side by side | **not deployed**, nothing runs now |
| [SOV-730](plan/tickets/SOV-730.md) | Cloud credential rotation on schedule and on request | **not deployed**, nothing runs now |
| SOV-731 | A pack names its separate object-storage key, and the platform can read, switch off and end it | **not deployed**, nothing runs now |
| SOV-732 | Every node takes up a new key for its snapshots by itself, on each cloud that has a separate one | **not deployed**, nothing runs now |
| SOV-733 | The status says at once when the independence proof cannot open a region again | **not deployed**, nothing runs now |
| SOV-734 | The last reading of a wipe covers every kind of object, for every cloud | **not deployed**, nothing runs now |
| SOV-735 | The snapshots of a control-plane server that is gone are cleaned up | **not deployed**, nothing runs now |
| SOV-736 | A record of how a cloud treats its keys says where and how it was measured | **not deployed**, nothing runs now |
| SOV-737 | The copier of Secrets touches only its own copies, and shows no value | **not deployed**, nothing runs now |
| SOV-738 | A wipe that goes on after a restart waits for the one that still runs | **not deployed**, nothing runs now |
| SOV-739 | The record of an installation that cannot be wiped any more can be closed | **not deployed**, nothing runs now |
| [SOV-740](plan/tickets/SOV-740.md) | Maintenance window on the base Workspace | **not deployed**, nothing runs now |
| SOV-741 | The change to two object-storage keys side by side is proven in the check round | **not deployed**, nothing runs now |
| [SOV-750](plan/tickets/SOV-750.md) | Spike: an auto-scaling group worker pool on the reference cloud | **not deployed**, nothing runs now |
| [SOV-760](plan/tickets/SOV-760.md) | Kit keys are set by commit and at provisioning | **not deployed**, nothing runs now |
| [SOV-761](plan/tickets/SOV-761.md) | Kit keys are set at provisioning | **not deployed**, nothing runs now |
| [SOV-765](plan/tickets/SOV-765.md) | Ring switches by commit | **not deployed**, nothing runs now |
| [SOV-810](plan/tickets/SOV-810.md) | Mothership mode complete | **not deployed**, nothing runs now |
| [SOV-820](plan/tickets/SOV-820.md) | The child walk with company hosts blocked | **not deployed**, nothing runs now |
| [SOV-910](plan/tickets/SOV-910.md) | Decommission by the owner, outside the cluster | **not deployed**, nothing runs now |
| [SOV-920](plan/tickets/SOV-920.md) | A replacement mothership is provisioned and proven | **not deployed**, nothing runs now |
| [SOV-930](plan/tickets/SOV-930.md) | Child records and public names move to the replacement | **not deployed**, nothing runs now |
| [SOV-970](plan/tickets/SOV-970.md) | Add a region by Git commit | **not deployed**, nothing runs now |
| [SVC-010](plan/tickets/SVC-010.md) | Decision record and glossary edits | **not deployed**, nothing runs now |
| [SVC-020](plan/tickets/SVC-020.md) | Service-model ratchet guard | **not deployed**, nothing runs now |
| [SVC-030](plan/tickets/SVC-030.md) | The Catalog page honours visibility and refuses what has no chart | **not deployed**, nothing runs now |
| [SVC-040](plan/tickets/SVC-040.md) | Blueprint files move to apiVersion catalyst.openova.io/v1 | **not deployed**, nothing runs now |
| [SVC-041](plan/tickets/SVC-041.md) | Blueprint names bp-<folder>, explicit visibility, and the two missing Blueprint files | **not deployed**, nothing runs now |
| [SVC-060](plan/tickets/SVC-060.md) | Function-test convention and the data charts | **not deployed**, nothing runs now |
| [SVC-070](plan/tickets/SVC-070.md) | Function tests: identity and secrets charts | **not deployed**, nothing runs now |
| [SVC-080](plan/tickets/SVC-080.md) | Function tests: GitOps, registry and certificate charts | **not deployed**, nothing runs now |
| [SVC-090](plan/tickets/SVC-090.md) | Function tests: network, names and edge charts | **not deployed**, nothing runs now |
| [SVC-100](plan/tickets/SVC-100.md) | Function tests: admission, infrastructure and control-plane charts | **not deployed**, nothing runs now |
| [SVC-110](plan/tickets/SVC-110.md) | Function tests: topology charts (after the topology freeze) | **not deployed**, nothing runs now |
| SVC-120 | Spike: Flux records test hooks and leaves Ready alone | **not deployed**, nothing runs now |
| [SVC-125](plan/tickets/SVC-125.md) | Blueprint proofs check: the function-test result in the gate record | **not deployed**, nothing runs now |
| [SVC-130](plan/tickets/SVC-130.md) | Enable function tests on the foundation slots | **not deployed**, nothing runs now |
| [SVC-135](plan/tickets/SVC-135.md) | The Blueprint proofs check becomes required | **not deployed**, nothing runs now |
| [SVC-136](plan/tickets/SVC-136.md) | The foundation function tests pass on a fresh installation | **not deployed**, nothing runs now |
| [SVC-137](plan/tickets/SVC-137.md) | The function tests wait for their subject in their own region within the bound of their release | **not deployed**, nothing runs now |
| [SVC-138](plan/tickets/SVC-138.md) | Every foundation release has a function test that check SVC-G06 can read | **not deployed**, nothing runs now |
| [SVC-139](plan/tickets/SVC-139.md) | The function tests of bp-openbao, bp-reloader and bp-valkey wait for their subject within the bound | **not deployed**, nothing runs now |
| [SVC-140](plan/tickets/SVC-140.md) | Applications get the test stanza (after the topology freeze) | **not deployed**, nothing runs now |
| [SVC-150](plan/tickets/SVC-150.md) | One generator, part 1: embedded and console catalogue | **not deployed**, nothing runs now |
| [SVC-159](plan/tickets/SVC-159.md) | The Blueprint files say what the seed says | **not deployed**, nothing runs now |
| [SVC-160](plan/tickets/SVC-160.md) | One generator, part 2: the seed becomes generated | **not deployed**, nothing runs now |
| [SVC-161](plan/tickets/SVC-161.md) | The seed sync script is deleted with its three importers and four order calls | **not deployed**, nothing runs now |
| [SVC-162](plan/tickets/SVC-162.md) | Shelf deletion: README-only folders and scaffold Blueprint files | **not deployed**, nothing runs now |
| [SVC-163](plan/tickets/SVC-163.md) | The Blueprint files carry the seed's configSchema | **not deployed**, nothing runs now |
| [SVC-164](plan/tickets/SVC-164.md) | Delete the OpenMeter Blueprint | **not deployed**, nothing runs now |
| [SVC-166](plan/tickets/SVC-166.md) | The umbrella chart's Blueprint file moves beside its chart | **not deployed**, nothing runs now |
| [SVC-170](plan/tickets/SVC-170.md) | Contract C1: class and lifecycle on every Blueprint, with their readers | **not deployed**, nothing runs now |
| [SVC-180](plan/tickets/SVC-180.md) | Screens group by class; the dead branch goes | **not deployed**, nothing runs now |
| [SVC-185](plan/tickets/SVC-185.md) | Conditional: a Blueprint declaration that pins an Application to its region | **not deployed**, nothing runs now |
| [SVC-190](plan/tickets/SVC-190.md) | Delete the Blueprint controller | **not deployed**, nothing runs now |
| [SVC-200](plan/tickets/SVC-200.md) | Catalogue edits may change card fields only | **not deployed**, nothing runs now |
| [SVC-205](plan/tickets/SVC-205.md) | Lock stage blueprints to deny | **not deployed**, nothing runs now |
| SVC-210 | Spike: the ring switch on the pinned Flux | **not deployed**, nothing runs now |
| [SVC-220](plan/tickets/SVC-220.md) | Ring labels on the kit | **not deployed**, nothing runs now |
| [SVC-230](plan/tickets/SVC-230.md) | The wizard shows the generated kit list | **not deployed**, nothing runs now |
| [SVC-250](plan/tickets/SVC-250.md) | Spike: composite resources in a release; bucket provisioning for an Organization | **not deployed**, nothing runs now |
| [SVC-260](plan/tickets/SVC-260.md) | provides, requires, the contract format, the registry and the install API | **not deployed**, nothing runs now |
| [SVC-261](plan/tickets/SVC-261.md) | A request with two reuse bindings of one capability on one instance is refused before any write | **not deployed**, nothing runs now |
| [SVC-270](plan/tickets/SVC-270.md) | In-cluster object storage and the capability probe | **not deployed**, nothing runs now |
| [SVC-275](plan/tickets/SVC-275.md) | Platform buckets: one kit instance of bp-object-bucket | **not deployed**, nothing runs now |
| [SVC-280](plan/tickets/SVC-280.md) | The dialog offers the implementation; capabilities routes | **not deployed**, nothing runs now |
| [SVC-290](plan/tickets/SVC-290.md) | Native object bucket and the swap test | **not deployed**, nothing runs now |
| [SVC-300](plan/tickets/SVC-300.md) | Catalogue choices on the Sovereign kind and the admin screen | **not deployed**, nothing runs now |
| SVC-315 | Spike: create a managed PostgreSQL instance through the API on the National Cloud | **not deployed**, nothing runs now |
| [SVC-320](plan/tickets/SVC-320.md) | The postgres contract, in-cluster | **not deployed**, nothing runs now |
| [SVC-330](plan/tickets/SVC-330.md) | Native PostgreSQL | **not deployed**, nothing runs now |
| SVC-340 | Spike: credential rotation on a native cache | **not deployed**, nothing runs now |
| [SVC-350](plan/tickets/SVC-350.md) | Promote proven Blueprints to supported | **not deployed**, nothing runs now |
| [SVC-360](plan/tickets/SVC-360.md) | Delete the unused backing-service generator (after the topology freeze) | **not deployed**, nothing runs now |
| [SVC-365](plan/tickets/SVC-365.md) | Stop serving v1alpha1 of the Blueprint definition | **not deployed**, nothing runs now |
| [SVC-366](plan/tickets/SVC-366.md) | An Organization orders its own Valkey instance from the catalog | **not deployed**, nothing runs now |
| [SVC-370](plan/tickets/SVC-370.md) | A Blueprint whose chart another repository builds enters by a register | **not deployed**, nothing runs now |
| [SVC-371](plan/tickets/SVC-371.md) | The documents name NATS JetStream for the events of a product | **not deployed**, nothing runs now |
| [SVC-372](plan/tickets/SVC-372.md) | A product installs its own NATS JetStream instance with a mounted credential | **not deployed**, nothing runs now |
| SVC-601 | The message server delivers after a restored stream, and the plain listener only redirects | **not deployed**, nothing runs now |
| SVC-602 | The database binder follows one rule for every consumer | **not deployed**, nothing runs now |
| SVC-603 | The database binding Jobs name a CPU limit | **not deployed**, nothing runs now |
| SVC-604 | A Sovereign offers its notification service to its children | **not deployed**, nothing runs now |
| SVC-605 | Charts and services start in a fresh install | **not deployed**, nothing runs now |
| SVC-606 | Every platform database is backed up | **not deployed**, nothing runs now |
| SVC-607 | The sentinel of a replica (11388) | **not deployed**, nothing runs now |
| SVC-608 | A new Sovereign sends its sign-in codes through its parent | **not deployed**, nothing runs now |
| SVC-609 | The notification service's sender is proven and a bounce is reported | **not deployed**, nothing runs now |
| SVC-610 | The sign-in Job of the WordPress chart holds each label key once | **not deployed**, nothing runs now |
| SVC-611 | The sign-in mail says who asked, for what and who sent it | **not deployed**, nothing runs now |
| SVC-612 | A product on an environment sends its own notices through the environment's notification API | **not deployed**, nothing runs now |
| SVC-613 | A product's notices leave from the product's own sender domain | **not deployed**, nothing runs now |
| SVC-614 | The two-region database chart's function test runs where its cluster client exists | **not deployed**, nothing runs now |
| SVC-615 | The notification chart pins the image with the repaired sign-in mail | **not deployed**, nothing runs now |
| SVC-616 | The parent's release carries its offer of the notification service | **not deployed**, nothing runs now |
| SVC-617 | An installation signs the mail of its own domain and publishes its mail records | **not deployed**, nothing runs now |
| SVC-618 | A function test that ran before its component was up runs again | **not deployed**, nothing runs now |
| SVC-619 | The platform's own services reach their neighbours on a new installation | **not deployed**, nothing runs now |
| SVC-620 | The control-plane API of a Sovereign asks for a processor share that every offered worker can hold, and has no autoscaler | **not deployed**, nothing runs now |
| SVC-621 | The parent's mail service can carry the storefront's sign-in codes | **not deployed**, nothing runs now |
| SVC-622 | The sign-in code mail and the notification mail are written the way a receiving server expects | **not deployed**, nothing runs now |
| SVC-623 | The control-plane API publishes an installation's mail records, and the mail namespace holds no key of the name server | **not deployed**, nothing runs now |
| SVC-624 | The notification mail greets with the installation's own name, and the parent's mail server is checked | **not deployed**, nothing runs now |
| SVC-625 | The compliance model keeps its findings in order instead of sorting all of them per event | **not deployed**, nothing runs now |
| SVC-626 | The API's snapshot of the cluster state writes only the kinds that changed | **not deployed**, nothing runs now |
| SVC-627 | Old failed test Pods go away by themselves, and every check judges the function test by its Job | **not deployed**, nothing runs now |
| SVC-628 | The Organization services send their mail with the right sender from the first install on | **not deployed**, nothing runs now |
| SVC-629 | Internal routes of the control-plane API are closed unless a host needs one | **not deployed**, nothing runs now |
| SVC-630 | A second Organization can install WordPress with its own sign-in | **not deployed**, nothing runs now |
| SVC-631 | The Domains page of the Organization console shows its list | **not deployed**, nothing runs now |
| SVC-632 | The decision on the store of the Organization records, their database and one outbox | **not deployed**, nothing runs now |
| SVC-634 | The Organization console calls no route that does not exist | **not deployed**, nothing runs now |
| SVC-635 | The default address of the tenant service names a Service that exists | **not deployed**, nothing runs now |
| SVC-636 | First aid: two changes of one Organization wait for each other | **not deployed**, nothing runs now |
| SVC-637 | Two changes of one custom domain at the same moment never undo each other | **not deployed**, nothing runs now |
| SVC-638 | A product is registered at the Organization's Git server as an application people can connect | **not deployed**, nothing runs now |
| SVC-639 | Every change of an Organization goes through one seam | **not deployed**, nothing runs now |
| SVC-640 | The PostgreSQL store of the Organizations stands beside the old one | **not deployed**, nothing runs now |
| SVC-641 | An installation rehearses the move of its Organizations and changes nothing | **not deployed**, nothing runs now |
| SVC-646 | Provisioning acknowledges only what it published | **not deployed**, nothing runs now |
| SVC-647 | An event that does not leave the shared outbox raises an alert | **not deployed**, nothing runs now |
| SVC-648 | A registered domain is always announced, also when the message system is away | **not deployed**, nothing runs now |
| SVC-649 | The end of an Organization is announced until it has arrived | **not deployed**, nothing runs now |
| SVC-651 | A late event brings back neither an application nor an Organization | **not deployed**, nothing runs now |
| SVC-652 | The parent's API never starts with template text as a value | **not deployed**, nothing runs now |
| SVC-653 | The check round runs every document-store test of the provisioning service | **not deployed**, nothing runs now |
| SVC-654 | Two orders of one Organization never get the same number | **not deployed**, nothing runs now |
| SVC-655 | Finished provisioning jobs do not slow the sending of events | **not deployed**, nothing runs now |
| SVC-656 | One Organization's refused event does not hold back the others | **not deployed**, nothing runs now |
| SVC-658 | The notices of a deleted Organization go with it | **not deployed**, nothing runs now |
| SVC-659 | The chart names the supported way to set the mail relay | **not deployed**, nothing runs now |
| SVC-660 | The SPF record names only addresses that a receiver can see | **not deployed**, nothing runs now |
| SVC-661 | A change of the DKIM key loses no mail | **not deployed**, nothing runs now |
| SVC-662 | The record of an Organization's applications follows the last thing that happened | **not deployed**, nothing runs now |
| SVC-663 | The name server chart's test of its Secret counts the right workloads | **not deployed**, nothing runs now |
| SVC-664 | The end of an Organization reaches the records that every service keeps of it | **not deployed**, nothing runs now |
| SVC-665 | An Organization's address is set once, and its removal names it by its own record | **not deployed**, nothing runs now |
| SVC-666 | A shared database and a shared bucket of an Organization are bound before the Application that names them starts | **not deployed**, nothing runs now |
| SVC-667 | The removal and the install of an Organization act on the Organization that the caller's own record made | **not deployed**, nothing runs now |
| SVC-668 | The shared outbox is on main and the services can use it | **not deployed**, nothing runs now |
| SVC-669 | A key-value store of one application takes only settings that hold | **not deployed**, nothing runs now |
| SVC-670 | An Organization's record says that its creation was announced | **not deployed**, nothing runs now |
| SVC-671 | An order that is announced twice starts one creation | **not deployed**, nothing runs now |
| SVC-672 | The order form of the website names what a customer sets, with a largest size | **not deployed**, nothing runs now |
| SVC-673 | The end of an Organization reaches every service, also when the bus was away | **not deployed**, nothing runs now |
| SVC-674 | A late result never replaces a final one, and sends no second mail | **not deployed**, nothing runs now |
| SVC-675 | A sender domain keeps working when its DNS is silent, and its key can change | **not deployed**, nothing runs now |
| SVC-676 | An event that provisioning cannot send raises an alert and is tried with growing pauses | **not deployed**, nothing runs now |
| SVC-677 | Every parent domain of an installation is reserved for its own notices | **not deployed**, nothing runs now |

## The environment: its events, installations and defects

hw307 ran candidate `rc/20261231T092353Z-66235e9` (commit 66235e9) from 31 Dec 12:49 to 31 Dec 20:23 UTC and runs nothing now, installed with a number of hand changes not yet proven (no record on main): removed on 31 Dec; the next installation is not yet made. Of the 22 repairs of main merged for the fires, [#7898](https://github.com/openova-io/openova/pull/7898), [#7906](https://github.com/openova-io/openova/pull/7906), [#7905](https://github.com/openova-io/openova/pull/7905), [#7904](https://github.com/openova-io/openova/pull/7904), [#7907](https://github.com/openova-io/openova/pull/7907), [#7910](https://github.com/openova-io/openova/pull/7910), [#7911](https://github.com/openova-io/openova/pull/7911), [#7913](https://github.com/openova-io/openova/pull/7913), [#7914](https://github.com/openova-io/openova/pull/7914), [#7915](https://github.com/openova-io/openova/pull/7915), [#7916](https://github.com/openova-io/openova/pull/7916), [#7917](https://github.com/openova-io/openova/pull/7917), [#7918](https://github.com/openova-io/openova/pull/7918), [#7919](https://github.com/openova-io/openova/pull/7919), [#7920](https://github.com/openova-io/openova/pull/7920), [#7921](https://github.com/openova-io/openova/pull/7921), [#7923](https://github.com/openova-io/openova/pull/7923), [#7924](https://github.com/openova-io/openova/pull/7924), [#7925](https://github.com/openova-io/openova/pull/7925), [#7926](https://github.com/openova-io/openova/pull/7926), [#7927](https://github.com/openova-io/openova/pull/7927), [#7928](https://github.com/openova-io/openova/pull/7928) are in the running candidate; all are on the environment.

<details><summary>Every event on the environment (165), the installations and the hand-changed tasks</summary>

| Time (UTC) | Kind | What happened |
|---|---|---|
| 11 Nov 14:06 to 14:19 | gate run | A gate run on hw307 ended PASS: J1 to J5 pass, no check measured; it names no candidate, so it counts for nothing. |
| 14 Nov 13:46 to 14:12 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 10 of 24 checks passed; it names no candidate, so it counts for nothing. |
| 14 Nov 21:20 | candidate cut | Candidate 1, rc/20261114T211446Z-de3e1ec, was cut from main at de3e1ec. |
| 14 Nov 21:34 | wipe | The standing installation of hw307 was wiped and swept clean; the billing engine's data went with it, as no backup existed. |
| 14 Nov 22:19 | fire | Fire 1 started a fresh two-region installation from candidate 1. |
| 14 Nov 22:22 | failed | Fire 1 failed after 3 minutes: the control-plane start-up data was over the cloud's limit (43,912 bytes against 43,692), and the failure was seen only 3.5 hours later. |
| 15 Nov 02:04 | wipe | The failed installation of fire 1 was wiped and swept clean. |
| 15 Nov 04:01 | repair merged | Repair 7898 merged: the control-plane start-up data fits the cloud's limit on a real installation, and its guard measures a worst-case render. |
| 15 Nov 04:30 | candidate cut | Candidate 2, rc/20261115T042424Z-4a0671c, was cut from main at 4a0671c, with repair 7898. |
| 15 Nov 04:53 | fire | Fire 2 started a fresh two-region installation from candidate 2. |
| 15 Nov 05:42 | failed | Fire 2 could not finish by itself: OpenBao was shut in by its own network policies, and a release cut by a node reboot during its first install wedged for good. |
| 15 Nov 05:48 to 08:34 | lab run | The stuck installation was driven by hand, one change at a time, to the end of the hand-over chain in both regions, with 13 hand changes and 17 defects found. |
| 15 Nov 06:15 | ready | The installation read ready after the first five hand changes, with region b still degraded, and the hand-over fired. |
| 15 Nov 08:34 | hand-over complete | The hand-over chain ended with all 11 steps done in both regions, the 10-minute sovereignty hold included. |
| 15 Nov 09:35 | repair merged | Repair 7906 merged: a fresh two-region installation passes the hand-over chain without hand steps. |
| 15 Nov 10:15 | repair merged | Repair 7905 merged: the kit holds node reboots back during the install, installs plane isolation at once and meshes the regions over the private path. |
| 15 Nov 10:35 | repair merged | Repair 7904 merged: OpenBao initialises without a hand change, and no log or annotation keeps a secret value. |
| 15 Nov 10:35 | repair merged | Repair 7907 merged: ready means every region, and the follower region installs without hand steps. |
| 15 Nov 11:20 | restore | The billing engine's offer (packages, features and price books) was restored on the installation through the engine's own API in 164 calls, and the September configuration by 11:40. |
| 15 Nov 11:51 | repair merged | Repair 7910 merged: each region of a two-region Sovereign accepts the registry tokens the other one issued. |
| 15 Nov 12:48 to 13:26 | gate run | A gate run on hw307 ended FAIL: a journey fails, 18 of 32 checks passed; it names candidate 20261115T042424Z-4a0671c. |
| 15 Nov 13:27 | repair merged | Repair 7911 merged: the billing engine ships its default offer and serves it from every region. |
| 15 Nov 14:17 | repair merged | Repair 7913 merged: the Sovereign's own Organization gets its records in the zone that serves them. |
| 15 Nov 14:17 | repair merged | Repair 7914 merged: the template ships no CloudAdoption that can never compose. |
| 15 Nov 14:17 | repair merged | Repair 7915 merged: check CLD-G06 judges the adoption claims in the primary region. |
| 15 Nov 14:17 | repair merged | Repair 7916 merged: check CLD-G09 judges the per-Organization database the run creates. |
| 15 Nov 14:17 | repair merged | Repair 7917 merged: check FND-G06 asks the API host at its health path. |
| 15 Nov 14:17 | repair merged | Repair 7918 merged: the sign-in probe of hubble looks for what hubble-ui shows. |
| 15 Nov 14:23 | repair merged | Repair 7919 merged: check INF-G01 restarts one worker per region and no control plane. |
| 15 Nov 14:23 | repair merged | Repair 7920 merged: check SVC-G06 does not judge a release a region suspends by design. |
| 15 Nov 14:26 | repair merged | Repair 7921 merged: the check list says INF-G01 asserts one worker restart per region. |
| 15 Nov 14:49 | candidate cut | Candidate 3, rc/20261115T144352Z-67402a1, was cut from main at 67402a1, with the repairs of fire 2. |
| 15 Nov 15:15 to 15:25 | wipe | The hand-driven installation of fire 2 was wiped (15:15 to 15:25) and swept clean. |
| 15 Nov 15:58 | fire | Fire 3 started a fresh two-region installation from candidate 3. |
| 15 Nov 17:05 | ready | Fire 3 read ready at 17:05 in both regions with 0 hand changes. |
| 15 Nov 18:55 | hand-over complete | Fire 3 reached the end of the hand-over chain at 18:55, all 11 steps and the sovereignty hold in both regions, with 0 hand changes. |
| 15 Nov 19:24 | restore | The fresh installation published the engine's default offer by itself; the rest of the billing configuration was replayed through the engine's API from 19:02 to 19:24. |
| 15 Nov 19:34 to 19:35 | gate run | A gate run on hw307 ended FAIL: journeys not run, 1 of 1 checks passed; it names candidate 20261115T144352Z-67402a1. |
| 15 Nov 19:53 to 20:16 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 23 of 33 checks passed; it names candidate 20261115T144352Z-67402a1. |
| 15 Nov 20:21 | repair merged | Repair 7923 merged: no node reboots itself; the unattended-upgrade files leave cloud-init. |
| 15 Nov 20:21 | repair merged | Repair 7924 merged: kured's install hold is released within a minute after the hand-over chain. |
| 15 Nov 20:21 | repair merged | Repair 7925 merged: a failed registry listing is retried and reported not measured. |
| 15 Nov 20:21 | repair merged | Repair 7926 merged: cross-region Secret copies have no owner that can delete them. |
| 15 Nov 20:21 | repair merged | Repair 7927 merged: a catalogue row reports the Sovereign's catalogue version. |
| 15 Nov 20:22 | repair merged | Repair 7928 merged: cutover step 01 pushes only the default branch and tags. |
| 15 Nov 20:35 to 20:56 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 23 of 33 checks passed; it names candidate 20261115T144352Z-67402a1. |
| 16 Nov 02:22 | candidate cut | Candidate 4, rc/20261116T021630Z-462365c, was cut from main at 462365c. |
| 16 Nov 03:03 | delivery | Delivery 1 put candidate 4 on hw307 in place, in both regions, through the release Job of the route, created once by hand as hw307's API predated the route; every release was ready at the candidate's pins at 03:03. |
| 16 Nov 04:54 | candidate cut | Candidate 5, rc/20261116T044806Z-d6692ff, was cut from main at d6692ff. |
| 16 Nov 05:00 | delivery | The first request of delivery 2 (candidate 5) stopped in its image prewarm, as nine images could not be copied; nothing moved. |
| 16 Nov 05:42 | delivery | After one hand change (the nine images copied into hw307's own registry), delivery 2 put candidate 5 on hw307 through the route in both regions; every release was ready at its pins at 05:42. |
| 16 Nov 06:01 to 06:22 | gate run | A gate run on hw307 ended FAIL: a journey fails, 21 of 34 checks passed; it names candidate 20261116T044806Z-d6692ff. |
| 16 Nov 06:38 to 06:59 | gate run | A gate run on hw307 ended FAIL: a journey fails, 21 of 34 checks passed; it names candidate 20261116T044806Z-d6692ff. |
| 17 Nov 13:07 | candidate cut | Candidate 6, rc/20261117T130020Z-0f04464, was cut from main at 0f04464. |
| 17 Nov 13:11 | delivery | Delivery 3 (candidate 6) was refused at its stage in both regions: three kit files the candidate deletes had been edited by the cutover's own commits; nothing moved. |
| 17 Nov 13:24 to 13:44 | gate run | A gate run on hw307 ended FAIL: a journey fails, 21 of 34 checks passed; it names candidate 20261116T044806Z-d6692ff. |
| 17 Nov 13:58 to 14:18 | gate run | A gate run on hw307 ended FAIL: a journey fails, 21 of 34 checks passed; it names candidate 20261116T044806Z-d6692ff. |
| 17 Nov 15:54 | candidate cut | Candidate 7, rc/20261117T154756Z-a35ca04, was cut from main at a35ca04. |
| 18 Nov 06:31 | delivery | Delivery 4 (candidate 7) was refused at its stage in both regions, as hw307's own route still ran candidate 5's stage; nothing moved. |
| 18 Nov 07:01 to 07:20 | gate run | A gate run on hw307 ended FAIL: a journey fails, 20 of 34 checks passed; it names candidate 20261116T044806Z-d6692ff. |
| 18 Nov 07:39 to 08:00 | gate run | A gate run on hw307 ended FAIL: a journey fails, 21 of 34 checks passed; it names candidate 20261116T044806Z-d6692ff. |
| 18 Nov 08:14 | delivery | Delivery 5 (candidate 7), after 2 hand changes that rolled hw307's API to the candidate's image, passed its stage and failed to create its delivery Job, which its runner may not patch; nothing moved. |
| 18 Nov 08:25 to 08:46 | gate run | A gate run on hw307 ended FAIL: a journey fails, 20 of 34 checks passed; it names candidate 20261116T044806Z-d6692ff. |
| 18 Nov 09:04 to 09:24 | gate run | A gate run on hw307 ended FAIL: a journey fails, 21 of 34 checks passed; it names candidate 20261116T044806Z-d6692ff. |
| 18 Nov 10:56 | candidate cut | Candidate 8, rc/20261118T104905Z-89d5c48, was cut from main at 89d5c48. |
| 18 Nov 11:02 | delivery | Delivery 6 (candidate 8) passed its stage and failed when the API server rejected its delivery Job as invalid; nothing moved. |
| 18 Nov 11:16 to 11:37 | gate run | A gate run on hw307 ended FAIL: a journey fails, 21 of 34 checks passed; it names candidate 20261116T044806Z-d6692ff. |
| 18 Nov 11:56 to 12:17 | gate run | A gate run on hw307 ended FAIL: a journey fails, 21 of 34 checks passed; it names candidate 20261116T044806Z-d6692ff. |
| 18 Nov 13:59 | candidate cut | Candidate 9, rc/20261118T135154Z-5aa3bd0, was cut from main at 5aa3bd0. |
| 18 Nov 14:31 | delivery | Delivery 7 put candidate 9 on hw307 through the route in both regions with 0 hand changes; every release was ready at its pins at 14:31, and a second request at 14:48 found nothing to deliver. |
| 18 Nov 14:59 to 16:12 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 25 of 38 checks passed; it names candidate 20261118T135154Z-5aa3bd0. |
| 18 Nov 16:37 to 17:29 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 26 of 38 checks passed; it names candidate 20261118T135154Z-5aa3bd0. |
| 18 Nov 17:49 to 19:11 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 26 of 39 checks passed; it names candidate 20261118T135154Z-5aa3bd0. |
| 18 Nov 19:36 | candidate cut | Candidate 10, rc/20261118T192901Z-d6173f6, was cut from main at d6173f6. |
| 18 Nov 19:53 | delivery | Delivery 8 put candidate 10 on hw307 through the route in both regions with 0 hand changes; every release was ready at its pins at 19:53. |
| 18 Nov 20:06 to 20:54 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 28 of 40 checks passed; it names candidate 20261118T192901Z-d6173f6. |
| 18 Nov 21:08 to 21:33 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 27 of 40 checks passed; it names candidate 20261118T192901Z-d6173f6. |
| 19 Nov 04:10 to 05:04 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 25 of 42 checks passed; it names no candidate, so it counts for nothing. |
| 19 Nov 05:42 | candidate cut | Candidate 11, rc/20261119T053558Z-6972370, was cut from main at 6972370. |
| 19 Nov 05:43 to 05:43 | hand change | Before delivery 9, one variable the new candidate needs and no route writes (the native routing range) was added by hand to the installation's variables in each region: 2 hand changes. |
| 19 Nov 06:30 | delivery | Delivery 9 put candidate 11 on hw307 through the route in both regions, after the 2 hand changes before it; every release was ready at its pins at 06:30. |
| 19 Nov 09:09 to 10:57 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 29 of 43 checks passed; it names candidate 20261119T053558Z-6972370. |
| 19 Nov 11:51 to 13:28 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 29 of 43 checks passed; it names candidate 20261119T053558Z-6972370. |
| 19 Nov 13:05 | candidate cut | Candidate 12, rc/20261119T125842Z-774da0d, was cut from main at 774da0d. |
| 19 Nov 13:34 | delivery | Delivery 10 (candidate 12) was refused by the route's dry run: a stage conflict in region a on the provider package line the cutover had rewritten; nothing moved. |
| 19 Nov 13:57 | hand change | The Crossplane admission repair, carried by candidate 12, which was not delivered, was applied by hand to region a as 4 objects and proven there: the provider and the function turned healthy within 30 seconds. |
| 19 Nov 15:22 | candidate cut | Candidate 13, rc/20261119T151537Z-e4613c2, was cut from main at e4613c2, for the next fresh installation. |
| 19 Nov 17:05 to 17:15 | wipe | The installation of fire 3 was wiped by the candidate engine (17:05 to 17:15) and swept clean: 0 leftovers, both Organization record sets released, only the bastion address still in use. |
| 19 Nov 17:36 | fire | Fire 4 started a fresh two-region installation from candidate 13, after the pre-flight passed on the first try. |
| 19 Nov 18:28 | ready | Fire 4 read ready at 18:28 in both regions, 63 of 63 releases each, 53 minutes after the create, with 0 hand changes on the installation and 0 retry calls. |
| 19 Nov 18:31 | restore | The fresh installation published the default offer by itself; the rest of the billing configuration was replayed through the engine API at 18:31 with 0 failed calls, and the storefront showed the four prices in a browser at 18:34. |
| 19 Nov 20:28 | failed | Fire 4 did not reach the end of the hand-over chain by itself: 10 of 11 steps passed, and the last step, the sovereignty hold, kept failing from 20:15 because a release test of the candidate can never pass and the releases that depend on it wait. |
| 19 Nov 20:55 to 21:38 | gate run | Gate run 23, a discovery run on candidate rc/20261119T151537Z-e4613c2, measured nothing and wrote no record: the gate Job on the parent may reach only 5.37.79.0/24 and the second region's API at 212.72.24.24 refused it, so the run was cancelled at 21:38. |
| 20 Nov 02:27 to 03:44 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 32 of 45 checks passed; it names candidate 20261119T151537Z-e4613c2. |
| 20 Nov 04:40 | hand change | For delivery 12 the pull Secret that candidate 13's release route requires (catalyst/release-pull-ghcr-delivery12, dockerconfigjson for ghcr.io) was created by hand in region a under the architect's ruling for this delivery only; the route deleted it in both regions. |
| 20 Nov 04:42 | delivery | Delivery 12 (candidate 15, in place, region b first) failed in the route's prewarm: cutover step 03 could not read the Crossplane provider image on the Sovereign's own Harbor host (harbor.hw307.omani.works/proxy-xpkg, anonymous read 401); nothing moved in any region, the primary request was not sent, the pull Secret was deleted by the route. |
| 20 Nov 08:48 to 08:58 | wipe | hw307 (the installation of fire 4) was wiped by candidate 16's engine (08:48 to 08:58) and swept clean: 0 leftovers, both Organization record sets released, only the bastion address still in use. The marketplace is down until hw307 is installed again; today's installs run under the test name hw308. |
| 20 Nov 09:20 | fire | Test install 1 started a fresh two-region installation of candidate 16 under the test name hw308.omani.works, after the pre-flight passed on the first try (image path 93 of 93 after the parent's registry cache was repaired). |
| 20 Nov 10:20 | ready | Test install 1 (hw308) read ready at 10:20 in both regions, 64 of 64 releases each, 60 minutes after the create, with 0 hand changes on the installation and 0 retry calls. Before the fire the parent's registry cache was repaired (damaged entries deleted, the ghcr endpoint given the pull credential, two first-party images copied). |
| 20 Nov 10:21 | restore | The billing configuration was replayed into hw308 through the engine API at 10:21 with 0 failed calls and 0 differences left against the final dumps; the storefront of hw308 showed the four prices in a browser at 10:22, and the owner signed in to the BSS console with a code mailed by the Sovereign's own mail server. |
| 20 Nov 11:30 | failed | The hand-over chain of test install 1 (hw308) cannot pass step 3, the registry prewarm: 133 images copied, and the Sovereign mail server's image (SOV-322) is refused every time because its index cannot be written while its digests are preserved. A defect of candidate 16; a repair of main is started and the next candidate is installed as hw309. |
| 20 Nov 11:37 to 13:05 | gate run | Gate run 25, a discovery run on candidate rc/20261120T073828Z-11731a9 on the test install hw308, measured nothing and wrote no record: its live job only waited for the hand-over chain, which cannot end on candidate 16 (the prewarm step repeats), and the architect had it cancelled at 13:05. Read live instead: zero touch 0 findings, Keycloak one cluster of two, function tests without a pass 7 of 37 and 6 of 36. |
| 20 Nov 13:51 to 14:00 | wipe | Test install 1 (hw308, candidate 16) was wiped by candidate 17s engine (13:51 to 14:00) and swept clean: 0 leftovers, both Organization record sets released, only the bastion address in use. The tofu destroy still reported false (OBS bucket not empty, as the state of a candidate-16 install holds force_destroy false, and four ELB listener conflicts); the engine purge removed the rest. Test install 2 (hw309) follows. |
| 20 Nov 14:21 | fire | Test install 2 started a fresh two-region installation of candidate 17 under the test name hw309.omani.works (201 at 14:23), after the pre-flight passed on the first try: the new image-path check walked 148 images whole with the node credential, after 8 tiny cilium blobs of the parent registry were warmed by a pull. |
| 20 Nov 15:21 | ready | Test install 2 (hw309, candidate 17) read ready at 15:21 in both regions, 64 of 64 releases each, 59 minutes after the create, with 0 hand changes on the installation and 0 retry calls. The first runs of candidate 17 worked: one seed Secret at first boot with the four bootstrap Secrets rendered by Flux, OpenBao 2.7.2 initialised itself from its seal file, the dormant registry pivot left the node registry files alone, the hourly registry healer ran. |
| 20 Nov 15:24 | restore | The billing configuration was replayed into hw309 through the products APIs at 15:24 with 0 failed calls and 0 differences left against the final dumps; the storefront of hw309 showed the four prices in a browser and the purchase walk opened its first step; one owner sign-in code arrived from the Sovereign mail server. |
| 20 Nov 17:08 | hand-over complete | Test install 2 (hw309, candidate 17) reached the end of the hand-over chain at 17:08, all 11 steps and the sovereignty hold in both regions, each step on its first attempt, with 0 hand changes. The prewarm copied the mail server image that stopped candidate 16 (133 of 133). The first attempt of the chain had failed at its pre-step on a race with the import of the deployment record; the bounded repetition of SOV-242 passed it 5 minutes later. |
| 20 Nov 17:22 to 17:31 | gate run | Gate run 26 on candidate rc/20261120T125546Z-19eb923 on the test install hw309 measured nothing and wrote no record: it stopped at the verification of the candidate, whose own image check (#8494) needs a registry login that the gate workflow does not give. Read live instead: zero touch 0 findings in both regions with the cutover complete; then a node reboot by kured at 17:29 left region b unable to pull images (its own Harbor serves its pulls), without source-controller and Keycloak. |
| 20 Nov 18:55 to 19:04 | wipe | Test install 2 (hw309, candidate 17) was wiped by candidate 17s engine (18:55 to 19:04) after the evidence of its registry deadlock was collected, and swept clean: 0 leftovers, both Organization record sets released, only the bastion address in use. The bucket force_destroy acted for the first time but the object storage refused its batch delete (MalformedXML), and the four ELB listener conflicts came again, so tofu destroy still reported false; the engine purge removed the rest, including the rotated NAT address outside the state. Test install 3 (hw310, candidate 18) follows. |
| 20 Nov 19:51 | fire | Test install 3 started a fresh two-region installation of candidate 18 under the test name hw310.omani.works (201 at 19:52), timed so that its hand-over chain ends inside the span without kured reboots (22:00 to 00:30). The pre-flight passed with no hand warm-up of the parent registry: the image-path check walked 148 images whole once the bastion relay had fetched the new first-party layers. A first attempt at 19:37 was refused by the CI check (posted nothing) while main kept moving under the merge hold. |
| 20 Nov 20:52 | ready | Test install 3 (hw310, candidate 18) read ready at 20:52 in both regions, 64 of 64 releases each, 60 minutes after the create, with 0 hand changes on the installation and 0 retry calls. The first run of SEC-154 worked: the pull login and the object storage Secret were rendered by Flux from the seed at first boot (the pull login once, then left to its later writer, the registry pull-robot Job). The hand-over chain started at once and passed its pre-step on the first attempt. |
| 20 Nov 20:54 | restore | The billing configuration was replayed into hw310 through the products APIs at 20:54 with 0 failed calls and 0 differences left against the final dumps; the storefront of hw310 showed the four prices in a browser in light and dark and the purchase walk opened its first step; one owner sign-in code arrived from the Sovereign mail server and signed in to the billing console. |
| 20 Nov 22:31 | failed | The hand-over chain of test install 3 (hw310, candidate 18) stopped at its last step: the sovereignty hold rolled the region a registry under deny-egress, the new registry Pod landed on a node that did not hold its image, and since the registry pivot a node pulls only from its own region registry, the registry could not pull itself (502 Bad Gateway). The fresh-pull proof failed at about 22:31 and the step retries cannot recover, so cutoverComplete stays false. This is the registry deadlock found on hw309 after its first kured drain, here triggered by the chain itself. Everything else measured green; the install is left running, untouched. |
| 20 Nov 22:35 to 23:40 | gate run | Gate run 27 on candidate rc/20261120T181443Z-b12cae1 on the test install hw310 measured nothing: the candidate verification and both reach jobs passed, then the wait for the hand-over chain stayed at step 08, whose Job hung on the registry deadlock in region a without the engine recording a failure, so the wait could end only at its 180-minute deadline. The architect had it cancelled at 23:40 to free the slot for candidate 19. Read-only replays instead: zero touch 0 findings with the cutover writers of steps 07 and 08, nodes 6 and 6, wipe inputs hold, no restart in either region, one digest per image, function tests 9 of 36 missing in each region. |
| 20 Nov 23:45 to 23:55 | wipe | Test install 3 (hw310, candidate 18) was wiped by candidate 18s engine (23:45 to 23:55) after the discovery gate run on it was cancelled, and swept clean: 0 leftovers, both Organization record sets released, only the bastion address in use. The wipe's own tofu destroy still ended with errors, the same three as the last two wipes (the bucket batch delete answered MalformedXML, four load-balancer listener deletions were refused, the NAT rule rotated outside the state); the engine's purge removed the rest. |
| 21 Nov 00:40 | fire | Test install 4 started a fresh two-region installation of candidate 19 under the test name hw311.omani.works (201 at 00:42). Candidate 19 is the first that carries the whole registry repair: the nodes of a region share the images they hold, the registry's front, core and store and the cluster DNS run two copies with disruption budgets, and the registry pivot keeps the nodes' shared mirror first. The pre-flight passed on the first attempt and its image check needed no fill and no hand warm-up. |
| 21 Nov 02:49 | ready | Test install 4 (hw311, candidate 19) read ready at 02:49 in both regions, 64 of 64 releases each, 2 hours 7 minutes after the create (hw310: 60 minutes), with 0 hand changes by the install agent and 0 retry calls. The new shared node mirror was on from the first boot on all 12 nodes, but copies of an image between two workers stalled (pulls cancelled after 5 minutes, one database image took 17 minutes), so candidate 19 is not fit for hw307 and hw311 became a discovery install and a lab. A discovery gate run (its record is never committed) was dispatched at 02:49:56, eight seconds after ready. |
| 21 Nov 02:49 to 05:48 | gate run | Gate run 28, a discovery run on candidate rc/20261121T000707Z-9a080ac on the test install hw311, the first full suite on a current candidate: it read the hand-over chain once (not ended, step harbor-prewarm), ran the suite at once (03:04 to 05:43 UTC) and committed nothing; the record is an artifact (31 PASS, 20 FAIL, 1 SKIP). It can never count: lab hand changes, a cutover running throughout, the discovery input. Candidate defects found: a new Organization on plan s cannot start its first Application (the funnel fills the customer quota) and the secondary region's Organization kubeconfig mirror stays empty until the reflector's next watch session; latent: the Continuum controller reads its Gitea token only at start, an Organization created inside cutover step 07 re-tethers the tenant chart sources to ghcr (it delayed this cutover by 90 minutes), powerdns-admin signs in through the public address. Gate fault: CLD-G12 reached the parent's engine for the first time but does not ship the module contract, so no plan was read. The cutover completed at 05:56 UTC. |
| 21 Nov 02:50 | restore | The billing configuration was replayed into hw311 through the products APIs at 02:50, a minute after the discovery gate run was dispatched, with 0 failed calls and 0 differences left against the final dumps; the storefront of hw311 showed the four prices in a browser in light and dark and the purchase walk opened its first step; one owner sign-in code arrived from the Sovereign mail server in the OTP folder and opened the billing console. |
| 21 Nov 05:56 | hand-over complete | Test install 4 (hw311, candidate 19) reached the end of the hand-over chain at 05:56, 3 hours 7 minutes after it began, with 0 hand changes by the install agent. Every step passed on its first job except the sovereignty hold, which the chain repeated twice by itself: twice it found four tenant chart sources still on the public catalog (an Organization the discovery gate run created between the pivot of the chart sources and the restart of the platform API was written with the public address), once a tenant Kustomization lost its cluster credential for a minute during the hold. On the third run it rolled the registry under blocked outside access: both copies went at once, the new copy on a node without the image took it from a peer node in under a second, and the proof passed. |
| 21 Nov 06:00 to 08:48 | gate run | Gate run 29, a second discovery run on candidate rc/20261121T000707Z-9a080ac on hw311 after its cutover completed (05:56 UTC), with kured draining six nodes during the run: 32 PASS, 19 FAIL, 1 SKIP, nothing committed. Sign-in, the planned move and back, and the metadata check now pass. Still red on required checks: the Organization kubeconfig mirror in region b (the reflector race) and the plan-s quota (both repaired in candidate 21), CLD-G12 pack fault (repaired), the MTU registry value (the lab hand change) and the cloud Workspaces, which still fetch provider packages from ghcr after the cutover (SOV-343 and SOV-344). |
| 21 Nov 08:55 to 09:06 | wipe | Test install 4 (hw311, candidate 19) was wiped by candidate 21's engine (d553eb4) from 08:55 to 09:06, the first real run of the wipe repair CLD-116: the destroy completed (tofuDestroyed true, no error entries; the three wipes before ended false on the bucket's MalformedXML and refused listener deletions). Swept clean: 0 leftovers, 0 record sets, one Elastic IP left (the bastion's). |
| 21 Nov 09:38 | fire | Test install 5 started a fresh two-region installation of candidate 21 under the test name hw312 at 09:38 (the 201 at 09:40), 32 minutes after the wipe, the pre-flight passed on the first attempt (image path 148 images). The parent's engine had been rolled to candidate 21's engine (d553eb4) at 08:54, before the wipe. |
| 21 Nov 10:53 | ready | Test install 5 (hw312, candidate 21) read ready at 10:53 in both regions, 64 of 64 releases each, 1 hour 14 minutes after the create (hw311: 2 hours 8 minutes), with 0 hand changes by the install agent and no retry call. The kit gave Cilium the packet size 1500 in both regions at first boot. |
| 21 Nov 10:54 | restore | The billing configuration was replayed into hw312 through the products' APIs at 10:54, during the cutover's first step, with 0 failed calls and 0 differences left against the final dumps. The storefront showed 2.490, 4.490, 7.990 and 13.990 OMR in a real browser at 10:55, the purchase walk's first step opened, and the owner signed in with one code at 10:56. |
| 21 Nov 12:06 | failed | Test install 5 (hw312, candidate 21) cannot finish its hand-over chain: step 3 (copying the images into the Sovereign's registry) fails every attempt in its new part that copies the cloud provider packages, because the copy keeps the source's digest and a Docker manifest list cannot be stored as an OCI index without changing it (first failure 12:06). The architect declared hw312 a lab: no record of it counts. A discovery gate run (44903143049) was dispatched at 12:17 instead of the real one. |
| 21 Nov 12:17 to 14:07 | gate run | Gate run 31, a discovery run with node-reboot on candidate rc/20261121T082107Z-da6a872 on hw312 (a lab: its cutover is stuck at step 03): 37 PASS, 16 FAIL, nothing committed. Required: 32 pass, 4 fail. New checks NET-G18 (full-size transfers) and NET-G08 pass; NET-G07 steps 7 and 9 pass. For candidate 22: CLD-G12 now reads a plan and shows 24 weight changes on region b's load-balancer members (the cloud holds 1, the module asks 0), and NET-G07 step 14 wants a local endpoint of catalyst-api in region b, which runs none by design. INF-G01 touched no node (kured install hold, released only at the cutover's end) and FND-G11 waits on the cutover's Gitea token. |
| 21 Nov 14:59 to 15:09 | wipe | The lab hw312 (candidate 21) was wiped by candidate 22's engine (5b8652d) from 14:59 to 15:09 to free the slot for hw307: the destroy completed (tofuDestroyed true, no error entries), swept clean: 0 leftovers, 0 record sets, one Elastic IP left (the bastion's). |
| 21 Nov 15:38 | fire | The standing environment hw307 was installed fresh with candidate 22 at 15:38 (the 201 at 15:40), 29 minutes after the wipe of hw312; the pre-flight passed on the first attempt (image path 148 images). Its certificate bucket held 3.56 before the two issuances. The parent's engine had been rolled to candidate 22's engine (5b8652d) at 14:58, before the wipe. |
| 21 Nov 16:36 | ready | hw307 (candidate 22) read ready at 16:36 in both regions, 64 of 64 releases each, 56 minutes after the create, with 0 hand changes on the installation and no retry call. Cilium has the packet size 1500 in both regions at first boot. |
| 21 Nov 16:36 | restore | hw307's marketplace and billing data were restored from the verified 20 Nov set through the products' own APIs (51 calls, 0 failed, 0 differences) at 16:36, before the cutover's step 03; a real browser showed the four prices 2.490 / 4.490 / 7.990 / 13.990 OMR and the purchase walk was clicked through to the review (M + Backup, OMR 5.990 per month), stopped before checkout; the owner signed in with one code. |
| 21 Nov 17:46 | hand-over complete | hw307's cutover (candidate 22) completed at 17:46, 1 hour 10 minutes after ready: all 11 steps on their first Job, one Pod each; step 03 copied the six OpenTofu provider packages by digest in one Pod (the first real run of the repair #8597); step 08's sovereignty proof passed in both regions with the registry roll. Gate run 1 (without node-reboot) was dispatched at 17:47. |
| 21 Nov 18:06 to 19:38 | gate run | A gate run on hw307 ended FAIL: a journey fails, 36 of 52 checks passed; it names candidate 20261121T141543Z-58e5874. |
| 21 Nov 21:52 to 01:26 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 38 of 53 checks passed; it names candidate 20261121T141543Z-58e5874. |
| 23 Nov 12:43 to 12:55 | wipe | The installation of 21 November was wiped between 12:43 and 12:55 UTC; the cloud account was read empty at 12:55. |
| 23 Nov 13:22 | fire | The standing environment was installed fresh from the cut of 23 November. |
| 23 Nov 14:29 | ready | hw307 (candidate 20261123T074334Z-e46c1d8) read ready by the engine API: 2026-11-23T14:29:55Z (18:29 Muscat) by the engine API: startedAt 2026-11-23T13:22:53Z, time to ready 1 h 7 min 2 s; retryCalls []; me-east-215-a 64/64, me-east-215-b-1 64/64 |
| 23 Nov 14:30 | restore | hw307's marketplace and billing data were restored from the verified final set of 23 Nov through the products' own APIs; a real browser: storefront: https://marketplace.hw307.omani.works/plans/ shows S 2.490, M 4.490, L 7.990, XL 13.990 OMR a month (read in a real browser 14:31 UTC, light theme only; dark not read); console errors: none on the storefront; purchase walk: purchase walk: Get Started -> plans -> apps -> add-ons -> business continuity -> Review Order; review shows S plan OMR 2.490 + Backup 1.500, capped at OMR 3.990 a month; stopped before Checkout. FINDING: the apps step said "2 selected" while the review says "Your stack is empty" |
| 23 Nov 16:41 to 17:45 | gate run | A gate run on hw307 ended FAIL: a journey fails, 38 of 53 checks passed; it names candidate 20261123T074334Z-e46c1d8. |
| 23 Nov 18:09 to 19:57 | gate run | A gate run on hw307 ended FAIL: a journey fails, 39 of 54 checks passed; it names candidate 20261123T074334Z-e46c1d8. |
| 26 Nov 18:39 to 19:39 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 38 of 64 checks passed; it names candidate 20261126T031455Z-1365551. |
| 26 Nov 20:00 to 22:24 | gate run | A gate run on hw307 ended FAIL: a journey fails, 38 of 65 checks passed; it names candidate 20261126T031455Z-1365551. |
| 27 Nov 14:37 to 16:22 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 40 of 67 checks passed; it names candidate 20261127T122255Z-566cd80. |
| 27 Nov 17:47 to 19:03 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 41 of 67 checks passed; it names candidate 20261127T164900Z-938186a. |
| 27 Nov 19:25 to 22:25 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 41 of 68 checks passed; it names candidate 20261127T164900Z-938186a. |
| 28 Nov 13:14 to 14:52 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 43 of 71 checks passed; it names candidate 20261128T111058Z-e9c89fc. |
| 28 Nov 15:39 to 16:59 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 45 of 71 checks passed; it names candidate 20261128T143131Z-5aa9ca3. |
| 28 Nov 20:18 to 20:30 | wipe | The standing environment hw307 (installation 68559ee4797d6861, candidate 34 delivered in place 20:00) was wiped by candidate 34s engine (ecc8f98) from 20:18:39 to 20:30:14 after its final dumps were verified (20261128/final2, VERIFIED 880fcc96de98): tofuDestroyed true, verifiedZeroOrphans true, pdmReleased true, errors null; swept clean at 20:30:51: 0 leftovers, 0 record sets, one Elastic IP left (the bastion). |
| 28 Nov 21:22 | fire | The standing environment hw307 was installed fresh with candidate 34 at 21:22 (the 201 at 21:23:50). A first fire at 20:55 passed the pre-flight but the engine answered 400 credentials.access_key required: candidate 34s engine reads the cloud credentials only from mounted files (CLD-106) and the parent fed them as environment variables; the prepared roll was repaired (hand change H1c: the existing credential Secret mounted as those files) and the second fire was accepted. Ready 22:38:22 (1 h 14 min 36 s), retry calls 0. |
| 28 Nov 22:38 | ready | hw307 (candidate 20261128T193956Z-2a14ae1) read ready by the engine API: 2026-11-28T22:38:22Z (02:38 Muscat) by the engine API: startedAt 2026-11-28T21:23:46Z, time to ready 1 h 14 min 36 s; retryCalls []; me-east-215-a 65/65, me-east-215-b-1 65/65 |
| 28 Nov 22:38 | restore | hw307's marketplace and billing data were restored from the verified final set of 28 Nov through the products' own APIs; a real browser: storefront: https://marketplace.hw307.omani.works/plans/ shows S 2.490, M 4.490, L 7.990, XL 13.990 OMR a month (read in a real browser 22:39-22:40 UTC, light and dark theme, 1440x900; "Prices as of 2026-11-28 — OpenOva plans"); console errors: none on the storefront; purchase walk: purchase walk: Plan (Choose M) -> Stack (Ghost added) -> Add-ons (subdomain showcase307.omani.rest available, Backup ticked) -> Topology (Single-region, FREE) -> Review: Ghost, M OMR 4.490 + Backup OMR 1.500 = OMR 5.990 a month, capped; stopped before Checkout. FINDING (again, as 23 Nov): the cart badge and "3 selected" count items of an earlier browser session while the review lists 1 app |
| 29 Nov 01:09 to 02:33 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 50 of 71 checks passed; it names candidate 20261128T193956Z-2a14ae1. |
| 29 Nov 04:30 to 05:41 | gate run | A gate run on hw307 ended FAIL: J1 to J5 pass, 51 of 71 checks passed; it names candidate 20261128T193956Z-2a14ae1. |
| 25 Dec 10:51 | candidate cut | A release was cut on the repository's own runner for the first installation across two clouds. |
| 25 Dec 15:21 to 15:26 | wipe | The installation of 28 November was wiped (15:21 to 15:26 UTC); both clouds were read clean before the next create. |
| 25 Dec 15:57 | fire | A fresh installation was started from the cut of 25 December: one region on each of two clouds, the first across two clouds. |
| 25 Dec 18:41 | failed | The installation did not finish by itself: its first phase ended on its time limit with one failed component (read at 18:41 UTC). It is repaired forward by hand, fault by fault, and every repair goes into the code for the next release. |
| 26 Dec 05:28 | candidate cut | A release was cut; its charts and images are published, but it could not be signed: the release builder could not resolve two image names of one chart's defaults. The repair is merged for the next cut. |
| 27 Dec 23:48 to 00:14 | wipe | The installation of 25 December was wiped; both clouds were listed at 00:14 UTC, with only its disks on the second cloud left to remove. |
| 28 Dec 02:01 | fire | A fresh installation was started from the cut of 27 December: one region on each of two clouds. |
| 28 Dec 23:03 to 23:48 | wipe | The installation of 28 December was wiped; both clouds were read clean at 23:48 UTC. |
| 29 Dec 11:12 | fire | A fresh installation was started from the cut of 29 December: one region on each of two clouds. |
| 30 Dec 06:46 to 07:45 | wipe | The installation of 29 December was released by its parent at 06:46 UTC and then removed at both clouds; the last read was made at 07:45 UTC. |
| 31 Dec 12:49 | fire | A fresh installation was started from the cut of 31 December: one region on each of two clouds. Its create stopped at the first cloud. |
| 31 Dec 20:20 to 20:23 | wipe | The installation of 31 December was wiped; both clouds were read clean at 20:23 UTC. |

| Installation | Runs | From (UTC) | To (UTC) | Tasks deployed on it |
|---|---|---|---|---|
| 9a1f230f320d7ff9 | its own line of hand-built releases, not a commit of main | before the plan | 14 Nov 21:34 | none from main |
| ac99fa0bc45b2540 | `rc/20261114T211446Z-de3e1ec`; the cloud refused both control-plane servers after 3 minutes, so no workload ever ran | 14 Nov 22:19 | 15 Nov 02:04 | 0 |
| b82699b905faa56a | `rc/20261115T042424Z-4a0671c`; it could not finish by itself and was driven to the end of the hand-over chain with 13 hand changes | 15 Nov 04:53 | 15 Nov 15:25 | see the burndown |
| 9836870916c31984 | `rc/20261115T144352Z-67402a1`; installed from nothing with 0 hand changes: ready 17:05, end of the hand-over chain 18:55; updated in place through the release route since 16 Nov | 15 Nov 15:58 | 19 Nov 17:15 | see the burndown |
| 0d7b0dd5f63d11aa | `rc/20261119T151537Z-e4613c2` | 19 Nov 17:36 | 20 Nov 08:58 | see the burndown |
| aeb37ffdef31dc8b | `rc/20261120T073828Z-11731a9` | 20 Nov 09:20 | 20 Nov 14:00 | see the burndown |
| 72a6bdcff5c10209 | `rc/20261120T125546Z-19eb923` | 20 Nov 14:21 | 20 Nov 19:04 | see the burndown |
| f755e9946aff2cc1 | `rc/20261120T181443Z-b12cae1` | 20 Nov 19:51 | 20 Nov 23:55 | see the burndown |
| a830d17b0c7943cd | `rc/20261121T000707Z-9a080ac` | 21 Nov 00:40 | 21 Nov 09:06 | see the burndown |
| f0e5214e8367d994 | `rc/20261121T082107Z-da6a872` | 21 Nov 09:38 | 21 Nov 15:09 | see the burndown |
| 3f83959f21abc560 | `rc/20261121T141543Z-58e5874`; wiped on 23 Nov; its end is the time the cloud account was read empty | 21 Nov 15:38 | 23 Nov 12:55 | see the burndown |
| 68559ee4797d6861 | `rc/20261123T074334Z-e46c1d8`; updated in place to later candidates from 26 to 28 Nov | 23 Nov 13:22 | 28 Nov 20:30 | see the burndown |
| 4f3fb2986edc3756 | `rc/20261128T193956Z-2a14ae1` | 28 Nov 21:22 | 25 Dec 15:26 | see the burndown |
| 4b10ccdd24c7db45 | `rc/20261225T100929Z-af5559e`; did not finish by itself and was repaired forward by hand; its end is the time both clouds were listed after the wipe | 25 Dec 15:57 | 28 Dec 00:14 | see the burndown |
| 04ea188f689058b6 | `rc/20261227T195124Z-8c0ec89`; one region on each of two clouds; ready 04:09 with help by hand | 28 Dec 02:01 | 28 Dec 23:48 | see the burndown |
| 374e54bec77dc941 | `rc/20261229T072848Z-4214ad4`; one region on each of two clouds; its hand-over chain ended with help by hand | 29 Dec 11:12 | 30 Dec 07:45 | see the burndown |
| 08407f832a72a5a5 | `rc/20261231T092353Z-66235e9`; one region on each of two clouds; its create stopped at the first cloud and it was removed the same day | 31 Dec 12:49 | 31 Dec 20:23 | 0 |

Installations beside the environment (single sites; no figure of this page counts them):

| Installation | Runs | From (UTC) | To (UTC) |
|---|---|---|---|
| 6e2d2be9cf34aa20 | `rc/20261223T140607Z-5a6f7e9`; one region; two files of its first plan were placed by hand | 23 Dec 17:35 | running |
| d53d85d50a5e5936 | `rc/20261224T171655Z-16ab440`; trial site, thrown away | 24 Dec 21:11 | 25 Dec 00:55 |
| d0e9f885e2c8a30f | `rc/20261225T003637Z-39c389c`; trial site, thrown away | 25 Dec 02:51 | 25 Dec 07:11 |
| f412eeb8e93201b4 | `rc/20261225T100929Z-af5559e`; trial site, thrown away | 25 Dec 11:52 | 26 Dec 06:12 |

Every release candidate, with the time its cut was made and the time the environment ran it:

| Candidate | Cut (UTC) | On the environment (UTC) | What became of it |
|---|---|---|---|
| `rc/20261114T211446Z-de3e1ec` | 14 Nov 21:20 | not run there | fire 1 failed after 3 minutes |
| `rc/20261115T042424Z-4a0671c` | 15 Nov 04:30 | 15 Nov 04:53 to 15 Nov 15:25 | fire 2 finished only with 13 hand changes; it ran on hw307 until the wipe of 15 Nov |
| `rc/20261115T144352Z-67402a1` | 15 Nov 14:49 | 15 Nov 15:58 to 16 Nov 03:03 | fire 3 installed it with 0 hand changes; it ran on hw307 until delivery 1 of 16 Nov |
| `rc/20261116T021630Z-462365c` | 16 Nov 02:22 | 16 Nov 03:03 to 16 Nov 05:42 | delivered in place by delivery 1 |
| `rc/20261116T044806Z-d6692ff` | 16 Nov 04:54 | 16 Nov 05:42 to 18 Nov 14:31 | delivered by delivery 2 after one hand change; gate runs 6 to 15 ran on it |
| `rc/20261117T130020Z-0f04464` | 17 Nov 13:07 | not run there | refused at the stage by delivery 3 |
| `rc/20261117T154756Z-a35ca04` | 17 Nov 15:54 | not run there | refused at the stage by delivery 4, then failed at deliver in delivery 5 |
| `rc/20261118T104905Z-89d5c48` | 18 Nov 10:56 | not run there | failed at deliver in delivery 6 |
| `rc/20261118T135154Z-5aa3bd0` | 18 Nov 13:59 | 18 Nov 14:31 to 18 Nov 19:53 | delivered by delivery 7 with 0 hand changes; gate runs 16 to 18 ran on it |
| `rc/20261118T192901Z-d6173f6` | 18 Nov 19:36 | 18 Nov 19:53 to 19 Nov 06:30 | delivered by delivery 8 with 0 hand changes; gate runs 19 and 20 ran on it |
| `rc/20261119T053558Z-6972370` | 19 Nov 05:42 | 19 Nov 06:30 to 19 Nov 17:15 | delivered by delivery 9 with 2 hand changes; gate runs 21 and 22 ran on it |
| `rc/20261119T125842Z-774da0d` | 19 Nov 13:05 | not run there | refused by the route's dry run in delivery 10 |
| `rc/20261119T151537Z-e4613c2` | 19 Nov 15:22 | 19 Nov 17:36 to 20 Nov 08:58 | cut for the next fresh installation |
| `rc/20261120T020748Z-7b23e48` | 20 Nov 02:14 | not run there | no installation or gate run in the record names it |
| `rc/20261120T035333Z-69bae00` | 20 Nov 04:00 | not run there | no installation or gate run in the record names it |
| `rc/20261120T073828Z-11731a9` | 20 Nov 07:45 | 20 Nov 09:20 to 20 Nov 14:00 | installed fresh on 20 Nov |
| `rc/20261120T125546Z-19eb923` | 20 Nov 13:04 | 20 Nov 14:21 to 20 Nov 19:04 | installed fresh on 20 Nov |
| `rc/20261120T181443Z-b12cae1` | 20 Nov 18:23 | 20 Nov 19:51 to 20 Nov 23:55 | installed fresh on 20 Nov |
| `rc/20261121T000707Z-9a080ac` | 21 Nov 00:15 | 21 Nov 00:40 to 21 Nov 09:06 | installed fresh on 21 Nov |
| `rc/20261121T062850Z-aa568fc` | 21 Nov 06:37 | not run there | no installation or gate run in the record names it |
| `rc/20261121T082107Z-da6a872` | 21 Nov 08:28 | 21 Nov 09:38 to 21 Nov 15:09 | installed fresh on 21 Nov |
| `rc/20261121T141543Z-58e5874` | 21 Nov 14:24 | 21 Nov 15:38 to 23 Nov 12:55 | installed fresh on 21 Nov |
| `rc/20261123T074334Z-e46c1d8` | 23 Nov 07:51 | 23 Nov 13:22 to 28 Nov 20:30 | installed fresh on 23 Nov; from 26 Nov later candidates replaced it in place |
| `rc/20261124T125105Z-8f61001` | 24 Nov 12:59 | not run there | no installation or gate run in the record names it |
| `rc/20261125T164001Z-238cd7b` | 25 Nov 16:48 | not run there | no installation or gate run in the record names it |
| `rc/20261125T223208Z-6a1eef0` | 25 Nov 22:41 | not run there | no installation or gate run in the record names it |
| `rc/20261126T031455Z-1365551` | 26 Nov 03:23 | ran on installation 68559ee4797d6861 after an update in place; the time is not in the record | gate runs of 26 Nov were made on it |
| `rc/20261127T093133Z-dbae275` | 27 Nov 09:40 | not run there | no installation or gate run in the record names it |
| `rc/20261127T122255Z-566cd80` | 27 Nov 12:31 | ran on installation 68559ee4797d6861 after an update in place; the time is not in the record | gate runs of 27 Nov were made on it |
| `rc/20261127T164900Z-938186a` | 27 Nov 16:57 | ran on installation 68559ee4797d6861 after an update in place; the time is not in the record | gate runs of 27 Nov were made on it |
| `rc/20261128T004018Z-28dbbd4` | 28 Nov 00:49 | not run there | no installation or gate run in the record names it |
| `rc/20261128T111058Z-e9c89fc` | 28 Nov 11:19 | ran on installation 68559ee4797d6861 after an update in place; the time is not in the record | gate runs of 28 Nov were made on it |
| `rc/20261128T143131Z-5aa9ca3` | 28 Nov 14:40 | ran on installation 68559ee4797d6861 after an update in place; the time is not in the record | gate runs of 28 Nov were made on it |
| `rc/20261128T193956Z-2a14ae1` | 28 Nov 19:48 | 28 Nov 21:22 to 25 Dec 15:26 | delivered in place on 28 Nov, then installed fresh the same evening |
| `rc/20261223T140607Z-5a6f7e9` | 23 Dec 15:45 | not run there | installed as a single site on 23 Dec |
| `rc/20261224T171655Z-16ab440` | 24 Dec 18:33 | not run there | installed as a trial site on 24 Dec |
| `rc/20261225T003637Z-39c389c` | 25 Dec 01:56 | not run there | installed as a trial site on 25 Dec |
| `rc/20261225T100929Z-af5559e` | 25 Dec 10:51 | 25 Dec 15:57 to 28 Dec 00:14 | cut 25 Dec |
| `rc/20261226T041108Z-ba02f55` | 26 Dec 05:28 | not run there | cut 26 Dec, not signed |
| `rc/20261227T195124Z-8c0ec89` | 27 Dec 20:53 | 28 Dec 02:01 to 28 Dec 23:48 | installed fresh on 28 Dec; the time is that of its commit, the end of its cut was not found |
| `rc/20261229T072848Z-4214ad4` | 29 Dec 09:05 | 29 Dec 11:12 to 30 Dec 07:45 | installed fresh on 29 Dec; the cut time is good to a few minutes |
| `rc/20261231T092353Z-66235e9` | 31 Dec 10:42 | 31 Dec 12:49 to 31 Dec 20:23 | installed fresh on 31 Dec; the create stopped and it was removed the same day |

| Task | Defect on this installation | Repair on main |
|---|---|---|

</details>

## Right now

Measured from GitHub at 09:33 UTC on 2 January 2027. This block is rebuilt automatically every 30 minutes.

| | |
|---|---|
| **Overall completion** | **94.6%** of the tasks are merged (1716 of 1814). By effort that is 94.4% (1264 of 1339 agent-hours). Proven on a live environment: 0 tasks validated by the gate tool's verdict (the gate runs it rests on are named at the top of this page); 4 were seen working on the installation wiped on 14 November. |
| **Estimated time still needed** | About **22 running hours** until every task is merged (about 22 hours if the agents run day and night). About **72 running hours** until every task is also proven on an environment. Agent effort still to spend: about 75 agent-hours. |
| How the estimate is made | Merged: 99 tasks are left; the last 12 hours merged 4.7 tasks an hour, lab results not counted, which gives 21 hours; the longest row of tasks that must follow one another is 11 long, at about 2 hours each, which gives 22 hours; the larger number is shown. Proven: the plan's simulation of six agents with an update of the environment every 4 hours and a fresh install every 24. Both move as the work goes; a stop or an interruption adds to them. |
| **Tokens used so far** | **18.7 billion** tokens, nearly all of them since 11 November: 0.4 billion to design the plan and 18.2 billion to carry it out so far. Of the total, 17.7 billion are re-reads of text the models had already read once, which is the cheap kind; 820 million are text read for the first time and 104 million are text the models wrote. By model: Opus 5.5 9.8 billion, Fable 5.2 8.8 billion. At the published pay-as-you-go prices these tokens would cost about $10,600. |
| **Tokens still expected** | About **1 billion** more until every task is merged, which makes about 20 billion in all; 95% of that is spent. Basis: carrying out the plan has used 14 million tokens for each agent-hour of merged work, and 75 agent-hours are left. Proving the tasks on an environment comes on top; too few are proven to measure it. |
| **Accounts needed on the $200 plan** | The account in use now (plan Max 20x) has spent **16%** of this week's allowance, 137 hours into the week (the week runs from 27 Dec 17:00 to 3 Jan 17:00 UTC). Over the last 2.0 hours the usage meter rose by 12 points. At that rise this account's allowance is used up around **2 Jan 23:00 UTC**, 17 hours before it is filled again. Paid extra usage is switched off on the account, so the agents stop there unless another account is logged in. Holding that rise for a whole week would take **11 accounts**; measured from the tokens of the last 24 hours it is 0.3. The two do not agree: the tokens counted on this machine explain about 32% of the meter's rise in those hours. Either the account is also used from somewhere this machine cannot see, or the meter weighs this kind of work more heavily than its first two days suggested. The meter decides when the work stops. The work still to merge needs about 3.9 weekly allowances by the token measure. |
| How the tokens and the allowance are measured | Tokens are counted from the transcripts on the build machine, each model call once, for every agent of this work. Anthropic states no token figure for the plan, so the share of the weekly allowance that is used is read from the account's own usage meter every 30 minutes and set against the tokens counted in the same hours; by that measure one weekly allowance is about 0 billion tokens of this mix. The meter counts Fable and Opus differently, so each is weighed on its own. The pace is taken from the meter itself once it has been read for an hour (the oldest reading of the last six hours); until then from the tokens. Every session on the account counts, also work that is not this plan. |
| Tasks merged to the main branch | **1716 of 1814** |
| Tasks with a written ticket | 1060 |
| Being worked on by an agent now | ACC-205, AIP-293 ([#11156](https://github.com/openova-io/openova/pull/11156)), CLD-147, CLD-184, CLD-184-on-todays-main, CLD-201, CLD-202, CLD-203, CLD-204, CLD-212 ([#11116](https://github.com/openova-io/openova/pull/11116)), CLD-212-on-todays-main, CMP-154, CTL-178 ([#9660](https://github.com/openova-io/openova/pull/9660)), CTL-202, CTL-209 ([#11079](https://github.com/openova-io/openova/pull/11079)), CTL-212 ([#11089](https://github.com/openova-io/openova/pull/11089)), CTL-213 ([#11084](https://github.com/openova-io/openova/pull/11084)), CTL-224, CTL-264 ([#11112](https://github.com/openova-io/openova/pull/11112)), CTL-651 ([#11616](https://github.com/openova-io/openova/pull/11616)), CTL-821, CTL-821-publish-refuses-a-chart-archive-it-would-drop, FND-071, FND-107, FND-192, FND-601, FND-602, FND-602-1jan-markers-of-11-merged-tasks, FND-602-27g-markers, FND-602-27i-markers, FND-602-27j-markers, FND-602-31a-marker-net-632, FND-602-31b-markers-bss-623-svc-612, FND-602-the-marker-of-the-progress-page-task, FND-602-the-marker-of-the-valkey-card-task ([#12095](https://github.com/openova-io/openova/pull/12095)), FND-602-the-marker-of-the-valkey-catalog-item, FND-656, FND-665, FND-900, INF-515, INF-520, INF-540 ([#11072](https://github.com/openova-io/openova/pull/11072)), INF-635, INF-638 ([#11842](https://github.com/openova-io/openova/pull/11842)), INF-910, MIG-123, MIG-180, NET-055, NET-166 ([#11133](https://github.com/openova-io/openova/pull/11133)), NET-329, NET-332, PRD-800, PRD-801-the-catalog-item-of-the-first-product, PRD-803-the-catalog-item-of-the-second-product, PRD-804-the-catalog-item-of-the-third-product, PRD-806, SEC-127, SEC-215, SEC-263, SEC-330, SEC-346-the-cut-signs-a-product-image-given-by-digest, SOV-265 ([#11033](https://github.com/openova-io/openova/pull/11033)), SOV-338, SOV-650, SOV-651, SOV-820, SOV-940 ([#11076](https://github.com/openova-io/openova/pull/11076)), SVC-350, SVC-365, SVC-366 ([#11509](https://github.com/openova-io/openova/pull/11509)), SVC-370-a-register-for-charts-that-another-repository-builds, SVC-371, SVC-373 ([#11505](https://github.com/openova-io/openova/pull/11505)) |
| Lab-test results waiting to merge | none |
| Lab tests started, each on its own branch in CI | 34: ACC-020, ACC-030, ACC-201, ACC-221, AIP-010, AIP-020, AIP-030, CLD-050, CLD-055, CMP-S1, CMP-S2, CMP-S3, CMP-S4, CMP-S5, CMP-S6, CTL-050, CTL-055, INF-030, MIG-020, MIG-050, NET-270, PRD-040, PRD-060, PRD-070, PRD-080, SEC-130, SEC-140, SEC-280, SEC-335, SOV-060, SOV-722, SVC-120, SVC-210, SVC-340 |
| Merged per day | 2026-11-12: 8, 2026-11-13: 159, 2026-11-14: 79, 2026-11-15: 40, 2026-11-16: 23, 2026-11-17: 26, 2026-11-18: 34, 2026-11-19: 55, 2026-11-20: 40, 2026-11-21: 17, 2026-11-22: 4, 2026-11-23: 3, 2026-11-24: 33, 2026-11-25: 12, 2026-11-26: 14, 2026-11-27: 36, 2026-11-28: 27, 2026-11-29: 30, 2026-11-30: 38, 2026-12-01: 21, 2026-12-02: 10, 2026-12-03: 13, 2026-12-04: 31, 2026-12-05: 22, 2026-12-06: 32, 2026-12-07: 22, 2026-12-08: 4, 2026-12-09: 5, 2026-12-10: 18, 2026-12-11: 18, 2026-12-12: 17, 2026-12-13: 24, 2026-12-14: 33, 2026-12-15: 10, 2026-12-16: 8, 2026-12-17: 28, 2026-12-18: 29, 2026-12-19: 10, 2026-12-20: 11, 2026-12-21: 5, 2026-12-23: 10, 2026-12-24: 42, 2026-12-25: 31, 2026-12-26: 29, 2026-12-27: 37, 2026-12-28: 66, 2026-12-29: 12, 2026-12-30: 75, 2026-12-31: 147, 2027-01-01: 172, 2027-01-02: 46 |
| Proven on the live environment hw307 | **0** validated by the gate tool's verdict. Nothing that needs the running environment counts as tested: the last two gate runs in a row, [46208661784](https://github.com/openova-io/openova/actions/runs/46208661784) and [46222296673](https://github.com/openova-io/openova/actions/runs/46222296673), are 34 days old (the limit is 14 days) and both ended FAIL. 4 were seen working in a browser on the installation wiped on 14 Nov 21:34 UTC: BSS-035, NET-041, NET-070, NET-072. Since that wipe hw307 is installed from release candidates cut from main and updated in place through the release route; its last installation ran `rc/20261231T092353Z-66235e9` until 31 Dec 20:23 UTC, and nothing is deployed now. |
| Milestone: replacement mothership on Hetzner (SOV-920) | **Done.** The replacement mothership is provisioned and proven. |
| Board with every task as a card | [github.com/orgs/openova-io/projects/2](https://github.com/orgs/openova-io/projects/2) |

### Burndown in story points

The burndown is the first chart at the top of this page: the points not yet merged, not yet deployed and not yet validated, each going down to zero, with the scope, the ideal line and the projection.

A story point is fixed per task by its size in the plan: XS 1, S 2, M 5, L 8, anything larger 13. The plan has these sizes today: XS, S, M. Speed does not change a task's points; a dropped task counts zero.

| | |
|---|---|
| **Work left** | **318 points**. Not yet merged, of 5,422 points in the plan; 5,104 merged. |
| **Tasks not yet merged** | **99**. Of 1,814 tasks in the plan; 1,715 merged. |
| **Scope growth** | **+119% in 51 days**. +2,942 points since the start, from 2,480 to 5,422; 1020 tasks added, +2,704 points; 47 dropped, -125 points; 153 open tasks re-sized, +363 points; 72 rises of 10 points or more are marked on the chart; 18 merged tasks were re-sized later and keep their merge points, 30 fewer than their sizes today. |
| **Not yet validated on the environment** | **5,422 points**. 1,814 tasks, deployed meaning in the commit the environment runs (candidate rc/20261231T092353Z-66235e9), measured at 2 Jan 09:33 UTC; not merged: 99 tasks, 318 points; merged, not deployed: 1715 tasks, 5,104 points; deployed, not validated: 0 tasks, 0 points; validated: 0 tasks. |
| **Projected end** | **3 Jan**. At the velocity of the last 72 hours, if the scope stops growing; planned end: 19 Nov 05:02 UTC. |
| **Velocity, last 3 days** | **373 points a day**. 1,120 points (415 tasks) merged in the last 72 hours. |
| **Velocity needed** | **not measured**. The plan's end date is less than a day away or has passed, so no pace reaches it. |
| **Not yet merged, by size** | **12 XS, 43 S, 44 M**. XS: 12 tasks, 12 points; S: 43 tasks, 86 points; M: 44 tasks, 220 points. |

| Day (UTC) | Scope, points | Work left, points | Ideal, points | Tasks merged | Points merged | Tasks added | Scope change, points |
|---|---:|---:|---:|---:|---:|---:|---:|
| Start, 12 Nov 14:02 | 2,480 | 2,480 | 2,480 |  |  |  |  |
| 12 Nov, from 14:02 | 2,524 | 2,415 | 2,325 | 51 | 109 | 7 | +44 |
| 13 Nov | 2,643 | 2,172 | 1,950 | 130 | 362 | 36 | +119 |
| 14 Nov | 2,788 | 2,077 | 1,576 | 97 | 240 | 53 | +145 |
| 15 Nov | 2,816 | 2,068 | 1,202 | 8 | 37 | 17 | +28 |
| 16 Nov | 2,823 | 2,021 | 827 | 25 | 54 | 0 | +7 |
| 17 Nov | 2,826 | 1,961 | 453 | 24 | 63 | 0 | +3 |
| 18 Nov | 2,876 | 1,871 | 79 | 52 | 140 | 18 | +50 |
| 19 Nov | 2,892 | 1,739 | 0 | 50 | 148 | 13 | +16 |
| 20 Nov | 2,983 | 1,716 | 0 | 33 | 114 | 20 | +91 |
| 21 Nov | 3,008 | 1,709 | 0 | 10 | 32 | 8 | +25 |
| 22 Nov | 3,013 | 1,702 | 0 | 3 | 12 | 1 | +5 |
| 23 Nov | 3,013 | 1,681 | 0 | 6 | 21 | 0 | +0 |
| 24 Nov | 3,034 | 1,609 | 0 | 30 | 93 | 6 | +21 |
| 25 Nov | 3,056 | 1,575 | 0 | 17 | 56 | 8 | +22 |
| 26 Nov | 3,089 | 1,554 | 0 | 19 | 54 | 17 | +33 |
| 27 Nov | 3,198 | 1,548 | 0 | 39 | 115 | 39 | +109 |
| 28 Nov | 3,208 | 1,512 | 0 | 18 | 46 | 5 | +10 |
| 29 Nov | 3,230 | 1,442 | 0 | 32 | 92 | 7 | +22 |
| 30 Nov | 3,257 | 1,337 | 0 | 41 | 132 | 2 | +27 |
| 1 Dec | 3,268 | 1,303 | 0 | 11 | 45 | 1 | +11 |
| 2 Dec | 3,293 | 1,284 | 0 | 10 | 44 | 4 | +25 |
| 3 Dec | 3,340 | 1,207 | 0 | 26 | 124 | 4 | +47 |
| 4 Dec | 3,376 | 1,128 | 0 | 28 | 115 | 1 | +36 |
| 5 Dec | 3,391 | 1,062 | 0 | 19 | 81 | 0 | +15 |
| 6 Dec | 3,438 | 972 | 0 | 31 | 137 | 0 | +47 |
| 7 Dec | 3,445 | 901 | 0 | 20 | 78 | 0 | +7 |
| 8 Dec | 3,445 | 901 | 0 | 0 | 0 | 0 | +0 |
| 9 Dec | 3,451 | 840 | 0 | 14 | 67 | 0 | +6 |
| 10 Dec | 3,451 | 777 | 0 | 15 | 63 | 0 | +0 |
| 11 Dec | 3,454 | 725 | 0 | 16 | 55 | 0 | +3 |
| 12 Dec | 3,457 | 673 | 0 | 14 | 55 | 0 | +3 |
| 13 Dec | 3,457 | 531 | 0 | 40 | 142 | 0 | +0 |
| 14 Dec | 3,457 | 435 | 0 | 24 | 96 | 0 | +0 |
| 15 Dec | 3,457 | 431 | 0 | 2 | 4 | 0 | +0 |
| 16 Dec | 3,457 | 381 | 0 | 16 | 50 | 0 | +0 |
| 17 Dec | 3,455 | 265 | 0 | 33 | 114 | 0 | -2 |
| 18 Dec | 3,461 | 188 | 0 | 22 | 83 | 0 | +6 |
| 19 Dec | 3,466 | 157 | 0 | 9 | 36 | 0 | +5 |
| 20 Dec | 3,466 | 131 | 0 | 7 | 26 | 0 | +0 |
| 21 Dec | 3,466 | 123 | 0 | 3 | 8 | 0 | +0 |
| 22 Dec | 3,446 | 98 | 0 | 1 | 5 | 1 | -20 |
| 23 Dec | 3,446 | 76 | 0 | 9 | 29 | 0 | +0 |
| 24 Dec | 3,495 | 125 | 0 | 42 | 125 | 20 | +49 |
| 25 Dec | 3,495 | 125 | 0 | 31 | 102 | 0 | +0 |
| 26 Dec | 3,857 | 195 | 0 | 29 | 58 | 137 | +362 |
| 27 Dec | 4,298 | 554 | 0 | 38 | 82 | 186 | +441 |
| 28 Dec | 4,807 | 914 | 0 | 65 | 149 | 197 | +509 |
| 29 Dec | 4,879 | 953 | 0 | 12 | 33 | 25 | +72 |
| 30 Dec | 5,001 | 903 | 0 | 75 | 175 | 45 | +122 |
| 31 Dec | 5,422 | 961 | 0 | 146 | 360 | 142 | +421 |
| 1 Jan | 5,422 | 445 | 0 | 178 | 516 | 0 | +0 |
| 2 Jan, to 09:33 | 5,422 | 318 | 0 | 44 | 127 | 0 | +0 |

<details><summary>Rises of the scope by 10 points or more: 72 (the dots on the grey line)</summary>

| Time (UTC) | Scope change, points | Tasks added | Points from added tasks | Tasks re-sized | Points from re-sizes | Tasks dropped | Scope after, points |
|---|---:|---:|---:|---:|---:|---:|---:|
| 12 Nov 16:48 | +32 | 7 | +29 | 1 | +3 | 0 | 2,512 |
| 13 Nov 01:49 | +14 | 0 | +0 | 6 | +14 | 0 | 2,538 |
| 13 Nov 12:01 | +18 | 6 | +18 | 0 | +0 | 0 | 2,566 |
| 13 Nov 12:31 | +28 | 14 | +27 | 1 | +1 | 0 | 2,594 |
| 13 Nov 18:11 | +11 | 4 | +11 | 0 | +0 | 0 | 2,621 |
| 13 Nov 20:14 | +19 | 6 | +18 | 1 | +1 | 0 | 2,643 |
| 14 Nov 11:24 | +13 | 3 | +12 | 1 | +1 | 0 | 2,672 |
| 14 Nov 11:56 | +13 | 7 | +13 | 0 | +0 | 0 | 2,685 |
| 14 Nov 13:56 | +46 | 14 | +41 | 3 | +5 | 0 | 2,733 |
| 14 Nov 17:49 | +10 | 4 | +10 | 0 | +0 | 0 | 2,759 |
| 14 Nov 20:54 | +18 | 6 | +18 | 0 | +0 | 0 | 2,781 |
| 15 Nov 01:54 | +11 | 6 | +11 | 0 | +0 | 0 | 2,799 |
| 15 Nov 08:08 | +17 | 11 | +19 | 0 | +0 | 1 | 2,816 |
| 18 Nov 06:50 | +14 | 7 | +14 | 0 | +0 | 0 | 2,840 |
| 18 Nov 21:34 | +10 | 2 | +10 | 0 | +0 | 0 | 2,870 |
| 19 Nov 13:08 | +24 | 9 | +24 | 0 | +0 | 0 | 2,905 |
| 20 Nov 02:52 | +22 | 5 | +19 | 1 | +3 | 0 | 2,914 |
| 20 Nov 14:22 | +10 | 2 | +10 | 0 | +0 | 0 | 2,953 |
| 20 Nov 17:56 | +12 | 3 | +12 | 0 | +0 | 0 | 2,965 |
| 20 Nov 18:27 | +16 | 5 | +16 | 0 | +0 | 0 | 2,981 |
| 21 Nov 03:47 | +11 | 4 | +11 | 0 | +0 | 0 | 2,998 |
| 21 Nov 07:09 | +10 | 2 | +10 | 0 | +0 | 0 | 3,008 |
| 24 Nov 05:31 | +11 | 3 | +11 | 0 | +0 | 0 | 3,024 |
| 25 Nov 10:26 | +11 | 5 | +11 | 0 | +0 | 0 | 3,045 |
| 26 Nov 11:14 | +12 | 5 | +16 | 0 | +0 | 3 | 3,068 |
| 26 Nov 12:42 | +11 | 6 | +11 | 0 | +0 | 0 | 3,079 |
| 26 Nov 22:57 | +10 | 6 | +10 | 0 | +0 | 0 | 3,089 |
| 27 Nov 03:23 | +14 | 4 | +14 | 0 | +0 | 0 | 3,103 |
| 27 Nov 07:30 | +11 | 4 | +11 | 0 | +0 | 0 | 3,132 |
| 27 Nov 16:47 | +11 | 4 | +11 | 0 | +0 | 0 | 3,174 |
| 27 Nov 21:43 | +12 | 7 | +12 | 0 | +0 | 0 | 3,198 |
| 29 Nov 05:28 | +15 | 3 | +15 | 0 | +0 | 0 | 3,232 |
| 2 Dec 01:29 | +15 | 3 | +15 | 0 | +0 | 0 | 3,283 |
| 3 Dec 08:29 | +29 | 4 | +17 | 4 | +12 | 0 | 3,322 |
| 24 Dec 08:34 | +49 | 20 | +49 | 0 | +0 | 0 | 3,495 |
| 26 Dec 08:27 | +277 | 94 | +277 | 0 | +0 | 0 | 3,772 |
| 26 Dec 09:27 | +20 | 11 | +20 | 0 | +0 | 0 | 3,792 |
| 26 Dec 10:42 | +12 | 5 | +13 | 1 | -1 | 0 | 3,813 |
| 26 Dec 12:26 | +38 | 20 | +38 | 0 | +0 | 0 | 3,851 |
| 27 Dec 05:52 | +14 | 9 | +14 | 0 | +0 | 0 | 3,871 |
| 27 Dec 06:48 | +29 | 15 | +29 | 0 | +0 | 0 | 3,904 |
| 27 Dec 08:03 | +49 | 20 | +46 | 1 | +3 | 0 | 3,953 |
| 27 Dec 09:02 | +20 | 7 | +20 | 0 | +0 | 0 | 3,973 |
| 27 Dec 14:30 | +20 | 9 | +20 | 0 | +0 | 0 | 3,993 |
| 27 Dec 15:02 | +41 | 16 | +37 | 2 | +4 | 0 | 4,034 |
| 27 Dec 19:06 | +92 | 44 | +92 | 0 | +0 | 0 | 4,126 |
| 27 Dec 21:26 | +37 | 19 | +37 | 0 | +0 | 0 | 4,163 |
| 27 Dec 23:18 | +54 | 21 | +61 | 0 | +0 | 2 | 4,217 |
| 27 Dec 23:41 | +81 | 24 | +80 | 1 | +1 | 0 | 4,298 |
| 28 Dec 02:43 | +122 | 46 | +122 | 0 | +0 | 0 | 4,420 |
| 28 Dec 03:32 | +39 | 22 | +39 | 0 | +0 | 0 | 4,459 |
| 28 Dec 04:29 | +50 | 24 | +50 | 0 | +0 | 0 | 4,509 |
| 28 Dec 06:44 | +59 | 23 | +59 | 0 | +0 | 0 | 4,568 |
| 28 Dec 09:23 | +65 | 26 | +65 | 0 | +0 | 0 | 4,633 |
| 28 Dec 14:06 | +52 | 14 | +52 | 0 | +0 | 0 | 4,685 |
| 28 Dec 15:37 | +50 | 16 | +50 | 0 | +0 | 0 | 4,735 |
| 28 Dec 21:02 | +72 | 26 | +72 | 0 | +0 | 0 | 4,807 |
| 29 Dec 02:18 | +11 | 4 | +11 | 0 | +0 | 0 | 4,818 |
| 29 Dec 15:21 | +17 | 4 | +17 | 0 | +0 | 0 | 4,844 |
| 29 Dec 20:45 | +13 | 5 | +13 | 0 | +0 | 0 | 4,862 |
| 29 Dec 23:25 | +17 | 4 | +17 | 0 | +0 | 0 | 4,879 |
| 30 Dec 02:11 | +17 | 6 | +17 | 0 | +0 | 0 | 4,904 |
| 30 Dec 03:01 | +25 | 5 | +25 | 0 | +0 | 0 | 4,929 |
| 30 Dec 04:01 | +12 | 3 | +12 | 0 | +0 | 0 | 4,941 |
| 30 Dec 05:13 | +18 | 7 | +18 | 0 | +0 | 0 | 4,959 |
| 30 Dec 11:49 | +49 | 13 | +49 | 0 | +0 | 0 | 4,986 |
| 30 Dec 21:42 | +11 | 3 | +11 | 0 | +0 | 0 | 5,001 |
| 31 Dec 03:35 | +79 | 22 | +79 | 0 | +0 | 0 | 5,080 |
| 31 Dec 15:13 | +75 | 33 | +68 | 3 | +9 | 1 | 5,181 |
| 31 Dec 16:00 | +30 | 11 | +30 | 0 | +0 | 0 | 5,211 |
| 31 Dec 17:07 | +102 | 32 | +102 | 0 | +0 | 0 | 5,313 |
| 31 Dec 19:02 | +109 | 31 | +91 | 6 | +18 | 0 | 5,422 |

</details>

### Velocity: story points merged per day

![Velocity: story points merged per day, the 3-day average; below it, the tokens spent on plan work per day and the tokens per story point merged](dashboard/velocity.svg)

Tokens are counted from the transcripts on the build host, every model call once, cache reads included; merges can follow the spend by a day.

| Day (UTC) | Hours counted | Tasks merged | Points merged | Tokens (billion) | Model calls | Tokens per task (million) | Tokens per point (million) |
|---|---:|---:|---:|---:|---:|---:|---:|
| 12 Nov, from 14:02 | 10 | 51 | 109 | 4.491 | 21,555 | 88.1 | 41.2 |
| 13 Nov | 24 | 130 | 362 | 6.866 | 31,640 | 52.8 | 19.0 |
| 14 Nov | 24 | 97 | 240 | 8.629 | 40,108 | 89.0 | 36.0 |
| 15 Nov | 24 | 8 | 37 | 2.562 | 7,563 | 320.2 | 69.2 |
| 16 Nov | 24 | 25 | 54 | 1.975 | 9,371 | 79.0 | 36.6 |
| 17 Nov | 24 | 24 | 63 | 1.349 | 7,067 | 56.2 | 21.4 |
| 18 Nov | 24 | 52 | 140 | 2.687 | 12,891 | 51.7 | 19.2 |
| 19 Nov | 24 | 50 | 148 | 3.486 | 16,813 | 69.7 | 23.6 |
| 20 Nov | 24 | 33 | 114 | 4.032 | 17,871 | 122.2 | 35.4 |
| 21 Nov | 24 | 10 | 32 | 1.903 | 7,571 | 190.3 | 59.5 |
| 22 Nov | 24 | 3 | 12 | 2.332 | 12,292 | 777.2 | 194.3 |
| 23 Nov | 24 | 6 | 21 | 0.976 | 6,676 | 162.6 | 46.5 |
| 24 Nov | 24 | 30 | 93 | 1.682 | 9,297 | 56.1 | 18.1 |
| 25 Nov | 24 | 17 | 56 | 1.145 | 6,163 | 67.3 | 20.4 |
| 26 Nov | 24 | 19 | 54 | 1.198 | 6,176 | 63.1 | 22.2 |
| 27 Nov | 24 | 39 | 115 | 2.764 | 14,152 | 70.9 | 24.0 |
| 28 Nov | 24 | 18 | 46 | 1.516 | 8,325 | 84.2 | 32.9 |
| 29 Nov | 24 | 32 | 92 | 3.221 | 15,626 | 100.7 | 35.0 |
| 30 Nov | 24 | 41 | 132 | 3.929 | 18,144 | 95.8 | 29.8 |
| 1 Dec | 24 | 11 | 45 | 1.285 | 5,710 | 116.8 | 28.6 |
| 2 Dec | 24 | 10 | 44 | 2.633 | 11,499 | 263.3 | 59.8 |
| 3 Dec | 24 | 26 | 124 | 3.348 | 14,195 | 128.8 | 27.0 |
| 4 Dec | 24 | 28 | 115 | 5.952 | 22,658 | 212.6 | 51.8 |
| 5 Dec | 24 | 19 | 81 | 3.367 | 11,238 | 177.2 | 41.6 |
| 6 Dec | 24 | 31 | 137 | 4.090 | 27,877 | 131.9 | 29.9 |
| 7 Dec | 24 | 20 | 78 | 3.748 | 34,188 | 187.4 | 48.1 |
| 8 Dec | 24 | 0 | 0 | 0.006 | 8 | none merged | none merged |
| 9 Dec | 24 | 14 | 67 | 2.510 | 27,212 | 179.3 | 37.5 |
| 10 Dec | 24 | 15 | 63 | 2.003 | 21,074 | 133.5 | 31.8 |
| 11 Dec | 24 | 16 | 55 | 2.189 | 22,936 | 136.8 | 39.8 |
| 12 Dec | 24 | 14 | 55 | 1.889 | 19,404 | 135.0 | 34.4 |
| 13 Dec | 24 | 40 | 142 | 2.930 | 29,635 | 73.3 | 20.6 |
| 14 Dec | 24 | 24 | 96 | 2.562 | 26,478 | 106.8 | 26.7 |
| 15 Dec | 24 | 2 | 4 | 0.290 | 2,049 | 145.2 | 72.6 |
| 16 Dec | 24 | 16 | 50 | 3.082 | 33,343 | 192.6 | 61.6 |
| 17 Dec | 24 | 33 | 114 | 4.012 | 40,900 | 121.6 | 35.2 |
| 18 Dec | 24 | 22 | 83 | 2.004 | 20,009 | 91.1 | 24.1 |
| 19 Dec | 24 | 9 | 36 | 2.230 | 21,475 | 247.8 | 62.0 |
| 20 Dec | 24 | 7 | 26 | 2.030 | 14,777 | 290.0 | 78.1 |
| 21 Dec | 24 | 3 | 8 | 1.631 | 16,015 | 543.7 | 203.9 |
| 22 Dec | 24 | 1 | 5 | 1.491 | 14,604 | 1,490.8 | 298.2 |
| 23 Dec | 24 | 9 | 29 | 0.003 | 13 | 0.3 | 0.1 |
| 24 Dec | 24 | 42 | 125 | 0.000 | 0 | 0.0 | 0.0 |
| 25 Dec | 24 | 31 | 102 | 0.000 | 0 | 0.0 | 0.0 |
| 26 Dec | 24 | 29 | 58 | 0.000 | 0 | 0.0 | 0.0 |
| 27 Dec | 24 | 38 | 82 | 0.000 | 0 | 0.0 | 0.0 |
| 28 Dec | 24 | 65 | 149 | 0.000 | 0 | 0.0 | 0.0 |
| 29 Dec | 24 | 12 | 33 | 0.000 | 0 | 0.0 | 0.0 |
| 30 Dec | 24 | 75 | 175 | 0.000 | 0 | 0.0 | 0.0 |
| 31 Dec | 24 | 146 | 360 | 0.000 | 0 | 0.0 | 0.0 |
| 1 Jan | 24 | 178 | 516 | 0.000 | 0 | 0.0 | 0.0 |
| 2 Jan, so far | 10 | 44 | 127 | 0.000 | 0 | 0.0 | 0.0 |
| Average of the last 72 hours | 72 | 415 | 373 a day |  |  |  |  |
| Needed from now to the plan's end | 0 |  | not measured |  |  |  |  |

How it is measured. Scope is the published plan on main as it stood at each of its 1420 commits so far, the last at 1 Jan 22:56 UTC. It is exact at every commit; a change between two commits shows at the next one, so other figures on this page that read the plan in between can differ by a task or two. Merged means the task's done marker is on the main branch. The time is that of the merge that added it, or of the merge commit the marker itself names. A merged task keeps the points it merged with. Remaining is scope minus merged at every moment, so remaining can only rise when the scope grows. The ideal line runs from the scope at the start (12 Nov 14:02 UTC) to zero at the plan's end (19 Nov 05:02 UTC). That end comes from the schedule model of the first plan, as before. Days are UTC days. The first and the last day are part days. Tokens are summed per whole UTC day, so the first day's tokens include its hours before the plan's start.

### On the environment: deployed and validated

Read from git and the gate records on main at 09:33 UTC. A task counts as deployed when its merge commit is in the commit the environment runs (nothing now: `rc/20261231T092353Z-66235e9` was wiped at 31 Dec 20:23 UTC), and as validated when the gate tool's verdict calls every check it delivers green, on a pair of gate runs made while the environment ran a candidate that holds it (a check that needs no environment counts once it is green). The reader of the clusters below last ran at 09:31 UTC on 2 January.

| | Tasks |
|---|---|
| Merged tasks | 1715 |
| **Deployed**: in the commit the environment runs, not yet tested | **0** |
| — of the merged, proven on a running environment (a test or a browser) | 1072 |
| — of the merged, proven only by a fresh installation | 305 |
| **Validated**: its own checks passed | **0** |
| **In a release that passed twice**, with no hand change: these, and the tasks with no test of their own | **0** |
| Merged after the commit the environment runs, **not deployed** | **1715** |

| Release to the installation wiped on 14 Nov 21:34 UTC | When | Running now (checked) | Tasks it carried | Seen working there, before the wipe | Evidence |
|---|---|---|---|---|---|
| hw307-ns.1 (umbrella 1.4.1906-hw307.23-ns.1) | 2026-11-13 05:10 | region a: not read, region b: not read | SVC-030, NET-041, NET-070, NET-072, SOV-030, SOV-220, BSS-035 | NET-041, NET-070, NET-072, BSS-035 | [record](screenshots/north-star/README.md) |

| Region | Releases ready | Switched off on purpose | Not ready | Umbrella chart | Images running |
|---|---|---|---|---|---|
| a | not read | | | | |
| b | not read | | | | |

Not deployed (1715): ACC-010, ACC-020, ACC-030, ACC-040, ACC-050, ACC-060, ACC-101, ACC-102, ACC-103, ACC-104, ACC-105, ACC-106, ACC-107, ACC-108, ACC-109, ACC-111, ACC-112, ACC-113, ACC-114, ACC-121, ACC-122, ACC-123, ACC-131, ACC-132, ACC-133, ACC-140, ACC-201, ACC-202, ACC-203, ACC-204, ACC-205, ACC-211, ACC-212, ACC-213, ACC-221, ACC-222, ACC-230, ACC-240, ACC-245, ACC-250, ACC-260, ACC-601, ACC-602, ACC-603, ACC-604, ACC-605, ACC-606, ACC-607, ACC-608, ACC-609, ACC-610, ACC-611, ACC-612, ACC-613, ACC-614, ACC-615, ACC-616, ACC-617, ACC-618, ACC-619, ACC-620, ACC-621, ACC-622, ACC-623, ACC-625, ACC-626, ACC-627, ACC-628, ACC-629, ACC-630, ACC-631, ACC-632, ACC-633, ACC-634, ACC-635, ACC-636, ACC-637, ACC-638, ACC-639, ACC-640, ACC-641, ACC-642, ACC-643, ACC-644, ACC-645, ACC-646, ACC-647, ACC-648, ACC-649, ACC-650, ACC-651, ACC-652, ACC-653, ACC-654, ACC-655, ACC-657, ACC-658, ACC-659, ACC-660, ACC-661, ACC-662, ACC-663, ACC-664, ACC-665, ACC-667, ACC-669, ACC-670, AIP-010, AIP-020, AIP-030, AIP-031, AIP-040, AIP-041, AIP-042, AIP-050, AIP-060, AIP-070, AIP-101, AIP-102, AIP-103, AIP-104, AIP-105, AIP-106, AIP-107, AIP-108, AIP-109, AIP-111, AIP-112, AIP-113, AIP-114, AIP-115, AIP-116, AIP-120, AIP-130, AIP-131, AIP-135, AIP-140, AIP-141, AIP-145, AIP-150, AIP-151, AIP-152, AIP-153, AIP-154, AIP-155, AIP-156, AIP-157, AIP-158, AIP-159, AIP-160, AIP-170, AIP-171, AIP-181, AIP-182, AIP-183, AIP-184, AIP-185, AIP-190, AIP-201, AIP-202, AIP-203, AIP-204, AIP-221, AIP-222, AIP-223, AIP-224, AIP-225, AIP-226, AIP-227, AIP-228, AIP-229, AIP-241, AIP-242, AIP-243, AIP-244, AIP-245, AIP-250, AIP-270, AIP-275, AIP-280, AIP-285, AIP-291, AIP-320, AIP-321, AIP-601, AIP-602, AIP-603, AIP-604, AIP-605, AIP-606, AIP-607, AIP-608, AIP-609, AIP-610, AIP-611, AIP-612, AIP-613, AIP-615, AIP-616, AIP-617, AIP-618, AIP-619, AIP-620, AIP-621, AIP-622, AIP-623, AIP-624, AIP-625, AIP-626, AIP-627, AIP-628, AIP-629, AIP-630, AIP-631, AIP-632, AIP-634, AIP-635, AIP-636, BSS-010, BSS-020, BSS-030, BSS-035, BSS-040, BSS-050, BSS-060, BSS-070, BSS-071, BSS-090, BSS-101, BSS-102, BSS-103, BSS-104, BSS-105, BSS-106, BSS-107, BSS-108, BSS-109, BSS-111, BSS-112, BSS-113, BSS-121, BSS-122, BSS-123, BSS-124, BSS-125, BSS-131, BSS-132, BSS-133, BSS-141, BSS-142, BSS-150, BSS-160, BSS-170, BSS-201, BSS-202, BSS-203, BSS-301, BSS-302, BSS-303, BSS-601, BSS-602, BSS-603, BSS-604, BSS-605, BSS-606, BSS-607, BSS-608, BSS-609, BSS-610, BSS-611, BSS-612, BSS-613, BSS-614, BSS-615, BSS-616, BSS-617, BSS-618, BSS-619, BSS-620, BSS-621, BSS-622, BSS-623, BSS-624, BSS-626, BSS-628, BSS-629, BSS-630, BSS-631, BSS-632, BSS-633, BSS-634, BSS-635, BSS-636, BSS-637, BSS-638, BSS-639, BSS-640, BSS-641, BSS-642, BSS-643, BSS-S1, BSS-S2, CLD-010, CLD-021, CLD-022, CLD-023, CLD-030, CLD-040, CLD-050, CLD-055, CLD-061, CLD-062, CLD-063, CLD-064, CLD-065, CLD-066, CLD-067, CLD-068, CLD-070, CLD-071, CLD-075, CLD-076, CLD-080, CLD-086, CLD-087, CLD-088, CLD-089, CLD-090, CLD-091, CLD-092, CLD-093, CLD-094, CLD-101, CLD-102, CLD-103, CLD-104, CLD-105, CLD-106, CLD-107, CLD-108, CLD-109, CLD-111, CLD-112, CLD-113, CLD-114, CLD-115, CLD-116, CLD-121, CLD-122, CLD-123, CLD-124, CLD-125, CLD-131, CLD-132, CLD-133, CLD-134, CLD-141, CLD-142, CLD-143, CLD-144, CLD-145, CLD-146, CLD-147, CLD-151, CLD-152, CLD-161, CLD-162, CLD-163, CLD-164, CLD-165, CLD-166, CLD-167, CLD-168, CLD-171, CLD-172, CLD-173, CLD-174, CLD-175, CLD-176, CLD-177, CLD-181, CLD-182, CLD-183, CLD-184, CLD-185, CLD-201, CLD-202, CLD-203, CLD-204, CLD-205, CLD-211, CLD-212, CLD-221, CLD-222, CLD-601, CLD-602, CLD-603, CLD-605, CLD-606, CLD-607, CLD-608, CMP-005, CMP-010, CMP-012, CMP-014, CMP-016, CMP-020, CMP-021, CMP-022, CMP-023, CMP-024, CMP-030, CMP-032, CMP-036, CMP-041, CMP-042, CMP-043, CMP-045, CMP-052, CMP-053, CMP-058, CMP-061, CMP-062, CMP-063, CMP-064, CMP-065, CMP-066, CMP-067, CMP-068, CMP-069, CMP-071, CMP-072, CMP-073, CMP-074, CMP-075, CMP-076, CMP-077, CMP-078, CMP-079, CMP-081, CMP-082, CMP-083, CMP-084, CMP-085, CMP-086, CMP-087, CMP-088, CMP-089, CMP-091, CMP-092, CMP-093, CMP-094, CMP-095, CMP-098, CMP-101, CMP-111, CMP-113, CMP-114, CMP-121, CMP-123, CMP-125, CMP-131, CMP-141, CMP-150, CMP-152, CMP-154, CMP-155, CMP-156, CMP-170, CMP-601, CMP-602, CMP-603, CMP-604, CMP-605, CMP-606, CMP-S1, CMP-S2, CMP-S3, CMP-S4, CMP-S5, CMP-S6, CTL-010, CTL-020, CTL-025, CTL-030, CTL-032, CTL-035, CTL-038, CTL-039, CTL-040, CTL-041, CTL-044, CTL-045, CTL-050, CTL-055, CTL-060, CTL-061, CTL-110, CTL-112, CTL-120, CTL-122, CTL-126, CTL-130, CTL-132, CTL-150, CTL-151, CTL-160, CTL-162, CTL-170, CTL-172, CTL-174, CTL-176, CTL-180, CTL-182, CTL-190, CTL-195, CTL-201, CTL-202, CTL-203, CTL-204, CTL-205, CTL-207, CTL-208, CTL-210, CTL-220, CTL-222, CTL-223, CTL-224, CTL-230, CTL-231, CTL-232, CTL-233, CTL-240, CTL-242, CTL-250, CTL-260, CTL-300, CTL-320, CTL-330, CTL-331, CTL-332, CTL-333, CTL-340, CTL-345, CTL-346, CTL-347, CTL-348, CTL-350, CTL-355, CTL-360, CTL-370, CTL-372, CTL-374, CTL-376, CTL-410, CTL-415, CTL-420, CTL-601, CTL-602, CTL-603, CTL-604, CTL-605, CTL-606, CTL-607, CTL-608, CTL-609, CTL-610, CTL-611, CTL-612, CTL-613, CTL-614, CTL-615, CTL-616, CTL-617, CTL-618, CTL-619, CTL-620, CTL-621, CTL-622, CTL-623, CTL-624, CTL-625, CTL-627, CTL-628, CTL-629, CTL-630, CTL-631, CTL-632, CTL-633, CTL-634, CTL-635, CTL-636, CTL-637, CTL-638, CTL-639, CTL-640, CTL-641, CTL-650, CTL-651, CTL-700, CTL-710, CTL-800, CTL-801, CTL-802, CTL-810, CTL-815, CTL-816, CTL-820, CTL-821, CTL-822, CTL-823, CTL-824, CTL-825, CTL-826, CTL-827, CTL-828, CTL-829, CTL-830, CTL-831, CTL-832, CTL-833, CTL-834, CTL-835, CTL-836, CTL-837, CTL-838, CTL-839, CTL-840, CTL-841, CTL-842, CTL-843, CTL-844, CTL-845, CTL-846, CTL-847, CTL-848, CTL-849, CTL-851, CTL-853, FND-001, FND-002, FND-011, FND-012, FND-013, FND-014, FND-015, FND-017, FND-018, FND-019, FND-020, FND-021, FND-022, FND-023, FND-024, FND-025, FND-026, FND-027, FND-028, FND-029, FND-031, FND-032, FND-033, FND-034, FND-035, FND-036, FND-037, FND-038, FND-039, FND-040, FND-041, FND-042, FND-043, FND-044, FND-045, FND-046, FND-051, FND-052, FND-053, FND-054, FND-055, FND-056, FND-057, FND-058, FND-059, FND-061, FND-062, FND-063, FND-064, FND-065, FND-070, FND-071, FND-072, FND-073, FND-074, FND-075, FND-076, FND-077, FND-078, FND-079, FND-080, FND-088, FND-089, FND-091, FND-092, FND-093, FND-094, FND-095, FND-096, FND-097, FND-098, FND-099, FND-101, FND-102, FND-103, FND-104, FND-105, FND-106, FND-107, FND-110, FND-130, FND-131, FND-132, FND-133, FND-134, FND-136, FND-138, FND-141, FND-142, FND-143, FND-144, FND-151, FND-152, FND-153, FND-154, FND-155, FND-156, FND-157, FND-161, FND-162, FND-163, FND-164, FND-165, FND-166, FND-171, FND-173, FND-181, FND-182, FND-183, FND-184, FND-185, FND-191, FND-192, FND-193, FND-201, FND-202, FND-203, FND-204, FND-205, FND-206, FND-207, FND-208, FND-209, FND-601, FND-603, FND-604, FND-605, FND-606, FND-607, FND-608, FND-609, FND-610, FND-611, FND-612, FND-613, FND-614, FND-615, FND-616, FND-617, FND-618, FND-620, FND-621, FND-622, FND-623, FND-625, FND-626, FND-627, FND-628, FND-629, FND-630, FND-631, FND-633, FND-634, FND-635, FND-636, FND-637, FND-638, FND-639, FND-640, FND-643, FND-645, FND-649, FND-650, FND-651, FND-652, FND-655, FND-656, FND-657, FND-658, FND-659, FND-660, FND-661, FND-662, FND-663, FND-664, FND-665, FND-666, FND-667, FND-668, FND-669, FND-670, FND-671, FND-672, FND-673, FND-674, FND-675, FND-678, FND-696, FND-697, FND-698, FND-699, FND-700, FND-701, FND-702, FND-703, FND-704, FND-705, FND-706, FND-707, FND-708, FND-709, FND-710, FND-711, FND-712, FND-713, FND-714, FND-715, FND-717, FND-722, FND-724, FND-725, FND-726, FND-900, INF-010, INF-020, INF-030, INF-040, INF-050, INF-051, INF-052, INF-053, INF-054, INF-055, INF-056, INF-057, INF-060, INF-070, INF-110, INF-112, INF-120, INF-130, INF-132, INF-133, INF-135, INF-140, INF-145, INF-160, INF-170, INF-175, INF-210, INF-220, INF-230, INF-240, INF-250, INF-260, INF-310, INF-320, INF-330, INF-340, INF-350, INF-410, INF-420, INF-430, INF-440, INF-450, INF-455, INF-460, INF-465, INF-470, INF-480, INF-490, INF-495, INF-510, INF-512, INF-513, INF-515, INF-520, INF-530, INF-601, INF-602, INF-603, INF-604, INF-605, INF-606, INF-607, INF-608, INF-609, INF-611, INF-612, INF-613, INF-614, INF-615, INF-616, INF-617, INF-618, INF-621, INF-622, INF-623, INF-624, INF-625, INF-626, INF-627, INF-628, INF-629, INF-633, INF-634, INF-637, INF-638, INF-639, INF-642, INF-645, INF-646, INF-649, INF-650, INF-651, INF-710, INF-910, INF-920, INF-930, MIG-010, MIG-030, MIG-050, MIG-060, MIG-101, MIG-102, MIG-111, MIG-112, MIG-113, MIG-120, MIG-121, MIG-122, MIG-123, MIG-124, MIG-125, MIG-126, MIG-127, MIG-128, MIG-129, MIG-151, MIG-152, MIG-153, MIG-156, MIG-170, MIG-180, MIG-601, NET-010, NET-011, NET-012, NET-013, NET-020, NET-030, NET-031, NET-032, NET-033, NET-040, NET-041, NET-042, NET-050, NET-052, NET-055, NET-060, NET-070, NET-071, NET-072, NET-080, NET-081, NET-090, NET-095, NET-096, NET-097, NET-098, NET-100, NET-102, NET-103, NET-110, NET-120, NET-121, NET-125, NET-127, NET-131, NET-132, NET-133, NET-134, NET-135, NET-140, NET-150, NET-153, NET-161, NET-162, NET-163, NET-164, NET-165, NET-170, NET-171, NET-172, NET-181, NET-182, NET-183, NET-184, NET-185, NET-186, NET-187, NET-190, NET-191, NET-192, NET-195, NET-196, NET-200, NET-210, NET-212, NET-213, NET-221, NET-222, NET-223, NET-224, NET-226, NET-227, NET-228, NET-251, NET-252, NET-253, NET-254, NET-255, NET-256, NET-257, NET-258, NET-259, NET-270, NET-280, NET-290, NET-300, NET-310, NET-321, NET-322, NET-323, NET-324, NET-325, NET-327, NET-328, NET-329, NET-330, NET-331, NET-332, NET-601, NET-602, NET-603, NET-604, NET-605, NET-606, NET-607, NET-608, NET-609, NET-610, NET-611, NET-612, NET-613, NET-614, NET-615, NET-616, NET-617, NET-618, NET-619, NET-620, NET-621, NET-622, NET-623, NET-624, NET-625, NET-627, NET-628, NET-629, NET-630, NET-631, NET-632, NET-633, NET-635, NET-636, PRD-010, PRD-020, PRD-030, PRD-040, PRD-050, PRD-060, PRD-061, PRD-070, PRD-080, PRD-101, PRD-102, PRD-103, PRD-104, PRD-105, PRD-106, PRD-201, PRD-202, PRD-203, PRD-204, PRD-205, PRD-206, PRD-207, PRD-208, PRD-209, PRD-210, PRD-211, PRD-212, PRD-301, PRD-302, PRD-303, PRD-304, PRD-305, PRD-306, PRD-307, PRD-308, PRD-501, PRD-502, PRD-503, PRD-504, PRD-505, PRD-506, PRD-507, PRD-508, PRD-509, PRD-510, PRD-511, PRD-512, PRD-513, PRD-601, PRD-602, PRD-603, PRD-604, PRD-605, PRD-606, PRD-607, PRD-608, PRD-609, PRD-610, PRD-612, PRD-613, PRD-701, PRD-702, PRD-703, PRD-800, PRD-801, PRD-803, PRD-804, PRD-806, PRD-809, PRD-810, SEC-005, SEC-006, SEC-010, SEC-020, SEC-030, SEC-040, SEC-060, SEC-061, SEC-071, SEC-073, SEC-080, SEC-090, SEC-095, SEC-096, SEC-100, SEC-103, SEC-104, SEC-105, SEC-110, SEC-115, SEC-120, SEC-125, SEC-126, SEC-127, SEC-130, SEC-135, SEC-140, SEC-150, SEC-152, SEC-153, SEC-154, SEC-161, SEC-162, SEC-163, SEC-164, SEC-170, SEC-180, SEC-181, SEC-190, SEC-192, SEC-196, SEC-197, SEC-198, SEC-200, SEC-201, SEC-205, SEC-207, SEC-211, SEC-212, SEC-213, SEC-214, SEC-216, SEC-217, SEC-218, SEC-219, SEC-221, SEC-222, SEC-223, SEC-224, SEC-225, SEC-226, SEC-227, SEC-228, SEC-229, SEC-231, SEC-232, SEC-233, SEC-234, SEC-235, SEC-236, SEC-237, SEC-238, SEC-239, SEC-242, SEC-244, SEC-246, SEC-247, SEC-248, SEC-249, SEC-250, SEC-251, SEC-252, SEC-253, SEC-254, SEC-255, SEC-256, SEC-257, SEC-258, SEC-259, SEC-261, SEC-262, SEC-263, SEC-264, SEC-265, SEC-271, SEC-272, SEC-273, SEC-274, SEC-275, SEC-280, SEC-290, SEC-291, SEC-292, SEC-300, SEC-310, SEC-330, SEC-335, SEC-341, SEC-342, SEC-343, SEC-344, SEC-345, SEC-346, SEC-601, SEC-602, SEC-603, SEC-604, SEC-605, SEC-606, SEC-607, SEC-608, SEC-609, SEC-610, SEC-611, SEC-612, SEC-613, SEC-614, SEC-615, SEC-616, SEC-617, SEC-618, SEC-619, SEC-620, SEC-621, SEC-622, SEC-623, SEC-624, SEC-625, SEC-626, SEC-627, SEC-628, SEC-629, SEC-630, SEC-631, SEC-632, SEC-633, SEC-634, SEC-635, SEC-636, SEC-637, SEC-638, SEC-639, SEC-640, SEC-643, SEC-644, SEC-645, SEC-647, SEC-648, SEC-649, SEC-650, SEC-651, SEC-652, SEC-653, SEC-654, SEC-656, SEC-657, SEC-658, SEC-659, SEC-660, SEC-661, SEC-662, SEC-663, SEC-665, SEC-666, SEC-667, SEC-668, SEC-669, SEC-670, SEC-671, SOV-010, SOV-020, SOV-030, SOV-035, SOV-040, SOV-050, SOV-060, SOV-070, SOV-080, SOV-090, SOV-110, SOV-120, SOV-121, SOV-130, SOV-131, SOV-132, SOV-133, SOV-134, SOV-135, SOV-136, SOV-137, SOV-138, SOV-139, SOV-140, SOV-141, SOV-142, SOV-143, SOV-144, SOV-145, SOV-146, SOV-147, SOV-148, SOV-149, SOV-150, SOV-151, SOV-152, SOV-153, SOV-154, SOV-155, SOV-160, SOV-161, SOV-162, SOV-163, SOV-170, SOV-171, SOV-175, SOV-180, SOV-181, SOV-182, SOV-183, SOV-190, SOV-210, SOV-212, SOV-220, SOV-225, SOV-230, SOV-231, SOV-240, SOV-241, SOV-242, SOV-250, SOV-260, SOV-270, SOV-310, SOV-311, SOV-320, SOV-321, SOV-322, SOV-323, SOV-330, SOV-331, SOV-335, SOV-336, SOV-337, SOV-338, SOV-340, SOV-341, SOV-342, SOV-343, SOV-344, SOV-405, SOV-410, SOV-420, SOV-430, SOV-435, SOV-436, SOV-437, SOV-440, SOV-450, SOV-510, SOV-520, SOV-521, SOV-522, SOV-523, SOV-530, SOV-540, SOV-601, SOV-602, SOV-603, SOV-604, SOV-605, SOV-606, SOV-607, SOV-608, SOV-609, SOV-610, SOV-611, SOV-612, SOV-613, SOV-614, SOV-615, SOV-616, SOV-617, SOV-618, SOV-620, SOV-621, SOV-622, SOV-623, SOV-624, SOV-625, SOV-626, SOV-627, SOV-628, SOV-629, SOV-630, SOV-631, SOV-632, SOV-633, SOV-634, SOV-635, SOV-636, SOV-637, SOV-638, SOV-639, SOV-640, SOV-641, SOV-642, SOV-643, SOV-644, SOV-645, SOV-646, SOV-647, SOV-648, SOV-649, SOV-650, SOV-651, SOV-653, SOV-654, SOV-655, SOV-656, SOV-657, SOV-658, SOV-659, SOV-660, SOV-661, SOV-662, SOV-663, SOV-665, SOV-666, SOV-670, SOV-671, SOV-672, SOV-673, SOV-674, SOV-675, SOV-676, SOV-677, SOV-678, SOV-679, SOV-680, SOV-681, SOV-682, SOV-683, SOV-685, SOV-686, SOV-687, SOV-688, SOV-690, SOV-691, SOV-692, SOV-694, SOV-695, SOV-696, SOV-698, SOV-699, SOV-701, SOV-702, SOV-703, SOV-704, SOV-705, SOV-706, SOV-707, SOV-708, SOV-709, SOV-710, SOV-711, SOV-712, SOV-713, SOV-714, SOV-715, SOV-716, SOV-717, SOV-718, SOV-719, SOV-720, SOV-721, SOV-722, SOV-723, SOV-724, SOV-727, SOV-728, SOV-729, SOV-730, SOV-731, SOV-732, SOV-733, SOV-734, SOV-735, SOV-736, SOV-737, SOV-738, SOV-739, SOV-740, SOV-741, SOV-750, SOV-760, SOV-761, SOV-765, SOV-810, SOV-820, SOV-910, SOV-920, SOV-930, SOV-970, SVC-010, SVC-020, SVC-030, SVC-040, SVC-041, SVC-060, SVC-070, SVC-080, SVC-090, SVC-100, SVC-110, SVC-120, SVC-125, SVC-130, SVC-135, SVC-136, SVC-137, SVC-138, SVC-139, SVC-140, SVC-150, SVC-159, SVC-160, SVC-161, SVC-162, SVC-163, SVC-164, SVC-166, SVC-170, SVC-180, SVC-185, SVC-190, SVC-200, SVC-205, SVC-210, SVC-220, SVC-230, SVC-250, SVC-260, SVC-261, SVC-270, SVC-275, SVC-280, SVC-290, SVC-300, SVC-315, SVC-320, SVC-330, SVC-340, SVC-350, SVC-360, SVC-365, SVC-366, SVC-370, SVC-371, SVC-372, SVC-601, SVC-602, SVC-603, SVC-604, SVC-605, SVC-606, SVC-607, SVC-608, SVC-609, SVC-610, SVC-611, SVC-612, SVC-613, SVC-614, SVC-615, SVC-616, SVC-617, SVC-618, SVC-619, SVC-620, SVC-621, SVC-622, SVC-623, SVC-624, SVC-625, SVC-626, SVC-627, SVC-628, SVC-629, SVC-630, SVC-631, SVC-632, SVC-634, SVC-635, SVC-636, SVC-637, SVC-638, SVC-639, SVC-640, SVC-641, SVC-646, SVC-647, SVC-648, SVC-649, SVC-651, SVC-652, SVC-653, SVC-654, SVC-655, SVC-656, SVC-658, SVC-659, SVC-660, SVC-661, SVC-662, SVC-663, SVC-664, SVC-665, SVC-666, SVC-667, SVC-668, SVC-669, SVC-670, SVC-671, SVC-672, SVC-673, SVC-674, SVC-675, SVC-676, SVC-677.

Since the wipe of 14 Nov 21:34 UTC the environment is installed from release candidates cut from main and updated in place by delivering a newer candidate through the product's release route; the last one, `rc/20261231T092353Z-66235e9`, was wiped and nothing runs now, and a merged task reaches it with the next candidate that holds it. The release in the table above ran on the installation that was wiped.

### Is it real? Delivery and quality, measured

A merged task has passed its checks in CI. It counts as **validated** only when its own checks are green; a check that needs the environment needs two gate runs in a row on it. Today **0 of the 1715** merged tasks are validated. hw307 was wiped at 31 Dec 20:23 UTC and runs nothing now, so none of the 1715 merged tasks is deployed or validated until the next installation runs; the last one ran candidate `rc/20261231T092353Z-66235e9`. The figures below are taken from GitHub and from main by script.

![From plan to proof: how many tasks reached each stage](dashboard/funnel.svg)

| Stage | Tasks | Agent-hours |
|---|---|---|
| In the plan | 1814 | 1339 |
| Ticket written | 1735 | 1277 |
| Merged to main | 1715 | 1264 |
| — of these: final at merge (a document, a guard, a check) | 269 | 180 |
| — of these: need proof on an environment | 1446 | 1084 |
| Deployed: running on hw307, in the commit it runs | 0 | 0 |
| Validated: its own checks passed | 0 | 0 |

**What kind of work is merged.** If the merged work were mostly records and checks while the plan is mostly product, the bars would differ.

![The merged work and the whole plan, by kind of work](dashboard/mix.svg)

| Kind of work | Merged: share of effort | Merged: tasks | Whole plan: share of effort | Whole plan: tasks |
|---|---|---|---|---|
| Product changes | 77% | 1311 | 77% | 1385 |
| Dead code removed | 6% | 105 | 6% | 109 |
| Guards and tests | 11% | 183 | 11% | 195 |
| Records and decisions | 6% | 116 | 6% | 125 |

| Measure | Now | What it tells |
|---|---|---|
| The plan's own checks (246) by state | 27 not-built, 120 expected-fail, 99 required | A check is the plan's definition of done for a capability. "required" means it must pass on a fresh install; none has been run on one yet. |
| Acceptance commands of merged tasks, run again on main (2026-11-13 19:00 UTC, commit b44ef5300) | **842 of 891** still pass. 49 do not: 45 replaced on purpose by a later task, 4 broken by a later merge, 0 not yet explained. 30 more compare a change with its base and can only run on the pull request. | A command that passed on its pull request and fails on today's main was either replaced by plan or broken by a later merge. Each failure is explained by name. |
| Workflow runs on main that ended red, per day | 12 Nov: 3 red of 982 (0.3%); 13 Nov: 8 red of 2508 (0.3%); 14 Nov: 64 red of 2564 (2.5%); 15 Nov: 8 red of 1210 (0.7%); 16 Nov: 0 red of 0 (0.0%); 17 Nov: 8 red of 1124 (0.7%); 18 Nov: 19 red of 1774 (1.1%); 19 Nov: 38 red of 1825 (2.1%); 20 Nov: 11 red of 1750 (0.6%); 21 Nov: 6 red of 1032 (0.6%); 22 Nov: 1 red of 552 (0.2%); 23 Nov: 7 red of 971 (0.7%); 24 Nov: 16 red of 1175 (1.4%); 25 Nov: 17 red of 1049 (1.6%); 26 Nov: 5 red of 1012 (0.5%); 27 Nov: 13 red of 1597 (0.8%); 28 Nov: 20 red of 1086 (1.8%); 29 Nov: 16 red of 1371 (1.2%); 30 Nov: 89 red of 1571 (5.7%); 1 Dec: 37 red of 844 (4.4%); 2 Dec: 7 red of 493 (1.4%); 3 Dec: 0 red of 0 (0.0%); 4 Dec: 0 red of 0 (0.0%); 5 Dec: 0 red of 0 (0.0%); 6 Dec: 0 red of 0 (0.0%); 7 Dec: 0 red of 0 (0.0%); 8 Dec: 0 red of 0 (0.0%); 9 Dec: 0 red of 0 (0.0%); 10 Dec: 0 red of 0 (0.0%); 11 Dec: 0 red of 0 (0.0%); 12 Dec: 0 red of 0 (0.0%); 13 Dec: 0 red of 0 (0.0%); 14 Dec: 0 red of 0 (0.0%); 15 Dec: 0 red of 0 (0.0%); 16 Dec: 0 red of 0 (0.0%); 17 Dec: 0 red of 0 (0.0%); 18 Dec: 0 red of 0 (0.0%); 19 Dec: 0 red of 0 (0.0%); 20 Dec: 0 red of 0 (0.0%); 21 Dec: 0 red of 0 (0.0%); 22 Dec: 0 red of 0 (0.0%); 23 Dec: 0 red of 0 (0.0%); 24 Dec: 0 red of 0 (0.0%); 25 Dec: 0 red of 0 (0.0%); 26 Dec: 0 red of 0 (0.0%); 27 Dec: 0 red of 0 (0.0%); 28 Dec: 0 red of 0 (0.0%); 29 Dec: 0 red of 0 (0.0%); 30 Dec: 0 red of 0 (0.0%); 31 Dec: 0 red of 0 (0.0%); 1 Jan: 0 red of 0 (0.0%); 2 Jan: 0 red of 0 (0.0%) | Whether main is a base one can build on. A red run on main is a defect that reached main or a check that is not reliable. |
| Times an executor stopped and reported a ticket or main as wrong | 84 reports on 73 tasks, against 1715 merged | A stop is the system refusing to guess. Many stops for one cause point at a defect of main or of the tickets. |
| Lines changed on main since the plan started | Product code and configuration: +783,318 −269,756; Tests: +984,963 −97,605; Checks and tooling: +128,856 −24,986; Plan, tickets and documents: +1,886,644 −39,978; Other: +78,588 −2,623 | How much of the change is the product itself. Tickets and the plan are large by nature. Generated files count too (one generated client is about 70,000 lines), and so do the release bot's version lines. |
| Fresh install from main: did it start, how long, how many releases ready | **16 fires from candidates of main**: fire 1 at 14 Nov 22:19 UTC, fire 1 failed at 22:22; fire 2 at 15 Nov 04:53 UTC, fire 2 stuck at 05:42; fire 3 at 15 Nov 15:58 UTC; fire 4 at 19 Nov 17:36 UTC, fire 4 chain stuck at 20:28; test install 1 (hw308) at 20 Nov 09:20 UTC, hw308 cutover stopped at step 3 at 11:30; test install 2 (hw309) at 20 Nov 14:21 UTC; test install 3 (hw310) at 20 Nov 19:51 UTC, hw310 chain stopped at step 8 at 22:31; test install 4 (hw311) at 21 Nov 00:40 UTC; test install 5 (hw312) at 21 Nov 09:38 UTC, hw312 cutover stuck at step 3 at 12:06; hw307 fresh install (candidate 22) at 21 Nov 15:38 UTC; fresh install of 23 Nov at 23 Nov 13:22 UTC; hw307 fresh install (candidate 34) at 28 Nov 21:22 UTC; fresh install, two clouds at 25 Dec 15:57 UTC, install failed: time limit at 18:41; fresh install, 28 Dec at 28 Dec 02:01 UTC; fresh install, 29 Dec at 29 Dec 11:12 UTC; fresh install, 31 Dec at 31 Dec 12:49 UTC. None finished by itself; the events are at the top of this page. | The only proof that the merged first-boot changes work together. |
| Acceptance suite and walk on that install | **not run twice on the running installation yet** | That a person can do the thing: the five pillars. |

### The last 25 merged tasks

| Merged (UTC) | Task | What it did | Pull request |
|---|---|---|---|
| 02 Jan 08:39 | [CTL-639](plan/tickets/CTL-639.md) | fix(continuum): a lost region that answers again is demoted with a token before the promotion | [#12092](https://github.com/openova-io/openova/pull/12092) |
| 02 Jan 08:29 | [ACC-630](plan/tickets/ACC-630.md) | feat(team): an invitation from the Team page lets the invited person sign in, with the role it names | [#12090](https://github.com/openova-io/openova/pull/12090) |
| 02 Jan 06:30 | [CTL-849](plan/tickets/CTL-849.md) | fix(catalog): every setting of an ordered key-value store holds or is refused, and an Application that is not offered or not built is refused first | [#12078](https://github.com/openova-io/openova/pull/12078) |
| 02 Jan 06:30 | [SVC-669](plan/tickets/SVC-669.md) | fix(catalog): every setting of an ordered key-value store holds or is refused, and an Application that is not offered or not built is refused first | [#12078](https://github.com/openova-io/openova/pull/12078) |
| 02 Jan 06:03 | [ACC-636](plan/tickets/ACC-636.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [ACC-667](plan/tickets/ACC-667.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [ACC-670](plan/tickets/ACC-670.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [BSS-636](plan/tickets/BSS-636.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [BSS-637](plan/tickets/BSS-637.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [BSS-642](plan/tickets/BSS-642.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [BSS-643](plan/tickets/BSS-643.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [SVC-640](plan/tickets/SVC-640.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [SVC-641](plan/tickets/SVC-641.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [SVC-664](plan/tickets/SVC-664.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [SVC-670](plan/tickets/SVC-670.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 06:03 | [SVC-671](plan/tickets/SVC-671.md) | feat(billing): credit has a currency, Organizations get PostgreSQL tables and rehearse their move, a paid order is offered its launch, and the end of an Organization reaches every service | [#12080](https://github.com/openova-io/openova/pull/12080) |
| 02 Jan 05:00 | [CLD-607](plan/tickets/CLD-607.md) | feat(machines): each region makes and renews the join tokens of its node pools and of machines an owner brings | [#12068](https://github.com/openova-io/openova/pull/12068) |
| 02 Jan 05:00 | [INF-634](plan/tickets/INF-634.md) | feat(machines): each region makes and renews the join tokens of its node pools and of machines an owner brings | [#12068](https://github.com/openova-io/openova/pull/12068) |
| 02 Jan 03:43 | [SEC-665](plan/tickets/SEC-665.md) | feat(application): one set of rules for every Application release, and an alert when a provisioning event stands still | [#12067](https://github.com/openova-io/openova/pull/12067) |
| 02 Jan 03:43 | [SVC-676](plan/tickets/SVC-676.md) | feat(application): one set of rules for every Application release, and an alert when a provisioning event stands still | [#12067](https://github.com/openova-io/openova/pull/12067) |
| 02 Jan 02:48 | [ACC-662](plan/tickets/ACC-662.md) | feat(platform): one key and one bucket for each purpose, Git organizations by the platform alone, every mounted Secret registered | [#12075](https://github.com/openova-io/openova/pull/12075) |
| 02 Jan 02:48 | [ACC-665](plan/tickets/ACC-665.md) | feat(platform): one key and one bucket for each purpose, Git organizations by the platform alone, every mounted Secret registered | [#12075](https://github.com/openova-io/openova/pull/12075) |
| 02 Jan 02:48 | [INF-645](plan/tickets/INF-645.md) | feat(platform): one key and one bucket for each purpose, Git organizations by the platform alone, every mounted Secret registered | [#12075](https://github.com/openova-io/openova/pull/12075) |
| 02 Jan 02:48 | [INF-646](plan/tickets/INF-646.md) | feat(platform): one key and one bucket for each purpose, Git organizations by the platform alone, every mounted Secret registered | [#12075](https://github.com/openova-io/openova/pull/12075) |
| 02 Jan 01:36 | [FND-643](plan/tickets/FND-643.md) | fix(kit): five small repairs go in as one change, so that one check round carries them | [#12083](https://github.com/openova-io/openova/pull/12083) |

### Merged changes a user can see

Of the 1716 merged tasks, 269 are documents, decisions and checks that change no running product. The tasks below change a screen. The last column says whether the change has been seen working on hw307. The record of the walk, with screenshots, is [screenshots/north-star](screenshots/north-star/README.md).

| Task | What changes on the screen | Pull request | On hw307 |
|---|---|---|---|
| [FND-089](plan/tickets/FND-089.md) | The storefront offers no Sandbox agent picks and the order request carries no agents field | [#8051](https://github.com/openova-io/openova/pull/8051) | not proven yet |
| [FND-094](plan/tickets/FND-094.md) | Remove the Sandbox pages of the console | [#7181](https://github.com/openova-io/openova/pull/7181) | not proven yet |
| [FND-097](plan/tickets/FND-097.md) | Remove the unshipped console, the one job that drives it and the tests that only target it | [#7156](https://github.com/openova-io/openova/pull/7156) | not proven yet |
| [FND-161](plan/tickets/FND-161.md) | Row map and browser harness | [#8672](https://github.com/openova-io/openova/pull/8672) | not proven yet |
| [FND-162](plan/tickets/FND-162.md) | Console regression: applications grid, application detail, catalogue | [#8692](https://github.com/openova-io/openova/pull/8692) | not proven yet |
| [FND-163](plan/tickets/FND-163.md) | Console regression: jobs, resource views, cloud and infrastructure read pages | [#8719](https://github.com/openova-io/openova/pull/8719) | not proven yet |
| [FND-164](plan/tickets/FND-164.md) | Console regression: Organizations, users and access, settings | [#8743](https://github.com/openova-io/openova/pull/8743) | not proven yet |
| [FND-165](plan/tickets/FND-165.md) | Console regression: compliance, sovereignty and hand-over pages, storefront pages | [#8759](https://github.com/openova-io/openova/pull/8759) | not proven yet |
| [FND-192](plan/tickets/FND-192.md) | Remove the second matcher from the console | [#8686](https://github.com/openova-io/openova/pull/8686) | not proven yet |
| [CLD-022](plan/tickets/CLD-022.md) | Delete the infrastructure mutation dialogs from the console | [#7366](https://github.com/openova-io/openova/pull/7366) | not proven yet |
| [CLD-122](plan/tickets/CLD-122.md) | The wizard renders providers, credentials, regions and flavors from the profile | [#8874](https://github.com/openova-io/openova/pull/8874) | not proven yet |
| [CLD-123](plan/tickets/CLD-123.md) | Wipe, decommission and cloud pages without provider names | [#9297](https://github.com/openova-io/openova/pull/9297) | not proven yet |
| [CLD-124](plan/tickets/CLD-124.md) | Remove the legacy credential aliases | [#9434](https://github.com/openova-io/openova/pull/9434) | not proven yet |
| [SOV-030](plan/tickets/SOV-030.md) | Wipe refuses a handed-over Sovereign without confirmation | [#7205](https://github.com/openova-io/openova/pull/7205) | not proven yet |
| [SOV-190](plan/tickets/SOV-190.md) | The console reads the mode from the API | [#7532](https://github.com/openova-io/openova/pull/7532) | not proven yet |
| [SOV-220](plan/tickets/SOV-220.md) | The console's step list comes from the status response | [#7303](https://github.com/openova-io/openova/pull/7303) | not proven yet |
| [SOV-242](plan/tickets/SOV-242.md) | The cutover repeats a failed step a few times with a growing pause, then stops in a failed state the sovereign-admin resumes | [#8457](https://github.com/openova-io/openova/pull/8457) | not proven yet |
| [SOV-710](plan/tickets/SOV-710.md) | Node scaling by Git commit | [#10900](https://github.com/openova-io/openova/pull/10900) | not proven yet |
| [SEC-103](plan/tickets/SEC-103.md) | Remove the SealedSecret templates from the guacamole and netbird charts | [#8031](https://github.com/openova-io/openova/pull/8031) | not proven yet |
| [SEC-105](plan/tickets/SEC-105.md) | Delete Sealed Secrets | [#8064](https://github.com/openova-io/openova/pull/8064) | not proven yet |
| [NET-041](plan/tickets/NET-041.md) | Remove the firewall claims from the storefront and the console | [#7288](https://github.com/openova-io/openova/pull/7288) | **seen working, ticket closed** |
| [NET-070](plan/tickets/NET-070.md) | Wizard shows what the provisioner builds | [#7256](https://github.com/openova-io/openova/pull/7256) | **seen working, ticket closed** |
| [NET-071](plan/tickets/NET-071.md) | Remove the zone virtual-cluster dialog, tab and stub kind | [#7733](https://github.com/openova-io/openova/pull/7733) | not proven yet |
| [NET-072](plan/tickets/NET-072.md) | Placement selectors offer the host only | [#7245](https://github.com/openova-io/openova/pull/7245) | **seen working, ticket closed** |
| [NET-213](plan/tickets/NET-213.md) | The console states the region separation | [#8484](https://github.com/openova-io/openova/pull/8484) | not proven yet |
| [NET-259](plan/tickets/NET-259.md) | The console shows each Gateway's firewall state and commits the sovereign-admin's choice | [#10553](https://github.com/openova-io/openova/pull/10553) | not proven yet |
| [NET-328](plan/tickets/NET-328.md) | Console: the cluster class is a choice, and features follow its capabilities | [#10793](https://github.com/openova-io/openova/pull/10793) | not proven yet |
| [SVC-030](plan/tickets/SVC-030.md) | The Catalog page honours visibility and refuses what has no chart | [#7273](https://github.com/openova-io/openova/pull/7273) | not proven yet |
| [SVC-180](plan/tickets/SVC-180.md) | Screens group by class; the dead branch goes | [#8610](https://github.com/openova-io/openova/pull/8610) | not proven yet |
| [SVC-200](plan/tickets/SVC-200.md) | Catalogue edits may change card fields only | [#8796](https://github.com/openova-io/openova/pull/8796) | not proven yet |
| [SVC-230](plan/tickets/SVC-230.md) | The wizard shows the generated kit list | [#8739](https://github.com/openova-io/openova/pull/8739) | not proven yet |
| [SVC-270](plan/tickets/SVC-270.md) | In-cluster object storage and the capability probe | [#9080](https://github.com/openova-io/openova/pull/9080) | not proven yet |
| [SVC-280](plan/tickets/SVC-280.md) | The dialog offers the implementation; capabilities routes | [#9152](https://github.com/openova-io/openova/pull/9152) | not proven yet |
| [SVC-360](plan/tickets/SVC-360.md) | Delete the unused backing-service generator (after the topology freeze) | [#9316](https://github.com/openova-io/openova/pull/9316) | not proven yet |
| [SVC-366](plan/tickets/SVC-366.md) | An Organization orders its own Valkey instance from the catalog | [#11920](https://github.com/openova-io/openova/pull/11920) | not proven yet |
| [SVC-372](plan/tickets/SVC-372.md) | A product installs its own NATS JetStream instance with a mounted credential | [#11932](https://github.com/openova-io/openova/pull/11932) | not proven yet |
| [CTL-030](plan/tickets/CTL-030.md) | Delete the endpoint pipeline and the two duplicate registrations | [#7361](https://github.com/openova-io/openova/pull/7361) | not proven yet |
| [CTL-223](plan/tickets/CTL-223.md) | Settings, Menu accepts console pages as menu candidates | [#8004](https://github.com/openova-io/openova/pull/8004) | not proven yet |
| [CTL-233](plan/tickets/CTL-233.md) | Console: Git-owned objects show Managed by Git | [#8073](https://github.com/openova-io/openova/pull/8073) | not proven yet |
| [CTL-347](plan/tickets/CTL-347.md) | The flow server and adapter sources, charts and builds are deleted | [#8076](https://github.com/openova-io/openova/pull/8076) | not proven yet |
| [CTL-350](plan/tickets/CTL-350.md) | Applications views from the informer cache | [#7875](https://github.com/openova-io/openova/pull/7875) | not proven yet |
| [CTL-355](plan/tickets/CTL-355.md) | Delete the second showback meter | [#7833](https://github.com/openova-io/openova/pull/7833) | not proven yet |
| [CTL-360](plan/tickets/CTL-360.md) | Live-query hook and removal of the first-rank polls | [#9506](https://github.com/openova-io/openova/pull/9506) | not proven yet |
| [CTL-370](plan/tickets/CTL-370.md) | Second-rank polls: Application detail pages | [#9626](https://github.com/openova-io/openova/pull/9626) | not proven yet |
| [CTL-372](plan/tickets/CTL-372.md) | Second-rank polls: resources pages | [#9592](https://github.com/openova-io/openova/pull/9592) | not proven yet |
| [CTL-374](plan/tickets/CTL-374.md) | Second-rank polls: networking page | [#9606](https://github.com/openova-io/openova/pull/9606) | not proven yet |
| [CTL-376](plan/tickets/CTL-376.md) | Second-rank polls: architecture, readiness chip, cloud-list panes | [#9616](https://github.com/openova-io/openova/pull/9616) | not proven yet |
| [CTL-710](plan/tickets/CTL-710.md) | Push for the Organization console and the storefront | [#9897](https://github.com/openova-io/openova/pull/9897) | not proven yet |
| [CMP-022](plan/tickets/CMP-022.md) | The console stops claiming what does not exist | [#8703](https://github.com/openova-io/openova/pull/8703) | not proven yet |
| [CMP-052](plan/tickets/CMP-052.md) | Posture hub: Overview, Workload, Readiness | [#9578](https://github.com/openova-io/openova/pull/9578) | not proven yet |
| [CMP-053](plan/tickets/CMP-053.md) | Delete the old compliance pages and the old stream frames | [#9895](https://github.com/openova-io/openova/pull/9895) | not proven yet |
| [CMP-072](plan/tickets/CMP-072.md) | Mode change from the screen | [#9787](https://github.com/openova-io/openova/pull/9787) | not proven yet |
| [CMP-082](plan/tickets/CMP-082.md) | Decisions screen and the request dialogs | [#9751](https://github.com/openova-io/openova/pull/9751) | not proven yet |
| [CMP-085](plan/tickets/CMP-085.md) | Remediation requests | [#9866](https://github.com/openova-io/openova/pull/9866) | not proven yet |
| [CMP-093](plan/tickets/CMP-093.md) | Security tab | [#9798](https://github.com/openova-io/openova/pull/9798) | not proven yet |
| [CMP-101](plan/tickets/CMP-101.md) | Runtime detections by push: side-car to NATS, consumer, view | [#9635](https://github.com/openova-io/openova/pull/9635) | not proven yet |
| [CMP-113](plan/tickets/CMP-113.md) | Continuity and the Resilience screen | [#9983](https://github.com/openova-io/openova/pull/9983) | not proven yet |
| [CMP-123](plan/tickets/CMP-123.md) | Frameworks screen | [#9842](https://github.com/openova-io/openova/pull/9842) | not proven yet |
| [CMP-125](plan/tickets/CMP-125.md) | OSCAL export | [#10062](https://github.com/openova-io/openova/pull/10062) | not proven yet |
| [CMP-131](plan/tickets/CMP-131.md) | Daily snapshot, history route and screen; the unread history bucket goes | [#9924](https://github.com/openova-io/openova/pull/9924) | not proven yet |
| [CMP-141](plan/tickets/CMP-141.md) | Organization view | [#10073](https://github.com/openova-io/openova/pull/10073) | not proven yet |
| [CMP-150](plan/tickets/CMP-150.md) | Regions and producers: the Clusters view | [#9712](https://github.com/openova-io/openova/pull/9712) | not proven yet |
| [CMP-152](plan/tickets/CMP-152.md) | Break-glass uses on the Clusters view | [#9850](https://github.com/openova-io/openova/pull/9850) | not proven yet |
| [CMP-154](plan/tickets/CMP-154.md) | Secrets axis: the signals of the secrets area | [#11294](https://github.com/openova-io/openova/pull/11294) | not proven yet |
| [CMP-155](plan/tickets/CMP-155.md) | Access signals on the posture hub | [#10600](https://github.com/openova-io/openova/pull/10600) | not proven yet |
| [CMP-156](plan/tickets/CMP-156.md) | Machine reports in the read model | [#10298](https://github.com/openova-io/openova/pull/10298) | not proven yet |
| [BSS-035](plan/tickets/BSS-035.md) | The storefront says when prices are unavailable | [#7202](https://github.com/openova-io/openova/pull/7202) | **seen working, ticket closed** |
| [BSS-040](plan/tickets/BSS-040.md) | Delete core/marketplace-api | [#7787](https://github.com/openova-io/openova/pull/7787) | not proven yet |
| [BSS-105](plan/tickets/BSS-105.md) | The storefront reads one offer | [#10329](https://github.com/openova-io/openova/pull/10329) | not proven yet |
| [BSS-108](plan/tickets/BSS-108.md) | Delete plans and add-ons from the catalog service | [#10412](https://github.com/openova-io/openova/pull/10412) | not proven yet |
| [BSS-109](plan/tickets/BSS-109.md) | The Organization console and the back office read the offer | [#10317](https://github.com/openova-io/openova/pull/10317) | not proven yet |
| [BSS-113](plan/tickets/BSS-113.md) | Spend limit and budget are evaluated when the ledger is written | [#9811](https://github.com/openova-io/openova/pull/9811) | not proven yet |
| [BSS-123](plan/tickets/BSS-123.md) | Delete the recurring card subscription and the second invoice system | [#10359](https://github.com/openova-io/openova/pull/10359) | not proven yet |
| [BSS-150](plan/tickets/BSS-150.md) | Provider modules follow a setting | [#9775](https://github.com/openova-io/openova/pull/9775) | not proven yet |
| [BSS-302](plan/tickets/BSS-302.md) | An instance reports its usage (child side) | [#10527](https://github.com/openova-io/openova/pull/10527) | not proven yet |
| [AIP-070](plan/tickets/AIP-070.md) | Delete the hollow gateway charts | [#8442](https://github.com/openova-io/openova/pull/8442) | not proven yet |
| [AIP-181](plan/tickets/AIP-181.md) | Remove the per-Organization gateway and the proxy shell from the funnel | [#10248](https://github.com/openova-io/openova/pull/10248) | not proven yet |
| [AIP-182](plan/tickets/AIP-182.md) | Delete the gateway client, per-user key issuing and the administrator-token seed | [#10312](https://github.com/openova-io/openova/pull/10312) | not proven yet |
| [AIP-184](plan/tickets/AIP-184.md) | Delete the charts, the bridge sidecar and their builds | [#10437](https://github.com/openova-io/openova/pull/10437) | not proven yet |
| [AIP-203](plan/tickets/AIP-203.md) | Chart platform/kagent, Blueprint file, conformance agent and check | [#10023](https://github.com/openova-io/openova/pull/10023) | not proven yet |
| [AIP-228](plan/tickets/AIP-228.md) | Console pages: incident list, incident with timeline and actions, judgements | [#10189](https://github.com/openova-io/openova/pull/10189) | not proven yet |
| [AIP-243](plan/tickets/AIP-243.md) | Scribe; the Blueprint file; the evaluation check | [#10340](https://github.com/openova-io/openova/pull/10340) | not proven yet |
| [AIP-244](plan/tickets/AIP-244.md) | Coordinator and problem-manager, with their rule functions | [#10478](https://github.com/openova-io/openova/pull/10478) | not proven yet |
| [INF-040](plan/tickets/INF-040.md) | Chart bp-kured with the node patch configuration | [#7817](https://github.com/openova-io/openova/pull/7817) | not proven yet |
| [INF-110](plan/tickets/INF-110.md) | Kinds Machine and MachineSource; inventory controller with the node source | [#7647](https://github.com/openova-io/openova/pull/7647) | not proven yet |
| [INF-170](plan/tickets/INF-170.md) | Console: Machines | [#9582](https://github.com/openova-io/openova/pull/9582) | not proven yet |
| [INF-175](plan/tickets/INF-175.md) | Browser specifications for the machine pages; check INF-G12 | [#9601](https://github.com/openova-io/openova/pull/9601) | not proven yet |
| [INF-240](plan/tickets/INF-240.md) | Blueprint bp-virtual-machine; flip INF-G03 | [#10229](https://github.com/openova-io/openova/pull/10229) | not proven yet |
| [INF-340](plan/tickets/INF-340.md) | Console: ownership and inventory health | [#10447](https://github.com/openova-io/openova/pull/10447) | not proven yet |
| [INF-490](plan/tickets/INF-490.md) | Policy intent routes and screens | [#10738](https://github.com/openova-io/openova/pull/10738) | not proven yet |
| [INF-520](plan/tickets/INF-520.md) | Agent tool and approval screens | [#10897](https://github.com/openova-io/openova/pull/10897) | not proven yet |
| [INF-930](plan/tickets/INF-930.md) | Source type hypervisor | [#10789](https://github.com/openova-io/openova/pull/10789) | not proven yet |
| [MIG-152](plan/tickets/MIG-152.md) | Console: Sources and Plans pages | [#11069](https://github.com/openova-io/openova/pull/11069) | not proven yet |
| [MIG-153](plan/tickets/MIG-153.md) | Console: Migrations page | [#11137](https://github.com/openova-io/openova/pull/11137) | not proven yet |
| [ACC-101](plan/tickets/ACC-101.md) | Delete the fabricated session surface in the API and the console | [#8832](https://github.com/openova-io/openova/pull/8832) | not proven yet |
| [ACC-109](plan/tickets/ACC-109.md) | Delete the fabricated session surface in the API | [#9313](https://github.com/openova-io/openova/pull/9313) | not proven yet |
| [ACC-112](plan/tickets/ACC-112.md) | Playback, the player page and the integrity checks | [#10065](https://github.com/openova-io/openova/pull/10065) | not proven yet |
| [ACC-121](plan/tickets/ACC-121.md) | Intent routes for targets and grants | [#9872](https://github.com/openova-io/openova/pull/9872) | not proven yet |
| [ACC-122](plan/tickets/ACC-122.md) | Console: targets, requests, approvals, sessions | [#10059](https://github.com/openova-io/openova/pull/10059) | not proven yet |
| [ACC-123](plan/tickets/ACC-123.md) | The console pod shell opens an access session | [#10341](https://github.com/openova-io/openova/pull/10341) | not proven yet |
| [ACC-131](plan/tickets/ACC-131.md) | Kind ssh with signed certificates | [#10201](https://github.com/openova-io/openova/pull/10201) | not proven yet |
| [ACC-132](plan/tickets/ACC-132.md) | Kind database: PostgreSQL command-line workbench | [#10253](https://github.com/openova-io/openova/pull/10253) | not proven yet |
| [ACC-133](plan/tickets/ACC-133.md) | Organization isolation journey | [#10337](https://github.com/openova-io/openova/pull/10337) | not proven yet |
| [ACC-202](plan/tickets/ACC-202.md) | Rule file, matcher, findings | [#10416](https://github.com/openova-io/openova/pull/10416) | not proven yet |
| [ACC-204](plan/tickets/ACC-204.md) | End and hold; dispositions; review screen | [#10548](https://github.com/openova-io/openova/pull/10548) | not proven yet |
| [ACC-211](plan/tickets/ACC-211.md) | Kind web: a recorded browser per session | [#10618](https://github.com/openova-io/openova/pull/10618) | not proven yet |
| [ACC-212](plan/tickets/ACC-212.md) | Sign-in fill for web targets | [#10671](https://github.com/openova-io/openova/pull/10671) | not proven yet |
| [ACC-213](plan/tickets/ACC-213.md) | Graphical database tool | [#10780](https://github.com/openova-io/openova/pull/10780) | not proven yet |
| [ACC-230](plan/tickets/ACC-230.md) | Live observation | [#10326](https://github.com/openova-io/openova/pull/10326) | not proven yet |
| [PRD-201](plan/tickets/PRD-201.md) | bp-bge chart to the serving rules | [#8744](https://github.com/openova-io/openova/pull/8744) | not proven yet |
| [PRD-206](plan/tickets/PRD-206.md) | cortex screens | [#8473](https://github.com/openova-io/openova/pull/8473) | not proven yet |
| [PRD-209](plan/tickets/PRD-209.md) | Publish bp-cortex | [#10143](https://github.com/openova-io/openova/pull/10143) | not proven yet |
| [PRD-303](plan/tickets/PRD-303.md) | Chat front end with the user's identity | [#10366](https://github.com/openova-io/openova/pull/10366) | not proven yet |
| [PRD-304](plan/tickets/PRD-304.md) | bp-speech chart on CPU | [#8787](https://github.com/openova-io/openova/pull/8787) | not proven yet |
| [PRD-507](plan/tickets/PRD-507.md) | Publish bp-fingate and bp-fingate-sandbox | [#10348](https://github.com/openova-io/openova/pull/10348) | not proven yet |
| [PRD-604](plan/tickets/PRD-604.md) | Release payments, funds confirmation and recurring payments | [#10915](https://github.com/openova-io/openova/pull/10915) | not proven yet |
| [PRD-701](plan/tickets/PRD-701.md) | Portal: catalogue from the documents, application form, status, sandbox console | [#10469](https://github.com/openova-io/openova/pull/10469) | not proven yet |
| [PRD-702](plan/tickets/PRD-702.md) | Bank-admin screens: approvals, pins, delivery replay | [#10507](https://github.com/openova-io/openova/pull/10507) | not proven yet |
| [PRD-801](plan/tickets/PRD-801.md) | bp-ping: chart, card and function test |  | not proven yet |
| [PRD-803](plan/tickets/PRD-803.md) | bp-cinova: chart, card and function test |  | not proven yet |
| [PRD-804](plan/tickets/PRD-804.md) | bp-iogrid: chart, card and function test |  | not proven yet |
| [PRD-806](plan/tickets/PRD-806.md) | bp-arsvp: chart, card and function test | [#12039](https://github.com/openova-io/openova/pull/12039) | not proven yet |
| [ACC-642](plan/tickets/ACC-642.md) | The launch page tells the truth also after fifteen minutes and in two tabs | [#12039](https://github.com/openova-io/openova/pull/12039) | not proven yet |
| [BSS-620](plan/tickets/BSS-620.md) | A customer orders a larger plan for an Organization that exists | [#12066](https://github.com/openova-io/openova/pull/12066) | not proven yet |
| [SEC-633](plan/tickets/SEC-633.md) | The agent workspace's chart can give each agent a Pod of its own | [#11610](https://github.com/openova-io/openova/pull/11610) | not proven yet |
| [BSS-633](plan/tickets/BSS-633.md) | A person whose change has to wait reads a plain sentence | [#12022](https://github.com/openova-io/openova/pull/12022) | not proven yet |
| [ACC-654](plan/tickets/ACC-654.md) | The storefront says at once when a name is taken | [#11986](https://github.com/openova-io/openova/pull/11986) | not proven yet |
| [BSS-634](plan/tickets/BSS-634.md) | An order paid at an older billing service is still shown as placed after a new sign-in | [#11870](https://github.com/openova-io/openova/pull/11870) | not proven yet |
| [INF-634](plan/tickets/INF-634.md) | A machine that the Sovereign did not create joins it as a worker | [#12068](https://github.com/openova-io/openova/pull/12068) | not proven yet |
| [FND-657](plan/tickets/FND-657.md) | The gate judges the end of a cutover as the owner, without a login to the cluster | [#11855](https://github.com/openova-io/openova/pull/11855) | not proven yet |
| [FND-658](plan/tickets/FND-658.md) | The browser part of the gate runs each test once, stays signed in to its end, and judges each check by its own tests | [#11784](https://github.com/openova-io/openova/pull/11784) | not proven yet |
| [ACC-659](plan/tickets/ACC-659.md) | The browser tests of the access page set up their targets as the platform allows, and their viewer is a viewer | [#11784](https://github.com/openova-io/openova/pull/11784) | not proven yet |
| [FND-659](plan/tickets/FND-659.md) | The console regression tests ask for what an installation of today has | [#12029](https://github.com/openova-io/openova/pull/12029) | not proven yet |
| [AIP-631](plan/tickets/AIP-631.md) | A member of an Organization opens the agent workspace without a second sign-in | [#11793](https://github.com/openova-io/openova/pull/11793) | not proven yet |
| [SOV-727](plan/tickets/SOV-727.md) | The installation shows its owner that the parent is out: the unit that let the parent in, the parent's pull Secrets and the parent's last request | [#11855](https://github.com/openova-io/openova/pull/11855) | not proven yet |
| [FND-702](plan/tickets/FND-702.md) | Our web servers start two workers, not one per processor | [#12039](https://github.com/openova-io/openova/pull/12039) | not proven yet |
| [BSS-635](plan/tickets/BSS-635.md) | A customer pays the total he saw | [#11975](https://github.com/openova-io/openova/pull/11975) | not proven yet |
| [BSS-636](plan/tickets/BSS-636.md) | A customer reads what became of each application of his order and of his money | [#12080](https://github.com/openova-io/openova/pull/12080) | not proven yet |
| [ACC-664](plan/tickets/ACC-664.md) | The count of wrong sign-in codes keeps its place and its time everywhere | [#12039](https://github.com/openova-io/openova/pull/12039) | not proven yet |
| [BSS-640](plan/tickets/BSS-640.md) | The checkout compares the currency too, and says a refusal where it is heard | [#12029](https://github.com/openova-io/openova/pull/12029) | not proven yet |
| [BSS-642](plan/tickets/BSS-642.md) | A customer's credit is spent only in its own currency | [#12080](https://github.com/openova-io/openova/pull/12080) | not proven yet |
| [SOV-739](plan/tickets/SOV-739.md) | The record of an installation that cannot be wiped any more can be closed | [#12079](https://github.com/openova-io/openova/pull/12079) | not proven yet |
| [INF-651](plan/tickets/INF-651.md) | The page for a given server says one sentence for a server that cannot be reached | [#12079](https://github.com/openova-io/openova/pull/12079) | not proven yet |

### Merged changes that show on the next fresh install

| Task | What changes | Pull request |
|---|---|---|
| [FND-037](plan/tickets/FND-037.md) | Retire the shell verifier | [#9397](https://github.com/openova-io/openova/pull/9397) |
| [FND-142](plan/tickets/FND-142.md) | The upgrade leg | [#10954](https://github.com/openova-io/openova/pull/10954) |
| [FND-152](plan/tickets/FND-152.md) | Chart `bp-conformance` and its slot | [#9886](https://github.com/openova-io/openova/pull/9886) |
| [FND-182](plan/tickets/FND-182.md) | Scheduled etcd snapshots to the Sovereign's object store | [#9314](https://github.com/openova-io/openova/pull/9314) |
| [FND-193](plan/tickets/FND-193.md) | Remove the chart `bp-syft-grype`, its slot and its pins | [#9363](https://github.com/openova-io/openova/pull/9363) |
| [FND-203](plan/tickets/FND-203.md) | One collector pipeline per cluster | [#9279](https://github.com/openova-io/openova/pull/9279) |
| [FND-204](plan/tickets/FND-204.md) | Alerts leave the cluster as events on the bus | [#9337](https://github.com/openova-io/openova/pull/9337) |
| [FND-205](plan/tickets/FND-205.md) | Declared objectives, and the observability gate check | [#9387](https://github.com/openova-io/openova/pull/9387) |
| [FND-209](plan/tickets/FND-209.md) | The ruler evaluates every declared objective | [#9548](https://github.com/openova-io/openova/pull/9548) |
| [CLD-023](plan/tickets/CLD-023.md) | Delete the Hetzner-only Compositions, their definitions and orphan manifests | [#7652](https://github.com/openova-io/openova/pull/7652) |
| [CLD-030](plan/tickets/CLD-030.md) | Per-Organization databases use the Sovereign's storage class | [#7818](https://github.com/openova-io/openova/pull/7818) |
| [CLD-040](plan/tickets/CLD-040.md) | Run the shared render test in CI and pin a golden render | [#7127](https://github.com/openova-io/openova/pull/7127) |
| [CLD-064](plan/tickets/CLD-064.md) | Convert the adoption Composition to pipeline mode | [#8050](https://github.com/openova-io/openova/pull/8050) |
| [CLD-066](plan/tickets/CLD-066.md) | provider-opentofu v1.1.11 by digest | [#8268](https://github.com/openova-io/openova/pull/8268) |
| [CLD-068](plan/tickets/CLD-068.md) | A cloud adoption Workspace recovers after a plan that timed out | [#9062](https://github.com/openova-io/openova/pull/9062) |
| [CLD-070](plan/tickets/CLD-070.md) | Decision record and truthful contract documents | [#7129](https://github.com/openova-io/openova/pull/7129) |
| [CLD-075](plan/tickets/CLD-075.md) | Generator for the provider and profile tables | [#7309](https://github.com/openova-io/openova/pull/7309) |
| [CLD-080](plan/tickets/CLD-080.md) | Contract directory: module contract, profile schema, pack schema, conventions, two profiles | [#7297](https://github.com/openova-io/openova/pull/7297) |
| [CLD-086](plan/tickets/CLD-086.md) | local module and reduced kit | [#7481](https://github.com/openova-io/openova/pull/7481) |
| [CLD-089](plan/tickets/CLD-089.md) | Local pack: the console in the kit core, its address and an owner session file for the suite | [#7956](https://github.com/openova-io/openova/pull/7956) |
| [CLD-090](plan/tickets/CLD-090.md) | The three modules meet contract version 1; conformance tests | [#8074](https://github.com/openova-io/openova/pull/8074) |
| [CLD-092](plan/tickets/CLD-092.md) | Seal hook conformance and the profile's seal section | [#8081](https://github.com/openova-io/openova/pull/8081) |
| [CLD-113](plan/tickets/CLD-113.md) | Mesh and topology read the profile | [#7459](https://github.com/openova-io/openova/pull/7459) |
| [CLD-131](plan/tickets/CLD-131.md) | Provider substitutes move from the template into the modules (pure move) | [#8089](https://github.com/openova-io/openova/pull/8089) |
| [CLD-132](plan/tickets/CLD-132.md) | Remaining provider tests become injected inputs | [#8109](https://github.com/openova-io/openova/pull/8109) |
| [CLD-133](plan/tickets/CLD-133.md) | Secondary-region suspend keys are set for every provider | [#8430](https://github.com/openova-io/openova/pull/8430) |
| [CLD-134](plan/tickets/CLD-134.md) | The reference cloud's profile declares its user-data limit; the guard checks it | [#8010](https://github.com/openova-io/openova/pull/8010) |
| [CLD-141](plan/tickets/CLD-141.md) | Protect provider releases from pruning before they move | [#7466](https://github.com/openova-io/openova/pull/7466) |
| [CLD-142](plan/tickets/CLD-142.md) | Neutral storage gate | [#7455](https://github.com/openova-io/openova/pull/7455) |
| [CLD-143](plan/tickets/CLD-143.md) | One Velero chart | [#9765](https://github.com/openova-io/openova/pull/9765) |
| [CLD-144](plan/tickets/CLD-144.md) | Provider overlays replace provider-named flags | [#9658](https://github.com/openova-io/openova/pull/9658) |
| [CLD-146](plan/tickets/CLD-146.md) | Hetzner values leave the shared network slot; storage driver name from the profile | [#9785](https://github.com/openova-io/openova/pull/9785) |
| [CLD-147](plan/tickets/CLD-147.md) | Remove the prune protection | [#11092](https://github.com/openova-io/openova/pull/11092) |
| [CLD-151](plan/tickets/CLD-151.md) | Huawei plug-in chart; the route job leaves the shared network chart | [#10180](https://github.com/openova-io/openova/pull/10180) |
| [CLD-162](plan/tickets/CLD-162.md) | The Huawei module and adapter take installation values as inputs | [#9753](https://github.com/openova-io/openova/pull/9753) |
| [CLD-163](plan/tickets/CLD-163.md) | Installation literals leave shared charts and scripts | [#9777](https://github.com/openova-io/openova/pull/9777) |
| [CLD-165](plan/tickets/CLD-165.md) | Billing engine: the cloud endpoint is a required setting | [#9818](https://github.com/openova-io/openova/pull/9818) |
| [CLD-171](plan/tickets/CLD-171.md) | State in the bucket, encrypted; ProviderConfig cloud | [#9648](https://github.com/openova-io/openova/pull/9648) |
| [CLD-172](plan/tickets/CLD-172.md) | The ClusterProviderConfig cloud and the provisioning engine read the OpenTofu provider mirror | [#9700](https://github.com/openova-io/openova/pull/9700) |
| [CLD-173](plan/tickets/CLD-173.md) | Facts for unit modules: day2_facts, the facts ConfigMap, the join token | [#9799](https://github.com/openova-io/openova/pull/9799) |
| [CLD-174](plan/tickets/CLD-174.md) | Unit module nodepool for the local and Huawei packs, proven as plain unit Workspaces | [#9915](https://github.com/openova-io/openova/pull/9915) |
| [CLD-175](plan/tickets/CLD-175.md) | NodePool definition with its two Compositions | [#9955](https://github.com/openova-io/openova/pull/9955) |
| [CLD-176](plan/tickets/CLD-176.md) | Bootstrap unit provisioner-access: the provisioner's API-port rule leaves the bootstrap module | [#9907](https://github.com/openova-io/openova/pull/9907) |
| [CLD-177](plan/tickets/CLD-177.md) | Admission rule on the module address of a Workspace | [#9935](https://github.com/openova-io/openova/pull/9935) |
| [CLD-183](plan/tickets/CLD-183.md) | Second provider: dedicated seal volume on control-plane nodes | [#9856](https://github.com/openova-io/openova/pull/9856) |
| [CLD-184](plan/tickets/CLD-184.md) | Second provider: front doors declared by the module on host ports; the value controller leaves the schema | [#12039](https://github.com/openova-io/openova/pull/12039) |
| [CLD-185](plan/tickets/CLD-185.md) | Hetzner control-plane cloud-init with the post-back on fits the module size guard | [#7485](https://github.com/openova-io/openova/pull/7485) |
| [CLD-201](plan/tickets/CLD-201.md) | AWS bootstrap module | [#11167](https://github.com/openova-io/openova/pull/11167) |
| [CLD-202](plan/tickets/CLD-202.md) | AWS profile, adapter and overlay | [#11203](https://github.com/openova-io/openova/pull/11203) |
| [CLD-203](plan/tickets/CLD-203.md) | AWS unit module nodepool and its Composition | [#11210](https://github.com/openova-io/openova/pull/11210) |
| [CLD-212](plan/tickets/CLD-212.md) | Hard-zero directories; retire the old guard | [#11277](https://github.com/openova-io/openova/pull/11277) |
| [CLD-221](plan/tickets/CLD-221.md) | Object storage, native side: unit module day2/objectbucket and Composition objectbucket-native | [#10123](https://github.com/openova-io/openova/pull/10123) |
| [CLD-222](plan/tickets/CLD-222.md) | PostgreSQL, native side: unit module day2/postgresinstance and Composition postgresinstance-native | [#10152](https://github.com/openova-io/openova/pull/10152) |
| [SOV-020](plan/tickets/SOV-020.md) | One default for the zero-touch switch | [#7789](https://github.com/openova-io/openova/pull/7789) |
| [SOV-130](plan/tickets/SOV-130.md) | Substrate window, part 1: modules and cloud-init take the variables document | [#7363](https://github.com/openova-io/openova/pull/7363) |
| [SOV-131](plan/tickets/SOV-131.md) | Provider modules take the variables map of the upstream contract | [#7452](https://github.com/openova-io/openova/pull/7452) |
| [SOV-132](plan/tickets/SOV-132.md) | Nodes boot with a local-first registry file, a wildcard entry and the public fallback off | [#8438](https://github.com/openova-io/openova/pull/8438) |
| [SOV-133](plan/tickets/SOV-133.md) | The boot template and the provider contract take the variables document | [#7475](https://github.com/openova-io/openova/pull/7475) |
| [SOV-134](plan/tickets/SOV-134.md) | The contract keys of the variables document land in the sovereign-variables ConfigMap | [#7510](https://github.com/openova-io/openova/pull/7510) |
| [SOV-136](plan/tickets/SOV-136.md) | Nodes share the images they hold: the k3s embedded registry mirror is on from first boot | [#8541](https://github.com/openova-io/openova/pull/8541) |
| [SOV-140](plan/tickets/SOV-140.md) | Substrate window, part 2: revocable bootstrap access, peer tokens, node artifacts from the registry | [#7406](https://github.com/openova-io/openova/pull/7406) |
| [SOV-141](plan/tickets/SOV-141.md) | Each peer region gets its own handover-peer token, given to the primary once at hand-over | [#7474](https://github.com/openova-io/openova/pull/7474) |
| [SOV-142](plan/tickets/SOV-142.md) | New nodes fetch k3s, Flux and Gateway API install files from the registry, with fallback | [#8142](https://github.com/openova-io/openova/pull/8142) |
| [SOV-144](plan/tickets/SOV-144.md) | The post-back failure codes leave the exit code that the seal contract reserves | [#7778](https://github.com/openova-io/openova/pull/7778) |
| [SOV-145](plan/tickets/SOV-145.md) | Two node files that nothing reads leave first boot | [#8007](https://github.com/openova-io/openova/pull/8007) |
| [SOV-146](plan/tickets/SOV-146.md) | The child Kustomizations of first boot are also files under clusters/_template/root | [#8097](https://github.com/openova-io/openova/pull/8097) |
| [SOV-147](plan/tickets/SOV-147.md) | Duplicate keys leave the variables ConfigMap of first boot | [#10817](https://github.com/openova-io/openova/pull/10817) |
| [SOV-149](plan/tickets/SOV-149.md) | The image pre-pull leaves first boot | [#8405](https://github.com/openova-io/openova/pull/8405) |
| [SOV-151](plan/tickets/SOV-151.md) | Kit pull Secret names and the hand-over switch read the Sovereign's variables | [#7748](https://github.com/openova-io/openova/pull/7748) |
| [SOV-152](plan/tickets/SOV-152.md) | The GitHub address pins leave first boot | [#9836](https://github.com/openova-io/openova/pull/9836) |
| [SOV-153](plan/tickets/SOV-153.md) | The gz+b64 packing of the control-plane user data is removed | [#10985](https://github.com/openova-io/openova/pull/10985) |
| [SOV-154](plan/tickets/SOV-154.md) | First boot applies one root Kustomization; its children come from Git | [#8371](https://github.com/openova-io/openova/pull/8371) |
| [SOV-155](plan/tickets/SOV-155.md) | A roll of the registry never removes both copies: harbor-registry rolls one copy at a time, jobservice keeps Recreate | [#8565](https://github.com/openova-io/openova/pull/8565) |
| [SOV-160](plan/tickets/SOV-160.md) | Registry projects, the Organization Git token and the two repositories are created at install | [#7425](https://github.com/openova-io/openova/pull/7425) |
| [SOV-161](plan/tickets/SOV-161.md) | The pull robot of the local registry joins the pull secret at install | [#7808](https://github.com/openova-io/openova/pull/7808) |
| [SOV-163](plan/tickets/SOV-163.md) | The platform repositories Job runs in the primary region only and stops at once on a refused login | [#8911](https://github.com/openova-io/openova/pull/8911) |
| [SOV-175](plan/tickets/SOV-175.md) | The Sovereign object gets its writer | [#7941](https://github.com/openova-io/openova/pull/7941) |
| [SOV-240](plan/tickets/SOV-240.md) | The upstream-flip step; steps 5, 6, 7, 9 and 10 deleted | [#9900](https://github.com/openova-io/openova/pull/9900) |
| [SOV-250](plan/tickets/SOV-250.md) | registry-pivot only removes the origin endpoint | [#10684](https://github.com/openova-io/openova/pull/10684) |
| [SOV-650](plan/tickets/SOV-650.md) | Carry the wiring between two regions in a ConfigMap of its own | [#11611](https://github.com/openova-io/openova/pull/11611) |
| [SOV-310](plan/tickets/SOV-310.md) | DNS zones delegated to the Sovereign: its own zone, the webhook on its own PowerDNS, the parent's name-server and glue records | [#9348](https://github.com/openova-io/openova/pull/9348) |
| [SOV-311](plan/tickets/SOV-311.md) | The central DNS provider's key and endpoint are deleted from the kit, the modules and the Sovereign's engine | [#10569](https://github.com/openova-io/openova/pull/10569) |
| [SOV-322](plan/tickets/SOV-322.md) | Sign-in mail from the Sovereign's own server: kit slot, settings, and the parent seed deleted | [#8383](https://github.com/openova-io/openova/pull/8383) |
| [SOV-330](plan/tickets/SOV-330.md) | The pool-domain manager is used only when a parent allocates a child | [#9564](https://github.com/openova-io/openova/pull/9564) |
| [SOV-331](plan/tickets/SOV-331.md) | The planted pool-domain credential leaves a child Sovereign | [#9928](https://github.com/openova-io/openova/pull/9928) |
| [SOV-335](plan/tickets/SOV-335.md) | The variables document carries the path of the vulnerability database | [#7729](https://github.com/openova-io/openova/pull/7729) |
| [SOV-336](plan/tickets/SOV-336.md) | The registry install creates the proxy project of the vulnerability database | [#7780](https://github.com/openova-io/openova/pull/7780) |
| [SOV-337](plan/tickets/SOV-337.md) | The scanner reads the vulnerability database from the Sovereign's own registry | [#7856](https://github.com/openova-io/openova/pull/7856) |
| [SOV-342](plan/tickets/SOV-342.md) | The provider pod installs OpenTofu providers only from an OCI mirror of listed, digest-pinned packages | [#8545](https://github.com/openova-io/openova/pull/8545) |
| [SOV-410](plan/tickets/SOV-410.md) | ownership-pivot, part 1: own key, encrypted state push, plan gate | [#9855](https://github.com/openova-io/openova/pull/9855) |
| [SOV-430](plan/tickets/SOV-430.md) | Parent side of the release: release token, purge, custody scan and report | [#9864](https://github.com/openova-io/openova/pull/9864) |
| [SOV-436](plan/tickets/SOV-436.md) | No static SSH key on a Sovereign's nodes | [#10899](https://github.com/openova-io/openova/pull/10899) |
| [SOV-450](plan/tickets/SOV-450.md) | Read-only adoption and the parent's post-hand-over hooks are deleted | [#10905](https://github.com/openova-io/openova/pull/10905) |
| [SOV-510](plan/tickets/SOV-510.md) | The catalogue is the verified kit artifact | [#9752](https://github.com/openova-io/openova/pull/9752) |
| [SOV-520](plan/tickets/SOV-520.md) | release-sync: closure first, then the local tag | [#10653](https://github.com/openova-io/openova/pull/10653) |
| [SOV-530](plan/tickets/SOV-530.md) | Offline bundle load | [#10722](https://github.com/openova-io/openova/pull/10722) |
| [SOV-540](plan/tickets/SOV-540.md) | The refresh refusal and the day-two reconcilers are deleted | [#10997](https://github.com/openova-io/openova/pull/10997) |
| [SOV-720](plan/tickets/SOV-720.md) | Kubernetes upgrade by system-upgrade-controller | [#10761](https://github.com/openova-io/openova/pull/10761) |
| [SOV-721](plan/tickets/SOV-721.md) | The kit's k3s moves to v1.33.13+k3s2, whose node mirror serves imported images to its peers and gives up on a peer that does not answer | [#8934](https://github.com/openova-io/openova/pull/8934) |
| [SOV-723](plan/tickets/SOV-723.md) | Kubernetes 1.34 on every cloud and in the local pack | [#9505](https://github.com/openova-io/openova/pull/9505) |
| [SOV-724](plan/tickets/SOV-724.md) | Kubernetes 1.35 with the feature gates of the agent substrate | [#9882](https://github.com/openova-io/openova/pull/9882) |
| [SOV-730](plan/tickets/SOV-730.md) | Cloud credential rotation on schedule and on request | [#10909](https://github.com/openova-io/openova/pull/10909) |
| [SOV-740](plan/tickets/SOV-740.md) | Maintenance window on the base Workspace | [#10810](https://github.com/openova-io/openova/pull/10810) |
| [SOV-761](plan/tickets/SOV-761.md) | Kit keys are set at provisioning | [#9278](https://github.com/openova-io/openova/pull/9278) |
| [SOV-765](plan/tickets/SOV-765.md) | Ring switches by commit | [#10800](https://github.com/openova-io/openova/pull/10800) |
| [SEC-020](plan/tickets/SEC-020.md) | Random k3s server token and separate agent token | [#7178](https://github.com/openova-io/openova/pull/7178) |
| [SEC-030](plan/tickets/SEC-030.md) | etcd encryption on at first boot | [#7400](https://github.com/openova-io/openova/pull/7400) |
| [SEC-040](plan/tickets/SEC-040.md) | Bootstrap secret hygiene on the node and reflector scope | [#8221](https://github.com/openova-io/openova/pull/8221) |
| [SEC-060](plan/tickets/SEC-060.md) | Keycloak secrets no longer computable | [#8636](https://github.com/openova-io/openova/pull/8636) |
| [SEC-100](plan/tickets/SEC-100.md) | Delete the abandoned OpenBao multi-region mechanisms | [#7499](https://github.com/openova-io/openova/pull/7499) |
| [SEC-104](plan/tickets/SEC-104.md) | Unwire bootstrap-kit slot 05 | [#8033](https://github.com/openova-io/openova/pull/8033) |
| [SEC-150](plan/tickets/SEC-150.md) | Seal hook of contract C8 in the three provider packs, with its call and the provisioner staging | [#7847](https://github.com/openova-io/openova/pull/7847) |
| [SEC-152](plan/tickets/SEC-152.md) | Shared template writes the seal key files and the seal profile; seal volume on the reference pack | [#8387](https://github.com/openova-io/openova/pull/8387) |
| [SEC-153](plan/tickets/SEC-153.md) | Flux renders bootstrap Secrets from one seed: robot token, pool-domain login, DNS key, hand-over key | [#8477](https://github.com/openova-io/openova/pull/8477) |
| [SEC-154](plan/tickets/SEC-154.md) | Flux renders bootstrap Secrets from one seed: pull login, object storage | [#8502](https://github.com/openova-io/openova/pull/8502) |
| [SEC-162](plan/tickets/SEC-162.md) | OpenBao 2.7.2, static seal, self-initialisation and declared audit device, as one change | [#8460](https://github.com/openova-io/openova/pull/8460) |
| [SEC-164](plan/tickets/SEC-164.md) | The seal key is not left on a node's system disk | [#9628](https://github.com/openova-io/openova/pull/9628) |
| [SEC-181](plan/tickets/SEC-181.md) | OpenBao restore drill: a known key is read back from a restored snapshot | [#8822](https://github.com/openova-io/openova/pull/8822) |
| [SEC-197](plan/tickets/SEC-197.md) | The hand-over inputs Secret | [#9681](https://github.com/openova-io/openova/pull/9681) |
| [SEC-198](plan/tickets/SEC-198.md) | Remove the transitional cloud-credential Secrets | [#11107](https://github.com/openova-io/openova/pull/11107) |
| [SEC-211](plan/tickets/SEC-211.md) | Blueprint bp-secrets-store-csi and the injection negative check | [#8772](https://github.com/openova-io/openova/pull/8772) |
| [SEC-218](plan/tickets/SEC-218.md) | Every kit slot whose chart renders a SecretProviderClass depends on bp-secrets-store-csi | [#9045](https://github.com/openova-io/openova/pull/9045) |
| [SEC-221](plan/tickets/SEC-221.md) | Roll-out: platform/keycloak | [#9275](https://github.com/openova-io/openova/pull/9275) |
| [SEC-224](plan/tickets/SEC-224.md) | Roll-out: products/catalyst | [#10719](https://github.com/openova-io/openova/pull/10719) |
| [SEC-229](plan/tickets/SEC-229.md) | The hand-over identity may write the cloud values into each reader's prefix, and each provider pack maps its inputs to them | [#9733](https://github.com/openova-io/openova/pull/9733) |
| [SEC-231](plan/tickets/SEC-231.md) | Roll-out: platform/postgres | [#9442](https://github.com/openova-io/openova/pull/9442) |
| [SEC-233](plan/tickets/SEC-233.md) | Roll-out: platform/gitea | [#9475](https://github.com/openova-io/openova/pull/9475) |
| [SEC-234](plan/tickets/SEC-234.md) | Roll-out: platform/harbor | [#9484](https://github.com/openova-io/openova/pull/9484) |
| [SEC-235](plan/tickets/SEC-235.md) | Roll-out: platform/powerdns | [#9199](https://github.com/openova-io/openova/pull/9199) |
| [SEC-236](plan/tickets/SEC-236.md) | Roll-out: platform/powerdns-admin | [#9252](https://github.com/openova-io/openova/pull/9252) |
| [SEC-237](plan/tickets/SEC-237.md) | Slot 08 names the namespaces of shared mounted values in peerTrust.birthNamespaces | [#9120](https://github.com/openova-io/openova/pull/9120) |
| [SEC-247](plan/tickets/SEC-247.md) | Roll-out: seven driver charts with one credential Secret each | [#9827](https://github.com/openova-io/openova/pull/9827) |
| [SEC-250](plan/tickets/SEC-250.md) | PKI engine, internal issuer and mesh issuer in the primary region and on a Sovereign of one region | [#8989](https://github.com/openova-io/openova/pull/8989) |
| [SEC-252](plan/tickets/SEC-252.md) | A secondary region's issuers are signed by the primary | [#10456](https://github.com/openova-io/openova/pull/10456) |
| [SEC-255](plan/tickets/SEC-255.md) | The secrets-store driver's Blueprint proves its function: a mounted value reaches a Pod | [#9180](https://github.com/openova-io/openova/pull/9180) |
| [SEC-257](plan/tickets/SEC-257.md) | Roll-out: the billing engine's master key is mounted; its key Job is deleted | [#9267](https://github.com/openova-io/openova/pull/9267) |
| [SEC-262](plan/tickets/SEC-262.md) | External Secrets to 0.16.2 and every manifest to the v1 API | [#10860](https://github.com/openova-io/openova/pull/10860) |
| [SEC-272](plan/tickets/SEC-272.md) | Image-signature rule for platform images, in audit, verified with the release key | [#10657](https://github.com/openova-io/openova/pull/10657) |
| [SEC-274](plan/tickets/SEC-274.md) | Delete the second image verifier: kit slot 32 and platform/sigstore | [#10700](https://github.com/openova-io/openova/pull/10700) |
| [SEC-292](plan/tickets/SEC-292.md) | Keycloak, Harbor, Grafana and PowerDNS-Admin log in to the shared database with the credentials of the engine | [#9910](https://github.com/openova-io/openova/pull/9910) |
| [SEC-330](plan/tickets/SEC-330.md) | TLS on the OpenBao listener | [#11120](https://github.com/openova-io/openova/pull/11120) |
| [SEC-341](plan/tickets/SEC-341.md) | Upstream pods to injection: Keycloak | [#9308](https://github.com/openova-io/openova/pull/9308) |
| [SEC-342](plan/tickets/SEC-342.md) | Upstream pods to injection: Gitea | [#9504](https://github.com/openova-io/openova/pull/9504) |
| [SEC-343](plan/tickets/SEC-343.md) | Upstream pods to injection: Harbor | [#9516](https://github.com/openova-io/openova/pull/9516) |
| [SEC-344](plan/tickets/SEC-344.md) | Upstream pods to injection: Grafana | [#8988](https://github.com/openova-io/openova/pull/8988) |
| [SEC-345](plan/tickets/SEC-345.md) | Upstream pods to injection: PowerDNS and its administration interface | [#9307](https://github.com/openova-io/openova/pull/9307) |
| [NET-010](plan/tickets/NET-010.md) | Close peer and stale ports on the reference provider | [#7195](https://github.com/openova-io/openova/pull/7195) |
| [NET-011](plan/tickets/NET-011.md) | API port limited to declared sources | [#8055](https://github.com/openova-io/openova/pull/8055) |
| [NET-012](plan/tickets/NET-012.md) | Second provider firewall to the same rule | [#8056](https://github.com/openova-io/openova/pull/8056) |
| [NET-020](plan/tickets/NET-020.md) | Disable the k3s kube-proxy | [#7302](https://github.com/openova-io/openova/pull/7302) |
| [NET-031](plan/tickets/NET-031.md) | Stop reflecting the object-storage Secret to retired namespaces | [#7103](https://github.com/openova-io/openova/pull/7103) |
| [NET-040](plan/tickets/NET-040.md) | Remove the unwired firewall and the unused SPIRE chart | [#8027](https://github.com/openova-io/openova/pull/8027) |
| [NET-096](plan/tickets/NET-096.md) | Turn the metadata deny on in the kit | [#8127](https://github.com/openova-io/openova/pull/8127) |
| [NET-100](plan/tickets/NET-100.md) | Network registry output and validator | [#7318](https://github.com/openova-io/openova/pull/7318) |
| [NET-110](plan/tickets/NET-110.md) | Cilium base values to target | [#8207](https://github.com/openova-io/openova/pull/8207) |
| [NET-131](plan/tickets/NET-131.md) | Mesh layer from Git with the shared authority | [#9517](https://github.com/openova-io/openova/pull/9517) |
| [NET-132](plan/tickets/NET-132.md) | Mesh authentication mode cluster | [#9569](https://github.com/openova-io/openova/pull/9569) |
| [NET-140](plan/tickets/NET-140.md) | Delete mesh establishment from the API | [#10515](https://github.com/openova-io/openova/pull/10515) |
| [NET-153](plan/tickets/NET-153.md) | Allow-list of the hand-over proof's deny-egress object | [#8242](https://github.com/openova-io/openova/pull/8242) |
| [NET-162](plan/tickets/NET-162.md) | Allow rules and enforcement, ring 1 (observability and scanners) | [#9572](https://github.com/openova-io/openova/pull/9572) |
| [NET-163](plan/tickets/NET-163.md) | Allow rules and enforcement, ring 2 (platform services) | [#9614](https://github.com/openova-io/openova/pull/9614) |
| [NET-164](plan/tickets/NET-164.md) | Allow rules and enforcement, ring 3 (identity, data, edge helpers) | [#9666](https://github.com/openova-io/openova/pull/9666) |
| [NET-165](plan/tickets/NET-165.md) | Allow rules and enforcement, ring 4 (kernel) | [#9761](https://github.com/openova-io/openova/pull/9761) |
| [NET-181](plan/tickets/NET-181.md) | Edge node pool, added beside the current entry | [#10090](https://github.com/openova-io/openova/pull/10090) |
| [NET-182](plan/tickets/NET-182.md) | Gateway listeners bind on edge nodes only | [#10129](https://github.com/openova-io/openova/pull/10129) |
| [NET-183](plan/tickets/NET-183.md) | Close the old entry | [#10172](https://github.com/openova-io/openova/pull/10172) |
| [NET-184](plan/tickets/NET-184.md) | A load balancer per region | [#10217](https://github.com/openova-io/openova/pull/10217) |
| [NET-185](plan/tickets/NET-185.md) | The Sovereign's name servers answer on public port 53, over UDP and TCP, in every region | [#8595](https://github.com/openova-io/openova/pull/8595) |
| [NET-186](plan/tickets/NET-186.md) | DNS front end on the edge pool | [#10957](https://github.com/openova-io/openova/pull/10957) |
| [NET-187](plan/tickets/NET-187.md) | The Sovereign's DNS addresses answer on port 53 (NET-G19) | [#9103](https://github.com/openova-io/openova/pull/9103) |
| [NET-190](plan/tickets/NET-190.md) | Route admission by owner | [#8000](https://github.com/openova-io/openova/pull/8000) |
| [NET-200](plan/tickets/NET-200.md) | Entry failover by DNS | [#10347](https://github.com/openova-io/openova/pull/10347) |
| [NET-210](plan/tickets/NET-210.md) | Availability zone per region and a separation output | [#8104](https://github.com/openova-io/openova/pull/8104) |
| [NET-228](plan/tickets/NET-228.md) | Cutover branches, generator branch and stale comments | [#10625](https://github.com/openova-io/openova/pull/10625) |
| [NET-256](plan/tickets/NET-256.md) | The native firewall's unit module for the reference pack, proven as a plain unit Workspace | [#10351](https://github.com/openova-io/openova/pull/10351) |
| [NET-257](plan/tickets/NET-257.md) | The WebApplicationFirewall definition with waf-coraza and waf-native, and the Gateway's port move | [#10413](https://github.com/openova-io/openova/pull/10413) |
| [NET-258](plan/tickets/NET-258.md) | An hourly proof of WAF-1 and WAF-2 for each firewall writes its status | [#10667](https://github.com/openova-io/openova/pull/10667) |
| [NET-310](plan/tickets/NET-310.md) | Cilium 1.20 | [#9990](https://github.com/openova-io/openova/pull/9990) |
| [NET-322](plan/tickets/NET-322.md) | Class file, schema and conformance probe as a suite profile | [#8899](https://github.com/openova-io/openova/pull/8899) |
| [NET-323](plan/tickets/NET-323.md) | Managed cluster on the reference cloud: the cluster and its node pools from the provider pack | [#9213](https://github.com/openova-io/openova/pull/9213) |
| [NET-324](plan/tickets/NET-324.md) | First boot on a managed cluster: the platform installs and owns Cilium | [#9575](https://github.com/openova-io/openova/pull/9575) |
| [NET-325](plan/tickets/NET-325.md) | Public entry on a managed cluster: a load balancer on host ports, no NodePort | [#9630](https://github.com/openova-io/openova/pull/9630) |
| [NET-327](plan/tickets/NET-327.md) | Bootstrap kit profile for a managed cluster | [#9727](https://github.com/openova-io/openova/pull/9727) |
| [NET-331](plan/tickets/NET-331.md) | Port 80 answers the console host | [#9055](https://github.com/openova-io/openova/pull/9055) |
| [SVC-060](plan/tickets/SVC-060.md) | Function-test convention and the data charts | [#7401](https://github.com/openova-io/openova/pull/7401) |
| [SVC-130](plan/tickets/SVC-130.md) | Enable function tests on the foundation slots | [#8143](https://github.com/openova-io/openova/pull/8143) |
| [SVC-137](plan/tickets/SVC-137.md) | The function tests wait for their subject in their own region within the bound of their release | [#8529](https://github.com/openova-io/openova/pull/8529) |
| [SVC-138](plan/tickets/SVC-138.md) | Every foundation release has a function test that check SVC-G06 can read | [#8571](https://github.com/openova-io/openova/pull/8571) |
| [SVC-139](plan/tickets/SVC-139.md) | The function tests of bp-openbao, bp-reloader and bp-valkey wait for their subject within the bound | [#8552](https://github.com/openova-io/openova/pull/8552) |
| [SVC-159](plan/tickets/SVC-159.md) | The Blueprint files say what the seed says | [#8241](https://github.com/openova-io/openova/pull/8241) |
| [SVC-160](plan/tickets/SVC-160.md) | One generator, part 2: the seed becomes generated | [#8271](https://github.com/openova-io/openova/pull/8271) |
| [SVC-170](plan/tickets/SVC-170.md) | Contract C1: class and lifecycle on every Blueprint, with their readers | [#8288](https://github.com/openova-io/openova/pull/8288) |
| [SVC-220](plan/tickets/SVC-220.md) | Ring labels on the kit | [#8370](https://github.com/openova-io/openova/pull/8370) |
| [SVC-275](plan/tickets/SVC-275.md) | Platform buckets: one kit instance of bp-object-bucket | [#9184](https://github.com/openova-io/openova/pull/9184) |
| [SVC-290](plan/tickets/SVC-290.md) | Native object bucket and the swap test | [#10154](https://github.com/openova-io/openova/pull/10154) |
| [SVC-300](plan/tickets/SVC-300.md) | Catalogue choices on the Sovereign kind and the admin screen | [#10220](https://github.com/openova-io/openova/pull/10220) |
| [SVC-330](plan/tickets/SVC-330.md) | Native PostgreSQL | [#10184](https://github.com/openova-io/openova/pull/10184) |
| [CTL-041](plan/tickets/CTL-041.md) | Bootstrap-kit HelmRepository documents to source v1 | [#7492](https://github.com/openova-io/openova/pull/7492) |
| [CTL-120](plan/tickets/CTL-120.md) | Fleet intent path and its Kustomization | [#9225](https://github.com/openova-io/openova/pull/9225) |
| [CTL-130](plan/tickets/CTL-130.md) | Receiver and system webhook | [#9362](https://github.com/openova-io/openova/pull/9362) |
| [CTL-132](plan/tickets/CTL-132.md) | Ten-minute safety interval | [#9470](https://github.com/openova-io/openova/pull/9470) |
| [CTL-174](plan/tickets/CTL-174.md) | Platform placement is committed, not patched | [#9519](https://github.com/openova-io/openova/pull/9519) |
| [CTL-207](plan/tickets/CTL-207.md) | Delete the legacy overlay, the pipeline state and the second client | [#10102](https://github.com/openova-io/openova/pull/10102) |
| [CTL-208](plan/tickets/CTL-208.md) | Delete the org-tenants Flux source | [#10164](https://github.com/openova-io/openova/pull/10164) |
| [CTL-220](plan/tickets/CTL-220.md) | Batch D1: the marketplace setting from Git | [#10322](https://github.com/openova-io/openova/pull/10322) |
| [CTL-346](plan/tickets/CTL-346.md) | Kit slots 56 and 57 (flow server and emitter) leave the kit | [#8026](https://github.com/openova-io/openova/pull/8026) |
| [CTL-348](plan/tickets/CTL-348.md) | The flow host leaves the sign-in gate and the DNS name list | [#8028](https://github.com/openova-io/openova/pull/8028) |
| [CTL-620](plan/tickets/CTL-620.md) | Flux upgrade to the 2.10 line | [#9456](https://github.com/openova-io/openova/pull/9456) |
| [CTL-801](plan/tickets/CTL-801.md) | Git copy: each region's Git server has its own database, and the writer push-mirrors to every follower | [#9383](https://github.com/openova-io/openova/pull/9383) |
| [CTL-802](plan/tickets/CTL-802.md) | Promotion: a writer lease on the witness and a one-commit writer value | [#10410](https://github.com/openova-io/openova/pull/10410) |
| [CMP-036](plan/tickets/CMP-036.md) | Kit slot 27a: values document, hand-over variable, definitions on upgrade | [#7277](https://github.com/openova-io/openova/pull/7277) |
| [CMP-075](plan/tickets/CMP-075.md) | Policy files in every region's folder: the alignment function at start-up, the local pack's document kept | [#8777](https://github.com/openova-io/openova/pull/8777) |
| [CMP-079](plan/tickets/CMP-079.md) | Validate policies to ValidatingPolicy: forbid-nodeport-service and the live check that reads it | [#8942](https://github.com/openova-io/openova/pull/8942) |
| [BSS-090](plan/tickets/BSS-090.md) | The engine's bus client and outbox | [#9684](https://github.com/openova-io/openova/pull/9684) |
| [BSS-112](plan/tickets/BSS-112.md) | Enforcement runs on events; the HTTP doors are deleted | [#10435](https://github.com/openova-io/openova/pull/10435) |
| [BSS-122](plan/tickets/BSS-122.md) | On a Sovereign the engine settles invoices from the wallet | [#10198](https://github.com/openova-io/openova/pull/10198) |
| [AIP-116](plan/tickets/AIP-116.md) | Kit slot 82 and the catalog seed pin bp-axon | [#9146](https://github.com/openova-io/openova/pull/9146) |
| [AIP-141](plan/tickets/AIP-141.md) | bp-model-gateway: kit slots 81a and 81, Blueprint file and catalogue entry | [#9474](https://github.com/openova-io/openova/pull/9474) |
| [AIP-183](plan/tickets/AIP-183.md) | Delete kit slot 80 and what points at it | [#10384](https://github.com/openova-io/openova/pull/10384) |
| [AIP-201](plan/tickets/AIP-201.md) | Node preparation for the sandbox class, exactly as the spike recorded | [#8314](https://github.com/openova-io/openova/pull/8314) |
| [AIP-204](plan/tickets/AIP-204.md) | The agent platform's cluster mode in the kit, and the writer of an Organization's space | [#10268](https://github.com/openova-io/openova/pull/10268) |
| [AIP-226](plan/tickets/AIP-226.md) | bp-ops-records: chart, Blueprint file, slot 83, caller entry and check | [#10105](https://github.com/openova-io/openova/pull/10105) |
| [AIP-245](plan/tickets/AIP-245.md) | Fixer; tool propose_change; change-proposal route; change_links | [#10534](https://github.com/openova-io/openova/pull/10534) |
| [AIP-291](plan/tickets/AIP-291.md) | bp-vllm with tool-call parser, API key file and model cache on a GPU pool | [#11073](https://github.com/openova-io/openova/pull/11073) |
| [AIP-321](plan/tickets/AIP-321.md) | A Sovereign without a model sign-in reaches its parent's gateway | [#10024](https://github.com/openova-io/openova/pull/10024) |
| [INF-050](plan/tickets/INF-050.md) | Install kured | [#7846](https://github.com/openova-io/openova/pull/7846) |
| [INF-054](plan/tickets/INF-054.md) | The node maintenance window is a setting of the sovereign-admin, at night in the Sovereign's own time zone by default | [#8602](https://github.com/openova-io/openova/pull/8602) |
| [INF-055](plan/tickets/INF-055.md) | Leave the kured slot out of the local reduced kit | [#8113](https://github.com/openova-io/openova/pull/8113) |
| [INF-060](plan/tickets/INF-060.md) | Remove the reboot settings from cloud-init | [#8343](https://github.com/openova-io/openova/pull/8343) |
| [INF-160](plan/tickets/INF-160.md) | Install bp-machine-operations; flip INF-G02 | [#9235](https://github.com/openova-io/openova/pull/9235) |
| [INF-220](plan/tickets/INF-220.md) | Unit module day2/virtualmachine for the reference and local packs | [#9944](https://github.com/openova-io/openova/pull/9944) |
| [INF-230](plan/tickets/INF-230.md) | VirtualMachine definition, two Compositions, catalogue format | [#10037](https://github.com/openova-io/openova/pull/10037) |
| [INF-260](plan/tickets/INF-260.md) | Console: Virtual machines | [#10484](https://github.com/openova-io/openova/pull/10484) |
| [INF-320](plan/tickets/INF-320.md) | Sources declared and cloud-account; remaining rules; check INF-G04 | [#10369](https://github.com/openova-io/openova/pull/10369) |
| [INF-330](plan/tickets/INF-330.md) | Account source on by default, coverage rule; flip INF-G04 | [#10450](https://github.com/openova-io/openova/pull/10450) |
| [INF-420](plan/tickets/INF-420.md) | Runner SSH mode, trust on declared machines, identity rules; check INF-G05 | [#10465](https://github.com/openova-io/openova/pull/10465) |
| [INF-465](plan/tickets/INF-465.md) | Adoption of discovered machines | [#10749](https://github.com/openova-io/openova/pull/10749) |
| [INF-470](plan/tickets/INF-470.md) | VirtualMachineSnapshot and pre-patch snapshots | [#10821](https://github.com/openova-io/openova/pull/10821) |
| [MIG-124](plan/tickets/MIG-124.md) | Landing contract on the `local` pack | [#10654](https://github.com/openova-io/openova/pull/10654) |
| [ACC-010](plan/tickets/ACC-010.md) | Close the default-install exposure of the access gateway | [#8629](https://github.com/openova-io/openova/pull/8629) |
| [ACC-102](plan/tickets/ACC-102.md) | The web application, its database, the seed Job and the CronJob leave the chart | [#8849](https://github.com/openova-io/openova/pull/8849) |
| [ACC-103](plan/tickets/ACC-103.md) | The target and grant kinds, their controller and the grant life cycle | [#8858](https://github.com/openova-io/openova/pull/8858) |
| [ACC-104](plan/tickets/ACC-104.md) | Session kind and reconciler, kind pod, and the exec certificate scoped to one pod | [#9679](https://github.com/openova-io/openova/pull/9679) |
| [ACC-107](plan/tickets/ACC-107.md) | Broker, tunnel and client page: a pod session from the browser | [#9791](https://github.com/openova-io/openova/pull/9791) |
| [ACC-108](plan/tickets/ACC-108.md) | Admission and the session fence | [#9764](https://github.com/openova-io/openova/pull/9764) |
| [ACC-111](plan/tickets/ACC-111.md) | Recording store: bucket, ingest, chain, manifest, signature | [#10022](https://github.com/openova-io/openova/pull/10022) |
| [ACC-222](plan/tickets/ACC-222.md) | Kind rdp | [#10497](https://github.com/openova-io/openova/pull/10497) |
| [ACC-245](plan/tickets/ACC-245.md) | Machines as SSH targets | [#10563](https://github.com/openova-io/openova/pull/10563) |
| [ACC-250](plan/tickets/ACC-250.md) | Regional brokers | [#10848](https://github.com/openova-io/openova/pull/10848) |
| [ACC-260](plan/tickets/ACC-260.md) | Remove the shared-secret leg of the exec proxy | [#10427](https://github.com/openova-io/openova/pull/10427) |
| [PRD-208](plan/tickets/PRD-208.md) | Embeddings and rerank in the model plane: slot 42, kit key, aliases | [#9812](https://github.com/openova-io/openova/pull/9812) |
| [PRD-212](plan/tickets/PRD-212.md) | Allow file for namespace model-serving | [#9730](https://github.com/openova-io/openova/pull/9730) |
| [PRD-306](plan/tickets/PRD-306.md) | Transcription in the model plane: slot 85, kit key, alias | [#9883](https://github.com/openova-io/openova/pull/9883) |
| [PRD-511](plan/tickets/PRD-511.md) | Keycloak chart option and its kit key | [#10000](https://github.com/openova-io/openova/pull/10000) |
| [SOV-653](plan/tickets/SOV-653.md) | A release that reads Ready has Pods that the database accepts | [#11654](https://github.com/openova-io/openova/pull/11654) |
| [SOV-654](plan/tickets/SOV-654.md) | The first pull of an image takes as long as its size asks for | [#11728](https://github.com/openova-io/openova/pull/11728) |
| [SEC-643](plan/tickets/SEC-643.md) | The secret guard also reads the values of a chart and the patches of the kit | [#11809](https://github.com/openova-io/openova/pull/11809) |
| [SEC-645](plan/tickets/SEC-645.md) | The last users of the shared databases log in with credentials of the engine | [#11795](https://github.com/openova-io/openova/pull/11795) |
| [CTL-842](plan/tickets/CTL-842.md) | A value removed in the console also leaves an older installation | [#12073](https://github.com/openova-io/openova/pull/12073) |
| [SOV-660](plan/tickets/SOV-660.md) | The cutover brings every image and chart of the release into the installation's own registry | [#11724](https://github.com/openova-io/openova/pull/11724) |
| [SOV-662](plan/tickets/SOV-662.md) | The copier of Secrets survives a Secret that ends, and stays quick for months | [#12031](https://github.com/openova-io/openova/pull/12031) |
| [PRD-612](plan/tickets/PRD-612.md) | The chat model can be switched on when a Sovereign is created | [#12083](https://github.com/openova-io/openova/pull/12083) |
| [SOV-673](plan/tickets/SOV-673.md) | The cutover's copy reads the artifacts of other registries at their public origin | [#11798](https://github.com/openova-io/openova/pull/11798) |
| [SOV-674](plan/tickets/SOV-674.md) | The cutover ends with no act of the owner | [#11740](https://github.com/openova-io/openova/pull/11740) |
| [SOV-675](plan/tickets/SOV-675.md) | After the cutover the Sovereign replaces its cloud key by itself | [#11870](https://github.com/openova-io/openova/pull/11870) |
| [SOV-679](plan/tickets/SOV-679.md) | The egress hold of each region opens that region's own cloud API | [#11734](https://github.com/openova-io/openova/pull/11734) |
| [SOV-680](plan/tickets/SOV-680.md) | The egress hold proves what it says | [#11744](https://github.com/openova-io/openova/pull/11744) |
| [CTL-628](plan/tickets/CTL-628.md) | Where a cloud does not let the Sovereign replace its key, the console says so and leads the owner there | [#11870](https://github.com/openova-io/openova/pull/11870) |
| [SOV-682](plan/tickets/SOV-682.md) | The key of the etcd snapshot uploads follows a changed cloud key on every node | [#11870](https://github.com/openova-io/openova/pull/11870) |
| [SOV-683](plan/tickets/SOV-683.md) | What each cloud does with a key is measured before a Sovereign ends one | [#12039](https://github.com/openova-io/openova/pull/12039) |
| [SOV-698](plan/tickets/SOV-698.md) | The etcd snapshots in the object store are kept for each server, as decided | [#12030](https://github.com/openova-io/openova/pull/12030) |
| [FND-650](plan/tickets/FND-650.md) | A cut refuses node content that is older than its first-boot program | [#12044](https://github.com/openova-io/openova/pull/12044) |
| [INF-638](plan/tickets/INF-638.md) | The Sovereign's registry runs on arm64 | [#12039](https://github.com/openova-io/openova/pull/12039) |
| [INF-639](plan/tickets/INF-639.md) | A bare-metal machine starts from an image of our own where a cloud offers none | [#12028](https://github.com/openova-io/openova/pull/12028) |
| [INF-642](plan/tickets/INF-642.md) | The OpenTofu provider packages exist for arm64 | [#12030](https://github.com/openova-io/openova/pull/12030) |
| [SOV-703](plan/tickets/SOV-703.md) | A slow first image pull does not end the policy engine's first install | [#11755](https://github.com/openova-io/openova/pull/11755) |
| [SOV-704](plan/tickets/SOV-704.md) | The shared databases do not wait on a Continuum nobody governs | [#11756](https://github.com/openova-io/openova/pull/11756) |
| [SOV-706](plan/tickets/SOV-706.md) | A kit value that holds JSON text reaches its chart in the type Flux delivers it | [#11762](https://github.com/openova-io/openova/pull/11762) |
| [SOV-707](plan/tickets/SOV-707.md) | Only the region that writes the zone runs the record writer, and the copy of the zone sees a change at once | [#11764](https://github.com/openova-io/openova/pull/11764) |
| [SOV-708](plan/tickets/SOV-708.md) | The first step of the cutover reads the registries of the images themselves and takes what the Sovereign runs | [#11798](https://github.com/openova-io/openova/pull/11798) |
| [SOV-712](plan/tickets/SOV-712.md) | The provider packages of OpenTofu have one place in a Sovereign's own registry | [#11768](https://github.com/openova-io/openova/pull/11768) |
| [SOV-714](plan/tickets/SOV-714.md) | A provider pack of a release carries every file its infrastructure code reads | [#11768](https://github.com/openova-io/openova/pull/11768) |
| [SOV-716](plan/tickets/SOV-716.md) | A Sovereign's own infrastructure units can fetch the provider pack from its Git server | [#11768](https://github.com/openova-io/openova/pull/11768) |
| [SOV-718](plan/tickets/SOV-718.md) | A Sovereign can stand complete for some hours before its parent lets go | [#11855](https://github.com/openova-io/openova/pull/11855) |
| [NET-633](plan/tickets/NET-633.md) | The web application firewall carries every host and every upload of the shared gateway, before any installation switches it on | [#11870](https://github.com/openova-io/openova/pull/11870) |
| [NET-635](plan/tickets/NET-635.md) | One Kustomization owns the installation's Gateway: its listeners no longer flip | [#11839](https://github.com/openova-io/openova/pull/11839) |
| [SVC-666](plan/tickets/SVC-666.md) | A shared database and a shared bucket of an Organization are bound before the Application that names them starts | [#11870](https://github.com/openova-io/openova/pull/11870) |
| [CLD-205](plan/tickets/CLD-205.md) | An AWS Sovereign adds and removes workers by itself within bounds a commit sets | [#12031](https://github.com/openova-io/openova/pull/12031) |
| [FND-699](plan/tickets/FND-699.md) | The network agent's memory limit is a value of the installation | [#12039](https://github.com/openova-io/openova/pull/12039) |
| [FND-703](plan/tickets/FND-703.md) | The kit's own object store can take the login its readers have | [#12039](https://github.com/openova-io/openova/pull/12039) |
| [SOV-729](plan/tickets/SOV-729.md) | A cloud pack can hold two object-storage keys side by side | [#12013](https://github.com/openova-io/openova/pull/12013) |
| [SOV-731](plan/tickets/SOV-731.md) | A pack names its separate object-storage key, and the platform can read, switch off and end it | [#12039](https://github.com/openova-io/openova/pull/12039) |
| [SOV-732](plan/tickets/SOV-732.md) | Every node takes up a new key for its snapshots by itself, on each cloud that has a separate one | [#12083](https://github.com/openova-io/openova/pull/12083) |
| [CLD-605](plan/tickets/CLD-605.md) | An installation waits and tries again when the cloud has no public address to give | [#12023](https://github.com/openova-io/openova/pull/12023) |
| [NET-636](plan/tickets/NET-636.md) | The firewall lets every sign-in client be kept without a hand and judges addresses by host | [#12033](https://github.com/openova-io/openova/pull/12033) |
| [SEC-656](plan/tickets/SEC-656.md) | The step that brings Flux forward has the rights it needs and leaves nothing behind | [#12074](https://github.com/openova-io/openova/pull/12074) |
| [FND-713](plan/tickets/FND-713.md) | A wipe also proves that no scaling group is left, and a node's start data ends with its join | [#12039](https://github.com/openova-io/openova/pull/12039) |
| [CLD-606](plan/tickets/CLD-606.md) | A node pool with bounds shrinks, ends and grows from nothing without a hand | [#12053](https://github.com/openova-io/openova/pull/12053) |
| [INF-645](plan/tickets/INF-645.md) | The kit's own object store has one key and one bucket for each purpose | [#12075](https://github.com/openova-io/openova/pull/12075) |
| [INF-646](plan/tickets/INF-646.md) | Every reader of the kit's own object store uses the key of its purpose | [#12075](https://github.com/openova-io/openova/pull/12075) |
| [SOV-735](plan/tickets/SOV-735.md) | The snapshots of a control-plane server that is gone are cleaned up | [#12030](https://github.com/openova-io/openova/pull/12030) |
| [SOV-736](plan/tickets/SOV-736.md) | A record of how a cloud treats its keys says where and how it was measured | [#12039](https://github.com/openova-io/openova/pull/12039) |
| [SEC-662](plan/tickets/SEC-662.md) | The key of an ordered cloud bucket ends with its order | [#12039](https://github.com/openova-io/openova/pull/12039) |
| [SOV-737](plan/tickets/SOV-737.md) | The copier of Secrets touches only its own copies, and shows no value | [#12031](https://github.com/openova-io/openova/pull/12031) |
| [CLD-607](plan/tickets/CLD-607.md) | A region makes and renews the join token of its node pools with bounds | [#12068](https://github.com/openova-io/openova/pull/12068) |
| [SVC-677](plan/tickets/SVC-677.md) | Every parent domain of an installation is reserved for its own notices | [#12065](https://github.com/openova-io/openova/pull/12065) |
| [SOV-741](plan/tickets/SOV-741.md) | The change to two object-storage keys side by side is proven in the check round | [#12013](https://github.com/openova-io/openova/pull/12013) |

A further 996 merged tasks change a running service without a screen of their own; they are proven by a test on the environment.



## What was built before the baseline

Status on 13 November 2026. The baseline is the platform as it stood on 12 November 2026, after nine months of work by its agents. All work is done by agents; effort is in agent-hours and tokens, from the tasks that were actually run.

This is the ground the plan stands on. It is measured from the repository.

| | |
|---|---|
| Commits on the main branch since February 2026 | **25,978** |
| Pull requests merged | **4,464** |
| Issues closed | 1,929 |
| Blueprint charts | 100 |
| Go source files | 1,877, of which 1,032 are tests |
| Console source files | 1,139 |
| Browser test specs | 56 |
| CI workflows and guard scripts | 133 and 77 |

Against the target of this plan, that work stands at **25% built** across the 14 product areas, from 60% in billing to nothing yet in migration. The plan below is the remaining distance.

| | |
|---|---|
| Built before the baseline | **25%** of the target, by the code audit |
| Tasks of the plan delivered since | **1715 of 1814** |
| Epics in the backlog | 99, plus single fixes in 14 areas |
| Still to spend | about 75 agent-hours and 75 million tokens |
| Last feature done, six agents in parallel | about 17 Nov (72 running hours at 16 a day) |
| Releases | 6 updates of the environment and 3 fresh installs |

## Where we started and where we are, to scale

The length of a bar is the size of that area, so a long bar is a big area and a short bar a small one. Dark blue is what was already built on 12 November. Green is what has been merged since. Grey is still to do. Sizes are in agent-hours: the green and grey parts are the plan's own estimate; the dark part is scaled from the audit percentage, so it is an estimate of size, not a record of hours spent.

All 14 areas together: 25% was built before the baseline, and the target is now 95.8% built. 1265 agent-hours of the plan are merged and 75 are still to do.

![Progress per product area, to scale](dashboard/progress.svg)

| Product area | Built before | Tasks merged | Agent-hours merged | Agent-hours to do | Share of all remaining work |
|---|---:|---:|---:|---:|---:|
| Independent Sovereign | 25% | 234 of 245 | 174 | 8 | 11% |
| Delivery engine | 23% | 213 of 240 | 148 | 22 | 29% |
| Network and zones | 42% | 132 of 137 | 96 | 4 | 6% |
| Console and change through Git | 25% | 158 of 165 | 116 | 4 | 6% |
| Billing | 60% | 84 of 85 | 63 | 1 | 1% |
| Service catalogue | 35% | 126 of 135 | 94 | 6 | 9% |
| Security and secrets | 10% | 179 of 183 | 132 | 3 | 4% |
| AI and agents | 22% | 111 of 114 | 82 | 2 | 3% |
| Multi-cloud | 29% | 99 of 100 | 75 | 1 | 1% |
| Machines and virtual machines | 17% | 96 of 111 | 71 | 12 | 15% |
| Privileged access | 17% | 107 of 111 | 78 | 3 | 4% |
| Compliance | 28% | 80 of 80 | 60 | 0 | 0% |
| AI hub and open banking | 5% | 70 of 80 | 55 | 7 | 10% |
| Migration | 0% | 26 of 28 | 19 | 1 | 2% |

## Every epic, to scale

Every piece of work in the plan, grouped by product area. A large tile is one epic; a small square is one single task that belongs to no epic. The area of a tile is its size in agent-hours, so the big tiles are the big pieces of work. Green is merged: a whole green square is a merged task, and the green part of an epic tile is the share of it already merged. An epic tile shows tasks merged of tasks in the epic, and its hours. The table of every epic is further down.

![Every epic as a tile sized by effort](dashboard/epics.svg)

## The product: where it started and where it is now

Score from 0 to 100 against the target. The red, orange or yellow part is where the area stood on 12 November, measured from the code by the audit: red is a critical gap, orange a serious one, yellow partly there. The green part is what has been added since. Each row reads start → now.

The number for now is the start score plus the share of the remaining distance that is merged, counted in agent-hours. It counts work merged to the main branch. A task counts as proven only when it runs on the live environment, and the block at the top of this page says how much of it does.

![Score per product area, at the start and now](dashboard/scores.svg)

| Product area (start → now) | At the start | Target | Epics | Tasks | Agent-hours to do | Tokens to do, M | Done by |
|---|---|---|---:|---:|---:|---:|---|
| **Independent Sovereign** (25 → 97) | Installs and runs in two regions, but still depends on its parent after hand-over. | Local from first boot, owns its keys, upgrades in place, can create a child Sovereign. | 9 | 245 | 8 | 8 | 16 Nov |
| **Multi-cloud** (29 → 99) | Runs on the National Cloud and one other cloud by special cases in shared code. | A cloud is a pack of files behind one contract. A second cloud and a hyperscaler proven. Managed Kubernetes as an option. | 13 | 100 | 1 | 1 | 15 Nov |
| **Security and secrets** (10 → 98) | The vault runs, but every application credential is still stored in etcd. | Credentials are mounted from the vault into the running workload. Urgent holes closed first. | 7 | 183 | 3 | 3 | 15 Nov |
| **Network and zones** (42 → 98) | The data plane is sound. The network is open by default. | Deny by default, mesh declared in Git, edge nodes and a load balancer per region. | 6 | 137 | 4 | 4 | 16 Nov |
| **Console and change through Git** (25 → 97) | Delivery goes through Git. Most console actions write straight to the cluster. | Every change is a commit. Screens update by push. | 2 | 165 | 4 | 4 | 14 Nov |
| **Service catalogue** (35 → 96) | The bootstrap kit is real. Users cannot choose a cloud's native service. | Every Blueprint has a class. Object storage and PostgreSQL offered as native or self-hosted. | 3 | 135 | 6 | 6 | 14 Nov |
| **Compliance** (28 → 100) | 24 policies and one proven score. | Posture hub, waivers, scanner reports, runtime and resilience views, frameworks. | 8 | 80 | 0 | 0 | 13 Nov |
| **Billing** (60 → 100) | The strongest area. Works on the live environment, structurally tangled. | One plan source, metered model usage, collectors per cloud, standalone option for a cloud operator. | 7 | 85 | 1 | 1 | 14 Nov |
| **AI and agents** (22 → 98) | Four model gateways, one agent workspace, no usable metering. | One gateway with Axon as simulator, an agent runtime, metering, service-management agents. | 7 | 114 | 2 | 2 | 17 Nov |
| **Machines and virtual machines** (17 → 88) | No virtual-machine service exists. | Virtual machines, machine operations over SSH, golden images. | 8 | 111 | 12 | 12 | 16 Nov |
| **Privileged access** (17 → 97) | Access control, approval and recording are not in place yet. | Controlled sessions with approval, recording and review. | 7 | 111 | 3 | 3 | 15 Nov |
| **Migration** (0 → 93) | Nothing exists. | A migration engine with landing on the National Cloud and network extension. | 2 | 28 | 1 | 1 | 13 Nov |
| **AI hub and open banking** (5 → 89) | Scaffolds only. | AI hub with knowledge search and chat. Open banking sandbox, payments, portal. | 7 | 80 | 7 | 7 | 15 Nov |
| **Delivery engine** (23 → 90) | The acceptance suite exists. Very little is proven on the live environment. | Every feature proven by automatic checks on a real environment, twice, before it counts. | 13 | 240 | 22 | 22 | 17 Nov |

## When each product area is worked on

![Roadmap per product area](dashboard/roadmap.svg)

Dates come from a simulation of six agents over the plan's dependencies, 16 running hours a day, the environment updated every 4 hours and one fresh install a day. They are estimates.

## The backlog: every epic

<details><summary><b>Independent Sovereign</b>: 9 epics, 245 tasks, 8 agent-hours, done by 16 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| A Sovereign is local from its first boot | 32 | 32 | 0.0 | 0 | 13 Nov | 13 Nov |
| Hand-over in one short ordered step | 11 | 11 | 0.0 | 0 | 13 Nov | 13 Nov |
| Ties to the parent cut at boot | 17 | 17 | 0.0 | 0 | 13 Nov | 13 Nov |
| The Sovereign owns its own infrastructure state | 9 | 9 | 0.0 | 0 | 13 Nov | 13 Nov |
| Release channel and in-place upgrade | 7 | 7 | 0.0 | 0 | 13 Nov | 13 Nov |
| Independence proven and frozen | 2 | 2 | 0.0 | 0 | 13 Nov | 13 Nov |
| Daily operation with the parent switched off | 10 | 10 | 0.0 | 0 | 13 Nov | 13 Nov |
| Mothership mode: a Sovereign creates a child | 2 | 2 | 0.0 | 0 | 13 Nov | 13 Nov |
| Decommission, mothership rebuild, add a region | 5 | 4 | 0.5 | 0.5 | 13 Nov | 13 Nov |
| Sovereign: single fixes and lab tests | 150 | 140 | 7.6 | 7.6 | 13 Nov | 16 Nov |

</details>

<details><summary><b>Multi-cloud</b>: 13 epics, 100 tasks, 1 agent-hours, done by 15 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Dead infrastructure code removed | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| A local test cloud on every pull request | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| The provisioning engine no longer names a cloud | 10 | 10 | 0.0 | 0 | 13 Nov | 13 Nov |
| Code stops naming cloud providers | 4 | 4 | 0.0 | 0 | 13 Nov | 13 Nov |
| The console reads the cloud's profile | 5 | 5 | 0.0 | 0 | 13 Nov | 13 Nov |
| One boot template with no provider special cases | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| One overlay per cloud | 7 | 7 | 0.0 | 0 | 13 Nov | 13 Nov |
| The Huawei cloud controller runs inside the Sovereign | 2 | 2 | 0.0 | 0 | 13 Nov | 13 Nov |
| Installation settings leave the code | 7 | 7 | 0.0 | 0 | 13 Nov | 13 Nov |
| Crossplane owns node pools and infrastructure | 7 | 7 | 0.0 | 0 | 13 Nov | 13 Nov |
| Second cloud proven (Hetzner, one region) | 5 | 5 | 0.0 | 0 | 13 Nov | 13 Nov |
| A hyperscaler proven (AWS), by adding files only | 4 | 4 | 0.0 | 0 | 13 Nov | 13 Nov |
| No cloud name left in shared code | 2 | 2 | 0.0 | 0 | 13 Nov | 13 Nov |
| Cloud: single fixes and lab tests | 35 | 34 | 0.7 | 0.7 | 15 Nov | 15 Nov |

</details>

<details><summary><b>Security and secrets</b>: 7 epics, 183 tasks, 3 agent-hours, done by 15 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Vault upgraded, its seal out of etcd | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| Credentials injected into workloads, not stored in etcd | 9 | 9 | 0.0 | 0 | 13 Nov | 13 Nov |
| Injection rolled out: identity | 4 | 4 | 0.0 | 0 | 13 Nov | 13 Nov |
| Injection rolled out: data and platform services | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| Injection rolled out: remaining charts | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| External Secrets upgrade | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Third-party charts moved to injection | 5 | 5 | 0.0 | 0 | 13 Nov | 13 Nov |
| Security: urgent fixes and hardening, one by one | 144 | 140 | 3.2 | 3.2 | 13 Nov | 15 Nov |

</details>

<details><summary><b>Network and zones</b>: 6 epics, 137 tasks, 4 agent-hours, done by 16 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| The mesh between regions declared in Git | 4 | 4 | 0.0 | 0 | 13 Nov | 13 Nov |
| Edge nodes and a load balancer per region | 7 | 7 | 0.0 | 0 | 13 Nov | 13 Nov |
| Placement without the old tiers | 7 | 7 | 0.0 | 0 | 13 Nov | 13 Nov |
| A web application firewall in the path | 9 | 9 | 0.0 | 0 | 13 Nov | 13 Nov |
| Managed Kubernetes (CCE) as a cluster class | 9 | 9 | 0.0 | 0 | 13 Nov | 13 Nov |
| Deny by default in every platform namespace | 7 | 6 | 0.9 | 0.9 | 15 Nov | 15 Nov |
| Network: port closures, clean-up and single fixes | 94 | 90 | 3.4 | 3.5 | 13 Nov | 16 Nov |

</details>

<details><summary><b>Console and change through Git</b>: 2 epics, 165 tasks, 4 agent-hours, done by 14 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Epic: the intent lock | 5 | 4 | 0.7 | 0.7 | 13 Nov | 13 Nov |
| One pipeline for an Organization, every change through Git | 8 | 7 | 0.9 | 0.9 | 13 Nov | 13 Nov |
| Control plane: every screen writes through Git, one by one | 152 | 147 | 2.9 | 2.8 | 13 Nov | 14 Nov |

</details>

<details><summary><b>Service catalogue</b>: 3 epics, 135 tasks, 6 agent-hours, done by 14 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Function tests for the core services | 15 | 15 | 0.0 | 0 | 13 Nov | 13 Nov |
| Choose native or self-hosted: object storage | 8 | 8 | 0.0 | 0 | 13 Nov | 13 Nov |
| Choose native or self-hosted: PostgreSQL | 2 | 2 | 0.0 | 0 | 13 Nov | 13 Nov |
| Service model: classes on every Blueprint, single fixes | 110 | 101 | 6.4 | 6.4 | 13 Nov | 14 Nov |

</details>

<details><summary><b>Compliance</b>: 8 epics, 80 tasks, 0 agent-hours, done by 13 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Compliance posture hub | 7 | 7 | 0.0 | 0 | 13 Nov | 13 Nov |
| Policies moved to the new model | 17 | 17 | 0.0 | 0 | 13 Nov | 13 Nov |
| Enforcement mode owned in Git | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| Waivers and remediation requests | 4 | 4 | 0.0 | 0 | 13 Nov | 13 Nov |
| Scanner reports | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| Runtime security view | 2 | 2 | 0.0 | 0 | 13 Nov | 13 Nov |
| Resilience view | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Compliance frameworks | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Compliance: single fixes and screens | 32 | 32 | 0.0 | 0 | 13 Nov | 13 Nov |

</details>

<details><summary><b>Billing</b>: 7 epics, 85 tasks, 1 agent-hours, done by 14 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Billing: one source for plans and prices | 9 | 9 | 0.0 | 0 | 13 Nov | 13 Nov |
| Billing: decisions as events | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Billing: one owner per money record | 5 | 5 | 0.0 | 0 | 13 Nov | 13 Nov |
| Billing: model usage metered | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Billing: its secrets secured | 2 | 2 | 0.0 | 0 | 13 Nov | 13 Nov |
| Billing: cost collector plug-ins per cloud | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Billing: standalone for a cloud operator | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Billing: single fixes | 57 | 56 | 0.7 | 0.7 | 14 Nov | 14 Nov |

</details>

<details><summary><b>AI and agents</b>: 7 epics, 114 tasks, 2 agent-hours, done by 17 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Model gateway with Axon as simulator | 11 | 11 | 0.0 | 0 | 13 Nov | 13 Nov |
| Model usage meter | 4 | 4 | 0.0 | 0 | 13 Nov | 13 Nov |
| Old gateways retired | 5 | 5 | 0.0 | 0 | 13 Nov | 13 Nov |
| Agent runtime (kagent) | 4 | 4 | 0.0 | 0 | 13 Nov | 13 Nov |
| Operations records for agents | 9 | 9 | 0.0 | 0 | 13 Nov | 13 Nov |
| Service-management agents | 5 | 5 | 0.0 | 0 | 13 Nov | 13 Nov |
| AI platform: single fixes and lab tests | 73 | 72 | 0.9 | 0.9 | 13 Nov | 13 Nov |
| Self-hosted model serving, when GPUs exist | 3 | 1 | 1.3 | 1.3 | 16 Nov | 17 Nov |

</details>

<details><summary><b>Machines and virtual machines</b>: 8 epics, 111 tasks, 12 agent-hours, done by 16 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Machine operations on the platform's own nodes | 12 | 12 | 0.0 | 0 | 13 Nov | 13 Nov |
| Virtual machines | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| Discovery and ownership of machines | 5 | 5 | 0.0 | 0 | 13 Nov | 13 Nov |
| Light testing of machines | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| Native machine engine | 1 | 1 | 0.0 | 0 | 13 Nov | 13 Nov |
| Windows and hypervisor sources | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Operations on machines over SSH | 13 | 12 | 0.5 | 0.5 | 13 Nov | 13 Nov |
| Golden images and rotation | 4 | 0 | 3.2 | 3.2 | 13 Nov | 16 Nov |
| Machines: lab tests | 61 | 51 | 7.9 | 8.0 | 13 Nov | 16 Nov |

</details>

<details><summary><b>Privileged access</b>: 7 epics, 111 tasks, 3 agent-hours, done by 15 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Privileged access: controlled sessions | 11 | 11 | 0.0 | 0 | 13 Nov | 13 Nov |
| Privileged access: recording | 2 | 2 | 0.0 | 0 | 13 Nov | 13 Nov |
| Privileged access: requests and approvals | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Privileged access: SSH and databases | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Privileged access: session review | 5 | 5 | 0.0 | 0 | 13 Nov | 13 Nov |
| Privileged access: web and graphical workbenches | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Privileged access: Windows and RDP | 2 | 2 | 0.0 | 0 | 13 Nov | 13 Nov |
| Privileged access: urgent fixes and lab tests | 82 | 78 | 3.0 | 3.0 | 13 Nov | 15 Nov |

</details>

<details><summary><b>Migration</b>: 2 epics, 28 tasks, 1 agent-hours, done by 13 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Migration: screens | 4 | 4 | 0.0 | 0 | 13 Nov | 13 Nov |
| Migration: lab tests and single fixes | 8 | 7 | 0.7 | 0.7 | 13 Nov | 13 Nov |
| Migration engine | 16 | 15 | 0.7 | 0.7 | 13 Nov | 13 Nov |

</details>

<details><summary><b>AI hub and open banking</b>: 7 epics, 80 tasks, 7 agent-hours, done by 15 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Open banking: specification kit | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| AI hub: knowledge search without GPUs | 12 | 12 | 0.0 | 0 | 13 Nov | 13 Nov |
| AI hub: connectors, tools, chat, speech | 8 | 8 | 0.0 | 0 | 13 Nov | 13 Nov |
| Open banking: sandbox, account information | 13 | 13 | 0.0 | 0 | 13 Nov | 13 Nov |
| Open banking: payments, funds confirmation, events | 7 | 7 | 0.0 | 0 | 13 Nov | 13 Nov |
| Open banking: portal and onboarding | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Products: preparation | 26 | 21 | 3.8 | 3.9 | 13 Nov | 14 Nov |
| AI hub: GPU runtime and model choice | 5 | 0 | 3.4 | 3.3 | 14 Nov | 15 Nov |

</details>

<details><summary><b>Delivery engine</b>: 13 epics, 240 tasks, 22 agent-hours, done by 17 Nov</summary>

| Feature (epic) | Tasks | Delivered | Agent-hours | Tokens, M | Starts | Done by |
|---|---:|---:|---:|---:|---|---|
| Release rails: CI owns versions and the merge queue | 13 | 13 | 0.0 | 0 | 13 Nov | 13 Nov |
| The plan as data and the tools that guard it | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| The test gate: one list of automatic checks and their records | 8 | 8 | 0.0 | 0 | 13 Nov | 13 Nov |
| Tests run on every pull request | 8 | 8 | 0.0 | 0 | 13 Nov | 13 Nov |
| Signed releases | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Dead code removed (foundation) | 13 | 13 | 0.0 | 0 | 13 Nov | 13 Nov |
| Documents match the code | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| Releases as one automatic workflow | 4 | 4 | 0.0 | 0 | 13 Nov | 13 Nov |
| A Sovereign checks itself | 7 | 7 | 0.0 | 0 | 13 Nov | 13 Nov |
| Console regression tests as code | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| Backup and restore drills | 5 | 5 | 0.0 | 0 | 13 Nov | 13 Nov |
| One vulnerability scanner, not two | 3 | 3 | 0.0 | 0 | 13 Nov | 13 Nov |
| Observability pipeline | 6 | 6 | 0.0 | 0 | 13 Nov | 13 Nov |
| Foundation: single fixes and lab tests | 152 | 125 | 21.8 | 22.0 | 13 Nov | 17 Nov |

</details>

## Releases: which tickets ship in which batch

A product change ships in an **update** of the running environment (R). A change to first-boot files ships in a **fresh install** (F), which creates the next environment. The batch of a ticket follows from what it depends on. Environment names and dates are indicative: they move when an environment is replaced earlier or a provisioning fails.

How tickets are proven: 151 in a browser as an end user (Playwright with a screenshot), 1034 by a test on the environment, 335 by a fresh install, 294 in CI only.

<details><summary><b>R-001</b> Update of hw307 · 14 tickets · about 13 Nov</summary>

| Ticket | What it does | Proven by |
|---|---|---|
| ACC-656 | The Team page of an Organization shows its members from the real service | browser, as an end user |
| ACC-666 | An invitation ends on a stated day, and its address stays out of the logs | test on the environment |
| ACC-671 | A developer changes the Environments he was given and no others | browser, as an end user |
| AIP-633 | An agent stages a landed change of its project as an Application of its own and removes it again | test on the environment |
| CTL-852 | Of the regions that answer, the one with every row is promoted | test on the environment |
| FND-120 | W0 exit: two consecutive records on one candidate; freeze the topology surface | test on the environment |
| FND-676 | A job of a pushed workflow gets its own Pod and leaves nothing behind | test on the environment |
| INF-610 | Spike: capture and boot an image on the reference cloud and the local pack | test on the environment |
| INF-619 | The metrics server reads every node on every provider | test on the environment |
| INF-631 | The check before a creation compares the tenant's quota with the whole installation | test on the environment |
| MIG-020 | Spike: the disk-library read path and change tracking | test on the environment |
| NET-626 | A new installation has a web application firewall in front of its gateway | test on the environment |
| PRD-802 | bp-talentmesh: chart, card and function test | browser, as an end user |
| PRD-805 | bp-vcard: chart, card and function test | browser, as an end user |

</details>

<details><summary><b>R-002</b> Update of hw307 · 15 tickets · about 13 Nov · waits for R-001</summary>

| Ticket | What it does | Proven by |
|---|---|---|
| FND-677 | FIRST PIPELINE: a push to Gitea is checked on Kubernetes, start to end | test on the environment |
| FND-716 | The gate run hands the list of replaced cloud keys to the checks that read it | test on the environment |
| FND-723 | The second part of a gate run is judged by the program it ran with | test on the environment |
| MIG-114 | `vddk` reader and the library init contract | test on the environment |
| PRD-090 | Spike: serve a chat model on one accelerator node of each cloud of the pair | test on the environment |
| PRD-808 | Every product's chart takes a binding only from its own namespace | test on the environment |
| SEC-641 | An application takes only the settings its Blueprint names | browser, as an end user |
| SEC-655 | The media of a website have a storage key of their own | test on the environment |
| SOV-652 | Remove the inline fallback of the wiring between regions | test on the environment |
| SOV-684 | A separate object-storage key is replaced together with the cloud key | browser, as an end user |
| SOV-689 | Every database a Sovereign runs has an archive and a backup | test on the environment |
| SOV-940 | The Kustomize twins and the transitional keys are deleted | test on the environment |
| SVC-367 | One write address follows the primary of a Valkey pair | test on the environment |
| SVC-369 | The Valkey card of the platform declares only what its chart does | browser, as an end user |
| SVC-642 | Two changes of one Organization at the same moment never undo each other | test on the environment |

</details>

<details><summary><b>R-003</b> Update of hw307 · 9 tickets · about 14 Nov · waits for R-002</summary>

| Ticket | What it does | Proven by |
|---|---|---|
| BSS-625 | An Organization has at most one running launch | test on the environment |
| FND-685 | Lab test: an image is built in a Pod without a Docker daemon | test on the environment |
| FND-687 | Lab test: a Kubernetes test cluster starts inside a job | test on the environment |
| FND-718 | The list of replaced cloud keys belongs to one installation | test on the environment |
| PRD-401 | bp-gpu-runtime chart | test on the environment |
| SVC-368 | A Valkey instance with one replica and failover | browser, as an end user |
| SVC-633 | One address belongs to one Organization, and older records are put right | test on the environment |
| SVC-643 | The old copies of the Organization records are erased | test on the environment |
| SVC-644 | One worker owns a provisioning job, also with several copies of the service | test on the environment |

</details>

<details><summary><b>R-004</b> Update of hw307 · 4 tickets · about 14 Nov · waits for R-002, R-003</summary>

| Ticket | What it does | Proven by |
|---|---|---|
| FND-719 | The readings of an installation's cloud keys are taken without a hand | test on the environment |
| PRD-404 | Allow file for the namespace of bp-gpu-runtime | test on the environment |
| PRD-611 | The chat model server and its runtime serve a second maker's accelerator card | test on the environment |
| SVC-645 | The storefront's records survive the loss of a region | test on the environment |

</details>

<details><summary><b>F-01</b> Fresh install, creates hw308 · 16 tickets · about 15 Nov · waits for R-001, R-002, R-003, R-004</summary>

| Ticket | What it does | Proven by |
|---|---|---|
| ACC-668 | An installation that already runs loses the old seed of the sign-in secrets | fresh install |
| CLD-604 | A second tenant of the same cloud has its installation document and a machine image that starts | fresh install |
| FND-683 | An installation may ask for a node pool that grows and shrinks | fresh install |
| INF-620 | Kind MachineImage, capture module, catalogue commit | fresh install |
| INF-632 | A pool of machines names its own image and disk size | fresh install |
| INF-635 | A whole Sovereign installs on one server that exists already | fresh install |
| INF-648 | The way back from the new registry version is written and was walked once | fresh install |
| NET-166 | Enforce everywhere and delete the old policy charts | fresh install |
| NET-634 | The console's own gateway, which carries the storefront and the sign-up, has a firewall front as the shared ga | fresh install |
| PRD-403 | GPU runtime in the kit: slot 84, two kit keys, check | fresh install |
| SEC-646 | An installation in another tenant pulls from its parent over an encrypted public address | fresh install |
| SEC-664 | Each service publishes and reads only its own subjects on the message bus | fresh install |
| SOV-667 | One region in one zone on Huawei installs without a hand | fresh install |
| SOV-668 | A Sovereign can be created with three control-plane nodes in a region | fresh install |
| SOV-693 | A Sovereign watches every one of its clouds for drift | fresh install |
| SOV-697 | A region or a node added after the hand-over starts from the Sovereign alone | fresh install |

</details>

<details><summary><b>R-005</b> Update of hw308 · 3 tickets · about 15 Nov · waits for F-01</summary>

| Ticket | What it does | Proven by |
|---|---|---|
| INF-643 | The other upstream parts of the kit have an arm64 image | test on the environment |
| INF-644 | The engine installs a Sovereign on a given server from the request to the hand-over | test on the environment |
| PRD-405 | The release train provisions a GPU pool and declares gpu | test on the environment |

</details>

<details><summary><b>R-006</b> Update of hw308 · 1 tickets · about 15 Nov · waits for R-005</summary>

| Ticket | What it does | Proven by |
|---|---|---|
| PRD-402 | Choose the default self-hosted chat model by measurement | test on the environment |

</details>

<details><summary><b>F-02</b> Fresh install, creates hw309 · 10 tickets · about 16 Nov · waits for F-01, R-001, R-002, R-005, R-006</summary>

| Ticket | What it does | Proven by |
|---|---|---|
| AIP-292 | Alias document repointed to selfhosted; evaluation sets re-run | fresh install |
| FND-684 | The cluster adds a node when jobs wait and removes it when none do | fresh install |
| INF-630 | Node pools from a baked image | fresh install |
| INF-636 | The node content and the pack for a given machine work on arm64 | fresh install |
| INF-640 | Engine image-rotation; check INF-G08 | fresh install |
| INF-641 | The traffic between nodes is encrypted also where the kernel has no WireGuard | fresh install |
| INF-647 | A Sovereign on a given server needs no object store outside of it | fresh install |
| NET-637 | The firewall is measured on an installation and is then on for every new one | fresh install |
| NET-638 | The firewall in front of the console can be switched on without stopping the storefront's own work | fresh install |
| SOV-669 | An AI lab installation is created in its own tenant | fresh install |

</details>

<details><summary><b>F-03</b> Fresh install, creates hw310 · 2 tickets · about 17 Nov · waits for F-02, R-002</summary>

| Ticket | What it does | Proven by |
|---|---|---|
| AIP-293 | Delete Axon, slot 82, the credential routes and their guard entries | fresh install |
| FND-694 | Every Sovereign can offer pipelines to its Organizations | fresh install |

</details>

<details><summary><b>Merged one by one, no deployment</b> · 25 tickets</summary>

| Ticket | What it does | About |
|---|---|---|
| CTL-178 | Lock stage applications to deny | 13 Nov |
| CTL-212 | Lock stage access to deny | 13 Nov |
| CTL-213 | Lock stage environments to deny | 13 Nov |
| CTL-850 | The long test of the two-region writer runs on main by itself | 13 Nov |
| CTL-209 | Lock stage organizations to deny | 13 Nov |
| FND-624 | The browser step of the gate leaves nothing behind and hides no failure | 13 Nov |
| INF-540 | Lock stage machine-ops to deny | 13 Nov |
| FND-720 | A green night removes its own installation | 13 Nov |
| FND-721 | A night starts with a login of its own that ends with it | 13 Nov |
| SOV-265 | Lock stage flux to deny | 13 Nov |
| SOV-664 | A database password that is changed on purpose locks nobody out | 13 Nov |
| SVC-373 | The documents name no graph database as a catalog item | 13 Nov |
| CTL-264 | Take the write verbs on the Flux kinds from the roles outside Flux | 14 Nov |
| FND-679 | A pull request on GitHub starts its checks in Gitea by itself | 14 Nov |
| FND-680 | The author sees each result from Kubernetes on the GitHub pull request | 14 Nov |
| FND-681 | The 72 plain workflows run on Kubernetes beside today's runner and agree with it | 14 Nov |
| FND-682 | A pull request with plain checks is judged on Kubernetes | 14 Nov |
| FND-691 | A green pull request is merged by a service on Kubernetes | 14 Nov |
| FND-686 | Image builds of a pull request run on Kubernetes | 14 Nov |
| FND-690 | A release is built and signed by the pipeline, where no pull request can reach the key | 14 Nov |
| FND-692 | Anyone can see how long checks wait and how large the cluster is | 16 Nov |
| FND-688 | Tests that need a whole cluster run on Kubernetes, each on a node of its own | 16 Nov |
| FND-689 | The long install tests judge main after each batch, and every night | 16 Nov |
| FND-693 | The old runner is gone; the pipeline is only in Git and on Kubernetes | 16 Nov |
| FND-695 | The repository lives in Gitea, GitHub is its public copy (outline) | 16 Nov |

</details>

## Delivered since the baseline

`ACC-010`, `ACC-020`, `ACC-030`, `ACC-040`, `ACC-050`, `ACC-060`, `ACC-101`, `ACC-102`, `ACC-103`, `ACC-104`, `ACC-105`, `ACC-106`, `ACC-107`, `ACC-108`, `ACC-109`, `ACC-111`, `ACC-112`, `ACC-113`, `ACC-114`, `ACC-121`, `ACC-122`, `ACC-123`, `ACC-131`, `ACC-132`, `ACC-133`, `ACC-140`, `ACC-201`, `ACC-202`, `ACC-203`, `ACC-204`, `ACC-205`, `ACC-211`, `ACC-212`, `ACC-213`, `ACC-221`, `ACC-222`, `ACC-230`, `ACC-240`, `ACC-245`, `ACC-250`, `ACC-260`, `ACC-601`, `ACC-602`, `ACC-603`, `ACC-604`, `ACC-605`, `ACC-606`, `ACC-607`, `ACC-608`, `ACC-609`, `ACC-610`, `ACC-611`, `ACC-612`, `ACC-613`, `ACC-614`, `ACC-615`, `ACC-616`, `ACC-617`, `ACC-618`, `ACC-619`, `ACC-620`, `ACC-621`, `ACC-622`, `ACC-623`, `ACC-625`, `ACC-626`, `ACC-627`, `ACC-628`, `ACC-629`, `ACC-630`, `ACC-631`, `ACC-632`, `ACC-633`, `ACC-634`, `ACC-635`, `ACC-636`, `ACC-637`, `ACC-638`, `ACC-639`, `ACC-640`, `ACC-641`, `ACC-642`, `ACC-643`, `ACC-644`, `ACC-645`, `ACC-646`, `ACC-647`, `ACC-648`, `ACC-649`, `ACC-650`, `ACC-651`, `ACC-652`, `ACC-653`, `ACC-654`, `ACC-655`, `ACC-657`, `ACC-658`, `ACC-659`, `ACC-660`, `ACC-661`, `ACC-662`, `ACC-663`, `ACC-664`, `ACC-665`, `ACC-667`, `ACC-669`, `ACC-670`, `AIP-010`, `AIP-020`, `AIP-030`, `AIP-031`, `AIP-040`, `AIP-041`, `AIP-042`, `AIP-050`, `AIP-060`, `AIP-070`, `AIP-101`, `AIP-102`, `AIP-103`, `AIP-104`, `AIP-105`, `AIP-106`, `AIP-107`, `AIP-108`, `AIP-109`, `AIP-111`, `AIP-112`, `AIP-113`, `AIP-114`, `AIP-115`, `AIP-116`, `AIP-120`, `AIP-130`, `AIP-131`, `AIP-135`, `AIP-140`, `AIP-141`, `AIP-145`, `AIP-150`, `AIP-151`, `AIP-152`, `AIP-153`, `AIP-154`, `AIP-155`, `AIP-156`, `AIP-157`, `AIP-158`, `AIP-159`, `AIP-160`, `AIP-170`, `AIP-171`, `AIP-181`, `AIP-182`, `AIP-183`, `AIP-184`, `AIP-185`, `AIP-190`, `AIP-201`, `AIP-202`, `AIP-203`, `AIP-204`, `AIP-221`, `AIP-222`, `AIP-223`, `AIP-224`, `AIP-225`, `AIP-226`, `AIP-227`, `AIP-228`, `AIP-229`, `AIP-241`, `AIP-242`, `AIP-243`, `AIP-244`, `AIP-245`, `AIP-250`, `AIP-270`, `AIP-275`, `AIP-280`, `AIP-285`, `AIP-291`, `AIP-320`, `AIP-321`, `AIP-601`, `AIP-602`, `AIP-603`, `AIP-604`, `AIP-605`, `AIP-606`, `AIP-607`, `AIP-608`, `AIP-609`, `AIP-610`, `AIP-611`, `AIP-612`, `AIP-613`, `AIP-615`, `AIP-616`, `AIP-617`, `AIP-618`, `AIP-619`, `AIP-620`, `AIP-621`, `AIP-622`, `AIP-623`, `AIP-624`, `AIP-625`, `AIP-626`, `AIP-627`, `AIP-628`, `AIP-629`, `AIP-630`, `AIP-631`, `AIP-632`, `AIP-634`, `AIP-635`, `AIP-636`, `BSS-010`, `BSS-020`, `BSS-030`, `BSS-035`, `BSS-040`, `BSS-050`, `BSS-060`, `BSS-070`, `BSS-071`, `BSS-090`, `BSS-101`, `BSS-102`, `BSS-103`, `BSS-104`, `BSS-105`, `BSS-106`, `BSS-107`, `BSS-108`, `BSS-109`, `BSS-111`, `BSS-112`, `BSS-113`, `BSS-121`, `BSS-122`, `BSS-123`, `BSS-124`, `BSS-125`, `BSS-131`, `BSS-132`, `BSS-133`, `BSS-141`, `BSS-142`, `BSS-150`, `BSS-160`, `BSS-170`, `BSS-201`, `BSS-202`, `BSS-203`, `BSS-301`, `BSS-302`, `BSS-303`, `BSS-601`, `BSS-602`, `BSS-603`, `BSS-604`, `BSS-605`, `BSS-606`, `BSS-607`, `BSS-608`, `BSS-609`, `BSS-610`, `BSS-611`, `BSS-612`, `BSS-613`, `BSS-614`, `BSS-615`, `BSS-616`, `BSS-617`, `BSS-618`, `BSS-619`, `BSS-620`, `BSS-621`, `BSS-622`, `BSS-623`, `BSS-624`, `BSS-626`, `BSS-628`, `BSS-629`, `BSS-630`, `BSS-631`, `BSS-632`, `BSS-633`, `BSS-634`, `BSS-635`, `BSS-636`, `BSS-637`, `BSS-638`, `BSS-639`, `BSS-640`, `BSS-641`, `BSS-642`, `BSS-643`, `BSS-S1`, `BSS-S2`, `CLD-010`, `CLD-021`, `CLD-022`, `CLD-023`, `CLD-030`, `CLD-040`, `CLD-050`, `CLD-055`, `CLD-061`, `CLD-062`, `CLD-063`, `CLD-064`, `CLD-065`, `CLD-066`, `CLD-067`, `CLD-068`, `CLD-070`, `CLD-071`, `CLD-075`, `CLD-076`, `CLD-080`, `CLD-086`, `CLD-087`, `CLD-088`, `CLD-089`, `CLD-090`, `CLD-091`, `CLD-092`, `CLD-093`, `CLD-094`, `CLD-101`, `CLD-102`, `CLD-103`, `CLD-104`, `CLD-105`, `CLD-106`, `CLD-107`, `CLD-108`, `CLD-109`, `CLD-111`, `CLD-112`, `CLD-113`, `CLD-114`, `CLD-115`, `CLD-116`, `CLD-121`, `CLD-122`, `CLD-123`, `CLD-124`, `CLD-125`, `CLD-131`, `CLD-132`, `CLD-133`, `CLD-134`, `CLD-141`, `CLD-142`, `CLD-143`, `CLD-144`, `CLD-145`, `CLD-146`, `CLD-147`, `CLD-151`, `CLD-152`, `CLD-161`, `CLD-162`, `CLD-163`, `CLD-164`, `CLD-165`, `CLD-166`, `CLD-167`, `CLD-168`, `CLD-171`, `CLD-172`, `CLD-173`, `CLD-174`, `CLD-175`, `CLD-176`, `CLD-177`, `CLD-181`, `CLD-182`, `CLD-183`, `CLD-184`, `CLD-185`, `CLD-201`, `CLD-202`, `CLD-203`, `CLD-204`, `CLD-205`, `CLD-211`, `CLD-212`, `CLD-221`, `CLD-222`, `CLD-601`, `CLD-602`, `CLD-603`, `CLD-605`, `CLD-606`, `CLD-607`, `CLD-608`, `CMP-005`, `CMP-010`, `CMP-012`, `CMP-014`, `CMP-016`, `CMP-020`, `CMP-021`, `CMP-022`, `CMP-023`, `CMP-024`, `CMP-030`, `CMP-032`, `CMP-036`, `CMP-041`, `CMP-042`, `CMP-043`, `CMP-045`, `CMP-052`, `CMP-053`, `CMP-058`, `CMP-061`, `CMP-062`, `CMP-063`, `CMP-064`, `CMP-065`, `CMP-066`, `CMP-067`, `CMP-068`, `CMP-069`, `CMP-071`, `CMP-072`, `CMP-073`, `CMP-074`, `CMP-075`, `CMP-076`, `CMP-077`, `CMP-078`, `CMP-079`, `CMP-081`, `CMP-082`, `CMP-083`, `CMP-084`, `CMP-085`, `CMP-086`, `CMP-087`, `CMP-088`, `CMP-089`, `CMP-091`, `CMP-092`, `CMP-093`, `CMP-094`, `CMP-095`, `CMP-098`, `CMP-101`, `CMP-111`, `CMP-113`, `CMP-114`, `CMP-121`, `CMP-123`, `CMP-125`, `CMP-131`, `CMP-141`, `CMP-150`, `CMP-152`, `CMP-154`, `CMP-155`, `CMP-156`, `CMP-170`, `CMP-601`, `CMP-602`, `CMP-603`, `CMP-604`, `CMP-605`, `CMP-606`, `CMP-S1`, `CMP-S2`, `CMP-S3`, `CMP-S4`, `CMP-S5`, `CMP-S6`, `CTL-010`, `CTL-020`, `CTL-025`, `CTL-030`, `CTL-032`, `CTL-035`, `CTL-038`, `CTL-039`, `CTL-040`, `CTL-041`, `CTL-044`, `CTL-045`, `CTL-050`, `CTL-055`, `CTL-060`, `CTL-061`, `CTL-110`, `CTL-112`, `CTL-120`, `CTL-122`, `CTL-126`, `CTL-130`, `CTL-132`, `CTL-150`, `CTL-151`, `CTL-160`, `CTL-162`, `CTL-170`, `CTL-172`, `CTL-174`, `CTL-176`, `CTL-180`, `CTL-182`, `CTL-190`, `CTL-195`, `CTL-201`, `CTL-202`, `CTL-203`, `CTL-204`, `CTL-205`, `CTL-207`, `CTL-208`, `CTL-210`, `CTL-220`, `CTL-222`, `CTL-223`, `CTL-224`, `CTL-230`, `CTL-231`, `CTL-232`, `CTL-233`, `CTL-240`, `CTL-242`, `CTL-250`, `CTL-260`, `CTL-300`, `CTL-320`, `CTL-330`, `CTL-331`, `CTL-332`, `CTL-333`, `CTL-340`, `CTL-345`, `CTL-346`, `CTL-347`, `CTL-348`, `CTL-350`, `CTL-355`, `CTL-360`, `CTL-370`, `CTL-372`, `CTL-374`, `CTL-376`, `CTL-410`, `CTL-415`, `CTL-420`, `CTL-601`, `CTL-602`, `CTL-603`, `CTL-604`, `CTL-605`, `CTL-606`, `CTL-607`, `CTL-608`, `CTL-609`, `CTL-610`, `CTL-611`, `CTL-612`, `CTL-613`, `CTL-614`, `CTL-615`, `CTL-616`, `CTL-617`, `CTL-618`, `CTL-619`, `CTL-620`, `CTL-621`, `CTL-622`, `CTL-623`, `CTL-624`, `CTL-625`, `CTL-627`, `CTL-628`, `CTL-629`, `CTL-630`, `CTL-631`, `CTL-632`, `CTL-633`, `CTL-634`, `CTL-635`, `CTL-636`, `CTL-637`, `CTL-638`, `CTL-639`, `CTL-640`, `CTL-641`, `CTL-650`, `CTL-651`, `CTL-700`, `CTL-710`, `CTL-800`, `CTL-801`, `CTL-802`, `CTL-810`, `CTL-815`, `CTL-816`, `CTL-820`, `CTL-821`, `CTL-822`, `CTL-823`, `CTL-824`, `CTL-825`, `CTL-826`, `CTL-827`, `CTL-828`, `CTL-829`, `CTL-830`, `CTL-831`, `CTL-832`, `CTL-833`, `CTL-834`, `CTL-835`, `CTL-836`, `CTL-837`, `CTL-838`, `CTL-839`, `CTL-840`, `CTL-841`, `CTL-842`, `CTL-843`, `CTL-844`, `CTL-845`, `CTL-846`, `CTL-847`, `CTL-848`, `CTL-849`, `CTL-851`, `CTL-853`, `FND-001`, `FND-002`, `FND-011`, `FND-012`, `FND-013`, `FND-014`, `FND-015`, `FND-017`, `FND-018`, `FND-019`, `FND-020`, `FND-021`, `FND-022`, `FND-023`, `FND-024`, `FND-025`, `FND-026`, `FND-027`, `FND-028`, `FND-029`, `FND-031`, `FND-032`, `FND-033`, `FND-034`, `FND-035`, `FND-036`, `FND-037`, `FND-038`, `FND-039`, `FND-040`, `FND-041`, `FND-042`, `FND-043`, `FND-044`, `FND-045`, `FND-046`, `FND-051`, `FND-052`, `FND-053`, `FND-054`, `FND-055`, `FND-056`, `FND-057`, `FND-058`, `FND-059`, `FND-061`, `FND-062`, `FND-063`, `FND-064`, `FND-065`, `FND-070`, `FND-071`, `FND-072`, `FND-073`, `FND-074`, `FND-075`, `FND-076`, `FND-077`, `FND-078`, `FND-079`, `FND-080`, `FND-088`, `FND-089`, `FND-091`, `FND-092`, `FND-093`, `FND-094`, `FND-095`, `FND-096`, `FND-097`, `FND-098`, `FND-099`, `FND-101`, `FND-102`, `FND-103`, `FND-104`, `FND-105`, `FND-106`, `FND-107`, `FND-110`, `FND-130`, `FND-131`, `FND-132`, `FND-133`, `FND-134`, `FND-136`, `FND-138`, `FND-141`, `FND-142`, `FND-143`, `FND-144`, `FND-151`, `FND-152`, `FND-153`, `FND-154`, `FND-155`, `FND-156`, `FND-157`, `FND-161`, `FND-162`, `FND-163`, `FND-164`, `FND-165`, `FND-166`, `FND-171`, `FND-173`, `FND-181`, `FND-182`, `FND-183`, `FND-184`, `FND-185`, `FND-191`, `FND-192`, `FND-193`, `FND-201`, `FND-202`, `FND-203`, `FND-204`, `FND-205`, `FND-206`, `FND-207`, `FND-208`, `FND-209`, `FND-601`, `FND-603`, `FND-604`, `FND-605`, `FND-606`, `FND-607`, `FND-608`, `FND-609`, `FND-610`, `FND-611`, `FND-612`, `FND-613`, `FND-614`, `FND-615`, `FND-616`, `FND-617`, `FND-618`, `FND-620`, `FND-621`, `FND-622`, `FND-623`, `FND-625`, `FND-626`, `FND-627`, `FND-628`, `FND-629`, `FND-630`, `FND-631`, `FND-633`, `FND-634`, `FND-635`, `FND-636`, `FND-637`, `FND-638`, `FND-639`, `FND-640`, `FND-643`, `FND-645`, `FND-649`, `FND-650`, `FND-651`, `FND-652`, `FND-655`, `FND-656`, `FND-657`, `FND-658`, `FND-659`, `FND-660`, `FND-661`, `FND-662`, `FND-663`, `FND-664`, `FND-665`, `FND-666`, `FND-667`, `FND-668`, `FND-669`, `FND-670`, `FND-671`, `FND-672`, `FND-673`, `FND-674`, `FND-675`, `FND-678`, `FND-696`, `FND-697`, `FND-698`, `FND-699`, `FND-700`, `FND-701`, `FND-702`, `FND-703`, `FND-704`, `FND-705`, `FND-706`, `FND-707`, `FND-708`, `FND-709`, `FND-710`, `FND-711`, `FND-712`, `FND-713`, `FND-714`, `FND-715`, `FND-717`, `FND-722`, `FND-724`, `FND-725`, `FND-726`, `FND-900`, `INF-010`, `INF-020`, `INF-030`, `INF-040`, `INF-050`, `INF-051`, `INF-052`, `INF-053`, `INF-054`, `INF-055`, `INF-056`, `INF-057`, `INF-060`, `INF-070`, `INF-110`, `INF-112`, `INF-120`, `INF-130`, `INF-132`, `INF-133`, `INF-135`, `INF-140`, `INF-145`, `INF-160`, `INF-170`, `INF-175`, `INF-210`, `INF-220`, `INF-230`, `INF-240`, `INF-250`, `INF-260`, `INF-310`, `INF-320`, `INF-330`, `INF-340`, `INF-350`, `INF-410`, `INF-420`, `INF-430`, `INF-440`, `INF-450`, `INF-455`, `INF-460`, `INF-465`, `INF-470`, `INF-480`, `INF-490`, `INF-495`, `INF-510`, `INF-512`, `INF-513`, `INF-515`, `INF-520`, `INF-530`, `INF-601`, `INF-602`, `INF-603`, `INF-604`, `INF-605`, `INF-606`, `INF-607`, `INF-608`, `INF-609`, `INF-611`, `INF-612`, `INF-613`, `INF-614`, `INF-615`, `INF-616`, `INF-617`, `INF-618`, `INF-621`, `INF-622`, `INF-623`, `INF-624`, `INF-625`, `INF-626`, `INF-627`, `INF-628`, `INF-629`, `INF-633`, `INF-634`, `INF-637`, `INF-638`, `INF-639`, `INF-642`, `INF-645`, `INF-646`, `INF-649`, `INF-650`, `INF-651`, `INF-710`, `INF-910`, `INF-920`, `INF-930`, `MIG-010`, `MIG-030`, `MIG-050`, `MIG-060`, `MIG-101`, `MIG-102`, `MIG-111`, `MIG-112`, `MIG-113`, `MIG-120`, `MIG-121`, `MIG-122`, `MIG-123`, `MIG-124`, `MIG-125`, `MIG-126`, `MIG-127`, `MIG-128`, `MIG-129`, `MIG-151`, `MIG-152`, `MIG-153`, `MIG-156`, `MIG-170`, `MIG-180`, `MIG-601`, `NET-010`, `NET-011`, `NET-012`, `NET-013`, `NET-020`, `NET-030`, `NET-031`, `NET-032`, `NET-033`, `NET-040`, `NET-041`, `NET-042`, `NET-050`, `NET-052`, `NET-055`, `NET-060`, `NET-070`, `NET-071`, `NET-072`, `NET-080`, `NET-081`, `NET-090`, `NET-095`, `NET-096`, `NET-097`, `NET-098`, `NET-100`, `NET-102`, `NET-103`, `NET-110`, `NET-120`, `NET-121`, `NET-125`, `NET-127`, `NET-131`, `NET-132`, `NET-133`, `NET-134`, `NET-135`, `NET-140`, `NET-150`, `NET-153`, `NET-161`, `NET-162`, `NET-163`, `NET-164`, `NET-165`, `NET-170`, `NET-171`, `NET-172`, `NET-181`, `NET-182`, `NET-183`, `NET-184`, `NET-185`, `NET-186`, `NET-187`, `NET-190`, `NET-191`, `NET-192`, `NET-195`, `NET-196`, `NET-200`, `NET-210`, `NET-212`, `NET-213`, `NET-221`, `NET-222`, `NET-223`, `NET-224`, `NET-226`, `NET-227`, `NET-228`, `NET-251`, `NET-252`, `NET-253`, `NET-254`, `NET-255`, `NET-256`, `NET-257`, `NET-258`, `NET-259`, `NET-270`, `NET-280`, `NET-290`, `NET-300`, `NET-310`, `NET-321`, `NET-322`, `NET-323`, `NET-324`, `NET-325`, `NET-327`, `NET-328`, `NET-329`, `NET-330`, `NET-331`, `NET-332`, `NET-601`, `NET-602`, `NET-603`, `NET-604`, `NET-605`, `NET-606`, `NET-607`, `NET-608`, `NET-609`, `NET-610`, `NET-611`, `NET-612`, `NET-613`, `NET-614`, `NET-615`, `NET-616`, `NET-617`, `NET-618`, `NET-619`, `NET-620`, `NET-621`, `NET-622`, `NET-623`, `NET-624`, `NET-625`, `NET-627`, `NET-628`, `NET-629`, `NET-630`, `NET-631`, `NET-632`, `NET-633`, `NET-635`, `NET-636`, `PRD-010`, `PRD-020`, `PRD-030`, `PRD-040`, `PRD-050`, `PRD-060`, `PRD-061`, `PRD-070`, `PRD-080`, `PRD-101`, `PRD-102`, `PRD-103`, `PRD-104`, `PRD-105`, `PRD-106`, `PRD-201`, `PRD-202`, `PRD-203`, `PRD-204`, `PRD-205`, `PRD-206`, `PRD-207`, `PRD-208`, `PRD-209`, `PRD-210`, `PRD-211`, `PRD-212`, `PRD-301`, `PRD-302`, `PRD-303`, `PRD-304`, `PRD-305`, `PRD-306`, `PRD-307`, `PRD-308`, `PRD-501`, `PRD-502`, `PRD-503`, `PRD-504`, `PRD-505`, `PRD-506`, `PRD-507`, `PRD-508`, `PRD-509`, `PRD-510`, `PRD-511`, `PRD-512`, `PRD-513`, `PRD-601`, `PRD-602`, `PRD-603`, `PRD-604`, `PRD-605`, `PRD-606`, `PRD-607`, `PRD-608`, `PRD-609`, `PRD-610`, `PRD-612`, `PRD-613`, `PRD-701`, `PRD-702`, `PRD-703`, `PRD-800`, `PRD-801`, `PRD-803`, `PRD-804`, `PRD-806`, `PRD-809`, `PRD-810`, `SEC-005`, `SEC-006`, `SEC-010`, `SEC-020`, `SEC-030`, `SEC-040`, `SEC-060`, `SEC-061`, `SEC-071`, `SEC-073`, `SEC-080`, `SEC-090`, `SEC-095`, `SEC-096`, `SEC-100`, `SEC-103`, `SEC-104`, `SEC-105`, `SEC-110`, `SEC-115`, `SEC-120`, `SEC-125`, `SEC-126`, `SEC-127`, `SEC-130`, `SEC-135`, `SEC-140`, `SEC-150`, `SEC-152`, `SEC-153`, `SEC-154`, `SEC-161`, `SEC-162`, `SEC-163`, `SEC-164`, `SEC-170`, `SEC-180`, `SEC-181`, `SEC-190`, `SEC-192`, `SEC-196`, `SEC-197`, `SEC-198`, `SEC-200`, `SEC-201`, `SEC-205`, `SEC-207`, `SEC-211`, `SEC-212`, `SEC-213`, `SEC-214`, `SEC-216`, `SEC-217`, `SEC-218`, `SEC-219`, `SEC-221`, `SEC-222`, `SEC-223`, `SEC-224`, `SEC-225`, `SEC-226`, `SEC-227`, `SEC-228`, `SEC-229`, `SEC-231`, `SEC-232`, `SEC-233`, `SEC-234`, `SEC-235`, `SEC-236`, `SEC-237`, `SEC-238`, `SEC-239`, `SEC-242`, `SEC-244`, `SEC-246`, `SEC-247`, `SEC-248`, `SEC-249`, `SEC-250`, `SEC-251`, `SEC-252`, `SEC-253`, `SEC-254`, `SEC-255`, `SEC-256`, `SEC-257`, `SEC-258`, `SEC-259`, `SEC-261`, `SEC-262`, `SEC-263`, `SEC-264`, `SEC-265`, `SEC-271`, `SEC-272`, `SEC-273`, `SEC-274`, `SEC-275`, `SEC-280`, `SEC-290`, `SEC-291`, `SEC-292`, `SEC-300`, `SEC-310`, `SEC-330`, `SEC-335`, `SEC-341`, `SEC-342`, `SEC-343`, `SEC-344`, `SEC-345`, `SEC-346`, `SEC-601`, `SEC-602`, `SEC-603`, `SEC-604`, `SEC-605`, `SEC-606`, `SEC-607`, `SEC-608`, `SEC-609`, `SEC-610`, `SEC-611`, `SEC-612`, `SEC-613`, `SEC-614`, `SEC-615`, `SEC-616`, `SEC-617`, `SEC-618`, `SEC-619`, `SEC-620`, `SEC-621`, `SEC-622`, `SEC-623`, `SEC-624`, `SEC-625`, `SEC-626`, `SEC-627`, `SEC-628`, `SEC-629`, `SEC-630`, `SEC-631`, `SEC-632`, `SEC-633`, `SEC-634`, `SEC-635`, `SEC-636`, `SEC-637`, `SEC-638`, `SEC-639`, `SEC-640`, `SEC-643`, `SEC-644`, `SEC-645`, `SEC-647`, `SEC-648`, `SEC-649`, `SEC-650`, `SEC-651`, `SEC-652`, `SEC-653`, `SEC-654`, `SEC-656`, `SEC-657`, `SEC-658`, `SEC-659`, `SEC-660`, `SEC-661`, `SEC-662`, `SEC-663`, `SEC-665`, `SEC-666`, `SEC-667`, `SEC-668`, `SEC-669`, `SEC-670`, `SEC-671`, `SOV-010`, `SOV-020`, `SOV-030`, `SOV-035`, `SOV-040`, `SOV-050`, `SOV-060`, `SOV-070`, `SOV-080`, `SOV-090`, `SOV-110`, `SOV-120`, `SOV-121`, `SOV-130`, `SOV-131`, `SOV-132`, `SOV-133`, `SOV-134`, `SOV-135`, `SOV-136`, `SOV-137`, `SOV-138`, `SOV-139`, `SOV-140`, `SOV-141`, `SOV-142`, `SOV-143`, `SOV-144`, `SOV-145`, `SOV-146`, `SOV-147`, `SOV-148`, `SOV-149`, `SOV-150`, `SOV-151`, `SOV-152`, `SOV-153`, `SOV-154`, `SOV-155`, `SOV-160`, `SOV-161`, `SOV-162`, `SOV-163`, `SOV-170`, `SOV-171`, `SOV-175`, `SOV-180`, `SOV-181`, `SOV-182`, `SOV-183`, `SOV-190`, `SOV-210`, `SOV-212`, `SOV-220`, `SOV-225`, `SOV-230`, `SOV-231`, `SOV-240`, `SOV-241`, `SOV-242`, `SOV-250`, `SOV-260`, `SOV-270`, `SOV-310`, `SOV-311`, `SOV-320`, `SOV-321`, `SOV-322`, `SOV-323`, `SOV-330`, `SOV-331`, `SOV-335`, `SOV-336`, `SOV-337`, `SOV-338`, `SOV-340`, `SOV-341`, `SOV-342`, `SOV-343`, `SOV-344`, `SOV-405`, `SOV-410`, `SOV-420`, `SOV-430`, `SOV-435`, `SOV-436`, `SOV-437`, `SOV-440`, `SOV-450`, `SOV-510`, `SOV-520`, `SOV-521`, `SOV-522`, `SOV-523`, `SOV-530`, `SOV-540`, `SOV-601`, `SOV-602`, `SOV-603`, `SOV-604`, `SOV-605`, `SOV-606`, `SOV-607`, `SOV-608`, `SOV-609`, `SOV-610`, `SOV-611`, `SOV-612`, `SOV-613`, `SOV-614`, `SOV-615`, `SOV-616`, `SOV-617`, `SOV-618`, `SOV-620`, `SOV-621`, `SOV-622`, `SOV-623`, `SOV-624`, `SOV-625`, `SOV-626`, `SOV-627`, `SOV-628`, `SOV-629`, `SOV-630`, `SOV-631`, `SOV-632`, `SOV-633`, `SOV-634`, `SOV-635`, `SOV-636`, `SOV-637`, `SOV-638`, `SOV-639`, `SOV-640`, `SOV-641`, `SOV-642`, `SOV-643`, `SOV-644`, `SOV-645`, `SOV-646`, `SOV-647`, `SOV-648`, `SOV-649`, `SOV-650`, `SOV-651`, `SOV-653`, `SOV-654`, `SOV-655`, `SOV-656`, `SOV-657`, `SOV-658`, `SOV-659`, `SOV-660`, `SOV-661`, `SOV-662`, `SOV-663`, `SOV-665`, `SOV-666`, `SOV-670`, `SOV-671`, `SOV-672`, `SOV-673`, `SOV-674`, `SOV-675`, `SOV-676`, `SOV-677`, `SOV-678`, `SOV-679`, `SOV-680`, `SOV-681`, `SOV-682`, `SOV-683`, `SOV-685`, `SOV-686`, `SOV-687`, `SOV-688`, `SOV-690`, `SOV-691`, `SOV-692`, `SOV-694`, `SOV-695`, `SOV-696`, `SOV-698`, `SOV-699`, `SOV-701`, `SOV-702`, `SOV-703`, `SOV-704`, `SOV-705`, `SOV-706`, `SOV-707`, `SOV-708`, `SOV-709`, `SOV-710`, `SOV-711`, `SOV-712`, `SOV-713`, `SOV-714`, `SOV-715`, `SOV-716`, `SOV-717`, `SOV-718`, `SOV-719`, `SOV-720`, `SOV-721`, `SOV-722`, `SOV-723`, `SOV-724`, `SOV-727`, `SOV-728`, `SOV-729`, `SOV-730`, `SOV-731`, `SOV-732`, `SOV-733`, `SOV-734`, `SOV-735`, `SOV-736`, `SOV-737`, `SOV-738`, `SOV-739`, `SOV-740`, `SOV-741`, `SOV-750`, `SOV-760`, `SOV-761`, `SOV-765`, `SOV-810`, `SOV-820`, `SOV-910`, `SOV-920`, `SOV-930`, `SOV-970`, `SVC-010`, `SVC-020`, `SVC-030`, `SVC-040`, `SVC-041`, `SVC-060`, `SVC-070`, `SVC-080`, `SVC-090`, `SVC-100`, `SVC-110`, `SVC-120`, `SVC-125`, `SVC-130`, `SVC-135`, `SVC-136`, `SVC-137`, `SVC-138`, `SVC-139`, `SVC-140`, `SVC-150`, `SVC-159`, `SVC-160`, `SVC-161`, `SVC-162`, `SVC-163`, `SVC-164`, `SVC-166`, `SVC-170`, `SVC-180`, `SVC-185`, `SVC-190`, `SVC-200`, `SVC-205`, `SVC-210`, `SVC-220`, `SVC-230`, `SVC-250`, `SVC-260`, `SVC-261`, `SVC-270`, `SVC-275`, `SVC-280`, `SVC-290`, `SVC-300`, `SVC-315`, `SVC-320`, `SVC-330`, `SVC-340`, `SVC-350`, `SVC-360`, `SVC-365`, `SVC-366`, `SVC-370`, `SVC-371`, `SVC-372`, `SVC-601`, `SVC-602`, `SVC-603`, `SVC-604`, `SVC-605`, `SVC-606`, `SVC-607`, `SVC-608`, `SVC-609`, `SVC-610`, `SVC-611`, `SVC-612`, `SVC-613`, `SVC-614`, `SVC-615`, `SVC-616`, `SVC-617`, `SVC-618`, `SVC-619`, `SVC-620`, `SVC-621`, `SVC-622`, `SVC-623`, `SVC-624`, `SVC-625`, `SVC-626`, `SVC-627`, `SVC-628`, `SVC-629`, `SVC-630`, `SVC-631`, `SVC-632`, `SVC-634`, `SVC-635`, `SVC-636`, `SVC-637`, `SVC-638`, `SVC-639`, `SVC-640`, `SVC-641`, `SVC-646`, `SVC-647`, `SVC-648`, `SVC-649`, `SVC-651`, `SVC-652`, `SVC-653`, `SVC-654`, `SVC-655`, `SVC-656`, `SVC-658`, `SVC-659`, `SVC-660`, `SVC-661`, `SVC-662`, `SVC-663`, `SVC-664`, `SVC-665`, `SVC-666`, `SVC-667`, `SVC-668`, `SVC-669`, `SVC-670`, `SVC-671`, `SVC-672`, `SVC-673`, `SVC-674`, `SVC-675`, `SVC-676`, `SVC-677`.

The same page with hover and filters is the file `north-star-dashboard.html` beside this one: download it and open it in a browser.
