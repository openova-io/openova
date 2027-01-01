# ADR-0059 — A Git mirror asks before it pushes: a follower region that is ahead is left as it is and named, and the sovereign-admin decides which copy is right

Status: Accepted
Date: 2026-12-28
Supersedes: ADR-0027 in part: in R6, that the mirror overwrites the returned region's default branches; and in the open points 2 and 3, that R6 overwrites the commits only the returned region holds. Everything else in ADR-0027 stays in force.

Written with CTL-835 for what CTL-615 built. The platform's maintainers decided it; it was not a decision of the founder. ADR-0027 left open whether commits that only a returned region holds are kept before they are overwritten. This record answers that: they are kept.

## Context

- By ADR-0027 R2 the writer region's Git server copies every repository to each follower region with Gitea's push mirror. Gitea runs `git push --mirror`, which forces: a branch that differs is replaced, and a branch or tag that the writer does not have is deleted.
- A region that was the writer, was lost and comes back is a follower by R6. It may hold commits that its last push did not deliver (open point 2) or that a person made on it during the partition (open point 3). The first push of the new writer would have removed them without a word.
- Two copies that both moved on cannot be put in order by a program. The time of a commit is what its author's machine said, and the longer history is not the right one for that reason.

The data pattern is one writer with asynchronous copies. In CAP terms the pair stays available on the writer's side during a partition, and the copies may differ after it. This record decides what happens to that difference: it is detected and shown, not resolved by "the last writer wins".

## Decision

| # | Decision |
|---|---|
| M1 | **The follower is read before every push.** Git on the writer's Git server runs the hook `pre-push` before it sends anything, whoever asked for the push: a commit, the interval, a controller or the backfill. The hook reads every ref the follower holds and asks whether this Git server has the commit behind it. Branches, tags and the refs of pull requests all count, because a mirror push deletes every ref the writer lacks. |
| M2 | **A follower that is ahead is left as it is.** It is ahead when it holds at least one commit that the writer's Git server does not have. Then nothing of that repository is pushed to that follower, also not the branches that agree. Other repositories and other followers are not held. |
| M3 | **What cannot be read is not overwritten.** When the follower's refs cannot be read or compared, nothing is pushed. |
| M4 | **The writer stays the writer.** A held mirror moves neither the writer lease (R3) nor the value of the writer region (R4). Until the case is decided the writer's copy is the one the platform works from, and the follower's copy is evidence. |
| M5 | **The sovereign-admin decides which copy is right, for each repository, and says so in Git.** To keep the follower's commit, it is brought to the writer's Git server, on any branch; whether it is then merged is an ordinary review there. To give it up, the ref is removed or set back on the follower. No program chooses, no time limit decides, and there is no switch that pushes anyway. |
| M6 | **The mirror resumes by itself.** The follower reconcile of the organization-controller asks for a held push again at each pass, every ten minutes by default. Once the writer has every commit the follower holds, the push goes through. Nobody has to restart or confirm anything. |
| M7 | **Until then the installation names the case as a fault, at every pass.** The organization-controller logs a warning with the follower region, the repository, the ref and the commit, and counts the repository in `copiesRefused` of the pass. The push mirror in Gitea shows the same sentence as its last error. A follower that could not be read (M3) shows as an ordinary failed push in the last error of the mirror. |

M7 gives the last error of a push mirror one narrow use: the one sentence of the hook is recognised. Nothing else is concluded from that field, and the health of a copy stays the comparison of the default-branch heads (R2).

## Alternatives rejected

- **Overwrite, as R6 said.** It is simple and always converges, but it destroys the only copy of work that somebody was told was saved.
- **Overwrite after saving the follower's refs under another name.** The follower then converges at once, but the lost work lies where nobody looks and nothing reports it. It also needs a write on the follower that can fail between the saving and the overwrite.
- **Merge the two copies by program.** A merge of desired state that nobody read is applied to a cluster minutes later.
- **Let the newer or the longer history win.** Neither says which one is right (Context).

## Consequences

- No commit is lost through the return of a region. The price is that a held repository is no longer copied: its copy on that follower ages until the sovereign-admin has decided, and the recovery point of ADR-0027 R1 does not hold for that repository and that follower during that time. If the writer is lost then, what it accepted since the hold is not on that follower.
- A returned region may still hold the old value of the writer region (R4) in its own copy, and keeps it while that repository is held. It does not act as the writer for that, because it does not hold the writer lease (R3).
- A pull request opened on a follower holds the mirror of its repository too. Its rows in the Git server's database are still not copied (ADR-0027, open point 2); only its commits are kept.
- After a history was rewritten on the writer and its old commits were cleaned away there, a follower that is still behind can look as if it were ahead. It is then held although nothing would be lost. That is the safe side, and M5 settles it in the same way.
- The hook judges every push mirror that has a URL, so also one that somebody set up toward a Git server outside the Sovereign.
- There is no metric, no alert and no page in the console for a held mirror today. M7 names what there is.
- The commits that were on neither side after a loss, because the lost region never came back, stay lost. This record changes nothing there.

## Shipped via

- CTL-615 built M1 to M4, M6 and M7: `platform/gitea/chart/templates/mirror-hooks.yaml` and `core/controllers/pkg/gitea/followers.go`, with their tests `platform/gitea/chart/tests/mirror-hooks.sh` and `core/controllers/pkg/gitea/followers_test.go`. M5 is an act of a person and needs no code.
- CTL-835 wrote this record and names it in that code.
- Shown with real Git repositories and the rendered chart. The return of a lost region has not been shown on an installation yet.
