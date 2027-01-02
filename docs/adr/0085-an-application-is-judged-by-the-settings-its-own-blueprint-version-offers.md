# ADR-0085 — An Application is judged by the settings its own Blueprint version offers

Status: Accepted
Date: 2027-01-02

Adds to [ADR-0078](0078-the-rules-for-an-applications-release-hold-for-every-way-it-is-written.md).

## Context

A Blueprint's `configSchema` is the list of what an installer may set. An Application takes only the settings its Blueprint names. Three things matter to that rule:

- Every Blueprint has a schema, and what a schema leaves out is not offered. JSON Schema itself reads an omission the other way, so the rule is the platform's own.
- A Blueprint is one object on an installation. A catalog update replaces it in place, so an Application of an older version was judged by the schema of the newer one.
- A nested setting replaced the whole block of the Blueprint's own values, and its siblings were lost on the way to the chart.

## Decision

Pattern: one policy decision (`core/controllers/pkg/validate`), two enforcement points (the API and the application-controller); the record of a version is written by one owner, from a watch, and read from the cache both already hold.

### 1. Nothing is open by omission

An object of a schema takes the names it gives, and a Blueprint without a schema takes none. An author opens an object by writing `additionalProperties` as `true` or as a schema, with the reason beside it under `x-catalyst-open-keys`. What the platform writes itself is listed in the same package and counts as named only where the platform wrote it (ADR-0078). The guard `blueprint-settings` finds every `blueprint.yaml` and is red for one that leaves the question open.

### 2. The installation keeps what each accepted version offers

The application-controller watches the Blueprints. It writes `configSchema` and `contextSchema` of the version the catalog accepted into `status.acceptedSettings` of the same object:

- versions with the same settings share one entry;
- each version an Application uses stays, and ten of the others: the schema recorded last comes first in the record, and the versions at its end go first;
- a change of the schema under the same version takes the place of the earlier one.

The API and the controller take the settings of a version from there. The writer is the controller's leader alone; a conflict is an error and is tried again, so the record is written at least once and writing it twice changes nothing. Nothing asks another program and nothing polls.

### 3. A version whose settings are not known is refused, never judged by another

- A new Application of it, or a change of a setting, is refused and the message names the version and the one the catalog holds.
- An Application that runs goes on as it is. Its condition `SettingsOffered` is `Unknown`, and the message of `Ready` says why.
- The platform still binds, places and moves it: a name only the platform writes is judged by who wrote it.

An Application runs "as it is" when nobody touched it since the controller released it. The status names the generation the controller judged, so a change committed while a pass runs is a change. For a new or a changed one each parameter must be one the controller released last at this version (`status.releasedSettings`, digests only) or one in the platform's own record (ADR-0078). The release file in the Organization's repository proves nothing: the commit that changes the Application can write it too.

### 4. What runs is not stopped

An Application whose committed release already carries a setting its Blueprint does not name goes on with it. The condition `SettingsOffered` is `False` and names the setting. A later change may leave the setting as it is or take it away. It may not change it, and may not add another.

A schema written later can also refuse the value of a setting it names. An Application with exactly the parameters released last goes on with it. Once one is changed or taken away, the schema judges all the values that are left.

### 5. A setting is merged at its own path

An object is laid over the Blueprint's own value key by key. A list or a plain value replaces the one below it.

## Alternatives

| Way | Against the limits | Why not |
|---|---|---|
| **The Blueprint's file packed into each published chart**, read by version | Signed for exactly that version, and in the Sovereign's own registry after the cutover | A published chart holds the folder `chart/`, and the file lies beside it: today one chart of all has it. It would count from the next release only, so every version installed today would be unknown. The controller would need a registry client, credentials and a check of the signature in its loop, and an install would depend on the registry being reachable |
| A ConfigMap for each version | Meets them | A second object to own, to clean up and to guard with rights, for the same facts |
| One Blueprint object for each version | Meets them | Every reader of the catalog looks a Blueprint up by its name |
| The branch `main` at the time of reading | Not signed for the version, not reachable after the cutover | Refused outright |

The first way can be added later without a change of the rule: it would fill the same record for a version the installation never held.

## Consequences

- A version that was replaced before the recorder first ran has no record. Applications of it run on with the note of section 3, and a person who changes a setting moves the Application to the version the catalog holds.
- Placement, topology and the Blueprint's own values still come from the object as it is today. Only what judges a setting is kept by version.
- On such a version a setting that was taken away in Git is not noticed by the controller. The console's route refuses it.
- The record grows the Blueprint object by one schema for each distinct one in use; the largest schema of the catalog is 13 kilobytes.
- An Application the controller released before `status.releasedSettings` existed gets the field at its next pass, also when that pass stops for another reason. If the last pass before had stopped so, only the platform's own record is proof: a value that came over Git is then refused on a version that is not known, until the Application moves to the version the catalog holds.
- While the platform's record is not complete, the Application waits as `Degraded` and is passed again. It is not refused on that ground.
- A digest does not know the place of a list element. On a version that is not known, a list in another order, or an element written twice, is not noticed.
- Deleting a Blueprint deletes its record. Its Applications are then refused as for any missing Blueprint.
