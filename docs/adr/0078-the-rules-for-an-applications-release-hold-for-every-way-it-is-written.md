# ADR-0078 — The rules for an Application's release hold for every way it is written

Status: Accepted
Date: 2027-01-01

Adds to [ADR-0070](0070-an-applications-release-runs-as-the-account-of-its-namespace.md).

## Context

ADR-0070 gave an Application's release three rules: it runs as the account `catalyst-release` of its namespace, its parameters are the names its Blueprint gives, and an Organization installs listed Blueprints only. The console's routes ask the second and the third. An Application also comes into an Organization from a customer's order and from a commit in the Organization's own repository, and a file in Git looks the same whoever wrote it. So the three rules need a place that every way passes:

- The account is a question for the API server, which sees every release.
- The Blueprint and the parameters that only the platform writes, such as the host of a route, are a question for the controller that turns an Application into a release.
- The product `bp-vm-migration` needs definitions of kinds and cluster-wide rights, which no release of an Organization's account can write. They need an owner on the platform's side.

## Decision

Pattern: one policy decision, two enforcement points. The application-controller judges the desired state before it writes a release; the API server judges the release itself, whoever writes it. Both refuse what they cannot judge.

### 1. Admission asks for the account

The Kyverno policy `release-account` (`platform/kyverno-policies`, action `Deny`, not in the bootstrap window) judges each create of a `HelmRelease`, and each change of its `spec`, in a namespace with the label of an Organization:

- it names `catalyst-release`, and
- `targetNamespace` and `storageNamespace` are empty or that namespace.

The three releases the platform writes there itself (the Organization's vCluster, its sign-in, its agent) install objects the account may not write. They are listed in the chart's values by name, chart, and kind, namespace and name of the source, and where the agent keeps its records. They are admitted without the account only from two writers: Flux's account that applies what the organization-controller commits, and a cluster administrator (group `system:masters`), who suspends, resumes and repairs one by hand. Anybody else is refused, because the whole `spec` of such a release is the platform's. A test in the module of the writer holds the list against what it renders, and the writer's name against the Kustomization it makes. A listed release with a post-renderer is not admitted. The background scan has no writer: it compares the list alone.

### 2. The controller judges where an Application comes from

Before the application-controller writes a release it asks, for an Application in an Organization's namespace:

| Question | Reason on the status |
|---|---|
| Is the Environment one of the same Organization? | `ForeignEnvironment` |
| Is the Blueprint listed, or did the platform write its name there? | `BlueprintNotOffered` |
| Did the platform write each value under a name that only the platform writes? | `PlatformParameter` |

The phase is `Failed`, the message names the Blueprint or the parameters, and nothing is committed: the release that runs is not touched.

### 3. The platform's record says what the platform wrote

The API records what it writes into an Application's file, before it commits: one ConfigMap per Application, `application-record.<namespace>.<name>`, in the platform's own namespace, with a SHA-256 digest of the Blueprint's name and of each value.

- No commit in an Organization's repository reaches that namespace. The controller may read a ConfigMap there by name, not list them and not write them.
- It holds digests and times, no value in clear.
- A value that stood in the file before is not recorded. An edit in the console that leaves somebody's own value alone does not make it the platform's. The adoption of a running Application records nothing for the same reason.
- When the record cannot be written, nothing is committed. Delivery of the record is therefore at least once, before the commit; a record without a commit allows only what the platform was about to write, and ends after 30 days.
- When the record cannot be read, the Application is `Degraded` and is tried again.
- **What stood when the rule came is recorded once.** At its start, and for each new Organization, the API records every Application of the Organization, in the cluster and in its repository, as if it had written it. After the last one it writes the ConfigMap `application-record.<namespace>`. With that name there, a missing record means that the platform wrote nothing. Without it nothing is refused.
- The application-controller sets some values itself, over whatever the Application's file says. They are not judged. One list names them, and a test compares it with what the controller writes.

The record and not a mark in Git, because a mark in Git can be copied. Digests and not signatures in the file, because a signature needs a key in two programs and a rotation.

### 4. The migration's kinds belong to the platform

`platform/vm-migration-kinds` (`bp-vm-migration-kinds`, not listed) brings the six definitions, the controller's rights outside its namespace and the landing rules. `bp-vm-migration` keeps what lies in its own namespace, and its release waits for the other. A test renders the product's chart and fails for an object outside its namespace.

## An Application that stands already

- **It goes on.** Its Blueprint and its values are recorded as the platform's, whoever wrote them, and its own parameters can still be changed. An Application that was never installed yet is recorded too. What is committed until the record of its Organization is complete counts as standing.
- **While the record is missing or half done,** because the API or the repository does not answer, an Application that this controller delivered and nobody changed goes on. One that was changed, or that is not delivered, and needs the record is `Degraded` and waits; its release keeps running. Nothing is refused. The API tries again, after 5 seconds at first and every 5 minutes at most. Two passes at once, or a second one, add the same digests.
- **A release without the account keeps running.** The release engine applies the unchanged object again, and that is admitted. The application-controller writes the account at its next pass. A change of `spec` by any other writer needs it, a suspend by hand too. The platform's three releases are the exception of section 1.
- **The migration product** gets its platform part first. The names of the cluster-wide objects are new, so both sets stand side by side until the product's release drops the old ones. Helm never deletes definitions that came from a `crds/` folder, so no migration is lost.

## Consequences

- The record belongs to one cluster. In a region that takes over after a loss the API records anew what stands there when it starts.
- **The way out of a refusal.** A value: take it out of the Application's file. Saving it again in the console does not help, because a value that is in the file already is not recorded. A Blueprint that is not listed: remove the Application, and the sovereign-admin installs the Blueprint from the console.
- **A record that was lost or is wrong.** The sovereign-admin deletes the ConfigMap `application-record.<namespace>`. The API records at its next start what stands then, refused Applications too, so he looks at them first.
- **By hand, a cluster administrator alone** (group `system:masters`) changes the `spec` of one of the platform's three releases, for instance with `flux suspend` and `flux resume`. Flux takes the fields it applies back at its next pass. `spec.suspend` is not one of them: a suspend stays until the release is resumed.
- A value the platform wrote can be put back from Git within 30 days after it was replaced.
- A region that is rebuilt from a commit older than ADR-0070 has releases without the account. They are refused until the controller has committed them again.
- An installation that moves the source of the vCluster's chart, or the one of the kit's own release `bp-kagent`, which every Organization's agent release follows, or that applies its releases with another account than Flux's own, changes the policy's values too. Without that these releases are refused.
- There is one installation of the migration product per cluster, because its platform part names one namespace.

## What these rules do not hold

- **Other kinds than releases.** The rule judges releases and no other kind. The folder `regions/` of an Organization's repository is applied with the delivery engine's own account, so the right to push there is a right of the platform's trust; an account of its own for that folder is separate work.
- **An Application of a Blueprint that is not listed and has no schema** takes any parameter, as ADR-0070 says, also from Git once the sovereign-admin has installed it.
- **The product chart `bp-vm-migration`** still needs rights the release account lacks. It stays not listed, and the sovereign-admin installs it.

## Alternatives rejected

- **The admission rule alone.** It sees a release and not who wrote a value.
- **Admission of the Application object.** Flux applies each Application file with one account, whoever wrote the commit, so the API server cannot tell the writers apart either.
- **The author of the commit as the proof.** Git takes the author's name as the commit states it.
- **The committed release as the proof of what stood.** It lies in the Organization's repository and not with the platform, so it does not say who wrote it.
- **The Application's status or its age as that proof.** Nobody in the Organization can write them, but they say that an Application was delivered, not with which values. The status decides only who goes on while the record is missing.
- **One mark for the whole Sovereign.** One repository that does not answer would keep the rule away from every Organization.
- **Refuse while the record is missing.** A failed pass would stop Applications that ran before.
- **Refuse every parameter of the platform's list in Git.** It would stop every Application the platform writes, because those are commits too.
