# self-sovereign-cutover chart: design notes of the templates

Everything the chart packages is stored in every Helm release Secret, whose data
Kubernetes caps at 1048576 bytes (scripts/check-helm-release-payload-size.py,
#6004), and the lines of `templates/` may only shrink
(scripts/check-lifecycle-ratchets.sh). A long header comment of a template is paid
for in both. The notes below were those header comments, moved here word for word;
each template keeps one comment line that names its section. `.helmignore` keeps
this file out of the package, as it does README.md and tests/.

## templates/05-upstream-flip-job.yaml

Two choices of the step (SOV-240) that its header states without the reason:

- source-controller is restarted by the step itself, through a pod-template
  annotation that carries the hash of the chain, and the step waits for the new
  pod Ready before it commits. The reloader (slot 28) is not used: its own chart
  is pulled by source-controller, it acts on a change of a Secret but not on its
  creation (reloadOnCreate is false in reloader 2.2.11 and the platform's values
  leave it so), and the step must know the new pod trusts the chain before any
  source moves. The hash makes a repeat run restart nothing.
- The chain is written also when the registry's certificate is publicly
  trusted. An added anchor changes no chain the system roots already verify,
  and the certificate renewed next may come from a staging issuer.

## The chain of steps (SOV-260)

The cutover has six steps by design. Four are built and rendered by this chart,
run in the order of their `bp.openova.io/cutover-order` label:

| Order | Step | Template |
|---|---|---|
| 1 | harbor-prewarm | `03-harbor-prewarm-job.yaml` |
| 2 | registry-pivot | `04-registry-pivot-daemonset.yaml` |
| 3 | upstream-flip | `05-upstream-flip-job.yaml` |
| 4 | egress-block-test | `08-egress-block-test-job.yaml` |

The other two steps of the design, ownership-pivot and parent-release, belong
to other stories and are not built yet; nothing in this chart renders them, and
`09-cutover-status-configmap.yaml` seeds `totalSteps: "4"`.

Step 3 copies the release's closure with `sovereign-ops closure-copy`: every
chart and image the release names, read from the release itself. It replaces
the enumerations derived from what was installed (the live HelmReleases, the
bootstrap-kit pins in the local Gitea mirror, the catalog chart set and the
offline-mirror resolver of the former 03a, 03b and 03c), and the steps that
mirrored the repository into the local Gitea, created the Harbor projects and
minted the Gitea token (the former 01, 02 and 09, with the mirror re-sync
CronJob and the Gitea admin Secret bridge). The secondary region's prewarm
script calls the same command.

Before it copies anything, step 3 checks that its image carries the command
(`sovereign-ops closure-copy --help` lists `-list-charts`). An image that
predates the command stops the step with one sentence naming the image and
what it lacks; nothing is copied or deleted, and the cutover stops at step 3.

`release-base-configmap.yaml` renders `cutover-release`, the base the release
mechanism (`files/release/`) runs its delivery from: the pod spec of the
release container and the follower Job. It carries no cutover-order label, so it
is not a step and the sequencer never selects it.
