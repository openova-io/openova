# ADR-0070 — An Application's parameters are the names its Blueprint gives, and its release runs as an account of its own namespace

Status: Accepted
Date: 2026-12-31

## Context

An Application is a Blueprint's chart with values. Two sides meet there: the person or agent who types the values, and the release that writes the chart's objects into a cluster.

- JSON Schema lets every property pass that an object does not name. A Blueprint's `configSchema` was checked for types only, so a value under any other name reached the chart.
- The `HelmRelease` of an Application named no service account. The release engine then writes with its own rights, which are those of the whole cluster.
- The install routes of an Organization looked a Blueprint up by name. They did not ask whether it is listed for Organizations.

The rule on hosts is not part of this record: `platform/kyverno-policies` already covers every route kind, the `Gateway` and the `ListenerSet`.

## Decision

### 1. The schema names every parameter

A parameter that the Blueprint's `configSchema` does not name is refused, and the refusal names it. It is never dropped silently: the person would believe it works.

- An object that names properties names all of them. An author opens an object with `additionalProperties: true` or a schema, or by naming the object without any property. The root is never open by omission.
- One function judges (`core/controllers/pkg/validate`, `Unnamed`). The API calls it while the form is open. The application-controller calls it before it writes a release, so an Application that is authored in Git meets the same rule.
- What the platform writes itself (the signup funnel, the defaults of the install routes, the bindings, the orders of the products' door, which checks each field of its own type) is a list beside that function. Tests run the writers and fail when one writes a name that neither the list nor the schema has. The API does not grant these names to a person who types them. An edit and a preview of a standing Application may send such a value back as the stored Application holds it; a changed one is refused.
- A Blueprint that is listed and has no `configSchema` has no parameters. A Blueprint that is not listed and has none takes any: only a sovereign-admin installs it.

### 2. An Organization installs what is listed

The install routes answer an Organization's session 403 `blueprint-not-offered` for a Blueprint whose `visibility` is not `listed`. A sovereign-admin installs any Blueprint.

### 3. A release runs as `catalyst-release` of its namespace

The controller writes `spec.serviceAccountName: catalyst-release` into every `HelmRelease` of an Application, in every region. The account comes from the same place as the release: the file `regions/<region>/apps/_release-account-<namespace>.yaml` of the Organization's repository, committed before the first release that needs it.

- A `Role` and a `RoleBinding` give the account the namespaced kinds that charts of the catalog bring. It can therefore write into its own namespace only. A cluster-scoped object, and an object in another namespace, are refused by the API server.
- The verbs are named one by one. `escalate`, `bind` and `impersonate` are not among them.
- The kinds of the platform itself are not among them either: `Application`, `Environment`, `HelmRelease`, `Kustomization` and their sources, quotas and limits. A release that could write a `HelmRelease` could name another account.
- Outside its namespace the account may read the nodes and its own `Organization` object, because charts look both up while they render. It may write nothing there.
- A release creates no namespace. The organization-controller does.
- One account serves all Applications of a namespace. It stays when an Application goes, because the uninstall runs as this account too, and it goes with the namespace. The two cluster-scoped objects that let it read the nodes and its own `Organization` stay behind; without the account they give nobody anything.

A test reads the charts an Organization may install and fails when one brings a kind the account may not write.

## An Application that stands already

- **It gets its account by itself.** At its next pass the controller commits the account and then the release with the field, in every region. Nobody does anything by hand. The change of the field alone starts no new release; the next upgrade runs as the account. INFERRED from the release engine's documented comparison of chart and values; to be read on an installation.
- **A value its Blueprint does not name stays in effect** as long as it is unchanged and the committed release holds it. The Application's `Ready` message, which the console shows on its page, says which names these are. The owner settles it by removing the name.
- **A new or changed value under an unnamed name is refused.** The Application says so in its status. Nothing is committed and the running release is not touched.
- **An Application with no committed release file** has no standing value to compare with. An unnamed value is refused, and its running release stays as it is until the owner removes the name.
- **A release that holds a cluster-scoped object** keeps running. Its next upgrade is refused with the API server's words, which stand in the Application's status. Of the listed Blueprints only `bp-bge` brought one, the namespace itself; its chart leaves it out when the release belongs to an Application. When an older release of it is upgraded, the release engine cannot remove the namespace, because the account may not.

## Consequences

- A Blueprint author names every value an installer may set. A forgotten name is a refusal at install, not a value without effect.
- A chart with a cluster-scoped object is not an Application of an Organization. It belongs in the platform's kit. `products/vm-migration`, not listed today, is one.
- A new namespaced kind in a listed chart needs a line in the account's rules; the test says so.
- The components of the platform's own kit are not Applications of an Organization. Their releases are not changed by this record.
- The Applications that the signup funnel writes through the provisioning service, and an Application in Git that names a Blueprint which is not listed, are not covered here.

## Alternatives rejected

- **Write `additionalProperties: false` into each Blueprint.** A missing line would open the object again, and nobody would notice. The rule holds by default instead.
- **Drop unnamed values.** The person would see an accepted form and a value without effect.
- **A default service account for the whole release engine.** It would also bind the releases of the platform's kit, which write cluster-scoped objects by design.
- **An admission rule alone.** It would judge each object after the release began and leave a half-installed Application. The account's rights are the boundary; an admission rule that demands the field can be added on top.
- **One account per Application.** The Applications of a namespace share its secrets and its network already, so a second account draws no new boundary, and an uninstall could find its account gone.
