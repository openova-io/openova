# bp-agenity — Agenity as an OpenOva Application Blueprint (#4010)

**What it is.** **Agenity** is a multi-agent runtime + dashboard, built on the
upstream [agenity](https://github.com/agenity-org/agenity) (chepherd) daemon. **bp-agenity**
packages it as an installable OpenOva **Application Blueprint**: a User installs
it into their own **Organization** from the catalog, starts an agent on a git
repository, signs in to Claude inside the workspace with the **Organization's
own plan**, then chats with that agent. The agent reaches the **OpenOva MCP**
— with a short-lived tool identity of that Organization — to **create more
Applications in the Organization** on the User's behalf.

**Role in Catalyst.** An **Application Blueprint** (not control plane). It
installs into an Organization's Environment like any other catalog app, and
is the missing piece of the north-star self-service journey
([`docs/ledger/UAT.md`](../../docs/ledger/UAT.md) rows 218–223):
coupon → Org → passwordless PIN → install Agenity → start an agent and chat →
agent creates apps via the MCP.

See [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) for where Blueprints
sit in the model and [`docs/GLOSSARY.md`](../../docs/GLOSSARY.md) for the
Organization / Application / Blueprint canon.

> **Brand vs runtime.** *Agenity* is the OpenOva product/catalog brand. It
> packages the upstream *chepherd* multi-agent runtime daemon; the daemon's
> own contract — the `chepherd run` CLI, the `CHEPHERD_*` env vars — is passed
> through unchanged so the overlaid image keeps working. Only the product identity is rebranded.

> **Workspaces in different places.** The meeting point that joins them, with its
> relay, is a Blueprint of its own: [`products/agenity-hub`](../agenity-hub/).

## The journey this enables (UAT 218–223)

1. A User, signed into their Org (passwordless 6-digit PIN), opens the
   catalog and installs **Agenity** (this Helm chart).
2. The Application provisions: a `StatefulSet` running `chepherd run
   --headless` as the account `agenity`, a `Service`, the sign-in gate at
   `agenity.<org>.<pool>`, CSI-backed PVCs.
3. The User opens the Agenity console. The dashboard is **empty**: no agent runs
   until a person starts one. The button **Spawn** opens a wizard of six steps
   that does not go on without a git repository and, for each Claude agent, a
   Claude account. The card Built-in makes a new repository in the workspace and
   needs nothing else. One at GitHub, GitLab or Bitbucket needs an access token of
   that host (the cards Gitea and On-prem need their host opened first, see Egress
   below). In the step Accounts the User **signs in to
   Claude** with the Organization's own plan (see
   [Signing in](#signing-in-the-organizations-own-plan)). The sign-in stays on
   the workspace's persistent volume.
4. The User **chats** with the agent (Claude **Opus 5.6**, unless another model
   was picked) and asks it to "install WordPress in my org". The agent calls the
   **`create_application`** tool on the **openova MCP**, which forwards the
   workspace's tool identity to catalyst-api `POST /api/v1/org/applications`.
   The tool needs tier admin, and the identity has it only while it acts for
   a person who holds admin or owner in the Organization (see
   [The tool identity](#the-tool-identity-an-agent-token-of-at-most-one-hour)).
   The target Org is **pinned to the Organization's own Org**.
5. A new Application appears in the Org, created by the agent.

## How an agent is wired

| Concern | Wiring |
|---|---|
| **Model** | A person picks it for each agent in the wizard, which offers Claude Opus 5.6 first and always sends a model along. `agent.model` (→ `CHEPHERD_DEFAULT_MODEL` → `--model`) counts only for an agent started without one, by another agent's `spawn` tool. A change of it restarts the workspace, so it is a value for an operator and not in the order form. |
| **Model credential** | None in the chart. A person signs in inside the workspace; Claude Code keeps the sign-in in `~/.claude/.credentials.json` on the persistent volume and refreshes it there itself. No Secret, no ExternalSecret, no `ANTHROPIC_API_KEY`, nothing copied from the Sovereign. |
| **Daemon lookup** | `CHEPHERD_CLAUDE_CREDS_PATH` points the daemon at a placeholder with no refresh token, so the daemon never refreshes the sign-in itself (see below). |
| **Solo (no supervisor)** | `agent.solo: true` → `chepherd run --no-shepherd`: the daemon starts no agent of its own, and none watches the ones a person starts. |
| **Where a session runs** | A child process of the `chepherd` container. `agent.forceLocalSpawner: true` blanks the in-cluster API host, so the runtime takes its local spawner; no agent image is loaded for a container runtime in the Pod, so the spawner forks the agent directly (BareExec). That needs no added capability, no host path and no Unconfined seccomp profile. With `agentPods.enabled` an agent can have a Pod of its own instead (see Operation). |
| **openova MCP** | `CHEPHERD_EXTRA_MCP_JSON` (set by the chart) merges an `openova` MCP-server stanza into **every** spawned agent's `.mcp.json` (chepherd #4010 merge seam). A small launcher hands the tool server catalyst-api's signer key set and starts the bundled `/usr/local/bin/openova-mcp`. |
| **Tool identity** | The tool server reads its bearer from `/var/run/agenity-tools/bearer` (`OPENOVA_MCP_BEARER_FILE`) at every call; the `tool-identity` sidecar renews that file. |
| **Tool search** | `agent.toolSearch: false` sets `ENABLE_TOOL_SEARCH=false`, so the model is offered the openova tools up front, not only a search tool. |

## openova MCP — RBAC-scoped app creation

The agent's app-creation tool is the **`create_application`** tool of
[`products/openova-mcp`](../openova-mcp/README.md) (#4010 — the first
write/mutating MCP tool):

- **Tier-gated** (`MinTier=admin`). An agent token has tier developer, so a
  token without an acting person never even *sees* the tool. A token that
  acts for a person of tier admin has tier admin at the tool server, and
  catalyst-api lets it make this one mutation, `POST /api/v1/org/applications`,
  and no other (AIP-154).
- **Org-pinned** — in Organization context the `organizationRef` is forced to
  the caller's own Org; an attempt to point the environment at another Org is
  denied (`ErrForbidden`).
- **Parity** — the MCP surfaces the upstream catalyst-api status verbatim
  (incl. 403), so catalyst-api's own checks are the final word.

## Settings

The order form asks for one thing, which can be changed later under Settings of
the Application:

| Setting | Default | Notes |
|---|---|---|
| `networkPolicy.egress.extraHosts` | `[]` | Hosts the agents may reach beside the named ones (see Egress below). A change restarts nothing. |

The rest is set by the platform or by an operator, in `chart/values.yaml`:

| Knob | Default | Notes |
|---|---|---|
| `global.imageRegistry` | `""` | The Sovereign's own registry; set, every image is taken from there. |
| `agent.solo` | `true` | No supervising agent (shepherd) is started. |
| `agent.toolSearch` | `false` | `false` offers the openova tools up front (`ENABLE_TOOL_SEARCH=false`). |
| `openovaMCP.enabled` | `true` | Inject the openova MCP into spawned agents, with its tool identity. |
| `openovaMCP.context` | `organization` | Pins the MCP to the User's Org (defense in depth). |
| `toolIdentity.serviceAccount` | `agenity` | The account the workspace runs as; catalyst-api admits it for its own Organization. |
| `toolIdentity.ttlSeconds` | `3600` | The bearer's life, 60 to 3600 s; renewed every third of it. |
| `toolIdentity.actingPerson` | `""` | The person the agent acts for; empty = the Organization's owner. |
| `toolIdentity.readOnly` | `false` | `true`: the agents' tools read what the Organization has and change nothing (tier viewer, no acting person). |
| `toolIdentity.project` | `""` | A project's name: the agents' tools create and change Applications of that project only. Empty = no limit: they create, and change none. `readOnly` wins over it. |
| `toolIdentity.environment` | `""` | The one Environment the agents' tools change something in. Empty = the Organization's one Environment of its default type; with several of that type, name one. |
| `agentPods.enabled` | `false` | Agents can have a Pod of their own. Needs a workspace image of Agenity 0.18.1 or later, and `agentPods.image.tag` with that release (`v0.18.1`). An install stops while the platform's admission rule `agent-pods` or its network rule `agent-pod-fence` is missing. |
| `agentPods.name` | `""` | The program that creates these Pods, and its objects; empty = `<release>-pods`. Its account is `bp-agenity-pods` in every release, the one that the platform's admission rule names. |
| `agentPods.ask.cpu`, `.memoryMiB` | `""`, `0` | What the cluster keeps for one agent. Empty = what the program asks by itself: `500m` and `1024`. A value needs a release of Agenity after 0.36.0. `500m` at most. |
| `persistence.state.size` | `5Gi` | Runtime state and the workspace home (CSI default class — **local-path forbidden**, #3971). |

## Image

`ghcr.io/openova-io/agenity` is the **upstream Agenity (chepherd) daemon**
— built from the PUBLIC [`agenity-org/agenity`](https://github.com/agenity-org/agenity)
source — with the **`openova-mcp`** binary baked in at `/usr/local/bin/openova-mcp`
(see [`Containerfile`](Containerfile) + the
[`agenity-build.yaml`](../../.github/workflows/agenity-build.yaml) workflow).
The build context is the repo root because the openova-mcp module imports
`core/services/shared/auth` from this repo. `AGENITY_REF` pins the public
agenity daemon source ref the Containerfile builds from (#4097) — the old
private base image (`ghcr.io/agenity-org/chepherd`) is gone.

## Operation

- **Data**: two volumes, `state` and `repo`, each in the region the workspace
  runs in. Nothing copies them to another region: when that region is lost, so
  are they. Helm does not own them, so an uninstall leaves both claims in the
  namespace, and a new install under the same name takes them up again. Their
  size is fixed at the first install.
- **Scaling**: one replica, always. Two would write the same volumes and
  refresh the same sign-in. More work needs a larger `resources` block, not
  more Pods.
- **Storage**: state + per-agent repo PVCs use the cluster's **default CSI
  StorageClass** (leave `storageClass` empty). Never local-path (#3971). The
  state claim holds the daemon's data (its database, vault, teams, skills and
  messages; the chart passes it as `--state-dir`) and the workspace home
  (folder `claude-home`). A restart of the Pod keeps both. The agents that ran
  and their teams come back by themselves, Claude Code with its conversation.
  Agents that ran in an image before 0.9.17 do not: a person starts them once more
  after the update.
- **Backups**: none. The platform copies no volume of a Pod today, so what
  must not be lost belongs in a git repository. The state claim holds session
  history and the Organization's sign-in: treat a copy of it as a credential.
- **Pod security**: every Pod of the chart (the workspace and its sign-in
  gate) passes the `baseline` pod-security level: no added capability, no
  hostPath volume, no Unconfined seccomp profile, no host namespace or port.
  `chart/tests/baseline-pod-security.sh` checks each control of the level.
  The workspace Pod also passes `restricted`: every container runs as user 1000,
  without a capability and without a way to gain one. An agent can therefore not
  install a system package or start a container in the workspace. Every container
  except the workspace's own has a read-only root filesystem
  (`chart/tests/helper-containers-restricted.sh`). User 1000 is also the default
  of the image, and `fsGroup` gives it the files of an existing workspace.
- **Agents in Pods of their own** (`agentPods.enabled`, off): a small program with
  its own account creates and deletes these Pods. It may do that in the
  namespace of the release and has no other right; the workspace has none, only a
  token for this program that lasts 10 minutes. An agent's Pod (label
  `app.kubernetes.io/component: agent-pod`) reaches the workspace on the port of
  the agents' tools, where each call shows a credential, and on no other. The
  form of these Pods and what they may call outside are held by rules of the
  platform, not of this chart: leave the switch off where they are missing. An
  Organization cannot turn it on: the order form (`blueprint.yaml`) refuses
  every value under `agentPods` until the platform has both rules.
  `chart/tests/agent-pods-render.sh` and
  `chart/tests/agent-pods-network.sh` check it.
- **Multi-region**: single-region `singleton` only — Agenity is a
  per-Org control surface, not a replicated data plane.
- **Auth**: the Agenity console is reached through its sign-in gate with the
  Sovereign's Keycloak SSO (silent login). The gate asks Keycloak again every
  5 minutes while the console is in use, so it notices after 5 minutes at most that
  the person's session there has ended. From then on a page load goes through the
  sign-in, and a page that was still open closes its terminals within seconds and
  says that the person has to sign in again and load it again (before image 0.9.17
  it asked for a token). The gate sees a terminal only when it opens, so the daemon
  ends each one after 15 minutes, at most a minute more, and the page connects again
  through the gate by itself. The agent's openova MCP calls catalyst-api with the
  tool identity below — never a long-lived bearer.
- **Egress**: outside the cluster the Pod reaches named hosts only, on 443:
  those of `networkPolicy.egress.hosts` (Claude Code at work and at sign-in, the
  daemon's renewal, GitHub, GitLab and Bitbucket, and the package registries
  `registry.npmjs.org`, `pypi.org` and `files.pythonhosted.org`) and the public
  console host (tool calls and the token route). The registries are open because
  an agent that writes code installs packages, and a closed host answers with a
  timeout that does not say why. An operator closes them by setting `hosts` to
  the list without these three; a list given there replaces the default one. An
  Organization adds its own hosts, such as its git server, in
  `networkPolicy.egress.extraHosts`, for port 443 only; `chart/values.yaml` lists
  what does not work until then. The person's browser alone reaches `claude.com`,
  to sign in. With `agentPods.enabled` the workspace fetches Git for its agents,
  so it also reaches the Organization's own Git server.

## Signing in: the Organization's own plan

The workspace carries no model credential of the Sovereign. A person signs in
once, inside the workspace, with the Organization's own Claude plan:

1. Open the Agenity console and start the sign-in: in the wizard's step
   Accounts, **Connect Claude account**; it shows a `claude.com` address.
2. Open that address in the browser, sign in with the Organization's plan, and
   paste the code back into the screen.
3. Claude Code writes the sign-in to `~/.claude/.credentials.json` (mode 600)
   on the persistent volume. That file is the only copy. Claude Code
   refreshes it at `platform.claude.com` under its own lock and writes the new
   pair back, so it survives a restart and needs no refresher of its own.

**The sign-in counts when the agent answers.** Send the agent a message; if it
answers, the sign-in worked. Images before 0.9.16 could report a failure
(`504 credentials never appeared`) after a sign-in that worked.

**Why the daemon gets a placeholder.** Before each spawn the daemon checks for a
credential. Images before 0.9.16 refreshed one that expired within 60 s
themselves, without writing the new pair back. A refresh token works once, so that
spent the Organization's sign-in. The chart therefore points `CHEPHERD_CLAUDE_CREDS_PATH`
at a placeholder that expires in 2100 and has no refresh token: the daemon
finds a credential, never refreshes it, and the agent signs in from the home
file. It can go once no workspace runs an image before 0.9.16.

The onboarding file `~/.claude.json` (first-run gates and the `openova` tool
server for a `claude` started by hand) is written only when it is absent:
once it exists, Claude Code owns it. In the workspace it is a link to the file
on the volume, so that Claude Code can replace it in one step while other
agents read it.

## The tool identity: an agent token of at most one hour

The openova MCP forwards an **agent token** to catalyst-api: one
Organization, the agent `agenity`, tier developer, a life of at most one hour
(`docs/contracts/model-contract.md` section 2).

- The workspace runs as the ServiceAccount `agenity`. Its token is not
  mounted into the workspace container, where the agent runs; a projected
  token is mounted only into the `tool-identity` containers.
- The `tool-identity` sidecar calls `POST /api/v1/internal/agent-tokens` with
  that projected token. catalyst-api's TokenReview names the account, and the
  default entry of `agentTokens.callers` (bp-catalyst-platform) admits the
  account `agenity` of every Organization namespace for that Organization
  only. The sidecar asks again every third of the token's life (30 s after a
  failure) and replaces `/var/run/agenity-tools/bearer` by rename; the tool
  server reads the file at every call, so a renewed bearer needs no restart.
  A failed renewal keeps the bearer it has.
- Each pass also reads catalyst-api's public signer key set,
  `GET /api/v1/auth/signers.jwks`, which the tool server verifies the bearer
  with. No Secret carries it.
- **The acting person.** The request names the Organization's owner (from
  `spec.owners` of the Organization object, read when the chart is installed,
  or `toolIdentity.actingPerson`). catalyst-api writes the claim
  `acting_person` only while that person holds admin or owner in the
  Organization; only such a token may call `create_application`. It reads the
  role again at every call with the token: the changes of the agent are refused
  from the moment the person holds neither, and its reads too from the moment
  the person is not in the Organization. Without a person the token stays at
  developer and the agent can read, not create.
- **The Environment.** The token names one Environment, and the agent creates
  and changes Applications there only.
- **The audit record.** Each change of an agent is in the audit record with the
  agent, the person, the Environment and the identifier of the token.
- **The project.** With `toolIdentity.project` the request names a project and
  catalyst-api writes the claim `project` into the token. The agent then
  creates Applications in that project (catalyst-api marks each with the label
  `catalyst.openova.io/project`) and changes the version or the parameters of
  Applications that carry the mark, with the tool `update_application`. An
  Application without the mark, or with another project's, is refused and stays
  as it is; so is a second workspace. The agent installs only a listed
  Blueprint that says so (`spec.agentInstallable: true`), and only the version
  that the Blueprint in the cluster has; to that one it also moves an
  Application. Of the parameters the agent sets only the number of
  instances (`replicas` or `instances`) and what the Blueprint's
  `configSchema` marks `x-catalyst-agent-settable`, never `enabled`; every
  other one is a person's to set, and so is a name of a new
  Application that belongs to a sibling's objects
  (`docs/contracts/model-contract.md` section 2.4). Uninstalling stays a
  person's, with one exception: a change of the project that the agent shows
  as an Application of its own, of a Blueprint with `spec.agentRemovable: true`
  (one image of the Organization's own path in the Sovereign's registry, one
  port, both the agent's to set), the same agent also removes, with the
  tool `remove_staged_application`. The value holds for the tokens this workspace asks for; `project`
  in the caller's entry (`agentTokens.callers`) holds for every token of the
  ServiceAccount. The limit
  is on what the agent asks of the platform: the project's Applications still
  run beside the others in the Organization's namespace.
- A first pass runs as the init container `tool-identity-init`, so the first
  tool server already finds the key set and the bearer. It never blocks the
  Pod: when catalyst-api cannot be reached the sidecar keeps asking.

## The model trial

`modelTrial` in `chart/values.yaml` measures open models of the platform's
model gateway as the model of the coding agent. It is off by default, and **no
measurement has been taken yet**: this section says how to take one, not which
model is best.

A Job starts the image's coding agent (OpenCode) with each model on the same
tasks, `tools/guards/cmd/agent-model-trial/tasks`, each `repeats` times in an
empty folder. A task counts as solved when its hidden check passes, which the
agent never sees. The log of the Job then holds the date, the version of each
model and of the agent, and for each model the share of tasks solved, the mean
time and the cost the gateway charged. A run the gateway did not answer stands
as "not measured", never as unsolved.

1. Make an installation of its own for it: it spends tokens of the
   Organization and runs for hours.
2. Issue a key for the trial alone, with
   `POST /api/v1/organizations/<id>/model-keys` and `{"name":"agenity-trial"}`.
3. Set `modelTrial.enabled: true` and `modelTrial.models`, for example
   `[{name: <model at the gateway>, version: <its version>}]`.
4. Read the log of the container `trial`. Before the first task it proves that
   the gateway takes the key and refuses a made-up one, and that no address of
   `closedAddresses` answers; if one does, it stops there.
5. When the table stands in the log, withdraw the key with
   `DELETE /api/v1/organizations/<id>/model-keys/agenity-trial`. The trial
   waits `withdrawalWait` for it and ends well only when the gateway refuses
   the key with 401.
6. Keep the log: the next change of `modelTrial` or of the image replaces the
   Job. A changed `modelTrial.run` measures again.

The Pod reaches the cluster DNS and the model gateway and nothing else: the
policy `agenity-model-trial-fence`, which the Organization controller puts into
every Organization, selects it and denies the rest. Where the policy is missing,
step 4 finds an open address and the trial ends before it calls a model. Only
its container `relay` mounts the key; the container in which the models'
commands run reaches the gateway through it and holds no key. Neither holds a
key of a cloud or a Kubernetes token.

## What the fresh-prov walk should see

The full live e2e walk runs in the orchestrator's wipe → prov → walk loop.
On a fresh prov, after a User installs bp-agenity:

1. `kubectl -n <org> get statefulset,svc,serviceaccount -l catalyst.openova.io/blueprint=bp-agenity` → all present, and **no** `ExternalSecret` or `Secret` of the workspace; the Pod becomes `Ready` (`/healthz` 200).
2. The `tool-identity` log reads `renewed the tool bearer, valid until …`; `/var/run/agenity-tools/bearer` exists in the Pod.
3. The Agenity console loads at `agenity.<org>.<pool>` (SSO); a person signs in to Claude with the Organization's plan, and the agent answers.
4. Spawning the solo agent → its `.mcp.json` lists **both** tool servers, `agenity` (the runtime's own) and `openova`, and the agent was launched with `--model claude-opus-5-6`.
5. Asking the agent to install an app → a new `Application` CR appears in the Org namespace, created via the openova MCP `create_application` tool, and catalyst-api's audit event `agent-token.issue` names the acting person.
